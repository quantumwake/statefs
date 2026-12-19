// teams_pg_test.go — the effective-grant view against a real Postgres.
// The harness and the skip rule live in namespacemove_pg_test.go.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

func (f *fixture) makeTeam(tenantID, name string) string {
	f.t.Helper()
	var id string
	err := f.store.db.QueryRowContext(f.ctx,
		`INSERT INTO statefs_team (tenant_id, name) VALUES ($1, $2) RETURNING id::text`,
		tenantID, name).Scan(&id)
	if err != nil {
		f.t.Fatalf("team %s: %v", name, err)
	}

	return id
}

func (f *fixture) addToTeam(teamID, tenantID, membershipID string) {
	f.t.Helper()
	_, err := f.store.db.ExecContext(f.ctx,
		`INSERT INTO statefs_team_member (team_id, membership_id, tenant_id) VALUES ($1, $2, $3)`,
		teamID, membershipID, tenantID)
	if err != nil {
		f.t.Fatalf("seat %s in team %s: %v", membershipID, teamID, err)
	}
}

func (f *fixture) teamGrant(teamID, namespace, access string, kinds []string) {
	f.t.Helper()
	if kinds == nil {
		kinds = []string{}
	}

	raw, err := json.Marshal(kinds)
	if err != nil {
		f.t.Fatal(err)
	}

	res, err := f.store.db.ExecContext(f.ctx,
		`INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation)
		 SELECT $1, $2, $3, $4::jsonb, p.incarnation
		   FROM statefs_cluster_namespace_pin p
		  WHERE p.namespace = $2`,
		teamID, namespace, access, string(raw))
	if err != nil {
		f.t.Fatalf("team grant %s on %s: %v", teamID, namespace, err)
	}

	n, _ := res.RowsAffected()
	if n != 1 {
		f.t.Fatalf("team grant %s on %s wrote %d rows", teamID, namespace, n)
	}
}

func grantSame(got, want cluster.EffectiveGrant) bool {
	return got.Access == want.Access && slices.Equal(got.Kinds, want.Kinds) && slices.Equal(got.Source, want.Source)
}

// TestEffectiveGrantViewMatchesResolver inserts the §6.3 rows and reads
// the view. The view must answer what ResolveGrant answers. A stale
// incarnation is not an input to either side.
func TestEffectiveGrantViewMatchesResolver(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	owner := f.seat("own", tn.ID)
	f.pin(pinSpec{
		namespace: "orders", tenantID: tn.ID, owner: &owner.ID,
		displayName: "orders", scope: map[string]any{"team": "x"},
	})

	reviewers := f.makeTeam(tn.ID, "reviewers")
	readers := f.makeTeam(tn.ID, "readers")
	writers := f.makeTeam(tn.ID, "writers")
	alpha := f.makeTeam(tn.ID, "alpha")
	zeta := f.makeTeam(tn.ID, "zeta")
	stale := f.makeTeam(tn.ID, "stale")
	f.teamGrant(reviewers, "orders", cluster.GrantWrite, []string{"post.decision"})
	f.teamGrant(readers, "orders", cluster.GrantRead, []string{"post.decision"})
	f.teamGrant(writers, "orders", cluster.GrantWrite, nil)
	f.teamGrant(alpha, "orders", cluster.GrantWrite, []string{"a", "c"})
	f.teamGrant(zeta, "orders", cluster.GrantWrite, []string{"b", "a"})
	f.teamGrant(stale, "orders", cluster.GrantWrite, []string{"post.decision"})
	f.pin(pinSpec{
		namespace: "mix", tenantID: tn.ID, owner: &owner.ID,
		displayName: "mix",
	})
	f.pin(pinSpec{
		namespace: "bytes", tenantID: tn.ID, owner: &owner.ID,
		displayName: "bytes",
	})
	beta := f.makeTeam(tn.ID, "Beta")
	// readers and reviewers share post.decision on orders, so a union
	// hides kinds that leak from a read team. mix separates them.
	f.teamGrant(readers, "mix", cluster.GrantRead, []string{"x"})
	f.teamGrant(writers, "mix", cluster.GrantWrite, nil)
	f.teamGrant(alpha, "bytes", cluster.GrantWrite, []string{"a"})
	f.teamGrant(beta, "bytes", cluster.GrantWrite, []string{"b"})
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_team_grant SET incarnation = gen_random_uuid()
		  WHERE team_id = $1 AND namespace = 'orders'`, stale); err != nil {
		t.Fatal(err)
	}

	reviewer := cluster.TeamGrant{Name: "reviewers", Access: cluster.GrantWrite, Kinds: []string{"post.decision"}}
	reader := cluster.TeamGrant{Name: "readers", Access: cluster.GrantRead, Kinds: []string{"post.decision"}}
	writer := cluster.TeamGrant{Name: "writers", Access: cluster.GrantWrite}
	alphaG := cluster.TeamGrant{Name: "alpha", Access: cluster.GrantWrite, Kinds: []string{"a", "c"}}
	zetaG := cluster.TeamGrant{Name: "zeta", Access: cluster.GrantWrite, Kinds: []string{"b", "a"}}

	cases := []struct {
		name   string
		ns     string
		seat   string
		teams  []string
		direct cluster.DirectGrant
		input  []cluster.TeamGrant
	}{
		{name: "example 1", seat: "ana", teams: []string{readers, reviewers}, input: []cluster.TeamGrant{reader, reviewer}},
		{name: "example 2", seat: "ben", teams: []string{writers}, input: []cluster.TeamGrant{writer}},
		{
			name: "example 3", seat: "cy", teams: []string{reviewers},
			direct: cluster.DirectGrant{Exists: true, Access: cluster.GrantRead},
			input:  []cluster.TeamGrant{reviewer},
		},
		{
			name: "example 4", seat: "dee", teams: []string{reviewers},
			direct: cluster.DirectGrant{Exists: true, Access: cluster.GrantWrite, Kinds: []string{}},
			input:  []cluster.TeamGrant{reviewer},
		},
		{
			name: "example 5", seat: "eve",
			direct: cluster.DirectGrant{Exists: true, Access: cluster.GrantWrite, Kinds: []string{"post.decision"}},
		},
		{name: "example 6", seat: "fay"},
		{name: "example 8", seat: "bot", teams: []string{writers}, input: []cluster.TeamGrant{writer}},
		{
			name: "direct none", seat: "nil", teams: []string{reviewers},
			direct: cluster.DirectGrant{Exists: true, Access: cluster.GrantNone, Kinds: []string{"post.decision"}},
			input:  []cluster.TeamGrant{reviewer},
		},
		{name: "kind order", seat: "ora", teams: []string{zeta, alpha}, input: []cluster.TeamGrant{zetaG, alphaG}},
		{name: "stale incarnation gives nothing", seat: "old", teams: []string{stale}},
		{
			name:  "a read team's kinds do not join a write team",
			ns:    "mix",
			seat:  "mix",
			teams: []string{readers, writers},
			input: []cluster.TeamGrant{
				{Name: "readers", Access: cluster.GrantRead, Kinds: []string{"x"}},
				{Name: "writers", Access: cluster.GrantWrite},
			},
		},
		{
			name:  "team names sort by byte order",
			ns:    "bytes",
			seat:  "lex",
			teams: []string{alpha, beta},
			input: []cluster.TeamGrant{
				{Name: "alpha", Access: cluster.GrantWrite, Kinds: []string{"a"}},
				{Name: "Beta", Access: cluster.GrantWrite, Kinds: []string{"b"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns := tc.ns
			if ns == "" {
				ns = "orders"
			}

			seat := f.seat(tc.seat, tn.ID)
			for _, teamID := range tc.teams {
				f.addToTeam(teamID, tn.ID, seat.ID)
			}

			if tc.direct.Exists {
				if tc.direct.Access == cluster.GrantWrite && tc.direct.Kinds != nil {
					if err := f.store.UpsertGrantKinds(f.ctx, seat.ID, ns, tc.direct.Access, tc.direct.Kinds, nil); err != nil {
						t.Fatal(err)
					}
				} else if err := f.store.UpsertGrant(f.ctx, seat.ID, ns, tc.direct.Access, nil); err != nil {
					t.Fatal(err)
				}
			}

			want := cluster.ResolveGrant(tc.direct, tc.input)
			got, err := f.store.EffectiveGrant(f.ctx, seat.ID, ns)
			if err != nil {
				t.Fatal(err)
			}

			if !grantSame(got, want) {
				t.Fatalf("view access %q kinds %v source %v, resolver access %q kinds %v source %v",
					got.Access, got.Kinds, got.Source, want.Access, want.Kinds, want.Source)
			}
		})
	}

	// A team grant cannot store none. A direct grant can.
	var rejected error
	_, rejected = f.store.db.ExecContext(f.ctx,
		`INSERT INTO statefs_team_grant (team_id, namespace, access, incarnation)
		 SELECT $1, 'orders', 'none', p.incarnation
		   FROM statefs_cluster_namespace_pin p WHERE p.namespace = 'orders'`, reviewers)
	var pqe *pq.Error
	if !errors.As(rejected, &pqe) || pqe.Code != "23514" {
		t.Fatalf("team grant none: %v, want check_violation", rejected)
	}
}

// TestListingMatchesTicket checks readers R1 to R7 on one fixture.
// A seat in two teams sees the pin once. A direct none is no access.
// A sponsor of the owner sees the listing and has no grant. This test
// does not read the namespace record.
func TestListingMatchesTicket(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	own := f.seat("own", tn.ID)
	pat := f.seat("pat", tn.ID)
	f.pin(pinSpec{
		namespace: "orders", tenantID: tn.ID, owner: &own.ID,
		displayName: "orders", scope: map[string]any{"team": "x"},
	})
	f.pin(pinSpec{
		namespace: "secret", tenantID: tn.ID, owner: &own.ID,
		displayName: "secret", scope: map[string]any{"team": "y"},
	})
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, pat.ID, own.ID); err != nil {
		t.Fatal(err)
	}

	reviewers := f.makeTeam(tn.ID, "reviewers")
	readers := f.makeTeam(tn.ID, "readers")
	f.teamGrant(reviewers, "orders", cluster.GrantWrite, []string{"post.decision"})
	f.teamGrant(readers, "orders", cluster.GrantRead, nil)

	ana := f.seat("ana", tn.ID)
	f.addToTeam(reviewers, tn.ID, ana.ID)
	f.addToTeam(readers, tn.ID, ana.ID)
	cy := f.seat("cy", tn.ID)
	f.addToTeam(reviewers, tn.ID, cy.ID)
	if err := f.store.UpsertGrant(f.ctx, cy.ID, "orders", cluster.GrantNone, nil); err != nil {
		t.Fatal(err)
	}

	lee := f.seat("lee", tn.ID)
	f.grant(lee.ID, "orders", cluster.GrantRead)
	fay := f.seat("fay", tn.ID)

	names := func(viewer string) []string {
		t.Helper()
		rows, err := f.store.FindByName(f.ctx, tn.ID, "", "", viewer, 20, 0, "")
		if err != nil {
			t.Fatal(err)
		}

		var out []string
		for _, row := range rows {
			out = append(out, row.Namespace)
		}

		scoped, err := f.store.FindByScope(f.ctx, map[string]any{"team": "x"}, 20, "", viewer, tn.ID)
		if err != nil {
			t.Fatal(err)
		}

		if viewer == ana.ID && (len(scoped) != 1 || scoped[0].Namespace != "orders") {
			t.Fatalf("scope list for ana: %+v", scoped)
		}

		return out
	}
	count := func(viewer string) int {
		t.Helper()
		got, err := f.store.NamespaceClassCounts(f.ctx, TenantNamespaceFilter{TenantID: tn.ID, Viewer: viewer})
		if err != nil {
			t.Fatal(err)
		}

		return got.All
	}

	anaNames := names(ana.ID)
	if len(anaNames) != 1 || anaNames[0] != "orders" {
		t.Fatalf("ana sees %v", anaNames)
	}

	if count(ana.ID) != 1 {
		t.Fatalf("ana's class count = %d, want 1", count(ana.ID))
	}

	access, err := f.store.GrantFor(f.ctx, ana.ID, "orders")
	if err != nil || access != cluster.GrantWrite {
		t.Fatalf("ana GrantFor = %q, %v", access, err)
	}

	_, kinds, err := f.store.KindsFor(f.ctx, ana.ID, "orders")
	if err != nil || !slices.Equal(kinds, []string{"post.decision"}) {
		t.Fatalf("ana kinds %v, %v", kinds, err)
	}

	counts, err := f.store.TenantGrantCounts(f.ctx, tn.ID)
	if err != nil {
		t.Fatal(err)
	}

	if counts[ana.ID][cluster.GrantWrite] != 1 || counts[ana.ID][cluster.GrantRead] != 0 {
		t.Fatalf("ana counts %v", counts[ana.ID])
	}

	if access, err = f.store.GrantFor(f.ctx, cy.ID, "orders"); err != nil || access != "" {
		t.Fatalf("cy GrantFor = %q, %v", access, err)
	}

	cyNames := names(cy.ID)
	if len(cyNames) != 0 {
		t.Fatalf("cy sees %v, want nothing", cyNames)
	}

	if count(cy.ID) != 0 {
		t.Fatalf("cy count = %d, want 0", count(cy.ID))
	}

	// A direct none is a row in the view and it is not a count. A read
	// or write key of zero would still pass if a "none" key were counted.
	if len(counts[cy.ID]) != 0 {
		t.Fatalf("cy counts %v, want an empty map", counts[cy.ID])
	}

	if access, err = f.store.GrantFor(f.ctx, lee.ID, "orders"); err != nil || access != cluster.GrantRead {
		t.Fatalf("lee GrantFor = %q, %v", access, err)
	}

	leeNames := names(lee.ID)
	if len(leeNames) != 1 || leeNames[0] != "orders" {
		t.Fatalf("lee sees %v", leeNames)
	}

	if counts[lee.ID][cluster.GrantRead] != 1 {
		t.Fatalf("lee counts %v", counts[lee.ID])
	}

	if len(names(fay.ID)) != 0 || count(fay.ID) != 0 {
		t.Fatalf("fay sees %v count %d", names(fay.ID), count(fay.ID))
	}

	// Sponsorship opens the listing. It is not a grant. This test does
	// not read the namespace record.
	patNames := names(pat.ID)
	if len(patNames) != 2 {
		t.Fatalf("sponsor sees %v, want orders and secret", patNames)
	}

	if access, err = f.store.GrantFor(f.ctx, pat.ID, "orders"); err != nil || access != "" {
		t.Fatalf("sponsor GrantFor = %q, %v", access, err)
	}

	listed, err := f.store.ListGrants(f.ctx, tn.ID)
	if err != nil {
		t.Fatal(err)
	}

	var anaSources []string
	var cyDirect, cyTeam bool
	for _, g := range listed {
		if g.MembershipID == ana.ID && g.Namespace == "orders" {
			anaSources = append(anaSources, g.Source)
			if g.ReplacesTeam {
				t.Fatal("a team row is not a direct row")
			}
		}

		if g.MembershipID == cy.ID && g.Namespace == "orders" && g.Source == cluster.GrantSourceDirect {
			cyDirect = true
			if g.Access != cluster.GrantNone || !g.ReplacesTeam {
				t.Fatalf("cy direct row: %+v", g)
			}
		}

		if g.MembershipID == cy.ID && g.Source == "reviewers" {
			cyTeam = true
		}

		if g.MembershipID == lee.ID && (g.Source != cluster.GrantSourceDirect || g.ReplacesTeam) {
			t.Fatalf("lee row: %+v", g)
		}
	}

	slices.Sort(anaSources)
	if !slices.Equal(anaSources, []string{"readers", "reviewers"}) {
		t.Fatalf("ana sources %v", anaSources)
	}

	if !cyDirect || !cyTeam {
		t.Fatalf("cy list direct=%v team=%v in %+v", cyDirect, cyTeam, listed)
	}
}

// TestTeamMemberRejectsOtherTenant is the composite foreign key. A seat
// of another organization cannot be inserted into the team.
func TestTeamMemberRejectsOtherTenant(t *testing.T) {
	f := newFixture(t)
	home := f.tenant("acme", "")
	other := f.tenant("other", "")
	team := f.makeTeam(home.ID, "reviewers")
	outsider := f.seat("bee", other.ID)
	_, err := f.store.db.ExecContext(f.ctx,
		`INSERT INTO statefs_team_member (team_id, membership_id, tenant_id) VALUES ($1, $2, $3)`,
		team, outsider.ID, home.ID)
	var pqe *pq.Error
	if !errors.As(err, &pqe) || pqe.Code != "23503" {
		t.Fatalf("other tenant's seat in the team: %v, want foreign_key_violation", err)
	}
}

// TestTeamGrantIgnoresPinInAnotherTenant is the pin's tenant join.
// The team grant stores the pin's incarnation, and the namespaces
// match. The pin belongs to the other organization, so the view has
// no row.
func TestTeamGrantIgnoresPinInAnotherTenant(t *testing.T) {
	f := newFixture(t)
	home := f.tenant("acme", "")
	other := f.tenant("other", "")
	outsider := f.seat("bee", other.ID)
	f.pin(pinSpec{
		namespace: "foreign", tenantID: other.ID, owner: &outsider.ID,
		displayName: "foreign",
	})
	team := f.makeTeam(home.ID, "reviewers")
	homeSeat := f.seat("ana", home.ID)
	f.addToTeam(team, home.ID, homeSeat.ID)
	f.teamGrant(team, "foreign", cluster.GrantWrite, []string{"x"})

	got, err := f.store.EffectiveGrant(f.ctx, homeSeat.ID, "foreign")
	if err != nil {
		t.Fatal(err)
	}

	if !grantSame(got, cluster.EffectiveGrant{}) {
		t.Fatalf("pin in another tenant: access %q kinds %v source %v, want no row", got.Access, got.Kinds, got.Source)
	}
}

// TestTeamNameRejectsEmptyAndDirect is the name check. A team named
// direct would show up as a direct grant. An empty name is not a team.
func TestTeamNameRejectsEmptyAndDirect(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	f.makeTeam(tn.ID, "reviewers")
	for _, name := range []string{"", "direct"} {
		_, err := f.store.db.ExecContext(f.ctx,
			`INSERT INTO statefs_team (tenant_id, name) VALUES ($1, $2)`, tn.ID, name)
		var pqe *pq.Error
		if !errors.As(err, &pqe) || pqe.Code != "23514" {
			t.Fatalf("team %q: %v, want check_violation", name, err)
		}
	}
}

// TestTrashedPinIsAbsentFromGrantAndListing is the count and the
// listing. A grant on a trashed pin is no row. A live pin is still
// counted and still listed.
func TestTrashedPinIsAbsentFromGrantAndListing(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ana := f.seat("ana", tn.ID)
	f.pin(pinSpec{namespace: "live", tenantID: tn.ID, owner: &ana.ID, displayName: "live"})
	f.pin(pinSpec{namespace: "gone", tenantID: tn.ID, owner: &ana.ID, displayName: "gone"})
	f.pin(pinSpec{namespace: "teamgone", tenantID: tn.ID, owner: &ana.ID, displayName: "teamgone"})
	f.grant(ana.ID, "live", cluster.GrantWrite)
	f.grant(ana.ID, "gone", cluster.GrantWrite)
	team := f.makeTeam(tn.ID, "writers")
	f.addToTeam(team, tn.ID, ana.ID)
	f.teamGrant(team, "teamgone", cluster.GrantWrite, []string{"k"})
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_namespace_pin SET deleted_at = now() WHERE namespace IN ('gone', 'teamgone')`); err != nil {
		t.Fatal(err)
	}

	for _, ns := range []string{"gone", "teamgone"} {
		got, err := f.store.EffectiveGrant(f.ctx, ana.ID, ns)
		if err != nil {
			t.Fatal(err)
		}

		if !grantSame(got, cluster.EffectiveGrant{}) {
			t.Fatalf("%s: access %q kinds %v source %v, want no row", ns, got.Access, got.Kinds, got.Source)
		}

		access, err := f.store.GrantFor(f.ctx, ana.ID, ns)
		if err != nil || access != "" {
			t.Fatalf("%s GrantFor = %q, %v", ns, access, err)
		}
	}

	live, err := f.store.EffectiveGrant(f.ctx, ana.ID, "live")
	if err != nil || live.Access != cluster.GrantWrite {
		t.Fatalf("live grant: %+v %v", live, err)
	}

	counts, err := f.store.TenantGrantCounts(f.ctx, tn.ID)
	if err != nil {
		t.Fatal(err)
	}

	if counts[ana.ID][cluster.GrantWrite] != 1 || len(counts[ana.ID]) != 1 {
		t.Fatalf("counts %v, want one write", counts[ana.ID])
	}

	rows, err := f.store.FindByName(f.ctx, tn.ID, "", "", ana.ID, 20, 0, "")
	if err != nil {
		t.Fatal(err)
	}

	var listed []string
	for _, row := range rows {
		listed = append(listed, row.Namespace)
	}

	if !slices.Equal(listed, []string{"live"}) {
		t.Fatalf("listing %v, want live only", listed)
	}
}

// TestTrashedDirectNoneStaysVisibleToTheGraph is the trashed-pin path
// of the grant list. The graph drops a team edge only when that list
// contains the direct none. A direct read or write on a trashed pin
// stays out of the list. The ticket, the count, and the namespace
// listing still omit the trashed pin.
func TestTrashedDirectNoneStaysVisibleToTheGraph(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	ana := f.seat("ana", tn.ID)
	f.pin(pinSpec{namespace: "hidden", tenantID: tn.ID, owner: &ana.ID, displayName: "hidden"})
	f.pin(pinSpec{namespace: "live", tenantID: tn.ID, owner: &ana.ID, displayName: "live"})
	f.pin(pinSpec{namespace: "oldwrite", tenantID: tn.ID, owner: &ana.ID, displayName: "oldwrite"})
	f.grant(ana.ID, "hidden", cluster.GrantNone)
	f.grant(ana.ID, "live", cluster.GrantRead)
	f.grant(ana.ID, "oldwrite", cluster.GrantWrite)
	team := f.makeTeam(tn.ID, "writers")
	f.addToTeam(team, tn.ID, ana.ID)
	f.teamGrant(team, "hidden", cluster.GrantWrite, nil)
	f.teamGrant(team, "live", cluster.GrantRead, nil)
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_namespace_pin SET deleted_at = now() WHERE namespace IN ('hidden', 'oldwrite')`); err != nil {
		t.Fatal(err)
	}

	got, err := f.store.EffectiveGrant(f.ctx, ana.ID, "hidden")
	if err != nil {
		t.Fatal(err)
	}

	if !grantSame(got, cluster.EffectiveGrant{}) {
		t.Fatalf("hidden ticket: %+v, want no row", got)
	}

	access, err := f.store.GrantFor(f.ctx, ana.ID, "hidden")
	if err != nil || access != "" {
		t.Fatalf("hidden GrantFor = %q, %v", access, err)
	}

	live, err := f.store.EffectiveGrant(f.ctx, ana.ID, "live")
	if err != nil || live.Access != cluster.GrantRead || !slices.Equal(live.Source, []string{cluster.GrantSourceDirect}) {
		t.Fatalf("live grant: %+v %v", live, err)
	}

	counts, err := f.store.TenantGrantCounts(f.ctx, tn.ID)
	if err != nil {
		t.Fatal(err)
	}

	if counts[ana.ID][cluster.GrantRead] != 1 || len(counts[ana.ID]) != 1 {
		t.Fatalf("counts %v, want one read", counts[ana.ID])
	}

	if names := namespaceNames(t, f, tn.ID, ana.ID); !slices.Equal(names, []string{"live"}) {
		t.Fatalf("listing %v, want live only", names)
	}

	listed, err := f.store.ListGrants(f.ctx, tn.ID)
	if err != nil {
		t.Fatal(err)
	}

	var hiddenNone, hiddenTeam, liveDirect, liveTeam bool
	for _, g := range listed {
		if g.Namespace == "oldwrite" {
			t.Fatalf("trashed write is listed: %+v", g)
		}

		switch {
		case g.MembershipID == ana.ID && g.Namespace == "hidden" && g.Source == cluster.GrantSourceDirect:
			if g.Access != cluster.GrantNone || !g.ReplacesTeam {
				t.Fatalf("hidden direct: %+v", g)
			}

			hiddenNone = true
		case g.MembershipID == ana.ID && g.Namespace == "hidden" && g.Source == "writers":
			if g.Access != cluster.GrantWrite {
				t.Fatalf("hidden team: %+v", g)
			}

			hiddenTeam = true
		case g.MembershipID == ana.ID && g.Namespace == "live" && g.Source == cluster.GrantSourceDirect:
			if g.Access != cluster.GrantRead {
				t.Fatalf("live direct: %+v", g)
			}

			liveDirect = true
		case g.MembershipID == ana.ID && g.Namespace == "live" && g.Source == "writers":
			if g.Access != cluster.GrantRead || len(g.Kinds) != 0 {
				t.Fatalf("live team: %+v", g)
			}

			liveTeam = true
		}
	}

	if !hiddenNone || !hiddenTeam || !liveDirect || !liveTeam {
		t.Fatalf("list none=%v team=%v live=%v liveTeam=%v rows=%+v", hiddenNone, hiddenTeam, liveDirect, liveTeam, listed)
	}
}

// TestMoveMergeKeepsNoneOverRead is the move's grant write. none and
// read, in either order, store none. write still wins over none.
func TestMoveMergeKeepsNoneOverRead(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	seat := f.seat("ada", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &seat.ID, displayName: "orders"})

	cases := []struct {
		first, second, want string
	}{
		{"none", "read", "none"},
		{"read", "none", "none"},
		{"none", "write", "write"},
		{"write", "none", "write"},
	}
	for _, tc := range cases {
		t.Run(tc.first+" then "+tc.second, func(t *testing.T) {
			tx, err := f.store.db.BeginTx(f.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() })
			if _, err := tx.ExecContext(f.ctx, `DELETE FROM statefs_grant WHERE namespace = 'orders'`); err != nil {
				t.Fatal(err)
			}

			for _, access := range []string{tc.first, tc.second} {
				if err := insertGrantRow(f.ctx, tx, "orders", GrantRow{MembershipID: seat.ID, Access: access}); err != nil {
					t.Fatal(err)
				}
			}

			var got string
			if err := tx.QueryRowContext(f.ctx,
				`SELECT access FROM statefs_grant WHERE membership_id = $1 AND namespace = 'orders'`,
				seat.ID).Scan(&got); err != nil {
				t.Fatal(err)
			}

			if got != tc.want {
				t.Fatalf("stored %q, want %q", got, tc.want)
			}
		})
	}
}

// moveOneTenant moves one namespace. The owner username is seated in both
// organizations. A team grant is not a seat grant and is not mapped.
func (f *fixture) moveOneTenant(from, to Tenant, namespace, owner string, dry bool) (NamespaceMovePlan, error) {
	return f.store.MoveNamespaces(f.ctx, NamespaceMoveRequest{
		FromTenant: from.Slug, ToTenant: to.Slug, Namespaces: []string{namespace},
		Owners: map[string]string{owner: owner}, DryRun: dry,
		MovedBy: "console", Note: "organization change",
	})
}

func teamGrantSnapshot(t *testing.T, s *Store, namespace string) []string {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT team_id::text, access, kinds::text, incarnation::text
		   FROM statefs_team_grant WHERE namespace = $1 ORDER BY team_id`, namespace)
	if err != nil {
		t.Fatal(err)
	}

	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, access, kinds, incarnation string
		if err := rows.Scan(&id, &access, &kinds, &incarnation); err != nil {
			t.Fatal(err)
		}

		out = append(out, id+"|"+access+"|"+kinds+"|"+incarnation)
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	return out
}

// TestMoveDropsTeamGrantsAndAForwardMoveDoesNotRestoreThem is RFC-0039
// §6.2. A move removes the old organization's team grants. A later
// forward move back does not put them back. Reversal of the first move
// is refused once the namespace has moved again.
func TestMoveDropsTeamGrantsAndAForwardMoveDoesNotRestoreThem(t *testing.T) {
	f := newFixture(t)
	src := f.tenant("alpha", "")
	dst := f.tenant("beta", "")
	ownerSrc := f.seat("ada", src.ID)
	ownerDst := f.seat("ada", dst.ID)
	ben := f.seat("ben", src.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: src.ID, owner: &ownerSrc.ID, displayName: "orders"})
	reviewers := f.makeTeam(src.ID, "reviewers")
	f.addToTeam(reviewers, src.ID, ben.ID)
	f.teamGrant(reviewers, "orders", cluster.GrantWrite, []string{"post.decision"})
	before := teamGrantSnapshot(t, f.store, "orders")
	if len(before) != 1 {
		t.Fatalf("seeded %d team grants, want 1", len(before))
	}

	dry, err := f.moveOneTenant(src, dst, "orders", "ada", true)
	if err != nil {
		t.Fatal(err)
	}

	if dry.Totals.TeamGrantsRemoved != 1 || len(dry.Namespaces) != 1 || len(dry.Namespaces[0].TeamGrants) != 1 {
		t.Fatalf("dry run totals %+v grants %+v", dry.Totals, dry.Namespaces)
	}

	listed := dry.Namespaces[0].TeamGrants[0]
	if listed.Name != "reviewers" || listed.TeamID != reviewers || listed.Access != cluster.GrantWrite || !listed.Dropped {
		t.Fatalf("dry run listed %+v", listed)
	}

	if got := teamGrantSnapshot(t, f.store, "orders"); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("dry run changed team grants: %v -> %v", before, got)
	}

	plan, err := f.moveOneTenant(src, dst, "orders", "ada", false)
	if err != nil {
		t.Fatal(err)
	}

	batchID := plan.BatchID
	dry.BatchID, plan.BatchID = "", ""
	dry.DryRun, plan.DryRun = false, false
	if dryJSON, runJSON := mustMarshalJSON(t, dry), mustMarshalJSON(t, plan); dryJSON != runJSON {
		t.Fatalf("dry-run plan and run plan disagree:\ndry: %s\nrun: %s", dryJSON, runJSON)
	}

	if got := teamGrantSnapshot(t, f.store, "orders"); len(got) != 0 {
		t.Fatalf("team grants after the move: %v", got)
	}

	got, err := f.store.EffectiveGrant(f.ctx, ben.ID, "orders")
	if err != nil || !grantSame(got, cluster.EffectiveGrant{}) {
		t.Fatalf("grant after the move: %+v %v", got, err)
	}

	audits, err := f.store.ListNamespaceMoves(f.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	if len(audits) != 1 || len(audits[0].TeamGrantsBefore) != 1 || audits[0].TeamGrantsBefore[0].TeamID != reviewers {
		t.Fatalf("audit team grants %+v", audits)
	}

	if audits[0].TeamGrantsBefore[0].Access != cluster.GrantWrite || !slices.Equal(audits[0].TeamGrantsBefore[0].Kinds, []string{"post.decision"}) {
		t.Fatalf("recorded grant %+v", audits[0].TeamGrantsBefore[0])
	}

	// A team grant made in the target organization is what the next
	// forward move removes. It does not bring the source grant back.
	locals := f.makeTeam(dst.ID, "locals")
	f.addToTeam(locals, dst.ID, ownerDst.ID)
	f.teamGrant(locals, "orders", cluster.GrantRead, nil)
	back, err := f.moveOneTenant(dst, src, "orders", "ada", false)
	if err != nil {
		t.Fatal(err)
	}

	if back.Totals.TeamGrantsRemoved != 1 || back.Namespaces[0].TeamGrants[0].Name != "locals" {
		t.Fatalf("forward move back listed %+v", back.Namespaces)
	}

	if got := teamGrantSnapshot(t, f.store, "orders"); len(got) != 0 {
		t.Fatalf("team grants after the move back: %v", got)
	}

	got, err = f.store.EffectiveGrant(f.ctx, ben.ID, "orders")
	if err != nil || !grantSame(got, cluster.EffectiveGrant{}) {
		t.Fatalf("grant after the move back: %+v %v", got, err)
	}

	if _, err := f.store.ReverseNamespaceMove(f.ctx, batchID, "console", "too late"); !errors.Is(err, ErrNamespaceMoveReversalRefused) {
		t.Fatalf("reverse of the first move after a second move: %v", err)
	}

	if got := teamGrantSnapshot(t, f.store, "orders"); len(got) != 0 {
		t.Fatalf("a refused reversal restored team grants: %v", got)
	}
}

// TestReverseMoveRestoresTeamGrants is the other half of RFC-0039 §6.2.
// A reversal of the move puts the recorded team grants back. A team
// grant made in the target organization is removed. A recorded grant
// whose team is gone stays gone, and that does not refuse the reversal.
func TestReverseMoveRestoresTeamGrants(t *testing.T) {
	f := newFixture(t)
	src := f.tenant("alpha", "")
	dst := f.tenant("beta", "")
	ownerSrc := f.seat("ada", src.ID)
	ownerDst := f.seat("ada", dst.ID)
	ben := f.seat("ben", src.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: src.ID, owner: &ownerSrc.ID, displayName: "orders"})
	f.pin(pinSpec{namespace: "notes", tenantID: src.ID, owner: &ownerSrc.ID, displayName: "notes"})
	reviewers := f.makeTeam(src.ID, "reviewers")
	editors := f.makeTeam(src.ID, "editors")
	f.addToTeam(reviewers, src.ID, ben.ID)
	f.addToTeam(editors, src.ID, ben.ID)
	f.teamGrant(reviewers, "orders", cluster.GrantWrite, []string{"post.decision"})
	f.teamGrant(editors, "notes", cluster.GrantRead, nil)
	ordersBefore := teamGrantSnapshot(t, f.store, "orders")

	plan, err := f.store.MoveNamespaces(f.ctx, NamespaceMoveRequest{
		FromTenant: src.Slug, ToTenant: dst.Slug, Namespaces: []string{"orders", "notes"},
		Owners: map[string]string{"ada": "ada"}, MovedBy: "console", Note: "organization change",
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(teamGrantSnapshot(t, f.store, "orders")) != 0 || len(teamGrantSnapshot(t, f.store, "notes")) != 0 {
		t.Fatal("the move left a team grant in place")
	}

	locals := f.makeTeam(dst.ID, "locals")
	f.addToTeam(locals, dst.ID, ownerDst.ID)
	f.teamGrant(locals, "orders", cluster.GrantWrite, []string{"post.ask"})
	if _, err := f.store.db.ExecContext(f.ctx, `DELETE FROM statefs_team WHERE id = $1`, editors); err != nil {
		t.Fatal(err)
	}

	result, err := f.store.ReverseNamespaceMove(f.ctx, plan.BatchID, "console", "putting it back")
	if err != nil {
		t.Fatal(err)
	}

	if got := teamGrantSnapshot(t, f.store, "orders"); fmt.Sprint(got) != fmt.Sprint(ordersBefore) {
		t.Fatalf("orders team grant after reversal: %v, want %v", got, ordersBefore)
	}

	notes := teamGrantSnapshot(t, f.store, "notes")
	if len(notes) != 0 {
		t.Fatalf("notes team grant came back without its team: %v", notes)
	}

	var dropped []string
	for _, item := range result.Namespaces {
		if item.Namespace == "notes" {
			dropped = item.DroppedTeams
		}

		if item.Namespace == "orders" && len(item.DroppedTeams) != 0 {
			t.Fatalf("orders dropped teams %v", item.DroppedTeams)
		}
	}

	if len(dropped) != 1 || dropped[0] != editors {
		t.Fatalf("dropped teams %v, want %s", dropped, editors)
	}

	got, err := f.store.EffectiveGrant(f.ctx, ben.ID, "orders")
	if err != nil {
		t.Fatal(err)
	}

	want := cluster.EffectiveGrant{Access: cluster.GrantWrite, Kinds: []string{"post.decision"}, Source: []string{"reviewers"}}
	if !grantSame(got, want) {
		t.Fatalf("orders grant after reversal: %+v, want %+v", got, want)
	}

	got, err = f.store.EffectiveGrant(f.ctx, ben.ID, "notes")
	if err != nil || !grantSame(got, cluster.EffectiveGrant{}) {
		t.Fatalf("notes grant after reversal: %+v %v", got, err)
	}
}
