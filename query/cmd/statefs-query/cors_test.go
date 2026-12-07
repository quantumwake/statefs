package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// corsRig wraps a handler that always answers 200 "ok" in withCORS, so a
// test can tell "the request reached the handler" apart from "CORS
// answered it" (modeled on node/cors_test.go's corsRig).
func corsRig(allowlist []string) http.Handler {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	return withCORS(allowlist, next)
}

func hasAnyAccessControlHeader(h http.Header) bool {
	for header := range h {
		if strings.HasPrefix(header, "Access-Control") {
			return true
		}
	}

	return false
}

// TestQueryCORSListedOrigin — SR-20: a listed origin gets the full set of
// headers on an ordinary request, and its preflight answers 204.
func TestQueryCORSListedOrigin(t *testing.T) {
	handler := corsRig([]string{"https://home.example.com"})

	req := httptest.NewRequest(http.MethodPost, "/query", nil)
	req.Header.Set("Origin", "https://home.example.com")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the request must still reach the handler)", rec.Code)
	}

	h := rec.Header()
	cases := map[string]string{
		"Access-Control-Allow-Origin":  "https://home.example.com",
		"Vary":                         "Origin",
		"Access-Control-Allow-Headers": corsAllowedHeaders,
		"Access-Control-Allow-Methods": corsAllowedMethods,
		"Access-Control-Max-Age":       corsMaxAge,
	}
	for header, want := range cases {
		if got := h.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}

	if rec.Body.String() != "ok" {
		t.Errorf("body = %q, want the handler's own body", rec.Body.String())
	}
}

// TestQueryCORSUnlistedOrigin — an origin not on the list gets no
// Access-Control-* header on an ordinary request, though the request
// still reaches the handler (the query service is bearer-only; it is the
// browser, not the server, that refuses to let the caller read the
// response without a matching header).
func TestQueryCORSUnlistedOrigin(t *testing.T) {
	handler := corsRig([]string{"https://home.example.com"})

	req := httptest.NewRequest(http.MethodPost, "/query", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	if hasAnyAccessControlHeader(rec.Header()) {
		t.Errorf("headers = %v, want no Access-Control-* header for an unlisted origin", rec.Header())
	}
}

// TestQueryCORSEmptyAllowlist — QUERY_CORS_ORIGINS unset (nil allowlist):
// no CORS header of any kind, on any method — today's behaviour for
// same-origin and non-browser callers, unchanged.
func TestQueryCORSEmptyAllowlist(t *testing.T) {
	handler := corsRig(nil)

	req := httptest.NewRequest(http.MethodPost, "/query", nil)
	req.Header.Set("Origin", "https://home.example.com")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	if hasAnyAccessControlHeader(rec.Header()) || rec.Header().Get("Vary") != "" {
		t.Errorf("headers = %v, want none at all with an empty allowlist", rec.Header())
	}
}

// TestQueryCORSPreflight — a listed origin's preflight answers 204 with
// every header; an unlisted origin's preflight is refused outright (403)
// with no Access-Control header, so a browser's preflight fails as a
// preflight rather than appearing to succeed.
func TestQueryCORSPreflight(t *testing.T) {
	handler := corsRig([]string{"https://home.example.com"})

	t.Run("listed origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/query", nil)
		req.Header.Set("Origin", "https://home.example.com")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}

		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://home.example.com" {
			t.Errorf("Access-Control-Allow-Origin = %q, want the listed origin", got)
		}
	})

	t.Run("unlisted origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/query", nil)
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}

		if hasAnyAccessControlHeader(rec.Header()) {
			t.Errorf("headers = %v, want no Access-Control-* header on a refused preflight", rec.Header())
		}
	})

	// No Origin header is no browser, so nothing here is a preflight: the
	// request reaches the handler rather than earning the 403 an origin
	// the browser NAMED would (node/cors.go answers the same way).
	t.Run("no origin header", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/query", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (the handler's own answer)", rec.Code)
		}

		if hasAnyAccessControlHeader(rec.Header()) {
			t.Errorf("headers = %v, want no Access-Control-* header with no Origin", rec.Header())
		}
	})
}

// TestParseCORSOrigins covers the QUERY_CORS_ORIGINS env format: comma
// separated, blanks and surrounding whitespace dropped, "" = nil.
func TestParseCORSOrigins(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"", nil},
		{"https://home.example.com", []string{"https://home.example.com"}},
		{"https://a.example, https://b.example", []string{"https://a.example", "https://b.example"}},
		{"https://a.example,,https://b.example,", []string{"https://a.example", "https://b.example"}},
	}

	for _, c := range cases {
		got := parseCORSOrigins(c.raw)
		if len(got) != len(c.want) {
			t.Fatalf("parseCORSOrigins(%q) = %v, want %v", c.raw, got, c.want)
		}

		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("parseCORSOrigins(%q) = %v, want %v", c.raw, got, c.want)
			}
		}
	}
}
