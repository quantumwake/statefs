package api_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// TestRepinRouteKeepsDirectGrant is the repin route on a real Postgres.
// A repin to another group keeps a direct read and a direct none. The
// team write does not replace them.
func TestRepinRouteKeepsDirectGrant(t *testing.T) {
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TEST_PG_DSN not set")
	}

	ctx := context.Background()
	store, err := postgres.New(ctx, dsn, postgres.Options{})
	if err != nil || store.Ping(ctx) != nil {
		t.Fatal("TEST_PG_DSN is set, but the database does not answer") // a skip here let the package pass untested
	}

	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	groupA, groupB := "rp-a-"+run, "rp-b-"+run
	for _, g := range []string{groupA, groupB} {
		if err := store.Register(ctx, cluster.Node{ID: g, BaseURL: "http://" + g}); err != nil {
			t.Fatal(err)
		}
	}

	tn, err := store.CreateTenant(ctx, "rp-"+run, "rp", nil)
	if err != nil {
		t.Fatal(err)
	}

	seatOf := func(name string) postgres.Membership {
		t.Helper()
		ident, err := store.CreateIdentity(ctx, name+"-"+run, "person", nil)
		if err != nil {
			t.Fatal(err)
		}

		m, err := store.AddMembership(ctx, ident.ID, tn.ID, false, nil)
		if err != nil {
			t.Fatal(err)
		}

		return m
	}
	bob, cy := seatOf("bob"), seatOf("cy")
	ns := "rp-ns-" + run
	if _, err := store.Pin(ctx, ns, groupA); err != nil {
		t.Fatal(err)
	}

	if ok, err := store.ClaimNamespace(ctx, ns, tn.ID, &bob.ID, nil); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	if _, err := store.CreateTeam(ctx, tn.ID, "reviewers", nil); err != nil {
		t.Fatal(err)
	}

	if err := store.AddTeamSeat(ctx, tn.ID, "reviewers", bob.ID, nil); err != nil {
		t.Fatal(err)
	}

	if err := store.AddTeamSeat(ctx, tn.ID, "reviewers", cy.ID, nil); err != nil {
		t.Fatal(err)
	}

	if err := store.UpsertTeamGrant(ctx, tn.ID, "reviewers", ns, cluster.GrantWrite, []string{"post.decision"}, true, nil); err != nil {
		t.Fatal(err)
	}

	if err := store.UpsertGrant(ctx, bob.ID, ns, cluster.GrantRead, nil); err != nil {
		t.Fatal(err)
	}

	if err := store.UpsertGrant(ctx, cy.ID, ns, cluster.GrantNone, nil); err != nil {
		t.Fatal(err)
	}

	router := cluster.NewRouter(store, store, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, store, store, "op-token", discard())
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	repin := func(group string) {
		t.Helper()
		resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/state/"+ns+"/repin",
			`{"node_id":"`+group+`","without_data":true}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("repin %s: %d %s", group, resp.StatusCode, bodyOf(t, resp))
		}
	}
	want := func(m postgres.Membership, access string) {
		t.Helper()
		got, err := store.EffectiveGrant(ctx, m.ID, ns)
		if err != nil {
			t.Fatal(err)
		}

		if got.Access != access || !slices.Equal(got.Source, []string{cluster.GrantSourceDirect}) {
			t.Fatalf("%s grant %+v, want %s direct", m.Username, got, access)
		}
	}
	want(bob, cluster.GrantRead)
	want(cy, "")
	repin(groupA)
	want(bob, cluster.GrantRead)
	want(cy, "")
	repin(groupB)
	pin, ok, err := store.NamespacePin(ctx, ns)
	if err != nil || !ok || pin.NodeID != groupB {
		t.Fatalf("pin after repin: %+v ok %v err %v", pin, ok, err)
	}

	want(bob, cluster.GrantRead)
	want(cy, "")
}

// TestOwnerCannotDeleteDirectGrantWhileTrashed is rule 8 through the
// grant route. The owner cannot delete the direct grant while the pin
// is in the trash when a team of this life grants it. A team grant from
// another life does not block the delete.
func TestOwnerCannotDeleteDirectGrantWhileTrashed(t *testing.T) {
	r := newClassRig(t)
	ctx := context.Background()
	ns := r.pin(r.a, "ruled", nil, &r.carol.membershipID, nil)
	stale := r.pin(r.a, "stale", nil, &r.carol.membershipID, nil)
	if _, err := r.store.CreateTeam(ctx, r.a.ID, "reviewers", nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.AddTeamSeat(ctx, r.a.ID, "reviewers", r.bob.membershipID, nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.UpsertTeamGrant(ctx, r.a.ID, "reviewers", ns, cluster.GrantWrite, []string{"post.decision"}, true, nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.UpsertTeamGrant(ctx, r.a.ID, "reviewers", stale, cluster.GrantWrite, nil, false, nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.UpsertGrant(ctx, r.bob.membershipID, ns, cluster.GrantRead, nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.UpsertGrant(ctx, r.bob.membershipID, stale, cluster.GrantRead, nil); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx,
		`UPDATE statefs_team_grant SET incarnation = '40000000-0000-4000-8000-0000000000aa' WHERE namespace = $1`, stale); err != nil {
		t.Fatal(err)
	}

	if _, err := r.store.TrashNamespace(ctx, ns, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := r.store.TrashNamespace(ctx, stale, nil); err != nil {
		t.Fatal(err)
	}

	names, err := r.store.TeamGrantNames(ctx, r.bob.membershipID, ns)
	if err != nil || !slices.Equal(names, []string{"reviewers"}) {
		t.Fatalf("trashed names %v %v", names, err)
	}

	old, err := r.store.TeamGrantNames(ctx, r.bob.membershipID, stale)
	if err != nil || len(old) != 0 {
		t.Fatalf("other life names %v %v", old, err)
	}

	tok, err := r.mint.Mint(auth.Identity{
		Username: r.carol.username, IdentityID: r.carol.identityID, Kind: "person",
		TenantSlug: r.a.Slug, TenantID: r.a.ID, MembershipID: r.carol.membershipID,
		Caps: []string{auth.CapRead, auth.CapWrite, auth.CapOwn},
	}.Claims(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	path := "/api/v1/tenant/grants?username=" + url.QueryEscape(r.bob.username) + "&namespace="
	resp := call(t, r.ts, http.MethodDelete, path+url.QueryEscape(ns), tok, "")
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "The team reviewers grants this namespace.") {
		t.Fatalf("delete while trashed: %d %s", resp.StatusCode, body)
	}

	var access string
	if err := db.QueryRowContext(ctx,
		`SELECT access FROM statefs_grant WHERE membership_id = $1 AND namespace = $2`,
		r.bob.membershipID, ns).Scan(&access); err != nil || access != cluster.GrantRead {
		t.Fatalf("grant after the refusal: %q %v", access, err)
	}

	if _, err := r.store.RestoreNamespace(ctx, ns); err != nil {
		t.Fatal(err)
	}

	got, err := r.store.EffectiveGrant(ctx, r.bob.membershipID, ns)
	if err != nil || got.Access != cluster.GrantRead || !slices.Equal(got.Source, []string{cluster.GrantSourceDirect}) {
		t.Fatalf("after restore: %+v %v", got, err)
	}

	resp = call(t, r.ts, http.MethodDelete, path+url.QueryEscape(stale), tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete over another life: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestSeatTeamRouteOmitsDirectNone is MX-7 on the route. The seat's
// own team list does not name the namespace its direct none hides.
// An administrator with manage still sees that team grant.
func TestSeatTeamRouteOmitsDirectNone(t *testing.T) {
	r := newClassRig(t)
	ctx := context.Background()
	hidden := r.pin(r.a, "hidden", nil, &r.carol.membershipID, nil)
	open := r.pin(r.a, "open", nil, &r.carol.membershipID, nil)
	if _, err := r.store.CreateTeam(ctx, r.a.ID, "reviewers", nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.AddTeamSeat(ctx, r.a.ID, "reviewers", r.bob.membershipID, nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.UpsertTeamGrant(ctx, r.a.ID, "reviewers", hidden, cluster.GrantWrite, []string{"post.decision"}, true, nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.UpsertTeamGrant(ctx, r.a.ID, "reviewers", open, cluster.GrantRead, nil, false, nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.UpsertGrant(ctx, r.bob.membershipID, hidden, cluster.GrantNone, nil); err != nil {
		t.Fatal(err)
	}

	namesOf := func(tok string) []string {
		t.Helper()
		resp := call(t, r.ts, http.MethodGet, "/api/v1/tenant/teams", tok, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("teams: %d %s", resp.StatusCode, bodyOf(t, resp))
		}

		var body struct {
			Teams []struct {
				Name   string `json:"name"`
				Grants []struct {
					Namespace string `json:"namespace"`
				} `json:"grants"`
			} `json:"teams"`
		}
		decode(t, resp, &body)
		var names []string
		for _, team := range body.Teams {
			if team.Name != "reviewers" {
				continue
			}

			for _, g := range team.Grants {
				names = append(names, g.Namespace)
			}
		}

		slices.Sort(names)
		return names
	}
	if got := namesOf(r.token(r.bob)); !slices.Equal(got, []string{open}) {
		t.Fatalf("bob teams %v", got)
	}

	admin, err := r.mint.Mint(auth.Identity{
		Username: r.admin.username, IdentityID: r.admin.identityID, Kind: "person",
		TenantSlug: r.a.Slug, TenantID: r.a.ID, MembershipID: r.admin.membershipID,
		IsAdmin: true, Caps: []string{auth.CapRead, auth.CapManage},
	}.Claims(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	if got := namesOf(admin); !slices.Equal(got, []string{hidden, open}) {
		t.Fatalf("admin teams %v", got)
	}
}
