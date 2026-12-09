package compaction

// heap_test.go is a COMMITTED regression guard for compaction's twin of
// RFC-0022 D-M7: streamMerge's row group flush must be byte-aware, not just
// row-count-aware (defaultRowGroupSize, 5,000 rows), or merging blocks of
// large rows buffers a whole row group before the first flush — at ~250
// KiB/row that is over 1 GiB before ANY flush happens. No env gate; runs
// in CI in a couple of seconds. Measures the DELTA over a stable pre-merge
// baseline so process/runtime overhead cannot make a small-scale assertion
// flaky (mirrors pkg/engine/seal_heap_test.go's method).

import (
	"context"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

func TestCompactLargeRowsHeapBound(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	ls := testLocal(t)

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	c := newCompactor(m, ls, cfg)

	const blocks = 4
	const rowsPerBlock = 15
	const rowBytes = 300 << 10 // ~300 KiB/row
	payload := strings.Repeat("v", rowBytes)

	var rowStart int64
	for b := 0; b < blocks; b++ {
		records := make([]types.Record, rowsPerBlock)
		for i := range records {
			records[i] = types.Record{"i": int64(i), "payload": payload}
		}
		writeBlock(t, ctx, m, ls, "big-rows", records, rowStart)
		rowStart += int64(rowsPerBlock)
	}
	unsealedBytes := uint64(blocks*rowsPerBlock) * uint64(len(payload))

	debug.FreeOSMemory()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)

	var peak uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak {
				peak = m.HeapInuse
			}
			time.Sleep(1 * time.Millisecond)
		}
	}()

	if err := c.Compact(ctx, "big-rows"); err != nil {
		close(stop)
		<-done
		t.Fatalf("compact: %v", err)
	}
	close(stop)
	<-done

	var delta uint64
	if peak > baseline.HeapInuse {
		delta = peak - baseline.HeapInuse
	}

	// boundMultiple: measured at THIS scale (4 blocks x 15 rows of 300 KiB,
	// 18 MiB unsealed — 60 rows total never reaches the 5,000-row trigger,
	// so main's row-count-only flush never fires and buffers the WHOLE
	// batch in one row group). Main measured 15.13x-16.29x over 5 runs;
	// the byte-aware flush alone (D-M9) brought it to 5.70x-7.75x; with
	// D-M10's batched read and D-M11's page bounds it is **2.24x-2.49x over
	// 8 runs with -race**. 3.5x sits ~1.4x above that ceiling and well
	// below every earlier measurement, so it fails on any of the three
	// defects coming back. (`go test -race` is part of this repo's standard
	// run, so the bound is set from the -race numbers, which are the
	// higher ones.)
	const boundMultiple = 3.5
	bound := uint64(float64(unsealedBytes) * boundMultiple)
	if delta > bound {
		t.Fatalf("compact added %d bytes of heap (%.2fx the %d unsealed bytes), want <= %.1fx (%d bytes)",
			delta, float64(delta)/float64(unsealedBytes), unsealedBytes, boundMultiple, bound)
	}
	t.Logf("unsealed=%d bytes, compact added %d bytes of heap (%.2fx)", unsealedBytes, delta, float64(delta)/float64(unsealedBytes))
}

// TestCompactSourceBlockHeapBound is the COMMITTED regression guard for
// RFC-0022 D-M10: streamMerge must read a source block THROUGH ITS FILE, a
// bounded batch of rows at a time (parquet.BlockBatchReader), never loading
// a whole source block's bytes into memory — the compaction-side twin of
// the 2026-09-18 read-path incident (pkg/parquet/reader.go's ReadBlockAt
// doc comment) — and must discover the union schema from each block's
// parquet FOOTER only (ReadSchemaAt), not from a full block decode.
//
// TestCompactLargeRowsHeapBound above guards a DIFFERENT, already-fixed
// defect (D-M9's byte-aware row-group FLUSH) at a scale too small (18 MiB)
// to show D-M10's fix: at that scale the shared StreamingWriter's own
// baseline overhead (measured separately, pkg/compaction's write-only
// diagnostics — not committed) dominates the total, and reading each
// 4.5 MiB block whole, twice, barely moves the needle. This test uses
// larger blocks (~31 MiB each, still fast) specifically so the
// once-per-block-not-twice, batched-not-whole read actually shows up: at
// 121.9 MiB unsealed (4 blocks x 120 rows of 260 KiB), compacting
// through the CODE THIS TEST GUARDS AGAINST (this branch, before D-M10 —
// commit f12d67df, `git show f12d67df:pkg/compaction/compactor.go`)
// measured, WITHOUT -race, **3.85x-4.16x over 8 runs**; WITH -race (the
// race detector's own bookkeeping inflates every number, so the two must
// be measured separately) **4.09x-4.33x over 8 runs**. With D-M10 (this
// fix): without -race, **2.84x-3.23x over 8 runs**; with -race,
// **3.08x-3.59x over 23 runs** (one 3.59x outlier in 23; the rest sat at
// 3.06x-3.32x). The bound below (3.9x) sits above every -race measurement
// of the FIX and below every -race measurement of the DEFECT — the
// tighter of the two race/non-race margins, since `go test -race` is part
// of this repo's standard run and the test must not be flaky under it.
// MaxBytesPerFile is raised so the whole namespace stays ONE merge
// (isolating the READ fix from the separate byte-target-batching behavior
// TestCompactionByteTargetReachesSteadyState covers).
//
// **2026-09-19, D-M11.** With the WRITE side's retention also gone (the
// page bounds goparquet kept until Close — pkg/parquet/writer.go's
// writerOptions), this test's number dropped again, from 3.08x-3.59x to
// **0.24x-0.26x over 8 runs with -race**, and the bound below came down
// from 3.5x to 0.6x with it. 0.6x is ~2.3x above the measured ceiling and
// an order of magnitude below the pre-D-M10 code's floor, so it still
// fails on the defect it was written for as well as on D-M11's.
func TestCompactSourceBlockHeapBound(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	ls := testLocal(t)

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxBytesPerFile = 1 << 30 // keep all 4 blocks in one merge.
	c := newCompactor(m, ls, cfg)

	const blocks = 4
	const rowsPerBlock = 120
	const rowBytes = 260 << 10 // ~260 KiB/row -> ~30.5 MiB/block, 121.9 MiB total.
	payload := strings.Repeat("v", rowBytes)

	var rowStart int64
	for b := 0; b < blocks; b++ {
		records := make([]types.Record, rowsPerBlock)
		for i := range records {
			records[i] = types.Record{"i": int64(i), "payload": payload}
		}
		writeBlock(t, ctx, m, ls, "big-blocks", records, rowStart)
		rowStart += int64(rowsPerBlock)
	}
	unsealedBytes := uint64(blocks*rowsPerBlock) * uint64(len(payload))

	debug.FreeOSMemory()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)

	var peak uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak {
				peak = m.HeapInuse
			}
			time.Sleep(500 * time.Microsecond)
		}
	}()

	if err := c.Compact(ctx, "big-blocks"); err != nil {
		close(stop)
		<-done
		t.Fatalf("compact: %v", err)
	}
	close(stop)
	<-done

	var delta uint64
	if peak > baseline.HeapInuse {
		delta = peak - baseline.HeapInuse
	}

	const boundMultiple = 0.6
	bound := uint64(float64(unsealedBytes) * boundMultiple)
	if delta > bound {
		t.Fatalf("compact added %d bytes of heap (%.2fx the %d unsealed bytes), want <= %.1fx (%d bytes)",
			delta, float64(delta)/float64(unsealedBytes), unsealedBytes, boundMultiple, bound)
	}
	t.Logf("unsealed=%d bytes, compact added %d bytes of heap (%.2fx)", unsealedBytes, delta, float64(delta)/float64(unsealedBytes))
}
