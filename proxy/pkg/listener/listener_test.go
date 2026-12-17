package listener

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/proxy/pkg/upstream"
)

// fakeSource is the member as the proxy sees it: rows the test appends, a
// Tail that ships them as they land, a Page over what has landed.
type fakeSource struct {
	mu     sync.Mutex
	rows   []types.Record
	waits  []chan struct{}
	tails  atomic.Int32
	refuse atomic.Pointer[error]
	moved  atomic.Pointer[int64] // when set, a tail ends with moved and this head once open
	// opens and pages record the credential each tail and page was signed with.
	opens, pages []upstream.Credential
}

func (f *fakeSource) append(n int, size int) {
	f.mu.Lock()
	for i := 0; i < n; i++ {
		rec := types.Record{"i": len(f.rows)}
		if size > 0 {
			rec["pad"] = strings.Repeat("x", size)
		}
		f.rows = append(f.rows, rec)
	}
	ws := f.waits
	f.waits = nil
	f.mu.Unlock()
	for _, w := range ws {
		close(w)
	}
}

func (f *fakeSource) Tail(ctx context.Context, _, _ string, from int64, cred upstream.Credential, opened func(), fn func(int64, []types.Record) error) (int64, error) {
	f.mu.Lock()
	f.opens = append(f.opens, cred)
	f.mu.Unlock()
	f.tails.Add(1)
	if e := f.refuse.Load(); e != nil {
		return from, *e
	}
	opened()
	if h := f.moved.Load(); h != nil {
		return from, &upstream.MovedError{Head: h}
	}
	at := from
	for {
		f.mu.Lock()
		if int64(len(f.rows)) > at {
			batch := append([]types.Record(nil), f.rows[at:]...)
			f.mu.Unlock()
			if err := fn(at, batch); err != nil {
				return at, err
			}
			at += int64(len(batch))
			continue
		}
		w := make(chan struct{})
		f.waits = append(f.waits, w)
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return at, nil
		case <-w:
		}
	}
}

func (f *fakeSource) Page(_ context.Context, _, _ string, from, end int64, cred upstream.Credential, fn func(int64, []types.Record) error) error {
	f.mu.Lock()
	f.pages = append(f.pages, cred)
	f.mu.Unlock()
	f.mu.Lock()
	rows := append([]types.Record(nil), f.rows...)
	f.mu.Unlock()
	if end > int64(len(rows)) {
		end = int64(len(rows))
	}
	const page = 3
	for p := from; p < end; p += page {
		q := min(p+page, end)
		if err := fn(p, rows[p:q]); err != nil {
			return err
		}
	}
	return nil
}

// rig is one proxy replica in front of a fake member, with the key that
// mints its viewers' tickets.
type rig struct {
	t      *testing.T
	pub    ed25519.PublicKey
	priv   ed25519.PrivateKey
	src    *fakeSource
	mgr    *upstream.Manager
	h      *Handler
	server *httptest.Server
}

func newRig(t *testing.T, cfg Config, ucfg upstream.Config, src *fakeSource) *rig {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if ucfg.MaxUpstreams == 0 {
		ucfg.MaxUpstreams = 8
	}
	if cfg.MaxDownstream == 0 {
		cfg.MaxDownstream = 64
	}
	if cfg.MaxLife == 0 {
		cfg.MaxLife = 10 * time.Second // the wall behind the ticket, short enough for a mutant to hit it
	}
	mgr := upstream.New(ucfg, src)
	h, err := New(cfg, ticket.NewVerifier(pub, 30*time.Second), mgr, ResolverFunc(func(context.Context, string, upstream.Credential) (string, error) { return "http://member", nil }))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if !h.Register(mux) {
		t.Fatal("the route was not registered")
	}
	server := httptest.NewUnstartedServer(mux)
	server.Config.ConnContext = TailConnContext
	server.Start()
	t.Cleanup(server.Close)
	return &rig{t: t, pub: pub, priv: priv, src: src, mgr: mgr, h: h, server: server}
}

// mint answers a read ticket for namespace, for who, good for ttl.
func (r *rig) mint(namespace, who string, ttl time.Duration) string {
	raw, err := ticket.Mint(r.priv, ticket.Payload{Sub: who, User: who, Tenant: "acme", Namespace: namespace,
		Verbs: []string{ticket.VerbRead}, Exp: time.Now().Add(ttl).Unix()})
	if err != nil {
		r.t.Fatal(err)
	}
	return raw
}

// signing is a transport that stamps one raw ticket onto every request, so
// the real client.Events can be pointed at the proxy without a directory.
type signing struct {
	raw  string
	next http.RoundTripper
}

func (s signing) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if err := ticket.SignRequest(r, s.raw, nil, time.Now()); err != nil {
		return nil, err
	}
	return s.next.RoundTrip(r)
}

func (r *rig) client(raw string) *client.Client {
	return &client.Client{HTTP: &http.Client{Transport: signing{raw: raw, next: http.DefaultTransport}}}
}

// get opens the route raw, with the headers given, and answers the response.
func (r *rig) get(ctx context.Context, namespace, raw string, from int64, headers map[string]string) *http.Response {
	r.t.Helper()
	url := fmt.Sprintf("%s/api/v1/state/%s/events?from=%d", r.server.URL, namespace, from)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if raw != "" {
		if err := ticket.SignRequest(req, raw, nil, time.Now()); err != nil {
			r.t.Fatal(err)
		}
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		r.t.Fatal(err)
	}
	return resp
}

func refusal(t *testing.T, resp *http.Response) (status int, code string) {
	t.Helper()
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") == "text/event-stream" {
		t.Fatalf("a refusal must come before the first byte of a stream; got a stream with status %d", resp.StatusCode)
	}
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = json.Unmarshal(raw, &body)
	return resp.StatusCode, body.Code
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The real client cannot tell the proxy from a member: rows arrive with
// their offsets, and the position it answers is where a reconnect resumes.
func TestAViewerCannotTellTheProxyFromAMember(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{}, upstream.Config{}, src)
	src.append(3, 0)
	c := r.client(r.mint("ns", "alice", 2*time.Second)) // the ticket ends the stream after ~2s

	var offsets []int64
	var n int
	at, err := c.Events(context.Background(), r.server.URL, "ns", client.EventsOptions{}, func(offset int64, records []types.Record) error {
		offsets = append(offsets, offset)
		n += len(records)
		if n == 3 {
			src.append(2, 0)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("events through the proxy: %v", err)
	}
	if n != 5 || at != 5 {
		t.Fatalf("delivered %d rows, resume at %d; want 5 and 5", n, at)
	}
	if offsets[0] != 0 || offsets[len(offsets)-1] != 3 {
		t.Fatalf("batch offsets = %v, want first 0 and last 3", offsets)
	}
	if got := r.h.Stats().ExpiredTotal; got != 1 {
		t.Fatalf("expired = %d, want 1: the viewer's own ticket ended it", got)
	}
}

// I-1: no stream the proxy grants is wider than a direct member stream. A
// missing, foreign, expired or mis-signed ticket is refused before the
// first byte with the member's own answer.
func TestProxyGrantsNoStreamAViewerCouldNotOpenDirectly(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{}, upstream.Config{}, src)
	other := ed25519.NewKeyFromSeed(make([]byte, 32))
	forged, _ := ticket.Mint(other, ticket.Payload{Sub: "m", User: "m", Namespace: "ns", Verbs: []string{ticket.VerbRead}, Exp: time.Now().Add(time.Minute).Unix()})
	writeOnly, _ := ticket.Mint(r.priv, ticket.Payload{Sub: "w", User: "w", Namespace: "ns", Verbs: []string{ticket.VerbWrite}, Exp: time.Now().Add(time.Minute).Unix()})
	cases := map[string]string{
		"no ticket":                      "",
		"a ticket for another namespace": r.mint("other", "alice", time.Minute),
		"an expired ticket":              r.mint("ns", "alice", -2*time.Minute),
		"a ticket signed by another key": forged,
		"a write-only ticket":            writeOnly,
	}
	for name, raw := range cases {
		resp := r.get(context.Background(), "ns", raw, 0, nil)
		if status, _ := refusal(t, resp); status != http.StatusUnauthorized {
			t.Fatalf("%s: status %d, want 401", name, status)
		}
	}
	// a valid ticket, but the MAC binds another path
	raw := r.mint("ns", "alice", time.Minute)
	req, _ := http.NewRequest(http.MethodGet, r.server.URL+"/api/v1/state/ns/events", nil)
	_ = ticket.SignRequest(req, raw, nil, time.Now())
	req.URL.Path = "/api/v1/state/other/events" // the request goes elsewhere than what was signed
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := refusal(t, resp); status != http.StatusUnauthorized {
		t.Fatalf("a MAC over another path: status %d, want 401", status)
	}
	if src.tails.Load() != 0 {
		t.Fatalf("%d upstreams were opened for refused viewers; want 0", src.tails.Load())
	}
	if got := r.h.Stats().RefusedTotal; got != 6 {
		t.Fatalf("refused = %d, want 6", got)
	}
}

// I-2: a downstream ends at its OWN ticket's expiry, while the upstream it
// shared goes on serving the other viewer.
func TestProxyDownstreamEndsAtItsOwnTicketExpiry(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{}, upstream.Config{}, src)
	short := r.client(r.mint("ns", "alice", time.Second))
	long := r.client(r.mint("ns", "bob", time.Minute))

	var bobRows atomic.Int32
	bobCtx, stopBob := context.WithCancel(context.Background())
	defer stopBob()
	go func() {
		_, _ = long.Events(bobCtx, r.server.URL, "ns", client.EventsOptions{}, func(_ int64, records []types.Record) error {
			bobRows.Add(int32(len(records)))
			return nil
		})
	}()
	src.append(1, 0)
	waitFor(t, func() bool { return bobRows.Load() == 1 }, "bob's first row")

	started := time.Now()
	at, err := short.Events(context.Background(), r.server.URL, "ns", client.EventsOptions{}, func(int64, []types.Record) error { return nil })
	if err != nil || at != 1 {
		t.Fatalf("alice: at=%d err=%v, want 1 and a clean end", at, err)
	}
	if d := time.Since(started); d > 3*time.Second {
		t.Fatalf("alice's stream lasted %v past a 1s ticket", d)
	}
	src.append(1, 0) // the upstream is still there for bob
	waitFor(t, func() bool { return bobRows.Load() == 2 }, "bob's second row after alice expired")
	if src.tails.Load() != 1 {
		t.Fatalf("tails = %d, want 1: alice's expiry must not touch the shared upstream", src.tails.Load())
	}
}

// §6.3.5: the proxy refuses past its own downstream caps with 503
// events_proxy_at_capacity and Retry-After, never queues; an open viewer
// of the same namespace is unaffected.
func TestProxyRefusesPastItsOwnDownstreamCap(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{MaxDownstream: 2, MaxPerNamespace: 1}, upstream.Config{}, src)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := r.get(ctx, "ns", r.mint("ns", "alice", time.Minute), 0, nil)
	defer a.Body.Close()
	if a.StatusCode != http.StatusOK {
		t.Fatalf("first viewer: %d", a.StatusCode)
	}
	// per namespace: a second viewer of ns is refused while a slot remains
	resp := r.get(ctx, "ns", r.mint("ns", "bob", time.Minute), 0, nil)
	if status, code := refusal(t, resp); status != http.StatusServiceUnavailable || code != "events_proxy_at_capacity" || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("per-namespace cap: %d %q retry-after=%q", status, code, resp.Header.Get("Retry-After"))
	}
	b := r.get(ctx, "other", r.mint("other", "bob", time.Minute), 0, nil)
	defer b.Body.Close()
	if b.StatusCode != http.StatusOK {
		t.Fatalf("another namespace within the total: %d", b.StatusCode)
	}
	// member-wide: the third viewer is refused
	resp = r.get(ctx, "third", r.mint("third", "carol", time.Minute), 0, nil)
	if status, code := refusal(t, resp); status != http.StatusServiceUnavailable || code != "events_proxy_at_capacity" {
		t.Fatalf("total cap: %d %q", status, code)
	}
	if r.h.Stats().Open != 2 {
		t.Fatalf("open = %d, want 2", r.h.Stats().Open)
	}
	// and a slot comes back when a viewer leaves
	a.Body.Close()
	waitFor(t, func() bool { return r.h.Stats().Open == 1 }, "alice's slot to be released")
	c := r.get(ctx, "ns", r.mint("ns", "dave", time.Minute), 0, nil)
	defer c.Body.Close()
	if c.StatusCode != http.StatusOK {
		t.Fatalf("after a slot was released: %d", c.StatusCode)
	}
}

// One subject cannot take every slot: the per-identity bound, in the
// member's own shape.
func TestProxyBoundsOneSubjectsStreams(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{MaxDownstream: 8, MaxPerIdentity: 2}, upstream.Config{}, src)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := 0; i < 2; i++ {
		resp := r.get(ctx, fmt.Sprintf("ns%d", i), r.mint(fmt.Sprintf("ns%d", i), "alice", time.Minute), 0, nil)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("alice's stream %d: %d", i, resp.StatusCode)
		}
	}
	resp := r.get(ctx, "ns2", r.mint("ns2", "alice", time.Minute), 0, nil)
	if status, code := refusal(t, resp); status != http.StatusServiceUnavailable || code != "events_proxy_at_capacity" {
		t.Fatalf("alice's third: %d %q", status, code)
	}
	bob := r.get(ctx, "ns2", r.mint("ns2", "bob", time.Minute), 0, nil)
	defer bob.Body.Close()
	if bob.StatusCode != http.StatusOK {
		t.Fatalf("bob is not alice: %d", bob.StatusCode)
	}
}

// §6.2: when the member refuses the upstream, the directory cannot route,
// or this replica has no upstream slot, the viewer is refused before the
// first byte with 503 events_upstream_unavailable — never a 500, never a
// stream that ends at once.
func TestProxyRefusesWhenTheUpstreamCannotBeOpened(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{}, upstream.Config{MaxUpstreams: 1}, src)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	refuse := errors.New("member answered HTTP 503: events_cap")
	src.refuse.Store(&refuse)
	resp := r.get(ctx, "ns", r.mint("ns", "alice", time.Minute), 0, nil)
	if status, code := refusal(t, resp); status != http.StatusServiceUnavailable || code != "events_upstream_unavailable" || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("member refused: %d %q retry-after=%q", status, code, resp.Header.Get("Retry-After"))
	}
	src.refuse.Store(nil)

	a := r.get(ctx, "ns", r.mint("ns", "alice", time.Minute), 0, nil)
	defer a.Body.Close()
	if a.StatusCode != http.StatusOK {
		t.Fatalf("after the member accepts: %d", a.StatusCode)
	}
	// no slot for a NEW namespace's upstream; ns itself is still served
	resp = r.get(ctx, "other", r.mint("other", "bob", time.Minute), 0, nil)
	if status, code := refusal(t, resp); status != http.StatusServiceUnavailable || code != "events_upstream_unavailable" {
		t.Fatalf("upstream cap: %d %q", status, code)
	}
	b := r.get(ctx, "ns", r.mint("ns", "bob", time.Minute), 0, nil)
	defer b.Body.Close()
	if b.StatusCode != http.StatusOK {
		t.Fatalf("a second viewer of the OPEN namespace: %d", b.StatusCode)
	}

	// the directory cannot route the namespace
	h, _ := New(Config{MaxDownstream: 4}, ticket.NewVerifier(r.pub, 30*time.Second), upstream.New(upstream.Config{MaxUpstreams: 4}, src),
		ResolverFunc(func(context.Context, string, upstream.Credential) (string, error) {
			return "", errors.New("directory unreachable")
		}))
	mux := http.NewServeMux()
	h.Register(mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/state/ns/events", nil)
	_ = ticket.SignRequest(req, r.mint("ns", "alice", time.Minute), nil, time.Now())
	rr, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	if status, code := refusal(t, rr); status != http.StatusServiceUnavailable || code != "events_upstream_unavailable" {
		t.Fatalf("no route: %d %q", status, code)
	}
}

// A bad position is the member's own 400.
func TestProxyRefusesABadPosition(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{}, upstream.Config{}, src)
	resp := r.get(context.Background(), "ns", r.mint("ns", "alice", time.Minute), 0, map[string]string{"Last-Event-ID": "abc"})
	if status, code := refusal(t, resp); status != http.StatusBadRequest || code != "bad_last_event_id" {
		t.Fatalf("Last-Event-ID abc: %d %q", status, code)
	}
	resp = r.get(context.Background(), "ns", r.mint("ns", "alice", time.Minute), -1, nil)
	if status, code := refusal(t, resp); status != http.StatusBadRequest || code != "bad_from" {
		t.Fatalf("from=-1: %d %q", status, code)
	}
}

// I-3: a viewer that stops reading is dropped within the write deadline,
// and the other viewer of the same upstream sees every row.
func TestASlowViewerIsDroppedNotBuffered(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{WriteTimeout: 300 * time.Millisecond}, upstream.Config{ViewerBuffer: 1}, src)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slow := r.get(ctx, "ns", r.mint("ns", "alice", time.Minute), 0, nil)
	defer slow.Body.Close()
	if slow.StatusCode != http.StatusOK {
		t.Fatalf("slow viewer: %d", slow.StatusCode)
	}
	var good atomic.Int32
	go func() {
		_, _ = r.client(r.mint("ns", "bob", time.Minute)).Events(ctx, r.server.URL, "ns", client.EventsOptions{}, func(_ int64, records []types.Record) error {
			good.Add(int32(len(records)))
			return nil
		})
	}()
	waitFor(t, func() bool { return r.h.Stats().Open == 2 }, "both viewers")
	// alice never reads. 4 MiB of rows, paced to bob so a burst never
	// outruns his one-batch buffer, fills every buffer between the proxy
	// and alice's socket; then her write deadline fires or her fan-out
	// buffer overflows, and either way she is dropped.
	for i := 0; i < 64; i++ {
		src.append(8, 8<<10)
		n := int32(8 * (i + 1))
		waitFor(t, func() bool { return good.Load() == n }, "bob to see the next batch")
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, slow.Body) // she reads now: the proxy has already hung up
		done <- err
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the slow viewer was buffered for instead of dropped")
	}
	waitFor(t, func() bool { return r.h.Stats().Open == 1 }, "alice's slot to be released")
	if src.tails.Load() != 1 {
		t.Fatalf("tails = %d, want 1: the upstream must survive a slow viewer", src.tails.Load())
	}
}

// I-4: a viewer's position is honoured exactly whichever replica answers a
// reconnect — a fresh replica (no fan-out yet: the late-joiner page), then
// the first again (inside its window). No gap, no duplicate across the
// three connections.
func TestProxyResumesExactlyAcrossReplicas(t *testing.T) {
	src := &fakeSource{}
	a := newRig(t, Config{}, upstream.Config{Window: 4}, src)
	b := newRig(t, Config{}, upstream.Config{Window: 4}, src)
	b.priv, b.pub = a.priv, a.pub // one directory key for both replicas
	hb, _ := New(Config{MaxDownstream: 8}, ticket.NewVerifier(a.pub, 30*time.Second), b.mgr, ResolverFunc(func(context.Context, string, upstream.Credential) (string, error) { return "http://member", nil }))
	muxB := http.NewServeMux()
	hb.Register(muxB)
	b.server = httptest.NewServer(muxB)
	defer b.server.Close()

	seen := map[int64]int{}
	var mu sync.Mutex
	tail := func(server string, from, until int64) int64 {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		at, err := a.client(a.mint("ns", "alice", time.Minute)).Events(ctx, server, "ns", client.EventsOptions{From: from}, func(offset int64, records []types.Record) error {
			mu.Lock()
			defer mu.Unlock()
			for i := range records {
				seen[offset+int64(i)]++
			}
			if offset+int64(len(records)) >= until {
				cancel()
			}
			return nil
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("tail from %d: %v", from, err)
		}
		return at
	}

	src.append(20, 0)              // well past a 4-row window
	at := tail(a.server.URL, 0, 8) // replica A ships 0..19 in one batch, alice leaves at or past 8
	if at < 8 {
		t.Fatalf("resume position after A = %d, want >= 8", at)
	}
	src.append(10, 0)
	at2 := tail(b.server.URL, at, 30) // replica B has no fan-out: late joiner, paged from `at`
	if at2 != 30 {
		t.Fatalf("resume position after B = %d, want 30", at2)
	}
	src.append(3, 0)
	at3 := tail(a.server.URL, at2, 33) // back to A, within its window
	if at3 != 33 {
		t.Fatalf("resume position after A again = %d, want 33", at3)
	}
	mu.Lock()
	defer mu.Unlock()
	for p := int64(0); p < 33; p++ {
		if seen[p] != 1 {
			t.Fatalf("row %d was delivered %d times across the three connections", p, seen[p])
		}
	}
}

// An idle stream carries a head heartbeat at the configured cadence, with
// the position the viewer holds.
func TestAnIdleStreamHeartbeatsItsHead(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{Heartbeat: 50 * time.Millisecond}, upstream.Config{}, src)
	src.append(2, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := r.get(ctx, "ns", r.mint("ns", "alice", time.Minute), 0, nil)
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	var heads int
	deadline := time.After(3 * time.Second)
	for heads < 2 {
		select {
		case <-deadline:
			t.Fatal("no heartbeat arrived")
		default:
		}
		if !sc.Scan() {
			t.Fatalf("stream ended: %v", sc.Err())
		}
		if strings.HasPrefix(sc.Text(), "data: {\"head\":2}") {
			heads++
		}
	}
}

// No open mode: a listener without a verifier does not construct, and
// with the downstream cap at 0 the route is not served, so a client falls
// back to a member (ErrEventsUnsupported).
func TestNoOpenModeAndTheOffSwitch(t *testing.T) {
	src := &fakeSource{}
	if _, err := New(Config{MaxDownstream: 1}, nil, upstream.New(upstream.Config{MaxUpstreams: 1}, src), nil); !errors.Is(err, ErrNoVerifier) {
		t.Fatalf("nil verifier: %v, want ErrNoVerifier", err)
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	h, _ := New(Config{}, ticket.NewVerifier(pub, time.Second), upstream.New(upstream.Config{MaxUpstreams: 1}, src), nil)
	mux := http.NewServeMux()
	if h.Register(mux) {
		t.Fatal("MaxDownstream 0 must not serve the route")
	}
	server := httptest.NewServer(mux)
	defer server.Close()
	_, err := (&client.Client{HTTP: server.Client()}).Events(context.Background(), server.URL, "ns", client.EventsOptions{}, func(int64, []types.Record) error { return nil })
	if !errors.Is(err, client.ErrEventsUnsupported) {
		t.Fatalf("off switch: %v, want ErrEventsUnsupported", err)
	}
}

// I-6: the proxy holds no authority of its own. Nothing under proxy/ links
// the cluster token package.
func TestProxyNeverUsesTheClusterToken(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", "../../...").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.HasSuffix(dep, "/pkg/clustercred") {
			t.Fatalf("proxy links %s: the proxy must never hold the cluster token", dep)
		}
	}
}

// The write deadline can only fire once the kernel's send buffer is full,
// and Linux autotunes that to megabytes; the member pins it and so
// does the proxy. Both ends of the test connection carry 8 KiB buffers so
// the block is deterministic on every OS: a viewer that never reads is
// closed at the write deadline, not buffered for, with a fan-out buffer
// deep enough that the deadline, not the fan-out, is what drops her.
const testSocketBuffer = 8 << 10

func setBuffer(opt int) func(string, string, syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, opt, testSocketBuffer)
		})
		if err != nil {
			return err
		}
		return serr
	}
}

func TestTheProxyBoundsItsOwnSendBufferSoADeadReaderIsClosed(t *testing.T) {
	src := &fakeSource{}
	// MaxLife is a minute here so nothing but the write deadline can end a
	// stream inside this oracle; the listener is NOT pinned: the knob does it.
	r := newRig(t, Config{WriteTimeout: 300 * time.Millisecond, SendBuffer: testSocketBuffer, MaxLife: time.Minute}, upstream.Config{ViewerBuffer: 256}, src)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &net.Dialer{Control: setBuffer(syscall.SO_RCVBUF)} // the peer stops draining after a few KiB
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, r.server.URL+"/api/v1/state/ns/events", nil)
	_ = ticket.SignRequest(req, r.mint("ns", "alice", time.Minute), nil, time.Now())
	dead, err := (&http.Transport{DialContext: d.DialContext}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer dead.Body.Close()
	if dead.StatusCode != http.StatusOK {
		t.Fatalf("dead reader: %d", dead.StatusCode)
	}
	var good atomic.Int32
	go func() {
		_, _ = r.client(r.mint("ns", "bob", time.Minute)).Events(ctx, r.server.URL, "ns", client.EventsOptions{}, func(_ int64, records []types.Record) error {
			good.Add(int32(len(records)))
			return nil
		})
	}()
	waitFor(t, func() bool { return r.h.Stats().Open == 2 }, "both viewers")
	// 2.5 MiB in 40 batches, paced to bob: the volume the member's own
	// oracle needs before a loopback socket with a small buffer actually
	// blocks (the kernel keeps more than the number says).
	for i := 0; i < 40; i++ {
		src.append(8, 8<<10)
		n := int32(8 * (i + 1))
		waitFor(t, func() bool { return good.Load() == n }, "bob to see the next batch")
	}
	deadline := time.Now().Add(10 * time.Second)
	for r.h.Stats().Open != 1 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if r.h.Stats().Open != 1 {
		t.Fatalf("with an %d-byte send buffer, a reader that never reads still holds a stream after 10s", testSocketBuffer)
	}
	// it was alice who left: bob is still streaming, and her connection is
	// really gone (reading it ends at once instead of draining a live stream)
	src.append(1, 0)
	waitFor(t, func() bool { return good.Load() == 321 }, "bob to go on after alice was dropped")
	gone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, dead.Body)
		close(gone)
	}()
	select {
	case <-gone:
	case <-time.After(3 * time.Second):
		t.Fatal("the dead reader's connection was still being written to")
	}
	if r.h.Stats().SlowTotal != 0 {
		t.Fatalf("the fan-out dropped her (slow=%d); this oracle is about the write deadline", r.h.Stats().SlowTotal)
	}
	if r.h.Stats().DeadlineTotal != 1 {
		t.Fatalf("deadline closes = %d, want 1: the drop must be counted as the write deadline, not as a viewer that left", r.h.Stats().DeadlineTotal)
	}
}

// The bound itself, read back from the socket: once a stream is open, the
// server side of its connection carries SO_SNDBUF at the knob (Linux
// reports double what was set; either is far below the autotuned default).
// The dead-reader oracle above pins the deadline; this pins that the knob
// reached the kernel, which a 2.5 MiB loopback write does not distinguish.
func TestTheSendBufferKnobReachesTheSocket(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{SendBuffer: testSocketBuffer}, upstream.Config{}, src)
	var mu sync.Mutex
	conns := map[string]net.Conn{}
	mux := http.NewServeMux()
	r.h.Register(mux)
	r.server.Close()
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		mu.Lock()
		conns[c.RemoteAddr().String()] = c
		mu.Unlock()
		return TailConnContext(ctx, c)
	}
	srv.Start()
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/state/ns/events", nil)
	_ = ticket.SignRequest(req, r.mint("ns", "alice", time.Minute), nil, time.Now())
	var local string
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			local = c.LocalAddr().String()
		}
		return c, err
	}}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream: %d", resp.StatusCode)
	}
	mu.Lock()
	c := conns[local]
	mu.Unlock()
	tc, ok := c.(*net.TCPConn)
	if !ok {
		t.Fatalf("server conn is %T", c)
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var got int
	var gerr error
	_ = raw.Control(func(fd uintptr) { got, gerr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF) })
	if gerr != nil {
		t.Fatal(gerr)
	}
	if got > 2*testSocketBuffer {
		t.Fatalf("SO_SNDBUF on the stream's socket = %d, want at most %d: the knob did not reach the kernel", got, 2*testSocketBuffer)
	}
}

// forgetful is a resolver that remembers being told to forget.
type forgetful struct {
	mu     sync.Mutex
	forgot []string
}

func (f *forgetful) Resolve(context.Context, string, upstream.Credential) (string, error) {
	return "http://member", nil
}

func (f *forgetful) Forget(ns string) {
	f.mu.Lock()
	f.forgot = append(f.forgot, ns)
	f.mu.Unlock()
}

// S5: the member's moved is relayed as the member's own frame, head and
// all, and the resolver forgets the member so the next attach re-resolves.
// The real client acts on it exactly as against a member: it resumes at
// the head the member named when that is below its own position.
func TestAMovedIsRelayedAndTheMemberForgotten(t *testing.T) {
	src := &fakeSource{}
	head := int64(3)
	src.moved.Store(&head)
	pub, priv, _ := ed25519.GenerateKey(nil)
	res := &forgetful{}
	h, _ := New(Config{MaxDownstream: 4}, ticket.NewVerifier(pub, 30*time.Second), upstream.New(upstream.Config{MaxUpstreams: 4}, src), res)
	mux := http.NewServeMux()
	h.Register(mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	raw, _ := ticket.Mint(priv, ticket.Payload{Sub: "alice", User: "alice", Namespace: "ns", Verbs: []string{ticket.VerbRead}, Exp: time.Now().Add(time.Minute).Unix()})
	c := &client.Client{HTTP: &http.Client{Transport: signing{raw: raw, next: http.DefaultTransport}}}
	var ends []string
	at, err := c.Events(context.Background(), server.URL, "ns", client.EventsOptions{From: 9, OnEnd: func(event string, _ []byte) { ends = append(ends, event) }}, func(int64, []types.Record) error { return nil })
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(ends) != 1 || ends[0] != "moved" {
		t.Fatalf("the stream ended with %v, want the member's moved relayed", ends)
	}
	if at != 3 {
		t.Fatalf("the client resumes at %d, want the head the member named (3)", at)
	}
	res.mu.Lock()
	defer res.mu.Unlock()
	if len(res.forgot) != 1 || res.forgot[0] != "ns" {
		t.Fatalf("the resolver was told to forget %v, want [ns]", res.forgot)
	}
}

// cachedRoute is a resolver that keeps the old group's member until it is
// told to forget it, as the proxy's own resolver does.
type cachedRoute struct {
	forgetful
	stuck bool // the directory names the old member too
}

func (c *cachedRoute) Resolve(context.Context, string, upstream.Credential) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.forgot) == 0 || c.stuck {
		return "http://old", nil
	}
	return "http://new", nil
}

// movedSource refuses each tail at the old member, before it opens.
type movedSource struct{ *fakeSource }

func (m movedSource) Tail(ctx context.Context, member, namespace string, from int64, cred upstream.Credential, opened func(), fn func(int64, []types.Record) error) (int64, error) {
	if member == "http://old" {
		m.tails.Add(1)
		return from, &upstream.MovedError{}
	}
	return m.fakeSource.Tail(ctx, member, namespace, from, cred, opened, fn)
}

// A namespace that moved, with no stream open: the first viewer reaches the
// new group on its first try, not after the resolver's memory ends. When the
// directory's member refuses as well, the viewer's ticket is the old one, and
// it gets the answer that makes it take a new one.
func TestAMoveBeforeTheStreamOpensIsFollowed(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		src := &fakeSource{}
		src.append(3, 0)
		r := newRig(t, Config{}, upstream.Config{}, src)
		route := &cachedRoute{stuck: stuck}
		h, err := New(Config{MaxDownstream: 4, MaxLife: time.Second}, ticket.NewVerifier(r.pub, 30*time.Second),
			upstream.New(upstream.Config{MaxUpstreams: 4}, movedSource{src}), route)
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		h.Register(mux)
		server := httptest.NewServer(mux)
		defer server.Close()

		req, _ := http.NewRequest(http.MethodGet, server.URL+"/api/v1/state/ns/events?from=0", nil)
		if err := ticket.SignRequest(req, r.mint("ns", "alice", time.Minute), nil, time.Now()); err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		want, wantBody := http.StatusOK, `"i":2`
		if stuck {
			want, wantBody = http.StatusMisdirectedRequest, ticket.CodeWrongGroup
		}
		if resp.StatusCode != want || !strings.Contains(string(body), wantBody) {
			t.Errorf("stuck=%v: HTTP %d %s, want %d with %s", stuck, resp.StatusCode, body, want, wantBody)
		}
		if len(route.forgot) != 1 {
			t.Errorf("stuck=%v: forgot %v, want one time", stuck, route.forgot)
		}
	}
}

// oldTicket is a member that serves the open tail, and refuses the page of a
// viewer whose ticket names the group from before the move.
type oldTicket struct{ *fakeSource }

func (oldTicket) Page(context.Context, string, string, int64, int64, upstream.Credential, func(int64, []types.Record) error) error {
	return &upstream.MovedError{WrongGroup: true}
}

// A viewer with a ticket from before a move joins a stream that is open at
// the new group already. The status line is gone by then, so the last frame
// says that its ticket is the old one; without that word its client keeps the
// ticket, and each reconnect ends in the same way until the ticket ends.
func TestALateJoinerWithAnOldTicketIsToldSo(t *testing.T) {
	src := &fakeSource{}
	src.append(5, 0)
	r := newRig(t, Config{}, upstream.Config{}, src)
	h, err := New(Config{MaxDownstream: 8, MaxLife: 5 * time.Second}, ticket.NewVerifier(r.pub, 30*time.Second),
		upstream.New(upstream.Config{MaxUpstreams: 4}, oldTicket{src}), &forgetful{})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.Register(mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	get := func(ctx context.Context, who, from string) *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/state/ns/events?from="+from, nil)
		if err := ticket.SignRequest(req, r.mint("ns", who, time.Minute), nil, time.Now()); err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := get(ctx, "alice", "5") // answered, so the upstream is open and live at 5
	defer first.Body.Close()

	late := get(context.Background(), "bob", "0")
	defer late.Body.Close()
	body, err := io.ReadAll(late.Body)
	if err != nil {
		t.Fatal(err)
	}
	if late.StatusCode != http.StatusOK || !strings.Contains(string(body), "event: moved") || !strings.Contains(string(body), `"reason":"wrong_group"`) {
		t.Fatalf("HTTP %d, %q; want a moved frame that names wrong_group", late.StatusCode, body)
	}
}
