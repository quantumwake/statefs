package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
)

// operatorReadRoutes is every SR-30 route (server.go's route table,
// groups.go, telemetryhistory.go): an operator read whose body does NOT
// narrow by the caller's tenant, moved off authorizeRead onto
// authorizeOperatorRead because an ordinary tenant bearer must never
// reach them — see authorizeOperatorRead's doc comment in server.go.
var operatorReadRoutes = []struct{ name, method, path string }{
	{"group instances", http.MethodGet, "/api/v1/cluster/groups/g/instances"},
	{"group namespaces", http.MethodGet, "/api/v1/cluster/groups/g/namespaces"},
	{"group terms", http.MethodGet, "/api/v1/cluster/groups/g/terms"},
	{"group term record", http.MethodGet, "/api/v1/cluster/groups/g/terms/1"},
	{"events", http.MethodGet, "/api/v1/cluster/events"},
	{"nodes", http.MethodGet, "/api/v1/cluster/nodes"},
	{"node detail", http.MethodGet, "/api/v1/cluster/nodes/g"},
	{"stats", http.MethodGet, "/api/v1/cluster/stats"},
	{"metrics", http.MethodGet, "/api/v1/cluster/metrics"},
	{"telemetry history", http.MethodGet, "/api/v1/cluster/telemetry/history"},
	{"info", http.MethodGet, "/api/v1/cluster/info"},
}

// operatorReadHarness wires identity (a tenant with an admin and an
// ordinary member, one application, and one _cluster seat holding
// manage), plus the instance store and telemetry history the eleven
// routes above need to answer instead of 503/404. Read and Service are
// set to DISTINCT tokens — identityHarnessWithConsole's default makes
// Read equal the cluster token, which would let a passing "read token"
// case pass for the wrong reason.
func operatorReadHarness(t *testing.T) (ts *httptest.Server, srv *api.Server, member, admin, appToken, clusterSeat string) {
	t.Helper()
	ts, _, _, srv = identityHarnessWithConsole(t, "")
	srv.Read = clustercredStatic("read-tok")
	srv.Service = clustercredStatic("svc-tok")
	srv.WithInstances(&fakeInstances{byGroup: map[string][]cluster.Instance{}, terms: map[string][]cluster.TermRecord{}})
	srv.WithTelemetryHistory(fakeTelemetryHistory{})

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create tenant: %d", resp.StatusCode)
	}
	admin, _ = exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"bob","password":"bob"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat bob: %d", resp.StatusCode)
	}
	member, _ = exchange(t, ts, `{"username":"bob","password":"bob"}`, http.StatusOK)

	appPriv, _ := seatApplication(t, ts, "app-1", []string{"tenant.read"})
	_, appToken, _ = exchangeApplication(t, ts, "app-1", appPriv, http.StatusOK)

	seatPriv := seatClusterService(t, ts, "cluster-op", []string{"manage"})
	_, clusterSeat, _ = exchangeApplication(t, ts, "cluster-op", seatPriv, http.StatusOK)

	return ts, srv, member, admin, appToken, clusterSeat
}

// operatorReadOpenHarness is the same route set with NO read token
// configured — the development posture (auth off) authorizeOperatorRead
// must still leave open to an anonymous caller, exactly as authorizeRead
// does today.
func operatorReadOpenHarness(t *testing.T) *httptest.Server {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.WithInstances(&fakeInstances{byGroup: map[string][]cluster.Instance{}, terms: map[string][]cluster.TermRecord{}})
	srv.WithTelemetryHistory(fakeTelemetryHistory{})
	if err := reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive}); err != nil {
		t.Fatal(err)
	}
	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// headerCall sends method/path carrying one optional header — the shape
// a token credential (X-Cluster-Token) rides on, unlike call's
// Authorization: Bearer.
func headerCall(t *testing.T, ts *httptest.Server, method, path, hdr, val string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if hdr != "" {
		req.Header.Set(hdr, val)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// refusedAuth is the "not 401 and not 403" check the audit asked for: a
// route's own not-found/not-enabled status (404, 503, …) is not an auth
// refusal, so a passing credential is graded against this, not a literal
// 200.
func refusedAuth(code int) bool {
	return code == http.StatusUnauthorized || code == http.StatusForbidden
}

// TestOperatorReadRoutes_TenantBearersRefused is the SR-30 proof: every
// route this audit moved off authorizeRead onto authorizeOperatorRead
// refuses an ordinary tenant member, a tenant admin, and an application
// — none of them is an operator credential, whatever capability it holds
// — while the cluster token, the read token, the service token, and a
// _cluster seat holding manage all still reach the handler; an anonymous
// caller is 401 when the read token is configured and allowed through
// when it is not (the fail-open development posture, unchanged). It
// fails against main's gate (authorizeRead) — proven by hand, see the
// PR/handoff notes for the transcript: pointing one route's handler back
// at authorizeRead makes the tenant-member and tenant-admin assertions
// below fail, because authorizeRead admits any bearer.
func TestOperatorReadRoutes_TenantBearersRefused(t *testing.T) {
	ts, _, member, admin, appToken, clusterSeat := operatorReadHarness(t)
	openTS := operatorReadOpenHarness(t)

	for _, rt := range operatorReadRoutes {
		t.Run(rt.name, func(t *testing.T) {
			if resp := call(t, ts, rt.method, rt.path, member, ""); resp.StatusCode != http.StatusForbidden {
				t.Errorf("tenant member: %d, want 403", resp.StatusCode)
			}
			if resp := call(t, ts, rt.method, rt.path, admin, ""); resp.StatusCode != http.StatusForbidden {
				t.Errorf("tenant admin: %d, want 403", resp.StatusCode)
			}
			if resp := call(t, ts, rt.method, rt.path, appToken, ""); resp.StatusCode != http.StatusForbidden {
				t.Errorf("application: %d, want 403", resp.StatusCode)
			}
			if resp := headerCall(t, ts, rt.method, rt.path, "X-Cluster-Token", "read-tok"); refusedAuth(resp.StatusCode) {
				t.Errorf("read token: %d, want neither 401 nor 403", resp.StatusCode)
			}
			if resp := headerCall(t, ts, rt.method, rt.path, "X-Cluster-Token", "svc-tok"); refusedAuth(resp.StatusCode) {
				t.Errorf("service token: %d, want neither 401 nor 403", resp.StatusCode)
			}
			if resp := headerCall(t, ts, rt.method, rt.path, "X-Cluster-Token", "op-token"); refusedAuth(resp.StatusCode) {
				t.Errorf("cluster token: %d, want neither 401 nor 403", resp.StatusCode)
			}
			if resp := call(t, ts, rt.method, rt.path, clusterSeat, ""); refusedAuth(resp.StatusCode) {
				t.Errorf("_cluster manage seat: %d, want neither 401 nor 403", resp.StatusCode)
			}
			if resp := headerCall(t, ts, rt.method, rt.path, "", ""); resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("anonymous, read token configured: %d, want 401", resp.StatusCode)
			}
			if resp := headerCall(t, openTS, rt.method, rt.path, "", ""); refusedAuth(resp.StatusCode) {
				t.Errorf("anonymous, no read token configured: %d, want neither 401 nor 403 (open dev posture)", resp.StatusCode)
			}
		})
	}
}
