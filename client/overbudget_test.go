package client

// overbudget_test.go pins the correction to the append retry loop
// (client.go's Appender.Append, ~line 557): a 503 there is ordinarily
// "leadership in motion" (ask the directory again, briefly later), but the
// member's block-load memory budget refusal (2026-09-18 incident) also
// answers 503, and re-resolving/retrying it would be wasted work that also
// hides the refusal from the caller. wrapIfOverBudget reads the body's
// "code" FIRST, before the leadership-retry branch ever runs.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestAppenderOverBudget503DoesNotRetryOrResolve pins the budget branch:
// exactly ONE request reaches the member and the directory is never asked
// to re-resolve — a re-resolve here would be pointless (the SAME member
// answered) and would delay surfacing a refusal the caller needs to see
// now, not after a leadership-retry's backoff.
func TestAppenderOverBudget503DoesNotRetryOrResolve(t *testing.T) {
	var requests int32

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/state/ns", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "over budget", "code": "over_memory_budget"})
	})
	member := httptest.NewServer(mux)
	defer member.Close()

	var resolveHits int32
	dirMux := http.NewServeMux()
	dirMux.HandleFunc("POST /api/v1/cluster/resolve/ns", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&resolveHits, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "node_id": "g", "base_url": member.URL})
	})
	directory := httptest.NewServer(dirMux)
	defer directory.Close()

	c := New(directory.URL, "", nil)
	app := &Appender{c: c, namespace: "ns", url: member.URL}

	_, err := app.Append(context.Background(), []types.Record{{"a": 1}})
	if !IsOverBudget(err) {
		t.Fatalf("want IsOverBudget, got %v", err)
	}

	if got := atomic.LoadInt32(&requests); got != 1 {
		t.Fatalf("member saw %d requests, want exactly 1 (a budget refusal must never be retried)", got)
	}
	if got := atomic.LoadInt32(&resolveHits); got != 0 {
		t.Fatalf("directory saw %d resolve calls, want 0 (a budget refusal must never re-resolve)", got)
	}

	if d, ok := RetryAfter(err); !ok || d != 2*time.Second {
		t.Fatalf("RetryAfter = %v, %v; want 2s, true", d, ok)
	}
}

// TestAppenderPlainServiceUnavailableStillRetriesAndResolves pins the
// unchanged half of the contract: a 503 with NO "code" (or a different
// one) is still ordinary leadership-in-motion — the client re-resolves and
// retries exactly as it did before this correction.
func TestAppenderPlainServiceUnavailableStillRetriesAndResolves(t *testing.T) {
	var requests int32

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/state/ns", func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&requests, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable) // plain: no code at all
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "row_start": 0, "row_end": 0})
	})
	member := httptest.NewServer(mux)
	defer member.Close()

	var resolveHits int32
	dirMux := http.NewServeMux()
	dirMux.HandleFunc("GET /api/v1/cluster/route/ns", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&resolveHits, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "node_id": "g", "base_url": member.URL})
	})
	directory := httptest.NewServer(dirMux)
	defer directory.Close()

	c := New(directory.URL, "", nil)
	app := &Appender{c: c, namespace: "ns", url: member.URL}

	if _, err := app.Append(context.Background(), []types.Record{{"a": 1}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Fatalf("member saw %d requests, want 2 (one 503, one retry that succeeds)", got)
	}
	if got := atomic.LoadInt32(&resolveHits); got != 1 {
		t.Fatalf("directory saw %d resolve calls, want 1 (plain leadership-in-motion still re-routes)", got)
	}
}
