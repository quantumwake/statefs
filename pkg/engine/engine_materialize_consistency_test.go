package engine

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"
)

// TestWALMaterializeTailListConsistentAcrossSeal deterministically drives the race
// that made TestWALMaterializeIncludesTail flaky: a segment that seals + retires
// *between* MaterializeLocal's tail snapshot and its manifest block listing.
//
// The `beforeSeal` seam holds the first (100-row) segment in SEALING so it is
// still pending when the tail snapshot runs (capturing its rows + watermark 0).
// The `beforeListBlocks` seam then commits + retires that segment in the window
// before ListBlocks. With the watermark bounding, the now-committed block (rowStart
// 0) is filtered out (it is already in the tail snapshot), so every row appears
// exactly once: 125. Without the fix this yields 25 (gap — old behavior) or 225
// (duplicate — block listed AND in the tail). Either is caught by the == 125 check.
func TestWALMaterializeTailListConsistentAcrossSeal(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 100
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// Block every seal until the gate opens; only the 100-row segment ever seals
	// here (the 25-row tail never reaches MaxRowsPerFile), so just one seal is held.
	gate := make(chan struct{})
	e.beforeSeal = func() { <-gate }

	if _, err := e.Append(ctx, "ns", makeRecs(0, 100)); err != nil { // rotates → seg[0,100) frozen, seal blocks on gate
		t.Fatalf("append sealed: %v", err)
	}
	if _, err := e.Append(ctx, "ns", makeRecs(100, 25)); err != nil { // tail in the new active segment
		t.Fatalf("append tail: %v", err)
	}

	// In the tail→list window, release the seal and wait until seg[0,100) is BOTH
	// committed to the manifest AND retired from the view — the exact transition
	// that previously fell through the gap between the two reads.
	var once sync.Once
	e.beforeListBlocks = func() {
		once.Do(func() {
			close(gate)
			deadline := time.Now().Add(5 * time.Second)
			for {
				blocks, _ := e.manifest.ListBlocks(ctx, "ns")
				v := e.loadView("ns")
				if len(blocks) >= 1 && v != nil && len(v.pending) == 0 {
					return // committed + retired
				}
				if time.Now().After(deadline) {
					t.Errorf("seal did not commit+retire within deadline")
					return
				}
				time.Sleep(time.Millisecond)
			}
		})
	}

	paths, cleanup, err := e.MaterializeLocal(ctx, "ns")
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	defer cleanup()

	var total int
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read parquet %s: %v", p, err)
		}
		recs, err := e.reader.ReadBlock(data, 0, 1_000_000)
		if err != nil {
			t.Fatalf("parse parquet %s: %v", p, err)
		}
		total += len(recs)
	}
	if total != 125 {
		t.Fatalf("materialized %d rows, want 125 (tail↔block read not consistent across the seal)", total)
	}
}
