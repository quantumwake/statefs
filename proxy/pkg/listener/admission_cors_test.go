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

// The gate runs before the ticket is looked at: junk tickets from one
// address are refused 429 with Retry-After once the rate is spent, and the
// verifier never sees them; probes are not charged; X-Forwarded-For is
// honoured only from a trusted proxy.
func TestTheAdmissionGateRunsBeforeTheTicketCheck(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{}, upstream.Config{}, src)
	gate, err := NewAdmission(1, []string{"127.0.0.1/32"}) // 1/s, burst = the limiter's default for that rate
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	r.h.Register(mux)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	srv := httptest.NewServer(gate.Wrap(mux))
	defer srv.Close()

	get := func(headers map[string]string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/state/ns/events", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		req.Header.Set(ticket.HeaderTicket, "junk")
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	before := r.h.Stats().RefusedTotal
	var got429 bool
	for i := 0; i < 50 && !got429; i++ {
		resp := get(nil)
		switch resp.StatusCode {
		case http.StatusUnauthorized: // the verifier refused junk: it ran
		case http.StatusTooManyRequests:
			got429 = true
			if resp.Header.Get("Retry-After") == "" {
				t.Fatal("429 without Retry-After")
			}
		default:
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	if !got429 {
		t.Fatal("50 junk requests from one address were all verified; the gate never refused")
	}
	verified := r.h.Stats().RefusedTotal - before
	if verified > 20 || gate.Refused() == 0 {
		t.Fatalf("the verifier ran %d times and the gate refused %d: the gate is not in front", verified, gate.Refused())
	}

	// another client, as told by a trusted proxy, has its own bucket
	if resp := get(map[string]string{"X-Forwarded-For": "203.0.113.9"}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a forwarded client from a trusted proxy: %d, want its own bucket (401 from the verifier)", resp.StatusCode)
	}
	// probes are never charged
	for i := 0; i < 20; i++ {
		resp, _ := http.Get(srv.URL + "/health")
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("health probe %d: %d", i, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

// A gate with no rate passes everything, exactly as the member does.
func TestNoRateMeansNoGate(t *testing.T) {
	gate, _ := NewAdmission(0, nil)
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	srv := httptest.NewServer(gate.Wrap(h))
	defer srv.Close()
	for i := 0; i < 100; i++ {
		resp, _ := http.Get(srv.URL + "/x")
		resp.Body.Close()
		if resp.StatusCode != http.StatusTeapot {
			t.Fatalf("request %d: %d", i, resp.StatusCode)
		}
	}
}

// The allowlist is exact: a listed origin gets the headers and a 204
// preflight; an unlisted one gets no header and a 403 preflight; no Origin
// is left alone; "*" is never reflected and never set; no credentials
// header is ever set.
func TestCORSIsAnExactAllowlistWithoutCredentials(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{}, upstream.Config{}, src)
	mux := http.NewServeMux()
	r.h.Register(mux)
	srv := httptest.NewServer(CORS(ParseCORSOrigins(" https://app.example , *, "), mux))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	do := func(method, origin string, signed bool) *http.Response {
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+"/api/v1/state/ns/events", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if signed {
			_ = ticket.SignRequest(req, r.mint("ns", "alice", time.Minute), nil, time.Now())
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	pre := do(http.MethodOptions, "https://app.example", false)
	pre.Body.Close()
	if pre.StatusCode != http.StatusNoContent || pre.Header.Get("Access-Control-Allow-Origin") != "https://app.example" || pre.Header.Get("Access-Control-Allow-Headers") == "" {
		t.Fatalf("listed preflight: %d %v", pre.StatusCode, pre.Header)
	}
	if pre.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatal("credentials header set; the proxy authenticates by ticket, never by cookie")
	}
	live := do(http.MethodGet, "https://app.example", true)
	defer live.Body.Close()
	if live.StatusCode != http.StatusOK || live.Header.Get("Access-Control-Allow-Origin") != "https://app.example" || live.Header.Get("Vary") != "Origin" {
		t.Fatalf("listed GET: %d %v", live.StatusCode, live.Header)
	}

	bad := do(http.MethodOptions, "https://evil.example", false)
	bad.Body.Close()
	if bad.StatusCode != http.StatusForbidden || bad.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unlisted preflight: %d %v, want 403 and no header", bad.StatusCode, bad.Header)
	}
	badGet := do(http.MethodGet, "https://evil.example", true)
	defer badGet.Body.Close()
	if badGet.StatusCode != http.StatusOK || badGet.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unlisted GET: %d ACAO=%q, want the request served and no header", badGet.StatusCode, badGet.Header.Get("Access-Control-Allow-Origin"))
	}
	star := do(http.MethodOptions, "*", false)
	star.Body.Close()
	if star.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("a literal * was reflected")
	}
	none := do(http.MethodGet, "", true)
	defer none.Body.Close()
	if none.StatusCode != http.StatusOK || none.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("no Origin: %d ACAO=%q, want served and untouched", none.StatusCode, none.Header.Get("Access-Control-Allow-Origin"))
	}
	if got := ParseCORSOrigins("*"); got != nil {
		t.Fatalf("ParseCORSOrigins(\"*\") = %v, want nil: there is no wildcard mode", got)
	}
}
