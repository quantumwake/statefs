// routetenantwall_test.go pins SR-32: the route
// answer names a namespace's primary and its position, so a signed-in
// tenant must not be able to resolve ANOTHER tenant's namespace through it
// — and the refusal must be the same 404 an unpinned namespace gets, so
// the route is not an existence oracle either. Inside a tenant, a seat
// routes only a namespace that it could mint a ticket for
// (routemint_test.go), and an application routes only the tenants it
// created.
package api_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
)

// tenantWallHarness is publicViewHarness plus an identity store that
// records "mine" as tenant t-a's operator-created namespace, "owned" as
// t-a's namespace owned by the seat m-owner (m-grantee holds read on it),
// and t-a as a tenant that the application seat app-m1 created.
func tenantWallHarness(t *testing.T) (*httptest.Server, *auth.JWT, *fakeIdentity) {
	t.Helper()
	ts, minter, ids, _ := tenantWallServer(t)
	return ts, minter, ids
}

// tenantWallServer is tenantWallHarness with the server, so a test can add
// a trash, a transfer store or a sponsor store.
func tenantWallServer(t *testing.T) (*httptest.Server, *auth.JWT, *fakeIdentity, *api.Server) {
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
	for _, id := range []string{"m-a", "m-owner", "m-grantee", "m-peer"} {
		ids.putLiveSeat(id, "t-a", false)
	}
	ids.putLiveSeat("m-admin", "t-a", true)
	ids.putLiveSeat("m-b", "t-b", false)
	// Cluster seats the route tests mint by hand. The tenant id is the
	// one the token carries, so the seat read finds a live row.
	ids.putLiveSeat("app-m1", "t-a", false)
	ids.putLiveSeat("app-m2", "t-a", false)
	ids.putLiveSeat("m-ops", "t-cluster", false)
	ids.owners["mine"] = [2]string{"t-a", ""}
	ids.owners["owned"] = [2]string{"t-a", "m-owner"}
	ids.grants["m-grantee|owned"] = "read"
	creator := "app-m1"
	ids.tenants["acme"] = postgres.Tenant{ID: "t-a", Slug: "acme", CreatedByMembershipID: &creator}
	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}
	srv.WithIdentity(ids, signer, 0)

	if err := reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive}); err != nil {
		t.Fatalf("register node: %v", err)
	}
	for _, ns := range []string{"mine", "owned"} {
		if _, err := dir.Pin(context.Background(), ns, "g"); err != nil {
			t.Fatalf("pin %s: %v", ns, err)
		}
	}

	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, minter, ids, srv
}

func TestRouteAnswer_TenantWall(t *testing.T) {
	ts, minter, _ := tenantWallHarness(t)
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
	if code, body := get("/api/v1/cluster/route/mine", mint(auth.Claims{"sub": "a-reader", "identity": "i-a", "tenant_id": "t-a", "membership": "m-a", "caps": []string{"read"}})); code != http.StatusOK {
		t.Fatalf("own tenant: %d %s, want 200", code, body)
	}

	// An application — a cluster seat, tenant "_cluster" — routes the
	// namespaces of a tenant it created (D-A3), and nothing else: another
	// application's tenant gets the same 404 as an unpinned name.
	app := func(membership string) string {
		return mint(auth.Claims{"sub": "app", "identity": "i-app", "kind": "application", "tenant": auth.ClusterTenantSlug, "tenant_id": "t-a", "membership": membership})
	}
	if code, body := get("/api/v1/cluster/route/mine", app("app-m1")); code != http.StatusOK {
		t.Fatalf("application routing a tenant it created: %d %s, want 200", code, body)
	}
	codeApp, bodyApp := get("/api/v1/cluster/route/mine", app("app-m2"))
	_, bodyAppNone := get("/api/v1/cluster/route/nowhere", app("app-m2"))
	if codeApp != http.StatusNotFound || bodyApp != bodyAppNone {
		t.Fatalf("application routing a tenant it did not create: %d %q, want the 404 of an unpinned name %q", codeApp, bodyApp, bodyAppNone)
	}

	// Inside the tenant, a seat routes only what it may open: the owner,
	// a grantee and an administrator get the answer; another seat gets
	// the 404 of an unpinned name.
	seat := func(membership string, admin bool) string {
		return mint(auth.Claims{"sub": membership, "identity": "i-" + membership, "tenant": "acme", "tenant_id": "t-a", "membership": membership, "is_admin": admin, "caps": []string{"read"}})
	}
	for _, c := range []struct {
		who   string
		admin bool
	}{{"m-owner", false}, {"m-grantee", false}, {"m-admin", true}} {
		if code, body := get("/api/v1/cluster/route/owned", seat(c.who, c.admin)); code != http.StatusOK {
			t.Fatalf("%s routing owned: %d %s, want 200", c.who, code, body)
		}
	}
	codePeer, bodyPeer := get("/api/v1/cluster/route/owned", seat("m-peer", false))
	_, bodyPeerNone := get("/api/v1/cluster/route/nowhere", seat("m-peer", false))
	if codePeer != http.StatusNotFound || bodyPeer != bodyPeerNone {
		t.Fatalf("a seat with no path routing owned: %d %q, want the 404 of an unpinned name %q", codePeer, bodyPeer, bodyPeerNone)
	}

	// Another tenant is refused — with exactly the body an unpinned
	// namespace gets, so the route says nothing about existence.
	codeB, bodyB := get("/api/v1/cluster/route/mine", mint(auth.Claims{"sub": "b-reader", "identity": "i-b", "tenant_id": "t-b", "membership": "m-b", "caps": []string{"read"}}))
	codeNone, bodyNone := get("/api/v1/cluster/route/nowhere", mint(auth.Claims{"sub": "b-reader", "identity": "i-b", "tenant_id": "t-b", "membership": "m-b", "caps": []string{"read"}}))
	if codeB != http.StatusNotFound {
		t.Fatalf("another tenant resolving mine: %d %s, want 404 (the route answer is an existence oracle plus that tenant's position)", codeB, bodyB)
	}
	if codeNone != http.StatusNotFound || bodyB != bodyNone {
		t.Fatalf("the refusal must be indistinguishable from an unpinned namespace: got %q vs %q", bodyB, bodyNone)
	}

	// A token that names the tenant and no seat mints no ticket (401), so
	// it routes nothing.
	for name, claims := range map[string]auth.Claims{
		"no seat":     {"sub": "a-reader", "identity": "i-a", "tenant_id": "t-a", "caps": []string{"read"}},
		"no identity": {"sub": "a-reader", "tenant_id": "t-a", "membership": "m-a", "caps": []string{"read"}},
	} {
		if code, _ := get("/auth/ticket?ns=mine&verbs=read", mint(claims)); code != http.StatusUnauthorized {
			t.Fatalf("a token with %s: ticket %d, want 401", name, code)
		}

		if code, body := get("/api/v1/cluster/route/mine", mint(claims)); code != http.StatusNotFound || body != bodyNone {
			t.Fatalf("a token with %s: route %d %q, want the 404 of an unpinned name", name, code, body)
		}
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

// TestRouteAnswer_FailsClosed: every lookup the route's wall makes refuses
// when it fails, a pin with no tenant routes for no seat and no
// application, and a key routes only when it could mint a ticket. Each
// refusal is the 404 of an unpinned name.
func TestRouteAnswer_FailsClosed(t *testing.T) {
	ts, minter, ids := tenantWallHarness(t)
	mint := func(claims auth.Claims) string {
		t.Helper()
		tok, err := minter.Mint(claims, time.Hour)
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		return tok
	}
	route := func(ns, tok string) int {
		t.Helper()
		resp := call(t, ts, http.MethodGet, "/api/v1/cluster/route/"+ns, tok, "")
		resp.Body.Close()
		return resp.StatusCode
	}
	seat := func(membership string, caps ...string) string {
		return mint(auth.Claims{"sub": membership, "identity": "i-" + membership, "tenant": "acme", "tenant_id": "t-a", "membership": membership, "caps": caps})
	}
	app := mint(auth.Claims{"sub": "app", "identity": "i-app", "kind": "application", "tenant": auth.ClusterTenantSlug, "tenant_id": "t-a", "membership": "app-m1"})
	boom := errors.New("store down")

	// The baseline: each of these routes when nothing fails.
	if code := route("owned", seat("m-grantee", "read")); code != http.StatusOK {
		t.Fatalf("grantee baseline: %d, want 200", code)
	}
	if code := route("mine", seat("m-peer", "read")); code != http.StatusOK {
		t.Fatalf("operator-created pin baseline: %d, want 200", code)
	}
	if code := route("mine", app); code != http.StatusOK {
		t.Fatalf("application baseline: %d, want 200", code)
	}

	// The owner's key with write and no read mints a write ticket, so it
	// routes. A key that mints no ticket, and a write key with only a read
	// grant, get no route (routemint_test.go has every combination).
	if code := route("owned", seat("m-owner", "own", "write")); code != http.StatusOK {
		t.Fatalf("the owner's key with write and no read: %d, want 200", code)
	}
	for _, c := range []struct {
		membership string
		caps       []string
	}{{"m-owner", []string{"own"}}, {"m-owner", []string{"manage"}}, {"m-grantee", []string{"write"}}} {
		if code := route("owned", seat(c.membership, c.caps...)); code != http.StatusNotFound {
			t.Fatalf("%s with %v: %d, want 404", c.membership, c.caps, code)
		}
	}

	// A pin with no tenant routes for no seat and no application.
	ids.owners["mine"] = [2]string{"", ""}
	if code := route("mine", seat("m-peer", "read")); code != http.StatusNotFound {
		t.Fatalf("a seat routing a pin with no tenant: %d, want 404", code)
	}
	if code := route("mine", app); code != http.StatusNotFound {
		t.Fatalf("an application routing a pin with no tenant: %d, want 404", code)
	}
	ids.owners["mine"] = [2]string{"t-a", ""}

	for _, c := range []struct {
		name string
		set  func(error)
		tok  string
		ns   string
	}{
		{"owner read, seat", func(e error) { ids.ownerErr = e }, seat("m-grantee", "read"), "owned"},
		{"owner read, application", func(e error) { ids.ownerErr = e }, app, "mine"},
		{"creator read (grant gate)", func(e error) { ids.creatorErr = e }, seat("m-peer", "read"), "mine"},
		{"grant read", func(e error) { ids.grantErr = e }, seat("m-grantee", "read"), "owned"},
		{"creator read, write key", func(e error) { ids.creatorErr = e }, seat("m-peer", "write"), "mine"},
		{"tenants of the application", func(e error) { ids.tenantsCreatedErr = e }, app, "mine"},
	} {
		c.set(boom)
		if code := route(c.ns, c.tok); code != http.StatusNotFound {
			t.Errorf("%s fails: %d, want 404", c.name, code)
		}
		c.set(nil)
	}
}
