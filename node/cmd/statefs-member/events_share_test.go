package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

func TestTailReadMaxUsesTheSmallerCap(t *testing.T) {
	if got := tailReadMax(8<<20, 1<<20); got != 1<<20 {
		t.Fatalf("tail cap = %d, want 1 MiB", got)
	}
	if got := tailReadMax(1<<10, 1<<20); got != 1<<10 {
		t.Fatalf("read cap = %d, want 1 KiB", got)
	}
	if got := tailReadMax(8<<20, 0); got != 8<<20 {
		t.Fatalf("no tail cap = %d, want the read cap", got)
	}
}

func TestBudgetIdentityUsesTheUserId(t *testing.T) {
	id, tenant := budgetIdentity(ticket.Payload{User: "uid", Sub: "name", Tenant: "acme"})
	if id != "uid" || tenant != "acme" {
		t.Fatalf("identity = %s/%s, want uid/acme", id, tenant)
	}
	id, tenant = budgetIdentity(ticket.Payload{Sub: "name", Tenant: "acme"})
	if id != "name" || tenant != "acme" {
		t.Fatalf("identity = %s/%s, want name/acme", id, tenant)
	}
	id, tenant = budgetIdentity(ticket.Payload{})
	if id != "" || tenant != "" {
		t.Fatalf("open plane = %s/%s, want empty", id, tenant)
	}
}

func shareEngine(t *testing.T, budget, identityShare, tenantShare int64) *engine.Engine {
	t.Helper()
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.BlockLoadBudgetBytes = budget
	cfg.BlockLoadIdentityShareBytes = identityShare
	cfg.BlockLoadTenantShareBytes = tenantShare
	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func mintRead(t *testing.T, priv ed25519.PrivateKey, user, tenant, ns string) string {
	t.Helper()
	now := time.Now()
	raw, err := ticket.Mint(priv, ticket.Payload{
		User: user, Sub: user, Namespace: ns, Tenant: tenant,
		Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func openTail(t *testing.T, ctx context.Context, hc *http.Client, srvURL, ns, raw string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srvURL+"/api/v1/state/"+ns+"/events?from=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ticket.SignRequest(req, raw, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func errorCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	return out.Code
}

// One identity's unread tail fills its share. A second tail of that
// identity is refused while the member budget still has room. Another
// tenant's tail is served.
func TestBudgetSharesKeepTenantsApart(t *testing.T) {
	// The first tail still holds its charge. The identity share fits one
	// such row and not two. The member budget is larger, so the refusal
	// is the share.
	eng := shareEngine(t, 16<<20, 3<<20, 3<<20)
	if _, err := eng.Append(context.Background(), "a", []types.Record{{"pad": strings.Repeat("x", 2<<20)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Append(context.Background(), "b", []types.Record{{"pad": "parley"}}); err != nil {
		t.Fatal(err)
	}

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	ev := fastEvents()
	ev.WriteTimeout = 20 * time.Second
	ev.BatchBytes = 1 // one row, so the charge is this row and not a larger page
	srv, _, hc := eventsServerSmallBuffers(t, eng, newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{}), ev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	first := openTail(t, ctx, hc, srv.URL, "a", mintRead(t, priv, "alice", "acme", "a"))
	defer first.Body.Close()
	if first.StatusCode != http.StatusOK {
		t.Fatalf("alice's first tail: HTTP %d", first.StatusCode)
	}
	time.Sleep(500 * time.Millisecond)

	second := openTail(t, ctx, hc, srv.URL, "a", mintRead(t, priv, "alice", "acme", "a"))
	code := errorCode(t, second)
	if second.StatusCode != http.StatusServiceUnavailable || code != "over_memory_budget" {
		t.Fatalf("alice's second tail: HTTP %d code %q, want 503 over_memory_budget", second.StatusCode, code)
	}

	other := openTail(t, ctx, hc, srv.URL, "b", mintRead(t, priv, "bob", "other", "b"))
	defer other.Body.Close()
	if other.StatusCode != http.StatusOK {
		t.Fatalf("the other tenant: HTTP %d, want 200", other.StatusCode)
	}
	got := readEvents(t, other.Body, 1, 3*time.Second)
	for _, ev := range got {
		if ev.Event == "error" {
			t.Fatalf("the other tail got an error event: %s", ev.Data)
		}
	}
	if len(got) == 0 || got[0].Event != "rows" {
		t.Fatalf("the other tenant's events = %+v, want a rows event", got)
	}
}

// Rows under the 1 MiB cap stay in one event. This is the parley batch.
func TestAParleySizedBatchStaysOneEvent(t *testing.T) {
	eng := newEventsTestEngine(t)
	pad := strings.Repeat("x", 30<<10)
	recs := make([]types.Record, 4)
	for i := range recs {
		recs[i] = types.Record{"i": i, "pad": pad}
	}
	if _, err := eng.Append(context.Background(), "ns", recs); err != nil {
		t.Fatal(err)
	}
	ev := fastEvents()
	ev.Heartbeat = time.Hour
	srv, _ := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), ev)
	resp := openStream(t, context.Background(), srv, "/api/v1/state/ns/events", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	got := readEvents(t, resp.Body, 1, 3*time.Second)
	if len(got) == 0 || got[0].Event != "rows" {
		t.Fatalf("events = %+v, want one rows event", got)
	}
	_, n := rowsOf(t, got[0])
	if n != 4 {
		t.Fatalf("rows in the first event = %d, want 4 (the 1 MiB cap split a 120 KiB batch)", n)
	}
}

// A row larger than the cap is still delivered, alone. The stream continues.
func TestATailBatchKeepsOneHeavyRow(t *testing.T) {
	eng := newEventsTestEngine(t)
	pad := strings.Repeat("x", 700<<10)
	recs := make([]types.Record, 3)
	for i := range recs {
		recs[i] = types.Record{"i": i, "pad": pad}
	}
	if _, err := eng.Append(context.Background(), "ns", recs); err != nil {
		t.Fatal(err)
	}
	ev := fastEvents()
	ev.Heartbeat = time.Hour
	srv, _ := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), ev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := openStream(t, ctx, srv, "/api/v1/state/ns/events", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
	got := readEvents(t, resp.Body, 3, 5*time.Second)
	rows := 0
	for _, ev := range got {
		if ev.Event == "error" {
			t.Fatalf("the stream ended on a heavy row: %s", ev.Data)
		}
		if ev.Event != "rows" {
			continue
		}
		_, n := rowsOf(t, ev)
		if n != 1 {
			t.Fatalf("a heavy batch carried %d rows, want 1", n)
		}
		rows++
	}
	if rows != 3 {
		t.Fatalf("rows events = %d, want 3", rows)
	}
}

// An open tail that cannot take its next charge sends head and stays open.
// It does not send error. When the charge is free, the next rows arrive.
func TestAnOpenTailRetriesItsCharge(t *testing.T) {
	// The budget holds one charge and not two. The first tail still holds
	// its charge, the same shape as TestAHeldBatchStaysChargedUntilItIsFlushed.
	eng := shareEngine(t, 3<<20, 3<<20, 3<<20)
	pad := strings.Repeat("x", 2<<20)
	for _, ns := range []string{"open", "held"} {
		if _, err := eng.Append(context.Background(), ns, []types.Record{{"pad": pad}}); err != nil {
			t.Fatal(err)
		}
	}
	ev := fastEvents()
	ev.BatchBytes = 1
	ev.WriteTimeout = 2 * time.Second
	ev.Heartbeat = time.Hour
	ev.PollInterval = 20 * time.Millisecond
	ev.IdleMax = 40 * time.Millisecond
	srv, _, hc := eventsServerSmallBuffers(t, eng, newTicketGate(nil, nil, admission{}), ev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resp, err := hc.Get(srv.URL + "/api/v1/state/open/events?from=0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open tail: HTTP %d", resp.StatusCode)
	}
	incoming := collectSSE(resp.Body)
	if ev := waitEvent(t, incoming, 3*time.Second, func(ev sseEvent) bool { return ev.Event == "rows" }); ev.Event != "rows" {
		t.Fatalf("first event = %+v, want rows", ev)
	}

	held, err := hc.Get(srv.URL + "/api/v1/state/held/events?from=0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Body.Close()
	if held.StatusCode != http.StatusOK {
		t.Fatalf("held tail: HTTP %d", held.StatusCode)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := eng.Append(ctx, "open", []types.Record{{"pad": pad, "n": 2}}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	sawHead := false
	sawRows := false
	for time.Now().Before(deadline) && !sawRows {
		select {
		case ev, ok := <-incoming:
			if !ok {
				t.Fatal("the open stream ended while the budget was busy")
			}
			if ev.Event == "error" {
				t.Fatalf("an open tail ended: %s", ev.Data)
			}
			if ev.Event == "head" {
				sawHead = true
			}
			if ev.Event == "rows" {
				sawRows = true
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !sawHead {
		t.Fatal("the open tail did not send head while its charge was refused")
	}
	if !sawRows {
		t.Fatal("the open tail did not deliver the next rows after the charge was released")
	}
}

// The cap counts the marshalled body. One row that is over the cap is
// still returned. '<' stays one byte.
func TestTheBatchCapCountsMarshalledBytes(t *testing.T) {
	recs := []types.Record{
		{"p": strings.Repeat("<", 40)},
		{"p": strings.Repeat("<", 40)},
		{"p": strings.Repeat("<", 40)},
	}
	_, oneBody, err := fitTailBatch(0, recs[:1], 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(oneBody), `\u003c`) || !strings.Contains(string(oneBody), "<") {
		t.Fatalf("one row = %s", oneBody)
	}
	_, allBody, err := fitTailBatch(0, recs, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(allBody) <= len(oneBody) {
		t.Fatalf("three rows (%d) are not larger than one (%d)", len(allBody), len(oneBody))
	}
	got, gotBody, err := fitTailBatch(0, recs, int64(len(oneBody)))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("kept %d rows, want 1", len(got))
	}
	if len(gotBody) != len(oneBody) {
		t.Fatalf("body = %d bytes, want %d", len(gotBody), len(oneBody))
	}
	huge, hugeBody, err := fitTailBatch(0, recs[:1], 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(huge) != 1 || len(hugeBody) <= 8 {
		t.Fatalf("one heavy row = %d rows, %d bytes", len(huge), len(hugeBody))
	}
}

func TestATailBatchDoesNotEscapeHTML(t *testing.T) {
	eng := newEventsTestEngine(t)
	if _, err := eng.Append(context.Background(), "ns", []types.Record{{"p": "a<b"}}); err != nil {
		t.Fatal(err)
	}
	ev := fastEvents()
	ev.Heartbeat = time.Hour
	srv, _ := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), ev)
	resp := openStream(t, context.Background(), srv, "/api/v1/state/ns/events", nil)
	defer resp.Body.Close()
	got := readEvents(t, resp.Body, 1, 3*time.Second)
	if len(got) == 0 || got[0].Event != "rows" {
		t.Fatalf("events = %+v, want rows", got)
	}
	if strings.Contains(got[0].Data, `\u003c`) || !strings.Contains(got[0].Data, "<") {
		t.Fatalf("data = %s", got[0].Data)
	}
}

// A tail that is caught up does not wait on the share. There is nothing
// to charge.
func TestACaughtUpTailDoesNotWaitOnAFullShare(t *testing.T) {
	eng := shareEngine(t, 1000, 80, 80)
	if _, err := eng.Append(context.Background(), "ns", []types.Record{{"p": "x"}}); err != nil {
		t.Fatal(err)
	}
	res, _, release, err := readBatch(context.Background(), eng, "ns", 0, 10, 1000, "alice", "acme")
	if err != nil {
		t.Fatal(err)
	}
	release()
	hold, err := eng.AcquireTailBytes(80, "alice", "acme")
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	again, _, _, err := readBatch(context.Background(), eng, "ns", res.TotalRows, 10, 1000, "alice", "acme")
	if err != nil {
		t.Fatalf("caught up while the share is full: %v", err)
	}
	if len(again.Records) != 0 {
		t.Fatalf("records = %d, want 0", len(again.Records))
	}
}

// Rows are waiting and the share is full. The batch is refused.
func TestAFullShareRefusesAWaitingBatch(t *testing.T) {
	eng := shareEngine(t, 1000, 80, 1000)
	if _, err := eng.Append(context.Background(), "ns", []types.Record{{"p": "x"}}); err != nil {
		t.Fatal(err)
	}
	hold, err := eng.AcquireTailBytes(80, "alice", "acme")
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	_, _, _, err = readBatch(context.Background(), eng, "ns", 0, 10, 1000, "alice", "acme")
	if !errors.Is(err, engine.ErrOverMemoryBudget) {
		t.Fatalf("waiting batch = %v, want ErrOverMemoryBudget", err)
	}
}

// The charge held at the start of the loop is given back when the client
// is already gone.
func TestACancelledStreamReleasesItsBatch(t *testing.T) {
	eng := shareEngine(t, 1000, 100, 100)
	release, err := eng.AcquireTailBytes(80, "alice", "acme")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	st := &stream{
		w: rec, rc: http.NewResponseController(rec), eng: eng, ns: "ns",
		exp: time.Now().Add(time.Hour), primary: func() bool { return true }, ev: fastEvents(),
	}
	st.run(ctx, &types.ReadResult{TotalRows: 1, Records: []types.Record{{"p": "x"}}}, []byte(`{"p":"x"}`), release)
	if _, err := eng.AcquireTailBytes(80, "alice", "acme"); err != nil {
		t.Fatalf("the cancelled stream kept the charge: %v", err)
	}
}

// A tail that is waiting for its charge stops when its life ends. It does
// not keep the slot until the charge is free.
func TestAWaitingTailStopsWhenItsLifeEnds(t *testing.T) {
	eng := shareEngine(t, 3<<20, 3<<20, 3<<20)
	pad := strings.Repeat("x", 2<<20)
	for _, ns := range []string{"open", "held"} {
		if _, err := eng.Append(context.Background(), ns, []types.Record{{"pad": pad}}); err != nil {
			t.Fatal(err)
		}
	}
	ev := fastEvents()
	ev.BatchBytes = 1
	ev.WriteTimeout = 20 * time.Second
	ev.Heartbeat = time.Hour
	ev.PollInterval = 20 * time.Millisecond
	ev.IdleMax = 40 * time.Millisecond
	ev.MaxLife = 1200 * time.Millisecond
	srv, _, hc := eventsServerSmallBuffers(t, eng, newTicketGate(nil, nil, admission{}), ev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resp, err := hc.Get(srv.URL + "/api/v1/state/open/events?from=0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	incoming := collectSSE(resp.Body)
	if ev := waitEvent(t, incoming, 3*time.Second, func(ev sseEvent) bool { return ev.Event == "rows" }); ev.Event != "rows" {
		t.Fatalf("first event = %+v, want rows", ev)
	}

	held, err := hc.Get(srv.URL + "/api/v1/state/held/events?from=0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Body.Close()
	time.Sleep(200 * time.Millisecond)
	if _, err := eng.Append(ctx, "open", []types.Record{{"pad": pad, "n": 2}}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(4 * time.Second)
	sawExpired := false
	for time.Now().Before(deadline) && !sawExpired {
		select {
		case ev, ok := <-incoming:
			if !ok {
				t.Fatal("the stream ended without expired")
			}
			if ev.Event == "error" {
				t.Fatalf("the stream ended on an error: %s", ev.Data)
			}
			if ev.Event == "rows" {
				t.Fatalf("a row arrived after the life should have ended: %s", ev.Data)
			}
			if ev.Event == "expired" {
				sawExpired = true
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !sawExpired {
		t.Fatal("the waiting tail did not stop when its life ended")
	}
}

// The head sent while a charge is refused is the namespace head, not the
// position the client already holds.
func TestAWaitingTailSaysTheNamespaceHead(t *testing.T) {
	eng := shareEngine(t, 3<<20, 3<<20, 3<<20)
	pad := strings.Repeat("x", 2<<20)
	for _, ns := range []string{"open", "held"} {
		if _, err := eng.Append(context.Background(), ns, []types.Record{{"pad": pad}}); err != nil {
			t.Fatal(err)
		}
	}
	ev := fastEvents()
	ev.BatchBytes = 1
	ev.WriteTimeout = 20 * time.Second
	ev.Heartbeat = time.Hour
	ev.PollInterval = 20 * time.Millisecond
	ev.IdleMax = 40 * time.Millisecond
	srv, _, hc := eventsServerSmallBuffers(t, eng, newTicketGate(nil, nil, admission{}), ev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resp, err := hc.Get(srv.URL + "/api/v1/state/open/events?from=0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	incoming := collectSSE(resp.Body)
	if ev := waitEvent(t, incoming, 3*time.Second, func(ev sseEvent) bool { return ev.Event == "rows" }); ev.Event != "rows" {
		t.Fatalf("first event = %+v, want rows", ev)
	}

	held, err := hc.Get(srv.URL + "/api/v1/state/held/events?from=0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Body.Close()
	time.Sleep(200 * time.Millisecond)
	if _, err := eng.Append(ctx, "open", []types.Record{{"pad": pad, "n": 2}}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case ev, ok := <-incoming:
			if !ok {
				t.Fatal("the stream ended while the charge was refused")
			}
			if ev.Event == "error" {
				t.Fatalf("the stream ended: %s", ev.Data)
			}
			if ev.Event != "head" {
				continue
			}
			var d struct {
				Head int64 `json:"head"`
			}
			if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
				t.Fatal(err)
			}
			if d.Head != 2 {
				t.Fatalf("head = %d, want 2", d.Head)
			}
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("the waiting tail sent no head")
}

func collectSSE(body io.Reader) <-chan sseEvent {
	out := make(chan sseEvent, 32)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(body)
		sc.Buffer(make([]byte, 64<<10), 8<<20)
		var cur sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if cur.Event != "" {
					out <- cur
					cur = sseEvent{}
				}
			case strings.HasPrefix(line, "event: "):
				cur.Event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.Data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	return out
}

func waitEvent(t *testing.T, in <-chan sseEvent, timeout time.Duration, match func(sseEvent) bool) sseEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev, ok := <-in:
			if !ok {
				t.Fatal("stream closed")
			}
			if ev.Event == "error" {
				t.Fatalf("error event: %s", ev.Data)
			}
			if match(ev) {
				return ev
			}
		case <-deadline:
			t.Fatal("timed out waiting for an event")
			return sseEvent{}
		}
	}
}
