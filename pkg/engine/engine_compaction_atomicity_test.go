package engine

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestCompactionNoDuplicateRowsUnderConcurrentReads guards the D1 gate: a reader
// that unions the FULL set of ACTIVE blocks (as Snapshot and MaterializeLocal/
// DuckDB do — unlike paginated Read, which dedups via a monotonic cursor) must
// never observe a row twice while compaction runs concurrently. Before the atomic
// ReplaceBlocks swap, the window between InsertBlock(merged) and
// TombstoneBlocks(sources) let a union reader see both → duplicate rows. With the
// single-transaction swap, the merged block and its sources are never both ACTIVE.
//
// The manifest-level proof of atomicity is TestReplaceBlocksAtomicSwap/RollsBack;
// this is the end-to-end guard that the compaction path uses it. Run under -race.
func TestCompactionNoDuplicateRowsUnderConcurrentReads(t *testing.T) {
	eng := newTestEngine(t) // WAL off ⇒ one block per Append; local tier; in-mem manifest
	ctx := context.Background()
	ns := "state-compact-race"

	toInt64 := func(v any) (int64, bool) {
		switch n := v.(type) {
		case int64:
			return n, true
		case int32:
			return int64(n), true
		case int:
			return int64(n), true
		default:
			return 0, false
		}
	}

	// unionMarkers replicates the Snapshot / MaterializeLocal consumer: read EVERY
	// active block and union their rows, returning the row markers seen.
	unionMarkers := func() ([]int64, error) {
		blocks, err := eng.manifest.ListBlocks(ctx, ns)
		if err != nil {
			return nil, err
		}
		var markers []int64
		for _, b := range blocks {
			data, release, err := eng.readBlockData(ctx, b)
			if err != nil {
				return nil, err
			}
			recs, err := eng.reader.ReadBlock(data, 0, int64(b.RowCount))
			release()
			if err != nil {
				return nil, err
			}
			for _, r := range recs {
				mk, ok := toInt64(r["i"])
				if !ok {
					return nil, fmt.Errorf("marker %q has unexpected type %T", "i", r["i"])
				}
				markers = append(markers, mk)
			}
		}
		return markers, nil
	}

	var counter int64
	appendBatch := func(n int) error {
		recs := make([]types.Record, n)
		for j := 0; j < n; j++ {
			recs[j] = types.Record{"i": counter}
			counter++
		}
		_, err := eng.Append(ctx, ns, recs)
		return err
	}
	// Seed enough blocks to clear MinBlocksToCompact so the first Compact merges.
	for i := 0; i < 8; i++ {
		if err := appendBatch(50); err != nil {
			t.Fatalf("seed append: %v", err)
		}
	}

	stop := make(chan struct{})
	readerErr := make(chan error, 1)
	var wg sync.WaitGroup

	// Appender: keep producing new blocks so compaction always has work to merge.
	// Single writer ⇒ no race on counter.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := appendBatch(50); err != nil {
				select {
				case readerErr <- fmt.Errorf("append: %w", err):
				default:
				}
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// Compactor: merge in a tight loop (no-op when nothing qualifies).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = eng.Compact(ctx, ns)
		}
	}()

	// Reader: union-read repeatedly; fail on the FIRST duplicate marker.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			markers, err := unionMarkers()
			if err != nil {
				continue // transient (e.g. a block tombstoned between list and read)
			}
			seen := make(map[int64]bool, len(markers))
			for _, mk := range markers {
				if seen[mk] {
					select {
					case readerErr <- fmt.Errorf("duplicate row marker %d in a full-block union read — compaction swap is not atomic", mk):
					default:
					}
					return
				}
				seen[mk] = true
			}
		}
	}()

	select {
	case err := <-readerErr:
		close(stop)
		wg.Wait()
		t.Fatal(err)
	case <-time.After(1500 * time.Millisecond):
	}
	close(stop)
	wg.Wait()

	// Drain any error produced right at shutdown.
	select {
	case err := <-readerErr:
		t.Fatal(err)
	default:
	}

	// Sanity: after the churn, a final union read holds a duplicate-free, gap-free
	// prefix [0, N) — compaction neither lost nor duplicated rows.
	markers, err := unionMarkers()
	if err != nil {
		t.Fatalf("final union read: %v", err)
	}
	seen := make(map[int64]bool, len(markers))
	var max int64 = -1
	for _, mk := range markers {
		if seen[mk] {
			t.Fatalf("final union read has duplicate marker %d", mk)
		}
		seen[mk] = true
		if mk > max {
			max = mk
		}
	}
	if int64(len(markers)) != max+1 {
		t.Fatalf("final union read is not a gap-free prefix: %d rows but max marker %d", len(markers), max)
	}
}
