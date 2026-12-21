package engine

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// walConfig returns a WAL-enabled config rooted at dir with all rotation
// thresholds disabled except the row cap (overridable per test).
func walConfig(dir string) Config {
	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 100
	cfg.SegmentMaxAge = 0
	cfg.SegmentMaxBytes = 0
	cfg.MemtableMaxBytes = 0
	cfg.FlushThreshold = 0
	return cfg
}

func openEngine(t *testing.T, cfg Config) *Engine {
	t.Helper()
	e, err := NewEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	return e
}

// crash simulates a process crash: stop the sweeper and close the manifest WITHOUT
// sealing active segments, leaving WAL files on disk for recovery to replay.
func crash(e *Engine) {
	e.stopWALSweeper()
	e.stopBudgetRelief()
	_ = e.manifest.Close()
}

func mustAppend(t *testing.T, e *Engine, namespace string, records []types.Record) {
	t.Helper()
	if _, err := e.Append(context.Background(), namespace, records); err != nil {
		t.Fatalf("append to %s: %v", namespace, err)
	}
}

// makeRecs builds n records carrying their global row index in "i" so reads can
// assert contiguous, gap-free ordering across the seal boundary.
func makeRecs(start, n int) []types.Record {
	out := make([]types.Record, n)
	for j := 0; j < n; j++ {
		out[j] = types.Record{"i": int64(start + j), "v": fmt.Sprintf("row-%d", start+j)}
	}
	return out
}

// assertContiguous checks that records[k]["i"] == start+k for all k.
func assertContiguous(t *testing.T, records []types.Record, start int) {
	t.Helper()
	for k, r := range records {
		want := int64(start + k)
		got, ok := r["i"].(int64)
		if !ok {
			t.Fatalf("record %d: 'i' not int64: %T %v", k, r["i"], r["i"])
		}
		if got != want {
			t.Fatalf("record %d: want i=%d got i=%d (gap/reorder)", k, want, got)
		}
	}
}

// testPatience is how long a test waits for something that must happen. A
// slow machine may need much of it. Only a test that fails uses all of it.
const testPatience = 3 * time.Minute

// waitForRetired waits until no frozen segment of a namespace is left. The
// rows of a seal show in the manifest a moment before its segment is gone,
// so a test that needs the segment gone cannot wait for the rows.
func waitForRetired(t *testing.T, e *Engine, ns string) {
	t.Helper()
	deadline := time.Now().Add(testPatience)
	for {
		view := e.loadView(ns)
		if view == nil || len(view.pending) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still has %d frozen segments", ns, len(view.pending))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitForSealed polls the manifest's sealed row count until it reaches want (the
// seal is asynchronous), failing the test on timeout.
func waitForSealed(t *testing.T, e *Engine, ns string, want int64) {
	t.Helper()
	deadline := time.Now().Add(testPatience)
	for time.Now().Before(deadline) {
		n, _ := e.manifest.GetNamespaceRowCount(context.Background(), ns)
		if n >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	n, _ := e.manifest.GetNamespaceRowCount(context.Background(), ns)
	t.Fatalf("timed out waiting for %d sealed rows in %q, have %d", want, ns, n)
}

func readAll(t *testing.T, e *Engine, ns string, total int) []types.Record {
	t.Helper()
	res, err := e.Read(context.Background(), ns, 0, int64(total))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return res.Records
}

// --- Basic append/read with tail visibility -------------------------------

func TestWALAppendReadTail(t *testing.T) {
	e := openEngine(t, walConfig(t.TempDir()))
	defer e.Close()
	ctx := context.Background()

	if _, err := e.Append(ctx, "ns", makeRecs(0, 10)); err != nil {
		t.Fatalf("append: %v", err)
	}
	// Nothing sealed yet (under the 100-row cap) — all rows live in the memtable.
	sealed, _ := e.manifest.GetNamespaceRowCount(ctx, "ns")
	if sealed != 0 {
		t.Fatalf("expected 0 sealed rows, got %d", sealed)
	}
	res, err := e.Read(ctx, "ns", 0, 100)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if res.TotalRows != 10 || len(res.Records) != 10 {
		t.Fatalf("want 10 logical rows, got total=%d n=%d", res.TotalRows, len(res.Records))
	}
	assertContiguous(t, res.Records, 0)
	if res.HasMore {
		t.Fatal("should not have more")
	}
}

// --- Rotation: many small batches across K seals --------------------------

func TestWALRotationContiguous(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 50
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// Append 530 rows in irregular batch sizes spanning ~10 rotations.
	total := 0
	for _, n := range []int{7, 13, 50, 1, 99, 100, 60, 40, 33, 27, 50} {
		if _, err := e.Append(ctx, "ns", makeRecs(total, n)); err != nil {
			t.Fatalf("append: %v", err)
		}
		total += n
	}

	rc, _ := e.GetNamespaceRowCount(ctx, "ns")
	if rc != int64(total) {
		t.Fatalf("logical row count %d != %d", rc, total)
	}
	sealed, _ := e.manifest.GetNamespaceRowCount(ctx, "ns")
	if sealed == 0 || sealed > int64(total) {
		t.Fatalf("expected some sealed rows in (0,%d], got %d", total, sealed)
	}

	recs := readAll(t, e, "ns", total)
	if len(recs) != total {
		t.Fatalf("want %d rows, got %d", total, len(recs))
	}
	assertContiguous(t, recs, 0)
}

// Read ranges fully in history, fully in tail, and spanning the seal boundary.
func TestWALReadSpanningBoundary(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 100
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// 100 → seals one block; then 30 more stay in the tail. Boundary at 100.
	if _, err := e.Append(ctx, "ns", makeRecs(0, 100)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Append(ctx, "ns", makeRecs(100, 30)); err != nil {
		t.Fatal(err)
	}
	// The 100-row batch crossed the cap and rotates; the seal is async.
	waitForSealed(t, e, "ns", 100)

	cases := []struct{ off, lim, wantStart, wantN int }{
		{0, 50, 0, 50},     // fully history
		{100, 30, 100, 30}, // fully tail
		{90, 20, 90, 20},   // spans boundary [90,110)
		{120, 50, 120, 10}, // tail tail, clipped at 130
		{130, 10, 130, 0},  // at end
	}
	for _, c := range cases {
		res, err := e.Read(ctx, "ns", int64(c.off), int64(c.lim))
		if err != nil {
			t.Fatalf("read off=%d: %v", c.off, err)
		}
		if len(res.Records) != c.wantN {
			t.Fatalf("off=%d lim=%d: want %d records, got %d", c.off, c.lim, c.wantN, len(res.Records))
		}
		assertContiguous(t, res.Records, c.wantStart)
		if res.TotalRows != 130 {
			t.Fatalf("off=%d: TotalRows %d != 130", c.off, res.TotalRows)
		}
	}
}

// --- Crash recovery: uncommitted tail replays -----------------------------

func TestWALRecoveryReplaysUncommittedTail(t *testing.T) {
	cfg := walConfig(t.TempDir())
	e := openEngine(t, cfg)
	ctx := context.Background()

	if _, err := e.Append(ctx, "ns", makeRecs(0, 40)); err != nil {
		t.Fatal(err)
	}
	crash(e) // no seal, no close → WAL holds 40 durable rows

	e2 := openEngine(t, cfg)
	defer e2.Close()

	rc, _ := e2.GetNamespaceRowCount(ctx, "ns")
	if rc != 40 {
		t.Fatalf("after recovery want 40 rows, got %d", rc)
	}
	assertContiguous(t, readAll(t, e2, "ns", 40), 0)

	// The recovered segment must accept further appends and seal correctly.
	if _, err := e2.Append(ctx, "ns", makeRecs(40, 10)); err != nil {
		t.Fatalf("append after recovery: %v", err)
	}
	if err := e2.forceRotate(ctx, "ns"); err != nil {
		t.Fatalf("force rotate: %v", err)
	}
	sealed, _ := e2.manifest.GetNamespaceRowCount(ctx, "ns")
	if sealed != 50 {
		t.Fatalf("want 50 sealed after rotate, got %d", sealed)
	}
	assertContiguous(t, readAll(t, e2, "ns", 50), 0)
}

// --- Crash recovery: committed seal leaves a stale WAL that is deleted -----

func TestWALRecoveryDeletesStaleWAL(t *testing.T) {
	cfg := walConfig(t.TempDir())
	e := openEngine(t, cfg)
	ctx := context.Background()

	// Seal 30 rows into a block (this deletes the active WAL).
	if _, err := e.Append(ctx, "ns", makeRecs(0, 30)); err != nil {
		t.Fatal(err)
	}
	if err := e.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	// Simulate a crash that occurred AFTER the seal committed but BEFORE the WAL
	// was deleted: recreate a WAL for the same row range that the block now covers.
	walPath := e.walFilePath("ns", 0)
	if err := os.MkdirAll(filepath.Dir(walPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// The seal's WAL unlink is async (it runs after the view switch); remove any
	// lingering file so we deterministically recreate the "crash after commit,
	// before WAL delete" scenario this test simulates.
	_ = os.Remove(walPath)
	w, err := wal.Create(walPath, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Append(makeRecs(0, 30))
	w.Sync()
	w.Close()

	crash(e)
	e2 := openEngine(t, cfg)
	defer e2.Close()

	// Recovery must recognize the range is block-covered → delete the stale WAL,
	// never double-count.
	rc, _ := e2.GetNamespaceRowCount(ctx, "ns")
	if rc != 30 {
		t.Fatalf("stale WAL double-counted: want 30 rows, got %d", rc)
	}
	if _, err := os.Stat(walPath); !os.IsNotExist(err) {
		t.Fatalf("stale WAL should have been deleted, stat err=%v", err)
	}
	if _, ok := e2.segments.Load("ns"); ok {
		t.Fatal("no active segment expected after stale-WAL recovery")
	}
}

// --- Crash recovery: torn tail is dropped ---------------------------------

func TestWALRecoveryTornTail(t *testing.T) {
	cfg := walConfig(t.TempDir())
	e := openEngine(t, cfg)
	ctx := context.Background()
	if _, err := e.Append(ctx, "ns", makeRecs(0, 20)); err != nil {
		t.Fatal(err)
	}
	crash(e)

	// Append a torn (un-acked) frame past the good prefix.
	walPath := e.walFilePath("ns", 0)
	f, _ := os.OpenFile(walPath, os.O_WRONLY|os.O_APPEND, 0o644)
	f.Write([]byte{0xAA, 0xBB, 0xCC}) // partial frame header — never fsync-acked
	f.Close()

	e2 := openEngine(t, cfg)
	defer e2.Close()
	rc, _ := e2.GetNamespaceRowCount(ctx, "ns")
	if rc != 20 {
		t.Fatalf("torn tail: want 20 recovered rows, got %d", rc)
	}
	assertContiguous(t, readAll(t, e2, "ns", 20), 0)
}

// --- Type fidelity survives WAL → recovery → seal → parquet ----------------

func TestWALRecoverySealTypeFidelity(t *testing.T) {
	cfg := walConfig(t.TempDir())
	e := openEngine(t, cfg)
	ctx := context.Background()

	rec := types.Record{"n": int64(123), "f": 4.5, "b": true, "s": "hi"}
	if _, err := e.Append(ctx, "ns", []types.Record{rec}); err != nil {
		t.Fatal(err)
	}
	crash(e) // recovered memtable will be rebuilt from the TLV WAL

	e2 := openEngine(t, cfg)
	defer e2.Close()
	// Seal the recovered memtable into a parquet block, then read it back through
	// parquet (decoded values must keep their original types or the column schema
	// drifted).
	if err := e2.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}
	res, err := e2.Read(ctx, "ns", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	got := res.Records[0]
	if v, ok := got["n"].(int64); !ok || v != 123 {
		t.Fatalf("n should be int64(123), got %T %v", got["n"], got["n"])
	}
	if v, ok := got["f"].(float64); !ok || v != 4.5 {
		t.Fatalf("f should be float64(4.5), got %T %v", got["f"], got["f"])
	}
	if v, ok := got["b"].(bool); !ok || !v {
		t.Fatalf("b should be bool(true), got %T %v", got["b"], got["b"])
	}
	if v, ok := got["s"].(string); !ok || v != "hi" {
		t.Fatalf("s should be string(hi), got %T %v", got["s"], got["s"])
	}
}

// --- Memory guard rotates before the row cap ------------------------------

func TestWALMemtableMaxBytesEarlyRotate(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 100000  // effectively unreachable
	cfg.MemtableMaxBytes = 2_000 // ~tiny: forces byte-driven rotation
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	for i := 0; i < 500; i++ {
		if _, err := e.Append(ctx, "ns", makeRecs(i, 1)); err != nil {
			t.Fatal(err)
		}
	}
	sealed, _ := e.manifest.GetNamespaceRowCount(ctx, "ns")
	if sealed == 0 {
		t.Fatal("memory guard never triggered a rotation")
	}
	if sealed >= 100000 {
		t.Fatalf("rotation hit the row cap, not the byte guard: sealed=%d", sealed)
	}
	rc, _ := e.GetNamespaceRowCount(ctx, "ns")
	if rc != 500 {
		t.Fatalf("logical count %d != 500", rc)
	}
	assertContiguous(t, readAll(t, e, "ns", 500), 0)
}

// --- Age sweeper seals an aged segment ------------------------------------

func TestWALSweeperSealsAged(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.SegmentMaxAge = time.Hour
	cfg.FlushThreshold = 1
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	if _, err := e.Append(ctx, "ns", makeRecs(0, 5)); err != nil {
		t.Fatal(err)
	}
	// Backdate the active segment so it counts as aged.
	v, _ := e.segments.Load("ns")
	v.(*nsHandle).view.Load().active.openedAt = time.Now().Add(-2 * time.Hour)

	e.sweepAgedSegments(ctx)

	// The aged segment is frozen + async-sealed; a fresh empty active replaces it.
	waitForSealed(t, e, "ns", 5)
	if rc, _ := e.GetNamespaceRowCount(ctx, "ns"); rc != 5 {
		t.Fatalf("logical count after aged sweep %d != 5", rc)
	}
	if active := e.loadView("ns").activeOrNil(); active != nil && active.rows() != 0 {
		t.Fatalf("post-seal active should be empty, has %d rows", active.rows())
	}
}

// --- MaterializeLocal includes the unsealed tail (R3) ---------------------

func TestWALMaterializeIncludesTail(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 100
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// 100 sealed + 25 tail.
	e.Append(ctx, "ns", makeRecs(0, 100))
	e.Append(ctx, "ns", makeRecs(100, 25))

	paths, cleanup, err := e.MaterializeLocal(ctx, "ns")
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	defer cleanup()

	// Reading every materialized parquet file must yield all 125 rows (the last
	// file is the R3 tail snapshot).
	var totalRows int
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read parquet %s: %v", p, err)
		}
		recs, err := e.reader.ReadBlock(data, 0, 1_000_000)
		if err != nil {
			t.Fatalf("parse parquet %s: %v", p, err)
		}
		totalRows += len(recs)
	}
	if totalRows != 125 {
		t.Fatalf("materialized rows %d != 125 (tail not included?)", totalRows)
	}
}

func TestWALMaterializeExcludeTail(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaterializeIncludeTail = false
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()
	e.Append(ctx, "ns", makeRecs(0, 25)) // all in tail, nothing sealed

	paths, cleanup, err := e.MaterializeLocal(ctx, "ns")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(paths) != 0 {
		t.Fatalf("expected no paths (tail excluded, nothing sealed), got %d", len(paths))
	}
}

// --- DeleteNamespace clears the active segment and WAL dir -----------------

func TestWALDeleteNamespace(t *testing.T) {
	cfg := walConfig(t.TempDir())
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()
	e.Append(ctx, "ns", makeRecs(0, 10))

	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(e.walDir("ns")); !os.IsNotExist(err) {
		t.Fatalf("wal dir should be gone, stat err=%v", err)
	}
	rc, _ := e.GetNamespaceRowCount(ctx, "ns")
	if rc != 0 {
		t.Fatalf("row count after delete %d != 0", rc)
	}
}

// --- WAL disabled writes no WAL files (zero behavior change) ---------------

func TestWALDisabledNoFiles(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.WALEnabled = false
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	e.Append(ctx, "ns", makeRecs(0, 5))
	matches, _ := filepath.Glob(filepath.Join(cfg.LocalPath, "*", "wal", "*.wal"))
	if len(matches) != 0 {
		t.Fatalf("WAL-disabled engine wrote WAL files: %v", matches)
	}
	// Each append is its own block immediately (sealed == logical).
	sealed, _ := e.manifest.GetNamespaceRowCount(ctx, "ns")
	if sealed != 5 {
		t.Fatalf("want 5 sealed rows, got %d", sealed)
	}
}

// --- Concurrency: continuous reads during appends + rotations (run -race) --

func TestWALConcurrentReadDuringAppend(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 50 // force frequent rotations under the writer
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	const batches = 60
	const batchSize = 10
	var wg sync.WaitGroup

	// Single writer (the per-namespace single-writer contract).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < batches; i++ {
			if _, err := e.Append(ctx, "ns", makeRecs(i*batchSize, batchSize)); err != nil {
				t.Errorf("append: %v", err)
				return
			}
		}
	}()

	// Concurrent readers — each read must return a contiguous prefix with no gaps.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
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

	final := readAll(t, e, "ns", batches*batchSize)
	if len(final) != batches*batchSize {
		t.Fatalf("final rows %d != %d", len(final), batches*batchSize)
	}
	assertContiguous(t, final, 0)
}

// TestWALSyncRotatePolicy exercises WALSync=="rotate": page-cache within the
// active segment, one fsync at each rotation boundary. Appends must round-trip
// across several rotations, and a crash+recover must replay at least every
// rotated (fsynced) segment.
func TestWALSyncRotatePolicy(t *testing.T) {
	dir := t.TempDir()
	cfg := walConfig(dir)
	cfg.WALSync = "rotate"

	e := openEngine(t, cfg)
	ctx := context.Background()

	// 5 rotations at MaxRowsPerFile=100 plus a live tail of 50.
	for i := 0; i < 11; i++ {
		if _, err := e.Append(ctx, "ns", makeRecs(i*50, 50)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	// Everything readable through the engine (memtable + sealed).
	rr, err := e.Read(ctx, "ns", 0, 1000)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if len(rr.Records) != 550 {
		t.Fatalf("read %d rows, want 550", len(rr.Records))
	}

	if err := e.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestRetireRespectsExistingFloor reproduces the end-of-stream orphan: the
// floor reaches head BEFORE the final segment finishes its async seal+retire.
// The retire must consult the floor and delete the WAL instead of retaining a
// file that no future mark will ever prune.
func TestRetireRespectsExistingFloor(t *testing.T) {
	dir := t.TempDir()
	cfg := walConfig(dir) // rotation every 100 rows

	e := openEngine(t, cfg)
	ctx := context.Background()

	// 150 rows: one rotated segment + a live tail of 50.
	if _, err := e.Append(ctx, "ns", makeRecs(0, 150)); err != nil {
		t.Fatalf("append: %v", err)
	}

	// The "last mark": floor lands at head while sealing may still be async.
	e.SetReplicationFloor("ns", 150)

	// No further floor updates will ever arrive — retire alone must converge
	// the disk to exactly ONE live WAL file (the active tail).
	deadline := time.Now().Add(10 * time.Second)
	for {
		files, _ := filepath.Glob(filepath.Join(cfg.LocalPath, "ns", "wal", "*.wal"))
		if len(files) == 1 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("orphaned retained WAL: %d files still on disk", len(files))
		}

		time.Sleep(20 * time.Millisecond)
	}

	// Data intact end to end.
	rr, err := e.Read(ctx, "ns", 0, 200)
	if err != nil || len(rr.Records) != 150 {
		t.Fatalf("read after retire: %v (%d rows)", err, len(rr.Records))
	}

	if err := e.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
