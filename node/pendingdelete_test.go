package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// pendingKeys is a directory key pair for one test; the node under test
// holds only the public half, like a member.
type pendingKeys struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newPendingKeys(t *testing.T) pendingKeys {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return pendingKeys{pub: pub, priv: priv}
}

// localTestSigner is the vault port over a raw test key.
type localTestSigner struct{ priv ed25519.PrivateKey }

func (s localTestSigner) Sign(_ context.Context, message []byte) ([]byte, error) {
	return ed25519.Sign(s.priv, message), nil
}

// entry signs one pending delete for the test group, the way the directory
// will (ticket.SignPendingDelete): fresh, expiring in ten minutes.
func (k pendingKeys) entry(t *testing.T, namespace, id string) cluster.PendingDelete {
	t.Helper()
	return k.entryExpiring(t, namespace, id, time.Now().Add(10*time.Minute).Unix())
}

// entryExpiring signs one pending delete with the given expiry.
func (k pendingKeys) entryExpiring(t *testing.T, namespace, id string, expiresUnix int64) cluster.PendingDelete {
	t.Helper()

	sig, err := ticket.SignPendingDelete(context.Background(), localTestSigner{k.priv}, "group", namespace, id, expiresUnix)
	if err != nil {
		t.Fatal(err)
	}

	return cluster.PendingDelete{Namespace: namespace, PendingID: id, ExpiresAt: expiresUnix, Sig: sig}
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

// holds creates the namespaces on the node's engine, so a delete has
// something to remove.
func holds(t *testing.T, member *Node, namespaces ...string) {
	t.Helper()

	for _, name := range namespaces {
		if _, err := member.eng.Append(context.Background(), name, []types.Record{{"i": int64(1)}}); err != nil {
			t.Fatal(err)
		}
	}
}

func hasNamespace(t *testing.T, member *Node, name string) bool {
	t.Helper()

	names, err := member.eng.ListNamespaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	for _, have := range names {
		if have == name {
			return true
		}
	}

	return false
}

func confirmed(t *testing.T, member *Node) []string {
	t.Helper()

	hb, err := member.buildHeartbeat(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	return hb.DeletesApplied
}

func TestPendingDeletesAreAppliedAndConfirmed(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = keys.pub
	clockInBound(member)
	holds(t, member, "gone-a", "gone-b", "keep")

	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{
		keys.entry(t, "gone-b", "id-b"), keys.entry(t, "gone-a", "id-a"),
	}})

	if hasNamespace(t, member, "gone-a") || hasNamespace(t, member, "gone-b") || !hasNamespace(t, member, "keep") {
		t.Fatal("pending deletes must remove the listed namespaces and only those")
	}

	if got, want := confirmed(t, member), []string{"id-a", "id-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("heartbeat DeletesApplied = %v, want %v (sorted)", got, want)
	}

	// The directory still lists id-a (not yet cleared) and has cleared id-b:
	// a second pull keeps confirming id-a and drops id-b.
	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{
		keys.entry(t, "gone-a", "id-a"),
	}})

	if got, want := confirmed(t, member), []string{"id-a"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the directory cleared id-b, DeletesApplied = %v, want %v", got, want)
	}

	// Cleared everywhere: nothing left to confirm.
	member.applySettings(context.Background(), cluster.GroupSettings{})
	if got := confirmed(t, member); len(got) != 0 {
		t.Fatalf("DeletesApplied = %v, want none once the directory lists nothing", got)
	}
}

func TestPendingDeleteRefusesABadSignature(t *testing.T) {
	keys := newPendingKeys(t)
	other := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = keys.pub
	clockInBound(member)
	holds(t, member, "forged", "genuine", "tampered")

	tampered := keys.entry(t, "genuine", "id-t")
	tampered.Namespace = "tampered"

	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{
		other.entry(t, "forged", "id-f"),
		tampered,
		{Namespace: "forged", PendingID: "id-g", Sig: "garbage"},
		keys.entry(t, "genuine", "id-ok"),
	}})

	if !hasNamespace(t, member, "forged") || !hasNamespace(t, member, "tampered") {
		t.Fatal("an entry with a bad signature must not delete anything")
	}

	if hasNamespace(t, member, "genuine") {
		t.Fatal("the validly signed entry beside the bad ones must still apply")
	}

	if got, want := confirmed(t, member), []string{"id-ok"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeletesApplied = %v, want %v", got, want)
	}

	if _, held, refused := member.pendingDeleteStatus(); held != 0 || refused != 3 {
		t.Fatalf("held=%d refused=%d, want 0 and 3", held, refused)
	}

	if member.skipDeleted("forged") || !member.skipDeleted("genuine") {
		t.Fatal("only a verified entry's namespace may be guarded")
	}
}

func TestPendingDeletesWithoutAKeyApplyNone(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	holds(t, member, "gone")

	for i := 0; i < 2; i++ { // twice: the log line is once, the count is every pull
		member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{keys.entry(t, "gone", "id-1")}})
	}

	if !hasNamespace(t, member, "gone") {
		t.Fatal("with no verify key nothing may be deleted")
	}

	if got := confirmed(t, member); len(got) != 0 {
		t.Fatalf("DeletesApplied = %v, want none", got)
	}

	if applied, held, refused := member.pendingDeleteStatus(); applied != 0 || held != 1 || refused != 0 {
		t.Fatalf("applied=%d held=%d refused=%d, want 0, 1, 0", applied, held, refused)
	}

	if member.skipDeleted("gone") {
		t.Fatal("an unverified entry must not guard a namespace")
	}
}

func TestPendingDeletesOverTheCapApplyNone(t *testing.T) {
	cases := []struct {
		name        string
		entries     int
		forged      int // listed beside entries with a bad signature
		wantApplied int
		wantHeld    int
	}{
		{"at the cap", 3, 0, 3, 0},
		{"one over the cap", 4, 0, 0, 4},
		{"forged entries do not count toward the cap", 3, 2, 3, 0},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			keys := newPendingKeys(t)
			other := newPendingKeys(t)
			member := newSettingsTestNode(t, "http://127.0.0.1:1")
			member.cfg.PendingDeleteKey = keys.pub
			clockInBound(member)
			member.cfg.PendingDeleteMax = 3

			var entries []cluster.PendingDelete
			for i := 0; i < c.entries; i++ {
				name := fmt.Sprintf("ns-%d", i)
				holds(t, member, name)
				entries = append(entries, keys.entry(t, name, fmt.Sprintf("id-%d", i)))
			}

			for i := 0; i < c.forged; i++ {
				name := fmt.Sprintf("forged-%d", i)
				holds(t, member, name)
				entries = append(entries, other.entry(t, name, fmt.Sprintf("id-f%d", i)))
			}

			member.applySettings(context.Background(), cluster.GroupSettings{Deleted: entries})

			applied, held, _ := member.pendingDeleteStatus()
			if applied != c.wantApplied || held != c.wantHeld {
				t.Fatalf("applied=%d held=%d, want %d and %d", applied, held, c.wantApplied, c.wantHeld)
			}

			names, _ := member.eng.ListNamespaces(context.Background())
			if want := c.entries + c.forged - c.wantApplied; len(names) != want {
				t.Fatalf("%d namespaces remain, want %d (a partial set must never apply)", len(names), want)
			}

			// Held entries still guard their namespaces from a digest install.
			if !member.skipDeleted("ns-0") {
				t.Fatal("a verified entry guards its namespace whether applied or held")
			}
		})
	}
}

func TestPendingDeleteErrorLeavesTheIDOut(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = keys.pub
	clockInBound(member)
	holds(t, member, "gone")

	// "bad/name" fails engine.ValidateNamespace, so DeleteNamespace errors.
	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{
		keys.entry(t, "bad/name", "id-bad"), keys.entry(t, "gone", "id-ok"),
	}})

	if got, want := confirmed(t, member), []string{"id-ok"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeletesApplied = %v, want %v (a failed delete is never confirmed)", got, want)
	}
}

// Deleting a namespace this member never held is a success: the pending
// row a member that was away cannot have a copy of must still clear.
func TestPendingDeleteOfANamespaceNeverHeldConfirms(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = keys.pub
	clockInBound(member)

	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{keys.entry(t, "never-held", "id-1")}})

	if got, want := confirmed(t, member), []string{"id-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeletesApplied = %v, want %v", got, want)
	}
}

// The default bootstrapper a Node builds is wired to the install guard.
func TestNodeWiresTheInstallGuardIntoTheDefaultBootstrap(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = keys.pub
	clockInBound(member)

	boot, ok := member.cfg.Bootstrap.(*BlockBootstrap)
	if !ok || boot.Skip == nil {
		t.Fatal("the default BlockBootstrap must carry the node's install guard")
	}

	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{keys.entry(t, "gone", "id-1")}})
	if !boot.Skip("gone") || boot.Skip("other") {
		t.Fatal("the guard must skip exactly the listed namespaces")
	}
}

// guardedLeader serves a leader holding "keep" and "gone", rows each, over
// a real feed. Ten rows seal into a block (bootEngine seals every ten);
// fewer stay in the WAL tail, which is what the follow loop streams.
func guardedLeader(t *testing.T, rows int) (leader *engine.Engine, leaderAddr string) {
	t.Helper()

	quiet := quietLogger()
	leader = bootEngine(t, quiet)
	for _, name := range []string{"keep", "gone"} {
		recs := make([]types.Record, rows)
		for i := range recs {
			recs[i] = types.Record{"i": int64(i)}
		}

		if _, err := leader.Append(context.Background(), name, recs); err != nil {
			t.Fatal(err)
		}
	}

	if rows < 10 {
		return leader, serveFeed(t, leader, quiet)
	}

	await(t, "leader sealed both namespaces", 5*time.Second, func() bool {
		for _, name := range []string{"keep", "gone"} {
			blocks, err := leader.SealedBlocks(context.Background(), name)
			if err != nil || len(blocks) == 0 {
				return false
			}
		}

		return true
	})

	return leader, serveFeed(t, leader, quiet)
}

func serveFeed(t *testing.T, leader *engine.Engine, quiet *slog.Logger) string {
	t.Helper()
	return serveFeedWith(t, leader, quiet)
}

// serveFeedWith is serveFeed with server options (an interceptor that
// counts open streams, say).
func serveFeedWith(t *testing.T, leader *engine.Engine, quiet *slog.Logger, opts ...grpc.ServerOption) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	gs := grpc.NewServer(opts...)
	replicafeedpb.RegisterReplicaFeedServer(gs, replication.NewFeedServer(leader, replication.ServerOptions{}, quiet))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	return lis.Addr().String()
}

func TestBootstrapSkipsAGuardedNamespace(t *testing.T) {
	_, addr := guardedLeader(t, 10)
	joiner := bootEngine(t, quietLogger())
	boot := &BlockBootstrap{Engine: joiner, Skip: func(ns string) bool { return ns == "gone" }}

	if err := boot.Bootstrap(context.Background(), cluster.Instance{ID: "leader", GRPCAddr: addr}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	if head, _ := joiner.Head(context.Background(), "keep"); head == 0 {
		t.Fatal("an unguarded namespace must still be installed")
	}

	if head, _ := joiner.Head(context.Background(), "gone"); head != 0 {
		t.Fatalf("the guarded namespace was installed (head %d)", head)
	}
}

func TestFollowSkipsAGuardedNamespace(t *testing.T) {
	_, addr := guardedLeader(t, 5)
	joiner := bootEngine(t, quietLogger())

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cli := replication.NewFeedClient(conn, joiner, "joiner",
		replication.ClientOptions{Skip: func(ns string) bool { return ns == "gone" }}, quietLogger())
	go func() { _ = cli.FollowAll(ctx, 20*time.Millisecond) }()

	await(t, "the unguarded namespace is followed", 10*time.Second, func() bool {
		head, err := joiner.Head(ctx, "keep")
		return err == nil && head > 0
	})

	// Give the guarded namespace several digest passes to be wrongly followed.
	time.Sleep(300 * time.Millisecond)
	if head, _ := joiner.Head(ctx, "gone"); head != 0 {
		t.Fatalf("the follow loop installed a guarded namespace (head %d)", head)
	}
}

// A stream already open when its namespace becomes guarded ends before
// its next batch: the follow loop never appends into a namespace being
// deleted, while the other namespaces keep following.
func TestFollowEndsAnOpenStreamOnceGuarded(t *testing.T) {
	leader, addr := guardedLeader(t, 5)
	joiner := bootEngine(t, quietLogger())

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var guarded atomic.Bool
	cli := replication.NewFeedClient(conn, joiner, "joiner",
		replication.ClientOptions{Skip: func(ns string) bool { return ns == "gone" && guarded.Load() }}, quietLogger())
	go func() { _ = cli.FollowAll(ctx, 20*time.Millisecond) }()

	await(t, "both namespaces followed", 10*time.Second, func() bool {
		gone, _ := joiner.Head(ctx, "gone")
		keep, _ := joiner.Head(ctx, "keep")
		return gone == 5 && keep == 5
	})

	guarded.Store(true)
	for _, name := range []string{"gone", "keep"} {
		if _, err := leader.Append(ctx, name, []types.Record{{"i": int64(5)}, {"i": int64(6)}}); err != nil {
			t.Fatal(err)
		}
	}

	await(t, "the unguarded namespace keeps following", 10*time.Second, func() bool {
		head, _ := joiner.Head(ctx, "keep")
		return head == 7
	})

	time.Sleep(300 * time.Millisecond)
	if head, _ := joiner.Head(ctx, "gone"); head != 5 {
		t.Fatalf("the open stream kept appending into a guarded namespace (head %d, want 5)", head)
	}
}

// A stream ended for a guarded namespace is torn down on the leader too:
// without its own cancel the leader's Subscribe handler stays blocked in
// Send on a stream nobody reads, until leadership moves (review of PR 1).
func TestAGuardedStreamClosesOnTheLeader(t *testing.T) {
	quiet := quietLogger()
	leader := bootEngine(t, quiet)
	for _, name := range []string{"keep", "gone"} {
		if _, err := leader.Append(context.Background(), name, []types.Record{{"i": int64(0)}}); err != nil {
			t.Fatal(err)
		}
	}

	var open atomic.Int32
	count := grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !strings.HasSuffix(info.FullMethod, "/Subscribe") {
			return handler(srv, ss)
		}

		open.Add(1)
		defer open.Add(-1)
		return handler(srv, ss)
	})
	addr := serveFeedWith(t, leader, quiet, count)

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	joiner := bootEngine(t, quiet)
	var guarded atomic.Bool
	cli := replication.NewFeedClient(conn, joiner, "joiner",
		replication.ClientOptions{Skip: func(ns string) bool { return ns == "gone" && guarded.Load() }}, quiet)
	go func() { _ = cli.FollowAll(ctx, 20*time.Millisecond) }()

	await(t, "both namespaces streaming", 10*time.Second, func() bool { return open.Load() == 2 })

	guarded.Store(true)
	if _, err := leader.Append(ctx, "gone", []types.Record{{"i": int64(1)}}); err != nil {
		t.Fatal(err)
	}

	await(t, "the guarded stream closed on the leader", 10*time.Second, func() bool { return open.Load() == 1 })
}

// Run on a guarded namespace returns at once: it never dials, so a
// reconnect after the delete cannot resubscribe from the empty head.
func TestRunReturnsAtOnceForAGuardedNamespace(t *testing.T) {
	joiner := bootEngine(t, quietLogger())

	// Nothing listens here: without the guard, Run would back off and
	// retry until ctx ends.
	conn, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cli := replication.NewFeedClient(conn, joiner, "joiner",
		replication.ClientOptions{Skip: func(string) bool { return true }}, quietLogger())
	if err := cli.Run(ctx, "gone"); err != nil {
		t.Fatalf("Run on a guarded namespace = %v, want nil at once", err)
	}
}

// With nothing listed the new path is inert: no deletes, no guard, no
// counts, and the heartbeat carries no deletes_applied field at all.
func TestNoPendingDeletesIsInert(t *testing.T) {
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = newPendingKeys(t).pub
	clockInBound(member)
	holds(t, member, "keep")

	member.applySettings(context.Background(), cluster.GroupSettings{})

	if !hasNamespace(t, member, "keep") || member.skipDeleted("keep") {
		t.Fatal("an empty list must delete and guard nothing")
	}

	if applied, held, refused := member.pendingDeleteStatus(); applied+held+refused != 0 {
		t.Fatalf("applied=%d held=%d refused=%d, want all zero", applied, held, refused)
	}

	hb, err := member.buildHeartbeat(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	body, err := json.Marshal(hb)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(body), "deletes_applied") {
		t.Fatalf("heartbeat carries deletes_applied with nothing applied: %s", body)
	}
}

// namingReconciler records which namespaces it was handed.
type namingReconciler struct{ names []string }

func (r *namingReconciler) Reconcile(_ context.Context, namespace string, _, _, _ int64) error {
	r.names = append(r.names, namespace)
	return nil
}

// A guarded namespace this member is ahead on is never handed to the
// Reconciler: it is being deleted, not forked.
func TestReconcileSkipsAGuardedNamespace(t *testing.T) {
	_, addr := guardedLeader(t, 2)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	reconciler := &namingReconciler{}
	member.cfg.Reconcile = reconciler

	for _, name := range []string{"keep", "gone"} {
		recs := []types.Record{{"i": int64(0)}, {"i": int64(1)}, {"i": int64(2)}, {"i": int64(3)}}
		if _, err := member.eng.Append(context.Background(), name, recs); err != nil {
			t.Fatal(err)
		}
	}

	member.setDeleteGuard([]cluster.PendingDelete{{Namespace: "gone"}})

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	if err := member.reconcileAheadOfLeader(context.Background(), conn); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if want := []string{"keep"}; !reflect.DeepEqual(reconciler.names, want) {
		t.Fatalf("reconciled %v, want %v (a guarded namespace is never reconciled)", reconciler.names, want)
	}
}

// The guard is up before the first delete runs (I-5): at no moment is a
// namespace gone from the engine yet still installable from a digest.
func TestPendingDeleteGuardsBeforeItDeletes(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = keys.pub
	clockInBound(member)

	var entries []cluster.PendingDelete
	for i := 0; i < DefaultPendingDeleteMax; i++ {
		name := fmt.Sprintf("ns-%d", i)
		holds(t, member, name)
		entries = append(entries, keys.entry(t, name, fmt.Sprintf("id-%d", i)))
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		member.applySettings(context.Background(), cluster.GroupSettings{Deleted: entries})
	}()

	// Watch the first namespace the pass deletes until the pass ends.
	for {
		select {
		case <-done:
			return
		default:
		}

		head, err := member.eng.Head(context.Background(), "ns-0")
		if err == nil && head == 0 && !member.skipDeleted("ns-0") {
			t.Fatal("ns-0 was deleted before the install guard named it")
		}
	}
}

// The expiry is the freshness binding (RFC-0029 I-10): an entry past it by
// more than the skew is refused and deletes nothing; one inside the skew
// still applies; and a later expiry than the one signed never verifies.
func TestPendingDeleteExpiry(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = keys.pub
	clockInBound(member)

	now := time.Unix(1_800_000_000, 0)
	member.now = func() time.Time { return now }
	holds(t, member, "stale", "late", "edge", "stretched")

	skew := int64(ticket.DefaultSkew / time.Second)
	stretched := keys.entryExpiring(t, "stretched", "id-s", now.Unix()-skew-60)
	stretched.ExpiresAt = now.Unix() + 600

	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{
		keys.entryExpiring(t, "stale", "id-stale", now.Unix()-skew-1),
		keys.entryExpiring(t, "late", "id-late", now.Unix()-skew+1),
		keys.entryExpiring(t, "edge", "id-edge", now.Unix()-skew),
		stretched,
	}})

	if !hasNamespace(t, member, "stale") || !hasNamespace(t, member, "stretched") {
		t.Fatal("an expired entry, or one whose expiry was moved, must delete nothing")
	}

	if hasNamespace(t, member, "late") || hasNamespace(t, member, "edge") {
		t.Fatal("an entry expired by no more than the skew must still apply")
	}

	if got, want := confirmed(t, member), []string{"id-edge", "id-late"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("DeletesApplied = %v, want %v", got, want)
	}

	if _, held, refused := member.pendingDeleteStatus(); held != 0 || refused != 2 {
		t.Fatalf("held=%d refused=%d, want 0 and 2", held, refused)
	}

	if member.skipDeleted("stale") {
		t.Fatal("an expired entry must not guard its namespace")
	}
}

// Ids applied on an earlier pull keep being confirmed when a later answer
// applies nothing new, whether over the cap or with no key: the delete
// really happened, so the row should clear without an operator.
func TestEarlierConfirmationsContinueWhenAnAnswerAppliesNothing(t *testing.T) {
	cases := []struct {
		name  string
		block func(member *Node)
	}{
		{"over the cap", func(*Node) {}},
		{"no key", func(member *Node) { member.cfg.PendingDeleteKey = nil }},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			keys := newPendingKeys(t)
			member := newSettingsTestNode(t, "http://127.0.0.1:1")
			member.cfg.PendingDeleteKey = keys.pub
			clockInBound(member)
			holds(t, member, "first-a", "first-b")

			first := []cluster.PendingDelete{keys.entry(t, "first-a", "id-a"), keys.entry(t, "first-b", "id-b")}
			member.applySettings(context.Background(), cluster.GroupSettings{Deleted: first})

			second := append([]cluster.PendingDelete{}, first...)
			for i := 0; i < 30; i++ {
				name := fmt.Sprintf("new-%d", i)
				holds(t, member, name)
				second = append(second, keys.entry(t, name, fmt.Sprintf("id-new-%d", i)))
			}

			c.block(member)
			member.applySettings(context.Background(), cluster.GroupSettings{Deleted: second})

			if got, want := confirmed(t, member), []string{"id-a", "id-b"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("DeletesApplied = %v, want %v (earlier deletes keep confirming)", got, want)
			}

			for i := 0; i < 30; i++ {
				if !hasNamespace(t, member, fmt.Sprintf("new-%d", i)) {
					t.Fatalf("new-%d was deleted by an answer that must apply nothing new", i)
				}
			}

			if _, held, _ := member.pendingDeleteStatus(); held != len(second) {
				t.Fatalf("held=%d, want every listed entry held", held)
			}
		})
	}
}

// The cap counts namespaces, not rows: the answer lists one row per
// (namespace, member still owing it), so members being behind must not
// push an ordinary delete over the cap (review of PR 1).
func TestTheCapCountsNamespacesNotRows(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = keys.pub
	member.cfg.PendingDeleteMax = 2
	clockInBound(member)
	holds(t, member, "ns-0", "ns-1", "keep")

	var entries []cluster.PendingDelete
	for _, name := range []string{"ns-0", "ns-1"} {
		for m := 0; m < 3; m++ {
			entries = append(entries, keys.entry(t, name, fmt.Sprintf("%s-m%d", name, m)))
		}
	}

	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: entries})

	if hasNamespace(t, member, "ns-0") || hasNamespace(t, member, "ns-1") || !hasNamespace(t, member, "keep") {
		t.Fatal("six rows naming two namespaces are within a cap of two")
	}

	if reason := member.Status().PendingDeletesHoldReason; reason != "" {
		t.Fatalf("hold reason = %q, want none", reason)
	}
}

// An applied id is carried over only while it still names the namespace
// it was applied for: an id that came back naming another one is deleted,
// never confirmed on the strength of the first (review of PR 1).
func TestACarriedIDMustNameTheSameNamespace(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = keys.pub
	clockInBound(member)
	holds(t, member, "first", "second")

	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{keys.entry(t, "first", "id-1")}})
	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{keys.entry(t, "second", "id-1")}})

	if hasNamespace(t, member, "second") {
		t.Fatal("an id carried over from another namespace confirmed a delete that never ran")
	}
}

// clockInBound gives member a heartbeat ack whose directory clock matches
// its own, as a current directory sends.
func clockInBound(member *Node) {
	member.recordDirectoryClock(cluster.HeartbeatAck{DirectoryUnix: member.now().Unix()})
}

// The clock bound (RFC-0029 I-10): new deletes apply only
// while the latest ack put the member's clock within the skew of the
// directory's, ahead or behind; otherwise they are held, reason "clock".
func TestPendingDeletesNeedTheDirectoryClock(t *testing.T) {
	skew := int64(ticket.DefaultSkew / time.Second)
	cases := []struct {
		name   string
		ack    *int64 // directory minus local, seconds; nil = no clock on the ack
		apply  bool
		reason string
	}{
		{"no directory clock", nil, false, holdClock},
		{"member behind by skew+1", ptr(skew + 1), false, holdClock},
		{"member ahead by skew+1", ptr(-skew - 1), false, holdClock},
		{"member behind by exactly the skew", ptr(skew), true, ""},
		{"member ahead by exactly the skew", ptr(-skew), true, ""},
		{"member behind by skew-1", ptr(skew - 1), true, ""},
		// local - directory wraps to MinInt64, whose negation is itself:
		// an abs() would read it as in bound.
		{"offset of MinInt64", ptr(math.MinInt64), false, holdClock},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			keys := newPendingKeys(t)
			member := newSettingsTestNode(t, "http://127.0.0.1:1")
			member.cfg.PendingDeleteKey = keys.pub
			now := time.Now()
			member.now = func() time.Time { return now }
			holds(t, member, "gone")

			ack := cluster.HeartbeatAck{}
			if c.ack != nil {
				ack.DirectoryUnix = now.Unix() + *c.ack
			}

			member.recordDirectoryClock(ack)
			member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{keys.entry(t, "gone", "id-1")}})

			if hasNamespace(t, member, "gone") == c.apply {
				t.Fatalf("applied = %v, want %v", !hasNamespace(t, member, "gone"), c.apply)
			}

			if got := member.Status().PendingDeletesHoldReason; got != c.reason {
				t.Fatalf("hold reason = %q, want %q", got, c.reason)
			}

			if !member.skipDeleted("gone") {
				t.Fatal("a verified entry guards its namespace whatever the clock")
			}
		})
	}
}

// The first pull runs before the first ack, so it holds on the clock; the
// ack that brings the clock into bound kicks a fresh pull, once.
func TestAnInBoundAckKicksAPullHeldOnTheClock(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	member.cfg.PendingDeleteKey = keys.pub
	drainKick(member)

	member.applySettings(context.Background(), cluster.GroupSettings{Deleted: []cluster.PendingDelete{keys.entry(t, "gone", "id-1")}})
	if member.Status().PendingDeletesHoldReason != holdClock {
		t.Fatal("a pull before any ack must hold on the clock")
	}

	member.recordDirectoryClock(cluster.HeartbeatAck{DirectoryUnix: time.Now().Unix() + 3600})
	if drainKick(member) {
		t.Fatal("an ack still out of bound must not kick a pull")
	}

	clockInBound(member)
	if !drainKick(member) {
		t.Fatal("the ack that brings the clock into bound must kick a pull")
	}

	clockInBound(member)
	if drainKick(member) {
		t.Fatal("only the first in-bound ack kicks; later ones leave the version cadence alone")
	}
}

// The no-key, clock and cap holds each name their reason on Status.
func TestPendingDeleteHoldReasons(t *testing.T) {
	keys := newPendingKeys(t)
	member := newSettingsTestNode(t, "http://127.0.0.1:1")
	listed := cluster.GroupSettings{Deleted: []cluster.PendingDelete{keys.entry(t, "a", "id-a"), keys.entry(t, "b", "id-b")}}

	member.applySettings(context.Background(), listed)
	if got := member.Status().PendingDeletesHoldReason; got != holdNoKey {
		t.Fatalf("reason = %q, want %q", got, holdNoKey)
	}

	member.cfg.PendingDeleteKey = keys.pub
	member.applySettings(context.Background(), listed)
	if got := member.Status().PendingDeletesHoldReason; got != holdClock {
		t.Fatalf("reason = %q, want %q", got, holdClock)
	}

	clockInBound(member)
	member.cfg.PendingDeleteMax = 1
	member.applySettings(context.Background(), listed)
	if got := member.Status().PendingDeletesHoldReason; got != holdOverCap {
		t.Fatalf("reason = %q, want %q", got, holdOverCap)
	}

	member.cfg.PendingDeleteMax = 2
	member.applySettings(context.Background(), listed)
	if got := member.Status().PendingDeletesHoldReason; got != "" {
		t.Fatalf("reason = %q, want none once the answer applies", got)
	}

	// The latest ack governs: one with no clock (an older directory)
	// holds again, whatever an earlier ack said.
	member.recordDirectoryClock(cluster.HeartbeatAck{})
	member.applySettings(context.Background(), listed)
	if got := member.Status().PendingDeletesHoldReason; got != holdClock {
		t.Fatalf("reason = %q, want %q after an ack with no clock", got, holdClock)
	}
}

func ptr(v int64) *int64 { return &v }

// drainKick reports whether a settings pull was kicked, and clears it.
func drainKick(member *Node) bool {
	select {
	case <-member.settingsKick:
		return true
	default:
		return false
	}
}

// End to end through a running member: the first settings pull (made at
// registration, before any ack) holds on the clock; the first ack carrying
// the directory's clock kicks a fresh pull, which deletes the namespace;
// the next heartbeat confirms its pending_id.
func TestPendingDeleteEndToEndThroughTheHeartbeat(t *testing.T) {
	keys := newPendingKeys(t)
	entry := keys.entry(t, "gone", "id-1")

	var mu sync.Mutex
	var confirmedIDs []string

	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("POST /api/v1/cluster/register", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]string{"status": "registered"})
	})
	mux.HandleFunc("POST /api/v1/cluster/instances/register", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]string{"status": "registered"})
	})
	mux.HandleFunc("POST /api/v1/cluster/instances/{id}/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		var hb cluster.Heartbeat
		_ = json.NewDecoder(r.Body).Decode(&hb)

		mu.Lock()
		confirmedIDs = hb.DeletesApplied
		mu.Unlock()

		ok(w, cluster.HeartbeatAck{Role: cluster.RoleReplica, Term: 1, SettingsVersion: 1, DirectoryUnix: time.Now().Unix()})
	})
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/instances", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]any{"node_id": r.PathValue("id"), "term": 1, "instances": []cluster.Instance{}})
	})
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/settings", func(w http.ResponseWriter, r *http.Request) {
		ok(w, cluster.GroupSettings{NodeID: r.PathValue("id"), SettingsVersion: 1, Deleted: []cluster.PendingDelete{entry}})
	})

	web := httptest.NewServer(mux)
	t.Cleanup(web.Close)

	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true

	eng, err := engine.NewEngine(cfg, quietLogger())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = eng.Close() })

	member, err := New(Config{
		GroupID: "group", InstanceID: "instance", BaseURL: "http://127.0.0.1:9000",
		Engine: eng, Directory: directory.New(web.URL, "", nil),
		HeartbeatInterval: 25 * time.Millisecond, LeaseTTL: 10 * time.Second,
		PendingDeleteKey: keys.pub, Logger: quietLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}

	holds(t, member, "gone", "keep")
	if err := member.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = member.Close() })

	await(t, "the heartbeat confirms the pending delete", 10*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return reflect.DeepEqual(confirmedIDs, []string{"id-1"})
	})

	if hasNamespace(t, member, "gone") || !hasNamespace(t, member, "keep") {
		t.Fatal("the listed namespace must be gone and only it")
	}
}
