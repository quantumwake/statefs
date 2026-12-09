package api_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/pkg/admit"
)

// TestDirectoryRateLimitsPerForwardedIP: with a per-IP limiter, one client
// IP that floods the directory is answered 429 while another IP is served,
// and the version probe is never metered. This is the directory's half of
// per-caller admission, and the throttle the pre-auth brute-force routes
// (SR-28/SR-34) were missing.
func TestDirectoryRateLimitsPerForwardedIP(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "", discard())
	srv.RateLimiter = admit.New(admit.Config{Rate: 0.001, Burst: 3}) // burst 3, refills slowly
	srv.TrustedProxies = mustDirProxies(t)                           // trust the loopback peer so X-Forwarded-For is read
	// These rigs predate the chosen-id rule and name namespaces by
	// hand; the rule itself is pinned by namespacename_test.go.
	srv.ChosenIDs = api.ChosenIDsAny
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	get := func(path, ip string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if ip != "" {
			req.Header.Set("X-Forwarded-For", ip)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		return resp
	}

	// One IP spends its burst on an authenticated route (401 is fine — the
	// limiter runs before the auth check), then is refused 429.
	seen429 := false
	for i := 0; i < 6; i++ {
		resp := get("/api/v1/cluster/nodes", "9.9.9.9")
		if resp.StatusCode == http.StatusTooManyRequests {
			seen429 = true
			if ra := resp.Header.Get("Retry-After"); ra == "" {
				t.Fatal("a 429 carries Retry-After")
			} else if n, err := strconv.Atoi(ra); err != nil || n < 1 {
				t.Fatalf("Retry-After is a whole number of seconds >= 1, got %q", ra)
			}
		}
		resp.Body.Close()
	}
	if !seen429 {
		t.Fatal("a single IP flooding the directory must be refused 429")
	}

	// A different IP has its own bucket.
	if resp := get("/api/v1/cluster/nodes", "8.8.8.8"); resp.StatusCode == http.StatusTooManyRequests {
		resp.Body.Close()
		t.Fatal("a different IP must not be charged for the flooder's requests")
	} else {
		resp.Body.Close()
	}

	// The version probe is never metered, however many times it is called.
	for i := 0; i < 20; i++ {
		resp := get("/api/v1/version", "9.9.9.9")
		if resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			t.Fatal("/api/v1/version must never be rate limited")
		}
		resp.Body.Close()
	}
}

// TestDirectoryNoLimiterNeverRefuses: with no RateLimiter set, the directory
// behaves exactly as before.
func TestDirectoryNoLimiterNeverRefuses(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "", discard())
	// These rigs predate the chosen-id rule and name namespaces by
	// hand; the rule itself is pinned by namespacename_test.go.
	srv.ChosenIDs = api.ChosenIDsAny
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	for i := 0; i < 50; i++ {
		resp, err := ts.Client().Get(ts.URL + "/api/v1/cluster/nodes")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			t.Fatalf("no limiter, request %d must not be 429", i)
		}
		resp.Body.Close()
	}
}

func mustDirProxies(t *testing.T) *admit.TrustedProxies {
	t.Helper()
	tp, err := admit.ParseTrustedProxies([]string{"127.0.0.0/8", "::1/128"})
	if err != nil {
		t.Fatalf("proxies: %v", err)
	}
	return tp
}
