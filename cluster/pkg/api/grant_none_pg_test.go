package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
)

// TestRouteSetsDirectNoneOverATeamGrant writes a direct none through the
// grant route on Postgres. The seat's team grant is write until that
// route runs. After it, the effective grant is the direct none.
func TestRouteSetsDirectNoneOverATeamGrant(t *testing.T) {
	ctx, store := openGrantNoneStore(t)
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	group := "dn-" + run
	if err := store.Register(ctx, cluster.Node{ID: group, BaseURL: "http://" + group}); err != nil {
		t.Fatal(err)
	}

	tn, err := store.CreateTenant(ctx, "dn-"+run, "dn", nil)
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
	ns := "dn-ns-" + run
	if _, err := store.Pin(ctx, ns, group); err != nil {
		t.Fatal(err)
	}

	if ok, err := store.ClaimNamespace(ctx, ns, tn.ID, &bob.ID, nil); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	if _, err := store.CreateTeam(ctx, tn.ID, "reviewers", nil); err != nil {
		t.Fatal(err)
	}

	if err := store.AddTeamSeat(ctx, tn.ID, "reviewers", cy.ID, nil); err != nil {
		t.Fatal(err)
	}

	if err := store.UpsertTeamGrant(ctx, tn.ID, "reviewers", ns, cluster.GrantWrite, []string{"post.decision"}, true, nil); err != nil {
		t.Fatal(err)
	}

	wantEffective := func(access string, source []string) {
		t.Helper()
		got, err := store.EffectiveGrant(ctx, cy.ID, ns)
		if err != nil {
			t.Fatal(err)
		}

		if got.Access != access || !slices.Equal(got.Source, source) {
			t.Fatalf("effective %+v, want %s %v", got, access, source)
		}
	}
	wantEffective(cluster.GrantWrite, []string{"reviewers"})

	router := cluster.NewRouter(store, store, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, store, store, "op-token", discard())
	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}

	srv.WithIdentity(store, signer, 0)
	srv.WithTrash(store)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	post := func(body string) *http.Response {
		t.Helper()
		return opCall(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant="+tn.Slug, body)
	}
	grantBody := func(access, kinds string) string {
		if kinds == "" {
			return fmt.Sprintf(`{"username":%q,"namespace":%q,"access":%q}`, cy.Username, ns, access)
		}

		return fmt.Sprintf(`{"username":%q,"namespace":%q,"access":%q,"kinds":%s}`, cy.Username, ns, access, kinds)
	}

	if text := teamCode(t, post(grantBody("none", `["post.decision"]`)), http.StatusBadRequest); !strings.Contains(text, "a grant of none has no kinds") {
		t.Fatalf("none with kinds: %s", text)
	}

	wantEffective(cluster.GrantWrite, []string{"reviewers"})
	resp := post(grantBody("none", ""))
	raw := teamCode(t, resp, http.StatusOK)
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}

	granted, _ := body["granted"].(map[string]any)
	if granted["username"] != cy.Username || granted["namespace"] != ns || granted["access"] != "none" {
		t.Fatalf("granted: %v", granted)
	}

	if _, ok := granted["kinds"]; ok {
		t.Fatalf("kinds in the answer: %v", granted)
	}

	wantEffective("", []string{cluster.GrantSourceDirect})
	row := directGrantRow(t, store, ctx, tn.ID, cy.Username, ns)
	if row.Access != cluster.GrantNone || !row.ReplacesTeam || len(row.Kinds) != 0 {
		t.Fatalf("stored %+v", row)
	}

	if resp := post(grantBody("write", `["post.decision"]`)); resp.StatusCode != http.StatusOK {
		t.Fatalf("write: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	row = directGrantRow(t, store, ctx, tn.ID, cy.Username, ns)
	if row.Access != cluster.GrantWrite || len(row.Kinds) != 1 {
		t.Fatalf("write stored %+v", row)
	}

	if resp := post(grantBody("none", "")); resp.StatusCode != http.StatusOK {
		t.Fatalf("none again: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	row = directGrantRow(t, store, ctx, tn.ID, cy.Username, ns)
	if row.Access != cluster.GrantNone || len(row.Kinds) != 0 {
		t.Fatalf("none cleared kinds: %+v", row)
	}

	wantEffective("", []string{cluster.GrantSourceDirect})
}

func directGrantRow(t *testing.T, store *postgres.Store, ctx context.Context, tenantID, username, namespace string) postgres.Grant {
	t.Helper()
	rows, err := store.ListGrants(ctx, tenantID)
	if err != nil {
		t.Fatal(err)
	}

	for _, row := range rows {
		if row.Username == username && row.Namespace == namespace && row.Source == cluster.GrantSourceDirect {
			return row
		}
	}

	t.Fatalf("no direct grant for %s on %s", username, namespace)
	return postgres.Grant{}
}

func openGrantNoneStore(t *testing.T) (context.Context, *postgres.Store) {
	t.Helper()
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TEST_PG_DSN not set")
	}

	ctx := context.Background()
	store, err := postgres.New(ctx, dsn, postgres.Options{})
	if err != nil || store.Ping(ctx) != nil {
		t.Skip("TEST_PG_DSN not reachable")
	}

	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	return ctx, store
}
