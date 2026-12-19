package listener

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/proxy/pkg/upstream"
)

// I-1 with two applications behind one proxy: a page on application B
// cannot stream tenant A's namespace with a ticket of A, even though B's
// origin is on the allowlist. The member refuses this with 403 (D-A9);
// before, the proxy checked the union only and served it.
func TestAnOriginIsAllowedOnlyForItsOwnTenant(t *testing.T) {
	origins, err := ParseOrigins("https://ops.example", "acme=https://a.example|https://a2.example; globex=https://g.example")
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, Config{Origins: origins}, upstream.Config{}, &fakeSource{})
	mux := http.NewServeMux()
	r.h.Register(mux)
	srv := httptest.NewServer(CORS(origins.Allowlist(), mux))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	get := func(origin string) *http.Response {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/state/ns/events", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		_ = ticket.SignRequest(req, r.mint("ns", "alice", time.Minute), nil, time.Now()) // tenant acme
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}

	// The preflight has no ticket: every listed origin passes it.
	pre, _ := http.NewRequestWithContext(ctx, http.MethodOptions, srv.URL+"/api/v1/state/ns/events", nil)
	pre.Header.Set("Origin", "https://g.example")
	presp, err := http.DefaultTransport.RoundTrip(pre)
	if err != nil {
		t.Fatal(err)
	}
	presp.Body.Close()
	if presp.StatusCode != http.StatusNoContent {
		t.Fatalf("listed preflight: %d, want 204", presp.StatusCode)
	}

	for origin, want := range map[string]int{
		"https://g.example":    http.StatusForbidden, // application B, tenant A's ticket
		"https://evil.example": http.StatusForbidden, // on no list
		"https://a.example":    http.StatusOK,        // tenant A's own application
		"https://a2.example":   http.StatusOK,
		"https://ops.example":  http.StatusOK, // shared with every tenant
		"":                     http.StatusOK, // not a browser call
	} {
		resp := get(origin)
		if resp.StatusCode != want {
			t.Fatalf("origin %q with tenant acme's ticket: %d, want %d", origin, resp.StatusCode, want)
		}
	}
	st := r.h.Stats()
	if st.RefusedOrigin != 2 || st.RefusedTotal != 2 {
		t.Fatalf("refused origin=%d total=%d, want 2 and 2", st.RefusedOrigin, st.RefusedTotal)
	}
	if n := r.src.tails.Load(); n != 1 {
		t.Fatalf("tails = %d, want 1: a refused origin must not open an upstream", n)
	}
}

func TestParseOrigins(t *testing.T) {
	o, err := ParseOrigins("https://ops.example, *", " acme = https://a.example | * ;; globex=https://g.example;acme=https://a2.example")
	if err != nil {
		t.Fatal(err)
	}
	if o.Shared() != 1 {
		t.Fatalf("shared = %d, want 1 (the * is dropped)", o.Shared())
	}
	if got := o.Allowlist(); len(got) != 4 {
		t.Fatalf("allowlist = %v, want ops, a, a2 and g once each", got)
	}
	if !o.AllowedForTenant("acme", "https://a2.example") || o.AllowedForTenant("globex", "https://a.example") {
		t.Fatal("a repeated tenant must add to its own list only")
	}
	if o.AllowedForTenant("initech", "https://g.example") || !o.AllowedForTenant("initech", "https://ops.example") {
		t.Fatal("a tenant on no list gets the shared origins only, never the union")
	}
	if !(Origins{}).AllowedForTenant("acme", "https://any.example") {
		t.Fatal("no policy refuses no origin")
	}
	for _, bad := range []string{"acme", "=https://a.example", "acme=a.example", "acme=https://a.example/path"} {
		if _, err := ParseOrigins("", bad); err == nil {
			t.Fatalf("ParseOrigins(%q) took a malformed entry", bad)
		}
	}
}
