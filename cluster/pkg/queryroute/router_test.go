package queryroute

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStaticDeployer: explicit map wins; pattern is the fallback.
func TestStaticDeployer(t *testing.T) {
	d := Static{URLs: map[string]string{"acme": "http://explicit:9"}, Pattern: "http://q-%s:8091"}
	if u, _ := d.EnsureTenant(context.Background(), "acme"); u != "http://explicit:9" {
		t.Fatalf("explicit = %q", u)
	}

	if u, _ := d.EnsureTenant(context.Background(), "Other Co"); u != "http://q-other-co:8091" {
		t.Fatalf("pattern = %q", u)
	}
}

// TestResolverReturnsTenantURL: resolve returns the tenant's URL (from
// the deployer); a missing tenant claim is refused.
func TestResolverReturnsTenantURL(t *testing.T) {
	rt := &Resolver{
		Deployer: Static{Pattern: "http://q-%s:8091"},
		TenantOf: func(r *http.Request) string { return r.Header.Get("X-Tenant") },
	}

	req := httptest.NewRequest("GET", "/api/v1/query/endpoint", nil)
	req.Header.Set("X-Tenant", "acme")
	rec := httptest.NewRecorder()
	rt.Handle(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "http://q-acme:8091") {
		t.Fatalf("resolve code=%d body=%s", rec.Code, rec.Body)
	}

	rec2 := httptest.NewRecorder()
	rt.Handle(rec2, httptest.NewRequest("GET", "/api/v1/query/endpoint", nil))
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("no-tenant code = %d, want 403", rec2.Code)
	}
}

// A pattern without a %s verb is the SHARED-service deployment: every
// tenant resolves to the same URL, verbatim (Sprintf would have appended
// %!(EXTRA...) garbage).
func TestStatic_VerblessPatternIsShared(t *testing.T) {
	s := Static{Pattern: "https://query.example.com"}
	u, err := s.EnsureTenant(context.Background(), "acme")
	if err != nil || u != "https://query.example.com" {
		t.Fatalf("got %q, %v", u, err)
	}
}
