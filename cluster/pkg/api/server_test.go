package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/quantumwake/statefs/pkg/clustercred"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// harness wires a directory server over in-memory ports with registered
// nodes. The directory answers WHERE only — there is no data plane here
// (the proxy was retired; see the resolve/route endpoints).
type harness struct {
	t      *testing.T
	ts     *httptest.Server
	dir    *inmem.Directory
	reg    *inmem.Registry
	client *http.Client
}

func newHarness(t *testing.T, nodeIDs ...string) *harness {
	t.Helper()

	// Build the directory piece by piece, then inject (style: no nesting).
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	placement := cluster.NewConsistentHash(0)                   // birth placement
	router := cluster.NewRouter(dir, reg, placement, discard()) // ns -> node

	srv := api.New(router, reg, dir, "", discard())
	srv.AllowPrivateNodes = true     // test nodes register private addresses
	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())

	h := &harness{t: t, ts: ts, dir: dir, reg: reg, client: ts.Client()}
	for i, id := range nodeIDs {
		if err := reg.Register(context.Background(), cluster.Node{
			ID: id, BaseURL: fmt.Sprintf("http://10.9.9.%d:8876", i+1),
			Status: cluster.NodeActive, LastHeartbeat: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}

	t.Cleanup(ts.Close)
	return h
}

func (h *harness) do(method, path string, body any) (*http.Response, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, rdr)
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, b
}

// resolve is a writer's first-contact call: place (or look up) the
// namespace and learn its owning node.
func (h *harness) resolve(state string) (*http.Response, map[string]any) {
	resp, b := h.do(http.MethodPost, "/api/v1/cluster/resolve/"+state, nil)
	return resp, asObj(h.t, b)
}

// route is the read-only twin: report the owner without ever placing.
func (h *harness) route(state string) (*http.Response, map[string]any) {
	resp, b := h.do(http.MethodGet, "/api/v1/cluster/route/"+state, nil)
	return resp, asObj(h.t, b)
}

func asObj(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode object from %q: %v", string(b), err)
	}
	return m
}

// --- Resolve: placement + stickiness ---

func TestResolve_PlacesAndSticks(t *testing.T) {
	h := newHarness(t, "n0")

	// First sight: resolve places the namespace and answers with the node.
	resp, out := h.resolve("users")
	if resp.StatusCode != 200 || out["node_id"] != "n0" {
		t.Fatalf("resolve = %d %v, want 200 on n0", resp.StatusCode, out)
	}
	if out["base_url"] == nil {
		t.Fatalf("resolve answer missing base_url: %v", out)
	}

	// The pin exists, and resolving again returns the same answer.
	if nid, ok, _ := h.dir.Lookup(context.Background(), "users"); !ok || nid != "n0" {
		t.Fatalf("pin = (%s,%v), want n0", nid, ok)
	}
	if _, out := h.resolve("users"); out["node_id"] != "n0" {
		t.Fatalf("re-resolve moved the namespace: %v", out["node_id"])
	}

	// The read-only twin agrees.
	if _, out := h.route("users"); out["node_id"] != "n0" {
		t.Fatalf("route disagrees with resolve: %v", out["node_id"])
	}
}

// --- Routing: sticky + spread ---

func TestRouting_StickyAndSpread(t *testing.T) {
	h := newHarness(t, "n0", "n1", "n2")
	owners := map[string]string{}
	for i := 0; i < 60; i++ {
		state := fmt.Sprintf("s-%d", i)
		_, out := h.resolve(state)
		owners[state] = out["node_id"].(string)
	}
	used := map[string]bool{}
	for state, owner := range owners {
		// Sticky: a second resolve never moves a placed namespace.
		if _, out := h.resolve(state); out["node_id"] != owner {
			t.Fatalf("state %s not sticky: placed on %s, re-resolved to %v", state, owner, out["node_id"])
		}
		nid, ok, _ := h.dir.Lookup(context.Background(), state)
		if !ok || nid != owner {
			t.Fatalf("directory pin for %s = (%s,%v), want %s", state, nid, ok, owner)
		}
		used[owner] = true
	}
	if len(used) < 2 {
		t.Fatalf("expected states to spread across >1 node, used %d", len(used))
	}
}

// --- Register / heartbeat over HTTP ---

func TestRegisterAndHeartbeatHTTP(t *testing.T) {
	h := newHarness(t) // no pre-registered nodes

	resp, _ := h.do(http.MethodPost, "/api/v1/cluster/register",
		api.RegisterRequest{NodeID: "dyn", BaseURL: "http://10.9.9.7:8876"})
	if resp.StatusCode != 200 {
		t.Fatalf("register status %d", resp.StatusCode)
	}

	resp, _ = h.do(http.MethodPost, "/api/v1/cluster/heartbeat", api.HeartbeatRequest{NodeID: "dyn"})
	if resp.StatusCode != 200 {
		t.Fatalf("heartbeat status %d", resp.StatusCode)
	}

	// The registered node is now a placement candidate.
	_, out := h.resolve("after-register")
	if out["node_id"] != "dyn" {
		t.Fatalf("resolve node_id = %v, want dyn", out["node_id"])
	}
}

func TestHeartbeatUnknownNode404(t *testing.T) {
	h := newHarness(t)
	resp, _ := h.do(http.MethodPost, "/api/v1/cluster/heartbeat", api.HeartbeatRequest{NodeID: "ghost"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404", resp.StatusCode)
	}
}

// --- Quality / error paths ---

func TestQuality_NoNodes503(t *testing.T) {
	h := newHarness(t) // zero nodes
	resp, _ := h.resolve("x")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", resp.StatusCode)
	}
}

func TestQuality_PinnedNodeDownFailsClosed(t *testing.T) {
	h := newHarness(t, "n0")
	h.resolve("s") // pins to n0

	// The owner goes DOWN: resolution fails CLOSED (never re-routes a
	// pinned namespace to a node that lacks its data).
	if err := h.reg.SetStatus(context.Background(), "n0", cluster.NodeDown); err != nil {
		t.Fatalf("set status: %v", err)
	}
	resp, _ := h.resolve("s")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503 (fail closed)", resp.StatusCode)
	}
}

// --- Stats & metrics ---

func TestClusterStats(t *testing.T) {
	h := newHarness(t, "n0", "n1", "n2")
	for i := 0; i < 10; i++ {
		h.resolve(fmt.Sprintf("s%d", i))
	}
	_, b := h.do(http.MethodGet, "/api/v1/cluster/stats", nil)
	st := asObj(t, b)
	if int(st["total_states"].(float64)) != 10 {
		t.Fatalf("total_states = %v, want 10", st["total_states"])
	}
	if int(st["active_nodes"].(float64)) != 3 {
		t.Fatalf("active_nodes = %v, want 3", st["active_nodes"])
	}
	// per-node counts must sum to the total (no state-id enumeration needed).
	perNode, ok := st["states_per_node"].(map[string]any)
	if !ok {
		t.Fatalf("states_per_node missing/wrong type: %v", st["states_per_node"])
	}
	var sum int
	for _, v := range perNode {
		sum += int(v.(float64))
	}
	if sum != 10 {
		t.Fatalf("per-node counts sum = %d, want 10", sum)
	}
}

func TestClusterMetrics(t *testing.T) {
	h := newHarness(t, "n0", "n1")
	for i := 0; i < 5; i++ {
		h.resolve(fmt.Sprintf("m%d", i))
		h.route(fmt.Sprintf("m%d", i))
	}
	_, b := h.do(http.MethodGet, "/api/v1/cluster/metrics", nil)
	m := asObj(t, b)
	if int(m["requests_total"].(float64)) < 10 {
		t.Fatalf("requests_total = %v, want >=10", m["requests_total"])
	}
	byClass := m["by_class"].(map[string]any)
	if int(byClass["route"].(float64)) < 10 {
		t.Fatalf("by_class.route = %v, want >=10 (5 resolves + 5 routes)", byClass["route"])
	}
	lat := m["request_latency_ms"].(map[string]any)
	if int(lat["count"].(float64)) < 10 {
		t.Fatalf("request latency count = %v, want >=10", lat["count"])
	}
	if _, ok := lat["p95"]; !ok {
		t.Fatal("missing p95 latency")
	}
}

// --- Events ---

func TestEvents_RouteFailureIsClusterLevel(t *testing.T) {
	h := newHarness(t) // no nodes → ErrNoNodes
	h.resolve("x")
	_, b := h.do(http.MethodGet, "/api/v1/cluster/events?node=cluster", nil)
	var evs []map[string]any
	_ = json.Unmarshal(b, &evs)
	if len(evs) == 0 {
		t.Fatal("expected a cluster-level route event")
	}
}

// --- Telemetry ---

func TestNodeTelemetry_IngestAndSurface(t *testing.T) {
	h := newHarness(t, "n0")
	// n0 pushes self-reported telemetry.
	resp, _ := h.do(http.MethodPost, "/api/v1/cluster/telemetry", api.TelemetryRequest{
		NodeID:    "n0",
		Telemetry: map[string]any{"mem_alloc_mb": 42, "goroutines": 18, "ingest_appends": 1234},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("telemetry status %d", resp.StatusCode)
	}
	// It must surface under /cluster/metrics per_node[n0].reported.
	_, b := h.do(http.MethodGet, "/api/v1/cluster/metrics", nil)
	m := asObj(t, b)
	pn := m["per_node"].(map[string]any)
	n0 := pn["n0"].(map[string]any)
	rep, ok := n0["reported"].(map[string]any)
	if !ok {
		t.Fatalf("no reported telemetry for n0: %+v", n0)
	}
	if int(rep["ingest_appends"].(float64)) != 1234 {
		t.Fatalf("reported ingest_appends = %v, want 1234", rep["ingest_appends"])
	}
}

func TestHealth(t *testing.T) {
	h := newHarness(t)
	resp, out := h.do(http.MethodGet, "/health", nil)
	if resp.StatusCode != 200 || asObj(t, out)["status"] != "ok" {
		t.Fatalf("health = %d %s", resp.StatusCode, out)
	}
}

// --- Concurrency: placement races ---

// TestConcurrency_SameStateSingleOwner: many writers resolve the same NEW
// namespace at once; every answer must name the SAME node (the pin write is
// idempotent and race-safe) and exactly one pin must exist.
func TestConcurrency_SameStateSingleOwner(t *testing.T) {
	h := newHarness(t, "n0", "n1", "n2")
	const writers = 64

	var wg sync.WaitGroup
	owners := make([]string, writers)
	statuses := make([]int, writers)
	wg.Add(writers)
	for i := 0; i < writers; i++ {
		go func(i int) {
			defer wg.Done()
			resp, out := h.resolve("hot")
			statuses[i] = resp.StatusCode
			if s, ok := out["node_id"].(string); ok {
				owners[i] = s
			}
		}(i)
	}
	wg.Wait()

	first := owners[0]
	for i := range owners {
		if statuses[i] != 200 {
			t.Fatalf("writer %d status %d", i, statuses[i])
		}
		if owners[i] != first {
			t.Fatalf("writer %d got owner %s, want single owner %s", i, owners[i], first)
		}
	}
	if nid, ok, _ := h.dir.Lookup(context.Background(), "hot"); !ok || nid != first {
		t.Fatalf("pin = (%s,%v), want %s", nid, ok, first)
	}
}

// clustercredStatic is the test shorthand for a static cluster credential.
func clustercredStatic(token string) clustercred.Credential { return clustercred.NewStatic(token) }
