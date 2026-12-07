// promotionblocked_test.go — the group view's `promotion_blocked` field
// (D4-13, RFC-0005 §14).
//
// What is worth proving at THIS layer, and only here: the console's
// picture of a blocked group agrees with what the reaper's promotion pass
// decided about the same rows. The pass itself is proven against a real
// Postgres (cluster/pkg/postgres/promotionfloor_pg_test.go) and the
// comparison is proven pure (cluster/pkg/cluster/promotion_test.go);
// what those cannot prove is that the HTTP handler runs the SAME
// reference-primary rule — including the term-ledger fallback a restarted
// ex-primary forces — instead of a cheaper one that would show an
// operator "fine" while the sweep refuses to promote.
package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

type groupViewBody struct {
	Term             int64 `json:"term"`
	PromotionBlocked *struct {
		BestCandidate    string `json:"best_candidate"`
		Namespace        string `json:"namespace"`
		PrimaryWritten   int64  `json:"primary_written"`
		CandidateWritten int64  `json:"candidate_written"`
	} `json:"promotion_blocked"`
}

func marksOf(written int64) map[string]cluster.Marks {
	return map[string]cluster.Marks{"ns1": {Heard: written, Written: written}}
}

// readGroupView GETs the group view as an operator and decodes it.
func readGroupView(t *testing.T, ts *httptest.Server, nodeID string) groupViewBody {
	t.Helper()
	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/groups/"+nodeID+"/instances", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("group view: %d, want 200", resp.StatusCode)
	}

	defer resp.Body.Close()
	var out groupViewBody
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode group view: %v", err)
	}

	return out
}

// TestGroupView_PromotionBlockedFacts: a dead primary at 1,000 rows and an
// empty replica — the console must carry the same facts the reaper's log
// line and event carry, and the field must be ABSENT (omitempty) as soon
// as a candidate qualifies.
func TestGroupView_PromotionBlockedFacts(t *testing.T) {
	ts, _, instances := indexHarness(t)
	instances.byGroup["g"] = []cluster.Instance{
		{ID: "p", NodeID: "g", Role: cluster.RolePrimary, Status: cluster.InstanceDead, Marks: marksOf(1000), WrittenTotal: 1000},
		{ID: "empty-r", NodeID: "g", Role: cluster.RoleReplica, Status: cluster.InstanceActive},
	}

	view := readGroupView(t, ts, "g")
	if view.PromotionBlocked == nil {
		t.Fatal("no promotion_blocked on a group whose only candidate is empty")
	}

	b := view.PromotionBlocked
	if b.BestCandidate != "empty-r" || b.Namespace != "ns1" || b.PrimaryWritten != 1000 || b.CandidateWritten != 0 {
		t.Fatalf("promotion_blocked = %+v, want empty-r short on ns1 (1000 vs 0)", b)
	}

	// The candidate catches up: the field disappears entirely.
	instances.byGroup["g"][1].Marks = marksOf(1000)
	if view := readGroupView(t, ts, "g"); view.PromotionBlocked != nil {
		t.Fatalf("promotion_blocked = %+v after catch-up, want the field absent", view.PromotionBlocked)
	}
}

// TestGroupView_NotBlockedWithALivePrimary: a healthy group never reports
// the field (and never reaches the ledger lookup).
func TestGroupView_NotBlockedWithALivePrimary(t *testing.T) {
	ts, _, instances := indexHarness(t)
	instances.byGroup["g"] = []cluster.Instance{
		{ID: "p", NodeID: "g", Role: cluster.RolePrimary, Status: cluster.InstanceActive, Marks: marksOf(1000)},
		{ID: "r", NodeID: "g", Role: cluster.RoleReplica, Status: cluster.InstanceActive},
	}

	if view := readGroupView(t, ts, "g"); view.PromotionBlocked != nil {
		t.Fatalf("promotion_blocked = %+v on a group with a live primary", view.PromotionBlocked)
	}
}

// TestGroupView_BlockedViaTermLedgerAfterRejoin is the case a members-only
// check gets WRONG: the ex-primary's process restarted, so its row is a
// REPLICA now and no PRIMARY-role row is left — but it is DEAD again and
// the term ledger still names it, so the reaper refuses to promote the
// short replica. The console must say the same thing.
func TestGroupView_BlockedViaTermLedgerAfterRejoin(t *testing.T) {
	ts, _, instances := indexHarness(t)
	instances.byGroup["g"] = []cluster.Instance{
		{ID: "p", NodeID: "g", Role: cluster.RoleReplica, Status: cluster.InstanceDead, Marks: marksOf(5000), WrittenTotal: 5000},
		{ID: "short-r", NodeID: "g", Role: cluster.RoleReplica, Status: cluster.InstanceActive, Marks: marksOf(4000), WrittenTotal: 4000},
	}

	// Without a ledger row there is no reference at all: vacuous floor.
	if view := readGroupView(t, ts, "g"); view.PromotionBlocked != nil {
		t.Fatalf("promotion_blocked = %+v with no primary record of any kind", view.PromotionBlocked)
	}

	instances.terms["g"] = []cluster.TermRecord{{NodeID: "g", Term: 2, PromotedInstance: "p"}}

	view := readGroupView(t, ts, "g")
	if view.PromotionBlocked == nil {
		t.Fatal("the ledger names p as the last promoted instance — the group is blocked, and the console must say so")
	}

	if view.PromotionBlocked.BestCandidate != "short-r" || view.PromotionBlocked.PrimaryWritten != 5000 {
		t.Fatalf("promotion_blocked = %+v, want short-r against p's 5000", view.PromotionBlocked)
	}
}

// TestGroupView_NoCandidateIsNotBlocked: leaderless with nothing to
// promote is not a floor block — there is no candidate to name.
func TestGroupView_NoCandidateIsNotBlocked(t *testing.T) {
	ts, _, instances := indexHarness(t)
	instances.byGroup["g"] = []cluster.Instance{
		{ID: "p", NodeID: "g", Role: cluster.RolePrimary, Status: cluster.InstanceDead, Marks: marksOf(1000)},
		{ID: "r", NodeID: "g", Role: cluster.RoleReplica, Status: cluster.InstanceDead, Marks: marksOf(10)},
	}
	instances.terms["g"] = []cluster.TermRecord{{NodeID: "g", Term: 2, PromotedInstance: "p"}}

	if view := readGroupView(t, ts, "g"); view.PromotionBlocked != nil {
		t.Fatalf("promotion_blocked = %+v with no live candidate at all", view.PromotionBlocked)
	}
}

// TestGroupView_UnconfirmedCandidateNeitherBlocksNorQualifies: the group
// view must skip a member whose position was KEPT across a re-registration
// and not yet confirmed by a heartbeat, exactly as the reaper's promotion
// pass does — otherwise the console badges a block (or clears one) that
// the sweep is not acting on.
func TestGroupView_UnconfirmedCandidateNeitherBlocksNorQualifies(t *testing.T) {
	ts, _, instances := indexHarness(t)
	instances.byGroup["g"] = []cluster.Instance{
		// The emptied ex-primary: role rewritten by its restart, position
		// kept from when it led, not confirmed since.
		{ID: "p", NodeID: "g", Role: cluster.RoleReplica, Status: cluster.InstanceActive,
			Marks: marksOf(72000), WrittenTotal: 72000, PositionKeptRole: cluster.RolePrimary},
		{ID: "empty-r", NodeID: "g", Role: cluster.RoleReplica, Status: cluster.InstanceActive},
	}

	view := readGroupView(t, ts, "g")
	if view.PromotionBlocked == nil {
		t.Fatal("no promotion_blocked: the kept primary position is still the floor's evidence")
	}

	if view.PromotionBlocked.BestCandidate != "empty-r" || view.PromotionBlocked.PrimaryWritten != 72000 {
		t.Fatalf("promotion_blocked = %+v, want empty-r named (never the unconfirmed ex-primary)", view.PromotionBlocked)
	}

	// Its heartbeat confirms the position: now it qualifies and the field
	// disappears — the reaper will promote it on the next sweep.
	instances.byGroup["g"][0].PositionKeptRole = ""
	if view := readGroupView(t, ts, "g"); view.PromotionBlocked != nil {
		t.Fatalf("promotion_blocked = %+v once the ex-primary confirmed its position", view.PromotionBlocked)
	}
}
