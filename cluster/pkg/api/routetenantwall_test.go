// routetenantwall_test.go pins SR-32: the route
// answer names a namespace's primary and its position, so a signed-in
// tenant must not be able to resolve ANOTHER tenant's namespace through it
// — and the refusal must be the same 404 an unpinned namespace gets, so
// the route is not an existence oracle either.
package api_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
)

// tenantWallHarness is publicViewHarness plus an identity store that
// records "mine" as tenant t-a's namespace.
func tenantWallHarness(t *testing.T) (*httptest.Server, *auth.JWT) {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.AllowPrivateNodes = true
	srv.Read = clustercredStatic("read-token")

	minter := auth.NewJWT([]byte("test-secret"), nil)
	srv.WithAuth(auth.Chain{minter}, minter, 0)

	instances := &fakeInstances{byGroup: map[string][]cluster.Instance{}, terms: map[string][]cluster.TermRecord{}}
	instances.primary = map[string]cluster.Instance{"g": leakyPrimary()}
	srv.WithInstances(instances)

	ids := newFakeIdentity()
	ids.owners["mine"] = [2]string{"t-a", ""}
	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}
	srv.WithIdentity(ids, signer, 0)

	if err := reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive}); err != nil {
		t.Fatalf("register node: %v", err)
	}
	if _, err := dir.Pin(context.Background(), "mine", "g"); err != nil {
		t.Fatalf("pin mine: %v", err)
	}

	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, minter
}

func TestRouteAnswer_TenantWall(t *testing.T) {
	ts, minter := tenantWallHarness(t)
	mint := func(claims auth.Claims) string {
		t.Helper()
		tok, err := minter.Mint(claims, time.Hour)
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		return tok
	}
	get := func(path, tok string) (int, string) {
		t.Helper()
		resp := call(t, ts, http.MethodGet, path, tok, "")
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(body)
	}

	// The namespace's own tenant resolves it.
	if code, body := get("/api/v1/cluster/route/mine", mint(auth.Claims{"sub": "a-reader", "tenant_id": "t-a"})); code != http.StatusOK {
		t.Fatalf("own tenant: %d %s, want 200", code, body)
	}

	// An application — a cluster seat, tenant "_cluster" — routes to a
	// customer namespace: the wall is for customer tenants, and the
	// member's ticket check is what bounds an application (SR-32b).
	if code, body := get("/api/v1/cluster/route/mine", mint(auth.Claims{"sub": "app-1", "kind": "application", "tenant": auth.ClusterTenantSlug, "tenant_id": "t-cluster"})); code != http.StatusOK {
		t.Fatalf("application bearer resolving a customer namespace: %d %s, want 200 (the member, not the route, refuses it)", code, body)
	}

	// Another tenant is refused — with exactly the body an unpinned
	// namespace gets, so the route says nothing about existence.
	codeB, bodyB := get("/api/v1/cluster/route/mine", mint(auth.Claims{"sub": "b-reader", "tenant_id": "t-b"}))
	codeNone, bodyNone := get("/api/v1/cluster/route/nowhere", mint(auth.Claims{"sub": "b-reader", "tenant_id": "t-b"}))
	if codeB != http.StatusNotFound {
		t.Fatalf("another tenant resolving mine: %d %s, want 404 (the route answer is an existence oracle plus that tenant's position)", codeB, bodyB)
	}
	if codeNone != http.StatusNotFound || bodyB != bodyNone {
		t.Fatalf("the refusal must be indistinguishable from an unpinned namespace: got %q vs %q", bodyB, bodyNone)
	}

	// The operator's read token is not a tenant: it resolves anything.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/cluster/route/mine", nil)
	req.Header.Set("X-Cluster-Token", "read-token")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read token: %d %s, want 200", resp.StatusCode, body)
	}

	// A legacy bearer with no tenant_id keeps working, as on the named route.
	if code, body := get("/api/v1/cluster/route/mine", mint(auth.Claims{"sub": "legacy"})); code != http.StatusOK {
		t.Fatalf("tenant-less bearer: %d %s, want 200", code, body)
	}
}
