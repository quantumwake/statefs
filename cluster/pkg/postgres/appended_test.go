// appended_test.go — delta 14 / RFC-0018 §11: RecordAppends's monotone,
// node-scoped stamp, and FindByName/FindByScope's `order=last_append`
// ordering (including its composition with the D-A10 viewer filter).
// Also the 2026-09-14 review's five findings: RecordAppends's
// concurrency safety (finding 1), Repin/a primary's lowering of a stale
// head (finding 4), and the wire's exact JSON shape for last_append_at
// (finding 5).
package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// headIs answers whether a pin carries a KNOWN head equal to want. A nil
// Head is "unknown" — the state a repin leaves behind until the new
// primary's first report is adopted — and is never equal to anything.
func headIs(meta NamespaceMeta, want int64) bool {
	return meta.Head != nil && *meta.Head == want
}

// headText renders a head for a failure message, so "unknown" and 0 read
// differently in the one place it matters most.
func headText(meta NamespaceMeta) string {
	if meta.Head == nil {
		return "unknown"
	}

	return fmt.Sprintf("%d", *meta.Head)
}

// pinOne registers a fresh node and pins one namespace to it — the
// minimum RecordAppends's own oracles need (no tenant, no owner).
func pinOne(t *testing.T, s *Store, ctx context.Context, prefix, namespace string) (nodeID string) {
	t.Helper()

	nodeID = prefix + "-node"
	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://" + nodeID}); err != nil {
		t.Fatalf("register node %s: %v", nodeID, err)
	}

	if _, err := s.Pin(ctx, namespace, nodeID); err != nil {
		t.Fatalf("pin %s to %s: %v", namespace, nodeID, err)
	}

	return nodeID
}

// TestRecordAppends_StampsOnRise: a reported head above the pin's stored
// head (0, fresh) advances head and stamps last_append_at to exactly the
// given receive time.
func TestRecordAppends_StampsOnRise(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")
	ns := run + "-ns"
	nodeID := pinOne(t, s, ctx, run, ns)

	at := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, map[string]int64{ns: 10}, at); err != nil {
		t.Fatalf("record appends: %v", err)
	}

	meta, ok, err := s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta: ok=%v err=%v", ok, err)
	}

	if !headIs(meta, 10) {
		t.Fatalf("head = %s, want 10", headText(meta))
	}

	if meta.LastAppendAt == nil || !meta.LastAppendAt.Equal(at) {
		t.Fatalf("last_append_at = %v, want %v", meta.LastAppendAt, at)
	}
}

// TestRecordAppends_IgnoresEqualOrLower: a REPLICA's reported head that
// does not exceed the stored head changes neither column — head stays put
// and last_append_at is not refreshed to the newer, wrongly-implied time.
// A PRIMARY's lower report is the one exception (review finding 4) — see
// TestRecordAppends_PrimaryLowersStaleHead / _ReplicaCannotLowerStaleHead.
func TestRecordAppends_IgnoresEqualOrLower(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")
	ns := run + "-ns"
	nodeID := pinOne(t, s, ctx, run, ns)

	first := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, map[string]int64{ns: 10}, first); err != nil {
		t.Fatalf("record appends (rise): %v", err)
	}

	later := first.Add(time.Hour)
	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, map[string]int64{ns: 10}, later); err != nil {
		t.Fatalf("record appends (equal): %v", err)
	}

	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, map[string]int64{ns: 5}, later); err != nil {
		t.Fatalf("record appends (lower): %v", err)
	}

	meta, ok, err := s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta: ok=%v err=%v", ok, err)
	}

	if !headIs(meta, 10) {
		t.Fatalf("head = %s, want 10 (unchanged by an equal or lower report)", headText(meta))
	}

	if meta.LastAppendAt == nil || !meta.LastAppendAt.Equal(first) {
		t.Fatalf("last_append_at = %v, want %v (unchanged — no genuine rise happened)", meta.LastAppendAt, first)
	}
}

// TestRecordAppends_IgnoresOtherNode: a report naming a node that does
// NOT own the namespace's pin must not stamp it — guards against a stale
// heartbeat from a namespace's PREVIOUS owner touching the new owner's row.
func TestRecordAppends_IgnoresOtherNode(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")
	ns := run + "-ns"
	owner := pinOne(t, s, ctx, run, ns)

	other := run + "-other-node"
	if err := s.Register(ctx, cluster.Node{ID: other, BaseURL: "http://" + other}); err != nil {
		t.Fatalf("register other node: %v", err)
	}

	if err := s.RecordAppends(ctx, other, cluster.RoleReplica, map[string]int64{ns: 99}, time.Now().UTC()); err != nil {
		t.Fatalf("record appends (wrong node): %v", err)
	}

	meta, ok, err := s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta: ok=%v err=%v", ok, err)
	}

	if !headIs(meta, 0) || meta.LastAppendAt != nil {
		t.Fatalf("meta = {head:%s, last_append_at:%v}, want untouched (owner is %q, report named %q)",
			headText(meta), meta.LastAppendAt, owner, other)
	}
}

// TestRecordAppends_IdempotentOnRepeat: applying the exact same report
// twice leaves the row exactly as the first application did — the second
// call's `a.head > p.head` guard is false against itself.
func TestRecordAppends_IdempotentOnRepeat(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")
	ns := run + "-ns"
	nodeID := pinOne(t, s, ctx, run, ns)

	at := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	report := map[string]int64{ns: 42}
	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, report, at); err != nil {
		t.Fatalf("record appends (first): %v", err)
	}

	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, report, at); err != nil {
		t.Fatalf("record appends (repeat): %v", err)
	}

	meta, ok, err := s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta: ok=%v err=%v", ok, err)
	}

	if !headIs(meta, 42) || meta.LastAppendAt == nil || !meta.LastAppendAt.Equal(at) {
		t.Fatalf("meta = {head:%s, last_append_at:%v}, want {42, %v} unchanged by the repeat", headText(meta), meta.LastAppendAt, at)
	}
}

// TestFindByName_OrderLastAppend: `order="last_append"` sorts by the last
// stamped rise descending with never-stamped rows last, and composes with
// the D-A10 viewer narrowing already proven elsewhere (a stranger's
// namespace — even the most recently stamped of all — stays excluded).
func TestFindByName_OrderLastAppend(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")

	tenant, err := s.CreateTenant(ctx, "d14fn-"+run, "d14fn", nil)
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}

	viewerIdentity, err := s.CreateIdentity(ctx, "d14fn-viewer-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create viewer identity: %v", err)
	}

	viewer, err := s.AddMembership(ctx, viewerIdentity.ID, tenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat viewer: %v", err)
	}

	strangerIdentity, err := s.CreateIdentity(ctx, "d14fn-stranger-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create stranger identity: %v", err)
	}

	stranger, err := s.AddMembership(ctx, strangerIdentity.ID, tenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat stranger: %v", err)
	}

	node := "d14fn-node-" + run
	late := "d14fn-late-" + run
	early := "d14fn-early-" + run
	never := "d14fn-never-" + run
	strangersLatest := "d14fn-strangers-latest-" + run

	pinNamespaceForFind(t, s, ctx, node, late, tenant.ID, &viewer.ID)
	pinNamespaceForFind(t, s, ctx, node, early, tenant.ID, &viewer.ID)
	pinNamespaceForFind(t, s, ctx, node, never, tenant.ID, &viewer.ID)
	pinNamespaceForFind(t, s, ctx, node, strangersLatest, tenant.ID, &stranger.ID)

	earlyAt := time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	lateAt := earlyAt.Add(time.Hour)
	strangersAt := lateAt.Add(time.Hour) // the most recent of all, but invisible to the viewer

	if err := s.RecordAppends(ctx, node, cluster.RoleReplica, map[string]int64{early: 1}, earlyAt); err != nil {
		t.Fatalf("record appends (early): %v", err)
	}

	if err := s.RecordAppends(ctx, node, cluster.RoleReplica, map[string]int64{late: 2}, lateAt); err != nil {
		t.Fatalf("record appends (late): %v", err)
	}

	if err := s.RecordAppends(ctx, node, cluster.RoleReplica, map[string]int64{strangersLatest: 3}, strangersAt); err != nil {
		t.Fatalf("record appends (stranger's): %v", err)
	}

	ordered, err := s.FindByName(ctx, tenant.ID, "", "", viewer.ID, 100, 0, "last_append")
	if err != nil {
		t.Fatalf("find by name (order=last_append): %v", err)
	}

	if len(ordered) != 3 {
		t.Fatalf("ordered = %v, want exactly [late, early, never] (the stranger's namespace must stay excluded)", namesOf(ordered))
	}

	want := []string{late, early, never}
	for i, m := range ordered {
		if m.Namespace != want[i] {
			t.Fatalf("ordered[%d] = %q, want %q — full order %v", i, m.Namespace, want[i], namesOf(ordered))
		}
	}

	if !headIs(ordered[0], 2) || ordered[0].LastAppendAt == nil || !ordered[0].LastAppendAt.Equal(lateAt) {
		t.Fatalf("ordered[0] (%q) = {head:%s, last_append_at:%v}, want {2, %v}", ordered[0].Namespace, headText(ordered[0]), ordered[0].LastAppendAt, lateAt)
	}

	if !headIs(ordered[2], 0) || ordered[2].LastAppendAt != nil {
		t.Fatalf("ordered[2] (%q, never stamped) = {head:%s, last_append_at:%v}, want {0, nil}", ordered[2].Namespace, headText(ordered[2]), ordered[2].LastAppendAt)
	}
}

// namesOf is ordered-test failure output only — the namespaces in order.
func namesOf(metas []NamespaceMeta) []string {
	out := make([]string, len(metas))
	for i, m := range metas {
		out[i] = m.Namespace
	}

	return out
}

// TestFindByScope_OrderLastAppend: the scope path takes the same
// `order="last_append"` ordering as FindByName.
func TestFindByScope_OrderLastAppend(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")

	node := "d14fs-node-" + run
	if err := s.Register(ctx, cluster.Node{ID: node, BaseURL: "http://" + node}); err != nil {
		t.Fatalf("register node: %v", err)
	}

	stamped := "d14fs-stamped-" + run
	never := "d14fs-never-" + run
	scope := map[string]any{"firm": run}

	for _, ns := range []string{stamped, never} {
		if _, err := s.Pin(ctx, ns, node); err != nil {
			t.Fatalf("pin %s: %v", ns, err)
		}

		if err := s.SetScope(ctx, ns, scope, false); err != nil {
			t.Fatalf("set scope %s: %v", ns, err)
		}
	}

	at := time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC)
	if err := s.RecordAppends(ctx, node, cluster.RoleReplica, map[string]int64{stamped: 7}, at); err != nil {
		t.Fatalf("record appends: %v", err)
	}

	ordered, err := s.FindByScope(ctx, scope, 100, "last_append", "", "")
	if err != nil {
		t.Fatalf("find by scope (order=last_append): %v", err)
	}

	if len(ordered) != 2 || ordered[0].Namespace != stamped || ordered[1].Namespace != never {
		t.Fatalf("ordered = %v, want [%s, %s]", namesOf(ordered), stamped, never)
	}

	if !headIs(ordered[0], 7) || ordered[0].LastAppendAt == nil || !ordered[0].LastAppendAt.Equal(at) {
		t.Fatalf("ordered[0] = {head:%s, last_append_at:%v}, want {7, %v}", headText(ordered[0]), ordered[0].LastAppendAt, at)
	}
}

// TestRecordAppends_ConcurrentSameNamespacesNoDeadlock is the regression
// test for review finding 1 (2026-09-14): several goroutines report the
// SAME large namespace set concurrently — each building its map (and,
// before the fix, its arrays straight off that map's own iteration) in
// Go's randomized order. On a real rig this shape (a group's primary and
// its replicas heartbeating the same risen namespaces together) produced
// 597 deadlocks in 600 calls at 6 writers x 100 rounds x 512 entries;
// sorting the arrays by namespace before the UPDATE gave 0. Mirrors that
// shape closely enough to catch a regression: several writers drive a
// shared 200+-namespace set through the same sequence of monotonically
// rising heads, concurrently, for enough rounds that an unsorted build
// would collide repeatedly.
func TestRecordAppends_ConcurrentSameNamespacesNoDeadlock(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")

	nodeID := run + "-node"
	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://" + nodeID}); err != nil {
		t.Fatalf("register node: %v", err)
	}

	const namespaceCount = 220
	namespaces := make([]string, namespaceCount)
	for i := range namespaces {
		namespaces[i] = fmt.Sprintf("%s-ns-%d", run, i)
		if _, err := s.Pin(ctx, namespaces[i], nodeID); err != nil {
			t.Fatalf("pin %s: %v", namespaces[i], err)
		}
	}

	const writers = 6
	const rounds = 25

	var wg sync.WaitGroup
	errs := make(chan error, writers*rounds)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			for round := 1; round <= rounds; round++ {
				appended := make(map[string]int64, namespaceCount)
				for _, ns := range namespaces {
					appended[ns] = int64(round)
				}

				if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, appended, time.Now().UTC()); err != nil {
					errs <- err
				}
			}
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("record appends under %d writers x %d rounds x %d namespaces "+
			"(want 0 deadlocks with sorted arrays): %v", writers, rounds, namespaceCount, err)
	}

	for _, ns := range namespaces {
		meta, ok, err := s.NamespaceMetaOf(ctx, ns)
		if err != nil || !ok {
			t.Fatalf("namespace meta for %s: ok=%v err=%v", ns, ok, err)
		}

		if !headIs(meta, int64(rounds)) {
			t.Fatalf("namespace %s head = %s, want %d (every writer's final round reports the same head)", ns, headText(meta), rounds)
		}
	}
}

// TestRepin_ClearsHead: review finding 4 (2026-09-14) and its round-two
// correction — moving a namespace to a different node sets its stored
// head to NULL, "unknown" (the new owner's own head may be lower than
// what the old owner had climbed to; head only ever rises otherwise, so
// nothing would stamp again until real activity climbed back past the
// stale mark), leaves last_append_at exactly as it was — a move is not an
// append — and makes the new owner's FIRST report an adoption rather than
// a rise from zero, so an idle namespace is not marked active by the move
// itself.
func TestRepin_ClearsHead(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")
	ns := run + "-ns"
	oldNode := pinOne(t, s, ctx, run, ns)

	at := time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC)
	if err := s.RecordAppends(ctx, oldNode, cluster.RoleReplica, map[string]int64{ns: 50}, at); err != nil {
		t.Fatalf("record appends: %v", err)
	}

	newNode := run + "-new-node"
	if err := s.Register(ctx, cluster.Node{ID: newNode, BaseURL: "http://" + newNode}); err != nil {
		t.Fatalf("register new node: %v", err)
	}

	if err := s.Repin(ctx, ns, newNode); err != nil {
		t.Fatalf("repin: %v", err)
	}

	meta, ok, err := s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta: ok=%v err=%v", ok, err)
	}

	if meta.Head != nil {
		t.Fatalf("head = %s, want unknown — a repin clears the stale high-water mark rather than resetting it to 0, and an unknown head leaves the wire entirely (low note (b))", headText(meta))
	}

	if meta.LastAppendAt == nil || !meta.LastAppendAt.Equal(at) {
		t.Fatalf("last_append_at = %v, want %v (unchanged — a move is not an append)", meta.LastAppendAt, at)
	}

	if meta.NodeID != newNode {
		t.Fatalf("node_id = %q, want %q", meta.NodeID, newNode)
	}

	// Low note (a) of the round-two re-read: a REPLICA may not adopt. It
	// can report first while still catching up, and adopting its lagging
	// head would leave the pin below the live truth — the primary's next
	// report would then look like a rise and stamp "now" for rows that
	// predate the move, the very thing the unknown head prevents.
	later := at.Add(6 * time.Hour)
	if err := s.RecordAppends(ctx, newNode, cluster.RoleReplica, map[string]int64{ns: 30}, later); err != nil {
		t.Fatalf("replica report after repin: %v", err)
	}

	meta, ok, err = s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta after the replica's report: ok=%v err=%v", ok, err)
	}

	if meta.Head != nil {
		t.Fatalf("head = %s, want it still unknown — only the primary may adopt", headText(meta))
	}

	// The PRIMARY's first report after the move is adopted at whatever
	// head it carries, and stamps nothing. With head reset to 0 instead of
	// unknown this report would have read as a rise from zero and marked a
	// namespace idle for months "active now" at the instant of the repin.
	if err := s.RecordAppends(ctx, newNode, cluster.RolePrimary, map[string]int64{ns: 50}, later); err != nil {
		t.Fatalf("first primary report after repin: %v", err)
	}

	meta, ok, err = s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta after adoption: ok=%v err=%v", ok, err)
	}

	if !headIs(meta, 50) {
		t.Fatalf("head = %s, want 50 (the unknown head adopts the first report)", headText(meta))
	}

	if meta.LastAppendAt == nil || !meta.LastAppendAt.Equal(at) {
		t.Fatalf("last_append_at = %v, want %v (adoption is not activity)", meta.LastAppendAt, at)
	}

	// And from there the ordinary rule resumes: a genuine rise stamps.
	if err := s.RecordAppends(ctx, newNode, cluster.RoleReplica, map[string]int64{ns: 51}, later); err != nil {
		t.Fatalf("rise after adoption: %v", err)
	}

	meta, _, err = s.NamespaceMetaOf(ctx, ns)
	if err != nil {
		t.Fatalf("namespace meta after the rise: %v", err)
	}

	if meta.LastAppendAt == nil || !meta.LastAppendAt.Equal(later) {
		t.Fatalf("last_append_at = %v, want %v (the first real rise after a repin stamps)", meta.LastAppendAt, later)
	}
}

// TestNamespaceMeta_LastAppendAtReadBackIsUTC: review finding 5, round
// two — the wire-shape test above marshals a struct built in Go, so it
// never exercises the normalisation that matters: lib/pq scans a
// TIMESTAMPTZ back in the SESSION's location, which is not necessarily
// UTC, and an offset on the wire would make the console's string
// comparisons of RFC3339 stamps wrong. This one goes through Postgres.
func TestNamespaceMeta_LastAppendAtReadBackIsUTC(t *testing.T) {
	// The SESSION's zone is the whole point: lib/pq hands back a
	// TIMESTAMPTZ in it, so a store whose session is UTC (the default for
	// the test database) would pass this test with scanPin's own .UTC()
	// deleted. This connection asks for a zone that is not UTC.
	s := pgStoreInZone(t, "Asia/Tokyo")
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")
	ns := run + "-ns"
	nodeID := pinOne(t, s, ctx, run, ns)

	// Written from a non-UTC zone as well, since RecordAppends stores
	// at.UTC() and both ends of the round trip should survive it.
	zone := time.FixedZone("UTC+7", 7*60*60)
	at := time.Date(2026, 9, 14, 23, 30, 0, 0, zone)
	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, map[string]int64{ns: 4}, at); err != nil {
		t.Fatalf("record appends: %v", err)
	}

	meta, ok, err := s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta: ok=%v err=%v", ok, err)
	}

	if meta.LastAppendAt == nil {
		t.Fatal("last_append_at is nil after a rise")
	}

	if !meta.LastAppendAt.Equal(at) {
		t.Fatalf("last_append_at = %v, want the same instant as %v", meta.LastAppendAt, at)
	}

	if _, offset := meta.LastAppendAt.Zone(); offset != 0 {
		t.Fatalf("last_append_at zone offset = %d, want 0 — scanPin must normalise to UTC", offset)
	}

	encoded, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}

	if !strings.Contains(string(encoded), at.UTC().Format("2006-01-02T15:04:05Z")) {
		t.Fatalf("meta JSON = %s, want a Z-suffixed RFC3339 last_append_at for %v", encoded, at.UTC())
	}
}

// TestRecordAppends_PrimaryLowersStaleHead: review finding 4 — a report
// from the group's PRIMARY whose head is BELOW the stored one lowers the
// stored head (e.g. a fork-truncating failover's new primary correcting a
// stale high-water mark) but does not stamp last_append_at — a lowering
// is a correction, never activity that did not happen.
func TestRecordAppends_PrimaryLowersStaleHead(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")
	ns := run + "-ns"
	nodeID := pinOne(t, s, ctx, run, ns)

	risenAt := time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC)
	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, map[string]int64{ns: 100}, risenAt); err != nil {
		t.Fatalf("record appends (rise): %v", err)
	}

	loweredAt := risenAt.Add(time.Hour)
	if err := s.RecordAppends(ctx, nodeID, cluster.RolePrimary, map[string]int64{ns: 40}, loweredAt); err != nil {
		t.Fatalf("record appends (primary lowers): %v", err)
	}

	meta, ok, err := s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta: ok=%v err=%v", ok, err)
	}

	if !headIs(meta, 40) {
		t.Fatalf("head = %s, want 40 (the primary's lower report is authoritative)", headText(meta))
	}

	if meta.LastAppendAt == nil || !meta.LastAppendAt.Equal(risenAt) {
		t.Fatalf("last_append_at = %v, want %v (a lowering must not stamp)", meta.LastAppendAt, risenAt)
	}
}

// TestRecordAppends_ReplicaCannotLowerStaleHead: the identical lower
// report from a REPLICA is ignored outright — a replica can legitimately
// lag the primary mid-catch-up, and that lag must never be mistaken for
// the primary's own fork truncation.
func TestRecordAppends_ReplicaCannotLowerStaleHead(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")
	ns := run + "-ns"
	nodeID := pinOne(t, s, ctx, run, ns)

	risenAt := time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC)
	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, map[string]int64{ns: 100}, risenAt); err != nil {
		t.Fatalf("record appends (rise): %v", err)
	}

	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, map[string]int64{ns: 40}, risenAt.Add(time.Hour)); err != nil {
		t.Fatalf("record appends (replica lower attempt): %v", err)
	}

	meta, ok, err := s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta: ok=%v err=%v", ok, err)
	}

	if !headIs(meta, 100) {
		t.Fatalf("head = %s, want 100 (a replica may never lower the stored head)", headText(meta))
	}

	if meta.LastAppendAt == nil || !meta.LastAppendAt.Equal(risenAt) {
		t.Fatalf("last_append_at = %v, want %v (unchanged)", meta.LastAppendAt, risenAt)
	}
}

// TestRecordAppends_RiseAfterLoweringStampsAgain: once a primary has
// lowered a stale head, a genuine rise past the NEW baseline stamps
// normally — the lowering does not leave the pin permanently stuck.
func TestRecordAppends_RiseAfterLoweringStampsAgain(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := t.Name() + time.Now().Format("150405.000000")
	ns := run + "-ns"
	nodeID := pinOne(t, s, ctx, run, ns)

	risenAt := time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC)
	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, map[string]int64{ns: 100}, risenAt); err != nil {
		t.Fatalf("record appends (rise): %v", err)
	}

	loweredAt := risenAt.Add(time.Hour)
	if err := s.RecordAppends(ctx, nodeID, cluster.RolePrimary, map[string]int64{ns: 40}, loweredAt); err != nil {
		t.Fatalf("record appends (primary lowers): %v", err)
	}

	secondRiseAt := loweredAt.Add(time.Hour)
	if err := s.RecordAppends(ctx, nodeID, cluster.RoleReplica, map[string]int64{ns: 45}, secondRiseAt); err != nil {
		t.Fatalf("record appends (rise past the new baseline): %v", err)
	}

	meta, ok, err := s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta: ok=%v err=%v", ok, err)
	}

	if !headIs(meta, 45) {
		t.Fatalf("head = %s, want 45", headText(meta))
	}

	if meta.LastAppendAt == nil || !meta.LastAppendAt.Equal(secondRiseAt) {
		t.Fatalf("last_append_at = %v, want %v (a genuine rise stamps again)", meta.LastAppendAt, secondRiseAt)
	}
}

// TestNamespaceMeta_LastAppendAtWireShape: review finding 5 (2026-09-14)
// — every prior oracle here decodes the response into a typed struct
// (`*time.Time`), which cannot tell "the key was never present" apart
// from "the key was present and null" (encoding/json leaves both as a nil
// pointer on decode). Assert against the raw bytes instead: a namespace
// never stamped carries NO "last_append_at" key at all (omitempty, never
// a JSON null), and a stamped one carries an RFC3339 string.
func TestNamespaceMeta_LastAppendAtWireShape(t *testing.T) {
	stamped := time.Date(2026, 9, 14, 18, 4, 2, 0, time.UTC)
	zero, three := int64(0), int64(3)
	never := NamespaceMeta{Namespace: "never-stamped", Head: &zero}
	seen := NamespaceMeta{Namespace: "stamped", Head: &three, LastAppendAt: &stamped}
	unknown := NamespaceMeta{Namespace: "repinned"}

	neverJSON, err := json.Marshal(never)
	if err != nil {
		t.Fatalf("marshal never-stamped: %v", err)
	}

	if strings.Contains(string(neverJSON), "last_append_at") {
		t.Fatalf("never-stamped JSON = %s, want no last_append_at key at all", neverJSON)
	}

	if !strings.Contains(string(neverJSON), `"head":0`) {
		t.Fatalf("never-stamped JSON = %s, want head:0 present (0 is a real answer, never omitted)", neverJSON)
	}

	seenJSON, err := json.Marshal(seen)
	if err != nil {
		t.Fatalf("marshal stamped: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(seenJSON, &decoded); err != nil {
		t.Fatalf("unmarshal stamped: %v", err)
	}

	raw, ok := decoded["last_append_at"]
	if !ok {
		t.Fatalf("stamped JSON = %s, want a last_append_at key", seenJSON)
	}

	str, ok := raw.(string)
	if !ok {
		t.Fatalf("last_append_at = %v (%T), want a JSON string", raw, raw)
	}

	if _, err := time.Parse(time.RFC3339, str); err != nil {
		t.Fatalf("last_append_at = %q, want RFC3339: %v", str, err)
	}

	// Low note (b) of the round-two re-read: an UNKNOWN head (NULL in the
	// column, the state a repin leaves) carries no head key at all, so a
	// reader can tell it apart from the 0 that means "never reported a
	// rise". Reading 0 there, beside an old last_append_at, would say a
	// namespace with real history is empty.
	unknownJSON, err := json.Marshal(unknown)
	if err != nil {
		t.Fatalf("marshal unknown-head: %v", err)
	}

	if strings.Contains(string(unknownJSON), `"head"`) {
		t.Fatalf("unknown-head JSON = %s, want no head key at all", unknownJSON)
	}
}

// pgStoreInZone opens the test database with an explicit session TIME
// ZONE, for the one oracle whose whole subject is what lib/pq does with
// a TIMESTAMPTZ on the way back. Skips exactly as pgStore does when no
// database is reachable.
func pgStoreInZone(t *testing.T, zone string) *Store {
	t.Helper()

	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@127.0.0.1:5566/statefs_cluster?sslmode=disable"
	}

	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	s, err := New(ctx, dsn+separator+"TimeZone="+zone, Options{})
	if err != nil || s.Ping(ctx) != nil {
		t.Skip("no test Postgres reachable (docker compose up postgres, or TEST_PG_DSN)")
	}

	t.Cleanup(func() { _ = s.Close() })
	return s
}
