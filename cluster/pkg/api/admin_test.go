package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
)

// serverNoPrivate builds a cluster server that does NOT allow private/loopback
// node base URLs (production SSRF posture).
func serverNoPrivate(t *testing.T) *httptest.Server {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "", discard())
	srv.AllowPrivateNodes = false
	// These rigs predate the chosen-id rule and name namespaces by
	// hand; the rule itself is pinned by namespacename_test.go.
	srv.ChosenIDs = api.ChosenIDsAny
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func postJSON(t *testing.T, url string, body string) int {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// SSRF: with private nodes disallowed, link-local/private base URLs are rejected.
func TestRegister_BlocksPrivateAndMetadataIPs(t *testing.T) {
	ts := serverNoPrivate(t)
	for _, bad := range []string{
		`{"node_id":"a","base_url":"http://169.254.169.254/"}`, // cloud metadata
		`{"node_id":"b","base_url":"http://10.0.0.5:8876"}`,    // RFC1918
		`{"node_id":"c","base_url":"http://127.0.0.1:8876"}`,   // loopback
	} {
		if got := postJSON(t, ts.URL+"/api/v1/cluster/register", bad); got != http.StatusBadRequest {
			t.Fatalf("base_url %s: status %d, want 400", bad, got)
		}
	}
	// A public literal IP is accepted (no DNS needed in the test).
	if got := postJSON(t, ts.URL+"/api/v1/cluster/register",
		`{"node_id":"pub","base_url":"http://93.184.216.34:8876"}`); got != 200 {
		t.Fatalf("public base_url rejected: %d", got)
	}
}

func TestTelemetry_RejectsUnknownNode(t *testing.T) {
	h := newHarness(t, "n0")
	// unknown node → 404
	resp, _ := h.do(http.MethodPost, "/api/v1/cluster/telemetry",
		api.TelemetryRequest{NodeID: "ghost", Telemetry: map[string]any{"x": 1}})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown-node telemetry: %d, want 404", resp.StatusCode)
	}
	// registered node → 200
	resp, _ = h.do(http.MethodPost, "/api/v1/cluster/telemetry",
		api.TelemetryRequest{NodeID: "n0", Telemetry: map[string]any{"x": 1}})
	if resp.StatusCode != 200 {
		t.Fatalf("registered-node telemetry: %d, want 200", resp.StatusCode)
	}
}

func TestCordon_NoNewPlacementsButServesExisting(t *testing.T) {
	h := newHarness(t, "n0", "n1")
	// pin a state, find its owner, cordon that owner.
	h.resolve("s")
	owner, _, _ := h.dir.Lookup(context.Background(), "s")
	if resp, _ := h.do(http.MethodPost, "/api/v1/cluster/nodes/"+owner+"/cordon", nil); resp.StatusCode != 200 {
		t.Fatalf("cordon: %d", resp.StatusCode)
	}
	// existing pin still resolves (a DRAINING node serves existing states).
	if resp, _ := h.resolve("s"); resp.StatusCode != 200 {
		t.Fatalf("resolve of pinned state on cordoned node: %d, want 200", resp.StatusCode)
	}
	// new states never land on the cordoned node.
	other := "n0"
	if owner == "n0" {
		other = "n1"
	}
	for i := 0; i < 40; i++ {
		st := "new-" + strconv.Itoa(i)
		h.resolve(st)
		got, _, _ := h.dir.Lookup(context.Background(), st)
		if got == owner {
			t.Fatalf("state %s placed on cordoned node %s", st, owner)
		}
		_ = other
	}
}

func TestRepin_MovesState(t *testing.T) {
	h := newHarness(t, "n0", "n1")
	h.resolve("s")
	owner, _, _ := h.dir.Lookup(context.Background(), "s")
	target := "n0"
	if owner == "n0" {
		target = "n1"
	}
	resp, _ := h.do(http.MethodPost, "/api/v1/cluster/state/s/repin", api.RepinRequest{NodeID: target, WithoutData: true})
	if resp.StatusCode != 200 {
		t.Fatalf("repin: %d", resp.StatusCode)
	}
	if got, _, _ := h.dir.Lookup(context.Background(), "s"); got != target {
		t.Fatalf("after repin owner=%s want %s", got, target)
	}
	// repin to an unregistered node is rejected.
	resp, _ = h.do(http.MethodPost, "/api/v1/cluster/state/s/repin", api.RepinRequest{NodeID: "ghost", WithoutData: true})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("repin to unregistered: %d, want 400", resp.StatusCode)
	}
}

func TestEvict_RefusesWithPinsThenForce(t *testing.T) {
	h := newHarness(t, "n0", "n1")
	h.resolve("s")
	owner, _, _ := h.dir.Lookup(context.Background(), "s")
	// refuse: node still owns pins
	if resp, _ := h.do(http.MethodDelete, "/api/v1/cluster/nodes/"+owner, nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("evict with pins: %d, want 409", resp.StatusCode)
	}
	// force
	if resp, _ := h.do(http.MethodDelete, "/api/v1/cluster/nodes/"+owner+"?force=true", nil); resp.StatusCode != 200 {
		t.Fatalf("force evict: %d, want 200", resp.StatusCode)
	}
	if _, ok, _ := h.reg.Get(context.Background(), owner); ok {
		t.Fatalf("node %s still registered after evict", owner)
	}
}

func TestReadyz(t *testing.T) {
	h := newHarness(t, "n0")
	resp, b := h.do(http.MethodGet, "/readyz", nil)
	if resp.StatusCode != 200 || asObj(t, b)["status"] != "ready" {
		t.Fatalf("readyz: %d %s", resp.StatusCode, b)
	}
}

func TestNodeDetail(t *testing.T) {
	h := newHarness(t, "n0")
	h.resolve("s")
	resp, b := h.do(http.MethodGet, "/api/v1/cluster/nodes/n0", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("node detail: %d", resp.StatusCode)
	}
	d := asObj(t, b)
	if d["node"] == nil || d["pinned_states"] == nil {
		t.Fatalf("node detail missing fields: %s", b)
	}
}
