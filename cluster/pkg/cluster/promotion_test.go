package cluster_test

import (
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// ─── FloorShortfall ─────────────────────────────────────────────────────

func TestFloorShortfall_VacuousWhenPrimaryHasNoMarks(t *testing.T) {
	// Fresh group: the primary registered but never heartbeated marks.
	if ns, pw, cw, ok := cluster.FloorShortfall(nil, map[string]cluster.Marks{"ns1": {Written: 0}}); !ok || ns != "" || pw != 0 || cw != 0 {
		t.Fatalf("nil primary marks = (%q,%d,%d,%v), want vacuous ok=true", ns, pw, cw, ok)
	}

	if _, _, _, ok := cluster.FloorShortfall(map[string]cluster.Marks{}, nil); !ok {
		t.Fatal("empty primary marks must be vacuous")
	}
}

func TestFloorShortfall_CandidateCaughtUpQualifies(t *testing.T) {
	primary := map[string]cluster.Marks{"ns1": {Heard: 1000, Written: 1000}}
	candidate := map[string]cluster.Marks{"ns1": {Heard: 1000, Written: 1000}}
	if _, _, _, ok := cluster.FloorShortfall(primary, candidate); !ok {
		t.Fatal("caught-up candidate must qualify")
	}

	// Ahead is fine too.
	candidate = map[string]cluster.Marks{"ns1": {Written: 1200}}
	if _, _, _, ok := cluster.FloorShortfall(primary, candidate); !ok {
		t.Fatal("candidate ahead of the primary must qualify")
	}
}

func TestFloorShortfall_EmptyReplicaRejected(t *testing.T) {
	// The incident shape: an empty replica behind a 72,000-row namespace.
	primary := map[string]cluster.Marks{"ns1": {Written: 72000}}
	ns, pw, cw, ok := cluster.FloorShortfall(primary, nil)
	if ok {
		t.Fatal("an empty replica must not qualify against a 72,000-row primary")
	}
	if ns != "ns1" || pw != 72000 || cw != 0 {
		t.Fatalf("shortfall = (%q,%d,%d), want (ns1,72000,0)", ns, pw, cw)
	}
}

func TestFloorShortfall_ReplicaBehindByRowsRejected(t *testing.T) {
	// The other incident shape: 40 of 1,000 acknowledged rows short.
	primary := map[string]cluster.Marks{"ns1": {Written: 1000}}
	candidate := map[string]cluster.Marks{"ns1": {Written: 960}}
	ns, pw, cw, ok := cluster.FloorShortfall(primary, candidate)
	if ok || ns != "ns1" || pw != 1000 || cw != 960 {
		t.Fatalf("shortfall = (%q,%d,%d,%v), want (ns1,1000,960,false)", ns, pw, cw, ok)
	}
}

func TestFloorShortfall_NamespaceOnPrimaryOnlyRejects(t *testing.T) {
	primary := map[string]cluster.Marks{"ns1": {Written: 5}}
	candidate := map[string]cluster.Marks{"ns2": {Written: 999}} // holds a DIFFERENT namespace
	if _, _, _, ok := cluster.FloorShortfall(primary, candidate); ok {
		t.Fatal("a namespace the primary reported and the candidate never mentions must disqualify it")
	}
}

func TestFloorShortfall_NamespaceOnCandidateOnlyIgnored(t *testing.T) {
	primary := map[string]cluster.Marks{"ns1": {Written: 5}}
	candidate := map[string]cluster.Marks{"ns1": {Written: 5}, "ns2": {Written: 0}}
	if _, _, _, ok := cluster.FloorShortfall(primary, candidate); !ok {
		t.Fatal("a namespace only the candidate holds must never disqualify it")
	}
}

func TestFloorShortfall_FirstShortfallByNameOrder(t *testing.T) {
	primary := map[string]cluster.Marks{
		"zzz": {Written: 10}, // candidate qualifies here
		"aaa": {Written: 10}, // candidate falls short here — must be reported first
	}
	candidate := map[string]cluster.Marks{"zzz": {Written: 10}, "aaa": {Written: 1}}
	ns, _, _, ok := cluster.FloorShortfall(primary, candidate)
	if ok || ns != "aaa" {
		t.Fatalf("ns = %q ok=%v, want the deterministic first-by-name shortfall (aaa)", ns, ok)
	}
}

// ─── ReferencePrimary ───────────────────────────────────────────────────

func TestReferencePrimary_NoneOnFile(t *testing.T) {
	instances := []cluster.Instance{
		{ID: "r1", Role: cluster.RoleReplica},
		{ID: "r2", Role: cluster.RoleReplica},
	}
	if _, found := cluster.ReferencePrimary(instances, ""); found {
		t.Fatal("no PRIMARY-role row on file must report found=false")
	}
}

func TestReferencePrimary_SingleDeadPrimary(t *testing.T) {
	now := time.Now()
	instances := []cluster.Instance{
		{ID: "p", Role: cluster.RolePrimary, Status: cluster.InstanceDead, LastHeartbeat: now,
			Marks: map[string]cluster.Marks{"ns1": {Written: 900}}},
		{ID: "r1", Role: cluster.RoleReplica},
	}
	primary, found := cluster.ReferencePrimary(instances, "")
	if !found || primary.ID != "p" || primary.Marks["ns1"].Written != 900 {
		t.Fatalf("primary = %+v found=%v, want p with ns1=900", primary, found)
	}
}

// TestReferencePrimary_MultipleDeadRowsPicksMostRecent covers the "more
// than one dead ex-primary row" edge case: the unique live-primary index
// (uq_instance_primary) only forbids two LIVE primaries, so an operator's
// recovery tool can raw-register a REPLACEMENT primary directly (bypassing
// Promote, so the term ledger has no entry linking it) while an earlier
// primary's dead row is still on file. The one that was heartbeating more
// recently is the one that actually led more recently.
func TestReferencePrimary_MultipleDeadRowsPicksMostRecent(t *testing.T) {
	older := time.Now().Add(-time.Hour)
	newer := time.Now()
	instances := []cluster.Instance{
		{ID: "old-primary", Role: cluster.RolePrimary, Status: cluster.InstanceDead, LastHeartbeat: older,
			Marks: map[string]cluster.Marks{"ns1": {Written: 100}}},
		{ID: "new-primary", Role: cluster.RolePrimary, Status: cluster.InstanceDead, LastHeartbeat: newer,
			Marks: map[string]cluster.Marks{"ns1": {Written: 900}}},
	}

	primary, found := cluster.ReferencePrimary(instances, "")
	if !found || primary.ID != "new-primary" {
		t.Fatalf("primary = %+v found=%v, want new-primary (most recently heartbeating)", primary, found)
	}
}

func TestReferencePrimary_TieBreaksByID(t *testing.T) {
	same := time.Now()
	instances := []cluster.Instance{
		{ID: "z-primary", Role: cluster.RolePrimary, Status: cluster.InstanceDead, LastHeartbeat: same},
		{ID: "a-primary", Role: cluster.RolePrimary, Status: cluster.InstanceDead, LastHeartbeat: same},
	}

	primary, found := cluster.ReferencePrimary(instances, "")
	if !found || primary.ID != "a-primary" {
		t.Fatalf("primary = %+v found=%v, want a-primary (deterministic ID tiebreak)", primary, found)
	}
}

// TestReferencePrimary_RejoinedExPrimaryFoundViaLedger: once an ex-primary
// re-registers, its row's role changes away from PRIMARY (the register
// upsert overwrites role) — so ROLE ALONE loses the group's only evidence
// at exactly the moment the floor is protecting it. The term ledger's
// last promoted instance is the name that survives that, and the fallback
// must find the row under it.
func TestReferencePrimary_RejoinedExPrimaryFoundViaLedger(t *testing.T) {
	instances := []cluster.Instance{
		{ID: "was-primary", Role: cluster.RoleReplica, Status: cluster.InstanceActive,
			Marks: map[string]cluster.Marks{"ns1": {Written: 900}}}, // rejoined
		{ID: "r1", Role: cluster.RoleReplica, Status: cluster.InstanceActive},
	}

	if _, found := cluster.ReferencePrimary(instances, ""); found {
		t.Fatal("with no ledger name to fall back on, a group with no PRIMARY-role row has no reference")
	}

	primary, found := cluster.ReferencePrimary(instances, "was-primary")
	if !found || primary.ID != "was-primary" || primary.Marks["ns1"].Written != 900 {
		t.Fatalf("primary = %+v found=%v, want the ledger-named ex-primary with its marks", primary, found)
	}

	// A name the roster no longer carries (deregistered) is not a reference.
	if _, found := cluster.ReferencePrimary(instances, "long-gone"); found {
		t.Fatal("a ledger name with no row on file must report found=false")
	}
}

// TestReferencePrimary_PrimaryRoleBeatsTheLedgerName: a row still holding
// PRIMARY role is by construction at least as recent as anything the
// ledger names (promoteOnce demotes every other primary row of the group
// in the same transaction), so it wins — a stale ledger name must never
// displace it.
func TestReferencePrimary_PrimaryRoleBeatsTheLedgerName(t *testing.T) {
	instances := []cluster.Instance{
		{ID: "current", Role: cluster.RolePrimary, Status: cluster.InstanceDead, LastHeartbeat: time.Now(),
			Marks: map[string]cluster.Marks{"ns1": {Written: 900}}},
		{ID: "older", Role: cluster.RoleReplica, Status: cluster.InstanceActive,
			Marks: map[string]cluster.Marks{"ns1": {Written: 100}}},
	}

	primary, found := cluster.ReferencePrimary(instances, "older")
	if !found || primary.ID != "current" {
		t.Fatalf("primary = %+v found=%v, want the PRIMARY-role row to win over the ledger name", primary, found)
	}
}

// ─── HeldMarks ──────────────────────────────────────────────────────────

func TestHeldMarks_ProvenPositionsWin(t *testing.T) {
	reported := map[string]cluster.Marks{"ns1": {Written: 960}, "ns2": {Written: 5}}
	proven := map[string]cluster.Marks{"ns1": {Written: 1000}, "ns3": {Written: 7}}

	held := cluster.HeldMarks(reported, proven)
	if held["ns1"].Written != 1000 {
		t.Fatalf("ns1 = %d, want the drained leader's proven 1000", held["ns1"].Written)
	}

	if held["ns2"].Written != 5 || held["ns3"].Written != 7 {
		t.Fatalf("held = %+v, want both sides' namespaces", held)
	}

	// A proven position BEHIND what the candidate reported never lowers it.
	held = cluster.HeldMarks(map[string]cluster.Marks{"ns1": {Written: 1000}},
		map[string]cluster.Marks{"ns1": {Written: 10}})
	if held["ns1"].Written != 1000 {
		t.Fatalf("ns1 = %d, want the higher reported 1000", held["ns1"].Written)
	}
}

func TestHeldMarks_NoProvenPositionsIsIdentity(t *testing.T) {
	reported := map[string]cluster.Marks{"ns1": {Written: 5}}
	if held := cluster.HeldMarks(reported, nil); len(held) != 1 || held["ns1"].Written != 5 {
		t.Fatalf("held = %+v, want the reported marks unchanged on the failover path", held)
	}
}

// ─── PromotionBlock.SameCause ───────────────────────────────────────────

// TestPromotionBlockSameCause_IgnoresMovingCounts: the directory's reap
// loop logs one line per blocked group per CAUSE. A blocked candidate
// that is catching up reports a higher mark on every heartbeat, so a
// throttle keyed on the whole struct would log on every sweep for the
// whole catch-up — the flood the throttle exists to prevent.
func TestPromotionBlockSameCause_IgnoresMovingCounts(t *testing.T) {
	was := cluster.PromotionBlock{BestCandidate: "r1", Namespace: "ns1", PrimaryWritten: 1000, CandidateWritten: 100}
	catchingUp := cluster.PromotionBlock{BestCandidate: "r1", Namespace: "ns1", PrimaryWritten: 1000, CandidateWritten: 900}
	if !was.SameCause(catchingUp) {
		t.Fatal("a catching-up candidate is the same standing block, not a new one")
	}

	if was.SameCause(cluster.PromotionBlock{BestCandidate: "r2", Namespace: "ns1"}) {
		t.Fatal("a different best candidate is a new cause")
	}

	if was.SameCause(cluster.PromotionBlock{BestCandidate: "r1", Namespace: "ns2"}) {
		t.Fatal("a different namespace is a new cause")
	}
}
