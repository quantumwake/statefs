package engine

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestCloseSealsNamespacesConcurrently pins PERF-7: with eight namespaces
// each holding a live tail and every seal held for 100 ms, a serial close
// took at least 800 ms; sealing namespaces concurrently (bounded by
// GOMAXPROCS) takes a fraction of that. The timing bound applies from four
// CPUs up; that every namespace still gets its sealed block is asserted
// everywhere.
func TestCloseSealsNamespacesConcurrently(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 1000 // no rotation: every namespace's rows sit in its active segment
	e := openEngine(t, cfg)
	e.beforeSeal = func() { time.Sleep(100 * time.Millisecond) }
	ctx := context.Background()
	const namespaces = 8
	for i := 0; i < namespaces; i++ {
		if _, err := e.Append(ctx, fmt.Sprintf("ns-%d", i), []types.Record{{"i": int64(i)}}); err != nil {
			t.Fatal(err)
		}
	}

	start := time.Now()
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	// The wall-clock bound needs CPUs to parallelise over; the block
	// assertion below runs everywhere.
	if runtime.GOMAXPROCS(0) >= 4 && took >= 600*time.Millisecond {
		t.Errorf("close took %v for %d namespaces with a 100 ms seal each: sealed serially (want well under 600 ms)", took, namespaces)
	}

	// Every tail was still sealed: nothing left in any WAL directory
	// beyond what recovery would call stale, and each namespace has its block.
	re, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer re.Close()
	for i := 0; i < namespaces; i++ {
		blocks, err := re.SealedBlocks(ctx, fmt.Sprintf("ns-%d", i))
		if err != nil || len(blocks) != 1 {
			t.Fatalf("ns-%d after close: blocks=%d err=%v, want the one sealed block", i, len(blocks), err)
		}
	}
}
