package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/wal"
)

// sealGate blocks the background sealer (via the beforeSeal hook) until released,
// so a test can deterministically hold segments in the SEALING/pending state.
// After release(), all current and future seals proceed.
type sealGate struct{ ch chan struct{} }

func newSealGate() *sealGate { return &sealGate{ch: make(chan struct{})} }
func (g *sealGate) block()   { <-g.ch }
func (g *sealGate) release() {
	select {
	case <-g.ch: // already closed
	default:
		close(g.ch)
	}
}

// makeWALFile writes a standalone WAL file (header + n records) for namespace ns
// at the given rowStart, simulating a segment left on disk by a prior run.
func makeWALFile(t *testing.T, dir, ns string, rowStart, n int) {
	t.Helper()
	walDir := filepath.Join(dir, "blocks", ns, "wal")
	if err := os.MkdirAll(walDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(walDir, fmt.Sprintf("%020d.wal", rowStart))
	w, err := wal.Create(path, ns, int64(rowStart), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(makeRecs(rowStart, n)); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// A-T1: rotation is non-blocking — the rotating Append returns and the rows are
// readable from the memtable while the seal is still pending (gated).
func TestWALRotationIsAsync(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 50
	cfg.MaxPendingSegments = 100
	e := openEngine(t, cfg)
	g := newSealGate()
	e.beforeSeal = g.block
	defer e.Close()
	defer g.release()
	ctx := context.Background()

	// 60 rows in one batch crosses the 50-row cap → the segment is frozen and handed
	// to the (gated) sealer. One Append never splits across segments (E19).
	if _, err := e.Append(ctx, "ns", makeRecs(0, 60)); err != nil {
		t.Fatal(err)
	}
	if sealed, _ := e.manifest.GetNamespaceRowCount(ctx, "ns"); sealed != 0 {
		t.Fatalf("seal must be async (sealer gated), sealed=%d", sealed)
	}
	// All 60 rows readable from the frozen segment's memtable despite no block yet.
	if rc, _ := e.GetNamespaceRowCount(ctx, "ns"); rc != 60 {
		t.Fatalf("logical row count %d != 60", rc)
	}
	assertContiguous(t, readAll(t, e, "ns", 60), 0)

	g.release()
	waitForSealed(t, e, "ns", 60)
	assertContiguous(t, readAll(t, e, "ns", 60), 0)
}

// A-T2/A-T3: several segments SEALING at once; reads span sealed + multiple
// pending + active with contiguous, gap-free indices.
func TestWALMultiPendingReadAcrossSegments(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 20
	cfg.MaxPendingSegments = 100 // don't backpressure while we accumulate pending
	e := openEngine(t, cfg)
	g := newSealGate()
	e.beforeSeal = g.block
	defer e.Close()
	defer g.release()
	ctx := context.Background()

	// Five 20-row batches → five rotations → five frozen segments held pending.
	for i := 0; i < 5; i++ {
		if _, err := e.Append(ctx, "ns", makeRecs(i*20, 20)); err != nil {
			t.Fatal(err)
		}
	}
	if pending := len(e.loadView("ns").pending); pending != 5 {
		t.Fatalf("expected 5 pending SEALING segments, got %d", pending)
	}
	if sealed, _ := e.manifest.GetNamespaceRowCount(ctx, "ns"); sealed != 0 {
		t.Fatalf("nothing should be sealed yet (gated), sealed=%d", sealed)
	}
	// Read the whole 100-row range — served entirely from the pending memtables.
	assertContiguous(t, readAll(t, e, "ns", 100), 0)
	// A sub-range spanning several pending segments.
	res, err := e.Read(ctx, "ns", 35, 40)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Records) != 40 {
		t.Fatalf("want 40 rows [35,75), got %d", len(res.Records))
	}
	assertContiguous(t, res.Records, 35)

	// Release: all five drain (in order); reads now span sealed blocks + active.
	g.release()
	waitForSealed(t, e, "ns", 100)
	assertContiguous(t, readAll(t, e, "ns", 100), 0)
}

// A-T4: MaxPendingSegments backpressure — a rotating Append blocks once the
// SEALING backlog is at the cap, and resumes when the sealer drains one.
func TestWALBackpressureBlocksAtCap(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 20
	cfg.MaxPendingSegments = 2
	e := openEngine(t, cfg)
	g := newSealGate()
	e.beforeSeal = g.block
	defer e.Close()
	defer g.release()
	ctx := context.Background()

	// First rotation: pending=1 (< cap=2); the async sealer is gated on it.
	if _, err := e.Append(ctx, "ns", makeRecs(0, 20)); err != nil {
		t.Fatal(err)
	}

	// The second rotating Append brings pending to the cap → inline backpressure
	// seals the head synchronously, which blocks on the gated sealer. So this Append
	// must not return until the sealer is released.
	done := make(chan error, 1)
	go func() { _, err := e.Append(ctx, "ns", makeRecs(20, 20)); done <- err }()

	select {
	case <-done:
		t.Fatal("Append should have blocked at MaxPendingSegments cap (inline backpressure)")
	case <-time.After(250 * time.Millisecond):
		// expected: blocked in inline backpressure seal
	}

	g.release() // sealer drains → inline seal proceeds → blocked Append returns
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unblocked Append errored: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Append still blocked after releasing the sealer")
	}
	waitForSealed(t, e, "ns", 40)
	assertContiguous(t, readAll(t, e, "ns", 40), 0)
}

// A-T5: crash recovery rebuilds multiple WALs per namespace (several pending +
// one active), re-enqueues the pending ones, and serves every row contiguously.
func TestWALRecoveryMultipleWALs(t *testing.T) {
	dir := t.TempDir()
	cfg := walConfig(dir)

	// Three segments left on disk, none sealed in the manifest: [0,100) [100,200)
	// [200,250). Recovery resumes the highest (200) as ACTIVE; 0 and 100 are frozen
	// pending segments re-enqueued for sealing.
	makeWALFile(t, dir, "ns", 0, 100)
	makeWALFile(t, dir, "ns", 100, 100)
	makeWALFile(t, dir, "ns", 200, 50)

	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// The two pending segments seal asynchronously to 200 sealed rows.
	waitForSealed(t, e, "ns", 200)
	if rc, _ := e.GetNamespaceRowCount(ctx, "ns"); rc != 250 {
		t.Fatalf("recovered logical row count %d != 250", rc)
	}
	assertContiguous(t, readAll(t, e, "ns", 250), 0)

	// Assert the recovered SHAPE, not just the totals: the highest-rowStart segment
	// (200) resumed as ACTIVE and the earlier two sealed in FIFO order into
	// contiguous blocks [0,99] and [100,199].
	if active := e.loadView("ns").activeOrNil(); active == nil || active.rowStart != 200 {
		t.Fatalf("recovered active should be rowStart 200, got %+v", active)
	}
	if pending := len(e.loadView("ns").pending); pending != 0 {
		t.Fatalf("pending should have drained, got %d", pending)
	}
	blocks, err := e.manifest.ListBlocks(ctx, "ns")
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 {
		t.Fatalf("expected 2 sealed blocks, got %d", len(blocks))
	}
	for _, b := range blocks {
		if !((b.RowStart == 0 && b.RowEnd == 99) || (b.RowStart == 100 && b.RowEnd == 199)) {
			t.Fatalf("non-contiguous/unexpected block range [%d,%d]", b.RowStart, b.RowEnd)
		}
	}

	// The recovered active segment (rowStart 200) accepts further appends.
	if _, err := e.Append(ctx, "ns", makeRecs(250, 10)); err != nil {
		t.Fatalf("append after recovery: %v", err)
	}
	assertContiguous(t, readAll(t, e, "ns", 260), 0)
}

// --- Performance (A-P1, A-P2) ---------------------------------------------

// BenchmarkWALAppendWithRotation measures append latency with frequent rotation;
// because the seal is async, the per-append cost should reflect WAL fsync +
// memtable insert, not the Parquet write.
func BenchmarkWALAppendWithRotation(b *testing.B) {
	cfg := walConfig(b.TempDir())
	cfg.MaxRowsPerFile = 1000
	cfg.MaxPendingSegments = 64
	e, err := NewEngine(cfg, testLogger())
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()
	batch := makeRecs(0, 10)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.Append(ctx, "ns", batch); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkWALReadTail measures read latency served entirely from the unsealed
// memtable (no Parquet decode).
func BenchmarkWALReadTail(b *testing.B) {
	cfg := walConfig(b.TempDir())
	cfg.MaxRowsPerFile = 1_000_000 // keep everything in the tail
	e, err := NewEngine(cfg, testLogger())
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()
	if _, err := e.Append(ctx, "ns", makeRecs(0, 10_000)); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.Read(ctx, "ns", 0, 1000); err != nil {
			b.Fatal(err)
		}
	}
}

// Recovery skips an unreadable WAL (bad magic) and still recovers the good ones.
func TestWALRecoverySkipsUnreadable(t *testing.T) {
	dir := t.TempDir()
	cfg := walConfig(dir)
	makeWALFile(t, dir, "ns", 0, 40)

	// A garbage file in the same wal dir: recovery must log+skip it, not crash.
	bad := filepath.Join(dir, "blocks", "ns", "wal", "99999999999999999999.wal")
	if err := os.WriteFile(bad, []byte("not a real wal file at all"), 0o644); err != nil {
		t.Fatal(err)
	}

	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()
	if rc, _ := e.GetNamespaceRowCount(ctx, "ns"); rc != 40 {
		t.Fatalf("recovered row count %d != 40", rc)
	}
	assertContiguous(t, readAll(t, e, "ns", 40), 0)
	if _, err := os.Stat(bad); err != nil {
		t.Fatalf("unreadable wal should be left in place, stat err=%v", err)
	}
}

// Recovery removes a header-only WAL (crash before the first record acked).
func TestWALRecoveryEmptyWAL(t *testing.T) {
	dir := t.TempDir()
	cfg := walConfig(dir)
	walDirPath := filepath.Join(dir, "blocks", "ns", "wal")
	if err := os.MkdirAll(walDirPath, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(walDirPath, "00000000000000000000.wal")
	w, err := wal.Create(p, "ns", 0, 0) // header only, no records
	if err != nil {
		t.Fatal(err)
	}
	w.Close()

	e := openEngine(t, cfg)
	defer e.Close()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("empty wal should have been deleted, stat err=%v", err)
	}
}
