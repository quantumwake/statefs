package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestCreateNamespaceWithAndHead(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/cluster/namespaces", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["display_name"] == "taken" {
			http.Error(w, `{"error":"display_name: exists"}`, http.StatusConflict)
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"namespace": "ns-1", "display_name": body["display_name"], "scope": body["scope"], "node_id": "g",
		})
	})
	mux.HandleFunc("GET /api/v1/cluster/namespaces", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"namespaces": []map[string]any{
			{"namespace": "ns-1", "display_name": "conv one", "scope": map[string]any{"kind": "conversation"}},
		}})
	})
	mux.HandleFunc("GET /api/v1/state/ns-1", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"records": []any{}, "total_rows": 42})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New(srv.URL, "", nil)
	ctx := context.Background()
	made, err := c.CreateNamespaceWith(ctx, CreateNamespaceOpts{DisplayName: "conv one", Scope: map[string]any{"kind": "conversation"}})
	if err != nil || made.Namespace != "ns-1" || made.DisplayName != "conv one" {
		t.Fatalf("create: %+v %v", made, err)
	}

	if _, err := c.CreateNamespaceWith(ctx, CreateNamespaceOpts{DisplayName: "taken"}); !IsConflict(err) {
		t.Fatalf("want conflict, got %v", err)
	}

	found, err := c.FindNamespacesByName(ctx, "conv", 10)
	if err != nil || len(found) != 1 || found[0].DisplayName != "conv one" {
		t.Fatalf("find by name: %+v %v", found, err)
	}

	head, err := c.Head(ctx, srv.URL, "ns-1")
	if err != nil || head != 42 {
		t.Fatalf("head: %d %v", head, err)
	}
}

// TestIsTooLargeOverBudgetNotServable pins the three member-refusal
// helpers (2026-09-18 incident) against the exact status codes
// node/cmd/statefs-member/state_routes.go answers with, both with the
// member's own JSON body (carrying "code") and — for 413 — a bare status
// with no body at all, standing in for an in-front proxy's own answer
// (nginx's 413 is an HTML page, not JSON; see IsTooLarge's doc comment).
func TestIsTooLargeOverBudgetNotServable(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/state/too-large", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge) // no body: an in-front proxy's own answer
	})
	mux.HandleFunc("GET /api/v1/state/over-budget", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "over budget", "code": "over_memory_budget"})
	})
	mux.HandleFunc("GET /api/v1/state/not-servable", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInsufficientStorage)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "block too big", "code": "block_exceeds_budget"})
	})
	mux.HandleFunc("GET /api/v1/state/ok", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"records": []any{}, "total_rows": 0})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New(srv.URL, "", nil)
	ctx := context.Background()

	if _, err := c.Head(ctx, srv.URL, "too-large"); !IsTooLarge(err) {
		t.Fatalf("too-large: want IsTooLarge, got %v", err)
	}
	if _, err := c.Head(ctx, srv.URL, "over-budget"); !IsOverBudget(err) {
		t.Fatalf("over-budget: want IsOverBudget, got %v", err)
	}
	if _, err := c.Head(ctx, srv.URL, "not-servable"); !IsNotServable(err) {
		t.Fatalf("not-servable: want IsNotServable, got %v", err)
	}

	// The three helpers do not cross-match each other, and a clean
	// response trips none of them.
	_, overBudgetErr := c.Head(ctx, srv.URL, "over-budget")
	if IsTooLarge(overBudgetErr) || IsNotServable(overBudgetErr) {
		t.Fatalf("over-budget error also matched a different helper: %v", overBudgetErr)
	}
	if _, err := c.Head(ctx, srv.URL, "ok"); err != nil || IsTooLarge(err) || IsOverBudget(err) || IsNotServable(err) {
		t.Fatalf("ok response tripped a refusal helper: err=%v", err)
	}
}

// TestOwnershipReads — the owner filter on find-by-name and the grant list
// filters reach the wire as query parameters.
func TestOwnershipReads(t *testing.T) {
	var seen []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/cluster/namespaces", func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RawQuery)
		_ = json.NewEncoder(w).Encode(map[string]any{"namespaces": []map[string]any{{"namespace": "ns-1", "display_name": "mine", "owner_membership_id": "m-1"}}})
	})
	mux.HandleFunc("GET /api/v1/tenant/grants", func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RawQuery)
		_ = json.NewEncoder(w).Encode(map[string]any{"grants": []map[string]any{{"username": "bob", "namespace": "ns-1", "access": "read"}}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New(srv.URL, "", nil)
	ctx := context.Background()
	owned, err := c.FindNamespacesByOwner(ctx, "m-1", "mi", 25, 50)
	if err != nil || len(owned) != 1 || owned[0].DisplayName != "mine" {
		t.Fatalf("by owner: %+v %v", owned, err)
	}

	if _, err := c.ListGrantsWhere(ctx, "ns-1", "bob"); err != nil {
		t.Fatal(err)
	}

	if _, err := c.ListGrants(ctx); err != nil {
		t.Fatal(err)
	}

	want := []string{"limit=25&offset=50&q=mi&owner=m-1", "namespace=ns-1&username=bob", ""}
	for i, q := range want {
		if seen[i] != q {
			t.Fatalf("request %d query %q, want %q", i, seen[i], q)
		}
	}
}

// TestHeadAsksForNoRows — Head must ask the member for zero rows
// (offset=0&limit=0), never a one-row read: a one-row read makes the
// member's engine decode a whole sealed block to answer it, which OOM-killed
// a member on 2026-09-18 (see the Head doc comment in named.go).
func TestHeadAsksForNoRows(t *testing.T) {
	var seenQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/state/ns-1", func(w http.ResponseWriter, r *http.Request) {
		seenQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{"records": []any{}, "total_rows": 117})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New(srv.URL, "", nil)
	head, err := c.Head(context.Background(), srv.URL, "ns-1")
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if head != 117 {
		t.Fatalf("head = %d, want 117", head)
	}

	got, err := url.ParseQuery(seenQuery)
	if err != nil {
		t.Fatalf("parse query %q: %v", seenQuery, err)
	}
	if v := got.Get("offset"); v != "0" {
		t.Fatalf("offset = %q, want %q", v, "0")
	}
	if v := got.Get("limit"); v != "0" {
		t.Fatalf("limit = %q, want %q (a non-zero limit makes the member decode a whole block)", v, "0")
	}
}
