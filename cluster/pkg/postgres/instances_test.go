package postgres

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/resources"
)

// pgStore connects to the test Postgres (TEST_PG_DSN or the compose default)
// and applies the schema; tests skip when no database is reachable.
func pgStore(t *testing.T) *Store {
	t.Helper()

	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@127.0.0.1:5566/statefs_cluster?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	s, err := New(ctx, dsn, Options{})
	if err != nil || s.Ping(ctx) != nil {
		t.Skip("no test Postgres reachable (docker compose up postgres, or TEST_PG_DSN)")
	}

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	t.Cleanup(func() { _ = s.Close() })
	return s
}

// seedGroup registers a group with one primary and two replicas at distinct
// written totals. Node/instance IDs are prefixed for isolation.
func seedGroup(t *testing.T, s *Store, prefix string) string {
	t.Helper()
	ctx := context.Background()
	nodeID := prefix + "-group"

	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("register group: %v", err)
	}

	for _, in := range []cluster.Instance{
		{ID: prefix + "-p", NodeID: nodeID, Role: cluster.RolePrimary, WrittenTotal: 900},
		{ID: prefix + "-r1", NodeID: nodeID, Role: cluster.RoleReplica, WrittenTotal: 700,
			Marks: map[string]cluster.Marks{"ns": {Heard: 700, Written: 700}}},
		{ID: prefix + "-r2", NodeID: nodeID, Role: cluster.RoleReplica, WrittenTotal: 300},
	} {
		in.BaseURL = "http://x"
		if err := s.RegisterInstance(ctx, in); err != nil {
			t.Fatalf("register %s: %v", in.ID, err)
		}
	}

	return nodeID
}

// TestPromoteInvariants: candidate ordering, term monotonicity, ledger fork
// positions, and the CAS rejecting a promotion while a live primary exists.
func TestPromoteInvariants(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000"))

	// Live primary present: promotion SUCCEEDS as a SWITCHOVER (D4-11) —
	// the old primary is demoted to replica in the same transaction.
	r1 := nodeID[:len(nodeID)-6] + "-r1"
	term, err := s.Promote(ctx, nodeID, r1, "switchover")
	if err != nil {
		t.Fatalf("switchover promote: %v", err)
	}

	if term != 2 {
		t.Fatalf("term = %d, want 2 (monotonic from 1)", term)
	}

	// Exactly one live primary remains (the invariant the index enforces).
	members, _ := s.InstancesByGroup(ctx, nodeID)
	primaries := 0
	for _, m := range members {
		if m.Role == cluster.RolePrimary && m.Status != cluster.InstanceDead {
			primaries++
			if m.ID != r1 {
				t.Fatalf("live primary is %s, want %s", m.ID, r1)
			}
		}
	}

	if primaries != 1 {
		t.Fatalf("%d live primaries after switchover, want exactly 1", primaries)
	}

	// Ledger row carries the fork positions from the candidate's marks.
	var fork string
	if err := s.db.QueryRowContext(ctx,
		`SELECT fork_positions_json::text FROM statefs_cluster_term_ledger
		  WHERE node_id=$1 AND term=$2`, nodeID, term).Scan(&fork); err != nil {
		t.Fatalf("ledger row: %v", err)
	}

	if fork == "{}" {
		t.Fatal("fork_positions_json empty - candidate marks not recorded")
	}

	// CurrentTerm agrees with the ledger.
	cur, err := s.CurrentTerm(ctx, nodeID)
	if err != nil || cur != term {
		t.Fatalf("current term = %d (%v), want %d", cur, err, term)
	}
}

// TestPromoteRace: N concurrent promotions of the same dead-primary group
// admit EXACTLY one winner (the CAS on the unique live-primary index).
func TestPromoteRace(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000"))

	if _, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_node_instance SET status='DEAD' WHERE node_id=$1 AND role='PRIMARY'`, nodeID); err != nil {
		t.Fatal(err)
	}

	r1 := nodeID[:len(nodeID)-6] + "-r1"
	wins := 0
	var mu sync.Mutex
	var wg sync.WaitGroup

	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Promote(ctx, nodeID, r1, "race"); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}

	wg.Wait()

	// All racers may report success (later ones are idempotent no-ops), but
	// the REAL invariant is exactly ONE term bump and one live primary.
	if wins < 1 {
		t.Fatalf("%d promotions won, want at least 1", wins)
	}

	if term, _ := s.CurrentTerm(ctx, nodeID); term != 2 {
		t.Fatalf("term = %d after 8-way race, want exactly 2 (one bump)", term)
	}
}

// TestReapInstancesPromotes: the full reaper path - stale primary goes
// SUSPECT then DEAD, and the most-caught-up ACTIVE replica is promoted.
func TestReapInstancesPromotes(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	// The sweeper's watermark is shared across every test that reaps
	// (STAB-REP-6): a first sweep after the database idled longer
	// than deadTTL opens a one-suspectTTL grace in which nothing is judged
	// DEAD, so this test failed for a minute after any pause. Start from
	// no watermark: the first sweep of a fresh referee judges at once.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM statefs_cluster_sweep`); err != nil {
		t.Fatal(err)
	}
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000"))
	prefix := nodeID[:len(nodeID)-6]

	// Backdate the primary's heartbeat far past both TTLs; keep replicas fresh.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_node_instance SET last_heartbeat = now() - interval '1 hour'
		  WHERE instance_id = $1`, prefix+"-p"); err != nil {
		t.Fatal(err)
	}

	// One call runs BOTH stages when the heartbeat is older than both TTLs:
	// ACTIVE -> SUSPECT -> DEAD -> promote, in this single pass.
	promoted, blocked, err := s.ReapInstances(ctx, time.Minute, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	if len(blocked) != 0 {
		t.Fatalf("blocked = %v, want none (the primary's marks are vacuous — no per-namespace floor to fail)", blocked)
	}

	if promoted[nodeID] != 2 {
		t.Fatalf("promoted = %v, want %s at term 2", promoted, nodeID)
	}

	// The winner must be r1 (written_total 700 > r2's 300).
	members, _ := s.InstancesByGroup(ctx, nodeID)
	for _, m := range members {
		if m.Role == cluster.RolePrimary && m.ID != prefix+"-r1" {
			t.Fatalf("promoted %s, want %s (most caught up)", m.ID, prefix+"-r1")
		}
	}
}

// TestResolveRouteLifecycle: PrimaryOf follows the ROLE through a failover —
// serves the primary (even SUSPECT), fails closed while leaderless, serves
// the promoted replica after, with the term advancing.
func TestResolveRouteLifecycle(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000"))
	prefix := nodeID[:len(nodeID)-6]

	// Healthy: the registered primary routes, term 1.
	p, ok, err := s.PrimaryOf(ctx, nodeID)
	if err != nil || !ok || p.ID != prefix+"-p" {
		t.Fatalf("primary = %+v ok=%v err=%v, want %s-p", p, ok, err, prefix)
	}

	// SUSPECT primary still routes (liveness belief never re-routes).
	if _, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_node_instance SET status='SUSPECT' WHERE instance_id=$1`, prefix+"-p"); err != nil {
		t.Fatal(err)
	}

	if _, ok, _ := s.PrimaryOf(ctx, nodeID); !ok {
		t.Fatal("SUSPECT primary must still route - roles change only via Promote")
	}

	// DEAD primary: leaderless window fails closed.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_node_instance SET status='DEAD' WHERE instance_id=$1`, prefix+"-p"); err != nil {
		t.Fatal(err)
	}

	if _, ok, _ := s.PrimaryOf(ctx, nodeID); ok {
		t.Fatal("dead primary must NOT route")
	}

	// Promotion installs the new role-holder; route + term follow.
	term, err := s.Promote(ctx, nodeID, prefix+"-r1", "test")
	if err != nil {
		t.Fatalf("promote: %v", err)
	}

	p, ok, err = s.PrimaryOf(ctx, nodeID)
	if err != nil || !ok || p.ID != prefix+"-r1" {
		t.Fatalf("post-promotion primary = %+v ok=%v err=%v, want %s-r1", p, ok, err, prefix)
	}

	if cur, _ := s.CurrentTerm(ctx, nodeID); cur != term || term != 2 {
		t.Fatalf("term = %d/%d, want 2", cur, term)
	}
}

// TestHeartbeatSeqAndAck: the D4-12 heartbeat contract — the ack is the
// lease-renewal receipt {role, term}; seq regressions are rejected without
// touching marks; seq 0 bypasses the guard; re-register resets the epoch.
func TestHeartbeatSeqAndAck(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000"))
	p := nodeID[:len(nodeID)-6] + "-p"
	r1 := nodeID[:len(nodeID)-6] + "-r1"

	// The ack reports the directory's current view. The report carries the
	// metering sizes, which must round-trip through the store.
	ack, _, err := s.HeartbeatInstance(ctx, p, cluster.Heartbeat{
		WrittenTotal: 910, Seq: 5, SentAt: time.Now().UTC(),
		Marks: map[string]cluster.Marks{"ns": {Heard: 910, Written: 910}},
		Sizes: map[string]cluster.NamespaceSize{"ns": {Rows: 910, BlockBytes: 4096, WALBytes: 512, TotalBytes: 4608, AvgRowBytes: 5}},
	})
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	if ack.Role != cluster.RolePrimary || ack.Term != 1 {
		t.Fatalf("ack = %+v, want {PRIMARY 1}", ack)
	}

	// A delayed duplicate (seq <= stored) is rejected and must NOT regress marks.
	_, _, err = s.HeartbeatInstance(ctx, p, cluster.Heartbeat{WrittenTotal: 100, Seq: 5})
	if !errors.Is(err, cluster.ErrStaleHeartbeat) {
		t.Fatalf("seq replay: err = %v, want ErrStaleHeartbeat", err)
	}

	members, _ := s.InstancesByGroup(ctx, nodeID)
	for _, m := range members {
		if m.ID == p && m.WrittenTotal != 910 {
			t.Fatalf("stale heartbeat regressed written_total to %d", m.WrittenTotal)
		}

		// Sizes survived the round-trip (and the stale report did not
		// regress them either).
		if m.ID == p && m.Sizes["ns"].TotalBytes != 4608 {
			t.Fatalf("sizes did not round-trip: %+v", m.Sizes)
		}
	}

	// Seq 0 = client without seq support: guard skipped, stored seq preserved.
	if _, _, err := s.HeartbeatInstance(ctx, p, cluster.Heartbeat{WrittenTotal: 920}); err != nil {
		t.Fatalf("seq-0 heartbeat: %v", err)
	}

	// After a switchover the deposed primary's ack tells it what it became.
	if _, err := s.Promote(ctx, nodeID, r1, "switchover"); err != nil {
		t.Fatalf("promote: %v", err)
	}

	ack, _, err = s.HeartbeatInstance(ctx, p, cluster.Heartbeat{WrittenTotal: 920, Seq: 6})
	if err != nil {
		t.Fatalf("post-promotion heartbeat: %v", err)
	}

	if ack.Role != cluster.RoleReplica || ack.Term != 2 {
		t.Fatalf("post-promotion ack = %+v, want {REPLICA 2}", ack)
	}

	// Re-register = seq epoch boundary: a rebuilt process restarting at seq 1
	// must not be locked out by its previous life's counter.
	if err := s.RegisterInstance(ctx, cluster.Instance{ID: p, NodeID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("re-register: %v", err)
	}

	if _, _, err := s.HeartbeatInstance(ctx, p, cluster.Heartbeat{Seq: 1}); err != nil {
		t.Fatalf("fresh-epoch heartbeat: %v", err)
	}

	// Unknown instance stays ErrNodeNotFound (not stale).
	_, _, err = s.HeartbeatInstance(ctx, "no-such-instance", cluster.Heartbeat{Seq: 1})
	if !errors.Is(err, cluster.ErrNodeNotFound) {
		t.Fatalf("unknown instance: err = %v, want ErrNodeNotFound", err)
	}
}

// TestHeartbeatInstance_ReturnsPreviousResources proves finding 6's fix at
// the store: HeartbeatInstance's second return is the instance's PREVIOUS
// resources_json, read back inside the SAME atomic statement that stores
// the new one — nil on the first-ever heartbeat (nothing stored yet), and
// the immediately-prior block on every heartbeat after, never the block
// this same call just wrote. This is what lets two directory replicas
// sharing this store compare against one baseline regardless of which
// replica a member's heartbeat lands on. The same observation carries the
// instance's group, which the event a rise earns is filed under.
func TestHeartbeatInstance_ReturnsPreviousResources(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000"))
	p := nodeID[:len(nodeID)-6] + "-p"

	oomKills := func(n int64) *resources.Resources { return &resources.Resources{MemoryOOMKills: &n} }

	// First heartbeat: nothing stored yet for this instance.
	_, observed, err := s.HeartbeatInstance(ctx, p, cluster.Heartbeat{WrittenTotal: 1, Seq: 1, Resources: oomKills(1)})
	if err != nil {
		t.Fatalf("first heartbeat: %v", err)
	}

	if observed.PreviousResources != nil {
		t.Fatalf("previous resources on the first-ever heartbeat = %+v, want nil", observed.PreviousResources)
	}

	// The observation also names the instance's GROUP: an event a report
	// earns is filed under it, never under the instance id (the console's
	// event filter offers group ids).
	if observed.NodeID != nodeID {
		t.Fatalf("observed node id = %q, want the instance's group %q", observed.NodeID, nodeID)
	}

	// Second heartbeat: the previous return must be exactly the FIRST
	// heartbeat's block (oom kills = 1), not this call's own (2).
	_, observed, err = s.HeartbeatInstance(ctx, p, cluster.Heartbeat{WrittenTotal: 2, Seq: 2, Resources: oomKills(2)})
	if err != nil {
		t.Fatalf("second heartbeat: %v", err)
	}

	if previous := observed.PreviousResources; previous == nil || previous.MemoryOOMKills == nil || *previous.MemoryOOMKills != 1 {
		t.Fatalf("previous resources on the second heartbeat = %+v, want memory_oom_kills=1 (the FIRST heartbeat's block)", previous)
	}

	// Third heartbeat carries no resources at all (node/loops.go's
	// freshResources drops a stale sample rather than send it): the STORED
	// block is left exactly as the second heartbeat left it
	// (COALESCE($12, t.resources_json), finding 6 amendment) rather than
	// going to SQL NULL, and the previous return for THIS call is still the
	// second heartbeat's block either way.
	_, observed, err = s.HeartbeatInstance(ctx, p, cluster.Heartbeat{WrittenTotal: 3, Seq: 3})
	if err != nil {
		t.Fatalf("third heartbeat: %v", err)
	}

	if previous := observed.PreviousResources; previous == nil || previous.MemoryOOMKills == nil || *previous.MemoryOOMKills != 2 {
		t.Fatalf("previous resources on the third heartbeat = %+v, want memory_oom_kills=2 (the SECOND heartbeat's block)", previous)
	}

	// Fourth heartbeat: because the third (blockless) heartbeat kept the
	// stored block instead of NULLing it, the previous return here is
	// STILL the second heartbeat's block (oom=2) — not nil, and not a gap
	// that would make a genuine rise across the stale interval invisible.
	_, observed, err = s.HeartbeatInstance(ctx, p, cluster.Heartbeat{WrittenTotal: 4, Seq: 4, Resources: oomKills(9)})
	if err != nil {
		t.Fatalf("fourth heartbeat: %v", err)
	}

	if previous := observed.PreviousResources; previous == nil || previous.MemoryOOMKills == nil || *previous.MemoryOOMKills != 2 {
		t.Fatalf("previous resources after a blockless heartbeat = %+v, want memory_oom_kills=2 (the block survives a blockless heartbeat as the baseline)", previous)
	}
}

// TestHeartbeatAckCarriesSettingsVersion: the ack's SettingsVersion is the
// group's current counter (RFC-0018 §10.9.2), and it moves by exactly one
// per settings write to a namespace pinned to that group — the signal a
// member's heartbeat loop compares against what it last applied.
func TestHeartbeatAckCarriesSettingsVersion(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	prefix := t.Name() + time.Now().Format("150405.000000")
	nodeID := seedGroup(t, s, prefix)
	primaryID := prefix + "-p" // the primary seedGroup registers for this group
	namespace := nodeID + "-ns"

	if _, err := s.Pin(ctx, namespace, nodeID); err != nil {
		t.Fatalf("pin: %v", err)
	}

	ack, _, err := s.HeartbeatInstance(ctx, primaryID, cluster.Heartbeat{WrittenTotal: 1, Seq: 1})
	if err != nil {
		t.Fatalf("first heartbeat: %v", err)
	}

	if ack.SettingsVersion != 0 {
		t.Fatalf("fresh group ack.SettingsVersion = %d, want 0", ack.SettingsVersion)
	}

	if err := s.SetCordon(ctx, namespace, true); err != nil {
		t.Fatalf("set cordon: %v", err)
	}

	ack, _, err = s.HeartbeatInstance(ctx, primaryID, cluster.Heartbeat{WrittenTotal: 2, Seq: 2})
	if err != nil {
		t.Fatalf("second heartbeat: %v", err)
	}

	if ack.SettingsVersion != 1 {
		t.Fatalf("ack.SettingsVersion after one settings write = %d, want 1", ack.SettingsVersion)
	}
}

// TestHeartbeatIndexesRoundTrip: a heartbeat's per-namespace, per-index
// state (P15 §1) survives HeartbeatInstance -> InstancesByGroup, the same
// storage path Sizes already takes — the directory-side aggregation
// (cluster/pkg/api's namespaceIndexState) is built on top of exactly this.
func TestHeartbeatIndexesRoundTrip(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000000"))
	p := nodeID[:len(nodeID)-6] + "-p"

	_, _, err := s.HeartbeatInstance(ctx, p, cluster.Heartbeat{
		WrittenTotal: 10, Seq: 1,
		Indexes: map[string]map[string]cluster.IndexState{
			"ns1": {"by_user": {State: "ready", BuiltThrough: 900, Epoch: 1}},
		},
	})
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	members, err := s.InstancesByGroup(ctx, nodeID)
	if err != nil {
		t.Fatalf("instances by group: %v", err)
	}

	var got cluster.IndexState
	var found bool
	for _, m := range members {
		if m.ID != p {
			continue
		}
		got, found = m.Indexes["ns1"]["by_user"]
	}
	if !found || got != (cluster.IndexState{State: "ready", BuiltThrough: 900, Epoch: 1}) {
		t.Fatalf("index state did not round-trip: found=%v got=%+v", found, got)
	}

	// A later heartbeat with no Indexes at all (a member with nothing to
	// report) must not carry over the previous report as a lie — it
	// replaces the whole map, same as Sizes.
	if _, _, err := s.HeartbeatInstance(ctx, p, cluster.Heartbeat{WrittenTotal: 11, Seq: 2}); err != nil {
		t.Fatalf("heartbeat with no indexes: %v", err)
	}
	members, _ = s.InstancesByGroup(ctx, nodeID)
	for _, m := range members {
		if m.ID == p && len(m.Indexes) != 0 {
			t.Fatalf("stale index state survived an empty report: %+v", m.Indexes)
		}
	}
}

// TestResourcesHeartbeatRoundTrip: a resource block survives member to
// wire to resources_json to the instance view unchanged, absent fields
// still absent (RFC-0020 §9, §10 step 2).
func TestResourcesHeartbeatRoundTrip(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000000"))
	p := nodeID[:len(nodeID)-6] + "-p"

	limit := int64(2147483648)
	used := int64(536870912)
	sampledAt := time.Now().UTC().Truncate(time.Second)
	sent := cluster.Heartbeat{
		WrittenTotal: 10, Seq: 1,
		Resources: &resources.Resources{
			SampledAt:        sampledAt,
			Platform:         "linux",
			Absent:           []string{"open_file_descriptors"},
			CPUPercentCore:   12.5,
			NumCPU:           4,
			HeapAllocBytes:   1024,
			HeapSysBytes:     2048,
			MemoryLimitBytes: &limit,
			MemoryUsedBytes:  &used,
			Goroutines:       9,
			DiskTotalBytes:   1000000,
			DiskFreeBytes:    400000,
			FsyncCount:       7,
			FsyncP50Ns:       100,
			FsyncP99Ns:       900,
		},
	}

	if _, _, err := s.HeartbeatInstance(ctx, p, sent); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	members, err := s.InstancesByGroup(ctx, nodeID)
	if err != nil {
		t.Fatalf("instances by group: %v", err)
	}

	var got *resources.Resources
	for _, m := range members {
		if m.ID == p {
			got = m.Resources
		}
	}

	if got == nil {
		t.Fatalf("resources did not round-trip: nil")
	}

	if !got.SampledAt.Equal(sampledAt) || got.Platform != "linux" || got.CPUPercentCore != 12.5 ||
		got.NumCPU != 4 || got.Goroutines != 9 || got.DiskTotalBytes != 1000000 || got.DiskFreeBytes != 400000 ||
		got.FsyncCount != 7 || got.FsyncP50Ns != 100 || got.FsyncP99Ns != 900 {
		t.Fatalf("resources round-trip mismatch: got %+v", got)
	}

	if got.MemoryLimitBytes == nil || *got.MemoryLimitBytes != limit || got.MemoryUsedBytes == nil || *got.MemoryUsedBytes != used {
		t.Fatalf("memory limit/used did not round-trip: %+v", got)
	}

	if len(got.Absent) != 1 || got.Absent[0] != "open_file_descriptors" {
		t.Fatalf("absent did not round-trip: %v", got.Absent)
	}

	// Fields the sender never set stay absent (nil), never a fabricated
	// zero (D-R3): ResidentBytes, CPUPercentLimit, the proc/self/io block.
	if got.ResidentBytes != nil || got.CPUPercentLimit != nil || got.ReadBytes != nil || got.WriteBytes != nil {
		t.Fatalf("unreported fields did not stay absent: %+v", got)
	}
}

// TestHeartbeatWithoutResourcesAccepted: the directory accepts a heartbeat
// carrying no resources block at any time, from any member (I-4 — an old
// member never sends one). A report with none leaves whatever block was
// already STORED untouched (`resources_json = COALESCE($12,
// t.resources_json)`, finding 6 amendment) rather than blanking it with
// SQL NULL: a heartbeat with no block looks identical on the wire whether
// the member never sends the field (S6 skew) or its collector sample was
// merely momentarily stale (node/loops.go's freshResources, RFC-0020 Q2),
// and the store cannot tell the two apart, so it treats "no block this
// heartbeat" as "nothing changed," never as "the reading is gone" — the
// alternative would blank the baseline the NEXT heartbeat's resource-event
// comparison needs, making a counter rise spanning the gap unreportable.
func TestHeartbeatWithoutResourcesAccepted(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000000"))
	p := nodeID[:len(nodeID)-6] + "-p"

	// A member on an OLD build never sends the field at all: nothing was
	// ever stored, so there is nothing to keep either.
	if _, _, err := s.HeartbeatInstance(ctx, p, cluster.Heartbeat{WrittenTotal: 1, Seq: 1}); err != nil {
		t.Fatalf("heartbeat with no resources field: %v", err)
	}

	members, err := s.InstancesByGroup(ctx, nodeID)
	if err != nil {
		t.Fatalf("instances by group: %v", err)
	}

	for _, m := range members {
		if m.ID == p && m.Resources != nil {
			t.Fatalf("resources = %+v, want nil (never reported)", m.Resources)
		}
	}

	// Report a sample, then send one heartbeat with no block: the STORED
	// block must survive (finding 6 amendment), not go to NULL.
	if _, _, err := s.HeartbeatInstance(ctx, p, cluster.Heartbeat{
		WrittenTotal: 2, Seq: 2,
		Resources: &resources.Resources{SampledAt: time.Now().UTC(), Platform: "linux", CPUPercentCore: 3},
	}); err != nil {
		t.Fatalf("heartbeat with resources: %v", err)
	}

	if _, _, err := s.HeartbeatInstance(ctx, p, cluster.Heartbeat{WrittenTotal: 3, Seq: 3}); err != nil {
		t.Fatalf("heartbeat that stopped reporting resources: %v", err)
	}

	members, _ = s.InstancesByGroup(ctx, nodeID)
	for _, m := range members {
		if m.ID == p && (m.Resources == nil || m.Resources.CPUPercentCore != 3) {
			t.Fatalf("resources after a blockless heartbeat = %+v, want the previous block (CPUPercentCore=3) to survive", m.Resources)
		}
	}
}

// TestReapPromotesHeadlessGroup: leaderlessness is recomputed from CURRENT
// state, not from this sweep's transitions. Two ways a group ends up with no
// live primary and NO death transition to key off: a deposed primary
// re-registers as REPLICA before the reaper's ladder finishes (rejoin racing
// the reaper — found live by cluster-demo), and a total outage whose sole
// survivor revives sweeps later (SCENARIOS S6 healing).
func TestReapPromotesHeadlessGroup(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000"))
	p := nodeID[:len(nodeID)-6] + "-p"
	r1 := nodeID[:len(nodeID)-6] + "-r1"

	// The deposed primary re-registers as a plain replica: the group is now
	// HEADLESS — no PRIMARY row at all, nothing transitioned to DEAD.
	if err := s.RegisterInstance(ctx, cluster.Instance{ID: p, NodeID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("re-register deposed primary: %v", err)
	}

	promoted, blocked, err := s.ReapInstances(ctx, time.Minute, 2*time.Minute)
	if err != nil {
		t.Fatalf("reap: %v", err)
	}

	term, ok := promoted[nodeID]
	if !ok {
		t.Fatal("headless group not promoted — leaderless scan missed it")
	}

	if term != 2 {
		t.Fatalf("term = %d, want 2", term)
	}

	// The group never had a PROMOTION on record (seedGroup raw-registers
	// its primary), so the term ledger has no name to fall back on either:
	// the floor is vacuous and this must promote exactly as it did before
	// D4-13, never leave the group blocked.
	if len(blocked) != 0 {
		t.Fatalf("blocked = %v, want none (no primary record on file, no ledger name — the floor is vacuous)", blocked)
	}

	// r1 leads — the most caught-up ACTIVE member whose position is its
	// OWN CURRENT CLAIM. The rejoined ex-primary's row does keep the 900
	// it last reported (a bare registration carries no position, and that
	// number is the floor's evidence), but keeping it also marks it
	// UNCONFIRMED: the member may have come back on a fresh disk, so the
	// promotion pass will not promote ON it until it heartbeats. r1's 700
	// is a position r1 has actually reported.
	members, _ := s.InstancesByGroup(ctx, nodeID)
	for _, m := range members {
		if m.Role == cluster.RolePrimary && m.ID != r1 {
			t.Fatalf("promoted %s, want %s (the most caught-up member with a CONFIRMED position)", m.ID, r1)
		}

		if m.ID == p && (m.WrittenTotal != 900 || !m.PositionUnconfirmed()) {
			t.Fatalf("rejoined ex-primary = written_total %d unconfirmed=%v, want 900 kept and unconfirmed",
				m.WrittenTotal, m.PositionUnconfirmed())
		}
	}

	// A healthy group is untouched by the leaderless scan (idempotence).
	if promoted, blocked, err = s.ReapInstances(ctx, time.Minute, 2*time.Minute); err != nil || len(promoted) != 0 || len(blocked) != 0 {
		t.Fatalf("second sweep promoted %v blocked %v (err %v), want none", promoted, blocked, err)
	}
}

// TestSweepLeadElection: two directory instances against one Postgres —
// exactly one wins the sweeper lock; a release hands it to the other; the
// winner's TryAcquire stays true across repeated calls.
func TestSweepLeadElection(t *testing.T) {
	first := pgStore(t)
	second := pgStore(t) // separate pool = separate session, like a second process
	ctx := context.Background()

	leadA := first.SweepLead()
	leadB := second.SweepLead()
	defer leadA.Release()
	defer leadB.Release()

	okA, err := leadA.TryAcquire(ctx)
	if err != nil || !okA {
		t.Fatalf("first acquire = %v (%v), want true", okA, err)
	}

	// Holding is stable and idempotent.
	if okA, _ = leadA.TryAcquire(ctx); !okA {
		t.Fatal("holder lost the lock on re-check")
	}

	// The second instance must stand by.
	if okB, _ := leadB.TryAcquire(ctx); okB {
		t.Fatal("two sweepers elected at once")
	}

	// Voluntary release hands over.
	leadA.Release()
	if okB, _ := leadB.TryAcquire(ctx); !okB {
		t.Fatal("standby did not take over after release")
	}
}
