package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// A tail charges the engine's read budget for the bytes a batch actually
// holds, not for READ_MAX_BYTES. On a member whose block-load budget is
// smaller than READ_MAX_BYTES (64 KiB here against the 8 MiB default), the
// old charge could never be satisfied and every tail ended before its first
// row; a ~2 KB batch must stream.
func TestABatchIsChargedForItsOwnBytesNotTheReadCap(t *testing.T) {
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.BlockLoadBudgetBytes = 64 << 10
	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	appendRows(t, eng, "ns", 0, 20)

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	srv, _ := eventsServer(t, eng, newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{}), fastEvents())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	now := time.Now()
	raw, err := ticket.Mint(priv, ticket.Payload{
		User: "u", Sub: "u", Namespace: "ns", Tenant: "t",
		Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/state/ns/events?from=0", nil)
	if err := ticket.SignRequest(req, raw, nil, now); err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d: a 64 KiB budget refused a tail before its first row (the charge is still READ_MAX_BYTES)", resp.StatusCode)
	}

	rows := 0
	for _, ev := range readEvents(t, resp.Body, 3, 5*time.Second) {
		if ev.Event == "rows" {
			rows++
		}
		if ev.Event == "error" {
			t.Fatalf("error event on a 64 KiB budget: %s", ev.Data)
		}
	}
	if rows == 0 {
		t.Fatal("no rows event arrived: the batch was not affordable under its own size")
	}
}

// A batch is charged from the moment it is read until it is flushed. With a
// budget that holds one large batch but not two, a stream whose reader has
// stopped reading (its write is blocked, its batch still held) must keep the
// second stream's batch from being afforded: the second tail is refused
// before its first row. A charge released before the write would let it in.
func TestAHeldBatchStaysChargedUntilItIsFlushed(t *testing.T) {
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	// 256 rows × 8 KiB ≈ 2 MiB per batch; the budget holds one and a half.
	cfg.BlockLoadBudgetBytes = 3 << 20
	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	big := strings.Repeat("x", 8<<10)
	var recs []types.Record
	for i := 0; i < 256; i++ {
		recs = append(recs, types.Record{"i": i, "pad": big})
	}
	if _, err := eng.Append(context.Background(), "ns", recs); err != nil {
		t.Fatal(err)
	}

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	ev := fastEvents()
	ev.WriteTimeout = 20 * time.Second // the stalled write must outlive the second open
	// BatchBytes is above this page, so the cap does not split it.
	ev.BatchBytes = 8 << 20
	// Small socket buffers on both ends, or Linux absorbs the whole 2 MiB
	// frame and the first tail's write never blocks (events_socket_test.go).
	srv, _, hc := eventsServerSmallBuffers(t, eng, newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{}), ev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	open := func() *http.Response {
		t.Helper()
		now := time.Now()
		raw, err := ticket.Mint(priv, ticket.Payload{
			User: "u", Sub: "u", Namespace: "ns", Tenant: "t",
			Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/state/ns/events?from=0", nil)
		if err := ticket.SignRequest(req, raw, nil, now); err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// The first tail never reads its body: the 2 MiB frame blocks in the
	// write once the socket buffers fill, and the batch stays held.
	stalled := open()
	defer stalled.Body.Close()
	if stalled.StatusCode != http.StatusOK {
		t.Fatalf("first tail: HTTP %d", stalled.StatusCode)
	}
	time.Sleep(500 * time.Millisecond)

	second := open()
	defer second.Body.Close()
	if second.StatusCode == http.StatusOK {
		t.Fatal("the second tail was admitted while the first still held its batch: the charge was released before the flush")
	}
	t.Logf("second tail refused with HTTP %d while the first holds its batch", second.StatusCode)
}
