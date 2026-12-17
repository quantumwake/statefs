package engine

import (
	"context"
	"errors"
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

	head, err := engine.SealTail(ctx, "people", false)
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

	head, err := engine.SealTail(ctx, "nothing", false)
	if err != nil || head != 0 {
		test.Fatalf("empty namespace: head %d, err %v; want 0, nil", head, err)
	}

	appendRows(test, engine, "people", types.Record{"a": 1}, types.Record{"a": 2}, types.Record{"a": 3})
	first, err := engine.SealTail(ctx, "people", false)
	if err != nil {
		test.Fatal(err)
	}

	again, err := engine.SealTail(ctx, "people", false)
	if err != nil || again != first || first != 3 {
		test.Fatalf("second seal: head %d (first %d), err %v; want 3 both times", again, first, err)
	}
}

// TestSealTailRejectsAnInvalidName: the name check runs before any work.
func TestSealTailRejectsAnInvalidName(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	if _, err := engine.SealTail(context.Background(), "../x", false); err == nil {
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

		head, err := engine.SealTail(ctx, "busy", false)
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

// TestFrozenNamespaceRefusesAppends: a move's seal freezes the namespace
// under the lock. A later append, WAL or not, refuses until ReleaseTransfer; a
// seal without freeze leaves appends open; delete lifts the freeze.
func TestFrozenNamespaceRefusesAppends(test *testing.T) {
	ctx := context.Background()
	engine := newIndexedEngine(test, test.TempDir())
	appendRows(test, engine, "people", types.Record{"a": 1})

	if _, err := engine.SealTail(ctx, "people", false); err != nil {
		test.Fatal(err)
	}

	appendRows(test, engine, "people", types.Record{"a": 2})
	head, err := engine.SealTail(ctx, "people", true)
	if err != nil || head != 2 {
		test.Fatalf("freeze seal: head %d err %v", head, err)
	}

	if _, err := engine.Append(ctx, "people", []types.Record{{"a": 3}}); !errors.Is(err, ErrNamespaceFrozen) {
		test.Fatalf("append to a frozen namespace: %v, want ErrNamespaceFrozen", err)
	}

	if h, _ := engine.Head(ctx, "people"); h != 2 {
		test.Fatalf("head moved to %d under a freeze", h)
	}

	engine.ReleaseTransfer("people")
	appendRows(test, engine, "people", types.Record{"a": 3})

	if _, err := engine.SealTail(ctx, "people", true); err != nil {
		test.Fatal(err)
	}

	if err := engine.DeleteNamespace(ctx, "people"); err != nil {
		test.Fatal(err)
	}

	appendRows(test, engine, "people", types.Record{"a": 4})
}

// TestFrozenNamespaceRefusesNonWALAppends covers the non-WAL append path.
func TestFrozenNamespaceRefusesNonWALAppends(test *testing.T) {
	ctx := context.Background()
	engine := newTestEngine(test)
	appendRows(test, engine, "plain", types.Record{"a": 1})
	if _, err := engine.SealTail(ctx, "plain", true); err != nil {
		test.Fatal(err)
	}

	if _, err := engine.Append(ctx, "plain", []types.Record{{"a": 2}}); !errors.Is(err, ErrNamespaceFrozen) {
		test.Fatalf("err = %v, want ErrNamespaceFrozen", err)
	}
}

func TestCheckContiguous(test *testing.T) {
	b := func(from, to int64) *types.Block { return &types.Block{RowStart: from, RowEnd: to} }
	cases := []struct {
		name   string
		blocks []*types.Block
		head   int64
		ok     bool
	}{
		{"empty", nil, 0, true},
		{"two blocks, out of order", []*types.Block{b(10, 19), b(0, 9)}, 20, true},
		{"gap", []*types.Block{b(0, 9), b(20, 29)}, 30, false},
		{"overlap", []*types.Block{b(0, 9), b(5, 14)}, 15, false},
		{"short", []*types.Block{b(0, 9)}, 20, false},
		{"does not start at 0", []*types.Block{b(5, 9)}, 10, false},
	}
	for _, c := range cases {
		if err := CheckContiguous(c.blocks, c.head); (err == nil) != c.ok {
			test.Fatalf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// TestFailedSealLeavesNoFreeze: a seal that fails answers an error and does
// not leave the namespace frozen.
func TestFailedSealLeavesNoFreeze(test *testing.T) {
	ctx := context.Background()
	engine := newIndexedEngine(test, test.TempDir())
	appendRows(test, engine, "people", types.Record{"a": 1}, types.Record{"a": 2})
	engine.sealErr = func() error { return errors.New("seal held off by the test") }
	if _, err := engine.SealTail(ctx, "people", true); err == nil {
		test.Fatal("the seal error was not answered")
	}

	// Checked on the mark itself: after a failed seal the engine's own
	// segment state is what it is (pre-existing), so an append would say
	// nothing about the freeze.
	if engine.isFrozen("people") {
		test.Fatal("a failed seal left the namespace frozen")
	}
}

// TestSealTailAfterARotationThenAppend: a rotation opens a fresh, EMPTY active
// segment (and its WAL file) at the next row. A forced seal drops that empty
// active; it must also remove its WAL file, or the next append opens a new
// segment at the same row and fails with "file exists". Seen on CI as a flaky
// TestSealTailNeverLeavesAnAcknowledgedRowOut.
func TestSealTailAfterARotationThenAppend(test *testing.T) {
	ctx := context.Background()
	engine := newIndexedEngine(test, test.TempDir())

	// MaxRowsPerFile is 3: the third row rotates, and an empty active opens at row 3.
	for i := 0; i < 3; i++ {
		if _, err := engine.Append(ctx, "rot", []types.Record{{"i": int64(i)}}); err != nil {
			test.Fatal(err)
		}
	}

	head, err := engine.SealTail(ctx, "rot", false)
	if err != nil {
		test.Fatal(err)
	}

	if head != 3 {
		test.Fatalf("head %d, want 3", head)
	}

	if _, err := engine.Append(ctx, "rot", []types.Record{{"i": int64(3)}}); err != nil {
		test.Fatalf("append after the seal: %v", err)
	}
}
