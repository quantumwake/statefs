package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/admit"
	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// TestGateFairShareReadCeilingByIdentity: the read ceiling is shared fair
// across active identities, keyed by the verified subject. One identity
// flooding is refused 429 once its share is spent, while a second identity
// keeps being served — and a platform identity on the exempt list is never
// charged. The ceiling is split by identity, not a flat per-user cap.
func TestGateFairShareReadCeilingByIdentity(t *testing.T) {
	pub, priv := mustKeypair(t)
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}

	// A tiny ceiling so the share is spent quickly; burst == ceiling.
	adm := admission{
		read:    admit.New(admit.Config{Ceiling: 4}),
		write:   admit.New(admit.Config{Ceiling: 4}),
		ip:      admit.New(admit.Config{}), // off
		proxies: mustProxies(t),
		exempt:  map[string]bool{"platform": true},
		counter: &admissionCounter{},
	}
	gate := newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, adm)
	server := newIndexRouteServerWithGate(t, eng, gate, definitions, "ns1", types.Record{"name": "a"})

	url := server.URL + "/api/v1/index/ns1"
	call := func(user string) int {
		now := time.Now()
		raw, err := ticket.Mint(priv, ticket.Payload{
			User: user, Sub: user, Namespace: "ns1", Tenant: "t",
			Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		if err := ticket.SignRequest(req, raw, nil, now); err != nil {
			t.Fatalf("sign: %v", err)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// user-a floods and is refused once its share is gone.
	got429 := false
	for i := 0; i < 20; i++ {
		if call("user-a") == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("a single identity flooding must be refused 429 by the read ceiling")
	}

	// user-b, arriving now, still gets its own fair share.
	if code := call("user-b"); code != http.StatusOK {
		t.Fatalf("a second identity keeps its share, got %d", code)
	}

	// the platform identity is exempt: never 429 however much it reads.
	for i := 0; i < 30; i++ {
		if code := call("platform"); code != http.StatusOK {
			t.Fatalf("an exempt identity is never rate limited, got %d", code)
		}
	}

	if adm.counter.total() == 0 {
		t.Fatal("the shed counter must record the refusals")
	}
}

// TestGateWriteCeilingIsSeparateFromRead: a write route charges the write
// ceiling, not the read one, so a read storm cannot starve writes. Draining
// the write ceiling does not affect a read.
func TestGateWriteCeilingIsSeparateFromRead(t *testing.T) {
	pub, priv := mustKeypair(t)
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}

	adm := admission{
		read:    admit.New(admit.Config{Ceiling: 1000}), // ample reads
		write:   admit.New(admit.Config{Ceiling: 3}),    // scarce writes
		ip:      admit.New(admit.Config{}),
		proxies: mustProxies(t),
		counter: &admissionCounter{},
	}
	gate := newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, adm)
	server := newIndexRouteServerWithGate(t, eng, gate, definitions, "ns1", types.Record{"name": "a"})

	// The read route is not charged the write ceiling: many reads all pass.
	url := server.URL + "/api/v1/index/ns1"
	for i := 0; i < 20; i++ {
		now := time.Now()
		raw, _ := ticket.Mint(priv, ticket.Payload{
			User: "u", Namespace: "ns1", Tenant: "t",
			Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		_ = ticket.SignRequest(req, raw, nil, now)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		code := resp.StatusCode
		resp.Body.Close()
		if code == http.StatusTooManyRequests {
			t.Fatalf("a read must not be charged the (scarce) write ceiling: refused at %d", i)
		}
	}
}

// TestZeroAdmissionNeverRefuses: the zero admission value (no limiters) serves
// everything, so registering the gate with it changes nothing.
func TestZeroAdmissionNeverRefuses(t *testing.T) {
	pub, priv := mustKeypair(t)
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}
	gate := newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{})
	server := newIndexRouteServerWithGate(t, eng, gate, definitions, "ns1", types.Record{"name": "a"})

	url := server.URL + "/api/v1/index/ns1"
	for i := 0; i < 50; i++ {
		now := time.Now()
		raw, _ := ticket.Mint(priv, ticket.Payload{
			User: "u", Namespace: "ns1", Tenant: "t",
			Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		_ = ticket.SignRequest(req, raw, nil, now)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		code := resp.StatusCode
		resp.Body.Close()
		if code != http.StatusOK {
			t.Fatalf("zero admission serves everything, got %d at %d", code, i)
		}
	}
}

// TestAdmissionIPKeySkipsProbes: liveness/status probes and CORS preflight
// are never metered; a data route with a trusted proxy is keyed by the
// forwarded IP.
func TestAdmissionIPKeySkipsProbes(t *testing.T) {
	adm := admission{proxies: mustProxies(t)}
	for _, path := range []string{"/health", "/readyz", "/status", "/api/v1/version"} {
		req, _ := http.NewRequest(http.MethodGet, "http://m"+path, nil)
		req.RemoteAddr = "10.0.0.1:5000"
		req.Header.Set("X-Forwarded-For", "1.2.3.4")
		if key := adm.ipKey(req); key != "" {
			t.Fatalf("%s must not be metered, got key %q", path, key)
		}
	}

	opt, _ := http.NewRequest(http.MethodOptions, "http://m/api/v1/state/ns", nil)
	opt.RemoteAddr = "10.0.0.1:5000"
	if key := adm.ipKey(opt); key != "" {
		t.Fatalf("CORS preflight must not be metered, got %q", key)
	}

	data, _ := http.NewRequest(http.MethodPost, "http://m/api/v1/state/ns", nil)
	data.RemoteAddr = "10.0.0.1:5000" // a trusted proxy
	data.Header.Set("X-Forwarded-For", "1.2.3.4")
	if key := adm.ipKey(data); key != "1.2.3.4" {
		t.Fatalf("a data route from a trusted proxy is keyed by the forwarded IP, got %q", key)
	}
}

// mustProxies trusts 10.0.0.0/8 for the tests (the fake proxy hop).
func mustProxies(t *testing.T) *admit.TrustedProxies {
	t.Helper()
	tp, err := admit.ParseTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatalf("proxies: %v", err)
	}
	return tp
}

// admissionBodyIsRateLimited is a small guard that the 429 body still carries
// the shared code, exercised through a flooded gate above but asserted here on
// the writer directly for clarity.
func TestWriteTooManyRequestsBody(t *testing.T) {
	rec := &captureWriter{header: http.Header{}}
	admit.WriteTooManyRequests(rec, 3*time.Second)
	if rec.status != http.StatusTooManyRequests {
		t.Fatalf("status %d", rec.status)
	}
	if ra := rec.header.Get("Retry-After"); ra != "3" {
		t.Fatalf("Retry-After %q, want 3", ra)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.body, &body)
	if body["code"] != "rate_limited" {
		t.Fatalf("code %q", body["code"])
	}
	_ = strconv.Itoa
}

type captureWriter struct {
	header http.Header
	status int
	body   []byte
}

func (c *captureWriter) Header() http.Header { return c.header }
func (c *captureWriter) WriteHeader(s int)   { c.status = s }
func (c *captureWriter) Write(b []byte) (int, error) {
	c.body = append(c.body, b...)
	return len(b), nil
}

// TestRefusedReadIsNotMetered: a read the admission ceiling refuses with 429
// (in the gate, before the handler) must NOT count toward the read meter, or
// read_requests_s would report refusals as load.
func TestRefusedReadIsNotMetered(t *testing.T) {
	pub, priv := mustKeypair(t)
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}

	meter := &node.ReadMeter{}
	adm := admission{
		read:    admit.New(admit.Config{Ceiling: 3}), // only ~3 reads before 429
		write:   admit.New(admit.Config{Ceiling: 100}),
		ip:      admit.New(admit.Config{}),
		proxies: mustProxies(t),
		counter: &admissionCounter{},
	}
	gate := newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, adm)
	if err := eng.SetIndexes(context.Background(), "ns1", definitions); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Append(context.Background(), "ns1", []types.Record{{"name": "a"}}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	registerIndexRoutes(mux, eng, gate, 0, meter)
	server := httptest.NewServer(mux)
	defer server.Close()

	served, refused := 0, 0
	for i := 0; i < 15; i++ {
		now := time.Now()
		raw, _ := ticket.Mint(priv, ticket.Payload{
			User: "u", Namespace: "ns1", Tenant: "t",
			Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
		req, _ := http.NewRequest(http.MethodGet, server.URL+"/api/v1/state/ns1/rows", nil)
		_ = ticket.SignRequest(req, raw, nil, now)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		switch resp.StatusCode {
		case http.StatusOK:
			served++
		case http.StatusTooManyRequests:
			refused++
		default:
			t.Fatalf("unexpected %d", resp.StatusCode)
		}
		resp.Body.Close()
	}

	if refused == 0 {
		t.Fatal("the ceiling must refuse some reads for this test to mean anything")
	}

	requests, _ := meter.Totals()
	if requests != int64(served) {
		t.Fatalf("the read meter counted %d requests but only %d were served; a 429'd read must not be metered", requests, served)
	}
}
