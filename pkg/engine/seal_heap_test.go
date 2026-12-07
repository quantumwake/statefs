package engine

// seal_heap_test.go is a COMMITTED regression guard for RFC-0022 D-M7
// (security ledger SR-25) — no env gate, runs in CI in a couple of
// seconds: sealing a segment of large rows must cost about one row group,
// not the whole segment.
//
// Full-scale measurement (not this test — see the branch's PR report for
// the exact before/after lines): 336 rows of ~250 KiB (82 MiB unsealed),
// sealed on main via WriteBlock's one-giant-row-group path, peaked at 883
// MiB of Go heap (~10.8x the unsealed bytes). This test uses a smaller
// scale for CI speed but the same shape — rows far bigger than
// defaultSealRowGroupBytes (8 MiB), one segment, one seal — and measures
// the DELTA over a stable pre-seal baseline (rather than an absolute peak)
// so process/runtime/test-framework overhead cannot make a small-scale
// assertion flaky.

import (
	"context"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// pollPeakHeapInuse starts a goroutine tracking the max runtime.MemStats.
// HeapInuse observed until stop is closed; call the returned func to fetch
// the peak once done (join has already happened).
func pollPeakHeapInuse(stop <-chan struct{}) (peak *atomic.Uint64, done <-chan struct{}) {
	peak = &atomic.Uint64{}
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak.Load() {
				peak.Store(m.HeapInuse)
			}
			time.Sleep(1 * time.Millisecond)
		}
	}()
	return peak, doneCh
}

func TestSealLargeRowsHeapBound(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.WALEnabled = true
	e, err := NewEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer e.Close()
	ctx := context.Background()
	ns := "seal-heap-bound"

	const rows = 60
	const rowBytes = 300 << 10 // ~300 KiB/row — far bigger than defaultSealRowGroupBytes (8 MiB) once summed
	payload := strings.Repeat("v", rowBytes)
	unsealedBytes := uint64(rows) * uint64(len(payload))

	records := make([]types.Record, rows)
	for i := range records {
		records[i] = types.Record{"i": int64(i), "payload": payload}
	}
	if _, err := e.Append(ctx, ns, records); err != nil {
		t.Fatalf("append: %v", err)
	}

	// Stabilize a baseline AFTER the input data is resident (records,
	// payload, the WAL/memtable copy) but BEFORE the seal runs, so the
	// bound below measures what SEALING adds, not what holding the input
	// already costs.
	debug.FreeOSMemory()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)

	stop := make(chan struct{})
	peak, done := pollPeakHeapInuse(stop)

	if err := e.forceRotate(ctx, ns); err != nil {
		close(stop)
		<-done
		t.Fatalf("force rotate (seal): %v", err)
	}
	close(stop)
	<-done

	var delta uint64
	if peak.Load() > baseline.HeapInuse {
		delta = peak.Load() - baseline.HeapInuse
	}

	// boundMultiple: measured at THIS scale (60 rows of 300 KiB, 18 MiB
	// unsealed). Main's one-giant-row-group WriteBlock path measured
	// 17.31x-23.71x over 5 runs; D-M7's streaming seal brought it to
	// 3.45x-3.87x; RFC-0022 D-M11 — dropping the page BOUNDS goparquet's
	// column indexer retained until Close, not just the page statistics it
	// wrote (pkg/parquet/writer.go's writerOptions) — brought it to
	// **1.06x-1.22x over 8 runs with -race**. 2x sits ~1.6x above that
	// ceiling and far below every earlier measurement. At the rig's own
	// scale the same change took the seal of 82 MiB of 250 KiB rows from a
	// peak of 134.5-136.1 MiB to 34.8-36.2 MiB (3 runs each).
	const boundMultiple = 2
	bound := unsealedBytes * boundMultiple
	if delta > bound {
		t.Fatalf("seal added %d bytes of heap (%.2fx the %d unsealed bytes), want <= %dx (%d bytes)",
			delta, float64(delta)/float64(unsealedBytes), unsealedBytes, boundMultiple, bound)
	}
	t.Logf("unsealed=%d bytes, seal added %d bytes of heap (%.2fx)", unsealedBytes, delta, float64(delta)/float64(unsealedBytes))
}
