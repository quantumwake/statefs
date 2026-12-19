// access_pg_test.go — the access views' facts against a real Postgres.
// The oracle is the store's own one-pair reads: for every seat and every
// namespace, a page lists the pair exactly when the ticket's reach holds,
// and each fact carries what EffectiveGrant, KindsFor and the grant row
// answer for that pair.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

func TestAccessViewsMatchStoreReads(t *testing.T) {
	f := newFixture(t)
	acme := f.tenant("acme", "")
	other := f.tenant("other", "")

	seat := map[string]Membership{}
	for _, u := range []string{"own", "ana", "bot", "adm", "cy", "dee", "ben", "fay", "gil", "old", "nix", "rbot", "xbot"} {
		seat[u] = f.seat(u, acme.ID)
	}

	mal := f.seat("mal", other.ID)
	if _, err := f.store.db.ExecContext(f.ctx, `UPDATE statefs_membership SET is_admin = true WHERE id = $1`, seat["adm"].ID); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.db.ExecContext(f.ctx, `UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, seat["ana"].ID, seat["bot"].ID); err != nil {
		t.Fatal(err)
	}

	// rbot's invitation gives its sponsor cy read; xbot's gives dee a word
	// that is not a sponsorship. bot has no invitation: own.
	invite := func(bot, sponsor, access string) {
		t.Helper()
		var inv string
		if err := f.store.db.QueryRowContext(f.ctx,
			`INSERT INTO statefs_invitation (tenant_id, token_hash, sponsor_access, expires_at) VALUES ($1, $2, $3, now() + interval '1 day') RETURNING id::text`,
			acme.ID, "h-"+bot, access).Scan(&inv); err != nil {
			t.Fatal(err)
		}

		for _, q := range []struct {
			stmt string
			args []any
		}{
			{`UPDATE statefs_identity SET invited_by = $1 WHERE id = $2`, []any{inv, seat[bot].IdentityID}},
			{`UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, []any{seat[sponsor].ID, seat[bot].ID}},
		} {
			if _, err := f.store.db.ExecContext(f.ctx, q.stmt, q.args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	invite("rbot", "cy", "read")
	invite("xbot", "dee", "weird")

	id := func(u string) *string { v := seat[u].ID; return &v }
	f.pin(pinSpec{namespace: "orders", tenantID: acme.ID, owner: id("own"), displayName: "orders"})
	f.pin(pinSpec{namespace: "support", tenantID: acme.ID, owner: id("ana"), displayName: "support"})
	f.pin(pinSpec{namespace: "botns", tenantID: acme.ID, owner: id("bot"), displayName: "botns"})
	f.pin(pinSpec{namespace: "rbotns", tenantID: acme.ID, owner: id("rbot"), displayName: "rbotns"})
	f.pin(pinSpec{namespace: "xbotns", tenantID: acme.ID, owner: id("xbot"), displayName: "xbotns"})
	f.pin(pinSpec{namespace: "ops", tenantID: acme.ID, displayName: "ops"})
	f.pin(pinSpec{namespace: "appns", tenantID: acme.ID, createdBy: id("adm"), displayName: "appns"})
	f.pin(pinSpec{namespace: "gone", tenantID: acme.ID, owner: id("own"), displayName: "gone"})
	f.pin(pinSpec{namespace: "theirs", tenantID: other.ID, owner: &mal.ID, displayName: "theirs"})
	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_namespace_pin SET allowed_kinds = '{"everyone":["post.comment"],"by_grant":["post.decision"]}'::jsonb WHERE namespace IN ('orders', 'ops')`); err != nil {
		t.Fatal(err)
	}

	reviewers := f.makeTeam(acme.ID, "reviewers")
	writers := f.makeTeam(acme.ID, "writers")
	readers := f.makeTeam(acme.ID, "readers")
	stale := f.makeTeam(acme.ID, "stale")
	lively := f.makeTeam(acme.ID, "lively")
	for _, u := range []string{"ana", "cy", "dee", "adm", "gil"} {
		f.addToTeam(reviewers, acme.ID, seat[u].ID)
	}

	f.addToTeam(writers, acme.ID, seat["ben"].ID)
	f.addToTeam(readers, acme.ID, seat["ana"].ID)
	f.addToTeam(readers, acme.ID, seat["own"].ID)
	f.addToTeam(stale, acme.ID, seat["fay"].ID)
	f.addToTeam(lively, acme.ID, seat["fay"].ID)
	f.addToTeam(reviewers, acme.ID, seat["nix"].ID)
	f.teamGrant(reviewers, "orders", cluster.GrantWrite, []string{"post.decision"})
	f.teamGrant(reviewers, "ops", cluster.GrantWrite, []string{"post.decision"})
	f.teamGrant(reviewers, "appns", cluster.GrantRead, nil)
	f.teamGrant(writers, "orders", cluster.GrantWrite, nil)
	f.teamGrant(readers, "orders", cluster.GrantRead, nil)
	f.teamGrant(stale, "orders", cluster.GrantWrite, nil)
	f.teamGrant(lively, "orders", cluster.GrantRead, nil)
	if _, err := f.store.db.ExecContext(f.ctx, `UPDATE statefs_team_grant SET incarnation = gen_random_uuid() WHERE team_id = $1`, stale); err != nil {
		t.Fatal(err)
	}

	f.grant(seat["cy"].ID, "orders", cluster.GrantRead)
	if err := f.store.UpsertGrantKinds(f.ctx, seat["dee"].ID, "orders", cluster.GrantWrite, []string{}, nil); err != nil {
		t.Fatal(err)
	}

	f.grant(seat["fay"].ID, "gone", cluster.GrantRead)
	f.grant(seat["nix"].ID, "orders", cluster.GrantNone) // a direct none over the reviewers' grant
	// ben's direct read on orders is of an earlier pin of the name: it gives
	// nothing, and it does not replace the writers' grant.
	if _, err := f.store.db.ExecContext(f.ctx,
		`INSERT INTO statefs_grant (membership_id, namespace, access, incarnation) VALUES ($1, 'orders', 'read', gen_random_uuid())`, seat["ben"].ID); err != nil {
		t.Fatal(err)
	}
	f.grant(seat["old"].ID, "orders", cluster.GrantWrite)
	if _, err := f.store.db.ExecContext(f.ctx, `UPDATE statefs_cluster_namespace_pin SET deleted_at = now() WHERE namespace = 'gone'`); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.db.ExecContext(f.ctx, `UPDATE statefs_membership SET retired_at = now() WHERE id = $1`, seat["old"].ID); err != nil {
		t.Fatal(err)
	}

	namespaces := []string{"appns", "botns", "gone", "ops", "orders", "rbotns", "support", "xbotns"}
	users := []string{"adm", "ana", "ben", "bot", "cy", "dee", "fay", "gil", "nix", "old", "own", "rbot", "xbot"}

	// reach is the ticket's reach, from the one-pair reads.
	reach := func(u, ns string) bool {
		t.Helper()
		m := seat[u]
		if u == "old" || ns == "gone" {
			return false
		}

		pin, _, err := f.store.NamespacePin(f.ctx, ns)
		if err != nil {
			t.Fatal(err)
		}

		_, createdBy, _, err := f.store.NamespaceCreator(f.ctx, ns)
		if err != nil {
			t.Fatal(err)
		}

		owner := pin.OwnerMembershipID
		if m.IsAdmin || (owner != nil && *owner == m.ID) || (owner == nil && createdBy == nil) {
			return true
		}

		if owner != nil {
			sponsor, access, err := f.store.SponsorOf(f.ctx, *owner)
			if err != nil {
				t.Fatal(err)
			}

			if sponsor == m.ID && (access == "read" || access == "own") {
				return true
			}
		}

		g, err := f.store.EffectiveGrant(f.ctx, m.ID, ns)
		if err != nil {
			t.Fatal(err)
		}

		return g.HasAccess()
	}

	seat["adm"] = Membership{ID: seat["adm"].ID, IsAdmin: true}
	for _, u := range users {
		var want []string
		for _, ns := range namespaces {
			if reach(u, ns) {
				want = append(want, ns)
			}
		}

		page, err := f.store.SeatAccess(f.ctx, acme.ID, seat[u].ID, "", 0)
		if err != nil {
			t.Fatal(err)
		}

		var got []string
		for _, fact := range page.Facts {
			got = append(got, fact.Namespace)
			checkFact(t, f, fact)
		}

		if !slices.Equal(got, want) || page.Next != "" {
			t.Errorf("%s reaches %v (next %q), want %v", u, got, page.Next, want)
		}
	}

	for _, ns := range namespaces {
		var want []string
		for _, u := range users {
			if reach(u, ns) {
				want = append(want, u)
			}
		}

		page, err := f.store.NamespaceAccess(f.ctx, acme.ID, ns, "", "", 0)
		if err != nil {
			t.Fatal(err)
		}

		var got []string
		for _, fact := range page.Facts {
			got = append(got, fact.Username)
			checkFact(t, f, fact)
		}

		if !slices.Equal(got, want) {
			t.Errorf("%s is reached by %v, want %v", ns, got, want)
		}
	}

	// The routes that a direct row replaces are still facts, and a stale
	// team grant is not.
	page, err := f.store.NamespaceAccess(f.ctx, acme.ID, "orders", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}

	teams := map[string][]string{}
	for _, fact := range page.Facts {
		for _, tm := range fact.Teams {
			teams[fact.Username] = append(teams[fact.Username], tm.Team+":"+tm.Access)
		}
	}

	// fay reaches orders through lively only: its stale team is no fact.
	wantTeams := map[string][]string{
		"adm": {"reviewers:write"}, "ana": {"readers:read", "reviewers:write"}, "ben": {"writers:write"},
		"cy": {"reviewers:write"}, "dee": {"reviewers:write"}, "gil": {"reviewers:write"}, "own": {"readers:read"},
		"fay": {"lively:read"},
	}
	for u, want := range wantTeams {
		if !slices.Equal(teams[u], want) {
			t.Errorf("%s teams %v, want %v", u, teams[u], want)
		}
	}

	if _, ok := teams["nix"]; ok {
		t.Error("a direct none over a team grant reaches the namespace")
	}

	// The sponsorships: cy reads rbotns (read), dee reaches nothing of
	// xbot's (a wrong word), ana writes botns (no invitation: own).
	for _, c := range []struct{ user, ns, access string }{{"cy", "rbotns", "read"}, {"ana", "botns", "write"}, {"dee", "xbotns", ""}} {
		page, err := f.store.SeatAccess(f.ctx, acme.ID, seat[c.user].ID, "", 0)
		if err != nil {
			t.Fatal(err)
		}

		got := ""
		for _, fact := range page.Facts {
			if fact.Namespace == c.ns {
				got = fact.Access()
			}
		}

		if got != c.access {
			t.Errorf("%s on %s: %q, want %q", c.user, c.ns, got, c.access)
		}
	}

	// The tenant wall: a seat or a namespace of another tenant is empty.
	for name, read := range map[string]func() (AccessPage, error){
		"a seat of another tenant":      func() (AccessPage, error) { return f.store.SeatAccess(f.ctx, acme.ID, mal.ID, "", 0) },
		"a namespace of another tenant": func() (AccessPage, error) { return f.store.NamespaceAccess(f.ctx, acme.ID, "theirs", "", "", 0) },
		"the trash":                     func() (AccessPage, error) { return f.store.NamespaceAccess(f.ctx, acme.ID, "gone", "", "", 0) },
	} {
		page, err := read()
		if err != nil || len(page.Facts) != 0 {
			t.Errorf("%s: %d facts, %v", name, len(page.Facts), err)
		}
	}

	// Paging: pages of 2 give the whole answer, in order, once.
	walk := func(read func(after string) (AccessPage, error), key func(AccessFact) string) []string {
		t.Helper()
		var out []string
		after := ""
		for range 20 {
			page, err := read(after)
			if err != nil {
				t.Fatal(err)
			}

			for _, fact := range page.Facts {
				out = append(out, key(fact))
			}

			if page.Next == "" {
				return out
			}

			after = page.Next
		}

		t.Fatal("the cursor does not end")
		return nil
	}

	gotNS := walk(func(after string) (AccessPage, error) {
		return f.store.SeatAccess(f.ctx, acme.ID, seat["adm"].ID, after, 2)
	},
		func(fact AccessFact) string { return fact.Namespace })
	if want := []string{"appns", "botns", "ops", "orders", "rbotns", "support", "xbotns"}; !slices.Equal(gotNS, want) {
		t.Errorf("paged seat view %v, want %v", gotNS, want)
	}

	gotUsers := walk(func(after string) (AccessPage, error) {
		return f.store.NamespaceAccess(f.ctx, acme.ID, "orders", "", after, 2)
	},
		func(fact AccessFact) string { return fact.Username })
	if want := []string{"adm", "ana", "ben", "cy", "dee", "fay", "gil", "own"}; !slices.Equal(gotUsers, want) {
		t.Errorf("paged namespace view %v, want %v", gotUsers, want)
	}
}

// checkFact compares each field of a fact with its one-pair read, and
// the rule on the fact with the rule on those reads.
func checkFact(t *testing.T, f *fixture, fact AccessFact) {
	t.Helper()
	ctx := context.Background()
	where := fact.Username + " on " + fact.Namespace

	var admin bool
	if err := f.store.db.QueryRowContext(ctx, `SELECT is_admin FROM statefs_membership WHERE id = $1`, fact.MembershipID).Scan(&admin); err != nil {
		t.Fatal(err)
	}

	pin, _, err := f.store.NamespacePin(ctx, fact.Namespace)
	if err != nil {
		t.Fatal(err)
	}

	_, createdBy, _, err := f.store.NamespaceCreator(ctx, fact.Namespace)
	if err != nil {
		t.Fatal(err)
	}

	if fact.IsAdmin != admin || !samePtr(fact.Owner, pin.OwnerMembershipID) || fact.CreatedByApp != (createdBy != nil) {
		t.Errorf("%s: admin %v owner %v app %v; reads give %v %v %v", where, fact.IsAdmin, fact.Owner, fact.CreatedByApp, admin, pin.OwnerMembershipID, createdBy != nil)
	}

	sponsor, access := "", "own"
	if pin.OwnerMembershipID != nil {
		if sponsor, access, err = f.store.SponsorOf(ctx, *pin.OwnerMembershipID); err != nil {
			t.Fatal(err)
		}
	}

	if sponsor != "" && (fact.OwnerSponsor != sponsor || fact.OwnerSponsorAccess != access) {
		t.Errorf("%s: sponsor %q %q, SponsorOf %q %q", where, fact.OwnerSponsor, fact.OwnerSponsorAccess, sponsor, access)
	}

	g, err := f.store.EffectiveGrant(ctx, fact.MembershipID, fact.Namespace)
	if err != nil {
		t.Fatal(err)
	}

	if fact.Effective.Access != g.Access || !slices.Equal(fact.Effective.Kinds, g.Kinds) || !slices.Equal(fact.Effective.Source, g.Source) {
		t.Errorf("%s: fact grant %+v, view %+v", where, fact.Effective, g)
	}

	var direct sql.NullString
	err = f.store.db.QueryRowContext(ctx,
		`SELECT g.access FROM statefs_grant g
		   JOIN statefs_cluster_namespace_pin p ON p.namespace = g.namespace AND p.incarnation = g.incarnation
		  WHERE g.membership_id = $1 AND g.namespace = $2`, fact.MembershipID, fact.Namespace).Scan(&direct)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}

	if (fact.Direct != nil) != direct.Valid || (fact.Direct != nil && fact.Direct.Access != direct.String) {
		t.Errorf("%s: direct %+v, row %v", where, fact.Direct, direct)
	}

	if fact.Direct == nil {
		var names []string
		for _, tm := range fact.Teams {
			names = append(names, tm.Team)
		}

		if !slices.Equal(names, g.Source) {
			t.Errorf("%s: team rows %v, the view's source %v", where, names, g.Source)
		}
	}

	rules, granted, err := f.store.KindsFor(ctx, fact.MembershipID, fact.Namespace)
	if err != nil {
		t.Fatal(err)
	}

	if (rules == nil) != (fact.Rules == nil) || (rules != nil && !slices.Equal(rules.ForWriter(granted), fact.Rules.ForWriter(writeOnly(fact.Effective)))) {
		t.Errorf("%s: rules %+v, KindsFor %+v %v", where, fact.Rules, rules, granted)
	}

	want := ticketOracle(t, f, Membership{ID: fact.MembershipID, TenantID: pin.TenantID}, admin, fact.Namespace)
	if got := fact.Access(); got != want {
		t.Errorf("%s: the rule on the fact gives %q, on the reads %q", where, got, want)
	}
}

func samePtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}

	return *a == *b
}

// writeOnly is the kinds of an effective write grant; a read gives none.
func writeOnly(g cluster.EffectiveGrant) []string {
	if g.Access != cluster.GrantWrite {
		return nil
	}

	return g.Kinds
}

// The username filter keeps one seat of the namespace view, and only one
// that reaches it; the readers are the route's, so the store has no rule.
func TestNamespaceAccessUsernameFilter(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	own := f.seat("own", tn.ID)
	ana := f.seat("ana", tn.ID)
	f.seat("fay", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &own.ID, displayName: "orders"})
	f.grant(ana.ID, "orders", cluster.GrantRead)
	for user, want := range map[string][]string{"ana": {"ana"}, "own": {"own"}, "fay": nil, "nobody": nil, "": {"ana", "own"}} {
		page, err := f.store.NamespaceAccess(f.ctx, tn.ID, "orders", user, "", 0)
		if err != nil {
			t.Fatal(err)
		}

		var got []string
		for _, fact := range page.Facts {
			got = append(got, fact.Username)
		}

		if !slices.Equal(got, want) {
			t.Errorf("username %q: %v, want %v", user, got, want)
		}
	}
}
