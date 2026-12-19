package api_test

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestGraphOmitsTeamEdgeOnTrashedPin is the graph on a real Postgres.
// A direct none on a trashed pin hides the team edge. The grant list
// still returns both rows. A direct write on a trashed pin is on
// neither surface. A live pin still shows its direct edge and its team
// edge.
func TestGraphOmitsTeamEdgeOnTrashedPin(t *testing.T) {
	r := newClassRig(t)
	ctx := context.Background()
	hidden := r.pin(r.a, "hidden", nil, nil, nil)
	live := r.pin(r.a, "live", nil, nil, nil)
	oldwrite := r.pin(r.a, "oldwrite", nil, nil, nil)
	if err := r.store.UpsertGrant(ctx, r.bob.membershipID, hidden, cluster.GrantNone, nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.UpsertGrant(ctx, r.bob.membershipID, live, cluster.GrantRead, nil); err != nil {
		t.Fatal(err)
	}

	if err := r.store.UpsertGrant(ctx, r.bob.membershipID, oldwrite, cluster.GrantWrite, nil); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })
	var teamID string
	if err := db.QueryRowContext(ctx,
		`INSERT INTO statefs_team (tenant_id, name) VALUES ($1, $2) RETURNING id::text`,
		r.a.ID, "writers-"+r.run).Scan(&teamID); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx,
		`INSERT INTO statefs_team_member (team_id, membership_id, tenant_id) VALUES ($1, $2, $3)`,
		teamID, r.bob.membershipID, r.a.ID); err != nil {
		t.Fatal(err)
	}

	for _, row := range []struct {
		namespace, access string
	}{
		{hidden, cluster.GrantWrite},
		{live, cluster.GrantRead},
	} {
		res, err := db.ExecContext(ctx,
			`INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation)
			 SELECT $1, $2, $3, '[]'::jsonb, p.incarnation
			   FROM statefs_cluster_namespace_pin p
			  WHERE p.namespace = $2`,
			teamID, row.namespace, row.access)
		if err != nil {
			t.Fatal(err)
		}

		n, _ := res.RowsAffected()
		if n != 1 {
			t.Fatalf("team grant on %s wrote %d rows", row.namespace, n)
		}
	}

	if _, err := r.store.TrashNamespace(ctx, hidden, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := r.store.TrashNamespace(ctx, oldwrite, nil); err != nil {
		t.Fatal(err)
	}

	ticket, err := r.store.EffectiveGrant(ctx, r.bob.membershipID, hidden)
	if err != nil || ticket.Access != "" || len(ticket.Source) != 0 {
		t.Fatalf("hidden ticket: %+v %v", ticket, err)
	}

	id := auth.Identity{
		Username: r.admin.username, IdentityID: r.admin.identityID, Kind: "person",
		TenantSlug: r.a.Slug, TenantID: r.a.ID, MembershipID: r.admin.membershipID,
		IsAdmin: true, Caps: []string{auth.CapRead, auth.CapOwn, auth.CapManage},
	}
	adminTok, err := r.mint.Mint(id.Claims(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	type edge struct {
		MembershipID string `json:"membership_id"`
		Namespace    string `json:"namespace"`
		Access       string `json:"access"`
		Source       string `json:"source"`
		ReplacesTeam bool   `json:"replaces_team"`
	}
	type graphBody struct {
		Grants []edge `json:"grants"`
	}
	names := func(edges []edge) map[string][]string {
		t.Helper()
		out := map[string][]string{}
		for _, e := range edges {
			if e.MembershipID != r.bob.membershipID {
				continue
			}

			if e.Access == cluster.GrantNone || e.Access == "" {
				t.Fatalf("graph edge access %q on %s", e.Access, e.Namespace)
			}

			out[e.Namespace] = append(out[e.Namespace], e.Source)
		}

		return out
	}
	assertGraph := func(tok string) {
		t.Helper()
		resp := call(t, r.ts, http.MethodGet, "/api/v1/tenant/graph", tok, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("graph: %d", resp.StatusCode)
		}

		var g graphBody
		decode(t, resp, &g)
		got := names(g.Grants)
		if _, ok := got[hidden]; ok {
			t.Fatalf("graph names %s: %v", hidden, got)
		}

		if _, ok := got[oldwrite]; ok {
			t.Fatalf("graph names trashed write %s: %v", oldwrite, got)
		}

		liveEdges := map[string]bool{}
		for _, source := range got[live] {
			liveEdges[source] = true
		}

		if !liveEdges[cluster.GrantSourceDirect] || !liveEdges["writers-"+r.run] || len(got[live]) != 2 {
			t.Fatalf("live edges %v, want direct and writers", got[live])
		}
	}
	assertGraph(adminTok)
	assertGraph(r.token(r.bob))

	resp := call(t, r.ts, http.MethodGet, "/api/v1/tenant/grants", adminTok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grants: %d", resp.StatusCode)
	}

	var listed struct {
		Grants []edge `json:"grants"`
	}
	decode(t, resp, &listed)
	var hiddenNone, hiddenTeam bool
	for _, e := range listed.Grants {
		if e.MembershipID != r.bob.membershipID {
			continue
		}

		if e.Namespace == oldwrite {
			t.Fatalf("grant list has trashed write: %+v", e)
		}

		if e.Namespace == hidden && e.Source == cluster.GrantSourceDirect {
			if e.Access != cluster.GrantNone || !e.ReplacesTeam {
				t.Fatalf("hidden direct: %+v", e)
			}

			hiddenNone = true
		}

		if e.Namespace == hidden && e.Source == "writers-"+r.run && e.Access == cluster.GrantWrite {
			hiddenTeam = true
		}
	}

	if !hiddenNone || !hiddenTeam {
		t.Fatalf("grant list lost the none path: %+v", listed.Grants)
	}
}
