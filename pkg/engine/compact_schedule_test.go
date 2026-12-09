package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// A scheduled engine merges small blocks on its own; a paused one does
// not until the pause lifts. Rotation at 20 rows/segment makes 6 blocks
// from 120 rows; MinBlocksToCompact 5 makes them a merge candidate.
func TestCompactionSchedulerMergesAndPauses(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 20
	cfg.SegmentMaxAge = 0
	cfg.Compaction.Interval = 100 * time.Millisecond
	cfg.Compaction.MinBlocksToCompact = 5
	cfg.Compaction.MaxRowsPerFile = 1000

	e, err := NewEngine(cfg, testLogger())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = e.Close() })
	ctx := context.Background()
	const ns = "ns"

	// Hold compaction off, produce the blocks, prove nothing merges. The
	// resume is Once-guarded and registered for cleanup so an early
	// failure never leaves the gate held.
	var once sync.Once
	release := e.PauseCompaction()
	resume := func() { once.Do(release) }
	t.Cleanup(resume)
	// Rotation is per append: six appends of 20 rows → six sealed blocks.
	for batch := 0; batch < 6; batch++ {
		recs := make([]types.Record, 20)
		for i := range recs {
			n := batch*20 + i
			recs[i] = types.Record{"i": n, "s": fmt.Sprintf("row-%d", n)}
		}

		if _, err := e.Append(ctx, ns, recs); err != nil {
			t.Fatal(err)
		}
	}

	waitBlocks := func(want func(int) bool, what string, budget time.Duration) int {
		t.Helper()
		deadline := time.Now().Add(budget)
		for {
			blocks, err := e.manifest.ListBlocks(ctx, ns)
			if err != nil {
				t.Fatal(err)
			}

			live := 0
			for _, b := range blocks {
				if b.TombstonedAt == nil {
					live++
				}
			}

			if want(live) {
				return live
			}

			if time.Now().After(deadline) {
				t.Fatalf("%s: %d live blocks", what, live)
			}

			time.Sleep(20 * time.Millisecond)
		}
	}

	n := waitBlocks(func(n int) bool { return n >= 5 }, "blocks sealed", 10*time.Second)
	time.Sleep(400 * time.Millisecond) // several scheduler ticks while paused
	if got := waitBlocks(func(int) bool { return true }, "", 0); got < n {
		t.Fatalf("compaction ran while paused: %d → %d blocks", n, got)
	}

	resume()
	waitBlocks(func(n int) bool { return n == 1 }, "scheduler merged the blocks", 10*time.Second)

	// The pass records its stats after visiting every namespace — the
	// block count flips mid-pass — so give the bookkeeping a moment.
	var st CompactionStats
	for deadline := time.Now().Add(5 * time.Second); ; {
		st = e.CompactionStats()
		if st.Runs > 0 || time.Now().After(deadline) {
			break
		}

		time.Sleep(20 * time.Millisecond)
	}

	if !st.Scheduled || st.Runs == 0 || st.LastError != "" {
		t.Fatalf("stats: %+v", st)
	}

	// The rows survived the merge, in order.
	rr, err := e.Read(ctx, ns, 0, 1000)
	if err != nil || len(rr.Records) != 120 {
		t.Fatalf("read after merge: %v (%d rows)", err, len(rr.Records))
	}
}
