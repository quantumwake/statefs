package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
)

// serverWithToken builds a cluster server that requires X-Cluster-Token.
func serverWithToken(t *testing.T, token string) *httptest.Server {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, token, discard())
	srv.AllowPrivateNodes = true
	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// SSRF guard: register must reject non-http(s) schemes, missing host, and
// embedded credentials — the levers for proxying to internal targets / leaking
// the forwarded Authorization header.
func TestRegister_RejectsHostileBaseURL(t *testing.T) {
	h := newHarness(t)
	for _, bad := range []string{
		"file:///etc/passwd",
		"gopher://169.254.169.254/",
		"http://",                      // no host
		"http://user:pass@10.0.0.1:80", // embedded credentials
		"::::not-a-url",
	} {
		resp, _ := h.do(http.MethodPost, "/api/v1/cluster/register",
			api.RegisterRequest{NodeID: "x", BaseURL: bad})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("base_url %q: status %d, want 400", bad, resp.StatusCode)
		}
	}
	// A clean http URL is accepted.
	resp, _ := h.do(http.MethodPost, "/api/v1/cluster/register",
		api.RegisterRequest{NodeID: "ok", BaseURL: "http://node-x:8876"})
	if resp.StatusCode != 200 {
		t.Fatalf("valid base_url rejected: %d", resp.StatusCode)
	}
}

// Registration must require the shared token when one is configured.
func TestRegister_TokenEnforced(t *testing.T) {
	ts := serverWithToken(t, "s3cr3t")
	client := ts.Client()
	body := `{"node_id":"n","base_url":"http://n:8876"}`

	post := func(tok string) int {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/cluster/register",
			strings.NewReader(body))
		if tok != "" {
			req.Header.Set("X-Cluster-Token", tok)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if got := post(""); got != http.StatusUnauthorized {
		t.Fatalf("no token: %d, want 401", got)
	}
	if got := post("wrong"); got != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d, want 401", got)
	}
	if got := post("s3cr3t"); got != 200 {
		t.Fatalf("correct token: %d, want 200", got)
	}
}

// The /route debug endpoint must be read-only: looking up an unknown state must
// 404 and must NOT create a pin (which would let callers grow the directory).
func TestRoute_IsReadOnly(t *testing.T) {
	h := newHarness(t, "n0")
	resp, _ := h.do(http.MethodGet, "/api/v1/cluster/route/ghost", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("route unknown state: %d, want 404", resp.StatusCode)
	}
	if _, ok, _ := h.dir.Lookup(context.Background(), "ghost"); ok {
		t.Fatal("route created a pin for an unwritten state (should be read-only)")
	}
	// After placement, route reports the owner.
	h.resolve("real")
	resp, b := h.do(http.MethodGet, "/api/v1/cluster/route/real", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("route known state: %d", resp.StatusCode)
	}
	if asObj(t, b)["node_id"] != "n0" {
		t.Fatalf("route node_id = %v, want n0", asObj(t, b)["node_id"])
	}
}
