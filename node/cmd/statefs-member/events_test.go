package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// sseEvent is one parsed server-sent event.
type sseEvent struct {
	Event string
	ID    string
	Data  string
}

// readEvents parses the stream until n events, the timeout, or EOF.
func readEvents(t *testing.T, body io.Reader, n int, timeout time.Duration) []sseEvent {
	t.Helper()
	out := make(chan sseEvent, 64)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(body)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		var cur sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if cur.Event != "" {
					out <- cur
				}
				cur = sseEvent{}
			case strings.HasPrefix(line, "event: "):
				cur.Event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				cur.ID = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				cur.Data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	var got []sseEvent
	deadline := time.After(timeout)
	for len(got) < n {
		select {
		case ev, ok := <-out:
			if !ok {
				return got
			}
			got = append(got, ev)
		case <-deadline:
			return got
		}
	}
	return got
}

// newEventsTestEngine is the member's engine shape: WAL on, as main.go sets
// it, so rows live in the active segment and the head is the view's.
func newEventsTestEngine(t *testing.T) *engine.Engine {
	t.Helper()
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func eventsServer(t *testing.T, eng *engine.Engine, gate ticketGate, ev eventsCaps) (*httptest.Server, *streamSlots) {
	t.Helper()
	mux := http.NewServeMux()
	caps := defaultTestCaps()
	registerStateRoutes(mux, newCapsTestMember(t, eng), eng, gate, caps, &node.ReadMeter{})
	slots := registerEventsRoute(mux, eng, gate, caps, ev, &node.ReadMeter{}, func() bool { return true })
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ConnContext = TailConnContext
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, slots
}

func fastEvents() eventsCaps {
	ev := defaultEventsCaps()
	ev.Heartbeat = 150 * time.Millisecond
	return ev
}

func openStream(t *testing.T, ctx context.Context, srv *httptest.Server, path string, headers map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	return resp
}

func appendRows(t *testing.T, eng *engine.Engine, ns string, from, n int) {
	t.Helper()
	recs := make([]types.Record, n)
	for i := range recs {
		recs[i] = types.Record{"i": int64(from + i)}
	}
	if _, err := eng.Append(context.Background(), ns, recs); err != nil {
		t.Fatal(err)
	}
}

func rowsOf(t *testing.T, ev sseEvent) (offset int64, n int) {
	t.Helper()
	var d struct {
		Offset  int64            `json:"offset"`
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
		t.Fatalf("rows data %q: %v", ev.Data, err)
	}
	return d.Offset, len(d.Records)
}

// TestEventsShipsRowsFromThePositionAsked — I-1 on catch-up and on live rows.
func TestEventsShipsRowsFromThePositionAsked(t *testing.T) {
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 5)
	srv, _ := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), fastEvents())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := openStream(t, ctx, srv, "/api/v1/state/ns/events?from=2", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("open: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	go func() { time.Sleep(100 * time.Millisecond); appendRows(t, eng, "ns", 5, 2) }()
	var evs []sseEvent
	for _, ev := range readEvents(t, resp.Body, 6, 5*time.Second) {
		if ev.Event == "rows" { // heartbeats may interleave; they carry no rows
			evs = append(evs, ev)
		}
	}
	if len(evs) < 2 {
		t.Fatalf("rows events = %+v, want two", evs)
	}
	if off, n := rowsOf(t, evs[0]); off != 2 || n != 3 || evs[0].ID != "5" {
		t.Fatalf("catch-up: offset %d n %d id %s, want 2 3 5", off, n, evs[0].ID)
	}
	if off, n := rowsOf(t, evs[1]); off != 5 || n != 2 || evs[1].ID != "7" {
		t.Fatalf("live: offset %d n %d id %s, want 5 2 7", off, n, evs[1].ID)
	}
}

// TestEventsResumesExactlyFromLastEventID — I-1 across a reconnect with a row appended in the gap.
func TestEventsResumesExactlyFromLastEventID(t *testing.T) {
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 4)
	srv, _ := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), fastEvents())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	appendRows(t, eng, "ns", 4, 1) // the gap
	resp := openStream(t, ctx, srv, "/api/v1/state/ns/events?from=0", map[string]string{"Last-Event-ID": "3"})
	defer resp.Body.Close()
	evs := readEvents(t, resp.Body, 1, 3*time.Second)
	if len(evs) != 1 || evs[0].Event != "rows" {
		t.Fatalf("events = %+v", evs)
	}
	if off, n := rowsOf(t, evs[0]); off != 3 || n != 2 || evs[0].ID != "5" {
		t.Fatalf("resume: offset %d n %d id %s, want 3 2 5 (Last-Event-ID wins over from)", off, n, evs[0].ID)
	}
}

// TestEventsRefusesWithoutAReadTicket — 401 before any byte; a ticket for another namespace is refused too.
func TestEventsRefusesWithoutAReadTicket(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 1)
	srv, _ := eventsServer(t, eng, newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{}), fastEvents())

	resp := openStream(t, context.Background(), srv, "/api/v1/state/ns/events", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("no ticket: %d %s, want 401 json", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	now := time.Now()
	raw, _ := ticket.Mint(priv, ticket.Payload{User: "u", Sub: "u", Namespace: "other", Tenant: "t", Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/state/ns/events", nil)
	_ = ticket.SignRequest(req, raw, nil, now)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("another namespace's ticket: %d, want 401", resp.StatusCode)
	}
}

// TestEventsEndsAtTicketExpiry — I-2: the stream emits `expired` and closes at Exp.
func TestEventsEndsAtTicketExpiry(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 1)
	srv, slots := eventsServer(t, eng, newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{}), fastEvents())
	now := time.Now()
	exp := now.Add(1500 * time.Millisecond)
	raw, _ := ticket.Mint(priv, ticket.Payload{User: "u", Sub: "u", Namespace: "ns", Tenant: "t", Verbs: []string{ticket.VerbRead}, Exp: exp.Unix() + 1})
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/state/ns/events", nil)
	_ = ticket.SignRequest(req, raw, nil, now)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	evs := readEvents(t, resp.Body, 8, 6*time.Second)
	last := evs[len(evs)-1]
	if last.Event != "expired" {
		t.Fatalf("stream did not end with expired: %+v", evs)
	}
	if _, err := resp.Body.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("a byte after expired: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for slots.open() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if slots.open() != 0 {
		t.Fatalf("slot still held after expiry: %d", slots.open())
	}
}

// TestEventsRefusesPastTheStreamCap — I-3: 503 + Retry-After at the cap; the slot is freed when a stream ends.
func TestEventsRefusesPastTheStreamCap(t *testing.T) {
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 1)
	ev := fastEvents()
	ev.MaxStreams = 1
	srv, _ := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), ev)
	ctx1, cancel1 := context.WithCancel(context.Background())
	first := openStream(t, ctx1, srv, "/api/v1/state/ns/events", nil)
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first: %d", first.StatusCode)
	}

	second := openStream(t, context.Background(), srv, "/api/v1/state/ns/events", nil)
	second.Body.Close()
	if second.StatusCode != http.StatusServiceUnavailable || second.Header.Get("Retry-After") == "" {
		t.Fatalf("second at the cap: %d Retry-After=%q, want 503 with Retry-After", second.StatusCode, second.Header.Get("Retry-After"))
	}

	cancel1()
	first.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		third := openStream(t, context.Background(), srv, "/api/v1/state/ns/events", nil)
		code := third.StatusCode
		third.Body.Close()
		if code == http.StatusOK {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the slot was not freed after the first stream ended")
}

// TestASlowReaderIsClosedNotBuffered — I-5: a reader that stops reading is
// dropped at the write deadline and its slot freed; nothing accumulates.
func TestASlowReaderIsClosedNotBuffered(t *testing.T) {
	eng := newEventsTestEngine(t)
	big := strings.Repeat("x", 4096)
	recs := make([]types.Record, 500)
	for i := range recs {
		recs[i] = types.Record{"i": int64(i), "pad": big}
	}
	if _, err := eng.Append(context.Background(), "ns", recs); err != nil {
		t.Fatal(err)
	}
	ev := fastEvents()
	ev.WriteTimeout = 300 * time.Millisecond
	ev.MaxStreams = 1
	// Small socket buffers on both ends: on Linux the kernel would otherwise
	// absorb megabytes and the write would never block (events_socket_test.go).
	srv, slots, hc := eventsServerSmallBuffers(t, eng, newTicketGate(nil, nil, admission{}), ev)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/api/v1/state/ns/events", nil)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	// Never read the body: the (small) kernel buffers fill, the next write
	// blocks, and the deadline must close the connection server-side.
	deadline := time.Now().Add(10 * time.Second)
	for slots.open() != 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	held := slots.open()
	resp.Body.Close()
	if held != 0 {
		t.Fatalf("a reader that never reads still holds a stream slot after %v", 10*time.Second)
	}
}

// TestAnIdleStreamHeartbeats — rule 3: a `head` event at least every heartbeat while idle.
func TestAnIdleStreamHeartbeats(t *testing.T) {
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 2)
	srv, _ := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), fastEvents())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := openStream(t, ctx, srv, "/api/v1/state/ns/events?from=2", nil)
	defer resp.Body.Close()
	evs := readEvents(t, resp.Body, 2, 3*time.Second)
	if len(evs) < 2 || evs[0].Event != "head" || evs[1].Event != "head" {
		t.Fatalf("idle stream events = %+v, want head heartbeats", evs)
	}
	var d struct{ Head int64 }
	_ = json.Unmarshal([]byte(evs[0].Data), &d)
	if d.Head != 2 {
		t.Fatalf("head = %d, want 2", d.Head)
	}
}

// TestTheRouteIsAbsentWhenDisabled — I-6: MaxStreams 0 leaves the path a 404; the paged read is untouched.
func TestTheRouteIsAbsentWhenDisabled(t *testing.T) {
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 1)
	ev := fastEvents()
	ev.MaxStreams = 0
	srv, slots := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), ev)
	if slots != nil {
		t.Fatal("slots allocated for a disabled route")
	}
	resp := openStream(t, context.Background(), srv, "/api/v1/state/ns/events", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled route: %d, want 404", resp.StatusCode)
	}
	resp = openStream(t, context.Background(), srv, "/api/v1/state/ns?offset=0&limit=10", nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"total_rows":1`) {
		t.Fatalf("paged read with the route disabled: %d %s", resp.StatusCode, body)
	}
	_ = fmt.Sprint() // keep fmt for the file's other helpers
}

// A truncated namespace answers `moved` WITH its head, so a client that
// is past it knows the only position that can work. Without the head it
// resumes at the same impossible place and is told `moved` again — a
// reconnect loop against a member answering correctly every time.
func TestMovedCarriesTheHead(t *testing.T) {
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 3)
	srv, _ := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), fastEvents())

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// A position past the head is what a client holds after a truncation.
	resp := openStream(t, ctx, srv, "/api/v1/state/ns/events?from=900", nil)
	defer resp.Body.Close()

	for _, e := range readEvents(t, resp.Body, 5, 5*time.Second) {
		if e.Event != "moved" {
			continue
		}

		var where struct {
			Reason string `json:"reason"`
			Head   *int64 `json:"head"`
		}
		if err := json.Unmarshal([]byte(e.Data), &where); err != nil {
			t.Fatalf("moved data: %v (%q)", err, e.Data)
		}

		if where.Head == nil {
			t.Fatalf("moved carried no head: %q — a client cannot resume anywhere but the position it was refused for", e.Data)
		}

		if *where.Head != 3 {
			t.Fatalf("moved said head %d, want the namespace's 3", *where.Head)
		}

		return
	}

	t.Fatal("no moved event for a position past the head")
}
