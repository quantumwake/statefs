package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestAppenderCustomerCredentialReroutesOnServiceUnavailable pins OPS-2:
// a client holding a customer credential (a bearer, no cluster token) whose
// member answers 503 re-routes through the read-only route answer and
// lands on the live member. Before, it re-resolved on the operator plane,
// got 401 there, and retried the dead member five times.
func TestAppenderCustomerCredentialReroutesOnServiceUnavailable(t *testing.T) {
	var deadHits, liveHits, resolveHits, routeHits int32

	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&deadHits, 1)
		w.WriteHeader(http.StatusServiceUnavailable) // leaderless: plain 503
	}))
	defer dead.Close()
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&liveHits, 1)
		_ = json.NewEncoder(w).Encode(types.AppendResult{Namespace: "ns", RowCount: 1})
	}))
	defer live.Close()

	dirMux := http.NewServeMux()
	dirMux.HandleFunc("POST /api/v1/cluster/resolve/ns", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&resolveHits, 1)
		http.Error(w, "cluster token required", http.StatusUnauthorized) // the operator plane
	})
	dirMux.HandleFunc("GET /api/v1/cluster/route/ns", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&routeHits, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "node_id": "g", "base_url": live.URL,
			"primary": map[string]any{"base_url": live.URL}})
	})
	dirMux.HandleFunc("GET /auth/ticket", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "ticket minting not enabled", http.StatusNotFound)
	})
	directory := httptest.NewServer(dirMux)
	defer directory.Close()

	c := New(directory.URL, "", nil)
	c.Bearer = "customer-jwt"
	app := &Appender{c: c, namespace: "ns", url: dead.URL}

	res, err := app.Append(context.Background(), []types.Record{{"a": 1}})
	if err != nil {
		t.Fatalf("append with a customer credential after a member 503: %v (dead=%d live=%d resolve=%d route=%d)",
			err, deadHits, liveHits, resolveHits, routeHits)
	}
	if res.RowCount != 1 || atomic.LoadInt32(&liveHits) != 1 {
		t.Fatalf("live member hits = %d, result = %+v; want the retry to land on the live member once", liveHits, res)
	}
	if atomic.LoadInt32(&deadHits) != 1 {
		t.Fatalf("dead member hits = %d, want 1: the re-route must happen after the first 503", deadHits)
	}
	if atomic.LoadInt32(&resolveHits) != 0 {
		t.Fatalf("operator-plane resolve was called %d times by a customer credential, want 0", resolveHits)
	}
	if app.url != live.URL {
		t.Fatalf("appender url = %s, want the live member %s for the rest of its life", app.url, live.URL)
	}
}
