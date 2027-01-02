package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// refreshDirectory mints a fresh acting token on every /auth/token call and
// answers the route lookup with 401 the FIRST time it sees each token, the
// way a directory answers a token that lapsed between the client's own
// expiry check and the request. It counts exchanges and route calls so the
// test can tell a refresh-and-retry from a plain second failure.
func refreshDirectory(t *testing.T, exchanges, routes *atomic.Int32) *httptest.Server {
	t.Helper()

	var refusedOnce atomic.Bool
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/auth/token":
			n := exchanges.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "acting-" + string(rune('0'+n)),
				"expires_in": int((15 * time.Minute).Seconds()),
			})

		case strings.HasPrefix(r.URL.Path, "/api/v1/cluster/route/"):
			routes.Add(1)
			if !refusedOnce.Swap(true) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"authentication required"}`))
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"namespace": strings.TrimPrefix(r.URL.Path, "/api/v1/cluster/route/"),
				"node_id":   "g1",
				"base_url":  "http://member",
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// demoteDirectory exchanges an administrator token, then a member token.
// The first route call with the administrator token answers 401
// token_out_of_date. The retry and every later call use the member token.
func demoteDirectory(t *testing.T, exchanges *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/auth/token":
			n := exchanges.Add(1)
			token, admin := "member-tok", false
			if n == 1 {
				token, admin = "admin-tok", true
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      token,
				"expires_in": int((15 * time.Minute).Seconds()),
				"claims":     map[string]any{"is_admin": admin},
			})

		case strings.HasPrefix(r.URL.Path, "/api/v1/cluster/route/"):
			if r.Header.Get("Authorization") != "Bearer member-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":"token_out_of_date","error":"this token is out of date"}`))
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"namespace": strings.TrimPrefix(r.URL.Path, "/api/v1/cluster/route/"),
				"node_id":   "g1",
				"base_url":  "http://member",
			})

		case r.URL.Path == "/api/v1/tenant/grants":
			if r.Header.Get("Authorization") != "Bearer member-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":"token_out_of_date","error":"this token is out of date"}`))
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"grants": []map[string]any{{"username": "bob", "namespace": "orders", "access": "own"}},
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// TestRouteExchangesOnceWhenTheTokenIsOutOfDate: a 401 token_out_of_date
// makes the client exchange once and continue with the member token.
// The next call shows that right and does not exchange again.
func TestRouteExchangesOnceWhenTheTokenIsOutOfDate(t *testing.T) {
	var exchanges atomic.Int32
	dir := demoteDirectory(t, &exchanges)
	defer dir.Close()

	c := New(dir.URL, "", nil)
	c.Credentials = Credentials{APIKey: "durable-key"}

	target, err := c.Route(context.Background(), "orders")
	if err != nil {
		t.Fatalf("route after token_out_of_date = %v", err)
	}

	if target.BaseURL != "http://member" {
		t.Fatalf("target = %+v", target)
	}

	grants, err := c.ListGrants(context.Background())
	if err != nil {
		t.Fatalf("grants with the member token = %v", err)
	}

	if len(grants) != 1 || grants[0].Username != "bob" || grants[0].Access != "own" {
		t.Fatalf("grants = %+v, want bob own on the member token", grants)
	}

	if got := exchanges.Load(); got != 2 {
		t.Fatalf("token exchanges = %d, want 2 (the administrator token and the member token)", got)
	}
}

// TestRouteRefreshesOnceOn401: the directory JSON calls get the same single
// refresh-and-retry the append, ticket and index paths already have. Before
// this, a route lookup failed hard on a token the other paths would simply
// have refreshed — `parley wait` ending on "HTTP 401: authentication
// required" from the route lookup, 2026-09-15.
func TestRouteRefreshesOnceOn401(t *testing.T) {
	var exchanges, routes atomic.Int32
	dir := refreshDirectory(t, &exchanges, &routes)
	defer dir.Close()

	c := New(dir.URL, "", nil)
	c.Credentials = Credentials{APIKey: "durable-key"}

	target, err := c.Route(context.Background(), "ns-refresh")
	if err != nil {
		t.Fatalf("route after one 401 = %v, want the refresh-and-retry to succeed", err)
	}

	if target.BaseURL != "http://member" {
		t.Fatalf("target = %+v", target)
	}

	if got := routes.Load(); got != 2 {
		t.Fatalf("route calls = %d, want 2 (the refused one and the retry)", got)
	}

	if got := exchanges.Load(); got != 2 {
		t.Fatalf("token exchanges = %d, want 2 (the retry must use a FRESH token, not resend the refused one)", got)
	}
}

// TestRouteDoesNotRetryAStaticBearer: a caller-supplied static Bearer has
// nothing to refresh with, so a 401 on it is answered as it stands — a retry
// would only resend the same dead token and double the failing call.
func TestRouteDoesNotRetryAStaticBearer(t *testing.T) {
	var exchanges, routes atomic.Int32
	dir := refreshDirectory(t, &exchanges, &routes)
	defer dir.Close()

	c := New(dir.URL, "", nil)
	c.Bearer = "static-token"

	if _, err := c.Route(context.Background(), "ns-static"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("route with a static bearer = %v, want the 401 surfaced", err)
	}

	if got := routes.Load(); got != 1 {
		t.Fatalf("route calls = %d, want exactly 1 (no retry with an unrefreshable token)", got)
	}
}

// TestDoJSONRetryResendsTheWholeBody: a retried POST must send its body
// again in full, not the empty remainder of a reader the first attempt
// consumed. Retrying a POST is safe because a 401 is refused at
// authentication, before any handler runs.
func TestDoJSONRetryResendsTheWholeBody(t *testing.T) {
	var exchanges atomic.Int32
	var calls atomic.Int32
	var lastBody atomic.Value

	dir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/auth/token" {
			n := exchanges.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "acting-" + string(rune('0'+n)), "expires_in": 900})
			return
		}

		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastBody.Store(body)
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer dir.Close()

	c := New(dir.URL, "", nil)
	c.Credentials = Credentials{APIKey: "durable-key"}

	var out map[string]any
	if err := c.doJSON(context.Background(), http.MethodPost, "/api/v1/tenant/grants", map[string]any{"username": "u", "namespace": "n", "access": "read"}, &out); err != nil {
		t.Fatalf("doJSON after one 401 = %v", err)
	}

	body, _ := lastBody.Load().(map[string]any)
	if body["username"] != "u" || body["access"] != "read" {
		t.Fatalf("the retried request's body = %v, want the whole original body", body)
	}
}

// TestActingTokenExpiryIsWallClock: the cached acting-token expiry must
// carry no monotonic clock reading, so expiry is judged on wall time — the
// time the directory judges it on. On macOS the monotonic clock stands
// still while the machine sleeps; with it kept, a laptop that slept past a
// token's lifetime woke believing the token was still live and was refused
// (2026-09-15, a DarkWake at 17:18:07Z, then three parley waits failing).
//
// A Time's String() includes "m=" exactly when it carries a monotonic
// reading, which makes the property directly observable without having to
// suspend the machine.
func TestActingTokenExpiryIsWallClock(t *testing.T) {
	var exchanges, routes atomic.Int32
	dir := refreshDirectory(t, &exchanges, &routes)
	defer dir.Close()

	c := New(dir.URL, "", nil)
	c.Credentials = Credentials{APIKey: "durable-key"}

	if _, err := c.bearer(context.Background()); err != nil {
		t.Fatalf("bearer: %v", err)
	}

	c.acting.mu.Lock()
	exp := c.acting.exp
	c.acting.mu.Unlock()

	if strings.Contains(exp.String(), "m=") {
		t.Fatalf("cached acting-token expiry %q carries a monotonic reading; a sleep would hide the token's expiry", exp.String())
	}
}

// TestIsUnauthenticatedSplitsCredentialFromAccess: a 401 (the credential was
// refused) is told apart from a 403 or 423 (access was refused), for every
// wording the client produces for a 401 — the directory JSON calls, the
// append path — while IsRefused keeps answering yes to all three.
func TestIsUnauthenticatedSplitsCredentialFromAccess(t *testing.T) {
	for _, tc := range []struct {
		err             error
		unauthenticated bool
	}{
		{errors.New(`https://directory/api/v1/cluster/route/ns answered HTTP 401: {"error":"authentication required"}`), true},
		{errors.New(`POST /api/v1/tenant/grants: HTTP 401: token expired`), true},
		{errors.New(`append ns: HTTP 401: ticket refused`), true},
		{errors.New(`https://directory/api/v1/cluster/route/ns answered HTTP 403: {"error":"no grant"}`), false},
		{errors.New(`append ns: HTTP 423: cordoned`), false},
		{nil, false},
	} {
		if got := IsUnauthenticated(tc.err); got != tc.unauthenticated {
			t.Fatalf("IsUnauthenticated(%v) = %v, want %v", tc.err, got, tc.unauthenticated)
		}

		if tc.err != nil && !IsRefused(tc.err) {
			t.Fatalf("IsRefused(%v) = false, want true for every 401/403/423", tc.err)
		}
	}
}
