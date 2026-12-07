package node

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// corsRig builds a minimal Node carrying only the CORS allowlist (the
// middleware and SetCORSOrigins/CORSOrigins touch nothing else on Node),
// wrapped around a next handler that always answers 200 "ok" — enough to
// tell "the request reached the handler" apart from "CORS answered it".
func corsRig(origins []string) (*Node, http.Handler) {
	n := &Node{}
	n.SetCORSOrigins(origins, nil)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	return n, CORS(n)(next)
}

// TestMemberCORSPreflight is RFC-0019 §15.11's named oracle: an allowed
// origin's preflight gets 204 with every §15.5 header; a foreign origin's
// preflight gets 403 with no Access-Control header at all; an empty list
// answers neither — no header, and the request reaches the handler
// exactly as it would with no Origin header at all; and a POST from an
// allowed origin still reaches the handler (a ticket, if one is missing,
// is refused downstream, never by CORS).
func TestMemberCORSPreflight(t *testing.T) {
	_, handler := corsRig([]string{"https://app.example.com"})

	t.Run("allowed origin preflight", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api/v1/state/orders", nil)
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Set("Access-Control-Request-Method", "POST")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}

		h := rec.Header()
		cases := map[string]string{
			"Access-Control-Allow-Origin":   "https://app.example.com",
			"Vary":                          "Origin",
			"Access-Control-Allow-Methods":  corsAllowedMethods,
			"Access-Control-Allow-Headers":  corsAllowedHeaders,
			"Access-Control-Expose-Headers": corsExposedHeaders,
			"Access-Control-Max-Age":        corsMaxAge,
		}
		for header, want := range cases {
			if got := h.Get(header); got != want {
				t.Errorf("%s = %q, want %q", header, got, want)
			}
		}

		if h.Get("Access-Control-Allow-Credentials") != "" {
			t.Errorf("Access-Control-Allow-Credentials set, want absent (§15.12 Q11)")
		}

		if rec.Body.Len() != 0 {
			t.Errorf("preflight body = %q, want empty", rec.Body.String())
		}
	})

	t.Run("foreign origin preflight refused as a preflight", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api/v1/state/orders", nil)
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}

		for header := range rec.Header() {
			if len(header) >= len("Access-Control") && header[:len("Access-Control")] == "Access-Control" {
				t.Errorf("foreign preflight carries %s, want no Access-Control-* header at all", header)
			}
		}
	})

	t.Run("allowed origin POST still reaches the handler", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/state/orders", nil)
		req.Header.Set("Origin", "https://app.example.com")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("allowed POST = %d %q, want 200 ok (the ticket verifier, not CORS, gates the rest)", rec.Code, rec.Body.String())
		}

		if rec.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" {
			t.Errorf("ordinary response missing Access-Control-Allow-Origin")
		}
	})

	t.Run("foreign origin GET still reaches the handler, unlabeled", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/state/orders", nil)
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("foreign GET = %d, want 200 (CORS refuses the browser's READ of the response, not the request)", rec.Code)
		}

		if rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("foreign origin got Access-Control-Allow-Origin, want none")
		}
	})
}

// TestMemberCORSEmptyAllowlistProducesNoHeader is I-10's other half: with
// nothing pulled (or no directory at all), every response — including an
// OPTIONS — carries no Access-Control-* header, which is today's
// behavior exactly, and the request still reaches the handler rather
// than being answered as a refused preflight.
func TestMemberCORSEmptyAllowlistProducesNoHeader(t *testing.T) {
	_, handler := corsRig(nil)

	for _, method := range []string{http.MethodOptions, http.MethodGet, http.MethodPost} {
		req := httptest.NewRequest(method, "/api/v1/state/orders", nil)
		req.Header.Set("Origin", "https://app.example.com")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s with an empty allowlist set Access-Control-Allow-Origin", method)
		}

		if rec.Code != http.StatusOK {
			t.Errorf("%s with an empty allowlist = %d, want 200 (falls through to the handler untouched)", method, rec.Code)
		}
	}
}

// TestMemberCORSNeverReflectsBlindly pins I-10's core rule directly: the
// member matches an origin EXACTLY and reflects nothing else — a literal
// "*" that reached the list would be matched as the string "*", never as
// "any origin", so no allowlist the member can hold turns it into an open
// data plane. (The operator's own "*" dev knob is filtered out of the
// union before the pull; the directory's console CORS is unaffected.)
func TestMemberCORSNeverReflectsBlindly(t *testing.T) {
	if originAllowed([]string{"*"}, "https://anything.example") {
		t.Fatalf("a wildcard entry admitted an arbitrary origin; the member must never reflect blindly")
	}

	if originAllowed([]string{"https://app.example.com"}, "https://not-app.example.com") {
		t.Fatalf("a concrete allowlist admitted an origin it does not name")
	}

	if !originAllowed([]string{"https://app.example.com"}, "https://app.example.com") {
		t.Fatalf("a concrete allowlist refused the origin it names")
	}

	// A wildcard entry never reaches the middleware as "allow anything"
	// either: the whole response carries no Access-Control header.
	_, handler := corsRig([]string{"*"})
	req := httptest.NewRequest(http.MethodOptions, "/api/v1/state/orders", nil)
	req.Header.Set("Origin", "https://anything.example")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("wildcard preflight = %d %q, want 403 with no allow-origin",
			rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}
}

// TestMemberCORSAlwaysVariesOnOrigin: the answer depends on the Origin
// header whichever way it goes, so Vary: Origin rides EVERY response —
// allowed, refused, no Origin at all, and with no allowlist pulled.
// Without it a shared cache could hand one origin's answer to another.
func TestMemberCORSAlwaysVariesOnOrigin(t *testing.T) {
	for _, rig := range []struct {
		name    string
		origins []string
	}{{"with an allowlist", []string{"https://app.example.com"}}, {"with none pulled", nil}} {
		_, handler := corsRig(rig.origins)
		for _, origin := range []string{"", "https://app.example.com", "https://evil.example"} {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/state/orders", nil)
			if origin != "" {
				req.Header.Set("Origin", origin)
			}

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Header().Get("Vary") != "Origin" {
				t.Errorf("%s, origin %q: Vary = %q, want Origin", rig.name, origin, rec.Header().Get("Vary"))
			}
		}
	}
}

// TestSetCORSOriginsIsApplySettingsOnlyWriter is D-A9's shape check on
// Node itself: CORSOrigins answers exactly what SetCORSOrigins last
// stored, following SetCordon/Cordoned's own read-your-last-write shape.
func TestSetCORSOriginsIsApplySettingsOnlyWriter(t *testing.T) {
	n := &Node{}
	if got := n.CORSOrigins(); len(got) != 0 {
		t.Fatalf("zero-value CORSOrigins = %v, want empty", got)
	}

	n.SetCORSOrigins([]string{"https://a.example", "https://b.example"}, nil)
	got := n.CORSOrigins()
	if len(got) != 2 || got[0] != "https://a.example" || got[1] != "https://b.example" {
		t.Fatalf("CORSOrigins after SetCORSOrigins = %v", got)
	}

	n.SetCORSOrigins(nil, nil)
	if got := n.CORSOrigins(); len(got) != 0 {
		t.Fatalf("CORSOrigins after clearing = %v, want empty", got)
	}
}

// TestCORSOriginAllowedForTenantAppliesTheTighterCheck is D-A9's amended
// per-request rule (RFC-0019 §15.5, 2026-09-13): an origin absent from
// the union is refused for every tenant; a tenant an application
// created narrows further to THAT application's own list (application
// B's origin is refused for a ticket naming a tenant application A
// created, even though B is on the cluster-wide union); the operator's
// own origin (already folded into every per-tenant list by the settings
// pull) passes for every tenant, including ones no application created
// at all (absent from originsByTenant, which falls back to the union).
func TestCORSOriginAllowedForTenantAppliesTheTighterCheck(t *testing.T) {
	n := &Node{}
	n.SetCORSOrigins(
		[]string{"https://a.example", "https://b.example", "https://console.example.com"},
		map[string][]string{
			"tenant-a": {"https://a.example", "https://console.example.com"},
			"tenant-b": {"https://b.example", "https://console.example.com"},
		},
	)

	cases := []struct {
		name, tenant, origin string
		want                 bool
	}{
		{"no origin header always passes", "tenant-a", "", true},
		{"an origin absent from the union is refused everywhere", "tenant-a", "https://evil.example", false},
		{"application A's own origin passes for its own tenant", "tenant-a", "https://a.example", true},
		{"application B's origin is refused for A's tenant", "tenant-a", "https://b.example", false},
		{"application A's origin is refused for B's tenant", "tenant-b", "https://a.example", false},
		{"the operator's console origin passes for every tenant", "tenant-a", "https://console.example.com", true},
		{"the operator's console origin passes for every tenant (b)", "tenant-b", "https://console.example.com", true},
		{"a tenant no application created falls back to the union", "operator-tenant", "https://a.example", true},
		{"the union fallback still refuses an unlisted origin", "operator-tenant", "https://evil.example", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := n.CORSOriginAllowedForTenant(tc.tenant, tc.origin); got != tc.want {
				t.Errorf("CORSOriginAllowedForTenant(%q, %q) = %v, want %v", tc.tenant, tc.origin, got, tc.want)
			}
		})
	}
}

// TestCORSOriginAllowedForTenantEmptyUnionPassesEverything mirrors the
// preflight's own empty-allowlist rule: with nothing pulled, the tighter
// check never refuses a request either — CORS is simply off.
func TestCORSOriginAllowedForTenantEmptyUnionPassesEverything(t *testing.T) {
	n := &Node{}
	if !n.CORSOriginAllowedForTenant("any-tenant", "https://anything.example") {
		t.Fatal("an empty union refused a request; want CORS off entirely")
	}
}
