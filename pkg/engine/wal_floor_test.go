package engine

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

// B-T2/B-T4: under wal-floor, frozen segments are evicted to pread once resident
// bytes exceed the floor, resident stays ≤ floor, and reads spanning resident +
// evicted segments are correct and contiguous.
func TestWALFloorEvictsAndReadsViaPread(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 20
	cfg.MaxPendingSegments = 100
	cfg.MemtableMode = "wal-floor"
	cfg.InMemTailMaxBytes = 1500
	cfg.WALIndexStride = 4
	e := openEngine(t, cfg)
	g := newSealGate()
	e.beforeSeal = g.block // hold segments pending so they can be evicted
	defer e.Close()
	defer g.release()
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		if _, err := e.Append(ctx, "ns", makeRecs(i*20, 20)); err != nil {
			t.Fatal(err)
		}
	}

	v := e.loadView("ns")
	evicted := 0
	for _, s := range v.pending {
		if s.isEvicted() {
			evicted++
		}
	}
	if evicted == 0 {
		t.Fatal("wal-floor: expected some evicted segments, got 0")
	}
	var resident int64
	for _, s := range v.allSegments() {
		resident += s.bytes()
	}
	if resident > cfg.InMemTailMaxBytes {
		t.Fatalf("resident bytes %d exceed the floor %d", resident, cfg.InMemTailMaxBytes)
	}

	// Reads span resident memtables AND evicted (pread) segments — all contiguous.
	assertContiguous(t, readAll(t, e, "ns", 100), 0)
	res, err := e.Read(ctx, "ns", 37, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Records) != 30 {
		t.Fatalf("want 30 rows [37,67), got %d", len(res.Records))
	}
	assertContiguous(t, res.Records, 37)

	// Releasing the sealer drains everything (sealing reads evicted segments via pread).
	g.release()
	waitForSealed(t, e, "ns", 100)
	assertContiguous(t, readAll(t, e, "ns", 100), 0)
}

// B-T1: wal-floor and memory modes return identical rows for the same workload.
func TestWALFloorMatchesMemoryMode(t *testing.T) {
	run := func(mode string) []int64 {
		cfg := walConfig(t.TempDir())
		cfg.MaxRowsPerFile = 15
		cfg.MaxPendingSegments = 100
		cfg.MemtableMode = mode
		cfg.InMemTailMaxBytes = 400
		cfg.WALIndexStride = 3
		e := openEngine(t, cfg)
		g := newSealGate()
		e.beforeSeal = g.block
		defer e.Close()
		defer g.release()
		ctx := context.Background()
		for i := 0; i < 6; i++ {
			if _, err := e.Append(ctx, "ns", makeRecs(i*15, 15)); err != nil {
				t.Fatal(err)
			}
		}
		recs := readAll(t, e, "ns", 90)
		out := make([]int64, len(recs))
		for i, r := range recs {
			out[i] = r["i"].(int64)
		}
		return out
	}
	mem := run("memory")
	floor := run("wal-floor")
	if len(mem) != len(floor) {
		t.Fatalf("row count mismatch: memory=%d wal-floor=%d", len(mem), len(floor))
	}
	for i := range mem {
		if mem[i] != floor[i] {
			t.Fatalf("row %d differs: memory=%d wal-floor=%d", i, mem[i], floor[i])
		}
	}
	if len(floor) != 90 {
		t.Fatalf("want 90 rows, got %d", len(floor))
	}
}

// B-T3: recovery rebuilds the offset index (via OpenReader) and serves recovered,
// evicted segments via pread.
func TestWALFloorRecovery(t *testing.T) {
	dir := t.TempDir()
	cfg := walConfig(dir)
	cfg.MemtableMode = "wal-floor"
	cfg.InMemTailMaxBytes = 600
	cfg.WALIndexStride = 4

	// Three segments on disk; recovery resumes the highest as active and evicts the
	// earlier (frozen) ones under the floor before they seal.
	makeWALFile(t, dir, "ns", 0, 40)
	makeWALFile(t, dir, "ns", 40, 40)
	makeWALFile(t, dir, "ns", 80, 20)

	// Recovery (inside NewEngine) rebuilds the segments and runs enforceFloor, which
	// evicts the frozen ones to pread readers (OpenReader rebuilds the offset index).
	// The sealer then drains them — sealing reads each evicted segment via pread.
	// Reads are correct and contiguous throughout (no gate to avoid racing the
	// in-construction recovery seals).
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	assertContiguous(t, readAll(t, e, "ns", 100), 0)
	if rc, _ := e.GetNamespaceRowCount(ctx, "ns"); rc != 100 {
		t.Fatalf("recovered row count %d != 100", rc)
	}
	waitForSealed(t, e, "ns", 80)
	assertContiguous(t, readAll(t, e, "ns", 100), 0)
}

// B-P1: read latency from an evicted (pread) tail.
func BenchmarkWALFloorPreadRead(b *testing.B) {
	cfg := walConfig(b.TempDir())
	cfg.MaxRowsPerFile = 5000
	cfg.MaxPendingSegments = 100
	cfg.MemtableMode = "wal-floor"
	cfg.InMemTailMaxBytes = 1 // force eviction of every frozen segment
	cfg.WALIndexStride = 256
	e, err := NewEngine(cfg, testLogger())
	if err != nil {
		b.Fatal(err)
	}
	g := newSealGate()
	e.beforeSeal = g.block
	defer e.Close()
	defer g.release()
	ctx := context.Background()
	// One full segment (5000 rows) → rotates → evicted; a second append keeps a
	// fresh active so the first is frozen+evicted.
	if _, err := e.Append(ctx, "ns", makeRecs(0, 5000)); err != nil {
		b.Fatal(err)
	}
	if _, err := e.Append(ctx, "ns", makeRecs(5000, 1)); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.Read(ctx, "ns", 1000, 200); err != nil { // served via pread
			b.Fatal(err)
		}
	}
}

// Concurrent reads while appends drive rotation → eviction → seal → retire (which
// closes pread readers). Exercises the read-vs-closeReader path under -race.
func TestWALFloorConcurrentReadEvictSeal(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 25
	cfg.MaxPendingSegments = 100
	cfg.MemtableMode = "wal-floor"
	cfg.InMemTailMaxBytes = 800 // small floor → frequent eviction
	cfg.WALIndexStride = 5
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	const batches, bs = 80, 10
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < batches; i++ {
			if _, err := e.Append(ctx, "ns", makeRecs(i*bs, bs)); err != nil {
				t.Errorf("append: %v", err)
				return
			}
		}
	}()
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 150; i++ {
				res, err := e.Read(ctx, "ns", 0, 1_000_000)
				if err != nil {
					t.Errorf("read: %v", err)
					return
				}
				assertContiguous(t, res.Records, 0)
			}
		}()
	}
	wg.Wait()
	assertContiguous(t, readAll(t, e, "ns", batches*bs), 0)
}

// Deterministic guard for the evicted⇒reader invariant: after a segment is evicted
// then retired (closeReader), a stale read must NOT nil-panic — it returns empty so
// the caller re-resolves to the committed block. evict after retire must not leak.
func TestSegmentReadAfterRetire(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.wal")
	w, err := wal.Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Append(makeRecs(0, 5))
	w.Sync()
	w.Close()

	s := &segment{rowStart: 0, rowCount: 5, batches: [][]types.Record{makeRecs(0, 5)}}
	r, err := wal.OpenReader(path, 4)
	if err != nil {
		t.Fatal(err)
	}
	s.evict(r)
	if !s.isEvicted() {
		t.Fatal("segment should be evicted")
	}

	s.closeReader() // retire: clears reader AND evicted (invariant: evicted ⇒ reader != nil)
	if s.isEvicted() {
		t.Fatal("retired segment must not report evicted")
	}
	// Stale reads must not panic; they return empty (rows are now in a committed block).
	recs, err := s.readRange(0, 5)
	if err != nil || len(recs) != 0 {
		t.Fatalf("retired readRange: recs=%d err=%v (want 0, nil)", len(recs), err)
	}
	snap, _, _, err := s.snapshotRecords()
	if err != nil || len(snap) != 0 {
		t.Fatalf("retired snapshotRecords: recs=%d err=%v (want 0, nil)", len(snap), err)
	}

	// evict after retire is a no-op and closes the fd it opened (no leak).
	r2, err := wal.OpenReader(path, 4)
	if err != nil {
		t.Fatal(err)
	}
	s.evict(r2)
	if s.isEvicted() {
		t.Fatal("evict after retire must be a no-op")
	}
}
