// promotionfloor_pg_test.go — D4-13's promotion freshness floor (RFC-0005
// §14, 2026-09-19) against a REAL Postgres.
//
// Why this file exists, and why it is separate from instances_test.go's
// ReapInstances tests: the floor's per-namespace comparison lives in
// cluster.FloorShortfall / cluster.ReferencePrimary (pure, unit-tested in
// cluster/pkg/cluster/promotion_test.go); what can ONLY be proven against
// a real database is that the reaper's promotion pass (ReapInstances) and
// the manual override (Promote/PromoteWithFork) actually WIRE that check
// in — the schema's marks_json/written_total columns, the CAS, and the
// term ledger's reason string are all real Postgres behavior no in-memory
// fake reproduces faithfully.
//
// Running it (namespacemove_pg_test.go's own docker line, same database):
//
//	docker run -d --rm --name statefs-floor-pg \
//	  -e POSTGRES_PASSWORD=pw -p 55433:5432 postgres:16
//	TEST_DATABASE_URL='postgres://postgres:pw@localhost:55433/postgres?sslmode=disable' \
//	  go test ./cluster/pkg/postgres/ -run 'PromotionFloor' -race -count=1
//	docker rm -f statefs-floor-pg
//
// SKIPPED unless TEST_DATABASE_URL (or the older TEST_PG_DSN) is set — no
// default DSN, via pgMoveStore (namespacemove_pg_test.go), which also
// gives every test its OWN schema so they never see each other's rows.
package postgres

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// floorFixture seeds one group with a DEAD primary and a set of replicas,
// each with an explicit per-namespace Marks map — deliberately NOT
// reusing instances_test.go's seedGroup, which only sets WrittenTotal
// (the aggregate) and leaves Marks (the per-namespace map D4-13 compares)
// empty on purpose for ITS OWN tests.
type floorFixture struct {
	t      *testing.T
	store  *Store
	ctx    context.Context
	nodeID string
}

func newFloorFixture(t *testing.T) *floorFixture {
	t.Helper()
	s := pgMoveStore(t)
	ctx := context.Background()
	nodeID := "floor-group"
	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("register group: %v", err)
	}

	return &floorFixture{t: t, store: s, ctx: ctx, nodeID: nodeID}
}

// primary registers nodeID's primary already DEAD, with the given marks —
// the "last reported before it died" state D4-13 compares candidates
// against. Skipping the SUSPECT/DEAD ladder (unlike instances_test.go's
// backdated-heartbeat style) keeps these tests focused on the floor,
// which only cares about the FINAL marks_json/written_total, never how
// the instance got to DEAD.
func (f *floorFixture) primary(id string, marks map[string]cluster.Marks) {
	f.t.Helper()
	var written int64
	for _, m := range marks {
		if m.Written > written {
			written = m.Written
		}
	}

	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: id, NodeID: f.nodeID, Role: cluster.RolePrimary, Status: cluster.InstanceActive,
		BaseURL: "http://x", WrittenTotal: written, Marks: marks,
	}); err != nil {
		f.t.Fatalf("register primary %s: %v", id, err)
	}

	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, id); err != nil {
		f.t.Fatalf("kill primary %s: %v", id, err)
	}
}

// primaryAt is like primary, but backdates last_heartbeat so several dead
// primaries can be ordered by recency (the "more than one dead ex-primary
// row" edge case).
func (f *floorFixture) primaryAt(id string, marks map[string]cluster.Marks, heartbeat time.Time) {
	f.t.Helper()
	f.primary(id, marks)
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET last_heartbeat = $2 WHERE instance_id = $1`, id, heartbeat); err != nil {
		f.t.Fatalf("backdate %s: %v", id, err)
	}
}

// replica registers an ACTIVE replica with the given marks.
func (f *floorFixture) replica(id string, marks map[string]cluster.Marks) {
	f.t.Helper()
	var written int64
	for _, m := range marks {
		if m.Written > written {
			written = m.Written
		}
	}

	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: id, NodeID: f.nodeID, Role: cluster.RoleReplica, Status: cluster.InstanceActive,
		BaseURL: "http://x", WrittenTotal: written, Marks: marks,
	}); err != nil {
		f.t.Fatalf("register replica %s: %v", id, err)
	}
}

func (f *floorFixture) reap() (map[string]int64, map[string]cluster.PromotionBlock) {
	f.t.Helper()
	promoted, blocked, err := f.store.ReapInstances(f.ctx, time.Minute, time.Minute)
	if err != nil {
		f.t.Fatalf("reap: %v", err)
	}

	return promoted, blocked
}

func (f *floorFixture) currentPrimary() (cluster.Instance, bool) {
	f.t.Helper()
	in, ok, err := f.store.PrimaryOf(f.ctx, f.nodeID)
	if err != nil {
		f.t.Fatalf("primary of: %v", err)
	}

	return in, ok
}

func marks(written int64) cluster.Marks { return cluster.Marks{Heard: written, Written: written} }

// ─── the two incident shapes ────────────────────────────────────────────

// TestPromotionFloor_EmptyReplicaNotPromoted reproduces the kind drill's
// first incident (2026-09-19): a replica the feed never reached, empty,
// promoted over a 72,000-row primary. With D4-13 it must be REFUSED —
// the group stays leaderless rather than serve total_rows: 0.
func TestPromotionFloor_EmptyReplicaNotPromoted(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(72000)})
	f.replica("empty-r", nil) // never reached by the feed

	promoted, blocked := f.reap()
	if term, ok := promoted[f.nodeID]; ok {
		t.Fatalf("empty replica was promoted at term %d, want refused", term)
	}

	b, ok := blocked[f.nodeID]
	if !ok || b.BestCandidate != "empty-r" || b.Namespace != "ns1" || b.PrimaryWritten != 72000 || b.CandidateWritten != 0 {
		t.Fatalf("blocked = %+v ok=%v, want empty-r short on ns1 (72000 vs 0)", b, ok)
	}

	if _, ok := f.currentPrimary(); ok {
		t.Fatal("group must be leaderless, not served by an empty replica")
	}
}

// TestPromotionFloor_ShortReplicaNotPromoted reproduces the second
// incident shape: 40 of 1,000 acknowledged rows behind.
func TestPromotionFloor_ShortReplicaNotPromoted(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)})
	f.replica("short-r", map[string]cluster.Marks{"ns1": marks(960)})

	promoted, blocked := f.reap()
	if term, ok := promoted[f.nodeID]; ok {
		t.Fatalf("short replica was promoted at term %d, want refused", term)
	}

	b := blocked[f.nodeID]
	if b.BestCandidate != "short-r" || b.PrimaryWritten != 1000 || b.CandidateWritten != 960 {
		t.Fatalf("blocked = %+v, want short-r 1000 vs 960", b)
	}
}

// TestPromotionFloor_CaughtUpReplicaPromoted: a replica holding at least
// what the primary last reported qualifies and leads.
func TestPromotionFloor_CaughtUpReplicaPromoted(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)})
	f.replica("caught-up", map[string]cluster.Marks{"ns1": marks(1000)})

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatal("a caught-up replica must be promoted")
	}

	if len(blocked) != 0 {
		t.Fatalf("blocked = %v, want none", blocked)
	}

	primary, ok := f.currentPrimary()
	if !ok || primary.ID != "caught-up" {
		t.Fatalf("primary = %+v ok=%v, want caught-up", primary, ok)
	}
}

// TestPromotionFloor_PrefersFreshestQualifyingCandidate: among several
// candidates, one behind and one caught up, the QUALIFYING one wins even
// though the reaper still prefers written_total DESC among qualifiers.
func TestPromotionFloor_PrefersFreshestQualifyingCandidate(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)})
	f.replica("behind", map[string]cluster.Marks{"ns1": marks(500)}) // short of the floor
	f.replica("caught-up", map[string]cluster.Marks{"ns1": marks(1000)})

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatal("a qualifying candidate must be promoted even when a behind one also exists")
	}

	primary, _ := f.currentPrimary()
	if primary.ID != "caught-up" {
		t.Fatalf("primary = %s, want caught-up", primary.ID)
	}

	if len(blocked) != 0 {
		t.Fatalf("blocked = %v, want none (a qualifying candidate was promoted)", blocked)
	}
}

// ─── edge cases ─────────────────────────────────────────────────────────

// TestPromotionFloor_FreshGroupVacuousFloor: the primary registered but
// never heartbeated marks (Marks stays nil/empty) — promote as today.
func TestPromotionFloor_FreshGroupVacuousFloor(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", nil) // never heartbeated any marks
	f.replica("r1", nil)

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatal("a vacuous floor (primary never reported marks) must not block promotion")
	}

	if len(blocked) != 0 {
		t.Fatalf("blocked = %v, want none", blocked)
	}
}

// TestPromotionFloor_NamespaceMissingFromReplicaDisqualifies: the primary
// reported a namespace the replica never mentions.
func TestPromotionFloor_NamespaceMissingFromReplicaDisqualifies(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(10), "ns2": marks(50)})
	f.replica("r1", map[string]cluster.Marks{"ns1": marks(10)}) // ns2 never mentioned

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; ok {
		t.Fatal("a replica missing a namespace the primary held must not qualify")
	}

	if blocked[f.nodeID].Namespace != "ns2" {
		t.Fatalf("blocked namespace = %q, want ns2", blocked[f.nodeID].Namespace)
	}
}

// TestPromotionFloor_NamespaceOnlyOnReplicaIgnored: extra data the
// candidate holds cannot cause loss, so it must not block it.
func TestPromotionFloor_NamespaceOnlyOnReplicaIgnored(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(10)})
	f.replica("r1", map[string]cluster.Marks{"ns1": marks(10), "ns-extra": marks(999999)})

	promoted, _ := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatal("a namespace only the replica holds must never block its promotion")
	}
}

// TestPromotionFloor_PrimaryRemovedFromRoster: once the dead primary's row
// is deregistered, the roster remembers no primary at all — the floor has
// nothing to compare against and is treated as vacuous (documented,
// accepted gap: an unprotected promotion is possible in this state, which
// is why DeregisterInstance/PurgeInstances should only ever remove a
// primary whose replicas are already known caught up).
func TestPromotionFloor_PrimaryRemovedFromRoster(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)})
	f.replica("empty-r", nil)

	removed, err := f.store.DeregisterInstance(f.ctx, "p")
	if err != nil || !removed {
		t.Fatalf("deregister dead primary: removed=%v err=%v", removed, err)
	}

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatal("with no on-file primary record, the floor is vacuous and promotion proceeds as before D4-13")
	}

	if len(blocked) != 0 {
		t.Fatalf("blocked = %v, want none (nothing on file to compare against)", blocked)
	}
}

// TestPromotionFloor_MultipleDeadPrimariesComparesMostRecent: a raw
// re-registered replacement primary (bypassing Promote) leaves two DEAD
// role=PRIMARY rows on file at once — the floor must compare against the
// one that was actually leading more recently (the schema's
// uq_instance_primary index only forbids two LIVE primaries).
func TestPromotionFloor_MultipleDeadPrimariesComparesMostRecent(t *testing.T) {
	f := newFloorFixture(t)
	older := time.Now().Add(-time.Hour)
	newer := time.Now()
	f.primaryAt("old-p", map[string]cluster.Marks{"ns1": marks(100000)}, older)
	f.primaryAt("new-p", map[string]cluster.Marks{"ns1": marks(1000)}, newer)

	// A replica caught up to the RECENT primary (1000) but nowhere near
	// the OLD one's (100000) must still qualify: old-p is stale history.
	f.replica("r1", map[string]cluster.Marks{"ns1": marks(1000)})

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatalf("replica caught up to the MOST RECENT primary must be promoted; blocked=%v", blocked)
	}
}

// TestPromotionFloor_RejoinedExPrimaryMayLeadAgain: a deposed primary that
// re-registers as a REPLICA (RegisterInstance's upsert flips its role) is
// no longer the reference primary — it is just another candidate, and if
// it is the freshest, it may be promoted back.
func TestPromotionFloor_RejoinedExPrimaryMayLeadAgain(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)})

	// p rejoins as a plain replica, holding its OWN rows (it never lost
	// its data — only its role in the roster changed via re-registration).
	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: "p", NodeID: f.nodeID, Role: cluster.RoleReplica, Status: cluster.InstanceActive,
		BaseURL: "http://x", WrittenTotal: 1000,
		Marks: map[string]cluster.Marks{"ns1": marks(1000)},
	}); err != nil {
		t.Fatalf("rejoin p: %v", err)
	}

	f.replica("far-behind", map[string]cluster.Marks{"ns1": marks(1)})

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatalf("no candidate promoted; blocked=%v", blocked)
	}

	primary, ok := f.currentPrimary()
	if !ok || primary.ID != "p" {
		t.Fatalf("primary = %+v ok=%v, want p promoted back (rejoined, freshest, holds its own rows)", primary, ok)
	}
}

// ─── the operator override ──────────────────────────────────────────────

// TestPromotionFloor_ManualOverrideStillWorks: the operator's manual
// promote (Promote/PromoteWithFork) is the escape hatch and must succeed
// on a BLOCKED group, recording that a floor was overridden.
func TestPromotionFloor_ManualOverrideStillWorks(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(72000)})
	f.replica("empty-r", nil)

	// The reaper refuses.
	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; ok {
		t.Fatal("setup invariant broken: reaper must not have promoted the empty replica")
	}
	if _, ok := blocked[f.nodeID]; !ok {
		t.Fatal("setup invariant broken: reaper must report the group as blocked")
	}

	// The operator overrides via the SAME entry point a manual/failover
	// promote uses.
	term, err := f.store.Promote(f.ctx, f.nodeID, "empty-r", "operator override: capacity emergency")
	if err != nil {
		t.Fatalf("manual override promote: %v", err)
	}

	if term != 2 {
		t.Fatalf("term = %d, want 2", term)
	}

	primary, ok := f.currentPrimary()
	if !ok || primary.ID != "empty-r" {
		t.Fatalf("primary = %+v ok=%v, want empty-r (the override)", primary, ok)
	}

	var reason string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT reason FROM statefs_cluster_term_ledger WHERE node_id=$1 AND term=$2`, f.nodeID, term).
		Scan(&reason); err != nil {
		t.Fatalf("ledger row: %v", err)
	}

	if !containsAll(reason, "operator override", "FLOOR OVERRIDDEN", "ns1", "primary_written=72000", "candidate_written=0") {
		t.Fatalf("ledger reason = %q, want it to name the override and the shortfall", reason)
	}
}

// TestPromotionFloor_SwitchoverStyleOverrideNoteEmptyWhenQualified proves
// the override note stays silent for an ordinary promotion where the
// candidate already qualifies (the common case: the reaper's own calls,
// and every graceful switchover, which already drained the candidate
// first) — the ledger reason must be recorded VERBATIM, with no
// "OVERRIDDEN" suffix appended.
func TestPromotionFloor_SwitchoverStyleOverrideNoteEmptyWhenQualified(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)})
	f.replica("caught-up", map[string]cluster.Marks{"ns1": marks(1000)})

	// status stays ACTIVE (a live primary): this exercises the
	// SWITCHOVER path through promoteOnce, not the reaper.
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status='ACTIVE' WHERE instance_id='p'`); err != nil {
		t.Fatal(err)
	}

	term, err := f.store.Promote(f.ctx, f.nodeID, "caught-up", "switchover from p")
	if err != nil {
		t.Fatalf("promote: %v", err)
	}

	var reason string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT reason FROM statefs_cluster_term_ledger WHERE node_id=$1 AND term=$2`, f.nodeID, term).
		Scan(&reason); err != nil {
		t.Fatalf("ledger row: %v", err)
	}

	if reason != "switchover from p" {
		t.Fatalf("reason = %q, want the verbatim switchover reason (candidate qualified, no override)", reason)
	}
}

func containsAll(s string, substrs ...string) bool {
	for _, sub := range substrs {
		if !strings.Contains(s, sub) {
			return false
		}
	}

	return true
}

// ─── keeping the floor's evidence (review round two, 2026-09-19) ────────
//
// The three tests below pin the three ways the floor was silently
// DEFEATED by ordinary, everyday events before this round: the ex-primary's
// process restarting, the retention backstop, and a graceful switchover.

// TestPromotionFloor_RejoinedExPrimaryKeepsItsEvidence: a crashed primary
// whose process comes back re-registers EXACTLY as node/node.go's
// register() does — role REPLICA, no marks, written_total 0. That upsert
// used to zero the row's reported position, which erased the group's only
// floor evidence and let the empty replica be promoted a heartbeat later
// (reproduced: this test fails on the pre-fix RegisterInstance). The
// registration must leave the position alone AND mark it unconfirmed —
// evidence about the past, not a claim the member has made since, so the
// row anchors the floor for everyone else while being unpromotable
// itself until it heartbeats (the promotion outcomes are
// TestPromotionFloor_WipedExPrimary* and
// TestPromotionFloor_UnconfirmedCandidateIsNotAShortfall).
func TestPromotionFloor_RejoinedExPrimaryKeepsItsEvidence(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(72000)})
	f.replica("empty-r", nil)

	// The reaper refuses while p is down.
	if _, blocked := f.reap(); len(blocked) != 1 {
		t.Fatalf("setup: blocked = %v, want the group blocked while p is down", blocked)
	}

	// p's process restarts: a bare node-style registration.
	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: "p", NodeID: f.nodeID, Role: cluster.RoleReplica, BaseURL: "http://x",
	}); err != nil {
		t.Fatalf("rejoin: %v", err)
	}

	members, err := f.store.InstancesByGroup(f.ctx, f.nodeID)
	if err != nil {
		t.Fatal(err)
	}

	for _, m := range members {
		if m.ID != "p" {
			continue
		}

		if m.WrittenTotal != 72000 || m.Marks["ns1"].Written != 72000 {
			t.Fatalf("p after re-registration = written_total %d marks %v, want its last reported position kept",
				m.WrittenTotal, m.Marks)
		}

		if !m.PositionUnconfirmed() || m.PositionKeptRole != cluster.RolePrimary {
			t.Fatalf("p kept_role = %q, want PRIMARY (kept evidence, unconfirmed until it heartbeats)", m.PositionKeptRole)
		}
	}

	// That row is still the group's reference primary even though its own
	// role now reads REPLICA and this group has no term-ledger row.
	primary, found := cluster.ReferencePrimary(members, "")
	if !found || primary.ID != "p" || primary.Marks["ns1"].Written != 72000 {
		t.Fatalf("reference primary = %+v found=%v, want p with its kept 72,000", primary, found)
	}
}

// TestPromotionFloor_CrashLoopKeepsThePrimaryStamp: a member that restarts
// TWICE before its first heartbeat lands (a crash loop) re-registers twice.
// The first re-registration stamps the kept position PRIMARY and rewrites
// the role to REPLICA; the second must not overwrite that stamp with the
// role it now reads (REPLICA), or the row stops being the reference primary
// of a group with no term-ledger row and the floor goes vacuous.
func TestPromotionFloor_CrashLoopKeepsThePrimaryStamp(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(72000)})
	f.replica("empty-r", nil)

	for restart := 1; restart <= 2; restart++ {
		if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
			ID: "p", NodeID: f.nodeID, Role: cluster.RoleReplica, BaseURL: "http://x",
		}); err != nil {
			t.Fatalf("restart %d: %v", restart, err)
		}
	}

	members, err := f.store.InstancesByGroup(f.ctx, f.nodeID)
	if err != nil {
		t.Fatal(err)
	}

	primary, found := cluster.ReferencePrimary(members, "")
	if !found || primary.ID != "p" || primary.PositionKeptRole != cluster.RolePrimary {
		t.Fatalf("reference primary = %+v found=%v, want p still stamped PRIMARY after two restarts", primary, found)
	}

	promoted, _ := f.reap()
	if len(promoted) != 0 {
		t.Fatalf("promoted = %v, want nobody: the empty replica is short and p has not confirmed its position", promoted)
	}
}

// TestPromotionFloor_LedgerNamesReferenceAfterRejoin: the ex-primary's
// re-registration flips its role to REPLICA, so the group has NO
// PRIMARY-role row at all. If it then dies again (a crash-looping node)
// the floor must still hold — the group's term ledger names it as the
// last promoted instance, and its row is still the reference.
func TestPromotionFloor_LedgerNamesReferenceAfterRejoin(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("seed", map[string]cluster.Marks{"ns1": marks(10)})
	f.replica("p", map[string]cluster.Marks{"ns1": marks(10)})

	// A real promotion, so the ledger has a row naming p.
	if _, err := f.store.Promote(f.ctx, f.nodeID, "p", "setup: install p"); err != nil {
		t.Fatalf("install p: %v", err)
	}

	// p leads, reaches 5,000 rows, dies, then its process comes back and
	// re-registers (role REPLICA — no PRIMARY-role row left on file) and
	// dies again before the sweep gets to promote it.
	if _, _, err := f.store.HeartbeatInstance(f.ctx, "p", cluster.Heartbeat{
		WrittenTotal: 5000, Seq: 1, Marks: map[string]cluster.Marks{"ns1": marks(5000)},
	}); err != nil {
		t.Fatalf("p heartbeat: %v", err)
	}

	f.replica("short-r", map[string]cluster.Marks{"ns1": marks(4000)})
	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: "p", NodeID: f.nodeID, Role: cluster.RoleReplica, BaseURL: "http://x",
	}); err != nil {
		t.Fatalf("rejoin p: %v", err)
	}

	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status='DEAD' WHERE instance_id='p'`); err != nil {
		t.Fatal(err)
	}

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; ok {
		t.Fatalf("promoted %v, want the floor held by the LEDGER's reference (no PRIMARY-role row on file)", promoted)
	}

	b := blocked[f.nodeID]
	if b.BestCandidate != "short-r" || b.PrimaryWritten != 5000 || b.CandidateWritten != 4000 {
		t.Fatalf("blocked = %+v, want short-r 5000 vs 4000 against the ledger-named ex-primary", b)
	}
}

// TestPurgeKeepsTheFloorsEvidence: the retention backstop must not delete
// the dead primary of a LEADERLESS group. Before this fix the floor
// expired at InstancePurgeTTL (15 minutes by default) and the group
// promoted the very replica it had refused, logging nothing but a routine
// purge line. Ordinary dead members are still purged, and so is the
// ex-primary once leadership is settled.
func TestPurgeKeepsTheFloorsEvidence(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(72000)})
	f.replica("empty-r", nil)
	f.replica("dead-r", map[string]cluster.Marks{"ns1": marks(5)})

	long := time.Now().UTC().Add(-20 * time.Minute)
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET last_heartbeat = $1, status = CASE
		   WHEN instance_id = 'empty-r' THEN status ELSE 'DEAD' END
		  WHERE instance_id IN ('p','dead-r')`, long); err != nil {
		t.Fatal(err)
	}

	purged, err := f.store.PurgeInstances(f.ctx, 15*time.Minute)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}

	if len(purged) != 1 || purged[0] != "dead-r" {
		t.Fatalf("purged = %v, want only dead-r (the leaderless group's dead PRIMARY is the floor's evidence)", purged)
	}

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; ok {
		t.Fatalf("promoted %v after the purge, want the floor still holding", promoted)
	}

	if b := blocked[f.nodeID]; b.BestCandidate != "empty-r" || b.PrimaryWritten != 72000 {
		t.Fatalf("blocked = %+v, want empty-r still short against p's 72000", b)
	}

	// Once leadership is settled (the operator's override), p is an
	// ordinary dead REPLICA row and the backstop reclaims it as before.
	if _, err := f.store.Promote(f.ctx, f.nodeID, "empty-r", "operator override"); err != nil {
		t.Fatalf("override: %v", err)
	}

	purged, err = f.store.PurgeInstances(f.ctx, 15*time.Minute)
	if err != nil {
		t.Fatalf("purge after promotion: %v", err)
	}

	if len(purged) != 1 || purged[0] != "p" {
		t.Fatalf("purged = %v, want p once the group has a live primary again", purged)
	}
}

// TestPromotionFloor_DrainedSwitchoverIsNotAnOverride: a graceful
// switchover (node/loops.go Switchover → drainTo → candidateHolds →
// PromoteWithFork with the TRUE drained heads) must record its reason
// VERBATIM. Both sides' heartbeat marks are up to one beat old, so under
// any write load the candidate's REPORTED position is behind the live
// leader's REPORTED position at the instant of the promotion — comparing
// those would tag every busy switchover "FLOOR OVERRIDDEN" and bury the
// real overrides. The fork positions are what the drain proved.
func TestPromotionFloor_DrainedSwitchoverIsNotAnOverride(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)})
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status='ACTIVE' WHERE instance_id='p'`); err != nil {
		t.Fatal(err)
	}

	f.replica("cand", map[string]cluster.Marks{"ns1": marks(960)}) // one beat stale

	term, err := f.store.PromoteWithFork(f.ctx, f.nodeID, "cand", "switchover from p",
		map[string]cluster.Marks{"ns1": marks(1000)}) // what drainTo proved
	if err != nil {
		t.Fatalf("switchover promote: %v", err)
	}

	var reason string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT reason FROM statefs_cluster_term_ledger WHERE node_id=$1 AND term=$2`, f.nodeID, term).
		Scan(&reason); err != nil {
		t.Fatal(err)
	}

	if reason != "switchover from p" {
		t.Fatalf("reason = %q, want the verbatim switchover reason — the drain proved the candidate holds 1000", reason)
	}
}

// TestPromotionFloor_OverrideWithoutProofStillTagged is the other half of
// the test above: an operator promoting a lagging replica past a LIVE
// primary (no drain, no fork positions) is still recorded as an override.
func TestPromotionFloor_OverrideWithoutProofStillTagged(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)})
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status='ACTIVE' WHERE instance_id='p'`); err != nil {
		t.Fatal(err)
	}

	f.replica("lagging", map[string]cluster.Marks{"ns1": marks(10)})

	term, err := f.store.Promote(f.ctx, f.nodeID, "lagging", "operator: yank")
	if err != nil {
		t.Fatalf("promote: %v", err)
	}

	var reason string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT reason FROM statefs_cluster_term_ledger WHERE node_id=$1 AND term=$2`, f.nodeID, term).
		Scan(&reason); err != nil {
		t.Fatal(err)
	}

	if !containsAll(reason, "operator: yank", "FLOOR OVERRIDDEN", "primary_written=1000", "candidate_written=10") {
		t.Fatalf("reason = %q, want an override with nothing proving the candidate holds anything", reason)
	}
}

// TestPromotionFloor_ConcurrentOverrideWithLedgerFallback races the ONE
// path D4-13 added inside the SERIALIZABLE promotion transaction that is
// not a single-row read: the term-ledger lookup that names the reference
// primary when a re-registration left no PRIMARY-role row. Concurrent
// promotions insert into that same ledger, so if this read were going to
// turn routine races into 40001 storms, it would show here. The invariant
// is the pre-existing one (TestPromoteRace): exactly ONE term bump.
func TestPromotionFloor_ConcurrentOverrideWithLedgerFallback(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("seed", map[string]cluster.Marks{"ns1": marks(10)})
	f.replica("p", map[string]cluster.Marks{"ns1": marks(10)})
	if _, err := f.store.Promote(f.ctx, f.nodeID, "p", "setup: install p"); err != nil {
		t.Fatalf("install p: %v", err)
	}

	// p dies at 5,000 rows, its process re-registers (role REPLICA — no
	// PRIMARY-role row left), then dies again: the ledger is the only
	// name for the reference primary from here on.
	if _, _, err := f.store.HeartbeatInstance(f.ctx, "p", cluster.Heartbeat{
		WrittenTotal: 5000, Seq: 1, Marks: map[string]cluster.Marks{"ns1": marks(5000)},
	}); err != nil {
		t.Fatalf("p heartbeat: %v", err)
	}

	f.replica("short-r", map[string]cluster.Marks{"ns1": marks(4000)})
	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: "p", NodeID: f.nodeID, Role: cluster.RoleReplica, BaseURL: "http://x",
	}); err != nil {
		t.Fatalf("rejoin p: %v", err)
	}

	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status='DEAD' WHERE instance_id='p'`); err != nil {
		t.Fatal(err)
	}

	before, err := f.store.CurrentTerm(f.ctx, f.nodeID)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.store.Promote(f.ctx, f.nodeID, "short-r", "operator override: race")
		}()
	}

	wg.Wait()
	after, err := f.store.CurrentTerm(f.ctx, f.nodeID)
	if err != nil {
		t.Fatal(err)
	}

	if after != before+1 {
		t.Fatalf("term %d -> %d, want exactly one bump under an 8-way override race", before, after)
	}

	var reason string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT reason FROM statefs_cluster_term_ledger WHERE node_id=$1 AND term=$2`, f.nodeID, after).
		Scan(&reason); err != nil {
		t.Fatalf("ledger row: %v", err)
	}

	if !containsAll(reason, "FLOOR OVERRIDDEN", "primary_written=5000", "candidate_written=4000") {
		t.Fatalf("reason = %q, want the ledger-named reference primary's shortfall recorded", reason)
	}
}

// ─── a kept position is EVIDENCE, not a claim ──────
//
// The four tests below pin the rule that keeps "the registration keeps the
// row's position" from trading one wrong promotion for another. The
// scenario throughout: the primary died AND lost its disk (PVC gone, node
// replaced), so the member that comes back holds NOTHING while its row
// still carries the 72,000 it last reported.

// wipedRejoin re-registers id exactly as node/node.go's register does
// after a restart: role REPLICA, no marks, no written_total.
func (f *floorFixture) wipedRejoin(id string) {
	f.t.Helper()
	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: id, NodeID: f.nodeID, Role: cluster.RoleReplica, BaseURL: "http://x",
	}); err != nil {
		f.t.Fatalf("rejoin %s: %v", id, err)
	}
}

// TestPromotionFloor_WipedExPrimaryNotPromotedBeforeItsFirstHeartbeat is
// the defect this rule exists for: the emptied ex-primary ranks FIRST by
// written_total (72,000 kept) and is its own reference primary, so without
// the unconfirmed flag it clears the floor against itself and takes
// leadership from a replica that demonstrably holds all 72,000 rows.
func TestPromotionFloor_WipedExPrimaryNotPromotedBeforeItsFirstHeartbeat(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(72000)})
	f.replica("caught-up-r", map[string]cluster.Marks{"ns1": marks(72000)})

	// written_total is the UNCAPPED aggregate while marks are capped at
	// MarksCap (node/loops.go buildHeartbeat), so a leader legitimately
	// reports a higher total than its listed namespaces add up to. Set it
	// here so the ex-primary ranks STRICTLY FIRST among candidates —
	// otherwise this test would pass on candidate ordering alone and prove
	// nothing about the unconfirmed-position skip.
	f.setWrittenTotal("p", 100000)
	f.wipedRejoin("p")

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatalf("nothing promoted; blocked=%v — the caught-up replica clears the floor and must lead", blocked)
	}

	primary, ok := f.currentPrimary()
	if !ok || primary.ID != "caught-up-r" {
		t.Fatalf("primary = %+v ok=%v, want caught-up-r — never the ex-primary on an unconfirmed position", primary, ok)
	}

	if len(blocked) != 0 {
		t.Fatalf("blocked = %v, want none", blocked)
	}
}

// TestPromotionFloor_UnconfirmedCandidateIsNotAShortfall: with no other
// qualifying candidate the group stays leaderless, and the block names the
// SHORT REPLICA — never the ex-primary, whose position is simply not yet
// confirmed ("awaiting its first heartbeat" is not a floor shortfall).
// Its heartbeat then clears the flag and the normal heal proceeds.
func TestPromotionFloor_UnconfirmedCandidateIsNotAShortfall(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(72000)})
	f.replica("empty-r", nil)
	f.wipedRejoin("p")

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; ok {
		t.Fatalf("promoted %v, want nobody (the only confirmed candidate is empty)", promoted)
	}

	b, ok := blocked[f.nodeID]
	if !ok || b.BestCandidate != "empty-r" || b.PrimaryWritten != 72000 {
		t.Fatalf("blocked = %+v ok=%v, want empty-r short against p's 72000", b, ok)
	}

	// The ex-primary heartbeats its real position: the flag clears and the
	// next sweep promotes it back — the normal heal, unchanged.
	if _, _, err := f.store.HeartbeatInstance(f.ctx, "p", cluster.Heartbeat{
		WrittenTotal: 72000, Seq: 1, Marks: map[string]cluster.Marks{"ns1": marks(72000)},
	}); err != nil {
		t.Fatalf("p heartbeat: %v", err)
	}

	promoted, blocked = f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatalf("nothing promoted after the ex-primary confirmed its position; blocked=%v", blocked)
	}

	primary, _ := f.currentPrimary()
	if primary.ID != "p" {
		t.Fatalf("primary = %s, want p back", primary.ID)
	}
}

// TestPromotionFloor_WipedExPrimaryConfirmsEmpty: the honest bad case —
// the ex-primary heartbeats 0 (its disk really is gone) while a replica
// holds all 72,000. The reference primary is that same row, whose marks
// are now EMPTY, so the floor is vacuous: the outcome must be the replica
// leading. Not a deadlock, and not the empty member.
func TestPromotionFloor_WipedExPrimaryConfirmsEmpty(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(72000)})
	f.replica("holds-r", map[string]cluster.Marks{"ns1": marks(72000)})
	f.wipedRejoin("p")

	// An empty engine reports no marks at all (node/loops.go buildHeartbeat
	// iterates the namespaces it holds — none).
	if _, _, err := f.store.HeartbeatInstance(f.ctx, "p", cluster.Heartbeat{WrittenTotal: 0, Seq: 1}); err != nil {
		t.Fatalf("p heartbeat: %v", err)
	}

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatalf("nothing promoted; blocked=%v — a vacuous floor must never deadlock the group", blocked)
	}

	primary, ok := f.currentPrimary()
	if !ok || primary.ID != "holds-r" {
		t.Fatalf("primary = %+v ok=%v, want holds-r (72,000 rows), never the emptied p", primary, ok)
	}
}

// TestPromotionFloor_SeqlessHeartbeatConfirmsPosition: the flag must clear
// for a client WITHOUT seq support too (seq 0 skips the ordering guard,
// D4-12) — keying confirmation on a seq would strand those members as
// permanently unpromotable.
func TestPromotionFloor_SeqlessHeartbeatConfirmsPosition(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)})
	f.replica("empty-r", nil)
	f.wipedRejoin("p")

	if unconfirmed := f.positionUnconfirmed("p"); !unconfirmed {
		t.Fatal("a position-less re-registration over a kept position must leave it unconfirmed")
	}

	// Seq 0: no ordering guard, still a real report.
	if _, _, err := f.store.HeartbeatInstance(f.ctx, "p", cluster.Heartbeat{
		WrittenTotal: 1000, Marks: map[string]cluster.Marks{"ns1": marks(1000)},
	}); err != nil {
		t.Fatalf("seq-less heartbeat: %v", err)
	}

	if unconfirmed := f.positionUnconfirmed("p"); unconfirmed {
		t.Fatal("a seq-less heartbeat is still a report: it must confirm the position")
	}

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatalf("nothing promoted after a seq-less heartbeat confirmed the position; blocked=%v", blocked)
	}
}

// setWrittenTotal overrides a row's aggregate sort key directly.
func (f *floorFixture) setWrittenTotal(id string, total int64) {
	f.t.Helper()
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET written_total = $2 WHERE instance_id = $1`, id, total); err != nil {
		f.t.Fatalf("set written_total %s: %v", id, err)
	}
}

// positionUnconfirmed reads the flag straight from the row.
func (f *floorFixture) positionUnconfirmed(id string) bool {
	f.t.Helper()
	var keptRole string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT position_kept_role FROM statefs_cluster_node_instance WHERE instance_id = $1`, id).
		Scan(&keptRole); err != nil {
		f.t.Fatalf("read position_kept_role: %v", err)
	}

	return keptRole != ""
}

// ─── what the reaper's ledger row SAYS (2026-09-19) ─────────────────────

// ledgerReason reads the term ledger's free-text reason for one term.
func (f *floorFixture) ledgerReason(term int64) string {
	f.t.Helper()
	var reason string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT reason FROM statefs_cluster_term_ledger WHERE node_id=$1 AND term=$2`, f.nodeID, term).
		Scan(&reason); err != nil {
		f.t.Fatalf("ledger row for term %d: %v", term, err)
	}

	return reason
}

// markDead kills a member outright, skipping the SUSPECT/DEAD ladder.
func (f *floorFixture) markDead(id string) {
	f.t.Helper()
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status='DEAD' WHERE instance_id=$1`, id); err != nil {
		f.t.Fatalf("kill %s: %v", id, err)
	}
}

// TestReapReason_FailoverSaysPrimaryDead pins the ORDINARY case: a replica
// takes over from a leader that did not come back, and the ledger says so.
func TestReapReason_FailoverSaysPrimaryDead(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)}) // registered DEAD
	f.replica("caught-up", map[string]cluster.Marks{"ns1": marks(1000)})

	promoted, _ := f.reap()
	term, ok := promoted[f.nodeID]
	if !ok {
		t.Fatal("a caught-up replica must be promoted")
	}

	if reason := f.ledgerReason(term); reason != "reaper: primary dead" {
		t.Fatalf("reason = %q, want %q — a different member took over from a leader that stayed dead",
			reason, "reaper: primary dead")
	}
}

// TestReapReason_ReturnedPrimarySaysItResumed is the HEALING path, where
// "reaper: primary dead" was true of nothing: the group's own leader came
// back. It restarted, re-registered as a REPLICA (a member's registration
// rewrites its role), confirmed its kept position with a heartbeat, and the
// next sweep promotes it into the role it already held. Nobody failed over
// — the reference primary and the promoted candidate are the same member,
// which is exactly what reapPromotionReason keys on.
//
// The reference primary here is named by the TERM LEDGER: p's own
// re-registration left the group with no PRIMARY-role row at all, and its
// heartbeat cleared the kept-position stamp, so the ledger is the only
// record that p was the last leader.
func TestReapReason_ReturnedPrimarySaysItResumed(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("seed", map[string]cluster.Marks{"ns1": marks(10)})
	f.replica("p", map[string]cluster.Marks{"ns1": marks(10)})

	// A real promotion, so the ledger names p as the group's last leader.
	if _, err := f.store.Promote(f.ctx, f.nodeID, "p", "setup: install p"); err != nil {
		t.Fatalf("install p: %v", err)
	}

	// p leads and reaches 5,000 rows, then its process dies.
	if _, _, err := f.store.HeartbeatInstance(f.ctx, "p", cluster.Heartbeat{
		WrittenTotal: 5000, Seq: 1, Marks: map[string]cluster.Marks{"ns1": marks(5000)},
	}); err != nil {
		t.Fatalf("p heartbeat: %v", err)
	}

	f.replica("short-r", map[string]cluster.Marks{"ns1": marks(4000)})
	f.markDead("p")

	// Nobody may take over from it: short-r is 1,000 rows behind.
	if promoted, blocked := f.reap(); len(promoted) != 0 || len(blocked) != 1 {
		t.Fatalf("promoted=%v blocked=%v, want the group held leaderless while p is down", promoted, blocked)
	}

	// p comes back: a bare registration (role REPLICA, no position), then
	// its first heartbeat confirms it still holds all 5,000 rows.
	f.wipedRejoin("p")
	if _, _, err := f.store.HeartbeatInstance(f.ctx, "p", cluster.Heartbeat{
		WrittenTotal: 5000, Seq: 2, Marks: map[string]cluster.Marks{"ns1": marks(5000)},
	}); err != nil {
		t.Fatalf("p heartbeat after rejoin: %v", err)
	}

	promoted, blocked := f.reap()
	term, ok := promoted[f.nodeID]
	if !ok {
		t.Fatalf("nothing promoted after p confirmed its position; blocked=%v", blocked)
	}

	primary, _ := f.currentPrimary()
	if primary.ID != "p" {
		t.Fatalf("primary = %s, want p — the returned leader is the freshest member", primary.ID)
	}

	if reason := f.ledgerReason(term); reason != "reaper: primary returned and resumed" {
		t.Fatalf("reason = %q, want %q — nothing failed over here, the leader came back",
			reason, "reaper: primary returned and resumed")
	}
}

// TestPromotionFloor_NoBlockReportedWhenACandidateQualifies: with a short
// candidate AND a qualifying one, concurrent reapers all see the short one
// first (written_total DESC) but exactly one wins the CAS on the qualifying
// one. The LOSERS must not report the group as floor-blocked: someone just
// promoted, and a block reported here becomes a warn line, a console badge
// and an event for a refusal nobody is enforcing.
func TestPromotionFloor_NoBlockReportedWhenACandidateQualifies(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(1000)})
	// written_total DESC puts the SHORT one first: it reports a higher
	// aggregate while being short on the namespace that matters.
	f.replica("short-but-big", map[string]cluster.Marks{"ns1": marks(900), "ns-extra": marks(9999)})
	f.replica("caught-up", map[string]cluster.Marks{"ns1": marks(1000)})

	var mu sync.Mutex
	var reportedBlocks []cluster.PromotionBlock
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, blocked, err := f.store.ReapInstances(f.ctx, time.Minute, time.Minute)
			if err != nil {
				return
			}

			mu.Lock()
			defer mu.Unlock()
			for _, b := range blocked {
				reportedBlocks = append(reportedBlocks, b)
			}
		}()
	}

	wg.Wait()
	if len(reportedBlocks) != 0 {
		t.Fatalf("blocks reported = %+v, want none: caught-up qualifies, so the group is not floor-blocked", reportedBlocks)
	}

	primary, ok := f.currentPrimary()
	if !ok || primary.ID != "caught-up" {
		t.Fatalf("primary = %+v ok=%v, want caught-up", primary, ok)
	}
}

// TestPromotionFloor_OverrideTaggedWhenReferenceIsAKeptPrimary: the group's
// first primary was raw-registered (no term-ledger row) and has restarted,
// so its row now reads REPLICA and only its kept-position stamp says it was
// the leader. The console shows this group as blocked (the group view hands
// cluster.ReferencePrimary every member), so an operator override of the
// short replica MUST be recorded as one. It was not: promoteOnce's own
// lookup knew only the PRIMARY-role and ledger sources, found no
// reference, and wrote a plain reason.
func TestPromotionFloor_OverrideTaggedWhenReferenceIsAKeptPrimary(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", map[string]cluster.Marks{"ns1": marks(72000)})
	f.replica("short-r", map[string]cluster.Marks{"ns1": marks(71960)})

	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: "p", NodeID: f.nodeID, Role: cluster.RoleReplica, BaseURL: "http://x",
	}); err != nil {
		t.Fatalf("p restarts: %v", err)
	}

	if _, blocked := f.reap(); len(blocked) != 1 {
		t.Fatalf("blocked = %v, want the group blocked on short-r", blocked)
	}

	term, err := f.store.Promote(f.ctx, f.nodeID, "short-r", "console override")
	if err != nil {
		t.Fatalf("override: %v", err)
	}

	reason := f.ledgerReason(term)
	if !strings.Contains(reason, "FLOOR OVERRIDDEN") || !strings.Contains(reason, "primary_written=72000") {
		t.Fatalf("ledger reason = %q, want the override recorded against the kept 72,000", reason)
	}
}

// ─── per-namespace updates (D4-14 / RFC-0024): the floor beyond
// MarksCap ────────────────────────────────────────────────────────────────

// TestPromotionFloor_BeyondMarksCapDetectedViaNamespaceMemberState
// reproduces the defect this branch's whole change exists to close: a
// group where every member holds 200 namespaces, and a replica is short
// on the 150th-largest one BY FOOTPRINT — outside D4-1's MarksCap-64
// cap.
//
// f.primary/f.replica below seed marks_json EXACTLY as node/loops.go's
// old capped detail loop would have left it on MAIN: only the 64
// largest-by-footprint namespaces of the 200 each instance actually
// holds. That is the crux of why this test FAILS against main's logic:
// main's cluster.ReferencePrimary + cluster.FloorShortfall (promotion.go)
// are pure functions that only ever see the Marks map InstancesByGroup
// hands them — on main that map IS marks_json, so the primary's own
// capped 64 never include the 150th-ranked namespace, FloorShortfall's
// scan of primaryMarks never visits it, and the reaper promotes the
// replica outright. Deleting this test's two UpsertNamespaceMemberState
// calls below (i.e. running it against a database that never populates
// statefs_cluster_namespace_member_state, which is exactly what a
// directory without this change holds) reproduces that: the reap below
// would then find no block and promote short-r.
//
// The fix is instancesForGroup's merge (namespacemember.go
// mergeNamespaceMemberState, wired into InstancesByGroup and referencePrimary):
// once BOTH instances' full 200-namespace truth also rides
// statefs_cluster_namespace_member_state (populated exactly as a real
// member's Heartbeat.Updates would via UpsertNamespaceMemberState), the
// merged Marks map InstancesByGroup returns carries all 200 namespaces
// for both the reference primary and the candidate, FloorShortfall's scan
// reaches the 150th one, and the replica is correctly refused.
func TestPromotionFloor_BeyondMarksCapDetectedViaNamespaceMemberState(t *testing.T) {
	const (
		total     = 200
		marksCap  = 64
		shortAt   = 149 // 0-based: the 150th-largest namespace by footprint
		shortfall = 10
	)

	f := newFloorFixture(t)

	// namespaceOf(i) ranks DESCENDING by head/footprint: i=0 is the
	// largest (rank 1), i=total-1 the smallest (rank `total`) — so the top
	// marksCap entries by index are exactly what a real MarksCap=64
	// footprint-sort would have kept.
	namespaceOf := func(i int) string { return fmt.Sprintf("ns-%03d", i) }
	headOf := func(i int) int64 { return int64(total - i) }

	fullPrimaryMarks := map[string]cluster.Marks{}
	fullReplicaMarks := map[string]cluster.Marks{}
	primaryUpdates := make([]cluster.NamespaceUpdate, 0, total)
	replicaUpdates := make([]cluster.NamespaceUpdate, 0, total)

	for i := 0; i < total; i++ {
		ns := namespaceOf(i)
		if _, err := f.store.Pin(f.ctx, ns, f.nodeID); err != nil {
			t.Fatalf("pin %s: %v", ns, err)
		}

		head := headOf(i)
		fullPrimaryMarks[ns] = marks(head)
		primaryUpdates = append(primaryUpdates, cluster.NamespaceUpdate{
			Namespace: ns, Head: head, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: head, TotalBytes: head},
		})

		replicaHead := head
		if i == shortAt {
			replicaHead = head - shortfall // short exactly here, and ONLY here
		}

		fullReplicaMarks[ns] = marks(replicaHead)
		replicaUpdates = append(replicaUpdates, cluster.NamespaceUpdate{
			Namespace: ns, Head: replicaHead, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: replicaHead, TotalBytes: replicaHead},
		})
	}

	// The LEGACY blob, capped at marksCap by footprint — exactly what
	// node/loops.go's old detail loop would have sent, and all a
	// pre-this-branch directory would ever have on file.
	cappedPrimary := map[string]cluster.Marks{}
	cappedReplica := map[string]cluster.Marks{}
	for i := 0; i < marksCap; i++ {
		ns := namespaceOf(i)
		cappedPrimary[ns] = fullPrimaryMarks[ns]
		cappedReplica[ns] = fullReplicaMarks[ns]
	}

	if shortAt < marksCap {
		t.Fatalf("test setup: shortAt=%d must be OUTSIDE marksCap=%d, or this reproduces nothing new", shortAt, marksCap)
	}

	f.primary("p", cappedPrimary)
	f.replica("r", cappedReplica)

	// The new table: the FULL 200-namespace truth, as UpsertNamespaceMemberState
	// would have written it from real Heartbeat.Updates batches.
	if err := f.store.UpsertNamespaceMemberState(f.ctx, "p", primaryUpdates, time.Now().UTC()); err != nil {
		t.Fatalf("seed primary member state: %v", err)
	}

	if err := f.store.UpsertNamespaceMemberState(f.ctx, "r", replicaUpdates, time.Now().UTC()); err != nil {
		t.Fatalf("seed replica member state: %v", err)
	}

	promoted, blocked := f.reap()
	if term, ok := promoted[f.nodeID]; ok {
		t.Fatalf("replica short on %s (rank %d, beyond MarksCap-%d) was promoted at term %d — the floor did not see beyond the legacy cap",
			namespaceOf(shortAt), shortAt+1, marksCap, term)
	}

	b, ok := blocked[f.nodeID]
	if !ok || b.Namespace != namespaceOf(shortAt) || b.PrimaryWritten != headOf(shortAt) || b.CandidateWritten != headOf(shortAt)-shortfall {
		t.Fatalf("blocked = %+v ok=%v, want a block naming %s (%d vs %d)",
			b, ok, namespaceOf(shortAt), headOf(shortAt), headOf(shortAt)-shortfall)
	}
}

// TestPromotionFloor_BeyondMarksCapCaughtUpReplicaPromoted is the same
// 200-namespace shape's positive case: a replica that matches the
// primary on EVERY namespace, including the 150th-largest, qualifies and
// leads — the merge must not manufacture a shortfall that is not there.
func TestPromotionFloor_BeyondMarksCapCaughtUpReplicaPromoted(t *testing.T) {
	const (
		total    = 200
		marksCap = 64
	)

	f := newFloorFixture(t)
	namespaceOf := func(i int) string { return fmt.Sprintf("ns-%03d", i) }
	headOf := func(i int) int64 { return int64(total - i) }

	cappedPrimary := map[string]cluster.Marks{}
	cappedReplica := map[string]cluster.Marks{}
	primaryUpdates := make([]cluster.NamespaceUpdate, 0, total)
	replicaUpdates := make([]cluster.NamespaceUpdate, 0, total)

	for i := 0; i < total; i++ {
		ns := namespaceOf(i)
		if _, err := f.store.Pin(f.ctx, ns, f.nodeID); err != nil {
			t.Fatalf("pin %s: %v", ns, err)
		}

		head := headOf(i)
		primaryUpdates = append(primaryUpdates, cluster.NamespaceUpdate{
			Namespace: ns, Head: head, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: head},
		})
		replicaUpdates = append(replicaUpdates, cluster.NamespaceUpdate{
			Namespace: ns, Head: head, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: head},
		})

		if i < marksCap {
			cappedPrimary[ns] = marks(head)
			cappedReplica[ns] = marks(head)
		}
	}

	f.primary("p", cappedPrimary)
	f.replica("r", cappedReplica)

	if err := f.store.UpsertNamespaceMemberState(f.ctx, "p", primaryUpdates, time.Now().UTC()); err != nil {
		t.Fatalf("seed primary member state: %v", err)
	}

	if err := f.store.UpsertNamespaceMemberState(f.ctx, "r", replicaUpdates, time.Now().UTC()); err != nil {
		t.Fatalf("seed replica member state: %v", err)
	}

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatal("a replica caught up on all 200 namespaces (including beyond MarksCap) must be promoted")
	}

	if len(blocked) != 0 {
		t.Fatalf("blocked = %v, want none", blocked)
	}
}

// ─── the term ledger's fork positions, beyond MarksCap (RFC-0024):
// promoteOnce used to record fork_positions_json as
// the candidate's raw marks_json when the caller supplies no forkPositions
// (cluster/pkg/postgres/instances.go promoteOnce) — EVERY crash failover
// (ReapInstances' Promote(..., nil) call, exercised here via f.reap())
// and every manual failover. That raw blob is the SAME MarksCap-64-capped
// snapshot TestPromotionFloor_BeyondMarksCapDetectedViaNamespaceMemberState
// proves is incomplete beyond rank 64. A returning ex-primary's rejoin
// gate (node/loops.go runGate) reads this exact ledger record and
// reconciles a forked suffix ONLY for namespaces present in it — so a
// namespace outside the old candidate's top 64 was never reconciled after
// a crash failover.

// TestPromotionFloor_LedgerForkPositionsBeyondMarksCap: a candidate
// holding 200 namespaces is promoted by the reaper (nil forkPositions);
// the ledger's fork_positions_json must carry all 200, including the
// 150th-ranked one — not just the 64 the legacy blob ever carried. This
// FAILS on main's logic (fork_positions_json falls back to the raw,
// MarksCap-capped marks_json column) and passes once promoteOnce uses the
// merged candidate state computed a few lines above the ledger insert.
func TestPromotionFloor_LedgerForkPositionsBeyondMarksCap(t *testing.T) {
	const (
		total    = 200
		marksCap = 64
	)

	f := newFloorFixture(t)
	namespaceOf := func(i int) string { return fmt.Sprintf("ns-%03d", i) }
	headOf := func(i int) int64 { return int64(total - i) }

	cappedPrimary := map[string]cluster.Marks{}
	cappedCandidate := map[string]cluster.Marks{}
	candidateUpdates := make([]cluster.NamespaceUpdate, 0, total)

	for i := 0; i < total; i++ {
		ns := namespaceOf(i)
		if _, err := f.store.Pin(f.ctx, ns, f.nodeID); err != nil {
			t.Fatalf("pin %s: %v", ns, err)
		}

		head := headOf(i)
		candidateUpdates = append(candidateUpdates, cluster.NamespaceUpdate{
			Namespace: ns, Head: head, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: head},
		})

		if i < marksCap {
			cappedPrimary[ns] = marks(head)
			cappedCandidate[ns] = marks(head)
		}
	}

	// The primary is DEAD with only its legacy capped blob on file (no
	// statefs_cluster_namespace_member_state rows at all for it) — the
	// floor itself is not this test's point (the candidate matches on
	// every namespace the primary's capped blob can even see), only what
	// the LEDGER records once the candidate wins.
	f.primary("p", cappedPrimary)
	f.replica("candidate", cappedCandidate)

	if err := f.store.UpsertNamespaceMemberState(f.ctx, "candidate", candidateUpdates, time.Now().UTC()); err != nil {
		t.Fatalf("seed candidate member state: %v", err)
	}

	promoted, blocked := f.reap()
	term, ok := promoted[f.nodeID]
	if !ok {
		t.Fatalf("candidate was not promoted; blocked=%v", blocked)
	}

	rec, err := f.store.TermRecordOf(f.ctx, f.nodeID, term)
	if err != nil {
		t.Fatalf("term record: %v", err)
	}

	if len(rec.PromotionMarks) != total {
		t.Fatalf("ledger fork positions carry %d namespaces, want all %d (main's logic caps at %d)",
			len(rec.PromotionMarks), total, marksCap)
	}

	deepNS := namespaceOf(total - 1) // rank 200 — as far outside MarksCap as this fixture goes
	if got := rec.PromotionMarks[deepNS].Written; got != headOf(total-1) {
		t.Fatalf("ledger fork position for %s = %d, want %d (never captured under main's marks_json fallback)",
			deepNS, got, headOf(total-1))
	}
}

// TestPromotionFloor_LedgerForkPositionsFreshCandidateRecordsEmptyObject:
// a candidate with no marks on file at all (never heartbeated, the
// vacuous-floor case) must still record an empty JSON object in the
// ledger, never fail the promotion — fork_positions_json is NOT NULL
// (schema.sql), and effectiveFork can legitimately end up nil here.
func TestPromotionFloor_LedgerForkPositionsFreshCandidateRecordsEmptyObject(t *testing.T) {
	f := newFloorFixture(t)
	f.primary("p", nil) // never heartbeated marks: vacuous floor
	f.replica("r", nil) // likewise: a fresh candidate

	promoted, blocked := f.reap()
	term, ok := promoted[f.nodeID]
	if !ok {
		t.Fatalf("a vacuous floor must not block promotion; blocked=%v", blocked)
	}

	rec, err := f.store.TermRecordOf(f.ctx, f.nodeID, term)
	if err != nil {
		t.Fatalf("term record: %v", err)
	}

	if rec.PromotionMarks == nil {
		t.Fatalf("PromotionMarks = nil, want a decoded empty map (fork_positions_json = '{}', never SQL NULL)")
	}

	if len(rec.PromotionMarks) != 0 {
		t.Fatalf("PromotionMarks = %v, want empty", rec.PromotionMarks)
	}
}

// ─── a previous process life's rows are not evidence (RFC-0024 §6.7) ────
//
// Instance ids are stable (StatefulSet pod names), so the namespace rows a
// member wrote survive its restart — including a restart that lost the
// volume. The two tests below are the two ways that goes wrong, and both
// turn on the same repair: the first heartbeat of a NEW process life
// carries a new epoch, and the directory drops every row of that instance
// in the heartbeat's own statement.

// pin pins ns to the fixture's group, so the rows seeded below are visible
// to the merged reader at all (every read joins the pin table).
func (f *floorFixture) pin(ns string) {
	f.t.Helper()
	if _, err := f.store.Pin(f.ctx, ns, f.nodeID); err != nil {
		f.t.Fatalf("pin %s: %v", ns, err)
	}
}

// seedRows writes what a member's Heartbeat.Updates batches would have
// left on file for it.
func (f *floorFixture) seedRows(id string, heads map[string]int64) {
	f.t.Helper()
	updates := make([]cluster.NamespaceUpdate, 0, len(heads))
	for ns, head := range heads {
		updates = append(updates, cluster.NamespaceUpdate{
			Namespace: ns, Head: head, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: head},
		})
	}

	if err := f.store.UpsertNamespaceMemberState(f.ctx, id, updates, time.Now().UTC()); err != nil {
		f.t.Fatalf("seed rows for %s: %v", id, err)
	}
}

// kill marks an instance DEAD without walking the SUSPECT ladder.
func (f *floorFixture) kill(id string) {
	f.t.Helper()
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, id); err != nil {
		f.t.Fatalf("kill %s: %v", id, err)
	}
}

// emptyFirstBeat is what a member that came back holding NOTHING sends:
// no marks, no sizes, no updates — and a new process epoch.
func (f *floorFixture) emptyFirstBeat(id string, epoch int64) {
	f.t.Helper()
	if _, _, err := f.store.HeartbeatInstance(f.ctx, id, cluster.Heartbeat{Seq: 1, UpdatesEpoch: epoch}); err != nil {
		f.t.Fatalf("first beat of %s: %v", id, err)
	}
}

// TestPromotionFloor_WipedExPrimarysRowsGoWithItsProcessLife: the
// ex-primary lost its disk and comes back under the SAME instance id. Its
// blob goes empty on its first heartbeat, as it always did — but its rows
// would still claim head 72,000, and the term ledger still names it the
// group's last leader, so it stays the REFERENCE PRIMARY. Left standing,
// those rows block the replica that actually holds the data for ever, and
// hand leadership to the empty member instead. The new process epoch is
// what removes them.
func TestPromotionFloor_WipedExPrimarysRowsGoWithItsProcessLife(t *testing.T) {
	f := newFloorFixture(t)
	f.pin("ns1")

	// p led, by promotion, so the term ledger names it: that is what keeps
	// it the reference primary after a restart rewrites its role.
	f.replica("p", map[string]cluster.Marks{"ns1": marks(72000)})
	if _, err := f.store.Promote(f.ctx, f.nodeID, "p", "initial leader"); err != nil {
		t.Fatalf("promote p: %v", err)
	}

	f.seedRows("p", map[string]int64{"ns1": 72000})

	// The replica is a hair behind, as asynchronous replication leaves it.
	f.replica("holds-r", map[string]cluster.Marks{"ns1": marks(71999)})
	f.kill("p")

	f.wipedRejoin("p")
	f.emptyFirstBeat("p", 20260920)

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; !ok {
		t.Fatalf("nothing promoted; blocked=%v — a wiped ex-primary's old rows must not block the group for ever", blocked)
	}

	primary, ok := f.currentPrimary()
	if !ok || primary.ID != "holds-r" {
		t.Fatalf("primary = %+v ok=%v, want holds-r (71,999 rows), never the emptied p", primary, ok)
	}
}

// TestPromotionFloor_WipedReplicasRowsDoNotClearTheFloor is the same
// hazard from the candidate's side, and the worse of the two: a replica
// whose volume was lost comes back holding nothing, but its rows still say
// it held all 72,000 — so it clears the promotion floor, is promoted, and
// serves an empty namespace. That is the very incident D4-13 exists to
// prevent, re-opened through the new table.
func TestPromotionFloor_WipedReplicasRowsDoNotClearTheFloor(t *testing.T) {
	f := newFloorFixture(t)
	f.pin("ns1")
	f.primary("p", map[string]cluster.Marks{"ns1": marks(72000)})
	f.replica("r", nil)
	f.seedRows("r", map[string]int64{"ns1": 72000})

	f.wipedRejoin("r")
	f.emptyFirstBeat("r", 20260920)

	promoted, blocked := f.reap()
	if _, ok := promoted[f.nodeID]; ok {
		t.Fatalf("promoted %v — a wiped replica holding NOTHING cleared the floor on rows its previous life wrote", promoted)
	}

	b, ok := blocked[f.nodeID]
	if !ok || b.BestCandidate != "r" || b.Namespace != "ns1" {
		t.Fatalf("blocked = %+v ok=%v, want r short on ns1 against p's 72000", b, ok)
	}
}
