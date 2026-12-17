package engine

import (
	"context"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// sealedWatermark is the row after the last row a sealed block holds.
func sealedWatermark(test *testing.T, engine *Engine, namespace string) int64 {
	test.Helper()
	blocks, err := engine.SealedBlocks(context.Background(), namespace)
	if err != nil {
		test.Fatal(err)
	}

	var mark int64
	for _, b := range blocks {
		mark = max(mark, b.RowEnd+1)
	}

	return mark
}

// TestSealTailPutsTheWALTailInABlock: seven rows with three to a file leave
// one row in the WAL. SealTail puts it in a block and answers the head.
func TestSealTailPutsTheWALTailInABlock(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()
	for i := 0; i < 7; i++ {
		appendRows(test, engine, "people", types.Record{"name": "p"})
	}

	head, err := engine.SealTail(ctx, "people")
	if err != nil {
		test.Fatal(err)
	}

	if head != 7 {
		test.Fatalf("head = %d, want 7", head)
	}

	if mark := sealedWatermark(test, engine, "people"); mark != head {
		test.Fatalf("watermark = %d, want the head %d: the tail is not sealed", mark, head)
	}
}

// TestSealTailOnAnEmptyWALAnswersTheHead: a namespace with nothing to seal
// (or no rows at all) is a no-op that answers the head.
func TestSealTailOnAnEmptyWALAnswersTheHead(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()

	head, err := engine.SealTail(ctx, "nothing")
	if err != nil || head != 0 {
		test.Fatalf("empty namespace: head %d, err %v; want 0, nil", head, err)
	}

	appendRows(test, engine, "people", types.Record{"a": 1}, types.Record{"a": 2}, types.Record{"a": 3})
	first, err := engine.SealTail(ctx, "people")
	if err != nil {
		test.Fatal(err)
	}

	again, err := engine.SealTail(ctx, "people")
	if err != nil || again != first || first != 3 {
		test.Fatalf("second seal: head %d (first %d), err %v; want 3 both times", again, first, err)
	}
}

// TestSealTailRejectsAnInvalidName: the name check runs before any work.
func TestSealTailRejectsAnInvalidName(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	if _, err := engine.SealTail(context.Background(), "../x"); err == nil {
		test.Fatal("an invalid namespace was accepted")
	}
}

// TestSealTailNeverLeavesAnAcknowledgedRowOut: appends run while seals run.
// Each seal must answer a head that is fully sealed (watermark equals head)
// AND covers every row that was acknowledged before the seal began.
func TestSealTailNeverLeavesAnAcknowledgedRowOut(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()

	var mu sync.Mutex
	acked := 0
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}

				if _, err := engine.Append(ctx, "busy", []types.Record{{"x": 1}}); err != nil {
					test.Error(err)
					return
				}

				mu.Lock()
				acked++
				mu.Unlock()
			}
		}()
	}

	for i := 0; i < 40; i++ {
		mu.Lock()
		before := acked
		mu.Unlock()

		head, err := engine.SealTail(ctx, "busy")
		if err != nil {
			test.Fatal(err)
		}

		if head < int64(before) {
			test.Fatalf("head %d is below the %d rows acknowledged before the seal", head, before)
		}

		// Rows appended after SealTail released the lock may already be in
		// the WAL, so compare against the head the call answered: every row
		// below it must be in a block.
		if mark := sealedWatermark(test, engine, "busy"); mark < head {
			test.Fatalf("seal %d: watermark %d is below the head %d it answered", i, mark, head)
		}
	}

	close(stop)
	wg.Wait()
}
