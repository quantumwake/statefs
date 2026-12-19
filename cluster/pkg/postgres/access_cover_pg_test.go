package postgres

import (
	"context"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestAccessStoreErrorPaths covers the error returns of the access views'
// reads: a cancelled context fails each statement, a seat id that is not a
// uuid fails the facts, and a stored kinds or rules value that is not the
// right JSON fails the decode. A failed read must be an error: the API
// must never answer a partial page as the whole truth.
func TestAccessStoreErrorPaths(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ada := f.seat("ada", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ada.ID, displayName: "orders"})
	team := f.makeTeam(tn.ID, "reviewers")
	f.addToTeam(team, tn.ID, ada.ID)
	f.teamGrant(team, "orders", cluster.GrantWrite, []string{"post.decision"})

	dead, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.store.SeatAccess(dead, tn.ID, ada.ID, "", 0); err == nil {
		t.Fatal("SeatAccess: cancelled context returned no error")
	}

	if _, err := f.store.NamespaceAccess(dead, tn.ID, "orders", "", "", 0); err == nil {
		t.Fatal("NamespaceAccess: cancelled context returned no error")
	}

	if _, err := accessFacts(f.ctx, f.store.db, []string{"not-a-uuid"}, []string{"orders"}); err == nil {
		t.Fatal("accessFacts: a bad seat id returned no error")
	}

	if err := accessTeams(dead, f.store.db, []string{ada.ID}, []string{"orders"}, nil, nil); err == nil {
		t.Fatal("accessTeams: cancelled context returned no error")
	}

	// A team row whose pair is not on the page is skipped, not a panic.
	if err := accessTeams(f.ctx, f.store.db, []string{ada.ID}, []string{"orders"}, nil, map[int64]int{}); err != nil {
		t.Fatalf("accessTeams with no facts: %v", err)
	}

	if _, err := decodeEffective("write", "[]", `{"no":"list"}`); err == nil {
		t.Fatal("decodeEffective: a source that is not a list returned no error")
	}

	corrupt := []struct {
		name, stmt string
		undo       string
	}{
		{"team kinds", `UPDATE statefs_team_grant SET kinds = '{"no":"list"}'::jsonb`, `UPDATE statefs_team_grant SET kinds = '["post.decision"]'::jsonb`},
		{"rules", `UPDATE statefs_cluster_namespace_pin SET allowed_kinds = '"no rules"'::jsonb WHERE namespace = 'orders'`, `UPDATE statefs_cluster_namespace_pin SET allowed_kinds = NULL WHERE namespace = 'orders'`},
	}
	for _, c := range corrupt {
		if _, err := f.store.db.ExecContext(f.ctx, c.stmt); err != nil {
			t.Fatal(err)
		}

		if _, err := f.store.SeatAccess(f.ctx, tn.ID, ada.ID, "", 0); err == nil {
			t.Fatalf("SeatAccess: corrupt %s returned no error", c.name)
		}

		if _, err := f.store.NamespaceAccess(f.ctx, tn.ID, "orders", "", "", 0); err == nil {
			t.Fatalf("NamespaceAccess: corrupt %s returned no error", c.name)
		}

		if _, err := f.store.db.ExecContext(f.ctx, c.undo); err != nil {
			t.Fatal(err)
		}
	}

	// A read team grant's kinds that are not a list fail the team rows'
	// decode.
	if _, err := f.store.db.ExecContext(f.ctx, `UPDATE statefs_team_grant SET access = 'read', kinds = '{"no":"list"}'::jsonb`); err != nil {
		t.Fatal(err)
	}

	if err := accessTeams(f.ctx, f.store.db, []string{ada.ID}, []string{"orders"}, []AccessFact{{}}, map[int64]int{1: 0}); err == nil {
		t.Fatal("accessTeams: corrupt read team kinds returned no error")
	}

	if _, err := f.store.SeatAccess(f.ctx, tn.ID, ada.ID, "", 0); err == nil {
		t.Fatal("SeatAccess: corrupt read team kinds returned no error")
	}

	if _, err := f.store.db.ExecContext(f.ctx, `DELETE FROM statefs_team_grant`); err != nil {
		t.Fatal(err)
	}

	// A direct grant's kinds that are not a list: the direct decode fails
	// (and the view's kinds with it).
	f.grant(ada.ID, "orders", cluster.GrantWrite)
	if _, err := f.store.db.ExecContext(f.ctx, `UPDATE statefs_grant SET kinds = '{"no":"list"}'::jsonb`); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.SeatAccess(f.ctx, tn.ID, ada.ID, "", 0); err == nil {
		t.Fatal("SeatAccess: corrupt direct kinds returned no error")
	}

	// A read grant keeps its bad kinds out of the view: only the direct
	// decode sees them.
	if _, err := f.store.db.ExecContext(f.ctx, `UPDATE statefs_grant SET access = 'read'`); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.SeatAccess(f.ctx, tn.ID, ada.ID, "", 0); err == nil {
		t.Fatal("SeatAccess: corrupt direct kinds on a read grant returned no error")
	}

	// A bad effective kinds value reaches decodeEffective's own check.
	if _, err := decodeEffective("write", `{"no":"list"}`, "[]"); err == nil {
		t.Fatal("decodeEffective: kinds that are not a list returned no error")
	}
}

// A page holds at most AccessPageMax facts, also when the caller asks for
// more, and its cursor then names the last one.
func TestAccessPageLimit(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ada := f.seat("ada", tn.ID)
	if _, err := f.store.db.ExecContext(f.ctx,
		`INSERT INTO statefs_cluster_namespace_pin (namespace, node_id, tenant_id, owner_membership_id)
		 SELECT 'ns-' || lpad(i::text, 4, '0'), $1, $2, $3 FROM generate_series(0, $4) AS i`,
		f.node, tn.ID, ada.ID, AccessPageMax); err != nil {
		t.Fatal(err)
	}

	for _, ask := range []int{0, AccessPageMax + 1, 1 << 20} {
		page, err := f.store.SeatAccess(f.ctx, tn.ID, ada.ID, "", ask)
		if err != nil {
			t.Fatal(err)
		}

		if len(page.Facts) != AccessPageMax || page.Next != page.Facts[AccessPageMax-1].Namespace {
			t.Fatalf("asked %d: %d facts, next %q", ask, len(page.Facts), page.Next)
		}
	}

	page, err := f.store.SeatAccess(f.ctx, tn.ID, ada.ID, "", 10)
	if err != nil || len(page.Facts) != 10 || page.Next != "ns-0009" {
		t.Fatalf("a page of 10: %d facts, next %q, %v", len(page.Facts), page.Next, err)
	}
}
