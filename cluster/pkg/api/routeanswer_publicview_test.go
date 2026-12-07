// routeanswer_publicview_test.go proves SR-29's fix: routeAnswer's
// `primary` field is the narrow RouteMember view, never the full
// cluster.Instance. A route/resolve answer is TENANT-facing (any
// authenticated reader may resolve ITS OWN namespace through it), while
// cluster.Instance carries every namespace the primary holds — marks,
// sizes, indexes, resources — across every tenant sharing that member.
// Every test here builds a primary that reports namespaces belonging to
// OTHER tenants than the one being resolved, and checks that none of that
// leaks into the answer: neither as an unexpected key on `primary` nor as
// a namespace id anywhere in the raw response body.
package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/pkg/resources"
)

// leakyPrimary is a group's primary as a real heartbeat would report it
// since RFC-0024 lifted the old 64-namespace MarksCap ceiling:
// full per-namespace detail for every namespace the member holds, not
// only the caller's own. "mine" is the namespace under test; "other-ns-1"
// and "other-ns-2" stand in for other tenants sharing the same group.
func leakyPrimary() cluster.Instance {
	return cluster.Instance{
		ID: "m1", NodeID: "g", Role: cluster.RolePrimary, Status: cluster.InstanceActive,
		BaseURL: "http://m1.example:8876", ControlURL: "http://m1.internal:8876", GRPCAddr: "m1:7000",
		LastHeartbeat: time.Now().UTC(), WrittenTotal: 999, NamespaceCount: 3,
		SizesTotal:  &cluster.NamespaceSize{Rows: 11010, TotalBytes: 1851000},
		Maintenance: &cluster.Maintenance{},
		Marks: map[string]cluster.Marks{
			"mine":       {},
			"other-ns-1": {},
			"other-ns-2": {},
		},
		Sizes: map[string]cluster.NamespaceSize{
			"mine":       {Rows: 10, TotalBytes: 1000},
			"other-ns-1": {Rows: 5000, TotalBytes: 900000},
			"other-ns-2": {Rows: 6000, TotalBytes: 950000},
		},
		Indexes: map[string]map[string]cluster.IndexState{
			"mine":       {"by_user": {State: "ready", BuiltThrough: 10, Epoch: 1}},
			"other-ns-1": {"by_user": {State: "ready", BuiltThrough: 5000, Epoch: 1}},
			"other-ns-2": {"by_user": {State: "building", BuiltThrough: 100, Epoch: 1}},
		},
		Resources: &resources.Resources{},
	}
}

// publicViewHarness wires one directory server with every port the three
// exercised routes need: a scope store + scope authorizer (the tenant
// write plane, namespaces.go), a JWT validator (the tenant read plane's
// bearer, authorizeRead) and an instance store whose primary for group
// "g" is leakyPrimary. Read is explicitly gated (mirrors SR-3's
// default, CLUSTER_READ_TOKEN set) so the read-plane test
// below proves the leak survives on a real deployment, not only a dev-mode
// open one.
func publicViewHarness(t *testing.T) (*httptest.Server, *fakeInstances, *auth.JWT) {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.AllowPrivateNodes = true
	srv.Read = clustercredStatic("read-token")

	scopes := newFakeScopes()
	srv.WithScopes(scopes)
	srv.WithScopeAuthorizer(fakeAuthorizer{byToken: map[string]map[string]any{
		"acme-key": {"firm": "acme"},
	}})

	minter := auth.NewJWT([]byte("test-secret"), nil)
	srv.WithAuth(auth.Chain{minter}, minter, 0)

	instances := &fakeInstances{byGroup: map[string][]cluster.Instance{}, terms: map[string][]cluster.TermRecord{}}
	instances.primary = map[string]cluster.Instance{"g": leakyPrimary()}
	srv.WithInstances(instances)

	if err := reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive}); err != nil {
		t.Fatalf("register node: %v", err)
	}

	if _, err := dir.Pin(context.Background(), "mine", "g"); err != nil {
		t.Fatalf("pin mine: %v", err)
	}

	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, instances, minter
}

// assertPrimaryIsPublicView is the shared oracle: `primary` carries
// EXACTLY instance_id/base_url/control_url/role/status, and no foreign
// namespace id (or the operator-only field names that would carry one)
// appears anywhere in the raw body.
func assertPrimaryIsPublicView(t *testing.T, body []byte) {
	t.Helper()

	var out struct {
		Primary map[string]json.RawMessage `json:"primary"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, body)
	}

	if out.Primary == nil {
		t.Fatalf("response carries no primary at all: %s", body)
	}

	want := map[string]bool{"instance_id": true, "base_url": true, "control_url": true, "role": true, "status": true}
	for k := range out.Primary {
		if !want[k] {
			t.Fatalf("primary carries unexpected key %q (operator-only field leaked): %s", k, body)
		}
	}

	// The primary's key set above already proves marks/sizes/indexes/
	// resources/sizes_total/namespace_count/written_total/maintenance/
	// grpc_addr do not ride inside `primary`; this is the second half of
	// the finding's own test requirement (SR-29): no namespace id other
	// than the one requested may appear ANYWHERE in the body, primary or
	// not — a raw byte search, not a structured field check, because a
	// leak could in principle surface under a different key entirely.
	for _, foreignNamespace := range []string{"other-ns-1", "other-ns-2"} {
		if strings.Contains(string(body), foreignNamespace) {
			t.Fatalf("response body names a namespace the caller never asked about (%q): %s", foreignNamespace, body)
		}
	}
}

// TestRouteAnswer_PrimaryIsPublicView: GET .../cluster/route/{id}, called
// by an ordinary tenant bearer (no scope, no capability — authorizeRead
// asks only that a caller be authenticated, never that it own the
// namespace named), must not hand back the primary's cross-tenant detail.
func TestRouteAnswer_PrimaryIsPublicView(t *testing.T) {
	ts, _, minter := publicViewHarness(t)

	tok, err := minter.Mint(auth.Claims{"sub": "tenant-reader"}, time.Hour)
	if err != nil {
		t.Fatalf("mint reader token: %v", err)
	}

	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/route/mine", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("route: %d, want 200", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	assertPrimaryIsPublicView(t, body)
}

// TestResolveAnswer_PrimaryIsPublicView: POST .../cluster/resolve/{id} is
// the write path's entry, gated by the cluster credential rather than an
// arbitrary tenant bearer (client/client.go's own split: resolve is the
// operator plane's token, route is what a customer credential reaches) —
// but the answer it builds is the SAME routeAnswer, so the same leak
// reached any writer holding nothing more than that credential.
func TestResolveAnswer_PrimaryIsPublicView(t *testing.T) {
	ts, _, _ := publicViewHarness(t)

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/resolve/mine", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resolve: %d, want 200", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	assertPrimaryIsPublicView(t, body)
}

// TestNamespaceCreate_PrimaryIsPublicView: POST /api/v1/cluster/namespaces
// is the tenant write plane (namespaces.go handleNamespaceCreate), reached
// with nothing but a scope-authorized bearer — the ordinary tenant
// credential the whole finding is about. Creating "mine" places it on the
// only registered group, "g", whose primary is the same leaky record.
func TestNamespaceCreate_PrimaryIsPublicView(t *testing.T) {
	ts, _, _ := publicViewHarness(t)

	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", "acme-key",
		`{"namespace":"mine-2","scope":{"dataset":"hello"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create: %d, want 200", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	assertPrimaryIsPublicView(t, body)
}
