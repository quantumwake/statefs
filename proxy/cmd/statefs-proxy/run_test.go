package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/proxy/pkg/listener"
	"github.com/quantumwake/statefs/proxy/pkg/member"
	"github.com/quantumwake/statefs/proxy/pkg/upstream"
)

// fleet is a directory and one member, faked, around one ticket key: the
// directory serves the verify key and the route; the member serves a tail
// that ships one row and then holds the stream open. Both check the
// ticket and record the via header of every request they verify.
type fleet struct {
	t         *testing.T
	pub       ed25519.PublicKey
	priv      ed25519.PrivateKey
	verifier  *ticket.Verifier
	directory *httptest.Server
	member    *httptest.Server

	mu     sync.Mutex
	routes int      // route requests the directory answered
	via    []string // "who path via" per verified request
	// control, when set, is the in-cluster URL the route names beside the
	// external one; the external one is then unreachable.
	control bool
}

func newFleet(t *testing.T) *fleet {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &fleet{t: t, pub: pub, priv: priv, verifier: ticket.NewVerifier(pub, 30*time.Second)}

	m := http.NewServeMux()
	m.HandleFunc("GET /api/v1/state/{ns}/events", func(w http.ResponseWriter, r *http.Request) {
		if !f.check(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "event: rows\nid: 1\ndata: {\"offset\":0,\"records\":[{\"i\":0}]}\n\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	f.member = httptest.NewServer(m)
	t.Cleanup(f.member.Close)

	d := http.NewServeMux()
	d.HandleFunc("GET /auth/ticket/pubkey", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"alg":"ed25519","public_key":%q}`, base64.StdEncoding.EncodeToString(pub))
	})
	d.HandleFunc("GET /api/v1/cluster/route/{ns}", func(w http.ResponseWriter, r *http.Request) {
		if !f.check(w, r) {
			return
		}
		f.mu.Lock()
		f.routes++
		control := f.control
		f.mu.Unlock()
		primary := map[string]string{"base_url": f.member.URL}
		if control {
			primary = map[string]string{"base_url": "http://unreachable.example.test", "control_url": f.member.URL}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": r.PathValue("ns"), "node_id": "g1", "base_url": primary["base_url"], "primary": primary})
	})
	f.directory = httptest.NewServer(d)
	t.Cleanup(f.directory.Close)
	return f
}

// check verifies the request's ticket for the namespace in its path, as a
// member and the directory do, and records the via header.
func (f *fleet) check(w http.ResponseWriter, r *http.Request) bool {
	tk, err := f.verifier.VerifyRequest(r, r.PathValue("ns"), ticket.VerbRead, nil, time.Now())
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	f.mu.Lock()
	f.via = append(f.via, tk.User+" "+r.URL.Path+" "+r.Header.Get(member.ViaHeader))
	f.mu.Unlock()
	return true
}

func (f *fleet) routeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.routes
}

func (f *fleet) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.via...)
}

func (f *fleet) mint(namespace, who string, ttl time.Duration) string {
	raw, err := ticket.Mint(f.priv, ticket.Payload{Sub: who, User: who, Tenant: "acme", Namespace: namespace,
		Verbs: []string{ticket.VerbRead}, Exp: time.Now().Add(ttl).Unix()})
	if err != nil {
		f.t.Fatal(err)
	}
	return raw
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// on is a config with the proxy turned on, in front of f.
func (f *fleet) on() config {
	return config{
		directory: f.directory.URL, replica: "r1", routeCacheMax: 16, shutdownGrace: 5 * time.Second,
		upstream: upstream.Config{MaxUpstreams: 8},
		listener: listener.Config{MaxDownstream: 8},
	}
}

// started is a serve running on a loopback port: its address, how to stop
// it (SIGTERM, as main's signal context does), and its result.
type started struct {
	url  string
	stop context.CancelFunc
	done chan error
}

func (f *fleet) serve(cfg config) started {
	f.t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		done <- serve(ctx, quiet(), cfg, f.verifier, ln)
		close(finished)
	}()
	f.t.Cleanup(func() {
		stop()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			f.t.Error("serve did not return at cleanup")
		}
	})
	return started{url: "http://" + ln.Addr().String(), stop: stop, done: done}
}

// open dials the events route through the proxy with a fresh ticket.
func open(t *testing.T, ctx context.Context, base, namespace, raw string) *http.Response {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/state/"+namespace+"/events", nil)
	if err := ticket.SignRequest(req, raw, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// nextEvent reads one SSE frame and answers its event name.
func nextEvent(rd *bufio.Reader) (string, error) {
	var event string
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return event, err
		}
		line = strings.TrimRight(line, "\n")
		if line == "" {
			return event, nil
		}
		if v, ok := strings.CutPrefix(line, "event: "); ok {
			event = v
		}
	}
}

// The whole binary in one process: a viewer's stream goes through the
// proxy, the directory lookup and the member tail are both signed with the
// viewer's own ticket and carry X-Statefs-Via, and /status and /health
// answer.
func TestTheProxyServesAStreamEndToEnd(t *testing.T) {
	f := newFleet(t)
	s := f.serve(f.on())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp := open(t, ctx, s.url, "ns", f.mint("ns", "alice", time.Minute))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if e, err := nextEvent(bufio.NewReader(resp.Body)); e != "rows" || err != nil {
		t.Fatalf("first event %q (%v), want rows", e, err)
	}
	seen := f.seen()
	want := []string{"alice /api/v1/cluster/route/ns stream-proxy/r1", "alice /api/v1/state/ns/events stream-proxy/r1"}
	if len(seen) != 2 || seen[0] != want[0] || seen[1] != want[1] {
		t.Fatalf("the fleet saw %v, want %v", seen, want)
	}

	st, err := http.Get(s.url + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Body.Close()
	var status map[string]any
	if err := json.NewDecoder(st.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{"replica": "r1", "route_served": true, "upstream_streams_open": 1.0, "downstream_streams_open": 1.0, "downstream_refused_total": 0.0} {
		if status[k] != v {
			t.Fatalf("/status %s = %v, want %v (all: %v)", k, status[k], v, status)
		}
	}
	for _, k := range []string{"upstream_subjects", "upstream_reconnects_total", "admission_refused_total", "downstream_refused_origin", "downstream_drained_total", "downstream_expired_total"} {
		if _, ok := status[k]; !ok {
			t.Fatalf("/status has no %s: %v", k, status)
		}
	}
	h, err := http.Get(s.url + "/health")
	if err != nil {
		t.Fatal(err)
	}
	h.Body.Close()
	if h.StatusCode != http.StatusNoContent {
		t.Fatalf("/health %d, want 204", h.StatusCode)
	}
}

// SIGTERM with a stream open: each viewer gets `expired` (the clean end:
// reconnect from the last id), the listener stops accepting, and serve
// returns nil well inside the grace. Before, Shutdown waited the full
// 10 s for handlers that never ended, cut the viewers without a frame, and
// the binary exited 1.
func TestSIGTERMDrainsTheStreamsAndExitsCleanly(t *testing.T) {
	f := newFleet(t)
	s := f.serve(f.on())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp := open(t, ctx, s.url, "ns", f.mint("ns", "alice", time.Minute))
	defer resp.Body.Close()
	rd := bufio.NewReader(resp.Body)
	if e, err := nextEvent(rd); e != "rows" || err != nil {
		t.Fatalf("first event %q (%v), want rows", e, err)
	}

	started := time.Now()
	s.stop()
	if e, err := nextEvent(rd); e != "expired" {
		t.Fatalf("on SIGTERM the viewer got %q (%v), want expired", e, err)
	}
	select {
	case err := <-s.done:
		if err != nil {
			t.Fatalf("serve returned %v, want nil: a drained shutdown is a clean exit", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("serve did not return inside the grace")
	}
	if d := time.Since(started); d > 2*time.Second {
		t.Fatalf("shutdown took %v, want well under the 5s grace", d)
	}
	if c, err := net.DialTimeout("tcp", strings.TrimPrefix(s.url, "http://"), time.Second); err == nil {
		c.Close()
		t.Fatal("the proxy still accepts connections after shutdown")
	}
}

// A connection that holds the shutdown past the grace is closed, and the
// exit is still clean. net/http waits up to 5 s for a new connection that
// has sent nothing yet, which is such a holder.
func TestAConnectionStillOpenAtTheGraceIsClosedAndTheExitIsClean(t *testing.T) {
	f := newFleet(t)
	cfg := f.on()
	cfg.shutdownGrace = 300 * time.Millisecond
	s := f.serve(cfg)
	c, err := net.Dial("tcp", strings.TrimPrefix(s.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	time.Sleep(50 * time.Millisecond) // the server has accepted it
	started := time.Now()
	s.stop()
	select {
	case err := <-s.done:
		if err != nil {
			t.Fatalf("serve returned %v, want nil", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("serve did not return after the grace")
	}
	if d := time.Since(started); d > 2*time.Second {
		t.Fatalf("shutdown took %v with a 300ms grace", d)
	}
}

// With either capacity knob at 0 the route is not served (404, so a
// client goes to a member), and /status says so.
func TestAnOffProxyServesNoRoute(t *testing.T) {
	f := newFleet(t)
	cfg := f.on()
	cfg.upstream.MaxUpstreams = 0
	s := f.serve(cfg)
	resp := open(t, context.Background(), s.url, "ns", f.mint("ns", "alice", time.Minute))
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404", resp.StatusCode)
	}
	st, err := http.Get(s.url + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Body.Close()
	var status map[string]any
	_ = json.NewDecoder(st.Body).Decode(&status)
	if status["route_served"] != false {
		t.Fatalf("route_served = %v, want false", status["route_served"])
	}
}

// The resolver asks the directory once per namespace with the viewer's
// ticket, keeps the answer, forgets it on Forget, and picks the in-cluster
// URL when told to.
func TestTheResolverCachesForgetsAndPicksTheInClusterURL(t *testing.T) {
	f := newFleet(t)
	r := &resolver{directory: f.directory.URL, replica: "r1", max: 8, routes: map[string]string{}, until: map[string]time.Time{}}
	cred := upstream.Credential{Raw: f.mint("ns", "alice", time.Minute), Subject: "alice"}
	for i := 0; i < 3; i++ {
		u, err := r.Resolve(context.Background(), "ns", cred)
		if err != nil || u != f.member.URL {
			t.Fatalf("resolve: %q %v, want %s", u, err, f.member.URL)
		}
	}
	if f.routeCount() != 1 {
		t.Fatalf("the directory was asked %d times, want 1: the answer is cached", f.routeCount())
	}
	r.Forget("ns")
	if _, err := r.Resolve(context.Background(), "ns", cred); err != nil || f.routeCount() != 2 {
		t.Fatalf("after Forget: err=%v routes=%d, want a fresh answer", err, f.routeCount())
	}

	f.mu.Lock()
	f.control = true
	f.mu.Unlock()
	in := &resolver{directory: f.directory.URL, replica: "r1", inCluster: true, max: 8, routes: map[string]string{}, until: map[string]time.Time{}}
	if u, err := in.Resolve(context.Background(), "ns", cred); err != nil || u != f.member.URL {
		t.Fatalf("in-cluster resolve: %q %v, want the control URL %s", u, err, f.member.URL)
	}
}

// A refusal or an empty answer from the directory is an error, never a
// member URL.
func TestTheResolverRefusesWhatTheDirectoryRefuses(t *testing.T) {
	f := newFleet(t)
	r := &resolver{directory: f.directory.URL, replica: "r1", max: 8, routes: map[string]string{}, until: map[string]time.Time{}}
	other := upstream.Credential{Raw: f.mint("other", "alice", time.Minute)} // a ticket for another namespace
	if _, err := r.Resolve(context.Background(), "ns", other); err == nil {
		t.Fatal("a ticket the directory refuses resolved")
	}
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"namespace":"ns","node_id":"g1"}`)
	}))
	defer empty.Close()
	r = &resolver{directory: empty.URL, replica: "r1", max: 8, routes: map[string]string{}, until: map[string]time.Time{}}
	if _, err := r.Resolve(context.Background(), "ns", upstream.Credential{Raw: f.mint("ns", "alice", time.Minute)}); err == nil || !strings.Contains(err.Error(), "no member serves") {
		t.Fatalf("a route with no member: %v, want no member serves", err)
	}
	if r.size() != 0 {
		t.Fatal("a failed resolve was cached")
	}
}

// viaTicket signs with the viewer's ticket and says via; a ticket it
// cannot read is an error before anything is sent.
func TestViaTicketSignsAndSaysVia(t *testing.T) {
	f := newFleet(t)
	req, _ := http.NewRequest(http.MethodGet, f.directory.URL+"/api/v1/cluster/route/ns", nil)
	resp, err := (&viaTicket{raw: f.mint("ns", "bob", time.Minute), via: "stream-proxy/r9"}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if req.Header.Get(ticket.HeaderTicket) != "" {
		t.Fatal("RoundTrip changed the caller's request; it must sign a clone")
	}
	if got := f.seen(); len(got) != 1 || got[0] != "bob /api/v1/cluster/route/ns stream-proxy/r9" {
		t.Fatalf("the directory saw %v", got)
	}
	if _, err := (&viaTicket{raw: "not-a-ticket", via: "x"}).RoundTrip(req); err == nil {
		t.Fatal("an unreadable ticket was sent")
	}
}

// run reads the environment and refuses to start on any of: no directory,
// a CORS policy it cannot read, a directory with no ticket key, an address
// it cannot listen on.
func TestRunRefusesToStartOnABadEnvironment(t *testing.T) {
	f := newFleet(t)
	none := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	defer none.Close()
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"no directory", map[string]string{"PROXY_DIRECTORY_URL": ""}, "PROXY_DIRECTORY_URL is required"},
		{"a malformed tenant origin list", map[string]string{"PROXY_DIRECTORY_URL": f.directory.URL, "PROXY_CORS_ORIGINS_BY_TENANT": "acme"}, "PROXY_CORS_ORIGINS_BY_TENANT"},
		{"no ticket key", map[string]string{"PROXY_DIRECTORY_URL": none.URL}, ErrNoVerifyKey.Error()},
		{"an address it cannot listen on", map[string]string{"PROXY_DIRECTORY_URL": f.directory.URL, "PROXY_LISTEN": "127.0.0.1:-1"}, "listen"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			err := run(context.Background(), quiet())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("run: %v, want an error naming %q", err, c.want)
			}
		})
	}
}

// run starts from the environment and returns nil when its context ends.
func TestRunServesUntilItsContextEnds(t *testing.T) {
	f := newFleet(t)
	t.Setenv("PROXY_DIRECTORY_URL", f.directory.URL+"/")
	t.Setenv("PROXY_LISTEN", "127.0.0.1:0")
	t.Setenv("PROXY_UPSTREAM_MAX", "4")
	t.Setenv("PROXY_DOWNSTREAM_MAX", "4")
	t.Setenv("PROXY_TRUSTED_PROXIES", "10.0.0.0/8, not-a-cidr")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := run(ctx, quiet()); err != nil {
		t.Fatalf("run: %v, want nil after its context ended", err)
	}
}

// Every knob reaches its config field; an unset one keeps the binary's
// default; a malformed one keeps the default and says so.
func TestLoadConfigWiresEveryKnob(t *testing.T) {
	env := map[string]string{
		"PROXY_DIRECTORY_URL":                "http://directory.example.test/",
		"PROXY_REPLICA":                      "r7",
		"PROXY_LISTEN":                       ":9999",
		"PROXY_IN_CLUSTER":                   "1",
		"PROXY_ROUTE_CACHE_MAX":              "12",
		"PROXY_UPSTREAM_HEADER_TIMEOUT":      "3s",
		"PROXY_SHUTDOWN_GRACE":               "4s",
		"PROXY_RATE_PER_IP":                  "2.5",
		"PROXY_TRUSTED_PROXIES":              "10.0.0.0/8, 192.168.0.1",
		"PROXY_UPSTREAM_MAX":                 "5",
		"PROXY_WINDOW":                       "6",
		"PROXY_VIEWER_BUFFER":                "7",
		"PROXY_ROTATION":                     "8s",
		"PROXY_DOWNSTREAM_MAX":               "9",
		"PROXY_DOWNSTREAM_MAX_PER_NAMESPACE": "10",
		"PROXY_DOWNSTREAM_MAX_PER_IDENTITY":  "0",
		"PROXY_EVENTS_WRITE_TIMEOUT":         "11s",
		"PROXY_EVENTS_HEARTBEAT":             "12s",
		"PROXY_EVENTS_MAX_LIFE":              "13s",
		"PROXY_EVENTS_SNDBUF":                "14",
		"PROXY_CORS_ORIGINS":                 "https://ops.example.test,https://other.example.test",
		"PROXY_CORS_ORIGINS_BY_TENANT":       "acme=https://a.example.test",
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	var log bytes.Buffer
	cfg, err := loadConfig(slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	checks := map[string][2]any{
		"directory":       {cfg.directory, "http://directory.example.test"},
		"replica":         {cfg.replica, "r7"},
		"listen":          {cfg.listen, ":9999"},
		"inCluster":       {cfg.inCluster, true},
		"routeCacheMax":   {cfg.routeCacheMax, 12},
		"headerTimeout":   {cfg.headerTimeout, 3 * time.Second},
		"shutdownGrace":   {cfg.shutdownGrace, 4 * time.Second},
		"ratePerIP":       {cfg.ratePerIP, 2.5},
		"trustedProxies":  {len(cfg.trustedProxies), 2},
		"MaxUpstreams":    {cfg.upstream.MaxUpstreams, 5},
		"Window":          {cfg.upstream.Window, 6},
		"ViewerBuffer":    {cfg.upstream.ViewerBuffer, 7},
		"Rotation":        {cfg.upstream.Rotation, 8 * time.Second},
		"MaxDownstream":   {cfg.listener.MaxDownstream, 9},
		"MaxPerNamespace": {cfg.listener.MaxPerNamespace, 10},
		"MaxPerIdentity":  {cfg.listener.MaxPerIdentity, 0},
		"WriteTimeout":    {cfg.listener.WriteTimeout, 11 * time.Second},
		"Heartbeat":       {cfg.listener.Heartbeat, 12 * time.Second},
		"MaxLife":         {cfg.listener.MaxLife, 13 * time.Second},
		"SendBuffer":      {cfg.listener.SendBuffer, 14},
		"shared origins":  {cfg.listener.Origins.Shared(), 2},
		"tenant origin":   {cfg.listener.Origins.AllowedForTenant("acme", "https://a.example.test"), true},
		"foreign origin":  {cfg.listener.Origins.AllowedForTenant("globex", "https://a.example.test"), false},
	}
	for name, c := range checks {
		if c[0] != c[1] {
			t.Errorf("%s = %v, want %v", name, c[0], c[1])
		}
	}
	if !strings.Contains(log.String(), "ANY tenant") {
		t.Fatal("two shared origins must be warned about")
	}

	// Defaults, and malformed values keep them.
	for k := range env {
		t.Setenv(k, "")
	}
	t.Setenv("PROXY_DIRECTORY_URL", "http://directory.example.test")
	t.Setenv("PROXY_UPSTREAM_MAX", "-3")
	t.Setenv("PROXY_ROTATION", "soon")
	t.Setenv("PROXY_RATE_PER_IP", "fast")
	log.Reset()
	cfg, err = loadConfig(slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.listen != ":8090" || cfg.replica == "" || cfg.headerTimeout != member.DefaultHeaderTimeout || cfg.shutdownGrace != defaultShutdownGrace ||
		cfg.routeCacheMax != defaultRouteCacheMax || cfg.listener.MaxPerIdentity != listener.DefaultMaxPerIdentity {
		t.Fatalf("defaults: %+v", cfg)
	}
	if cfg.upstream.MaxUpstreams != 0 || cfg.upstream.Rotation != 0 || cfg.ratePerIP != 0 {
		t.Fatalf("malformed values must keep the default: %+v", cfg)
	}
	for _, key := range []string{"PROXY_UPSTREAM_MAX", "PROXY_ROTATION", "PROXY_RATE_PER_IP"} {
		if !strings.Contains(log.String(), key) {
			t.Fatalf("no warning names %s: %s", key, log.String())
		}
	}
}

// fetchVerifier refuses a malformed key at once, and gives up when its
// context ends while it waits to retry a failing directory.
func TestFetchVerifierRefusesAMalformedKeyAndStopsOnCancel(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"public_key":"c2hvcnQ="}`)
	}))
	defer bad.Close()
	if _, err := fetchVerifier(context.Background(), bad.URL, quiet()); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("a short key: %v, want malformed", err)
	}

	for name, h := range map[string]http.HandlerFunc{
		"a 500":          func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"a body of junk": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "<html>") },
	} {
		srv := httptest.NewServer(h)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := fetchVerifier(ctx, srv.URL, quiet())
		cancel()
		srv.Close()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: %v, want the context's end while retrying", name, err)
		}
	}
	if _, err := fetchVerifier(context.Background(), "http://bad host", quiet()); err == nil {
		t.Fatal("an unparseable directory URL was accepted")
	}
}

// fetchVerifier gives up after five attempts against a directory it
// cannot reach, with the last error. Slow (four 2 s waits), so short mode
// skips it.
func TestFetchVerifierGivesUpAfterFiveAttempts(t *testing.T) {
	if testing.Short() {
		t.Skip("waits 8s")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens there now
	if _, err := fetchVerifier(context.Background(), "http://"+addr, quiet()); err == nil {
		t.Fatal("an unreachable directory gave a verifier")
	}
}

// A shutdown grace of 0 (or less) would cut every viewer before its
// `expired` frame is written. It means the default, as an unset knob does.
func TestAZeroShutdownGraceMeansTheDefault(t *testing.T) {
	t.Setenv("PROXY_DIRECTORY_URL", "http://directory.example.test")
	for _, v := range []string{"0", "0s", "-5s"} {
		t.Setenv("PROXY_SHUTDOWN_GRACE", v)
		cfg, err := loadConfig(quiet())
		if err != nil {
			t.Fatal(err)
		}
		if cfg.shutdownGrace != defaultShutdownGrace {
			t.Fatalf("PROXY_SHUTDOWN_GRACE=%s gave %v, want the default %v", v, cfg.shutdownGrace, defaultShutdownGrace)
		}
	}
}
