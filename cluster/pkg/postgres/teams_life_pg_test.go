package postgres

import (
	"slices"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

func teamGrantRows(t *testing.T, f *fixture, namespace string) int {
	t.Helper()
	var n int
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT count(*) FROM statefs_team_grant WHERE namespace = $1`, namespace).Scan(&n); err != nil {
		t.Fatal(err)
	}

	return n
}

func pinIncarnationOf(t *testing.T, f *fixture, namespace string) string {
	t.Helper()
	var inc string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT incarnation::text FROM statefs_cluster_namespace_pin WHERE namespace = $1`, namespace).Scan(&inc); err != nil {
		t.Fatal(err)
	}

	return inc
}

// TestTeardownDeletesTeamGrants is W3. The grant sweep, Unpin, and the
// pending-delete unpin each remove the team grants with the namespace.
func TestTeardownDeletesTeamGrants(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ana := f.seat("ana", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ana.ID})
	f.pin(pinSpec{namespace: "ledger", tenantID: tn.ID, owner: &ana.ID})
	f.pin(pinSpec{namespace: "audit", tenantID: tn.ID, owner: &ana.ID})
	team := f.makeTeam(tn.ID, "reviewers")
	f.addToTeam(team, tn.ID, ana.ID)
	f.teamGrant(team, "orders", cluster.GrantRead, nil)
	f.teamGrant(team, "ledger", cluster.GrantRead, nil)
	f.teamGrant(team, "audit", cluster.GrantWrite, []string{"post.decision"})
	f.grant(ana.ID, "orders", cluster.GrantRead)

	removed, err := f.store.DeleteGrantsForNamespace(f.ctx, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if removed != 2 || teamGrantRows(t, f, "orders") != 0 {
		t.Fatalf("sweep removed %d, team rows %d", removed, teamGrantRows(t, f, "orders"))
	}

	if _, _, ok, err := f.store.NamespaceOwner(f.ctx, "orders"); err != nil || !ok {
		t.Fatalf("sweep removed the pin: ok %v err %v", ok, err)
	}

	if err := f.store.Unpin(f.ctx, "ledger"); err != nil {
		t.Fatal(err)
	}

	if teamGrantRows(t, f, "ledger") != 0 {
		t.Fatal("Unpin left a team grant")
	}

	if _, err := f.store.UnpinWithPendingDeletes(f.ctx, "audit", f.node, nil); err != nil {
		t.Fatal(err)
	}

	if teamGrantRows(t, f, "audit") != 0 {
		t.Fatal("pending unpin left a team grant")
	}
}

// TestRepinCarriesTeamGrants is W5. A repin to another group gives the
// team grants the pin's new incarnation. A same-group repin keeps it.
// A grant from an earlier life stays on that life.
func TestRepinCarriesTeamGrants(t *testing.T) {
	f := newFixture(t)
	other := "group-b"
	if err := f.store.Register(f.ctx, cluster.Node{ID: other, BaseURL: "http://member-b"}); err != nil {
		t.Fatal(err)
	}

	tn := f.tenant("acme", "")
	ana := f.seat("ana", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ana.ID})
	team := f.makeTeam(tn.ID, "reviewers")
	f.addToTeam(team, tn.ID, ana.ID)
	f.teamGrant(team, "orders", cluster.GrantWrite, []string{"post.decision"})
	before := pinIncarnationOf(t, f, "orders")
	if _, err := f.store.db.ExecContext(f.ctx, `
		INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation)
		VALUES ($1, 'orders', 'read', '[]', '40000000-0000-4000-8000-0000000000aa')
	`, team); err == nil {
		t.Fatal("a second grant on the same team and namespace must be refused")
	}

	staleTeam := f.makeTeam(tn.ID, "readers")
	if _, err := f.store.db.ExecContext(f.ctx, `
		INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation)
		VALUES ($1, 'orders', 'read', '[]', '40000000-0000-4000-8000-0000000000aa')
	`, staleTeam); err != nil {
		t.Fatal(err)
	}

	if err := f.store.Repin(f.ctx, "orders", f.node); err != nil {
		t.Fatal(err)
	}

	if pinIncarnationOf(t, f, "orders") != before {
		t.Fatal("a repin onto the same group changed the incarnation")
	}

	if err := f.store.Repin(f.ctx, "orders", other); err != nil {
		t.Fatal(err)
	}

	after := pinIncarnationOf(t, f, "orders")
	if after == before {
		t.Fatal("a repin to another group kept the incarnation")
	}

	var live, stale string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT incarnation::text FROM statefs_team_grant WHERE team_id = $1 AND namespace = 'orders'`, team).Scan(&live); err != nil {
		t.Fatal(err)
	}

	if live != after {
		t.Fatalf("live team grant incarnation %s, pin %s", live, after)
	}

	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT incarnation::text FROM statefs_team_grant WHERE team_id = $1 AND namespace = 'orders'`, staleTeam).Scan(&stale); err != nil {
		t.Fatal(err)
	}

	if stale != "40000000-0000-4000-8000-0000000000aa" {
		t.Fatalf("stale grant moved to %s", stale)
	}

	got, err := f.store.EffectiveGrant(f.ctx, ana.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if got.Access != cluster.GrantWrite || len(got.Source) != 1 || got.Source[0] != "reviewers" {
		t.Fatalf("effective after repin: %+v", got)
	}
}

// TestTeamGrantIgnoredOnNewIncarnation is S5. The pin is removed without
// the sweep. The next pin of that name has a new incarnation. The old
// team grant gives nothing.
func TestTeamGrantIgnoredOnNewIncarnation(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ana := f.seat("ana", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ana.ID})
	team := f.makeTeam(tn.ID, "reviewers")
	f.addToTeam(team, tn.ID, ana.ID)
	f.teamGrant(team, "orders", cluster.GrantWrite, []string{"post.decision"})
	if _, err := f.store.db.ExecContext(f.ctx, `DELETE FROM statefs_cluster_namespace_pin WHERE namespace = 'orders'`); err != nil {
		t.Fatal(err)
	}

	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ana.ID})
	got, err := f.store.EffectiveGrant(f.ctx, ana.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if got.Access != "" || len(got.Source) != 0 {
		t.Fatalf("old team grant matched the new pin: %+v", got)
	}

	listed, err := f.store.ListTeams(f.ctx, tn.ID, "")
	if err != nil || len(listed) != 1 || len(listed[0].Grants) != 0 {
		t.Fatalf("list %+v %v", listed, err)
	}
}

func grantIncarnationOf(t *testing.T, f *fixture, membershipID, namespace string) string {
	t.Helper()
	var inc string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT incarnation::text FROM statefs_grant WHERE membership_id = $1::uuid AND namespace = $2`,
		membershipID, namespace).Scan(&inc); err != nil {
		t.Fatal(err)
	}

	return inc
}

// TestRepinCarriesDirectGrants is the cross-group repin. The direct
// grants of this life move with the team grants. A direct read stays
// read. A direct none stays none. A grant from an earlier life stays.
func TestRepinCarriesDirectGrants(t *testing.T) {
	f := newFixture(t)
	other := "group-b"
	if err := f.store.Register(f.ctx, cluster.Node{ID: other, BaseURL: "http://member-b"}); err != nil {
		t.Fatal(err)
	}

	tn := f.tenant("acme", "")
	bob := f.seat("bob", tn.ID)
	cy := f.seat("cy", tn.ID)
	lee := f.seat("lee", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &bob.ID})
	team := f.makeTeam(tn.ID, "reviewers")
	f.addToTeam(team, tn.ID, bob.ID)
	f.addToTeam(team, tn.ID, cy.ID)
	f.teamGrant(team, "orders", cluster.GrantWrite, []string{"post.decision"})
	f.grant(bob.ID, "orders", cluster.GrantRead)
	f.grant(cy.ID, "orders", cluster.GrantNone)
	if _, err := f.store.db.ExecContext(f.ctx, `
		INSERT INTO statefs_grant (membership_id, namespace, access, kinds, incarnation)
		VALUES ($1, 'orders', 'read', '[]', '40000000-0000-4000-8000-0000000000bb')
	`, lee.ID); err != nil {
		t.Fatal(err)
	}

	before := pinIncarnationOf(t, f, "orders")
	if err := f.store.Repin(f.ctx, "orders", f.node); err != nil {
		t.Fatal(err)
	}

	if pinIncarnationOf(t, f, "orders") != before || grantIncarnationOf(t, f, bob.ID, "orders") != before {
		t.Fatal("a repin onto the same group moved a direct grant")
	}

	if err := f.store.Repin(f.ctx, "orders", other); err != nil {
		t.Fatal(err)
	}

	after := pinIncarnationOf(t, f, "orders")
	if after == before {
		t.Fatal("a repin to another group kept the incarnation")
	}

	if grantIncarnationOf(t, f, bob.ID, "orders") != after || grantIncarnationOf(t, f, cy.ID, "orders") != after {
		t.Fatal("a direct grant of this life stayed on the old incarnation")
	}

	if grantIncarnationOf(t, f, lee.ID, "orders") != "40000000-0000-4000-8000-0000000000bb" {
		t.Fatal("a direct grant from an earlier life moved")
	}

	bobGrant, err := f.store.EffectiveGrant(f.ctx, bob.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if bobGrant.Access != cluster.GrantRead || !slices.Equal(bobGrant.Source, []string{cluster.GrantSourceDirect}) {
		t.Fatalf("bob after repin: %+v", bobGrant)
	}

	cyGrant, err := f.store.EffectiveGrant(f.ctx, cy.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if cyGrant.Access != "" || !slices.Equal(cyGrant.Source, []string{cluster.GrantSourceDirect}) {
		t.Fatalf("cy after repin: %+v", cyGrant)
	}

	leeGrant, err := f.store.EffectiveGrant(f.ctx, lee.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if leeGrant.Access != "" || len(leeGrant.Source) != 0 {
		t.Fatalf("a grant from an earlier life applied: %+v", leeGrant)
	}
}

// TestTeamGrantNamesCountsATrashedPin is rule 8 on a trashed pin.
// A team grant of this life still counts. A grant from another life
// does not.
func TestTeamGrantNamesCountsATrashedPin(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ana := f.seat("ana", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ana.ID})
	f.pin(pinSpec{namespace: "old", tenantID: tn.ID, owner: &ana.ID})
	team := f.makeTeam(tn.ID, "reviewers")
	f.addToTeam(team, tn.ID, ana.ID)
	f.teamGrant(team, "orders", cluster.GrantWrite, []string{"post.decision"})
	f.teamGrant(team, "old", cluster.GrantWrite, nil)
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_team_grant SET incarnation = '40000000-0000-4000-8000-0000000000aa' WHERE namespace = 'old'`); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.TrashNamespace(f.ctx, "orders", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.TrashNamespace(f.ctx, "old", nil); err != nil {
		t.Fatal(err)
	}

	names, err := f.store.TeamGrantNames(f.ctx, ana.ID, "orders")
	if err != nil || !slices.Equal(names, []string{"reviewers"}) {
		t.Fatalf("trashed pin names %v %v", names, err)
	}

	stale, err := f.store.TeamGrantNames(f.ctx, ana.ID, "old")
	if err != nil || len(stale) != 0 {
		t.Fatalf("other life names %v %v", stale, err)
	}
}

// TestSeatTeamListOmitsAHiddenGrant is MX-7. A seat's own team list
// does not name a namespace that the seat's direct grant hides. The
// full list still shows the team grant. A direct grant from another
// life does not hide it.
func TestSeatTeamListOmitsAHiddenGrant(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	bob := f.seat("bob", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &bob.ID})
	f.pin(pinSpec{namespace: "ledger", tenantID: tn.ID, owner: &bob.ID})
	f.pin(pinSpec{namespace: "old", tenantID: tn.ID, owner: &bob.ID})
	team := f.makeTeam(tn.ID, "reviewers")
	f.addToTeam(team, tn.ID, bob.ID)
	f.teamGrant(team, "orders", cluster.GrantWrite, []string{"post.decision"})
	f.teamGrant(team, "ledger", cluster.GrantRead, nil)
	f.teamGrant(team, "old", cluster.GrantWrite, nil)
	f.grant(bob.ID, "orders", cluster.GrantNone)
	f.grant(bob.ID, "ledger", cluster.GrantRead)
	if _, err := f.store.db.ExecContext(f.ctx, `
		INSERT INTO statefs_grant (membership_id, namespace, access, kinds, incarnation)
		VALUES ($1, 'old', 'none', '[]', '40000000-0000-4000-8000-0000000000bb')
	`, bob.ID); err != nil {
		t.Fatal(err)
	}

	own, err := f.store.ListTeams(f.ctx, tn.ID, bob.ID)
	if err != nil || len(own) != 1 || len(own[0].Grants) != 1 || own[0].Grants[0].Namespace != "old" {
		t.Fatalf("seat list %+v %v", own, err)
	}

	all, err := f.store.ListTeams(f.ctx, tn.ID, "")
	if err != nil || len(all) != 1 || len(all[0].Grants) != 3 {
		t.Fatalf("full list %+v %v", all, err)
	}
}
