// updates_loop_test.go — the anti-entropy half of D4-14 / RFC-0024, run
// through the REAL heartbeat loop against a scripted directory.
//
// The unit tests in updates_test.go drive updatesSince/settleUpdates
// directly. These prove the wiring that keeps the two ends in agreement
// when the directory loses state: an apply that failed must be re-sent, a
// row that vanished must be re-reported, and a directory that has
// forgotten the instance altogether must be told everything again.
package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/engine"
)

// updatesDirectory is a scripted directory that keeps the one piece of
// state this feature is about: a table of namespace -> head for the
// reporting instance, exactly as statefs_cluster_namespace_member_state
// would. Tests drive it by failing the apply, wiping the table, or
// forgetting the instance.
type updatesDirectory struct {
	mu sync.Mutex
	// rows stands in for statefs_cluster_namespace_member_state.
	rows map[string]int64
	// seen counts, per namespace, how many heartbeats carried an update
	// for it — how re-sending is observed.
	seen map[string]int
	// applyOK false makes every apply fail, so the ack says
	// updates_applied=false.
	applyOK bool
	// knownOverride >= 0 answers that instead of len(rows) as
	// updates_known, so a test can hold the drift check still and isolate
	// a different repair path.
	knownOverride int64
	// forget makes the next heartbeat answer 404 (the directory does not
	// know this instance), which is what a purged or CASCADE-deleted
	// instance row looks like from the member's side.
	forget bool
	url    string
}

func newUpdatesDirectory(t *testing.T) *updatesDirectory {
	t.Helper()
	d := &updatesDirectory{
		rows: map[string]int64{}, seen: map[string]int{},
		applyOK: true, knownOverride: -1,
	}

	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }

	mux.HandleFunc("POST /api/v1/cluster/register", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]string{"status": "registered"})
	})
	mux.HandleFunc("POST /api/v1/cluster/instances/register", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.forget = false
		d.mu.Unlock()
		ok(w, map[string]string{"status": "registered"})
	})
	mux.HandleFunc("POST /api/v1/cluster/instances/{id}/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		var hb cluster.Heartbeat
		_ = json.NewDecoder(r.Body).Decode(&hb)

		d.mu.Lock()
		defer d.mu.Unlock()
		if d.forget {
			http.Error(w, "unknown or dead instance — re-register", http.StatusNotFound)
			return
		}

		// updates_known is counted BEFORE this beat's batch, exactly as
		// the real directory counts it (HeartbeatInstance reads the row
		// count in the same statement, and the API layer applies the
		// batch afterwards).
		known := int64(len(d.rows))
		if d.knownOverride >= 0 {
			known = d.knownOverride
		}

		applied := d.applyOK
		for _, u := range hb.Updates {
			d.seen[u.Namespace]++
			if applied {
				d.rows[u.Namespace] = u.Head
			}
		}

		ok(w, cluster.HeartbeatAck{
			Role: cluster.RoleReplica, Term: 1,
			AcceptsUpdates: true, UpdatesApplied: applied, UpdatesKnown: known,
		})
	})
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/instances", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]any{"node_id": r.PathValue("id"), "term": 1, "instances": []cluster.Instance{}})
	})
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/settings", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]any{"node_id": r.PathValue("id"), "settings_version": 0, "namespaces": []any{}})
	})

	web := httptest.NewServer(mux)
	t.Cleanup(web.Close)
	d.url = web.URL
	return d
}

func (d *updatesDirectory) rowCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.rows)
}

func (d *updatesDirectory) sightings(ns string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seen[ns]
}

func (d *updatesDirectory) set(f func(*updatesDirectory)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f(d)
}

// updatesMember starts a member pointed at d, holding `namespaces`, with a
// fast beat.
func updatesMember(t *testing.T, d *updatesDirectory, namespaces ...string) *Node {
	t.Helper()
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	eng, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = eng.Close() })

	n, err := New(Config{
		GroupID: "ug", InstanceID: "ug-a", BaseURL: "http://127.0.0.1:9000",
		Engine: eng, Directory: directory.New(d.url, "", nil),
		HeartbeatInterval: 25 * time.Millisecond,
		LeaseTTL:          10 * time.Second,
		Logger:            quiet,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	for _, ns := range namespaces {
		appendRows(t, n, ctx, ns, 3)
	}

	if err := n.Start(ctx); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = n.Close() })
	return n
}

// TestUpdatesLoop_UnappliedBatchIsResentUntilItLands: while the
// directory's apply keeps failing, the member must keep sending the same
// namespaces; the moment one lands, it must stop. This is the defect the
// ack's updates_applied closes — before it, a failing apply still
// answered a clean 200 and the member fell silent about state the
// directory never stored.
func TestUpdatesLoop_UnappliedBatchIsResentUntilItLands(t *testing.T) {
	d := newUpdatesDirectory(t)
	// knownOverride pins updates_known high so the drift check cannot
	// fire: this test is about updates_applied alone, and the two repairs
	// would otherwise cover for each other.
	d.set(func(d *updatesDirectory) { d.applyOK, d.knownOverride = false, 99 })
	updatesMember(t, d, "ns-a")

	await(t, "the same namespace re-sent across several beats", 5*time.Second,
		func() bool { return d.sightings("ns-a") >= 3 })

	if d.rowCount() != 0 {
		t.Fatalf("directory rows = %d while every apply failed, want 0", d.rowCount())
	}

	d.set(func(d *updatesDirectory) { d.applyOK = true })
	await(t, "the batch to land once the apply works", 5*time.Second,
		func() bool { return d.rowCount() == 1 })

	settled := d.sightings("ns-a")
	time.Sleep(200 * time.Millisecond) // several beats
	if after := d.sightings("ns-a"); after != settled {
		t.Fatalf("ns-a sent %d more times after it was acknowledged, want no further reports", after-settled)
	}
}

// TestUpdatesLoop_RowsDeletedBehindTheMembersBackAreReReported: rows can
// vanish without the member hearing about it — a repin drops them, a
// restored directory database is older than the member's memory of it.
// The ack's updates_known is what makes the member notice; without it the
// member's baseline would keep saying "all reported" and the promotion
// floor, the term ledger's fork positions and the index surface would go
// stale with nobody noticing.
func TestUpdatesLoop_RowsDeletedBehindTheMembersBackAreReReported(t *testing.T) {
	d := newUpdatesDirectory(t)
	updatesMember(t, d, "ns-a", "ns-b")

	await(t, "both namespaces reported", 5*time.Second, func() bool { return d.rowCount() == 2 })

	// One row disappears. Nothing tells the member.
	d.set(func(d *updatesDirectory) { delete(d.rows, "ns-b") })

	await(t, "the lost row re-reported", 5*time.Second, func() bool { return d.rowCount() == 2 })
}

// TestUpdatesLoop_ReregistrationClearsTheBaseline: a directory that has
// forgotten the instance answers 404, and the member re-registers. Its
// rows went with the instance row (ON DELETE CASCADE), so the
// acknowledged baseline is a memory of a directory that no longer exists
// and has to go. knownOverride holds the drift check still here, so this
// proves the re-registration path on its own.
func TestUpdatesLoop_ReregistrationClearsTheBaseline(t *testing.T) {
	d := newUpdatesDirectory(t)
	updatesMember(t, d, "ns-a")

	await(t, "the first report", 5*time.Second, func() bool { return d.rowCount() == 1 })

	// The instance row is purged: its namespace rows go with it, the next
	// heartbeat is refused, and updates_known is pinned high so only
	// re-registration can explain a recovery.
	d.set(func(d *updatesDirectory) {
		d.rows = map[string]int64{}
		d.knownOverride = 99
		d.forget = true
	})

	await(t, "everything re-reported after re-registration", 5*time.Second,
		func() bool { return d.rowCount() == 1 })
}
