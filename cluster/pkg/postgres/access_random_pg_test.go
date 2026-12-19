// access_random_pg_test.go — the access views against an independent
// oracle on random directories. ticketOracle is the ticket's rule written
// again from the store's one-pair reads (NamespacePin, NamespaceCreator,
// SponsorOf, GrantFor), as handleTicket did before the rule was shared. The
// views apply the shared rule (AccessFact.Access) to the facts of a page.
// Each world mixes owners, open and application pins, sponsors with read,
// own, no invitation and a wrong word, direct read/write/none, teams with
// read and write, stale direct grants, stale and foreign team grants, a seat in two tenants, a
// retired seat, the trash, and names with unusual bytes.
package postgres

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// ticketOracle is the ticket's rule from one-pair reads (see the header).
func ticketOracle(t *testing.T, f *fixture, m Membership, admin bool, ns string) string {
	t.Helper()
	pin, found, err := f.store.NamespacePin(f.ctx, ns)
	if err != nil {
		t.Fatal(err)
	}
	if !found || pin.TenantID != m.TenantID {
		return ""
	}
	owner := pin.OwnerMembershipID
	gated := false
	if owner != nil {
		gated = *owner != m.ID
	} else {
		_, cb, _, err := f.store.NamespaceCreator(f.ctx, ns)
		if err != nil {
			t.Fatal(err)
		}
		gated = cb != nil
	}
	if !gated || admin {
		return "write"
	}
	access := ""
	if owner != nil {
		sp, a, err := f.store.SponsorOf(f.ctx, *owner)
		if err != nil {
			t.Fatal(err)
		}
		if sp != "" && sp == m.ID {
			if a == "own" {
				access = "write"
			} else if a == "read" {
				access = "read"
			}
		}
	}
	if access != "write" {
		g, err := f.store.GrantFor(f.ctx, m.ID, ns)
		if err != nil {
			t.Fatal(err)
		}
		if access == "" || g == "write" {
			access = g
		}
	}
	return access
}

func TestAccessViewsRandomWorlds(t *testing.T) {
	for seed := int64(1); seed <= 4; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { randomAccessWorld(t, seed) })
	}
}

func randomAccessWorld(t *testing.T, seed int64) {
	rng := rand.New(rand.NewSource(seed))
	f := newFixture(t)
	acme := f.tenant("acme", "")
	other := f.tenant("other", "")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.store.db.ExecContext(f.ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	names := []string{"s0", "s1", "s2", "s3", "s4", "s5", "s6", "s7", "bot-r", "bot-o", "bot-x", "adm", "old", "a.b", "a-b", "a_b", "a@b"}
	seat := map[string]Membership{}
	for _, u := range names {
		seat[u] = f.seat(u, acme.ID)
	}
	mal := f.seat("mal", other.ID)
	both := f.seat("s0", other.ID) // s0 seated in both tenants
	exec(`UPDATE statefs_membership SET is_admin = true WHERE id = $1`, seat["adm"].ID)
	exec(`UPDATE statefs_membership SET is_admin = true WHERE id = $1`, both.ID) // admin in other only
	exec(`UPDATE statefs_membership SET retired_at = now() WHERE id = $1`, seat["old"].ID)
	admin := map[string]bool{"adm": true}

	// sponsors: bot-r via an invitation with read, bot-o with own (no invitation), bot-x with a bad word
	inv := func(access string) string {
		var id string
		if err := f.store.db.QueryRowContext(f.ctx,
			`INSERT INTO statefs_invitation (tenant_id, token_hash, sponsor_access, expires_at) VALUES ($1, $2, $3, now() + interval '1 day') RETURNING id::text`,
			acme.ID, "h-"+access+fmt.Sprint(seed), access).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	exec(`UPDATE statefs_identity SET invited_by = $1 WHERE id = $2`, inv("read"), seat["bot-r"].IdentityID)
	exec(`UPDATE statefs_identity SET invited_by = $1 WHERE id = $2`, inv("weird"), seat["bot-x"].IdentityID)
	exec(`UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, seat["s1"].ID, seat["bot-r"].ID)
	exec(`UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, seat["s2"].ID, seat["bot-o"].ID)
	exec(`UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, seat["s3"].ID, seat["bot-x"].ID)

	id := func(u string) *string { v := seat[u].ID; return &v }
	var nss []string
	pin := func(spec pinSpec) {
		f.pin(spec)
		nss = append(nss, spec.namespace)
	}
	owners := []string{"s0", "s1", "s4", "bot-r", "bot-o", "bot-x", "old", "adm"}
	odd := []string{"Zed", "zed", "a b", "é-ns", "a%_", "x';--", "A", "a", "_u", "ns.dot", "ns-dash", "ns_under", "ns/slash", "ns:colon"}
	for i, n := range odd {
		switch i % 3 {
		case 0:
			pin(pinSpec{namespace: n, tenantID: acme.ID, owner: id(owners[i%len(owners)])})
		case 1:
			pin(pinSpec{namespace: n, tenantID: acme.ID})
		default:
			pin(pinSpec{namespace: n, tenantID: acme.ID, createdBy: id("adm")})
		}
	}
	for i, o := range owners {
		pin(pinSpec{namespace: fmt.Sprintf("own-%s-%d", o, i), tenantID: acme.ID, owner: id(o)})
		pin(pinSpec{namespace: fmt.Sprintf("own2-%s-%d", o, i), tenantID: acme.ID, owner: id(o)})
	}
	pin(pinSpec{namespace: "theirs", tenantID: other.ID, owner: &mal.ID})
	pin(pinSpec{namespace: "theirs-open", tenantID: other.ID})
	pin(pinSpec{namespace: "theirs-s0", tenantID: other.ID, owner: &both.ID})
	pin(pinSpec{namespace: "gone1", tenantID: acme.ID, owner: id("s1")})
	pin(pinSpec{namespace: "gone2", tenantID: acme.ID})
	exec(`UPDATE statefs_cluster_namespace_pin SET allowed_kinds = '{"everyone":["post.comment"],"by_grant":["post.decision","post.x"]}'::jsonb WHERE namespace LIKE 'own-%' OR namespace IN ('Zed','a')`)
	exec(`UPDATE statefs_cluster_namespace_pin SET allowed_kinds = '{"everyone":[],"by_grant":[]}'::jsonb WHERE namespace LIKE 'own2-s%'`)

	// teams
	var teams []string
	for i := 0; i < 5; i++ {
		tm := f.makeTeam(acme.ID, fmt.Sprintf("T%d", i))
		teams = append(teams, tm)
		for _, u := range names {
			if rng.Intn(3) == 0 {
				f.addToTeam(tm, acme.ID, seat[u].ID)
			}
		}
		for _, ns := range nss {
			if rng.Intn(4) == 0 {
				acc := cluster.GrantRead
				var k []string
				if rng.Intn(2) == 0 {
					acc = cluster.GrantWrite
					k = [][]string{nil, {"post.decision"}, {"post.x", "post.decision"}}[rng.Intn(3)]
				}
				f.teamGrant(tm, ns, acc, k)
			}
		}
	}
	// a team of other with a grant on an acme pin and on its own
	ot := f.makeTeam(other.ID, "OT")
	f.addToTeam(ot, other.ID, both.ID)
	f.addToTeam(ot, other.ID, mal.ID)
	f.teamGrant(ot, "theirs", cluster.GrantWrite, nil)
	f.teamGrant(ot, "Zed", cluster.GrantWrite, nil)
	// stale some team grants
	exec(`UPDATE statefs_team_grant SET incarnation = gen_random_uuid() WHERE ctid IN (SELECT ctid FROM statefs_team_grant ORDER BY random() LIMIT 6)`)

	// direct grants incl. none, incl. cross tenant
	for _, u := range names {
		for _, ns := range nss {
			if rng.Intn(5) != 0 {
				continue
			}
			acc := []string{"read", "write", "none"}[rng.Intn(3)]
			if acc == "write" && rng.Intn(2) == 0 {
				if _, err := f.store.db.ExecContext(f.ctx, `INSERT INTO statefs_grant (membership_id, namespace, access, kinds, incarnation)
					SELECT $1, $2, 'write', '["post.decision"]', CASE WHEN $3 THEN gen_random_uuid() ELSE p.incarnation END
					  FROM statefs_cluster_namespace_pin p WHERE p.namespace = $2 ON CONFLICT DO NOTHING`, seat[u].ID, ns, rng.Intn(6) == 0); err != nil {
					t.Fatal(err)
				}
				continue
			}
			// About one row in six is stale: of an earlier pin of the name.
			if _, err := f.store.db.ExecContext(f.ctx, `INSERT INTO statefs_grant (membership_id, namespace, access, incarnation)
				SELECT $1, $2, $3, CASE WHEN $4 THEN gen_random_uuid() ELSE p.incarnation END
				  FROM statefs_cluster_namespace_pin p WHERE p.namespace = $2 ON CONFLICT DO NOTHING`, seat[u].ID, ns, acc, rng.Intn(6) == 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A forced pair in every world: s0 holds a live direct read over two live
	// team grants on one namespace, so a fact with a direct row and two or
	// more team rows is always checked (a random world rarely has one).
	forcedNS := ""
	for _, ns := range nss {
		if ns != "gone1" && ns != "gone2" {
			forcedNS = ns
			break
		}
	}
	for _, name := range []string{"forced-a", "forced-b"} {
		tm := f.makeTeam(acme.ID, name)
		f.addToTeam(tm, acme.ID, seat["s0"].ID)
		f.teamGrant(tm, forcedNS, cluster.GrantWrite, []string{"post.decision"})
	}
	exec(`INSERT INTO statefs_grant (membership_id, namespace, access, kinds, incarnation)
	      SELECT $1, $2, 'read', '[]', p.incarnation FROM statefs_cluster_namespace_pin p WHERE p.namespace = $2
	      ON CONFLICT (membership_id, namespace) DO UPDATE SET access = 'read', kinds = '[]', incarnation = EXCLUDED.incarnation`,
		seat["s0"].ID, forcedNS)

	exec(`UPDATE statefs_cluster_namespace_pin SET deleted_at = now() WHERE namespace IN ('gone1','gone2')`)

	trashed := map[string]bool{"gone1": true, "gone2": true}
	type key struct{ u, ns string }
	want := map[key]string{}
	for _, u := range names {
		for _, ns := range nss {
			if u == "old" || trashed[ns] {
				continue
			}
			if a := ticketOracle(t, f, seat[u], admin[u], ns); a != "" {
				want[key{u, ns}] = a
			}
		}
	}

	viewAccess := func(fa AccessFact) string { return fa.Access() }
	forcedSeen := 0

	got := map[key]string{}
	for _, u := range names {
		page, err := f.store.SeatAccess(f.ctx, acme.ID, seat[u].ID, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		var whole []string
		for _, fa := range page.Facts {
			whole = append(whole, fa.Namespace)
			a := viewAccess(fa)
			if a == "" {
				t.Errorf("seed %d: seat page lists %s on %s but rule gives none", seed, u, fa.Namespace)
			}
			got[key{u, fa.Namespace}] = a
			checkFactRows(t, f, seed, fa)
			if u == "s0" && fa.Namespace == forcedNS {
				forcedSeen++
				if fa.Direct == nil || len(fa.Teams) < 2 {
					t.Errorf("seed %d: the forced pair s0 on %s has Direct %v and %d team rows, want a direct row and 2 or more", seed, forcedNS, fa.Direct, len(fa.Teams))
				}
			}
			eg, err := f.store.EffectiveGrant(f.ctx, fa.MembershipID, fa.Namespace)
			if err != nil {
				t.Fatal(err)
			}
			if eg.Access != fa.Effective.Access || !slices.Equal(eg.Kinds, fa.Effective.Kinds) || !slices.Equal(eg.Source, fa.Effective.Source) {
				t.Errorf("effective differs %s/%s: %+v vs %+v", u, fa.Namespace, fa.Effective, eg)
			}
			if fa.Direct == nil {
				var tn []string
				for _, tm := range fa.Teams {
					tn = append(tn, tm.Team)
				}
				if !slices.Equal(tn, eg.Source) {
					t.Errorf("seed %d: team rows %v differ from the view's source %v (%s on %s)", seed, tn, eg.Source, u, fa.Namespace)
				}
			}
			// kinds vs KindsFor
			rules, granted, err := f.store.KindsFor(f.ctx, fa.MembershipID, fa.Namespace)
			if err != nil {
				t.Fatal(err)
			}
			var vk []string
			if fa.Effective.Access == "write" {
				vk = fa.Effective.Kinds
			}
			if (rules == nil) != (fa.Rules == nil) {
				t.Errorf("rules nil differ %s/%s", u, fa.Namespace)
			}
			if rules != nil && !slices.Equal(rules.ForWriter(granted), fa.Rules.ForWriter(vk)) {
				t.Errorf("kinds differ %s/%s: %v vs %v", u, fa.Namespace, rules.ForWriter(granted), fa.Rules.ForWriter(vk))
			}
		}
		// paging
		for _, lim := range []int{1, 3} {
			var paged []string
			after := ""
			for i := 0; i < 200; i++ {
				p, err := f.store.SeatAccess(f.ctx, acme.ID, seat[u].ID, after, lim)
				if err != nil {
					t.Fatal(err)
				}
				for _, fa := range p.Facts {
					paged = append(paged, fa.Namespace)
				}
				if p.Next == "" {
					break
				}
				after = p.Next
			}
			if !slices.Equal(paged, whole) {
				t.Errorf("seed %d paging %s lim %d: %v vs %v", seed, u, lim, paged, whole)
			}
		}
	}
	for k, a := range want {
		if got[k] != a {
			t.Errorf("seed %d SEAT VIEW: %s on %s: ticket %q view %q", seed, k.u, k.ns, a, got[k])
		}
	}
	for k, a := range got {
		if want[k] != a {
			t.Errorf("seed %d SEAT VIEW extra: %s on %s: ticket %q view %q", seed, k.u, k.ns, want[k], a)
		}
	}

	gotC := map[key]string{}
	for _, ns := range nss {
		page, err := f.store.NamespaceAccess(f.ctx, acme.ID, ns, "", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		var whole []string
		for _, fa := range page.Facts {
			whole = append(whole, fa.Username)
			a := viewAccess(fa)
			if a == "" {
				t.Errorf("seed %d: namespace page lists %s on %s but the rule gives none", seed, fa.Username, ns)
			}

			checkFactRows(t, f, seed, fa)
			gotC[key{fa.Username, ns}] = a
		}
		var paged []string
		after := ""
		for i := 0; i < 200; i++ {
			p, err := f.store.NamespaceAccess(f.ctx, acme.ID, ns, "", after, 2)
			if err != nil {
				t.Fatal(err)
			}
			for _, fa := range p.Facts {
				paged = append(paged, fa.Username)
			}
			if p.Next == "" {
				break
			}
			after = p.Next
		}
		if !slices.Equal(paged, whole) {
			t.Errorf("seed %d paging ns %s: %v vs %v", seed, ns, paged, whole)
		}
	}
	for k, a := range want {
		if gotC[k] != a {
			t.Errorf("seed %d NS VIEW: %s on %s: ticket %q view %q", seed, k.u, k.ns, a, gotC[k])
		}
	}
	for k, a := range gotC {
		if want[k] != a {
			t.Errorf("seed %d NS VIEW extra: %s on %s: ticket %q view %q", seed, k.u, k.ns, want[k], a)
		}
	}
	if forcedSeen != 1 {
		t.Errorf("seed %d: the forced pair s0 on %s was seen %d times in the seat view, want 1", seed, forcedNS, forcedSeen)
	}
	t.Logf("seed %d: %d reachable pairs of %d", seed, len(want), len(names)*len(nss))
}

// checkFactRows holds a fact's Direct and Teams against the stored rows,
// read here on their own: the live direct row of the pin's incarnation,
// and every live team grant of the seat on the namespace (a team of the
// pin's tenant, the pin's incarnation, read or write), also those a direct
// row replaces. The replaced flag itself is computed in the API
// (api.factRoutes: every team route under a direct row), and is tested
// there; this pins its inputs, Direct and every team row.
func checkFactRows(t *testing.T, f *fixture, seed int64, fa AccessFact) {
	t.Helper()
	var access, kinds sql.NullString
	err := f.store.db.QueryRowContext(f.ctx,
		`SELECT g.access, g.kinds::text
		   FROM statefs_grant g
		   JOIN statefs_cluster_namespace_pin p ON p.namespace = g.namespace AND p.incarnation = g.incarnation
		  WHERE g.membership_id = $1 AND g.namespace = $2`, fa.MembershipID, fa.Namespace).Scan(&access, &kinds)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if fa.Direct != nil {
			t.Errorf("seed %d: %s on %s: Direct %+v, but no live direct row", seed, fa.Username, fa.Namespace, *fa.Direct)
		}
	case err != nil:
		t.Fatal(err)
	default:
		if fa.Direct == nil {
			t.Errorf("seed %d: %s on %s: a live direct row %q, but Direct is nil (its team routes would not be replaced)", seed, fa.Username, fa.Namespace, access.String)
			break
		}
		want, err := decodeKinds(kinds.String)
		if err != nil {
			t.Fatal(err)
		}
		if fa.Direct.Access != access.String || !slices.Equal(sorted(fa.Direct.Kinds), sorted(want)) {
			t.Errorf("seed %d: %s on %s: Direct %+v, row %s %v", seed, fa.Username, fa.Namespace, *fa.Direct, access.String, want)
		}
	}

	rows, err := f.store.db.QueryContext(f.ctx,
		`SELECT t.name, tg.access, tg.kinds::text
		   FROM statefs_team_member tm
		   JOIN statefs_team t ON t.id = tm.team_id AND t.tenant_id = tm.tenant_id
		   JOIN statefs_team_grant tg ON tg.team_id = t.id AND tg.namespace = $2 AND tg.access IN ('read', 'write')
		   JOIN statefs_cluster_namespace_pin p ON p.namespace = tg.namespace AND p.tenant_id = t.tenant_id
		    AND p.incarnation = tg.incarnation AND p.deleted_at IS NULL
		  WHERE tm.membership_id = $1
		  ORDER BY t.name COLLATE "C"`, fa.MembershipID, fa.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var want []AccessTeam
	for rows.Next() {
		var tm AccessTeam
		var k string
		if err := rows.Scan(&tm.Team, &tm.Access, &k); err != nil {
			t.Fatal(err)
		}
		if tm.Kinds, err = decodeKinds(k); err != nil {
			t.Fatal(err)
		}
		want = append(want, tm)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(fa.Teams) {
		t.Errorf("seed %d: %s on %s: teams %+v, rows %+v", seed, fa.Username, fa.Namespace, fa.Teams, want)
		return
	}
	for i := range want {
		g := fa.Teams[i]
		if g.Team != want[i].Team || g.Access != want[i].Access || !slices.Equal(sorted(g.Kinds), sorted(want[i].Kinds)) {
			t.Errorf("seed %d: %s on %s: team %d is %+v, row %+v", seed, fa.Username, fa.Namespace, i, g, want[i])
		}
	}
}

func sorted(v []string) []string {
	out := append([]string{}, v...)
	slices.Sort(out)
	return out
}
