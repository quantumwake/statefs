package engine

import (
	"context"
	"reflect"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// newRowsTestEngine opens a WAL-mode engine that seals every three rows, so
// a handful of appends exercise both sealed blocks and the unsealed tail.
// Copied from newIndexedEngine (index_test.go) under another name per the
// task's instruction not to edit that file.
func newRowsTestEngine(test *testing.T, directory string) *Engine {
	test.Helper()

	config := DefaultConfig()
	config.LocalPath = directory + "/blocks"
	config.ManifestPath = directory + "/statefs.db"
	config.WALEnabled = true
	config.MaxRowsPerFile = 3

	engine, err := NewEngine(config, nil)
	if err != nil {
		test.Fatalf("new engine: %v", err)
	}

	test.Cleanup(func() { engine.Close() })
	return engine
}

// rowsAppend appends one record per call, so positions are predictable:
// the first append lands at position 0, the second at 1, and so on.
func rowsAppend(test *testing.T, engine *Engine, namespace string, n int) {
	test.Helper()

	for i := 0; i < n; i++ {
		record := types.Record{"n": i}
		if _, err := engine.Append(context.Background(), namespace, []types.Record{record}); err != nil {
			test.Fatalf("append %d: %v", i, err)
		}
	}
}

// TestRowsOrderAndDuplicates checks that Rows answers in the caller's
// order, including a repeated position, across a mix of sealed blocks
// (MaxRowsPerFile=3) and the unsealed tail.
func TestRowsOrderAndDuplicates(test *testing.T) {
	engine := newRowsTestEngine(test, test.TempDir())
	ns := "rows-order"
	rowsAppend(test, engine, ns, 10) // positions 0..9: blocks at 0-2,3-5,6-8; tail holds 9

	got, err := engine.Rows(context.Background(), ns, []int64{7, 1, 1, 9})
	if err != nil {
		test.Fatalf("rows: %v", err)
	}

	wantPositions := []int64{7, 1, 1, 9}
	if len(got) != len(wantPositions) {
		test.Fatalf("got %d rows, want %d: %+v", len(got), len(wantPositions), got)
	}

	for i, want := range wantPositions {
		if got[i].Position != want {
			test.Fatalf("row %d: position %d, want %d", i, got[i].Position, want)
		}

		if n := recordInt(test, got[i].Record["n"]); n != want {
			test.Fatalf("row %d: record %+v does not carry n=%d", i, got[i].Record, want)
		}
	}

	// The two occurrences of position 1 must carry the identical record.
	if !reflect.DeepEqual(got[1].Record, got[2].Record) {
		test.Fatalf("duplicate position answered different records: %+v vs %+v", got[1].Record, got[2].Record)
	}
}

// TestRowsPastHeadOmitted checks that a position at or beyond the
// namespace's head is left out of the answer rather than erroring, and
// that the rest of the request still comes back.
func TestRowsPastHeadOmitted(test *testing.T) {
	engine := newRowsTestEngine(test, test.TempDir())
	ns := "rows-past-head"
	rowsAppend(test, engine, ns, 3) // positions 0..2

	got, err := engine.Rows(context.Background(), ns, []int64{2, 5, 0})
	if err != nil {
		test.Fatalf("rows: %v", err)
	}

	if len(got) != 2 {
		test.Fatalf("got %d rows, want 2 (position 5 omitted): %+v", len(got), got)
	}

	if got[0].Position != 2 || got[1].Position != 0 {
		test.Fatalf("order not preserved with an omission: %+v", got)
	}
}

// TestRowsAdjacentRunSharesOneRead checks that a run of adjacent positions
// spanning two sealed blocks answers correctly — the run-grouping must not
// stop a Read short at a block boundary.
func TestRowsAdjacentRunSharesOneRead(test *testing.T) {
	engine := newRowsTestEngine(test, test.TempDir())
	ns := "rows-run"
	rowsAppend(test, engine, ns, 9) // three sealed blocks of 3

	got, err := engine.Rows(context.Background(), ns, []int64{2, 3, 4, 5})
	if err != nil {
		test.Fatalf("rows: %v", err)
	}

	want := []int64{2, 3, 4, 5}
	if len(got) != len(want) {
		test.Fatalf("got %d rows, want %d: %+v", len(got), len(want), got)
	}

	for i, position := range want {
		if got[i].Position != position {
			test.Fatalf("row %d: position %d, want %d", i, got[i].Position, position)
		}
	}
}

// TestRowsEmptyRequest checks the trivial input answers nothing, no error.
func TestRowsEmptyRequest(test *testing.T) {
	engine := newRowsTestEngine(test, test.TempDir())
	got, err := engine.Rows(context.Background(), "rows-empty", nil)
	if err != nil {
		test.Fatalf("rows: %v", err)
	}

	if got != nil {
		test.Fatalf("got %+v, want nil", got)
	}
}

// recordInt reads back the "n" column regardless of which numeric Go type
// it round-tripped as (int in the tail's memtable, a wider numeric type
// once a block is written and re-parsed).
func recordInt(test *testing.T, value any) int64 {
	test.Helper()

	switch typed := value.(type) {
	case int:
		return int64(typed)
	case int64:
		return typed
	case float64:
		return int64(typed)
	default:
		test.Fatalf("unexpected type %T for n", value)
		return -1
	}
}

// TestCoalescedRunsGrouping checks the grouping: positions within
// coalesceGap of each other share one run (they share a block, and a
// second Read of it costs more than the rows skipped), and a wider gap
// starts a new one.
func TestCoalescedRunsGrouping(test *testing.T) {
	got := coalescedRuns(sortedUniquePositions([]int64{5, 1, 2, 9, 3, 1}))
	want := []positionRun{{start: 1, end: 9}}
	if !reflect.DeepEqual(got, want) {
		test.Fatalf("near positions: got %+v, want %+v", got, want)
	}

	// One past the gap, measured from the run's end (2), starts a new run.
	beyond := int64(2) + coalesceGap + 1
	got = coalescedRuns(sortedUniquePositions([]int64{1, 2, beyond, 5000}))
	want = []positionRun{{start: 1, end: 2}, {start: beyond, end: beyond}, {start: 5000, end: 5000}}
	if !reflect.DeepEqual(got, want) {
		test.Fatalf("far positions: got %+v, want %+v", got, want)
	}

	if got := coalescedRuns(nil); got != nil {
		test.Fatalf("no positions: got %+v, want nil", got)
	}
}

// TestRowsCoalescedRunDropsUnwanted checks that the rows read only to
// bridge a gap inside a run never appear in the answer: the caller gets
// exactly the positions it asked for, no more.
func TestRowsCoalescedRunDropsUnwanted(test *testing.T) {
	engine := newRowsTestEngine(test, test.TempDir())
	ns := "rows-coalesced"
	rowsAppend(test, engine, ns, 20)

	// 2 and 17 are 15 apart — inside coalesceGap, so one Read covers
	// 2..17 and the fourteen rows between them are read and dropped.
	got, err := engine.Rows(context.Background(), ns, []int64{2, 17})
	if err != nil {
		test.Fatalf("rows: %v", err)
	}

	if len(got) != 2 || got[0].Position != 2 || got[1].Position != 17 {
		test.Fatalf("got %+v, want exactly positions 2 and 17", got)
	}
}

// TestIsWantedMembership checks the binary-search membership test that
// keeps a coalesced run's bridging rows out of the answer.
func TestIsWantedMembership(test *testing.T) {
	wanted := []int64{2, 17, 400}
	for _, position := range wanted {
		if !isWanted(wanted, position) {
			test.Fatalf("position %d should be wanted", position)
		}
	}

	for _, position := range []int64{0, 1, 3, 16, 18, 399, 401} {
		if isWanted(wanted, position) {
			test.Fatalf("position %d should not be wanted", position)
		}
	}

	if isWanted(nil, 1) {
		test.Fatal("nothing is wanted from an empty request")
	}
}
