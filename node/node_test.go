package node

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/node/door"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/resources"
	"github.com/quantumwake/statefs/pkg/types"
)

const ns = "msgs"

// rig is the full stack: real directory (postgres + api over httptest) and
// real member nodes with real engines. Skips without the compose postgres.
type rig struct {
	t      *testing.T
	store  *postgres.Store
	cli    *directory.Client
	group  string
	dirURL string // the httptest directory's base URL — settings_test.go calls its namespace routes directly
}

func newRig(t *testing.T) *rig {
	t.Helper()

	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@127.0.0.1:5566/statefs_cluster?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	store, err := postgres.New(ctx, dsn, postgres.Options{})
	if err != nil || store.Ping(ctx) != nil {
		t.Skip("no test Postgres reachable (docker compose up postgres, or TEST_PG_DSN)")
	}

	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	// Build the directory piece by piece, then inject (style: no nesting).
	placement := cluster.NewConsistentHash(10)                  // birth placement
	router := cluster.NewRouter(store, store, placement, quiet) // ns -> group

	srv := api.New(router, store, store, "", quiet)
	srv = srv.WithInstances(store)
	srv = srv.WithScopes(store) // namespace creation + the settings route (RFC-0018 §10) need it
	srv.AllowPrivateNodes = true

	web := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { web.Close(); _ = store.Close() })

	return &rig{t: t, store: store, cli: directory.New(web.URL, "", nil), dirURL: web.URL,
		group: "node-" + time.Now().Format("150405.000000") + "-group"}
}

// pinNamespace pins namespace to THIS rig's group before the namespace
// exists, so the directory's create route resolves the existing pin
// (first-writer-wins) instead of running ConsistentHash placement over
// every ACTIVE node in the shared compose Postgres — which includes
// groups left behind by earlier runs and by whatever else is testing
// against 127.0.0.1:5566 right now. It writes ONE row, keyed by a
// namespace this rig invented, so no concurrent package's rows are
// touched and none of theirs can steer this rig's placement.
func (r *rig) pinNamespace(namespace string) {
	r.t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	winner, err := r.store.Pin(ctx, namespace, r.group)
	if err != nil {
		r.t.Fatalf("pin %s to %s: %v", namespace, r.group, err)
	}

	if winner != r.group {
		r.t.Fatalf("pin %s landed on %s, want %s", namespace, winner, r.group)
	}
}

// withUnreachableBaseURL makes a member advertise a control URL nobody
// answers, so the directory's push fanouts (cordon, durability, index
// declarations) fail with an immediate connection refused instead of
// hanging out the 10s client timeout against the rig's default
// 10.9.9.1 — proving settings_test.go's convergence comes from the
// settings PULL, never from a push landing.
func withUnreachableBaseURL(cfg *Config) { cfg.BaseURL = "http://127.0.0.1:1" }

// member builds and starts one Node over a fresh engine; opts tweak the
// Config after the engine is injected (so options can reference it).
func (r *rig) member(name string, opts ...func(*Config)) *Node {
	return r.memberWithEngineConfig(name, nil, opts...)
}

// memberWithEngineConfig is member, but engineOpts tweak the ENGINE's own
// Config before NewEngine runs — for the one knob node.Config's own opts
// never reach, like Config.IndexIdleClose.
func (r *rig) memberWithEngineConfig(name string, engineOpts []func(*engine.Config), opts ...func(*Config)) *Node {
	r.t.Helper()

	dir := r.t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.WALRetainUnacked = true
	cfg.SegmentMaxAge = 0

	for _, o := range engineOpts {
		o(&cfg)
	}

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	eng, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		r.t.Fatalf("engine %s: %v", name, err)
	}

	r.t.Cleanup(func() { _ = eng.Close() })

	ncfg := Config{
		GroupID: r.group, InstanceID: r.group + "-" + name,
		BaseURL: "http://10.9.9.1:9000",
		Engine:  eng, Directory: r.cli,
		HeartbeatInterval: 100 * time.Millisecond,
		FollowPoll:        10 * time.Millisecond,
		LeaseTTL:          10 * time.Second,
		Logger:            quiet,
	}

	for _, o := range opts {
		o(&ncfg)
	}

	n, err := New(ncfg)
	if err != nil {
		r.t.Fatalf("node %s: %v", name, err)
	}

	if err := n.Start(context.Background()); err != nil {
		r.t.Fatalf("start %s: %v", name, err)
	}

	r.t.Cleanup(func() { _ = n.Close() })
	return n
}

// await polls until cond holds or the deadline passes.
func await(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("timed out awaiting %s", what)
}

// awaitPositionOnFile waits until the directory holds a position for ns
// reported by instanceID. A failover-style Promote with no fork positions
// records the candidate's positions AS THE DIRECTORY KNOWS THEM, and the
// rejoin gate skips a namespace the ledger does not name ("absent means
// skip, never truncate"). On a fast machine the replica converges inside
// one heartbeat interval, the ledger then names nothing, and the
// reconciler fires only through the follower's ahead-of-leader net: a
// different path from the gate these tests are named for. Waiting here
// makes the fork tests exercise the gate every time.
func (r *rig) awaitPositionOnFile(t *testing.T, instanceID, ns string) {
	t.Helper()
	await(t, "the directory holds "+instanceID+"'s position for "+ns, 10*time.Second, func() bool {
		instances, err := r.store.InstancesByGroup(context.Background(), r.group)
		if err != nil {
			return false
		}

		for _, in := range instances {
			if in.ID != instanceID {
				continue
			}

			_, ok := in.Marks[ns]
			return ok
		}

		return false
	})
}

// TestNodeLifecycle is the P5 composition oracle: two members born as
// FOLLOWERS, the leaderless reaper elects one, writes flow through the
// door and replicate over the real feed, the follower redirects writers,
// and a switchover under a LIVE writer hands leadership off with every
// row present exactly once on both members.
func TestNodeLifecycle(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	a := r.member("a")
	b := r.member("b")

	// Born followers: nobody assumes leadership; both doors refuse.
	if _, err := a.Append(ctx, ns, []types.Record{{"i": int64(0)}}); err == nil {
		t.Fatal("append admitted on a newborn follower")
	}

	// The leaderless reaper (stage 3) elects a primary; the winner's next
	// heartbeat ack enacts the promotion.
	if _, _, err := r.store.ReapInstances(ctx, time.Minute, 2*time.Minute); err != nil {
		t.Fatalf("reap: %v", err)
	}

	var p, f *Node
	await(t, "a primary via ack", 5*time.Second, func() bool {
		switch {
		case a.Role() == RolePrimary:
			p, f = a, b
			return true
		case b.Role() == RolePrimary:
			p, f = b, a
			return true
		default:
			return false
		}
	})

	// Writes flow through the door; the follower converges over the feed.
	var produced int64
	appendBatch := func(n *Node, count int) {
		t.Helper()
		recs := make([]types.Record, count)
		for j := range recs {
			recs[j] = types.Record{"i": produced + int64(j)}
		}

		if _, err := n.Append(ctx, ns, recs); err != nil {
			t.Fatalf("append at %d: %v", produced, err)
		}

		produced += int64(count)
	}

	for i := 0; i < 20; i++ {
		appendBatch(p, 25)
	}

	await(t, "follower convergence", 10*time.Second, func() bool {
		h, _ := f.eng.Head(ctx, ns)
		return h == produced
	})

	// The follower's door refuses with a REDIRECT to the primary.
	_, err := f.Append(ctx, ns, []types.Record{{"i": int64(-1)}})
	var re *RefusalError
	if !errors.As(err, &re) || re.Refusal.Kind != door.KindRedirect || re.Refusal.Target.Instance != p.cfg.InstanceID {
		t.Fatalf("follower refusal = %v, want Redirect to %s", err, p.cfg.InstanceID)
	}

	// Switchover under a LIVE writer: appends keep flowing while leadership
	// hands off. The door parks the writer mid-flight; nothing is lost.
	writerDone := make(chan int64)
	go func() {
		var wrote int64
		recs := func(base int64) []types.Record { return []types.Record{{"i": base}} }
		cur := p
		for wrote < 200 {
			if _, err := cur.Append(ctx, ns, recs(produced+wrote)); err != nil {
				// Redirect or re-resolve: follow the door's answer.
				var re *RefusalError
				if errors.As(err, &re) && re.Refusal.Kind == door.KindRedirect {
					if re.Refusal.Target.Instance == f.cfg.InstanceID {
						cur = f
					} else {
						cur = p
					}
				}

				time.Sleep(5 * time.Millisecond)
				continue
			}

			wrote++
		}

		writerDone <- wrote
	}()

	if err := p.Switchover(ctx, f.cfg.InstanceID); err != nil {
		t.Fatalf("switchover: %v", err)
	}

	wrote := <-writerDone
	produced += wrote

	// Roles flipped on both sides.
	await(t, "old primary follows", 5*time.Second, func() bool { return p.Role() == RoleFollower })
	await(t, "new primary leads", 5*time.Second, func() bool { return f.Role() == RolePrimary && f.Door() == door.Open })

	// EXACTLY-ONCE: both members hold exactly `produced` contiguous rows.
	await(t, "post-switchover convergence", 10*time.Second, func() bool {
		ha, _ := a.eng.Head(ctx, ns)
		hb, _ := b.eng.Head(ctx, ns)
		return ha == produced && hb == produced
	})

	for _, m := range []*Node{a, b} {
		rr, err := m.eng.Read(ctx, ns, 0, produced)
		if err != nil || int64(len(rr.Records)) != produced {
			t.Fatalf("%s rows = %d (%v), want %d", m.cfg.InstanceID, len(rr.Records), err, produced)
		}
	}

	// The deposed primary's door redirects at the NEW leader.
	_, err = p.Append(ctx, ns, []types.Record{{"i": int64(-1)}})
	if !errors.As(err, &re) || re.Refusal.Kind != door.KindRedirect || re.Refusal.Target.Instance != f.cfg.InstanceID {
		t.Fatalf("deposed refusal = %v, want Redirect to %s", err, f.cfg.InstanceID)
	}

	// Switchover on a non-primary is refused by name.
	if err := p.Switchover(ctx, f.cfg.InstanceID); !errors.Is(err, ErrNotPrimary) {
		t.Fatalf("switchover on follower: err = %v, want ErrNotPrimary", err)
	}
}

// countingReconciler wraps DiscardRebuild and records invocations — the
// proof the gate FIRED, not just that the rows happen to match.
type countingReconciler struct {
	inner Reconciler
	calls atomic.Int64
}

func (c *countingReconciler) Reconcile(ctx context.Context, ns string, term, fork, head int64) error {
	c.calls.Add(1)
	return c.inner.Reconcile(ctx, ns, term, fork, head)
}

// TestRejoinGateDiscardsForkedSuffix manufactures a REAL forked suffix: the
// directory promotes B failover-style (no drain) while A's door is still
// open, and the test keeps writing through A until the demotion slams it —
// every row acked in that window exists only on A's old timeline. A's gate
// must detect head > fork, reconcile (v1 DiscardRebuild), and re-seed from
// B; both members end IDENTICAL to B's timeline, forked rows gone.
func TestRejoinGateDiscardsForkedSuffix(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	recA := &countingReconciler{}
	a := r.member("a", func(cfg *Config) {
		cfg.HeartbeatInterval = 200 * time.Millisecond // widen the fork window
		recA.inner = DiscardRebuild{Engine: cfg.Engine}
		cfg.Reconcile = recA
	})

	b := r.member("b")

	// Elect a leader; force it to be A for a deterministic script (promote
	// A explicitly — the CAS is the same one the reaper uses).
	if _, err := r.cli.Promote(ctx, r.group, a.cfg.InstanceID, "test: seed leader", nil); err != nil {
		t.Fatalf("seed promote: %v", err)
	}

	await(t, "A leads", 5*time.Second, func() bool { return a.Role() == RolePrimary })

	var produced int64
	appendN := func(n *Node, count int) int64 {
		var ok int64
		for j := 0; j < count; j++ {
			if _, err := n.Append(ctx, ns, []types.Record{{"i": produced + int64(j)}}); err != nil {
				break
			}

			ok++
		}

		produced += ok
		return ok
	}

	appendN(a, 100)
	await(t, "B converges pre-fork", 10*time.Second, func() bool {
		h, _ := b.eng.Head(ctx, ns)
		return h == produced
	})

	r.awaitPositionOnFile(t, b.cfg.InstanceID, ns)

	// FAILOVER-STYLE promotion: the directory flips leadership with NO
	// drain. A's door is still open — it does not know yet.
	if _, err := r.cli.Promote(ctx, r.group, b.cfg.InstanceID, "test: failover, no drain", nil); err != nil {
		t.Fatalf("failover promote: %v", err)
	}

	// Hammer A's open door until the demotion slams it: everything acked
	// here lands beyond the LEDGER's recorded fork point. (Some of it may
	// legitimately survive — B's still-running follower absorbs rows until
	// the fence — so the oracle is convergence + gate-fired + row identity,
	// never a predicted count.)
	var forked int64
	for i := 0; i < 10_000; i++ {
		if n := appendN(a, 1); n == 0 {
			break
		}

		forked++
	}

	if forked == 0 {
		t.Fatal("no forked rows manufactured — demotion outran the writer (widen the heartbeat interval)")
	}

	// B leads; write the new timeline forward.
	await(t, "B leads", 5*time.Second, func() bool { return b.Role() == RolePrimary && b.Door() == door.Open })
	appendN(b, 50)

	// A's gate must fire: its head exceeds the ledger fork point (B's marks
	// at CAS time), whatever B absorbed afterwards.
	await(t, "gate fired on A", 10*time.Second, func() bool { return recA.calls.Load() > 0 })

	// A re-seeds to B's timeline: equal heads, identical rows.
	var truth int64
	await(t, "A re-seeded to B's timeline", 20*time.Second, func() bool {
		ha, _ := a.eng.Head(ctx, ns)
		hb, _ := b.eng.Head(ctx, ns)
		truth = hb
		return ha == hb && hb >= 150 // >= pre-fork 100 + 50 new-timeline rows
	})

	ra, _ := a.eng.Read(ctx, ns, 0, truth)
	rb, _ := b.eng.Read(ctx, ns, 0, truth)
	if len(ra.Records) != len(rb.Records) {
		t.Fatalf("row counts diverge: A %d, B %d", len(ra.Records), len(rb.Records))
	}

	for i := range ra.Records {
		if ra.Records[i]["i"] != rb.Records[i]["i"] {
			t.Fatalf("row %d diverges: A %v, B %v", i, ra.Records[i]["i"], rb.Records[i]["i"])
		}
	}
}

// ─── RFC-0020: resource telemetry on the heartbeat ─────────────────────────

// fakeResourcesCollector is a resources.Collector test double: Latest
// answers whatever was last set, so a test can control freshness exactly.
type fakeResourcesCollector struct {
	sample resources.Resources
	ok     bool
}

func (f *fakeResourcesCollector) Latest() (resources.Resources, bool) { return f.sample, f.ok }

// bareNode builds a Node directly around a fresh engine, bypassing New and
// Start — buildHeartbeat needs neither a directory nor a running
// conductor, and this keeps the resource-omission oracle fast and focused
// (TestNodeLifecycle's full rig, above, is for the composition story).
func bareNode(t *testing.T, heartbeatInterval time.Duration) *Node {
	t.Helper()

	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	eng, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		t.Fatalf("engine: %v", err)
	}

	t.Cleanup(func() { _ = eng.Close() })

	nodeConfig := Config{HeartbeatInterval: heartbeatInterval, ResourceSampleInterval: heartbeatInterval, MarksCap: 64, AppendedCap: 512, UpdatesCap: 512}
	return &Node{cfg: nodeConfig, log: quiet, eng: eng, reportedHeads: map[string]int64{},
		ackedUpdates: map[string]updateBaseline{}, pendingUpdates: map[string]updateBaseline{},
		owedTombstones: map[string]struct{}{}, pendingTombstones: map[string]struct{}{},
		sampledUpdateHeads: map[string]int64{}, updateWaitSince: map[string]uint64{},
		updatesEpoch: processEpoch()}
}

// TestBuildHeartbeatOmitsStaleResources: a sample stamped older than
// staleAfter (three sample intervals) is omitted from the heartbeat and
// the beat still goes out — proves I-2 and S4. A fresh sample IS
// attached, proving the omission is about staleness, not a wiring bug.
func TestBuildHeartbeatOmitsStaleResources(t *testing.T) {
	n := bareNode(t, 2*time.Second)
	ctx := context.Background()

	n.resources = &fakeResourcesCollector{
		ok:     true,
		sample: resources.Resources{SampledAt: time.Now().Add(-10 * time.Second), Platform: "linux", CPUPercentCore: 9},
	}

	hb, err := n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("buildHeartbeat: %v", err)
	}

	if hb.Resources != nil {
		t.Fatalf("resources = %+v, want omitted (sample is 10s old against a 2s interval, staleAfter 6s)", hb.Resources)
	}

	n.resources = &fakeResourcesCollector{
		ok:     true,
		sample: resources.Resources{SampledAt: time.Now(), Platform: "linux", CPUPercentCore: 5},
	}

	hb, err = n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("buildHeartbeat: %v", err)
	}

	if hb.Resources == nil || hb.Resources.CPUPercentCore != 5 {
		t.Fatalf("resources = %+v, want the fresh sample attached", hb.Resources)
	}
}

// TestBuildHeartbeatBeatsWithoutACollector: buildHeartbeat itself never
// blocks or errors when the collector has published nothing yet (a
// freshly started member) or is unset entirely — a heartbeat must go out
// either way. (The directory half of I-4, a heartbeat with no block being
// ACCEPTED, is TestHeartbeatWithoutResourcesAccepted in
// cluster/pkg/postgres.)
func TestBuildHeartbeatBeatsWithoutACollector(t *testing.T) {
	ctx := context.Background()

	published := bareNode(t, 2*time.Second)
	published.resources = &fakeResourcesCollector{ok: false}
	hb, err := published.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("buildHeartbeat (collector with no sample yet): %v", err)
	}

	if hb.Resources != nil {
		t.Fatalf("resources = %+v, want nil (Latest reported none)", hb.Resources)
	}

	unset := bareNode(t, 2*time.Second) // n.resources left nil, as an older build would build it
	hb, err = unset.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("buildHeartbeat (no collector configured): %v", err)
	}

	if hb.Resources != nil {
		t.Fatalf("resources = %+v, want nil (no collector configured)", hb.Resources)
	}
}

// ─── the read-rate meter rides the heartbeat ───────────────────────

// TestBuildHeartbeatCarriesReadTotals pins the wiring: a Node with
// Config.Reads set carries ITS running counts on the beat.
func TestBuildHeartbeatCarriesReadTotals(t *testing.T) {
	n := bareNode(t, 2*time.Second)
	n.cfg.Reads = &ReadMeter{}
	n.cfg.Reads.Record(3)
	n.cfg.Reads.Record(0)
	n.cfg.Reads.Record(7)

	hb, err := n.buildHeartbeat(context.Background())
	if err != nil {
		t.Fatalf("buildHeartbeat: %v", err)
	}

	if hb.ReadRequestsTotal != 3 {
		t.Fatalf("hb.ReadRequestsTotal = %d, want 3", hb.ReadRequestsTotal)
	}
	if hb.ReadRowsTotal != 10 {
		t.Fatalf("hb.ReadRowsTotal = %d, want 10", hb.ReadRowsTotal)
	}
}

// TestBuildHeartbeatReadTotalsZeroWithoutAMeter pins Config.Reads' own
// zero value: a Node that never wires one up (nil, the field's default)
// sends zero — never a nil-pointer panic.
func TestBuildHeartbeatReadTotalsZeroWithoutAMeter(t *testing.T) {
	n := bareNode(t, 2*time.Second) // n.cfg.Reads left nil

	hb, err := n.buildHeartbeat(context.Background())
	if err != nil {
		t.Fatalf("buildHeartbeat: %v", err)
	}

	if hb.ReadRequestsTotal != 0 || hb.ReadRowsTotal != 0 {
		t.Fatalf("hb totals = (%d, %d), want (0, 0)", hb.ReadRequestsTotal, hb.ReadRowsTotal)
	}
}

// TestStatusReportsReadTotals pins Status()'s own mirror of Config.Reads —
// exercised on a Node built through New (bareNode skips door/lease setup,
// which Status reads).
func TestStatusReportsReadTotals(t *testing.T) {
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	eng, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	reads := &ReadMeter{}
	reads.Record(4)
	reads.Record(6)

	n, err := New(Config{
		GroupID: "g", InstanceID: "i", Engine: eng,
		Directory: directory.New("http://unused.invalid", "", nil),
		Reads:     reads,
	})
	if err != nil {
		t.Fatalf("new node: %v", err)
	}

	st := n.Status()
	if st.ReadRequestsTotal != 2 || st.ReadRowsTotal != 10 {
		t.Fatalf("Status() = (%d, %d), want (2, 10)", st.ReadRequestsTotal, st.ReadRowsTotal)
	}
}
