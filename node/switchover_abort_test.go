// switchover_abort_test.go pins how an ABORTED switchover leaves the write
// door (STAB-REP-2 and STAB-REP-3). Before the fix
// every abort path reopened the door unconditionally; the directory, not
// the error, must decide.
package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/node/door"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

// switchDirectory is a directory whose GROUP VIEW the test steers: acks
// always say PRIMARY@2 (the node under test leads); the view says either
// "us leading at 2, cand a live replica" or "cand leading at 3". /promote
// answers a 500 — and, when promoteCommits is set, flips the view to the
// candidate first: the CAS committed and only the response was lost.
type switchDirectory struct {
	candLeads      atomic.Bool
	promoteCommits atomic.Bool
	silent         atomic.Bool // heartbeats answer 500: transport silence, no lease renewal
	url            string
}

func newSwitchDirectory(t *testing.T, us string) *switchDirectory {
	t.Helper()
	s := &switchDirectory{}
	ok := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/cluster/register", func(w http.ResponseWriter, r *http.Request) { ok(w, map[string]string{"status": "registered"}) })
	mux.HandleFunc("POST /api/v1/cluster/instances/register", func(w http.ResponseWriter, r *http.Request) { ok(w, map[string]string{"status": "registered"}) })
	mux.HandleFunc("POST /api/v1/cluster/instances/{id}/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		if s.silent.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		ok(w, cluster.HeartbeatAck{Role: cluster.RolePrimary, Term: 2})
	})
	mux.HandleFunc("POST /api/v1/cluster/groups/{id}/heartbeat", func(w http.ResponseWriter, r *http.Request) { ok(w, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/instances", func(w http.ResponseWriter, r *http.Request) {
		g := r.PathValue("id")
		if s.candLeads.Load() {
			ok(w, map[string]any{"node_id": g, "term": 3, "instances": []cluster.Instance{
				{ID: "cand", NodeID: g, Role: cluster.RolePrimary, Status: cluster.InstanceActive, BaseURL: "http://127.0.0.1:1", GRPCAddr: "127.0.0.1:1"},
				{ID: us, NodeID: g, Role: cluster.RoleReplica, Status: cluster.InstanceActive},
			}})
			return
		}
		ok(w, map[string]any{"node_id": g, "term": 2, "instances": []cluster.Instance{
			{ID: us, NodeID: g, Role: cluster.RolePrimary, Status: cluster.InstanceActive},
			{ID: "cand", NodeID: g, Role: cluster.RoleReplica, Status: cluster.InstanceActive, BaseURL: "http://127.0.0.1:1", GRPCAddr: "127.0.0.1:1"},
		}})
	})
	mux.HandleFunc("POST /api/v1/cluster/groups/{id}/promote", func(w http.ResponseWriter, r *http.Request) {
		if s.promoteCommits.Load() {
			s.candLeads.Store(true) // committed; the response below is "lost"
		}
		http.Error(w, "directory hiccup", http.StatusInternalServerError)
	})
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/terms/{term}", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no ledger", http.StatusNotFound)
	})

	web := httptest.NewServer(mux)
	t.Cleanup(web.Close)
	s.url = web.URL
	return s
}

// leadingNode starts a node against dir and waits until it leads with an
// open door. Heartbeats are SLOW (2 s) so no ack lands inside a test's
// switchover window: what the abort does to the door is the node's own
// decision, not the next beat's.
func leadingNode(t *testing.T, dir *switchDirectory) *Node {
	t.Helper()
	return leadingNodeWithLease(t, dir, 30*time.Second)
}

// leadingNodeWithLease is leadingNode with the lease TTL chosen by the
// test (the lease-expiry test needs one the drain can outlive).
func leadingNodeWithLease(t *testing.T, dir *switchDirectory, leaseTTL time.Duration) *Node {
	t.Helper()
	root := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(root, "blocks")
	cfg.ManifestPath = filepath.Join(root, "statefs.db")
	cfg.WALEnabled = true
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	eng, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	n, err := New(Config{
		GroupID: "sg", InstanceID: "sg-a", BaseURL: "http://127.0.0.1:9000",
		Engine: eng, Directory: directory.New(dir.url, "", nil),
		HeartbeatInterval: 2 * time.Second,
		LeaseTTL:          leaseTTL,
		Logger:            quiet,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.Close() })

	await(t, "promotion", 10*time.Second, func() bool { return n.Role() == RolePrimary && n.Door() == door.Open })
	return n
}

// TestSwitchoverAbort_LeadershipMovedDuringDrain_NeverReopens: the drain
// fails (the candidate's feed is unreachable, the context ends) after the
// directory has already promoted the candidate. Reopening here is a
// follower with an open write door (split brain). The door must be
// self-fenced — refusing writes — until the next ack says what we are.
func TestSwitchoverAbort_LeadershipMovedDuringDrain_NeverReopens(t *testing.T) {
	dir := newSwitchDirectory(t, "sg-a")
	n := leadingNode(t, dir)
	ctx := context.Background()

	// One namespace, so the drain has something to prove against a
	// candidate that never answers.
	if _, err := n.Append(ctx, "ns", []types.Record{{"i": int64(0)}}); err != nil {
		t.Fatalf("append while leading: %v", err)
	}

	// Leadership moves WHILE we drain: the switchover has passed its
	// candidate check and closed the door when the directory changes.
	short, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- n.Switchover(short, "cand") }()
	time.Sleep(150 * time.Millisecond)
	dir.candLeads.Store(true)
	if err := <-done; err == nil {
		t.Fatal("the switchover must abort: the candidate never confirmed the drain")
	}

	if got := n.Door(); got != door.SelfFenced {
		t.Fatalf("door after a drain abort with the directory showing the candidate leading = %v, want SELF-FENCED (never Open: split brain; not Follower yet: that move was not our handoff, the ack and the rejoin gate own it)", got)
	}
	if _, err := n.Append(ctx, "ns", []types.Record{{"i": int64(1)}}); err == nil {
		t.Fatal("a write was admitted on a member the directory no longer shows leading")
	}
}

// TestSwitchoverAbort_PromoteCommittedButFailed_HandsOff: the Promote CAS
// commits but its response is lost (a 500 here). "Nothing happened" is the
// wrong reading — the directory shows the candidate leading at the term we
// asked for — so the node must enact its own demotion, not keep acking
// writes that the next beat's demotion will archive.
func TestSwitchoverAbort_PromoteCommittedButFailed_HandsOff(t *testing.T) {
	dir := newSwitchDirectory(t, "sg-a")
	n := leadingNode(t, dir)
	ctx := context.Background()

	// No namespaces: the drain is trivially satisfied and the switchover
	// reaches the CAS.
	dir.promoteCommits.Store(true)
	if err := n.Switchover(ctx, "cand"); err == nil {
		t.Fatal("the promote answered a 500; the switchover must report it")
	}

	await(t, "demotion after the ambiguous promote", 5*time.Second, func() bool {
		return n.Role() == RoleFollower && n.Door() == door.Follower
	})
	if _, err := n.Append(ctx, "ns", []types.Record{{"i": int64(0)}}); err == nil {
		t.Fatal("a write was admitted on the old leader after its handoff had committed")
	}
}

// TestSwitchoverAbort_StillLeading_Resumes: the regression guard — an
// abort with the directory still showing us leading at our term reopens
// the door, as before.
func TestSwitchoverAbort_StillLeading_Resumes(t *testing.T) {
	dir := newSwitchDirectory(t, "sg-a")
	n := leadingNode(t, dir)
	ctx := context.Background()

	if _, err := n.Append(ctx, "ns", []types.Record{{"i": int64(0)}}); err != nil {
		t.Fatalf("append while leading: %v", err)
	}

	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := n.Switchover(short, "cand"); err == nil {
		t.Fatal("the switchover must abort: the candidate never confirmed the drain")
	}

	if got := n.Door(); got != door.Open {
		t.Fatalf("door after an abort with the directory still showing us leading = %v, want Open", got)
	}
	if _, err := n.Append(ctx, "ns", []types.Record{{"i": int64(1)}}); err != nil {
		t.Fatalf("append after resuming: %v", err)
	}
}

// TestSwitchoverAbort_StillLeadingButLeaseExpired_SelfFences: the resume
// case needs BOTH the directory's word and a valid lease. Acks stop the
// moment the node leads, the switchover's drain runs past the lease, and
// the directory (which never saw a deposal) still shows us leading. A
// zombie must not reopen on the directory's stale word alone: it
// self-fences, and the next ack decides.
func TestSwitchoverAbort_StillLeadingButLeaseExpired_SelfFences(t *testing.T) {
	dir := newSwitchDirectory(t, "sg-a")
	n := leadingNodeWithLease(t, dir, 600*time.Millisecond)
	ctx := context.Background()

	if _, err := n.Append(ctx, "ns", []types.Record{{"i": int64(0)}}); err != nil {
		t.Fatalf("append while leading: %v", err)
	}

	// No more acks from here: the lease renewed by the promoting beat is
	// the last one. The drain outlives it (its deadline is past the TTL),
	// and DRAINING is a state the S9 tick leaves alone.
	dir.silent.Store(true)
	short, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	if err := n.Switchover(short, "cand"); err == nil {
		t.Fatal("the switchover must abort: the candidate never confirmed the drain")
	}

	if got := n.Door(); got != door.SelfFenced {
		t.Fatalf("door after an abort with the directory still showing us leading but the lease expired = %v, want SELF-FENCED (a zombie must not resume on the directory's stale word)", got)
	}
}
