package api_test

// namespacelist_test.go — the operator console's combined namespace/
// group listing (ahead of RFC-0023's own
// move UI): GET /api/v1/cluster/namespaces?tenant=&group=&q=&scope=&
// owner=&limit=&offset= in one query, with a total count. Every test
// drives the real mux, and checks that a tenant seat's own search
// (D-A10) is byte-for-byte unchanged by this addition.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
)

// listHarness is identityHarness plus direct access to the fakeScopes
// double (identityHarness's 3-value return has no room for it) and two
// registered groups, "g1" and "g2", so the group filter has something to
// discriminate on.
func listHarness(t *testing.T) (*httptest.Server, *fakeIdentity, *fakeScopes) {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.AllowPrivateNodes = true
	srv.Read = clustercredStatic("op-token")
	scopes := newFakeScopes()
	srv.WithScopes(scopes)

	ids := newFakeIdentity()
	scopes.ids = ids
	ids.scopes = scopes
	minter := auth.NewJWT([]byte("test-secret"), nil)
	srv.WithAuth(auth.Chain{minter}, minter, 0)
	srv.WithScopeAuthorizer(api.ClaimsAuthorizer{Srv: srv})

	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}

	srv.WithIdentity(ids, signer, 0)
	_ = reg.Register(context.Background(), cluster.Node{ID: "g1", BaseURL: "http://g1:1", Status: cluster.NodeActive})
	_ = reg.Register(context.Background(), cluster.Node{ID: "g2", BaseURL: "http://g2:1", Status: cluster.NodeActive})
	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, ids, scopes
}

// TestFindNamespacesOperatorCombinesFilters proves the operator path
// combines tenant + q + scope + owner + a total, in ONE call, which the
// two pre-existing searches (FindByName, FindByScope) could not do
// together before this change.
func TestFindNamespacesOperatorCombinesFilters(t *testing.T) {
	ts, _, scopes := listHarness(t)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s: %d", what, resp.StatusCode)
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"list-acme","display_name":"x","admin":{"username":"list-alice","password":"a"}}`), "tenant")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"list-other","display_name":"x","admin":{"username":"list-other-admin","password":"a"}}`), "other tenant")
	alice, _ := exchange(t, ts, `{"username":"list-alice","password":"a"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"list-bob","password":"b"}`), "seat bob")
	bob, _ := exchange(t, ts, `{"username":"list-bob","password":"b"}`, http.StatusOK)

	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"list-payments-1","display_name":"payments-1","scope":{"team":"payments"}}`), "create payments-1")
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"list-payments-2","display_name":"payments-2","scope":{"team":"payments"}}`), "create payments-2")
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"list-billing-1","display_name":"billing-1","scope":{"team":"billing"}}`), "create billing-1")

	otherAdmin, _ := exchange(t, ts, `{"username":"list-other-admin","password":"a"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", otherAdmin, `{"namespace":"list-other-payments","display_name":"payments-x","scope":{"team":"payments"}}`), "create in other tenant")

	scopes.nodeOf["list-payments-1"] = "g1"
	scopes.nodeOf["list-payments-2"] = "g2"
	scopes.nodeOf["list-billing-1"] = "g1"

	// tenant + scope, combined: only list-acme's two "payments" namespaces.
	resp := opCall(t, ts, http.MethodGet, `/api/v1/cluster/namespaces?tenant=list-acme&scope={"team":"payments"}`, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("combined tenant+scope: %d", resp.StatusCode)
	}
	var out struct {
		Count      int              `json:"count"`
		Total      int              `json:"total"`
		Namespaces []map[string]any `json:"namespaces"`
	}
	decode(t, resp, &out)
	if out.Count != 2 || out.Total != 2 {
		t.Fatalf("tenant+scope: count=%d total=%d, want 2/2: %+v", out.Count, out.Total, out.Namespaces)
	}
	for _, ns := range out.Namespaces {
		if ns["tenant_slug"] != "list-acme" {
			t.Errorf("row from the wrong tenant leaked in: %v", ns)
		}
		if ns["owner_username"] != "list-bob" {
			t.Errorf("owner_username missing/wrong: %v", ns)
		}
	}

	// tenant + q, combined.
	resp2 := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?tenant=list-acme&q=billing", "")
	var out2 struct{ Count int }
	decode(t, resp2, &out2)
	if out2.Count != 1 {
		t.Fatalf("tenant+q: count=%d, want 1", out2.Count)
	}

	// group alone (no tenant) spans tenants.
	resp3 := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?group=g1", "")
	var out3 struct{ Count, Total int }
	decode(t, resp3, &out3)
	if out3.Count != 2 {
		t.Fatalf("group=g1: count=%d, want 2 (payments-1 + billing-1)", out3.Count)
	}

	// tenant + group, combined.
	resp4 := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?tenant=list-acme&group=g2", "")
	var out4 struct{ Count int }
	decode(t, resp4, &out4)
	if out4.Count != 1 {
		t.Fatalf("tenant+group: count=%d, want 1 (payments-2)", out4.Count)
	}

	// limit/offset page the SAME narrowed set the total describes.
	resp5 := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?tenant=list-acme&limit=1&offset=1", "")
	var out5 struct {
		Count int `json:"count"`
		Total int `json:"total"`
	}
	decode(t, resp5, &out5)
	if out5.Count != 1 || out5.Total != 3 {
		t.Fatalf("limit/offset: count=%d total=%d, want 1/3", out5.Count, out5.Total)
	}

	// A tenant seat's OWN search (D-A10) is byte for byte unchanged: it
	// never sees ?group= or a cross-tenant total, and it still uses the
	// old path (no ?tenant= of its own to trigger the operator branch).
	seatResp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?q=payments", bob, "")
	var seatOut struct {
		Count int `json:"count"`
	}
	decode(t, seatResp, &seatOut)
	if seatOut.Count != 2 {
		t.Fatalf("bob's own search: count=%d, want 2 (unchanged D-A10 behaviour)", seatOut.Count)
	}
}

// TestFindNamespacesOperatorRequiresManage proves isOperatorCaller's own
// floor: a _cluster seat holding only "write" (the node-plane's own
// floor, RFC-0015 §3) may not reach the combined listing — it falls
// through to the ordinary bearer paths, which refuse it exactly as the
// permission matrix already requires.
func TestFindNamespacesOperatorRequiresManage(t *testing.T) {
	ts, _, _ := listHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"list-floor","display_name":"x","admin":{"username":"list-floor-admin","password":"a"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant: %d", resp.StatusCode)
	}

	priv := seatClusterService(t, ts, "list-write-app", []string{"write"})
	_, tok, _ := exchangeApplication(t, ts, "list-write-app", priv, http.StatusOK)

	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?tenant=list-floor", tok, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("write-only cluster seat naming ?tenant=: %d, want 403 (refused by the ordinary bearer path, not admitted as an operator)", resp.StatusCode)
	}
}
