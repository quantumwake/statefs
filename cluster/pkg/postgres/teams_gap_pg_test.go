package postgres

import (
	"errors"
	"slices"
	"testing"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestStaleTeamGrantDoesNotCount is the incarnation on the view and on
// the grant list. A stale team grant adds no kinds, no source, and no
// row. A direct row over that stale grant does not replace a team.
func TestStaleTeamGrantDoesNotCount(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ada := f.seat("ada", tn.ID)
	lee := f.seat("lee", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ada.ID, scope: map[string]any{"team": "x"}})
	writers := f.makeTeam(tn.ID, "writers")
	reviewers := f.makeTeam(tn.ID, "reviewers")
	f.addToTeam(writers, tn.ID, ada.ID)
	f.addToTeam(reviewers, tn.ID, ada.ID)
	f.addToTeam(reviewers, tn.ID, lee.ID)
	f.teamGrant(writers, "orders", cluster.GrantWrite, nil)
	if _, err := f.store.db.ExecContext(f.ctx, `
		INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation)
		VALUES ($1, 'orders', 'write', '["post.decision"]', '40000000-0000-4000-8000-0000000000aa')
	`, reviewers); err != nil {
		t.Fatal(err)
	}

	got, err := f.store.EffectiveGrant(f.ctx, ada.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if got.Access != cluster.GrantWrite || len(got.Kinds) != 0 || !slices.Equal(got.Source, []string{"writers"}) {
		t.Fatalf("stale team grant changed the view: %+v", got)
	}

	f.grant(lee.ID, "orders", cluster.GrantRead)
	listed, err := f.store.ListGrants(f.ctx, tn.ID)
	if err != nil {
		t.Fatal(err)
	}

	var adaTeams []string
	var leeDirect bool
	for _, g := range listed {
		if g.MembershipID == ada.ID && g.Namespace == "orders" {
			adaTeams = append(adaTeams, g.Source)
			if len(g.Kinds) != 0 {
				t.Fatalf("ada row kinds %v", g.Kinds)
			}
		}

		if g.MembershipID == lee.ID && g.Namespace == "orders" && g.Source == cluster.GrantSourceDirect {
			leeDirect = true
			if g.ReplacesTeam {
				t.Fatal("a stale team grant is not a team grant the direct row replaces")
			}
		}

		if g.MembershipID == lee.ID && g.Source == "reviewers" {
			t.Fatal("a stale team grant is listed")
		}
	}

	if !slices.Equal(adaTeams, []string{"writers"}) || !leeDirect {
		t.Fatalf("list ada %v lee direct %v in %+v", adaTeams, leeDirect, listed)
	}
}

// TestStaleDirectGrantGivesNothing is the incarnation on a direct grant.
// The sweep does not run. The pin row is deleted and the grant row
// stays. The next pin of that name has another incarnation. The old
// row gives nothing, and a stale none does not hide a team grant on
// the new pin. A grant written on the new pin binds to it.
func TestStaleDirectGrantGivesNothing(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ada := f.seat("ada", tn.ID)
	lee := f.seat("lee", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ada.ID, createdBy: &ada.ID})
	f.grant(lee.ID, "orders", cluster.GrantRead)

	var first string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT incarnation::text FROM statefs_cluster_namespace_pin WHERE namespace = 'orders'`).Scan(&first); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.db.ExecContext(f.ctx, `DELETE FROM statefs_cluster_namespace_pin WHERE namespace = 'orders'`); err != nil {
		t.Fatal(err)
	}

	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ada.ID, createdBy: &ada.ID})

	var pinNow, grantLife string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT incarnation::text FROM statefs_cluster_namespace_pin WHERE namespace = 'orders'`).Scan(&pinNow); err != nil {
		t.Fatal(err)
	}

	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT incarnation::text FROM statefs_grant WHERE membership_id = $1 AND namespace = 'orders'`,
		lee.ID).Scan(&grantLife); err != nil {
		t.Fatal(err)
	}

	if grantLife != first || pinNow == first {
		t.Fatalf("grant life %s pin %s first pin %s", grantLife, pinNow, first)
	}

	got, err := f.store.EffectiveGrant(f.ctx, lee.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if got.Access != "" || len(got.Source) != 0 {
		t.Fatalf("stale direct grant gives %+v", got)
	}

	if listed := grantSources(t, f, tn.ID, lee.ID, "orders"); len(listed) != 0 {
		t.Fatalf("stale direct grant is listed: %v", listed)
	}

	if got := namespaceNames(t, f, tn.ID, lee.ID); len(got) != 0 {
		t.Fatalf("stale grant lists %v", got)
	}

	if got := namespaceNames(t, f, tn.ID, ada.ID); !slices.Equal(got, []string{"orders"}) {
		t.Fatalf("owner sees %v", got)
	}

	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_grant SET access = 'none' WHERE membership_id = $1 AND namespace = 'orders'`,
		lee.ID); err != nil {
		t.Fatal(err)
	}

	writers := f.makeTeam(tn.ID, "writers")
	f.addToTeam(writers, tn.ID, lee.ID)
	f.teamGrant(writers, "orders", cluster.GrantWrite, nil)
	got, err = f.store.EffectiveGrant(f.ctx, lee.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if got.Access != cluster.GrantWrite || !slices.Equal(got.Source, []string{"writers"}) {
		t.Fatalf("stale none hid the team grant: %+v", got)
	}

	f.grant(lee.ID, "orders", cluster.GrantRead)
	got, err = f.store.EffectiveGrant(f.ctx, lee.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if got.Access != cluster.GrantRead || !slices.Equal(got.Source, []string{cluster.GrantSourceDirect}) {
		t.Fatalf("new grant %+v", got)
	}

	var bound string
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT incarnation::text FROM statefs_grant WHERE membership_id = $1 AND namespace = 'orders'`,
		lee.ID).Scan(&bound); err != nil {
		t.Fatal(err)
	}

	if bound != pinNow {
		t.Fatalf("new grant bound to %s, pin is %s", bound, pinNow)
	}

	listed := grantSources(t, f, tn.ID, lee.ID, "orders")
	if !slices.Contains(listed, cluster.GrantSourceDirect) || !slices.Contains(listed, "writers") {
		t.Fatalf("new grant listed as %v", listed)
	}

	if got := namespaceNames(t, f, tn.ID, lee.ID); !slices.Equal(got, []string{"orders"}) {
		t.Fatalf("new grant lists %v", got)
	}
}

func grantSources(t *testing.T, f *fixture, tenantID, membershipID, namespace string) []string {
	t.Helper()
	listed, err := f.store.ListGrants(f.ctx, tenantID)
	if err != nil {
		t.Fatal(err)
	}

	var sources []string
	for _, g := range listed {
		if g.MembershipID == membershipID && g.Namespace == namespace {
			sources = append(sources, g.Source)
		}
	}

	return sources
}

func namespaceNames(t *testing.T, f *fixture, tenantID, viewer string) []string {
	t.Helper()
	rows, err := f.store.FindByName(f.ctx, tenantID, "", "", viewer, 20, 0, "")
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, row := range rows {
		names = append(names, row.Namespace)
	}

	return names
}

// TestReadTeamGrantListsNoKinds stores kinds on a read team grant.
// The list returns an empty kinds list.
func TestReadTeamGrantListsNoKinds(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ray := f.seat("ray", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &ray.ID})
	readers := f.makeTeam(tn.ID, "readers")
	f.addToTeam(readers, tn.ID, ray.ID)
	f.teamGrant(readers, "orders", cluster.GrantRead, []string{"post.decision"})
	listed, err := f.store.ListGrants(f.ctx, tn.ID)
	if err != nil {
		t.Fatal(err)
	}

	for _, g := range listed {
		if g.MembershipID == ray.ID && g.Source == "readers" {
			if g.Access != cluster.GrantRead || len(g.Kinds) != 0 {
				t.Fatalf("read team row %+v", g)
			}

			return
		}
	}

	t.Fatalf("read team row missing from %+v", listed)
}

// TestDirectReadDropsKinds stores kinds on a direct read row.
// The view returns no kinds.
func TestDirectReadDropsKinds(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	cy := f.seat("cy", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &cy.ID})
	if _, err := f.store.db.ExecContext(f.ctx, `
		INSERT INTO statefs_grant (membership_id, namespace, access, kinds, incarnation)
		SELECT $1, 'orders', 'read', '["post.decision"]', p.incarnation
		  FROM statefs_cluster_namespace_pin p
		 WHERE p.namespace = 'orders'
	`, cy.ID); err != nil {
		t.Fatal(err)
	}

	got, err := f.store.EffectiveGrant(f.ctx, cy.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if got.Access != cluster.GrantRead || len(got.Kinds) != 0 || !slices.Equal(got.Source, []string{cluster.GrantSourceDirect}) {
		t.Fatalf("direct read %+v", got)
	}
}

// TestTeamGrantOnAnotherTenantIsNotListed puts a team grant on a pin
// that belongs to another organization. The first organization's list
// does not show it.
func TestTeamGrantOnAnotherTenantIsNotListed(t *testing.T) {
	f := newFixture(t)
	home := f.tenant("acme", "")
	other := f.tenant("other", "")
	ana := f.seat("ana", home.ID)
	bee := f.seat("bee", other.ID)
	f.pin(pinSpec{namespace: "foreign", tenantID: other.ID, owner: &bee.ID})
	reviewers := f.makeTeam(home.ID, "reviewers")
	f.addToTeam(reviewers, home.ID, ana.ID)
	if _, err := f.store.db.ExecContext(f.ctx, `
		INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation)
		SELECT $1, 'foreign', 'read', '[]', p.incarnation
		  FROM statefs_cluster_namespace_pin p
		 WHERE p.namespace = 'foreign'
	`, reviewers); err != nil {
		t.Fatal(err)
	}

	listed, err := f.store.ListGrants(f.ctx, home.ID)
	if err != nil {
		t.Fatal(err)
	}

	for _, g := range listed {
		if g.Namespace == "foreign" {
			t.Fatalf("other organization's pin is listed: %+v", g)
		}
	}
}

// TestListingHidesNoneAndUnownedCreatedPins is the scope list and the
// name list. A direct none is not access. A sponsor sees the pin. A
// pin an application created stays hidden from a seat with no grant.
func TestListingHidesNoneAndUnownedCreatedPins(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	own := f.seat("own", tn.ID)
	pat := f.seat("pat", tn.ID)
	cy := f.seat("cy", tn.ID)
	fay := f.seat("fay", tn.ID)
	maker := f.seat("maker", tn.ID)
	if _, err := f.store.db.ExecContext(f.ctx, `UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, pat.ID, own.ID); err != nil {
		t.Fatal(err)
	}

	f.pin(pinSpec{
		namespace: "orders", tenantID: tn.ID, owner: &own.ID, createdBy: &own.ID,
		scope: map[string]any{"team": "s"},
	})
	f.pin(pinSpec{
		namespace: "made", tenantID: tn.ID, createdBy: &maker.ID,
		scope: map[string]any{"team": "c"},
	})
	if err := f.store.UpsertGrant(f.ctx, cy.ID, "orders", cluster.GrantNone, nil); err != nil {
		t.Fatal(err)
	}

	scoped := func(viewer string, scope map[string]any) []string {
		t.Helper()
		rows, err := f.store.FindByScope(f.ctx, scope, 20, "", viewer, tn.ID)
		if err != nil {
			t.Fatal(err)
		}

		var out []string
		for _, row := range rows {
			out = append(out, row.Namespace)
		}

		return out
	}
	named := func(viewer string) []string {
		t.Helper()
		rows, err := f.store.FindByName(f.ctx, tn.ID, "", "", viewer, 20, 0, "")
		if err != nil {
			t.Fatal(err)
		}

		var out []string
		for _, row := range rows {
			out = append(out, row.Namespace)
		}

		return out
	}

	if got := scoped(cy.ID, map[string]any{"team": "s"}); len(got) != 0 {
		t.Fatalf("none seat sees %v by scope", got)
	}

	if got := named(cy.ID); len(got) != 0 {
		t.Fatalf("none seat sees %v by name", got)
	}

	if got := scoped(pat.ID, map[string]any{"team": "s"}); !slices.Equal(got, []string{"orders"}) {
		t.Fatalf("sponsor sees %v by scope", got)
	}

	if got := scoped(fay.ID, map[string]any{"team": "c"}); len(got) != 0 {
		t.Fatalf("seat with no grant sees the created pin by scope: %v", got)
	}

	if got := named(fay.ID); len(got) != 0 {
		t.Fatalf("seat with no grant sees the created pin by name: %v", got)
	}
}

// TestTenantGrantCountsStayInTheTenant keeps a second organization's
// seat out of the first organization's counts.
func TestTenantGrantCountsStayInTheTenant(t *testing.T) {
	f := newFixture(t)
	home := f.tenant("acme", "")
	other := f.tenant("other", "")
	ana := f.seat("ana", home.ID)
	bee := f.seat("bee", other.ID)
	f.pin(pinSpec{namespace: "home-ns", tenantID: home.ID, owner: &ana.ID})
	f.pin(pinSpec{namespace: "other-ns", tenantID: other.ID, owner: &bee.ID})
	f.grant(ana.ID, "home-ns", cluster.GrantWrite)
	f.grant(bee.ID, "other-ns", cluster.GrantRead)
	counts, err := f.store.TenantGrantCounts(f.ctx, home.ID)
	if err != nil {
		t.Fatal(err)
	}

	if counts[ana.ID][cluster.GrantWrite] != 1 || len(counts[bee.ID]) != 0 {
		t.Fatalf("counts %+v", counts)
	}
}

// TestTrashedPinRejectsAGrant refuses a grant on a pin in the trash.
func TestTrashedPinRejectsAGrant(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	own := f.seat("own", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &own.ID})
	if _, err := f.store.TrashNamespace(f.ctx, "orders", nil); err != nil {
		t.Fatal(err)
	}

	err := f.store.UpsertGrant(f.ctx, own.ID, "orders", cluster.GrantRead, nil)
	if !errors.Is(err, ErrNamespaceNotPinned) {
		t.Fatalf("grant on a trashed pin: %v", err)
	}
}

// TestSponsorOfReadsTheInvitation returns the access stored on the
// invitation. A missing sponsor access is not own when the invitation
// says read.
func TestSponsorOfReadsTheInvitation(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	pat := f.seat("pat", tn.ID)
	child := f.seat("child", tn.ID)
	var invite string
	if err := f.store.db.QueryRowContext(f.ctx, `
		INSERT INTO statefs_invitation (tenant_id, token_hash, kind, sponsor_id, sponsor_access, expires_at)
		VALUES ($1, 'gap-read', 'agent', $2, 'read', now() + interval '1 day')
		RETURNING id::text
	`, tn.ID, pat.ID).Scan(&invite); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.db.ExecContext(f.ctx, `
		UPDATE statefs_identity SET invited_by = $1 WHERE id = $2
	`, invite, child.IdentityID); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.db.ExecContext(f.ctx, `
		UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2
	`, pat.ID, child.ID); err != nil {
		t.Fatal(err)
	}

	sponsor, access, err := f.store.SponsorOf(f.ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}

	if sponsor != pat.ID || access != "read" {
		t.Fatalf("sponsor %s access %s", sponsor, access)
	}

	noneID, noneAccess, err := f.store.SponsorOf(f.ctx, pat.ID)
	if err != nil || noneID != "" || noneAccess != "" {
		t.Fatalf("seat with no sponsor: %s %s %v", noneID, noneAccess, err)
	}

	missing, missingAccess, err := f.store.SponsorOf(f.ctx, "50000000-0000-4000-8000-000000000001")
	if err != nil || missing != "" || missingAccess != "" {
		t.Fatalf("unknown seat: %s %s %v", missing, missingAccess, err)
	}
}

// TestGrantAccessCheckRejectsAnotherValue is the boot check. access
// bogus is refused.
func TestGrantAccessCheckRejectsAnotherValue(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	own := f.seat("own", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &own.ID})
	_, err := f.store.db.ExecContext(f.ctx, `
		INSERT INTO statefs_grant (membership_id, namespace, access, incarnation)
		SELECT $1, 'orders', 'bogus', p.incarnation
		  FROM statefs_cluster_namespace_pin p
		 WHERE p.namespace = 'orders'
	`, own.ID)
	var pqe *pq.Error
	if !errors.As(err, &pqe) || pqe.Code != "23514" {
		t.Fatalf("access bogus: %v, want check_violation", err)
	}
}

// TestMoveAuditOrdersTeamGrantsByTeamID records two team grants in
// team-id order. The reversed comparator would list the higher id first.
func TestMoveAuditOrdersTeamGrantsByTeamID(t *testing.T) {
	f := newFixture(t)
	src := f.tenant("alpha", "")
	dst := f.tenant("beta", "")
	ownerSrc := f.seat("ada", src.ID)
	_ = f.seat("ada", dst.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: src.ID, owner: &ownerSrc.ID})
	alpha := f.makeTeam(src.ID, "alpha")
	bravo := f.makeTeam(src.ID, "bravo")
	f.teamGrant(alpha, "orders", cluster.GrantRead, nil)
	f.teamGrant(bravo, "orders", cluster.GrantWrite, nil)
	if _, err := f.moveOneTenant(src, dst, "orders", "ada", false); err != nil {
		t.Fatal(err)
	}

	audits, err := f.store.ListNamespaceMoves(f.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	if len(audits) != 1 || len(audits[0].TeamGrantsBefore) != 2 {
		t.Fatalf("audit %+v", audits)
	}

	first, second := audits[0].TeamGrantsBefore[0].TeamID, audits[0].TeamGrantsBefore[1].TeamID
	if first >= second {
		t.Fatalf("team grants %s then %s, want team id order", first, second)
	}
}

// TestDeleteGrantAndNamespaceGrants removes one grant, then every
// grant on the namespace.
func TestDeleteGrantAndNamespaceGrants(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	own := f.seat("own", tn.ID)
	lee := f.seat("lee", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &own.ID})
	f.grant(lee.ID, "orders", cluster.GrantRead)
	f.grant(own.ID, "orders", cluster.GrantWrite)
	ok, err := f.store.DeleteGrant(f.ctx, lee.ID, "orders")
	if err != nil || !ok {
		t.Fatalf("delete one grant: %v %v", ok, err)
	}

	n, err := f.store.DeleteGrantsForNamespace(f.ctx, "orders")
	if err != nil || n != 1 {
		t.Fatalf("delete namespace grants: %d %v", n, err)
	}
}
