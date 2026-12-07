package index

import (
	"context"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/quantumwake/statefs/pkg/types"
)

// rows stands in for the engine: the records of one namespace in append
// order, a record's POSITION being its offset here, which is exactly what
// the engine guarantees. It is both the WAL the tap is fed from and the
// RowScanner recovery replays through.
type rows []types.Record

func (records rows) ScanFrom(ctx context.Context, position int64, visit func(int64, types.Record) error) error {
	for ; position < int64(len(records)); position++ {
		if err := visit(position, records[position]); err != nil {
			return err
		}
	}

	return nil
}

// appendThrough feeds records[from:] to the tap one row at a time, as the
// engine's append path would as each arrives.
func (records rows) appendThrough(test *testing.T, target Maintainer, from int64) {
	test.Helper()

	for position := from; position < int64(len(records)); position++ {
		if err := target.OnAppend(position, []types.Record{records[position]}); err != nil {
			test.Fatalf("append at %d: %v", position, err)
		}
	}

	// Tests assert on marks and files right after appending; the apply
	// queue makes those eventual, so the helper brings the store current.
	if err := target.(*maintainer).settle(); err != nil {
		test.Fatalf("settle: %v", err)
	}
}

var (
	byID  = Definition{Name: "by_id", Type: "hash", Column: "id"}
	bySeq = Definition{Name: "by_seq", Type: "btree", Column: "seq"}
)

// open opens a maintainer over the given records with nothing to replay,
// so tests that exercise the tap start from an empty store.
func open(test *testing.T, directory string, scanner RowScanner, definitions ...Definition) Maintainer {
	test.Helper()

	maintainer, err := Open(context.Background(), directory, definitions, scanner, Options{})
	if err != nil {
		test.Fatal(err)
	}

	test.Cleanup(func() { maintainer.Close() })
	return maintainer
}

func lookup(test *testing.T, maintainer Maintainer, name string, key any) []int64 {
	test.Helper()

	index, found := maintainer.Index(name)
	if !found {
		test.Fatalf("no index %q", name)
	}

	positions, err := index.(PointIndex).Lookup(context.Background(), key)
	if err != nil {
		test.Fatal(err)
	}

	return positions
}

func rangeOf(test *testing.T, maintainer Maintainer, name string, low, high any) []int64 {
	test.Helper()

	index, _ := maintainer.Index(name)
	positions, err := index.(RangeIndex).Range(context.Background(), low, high)
	if err != nil {
		test.Fatal(err)
	}

	return positions
}

func expectPositions(test *testing.T, what string, got []int64, want ...int64) {
	test.Helper()

	if len(got) == 0 && len(want) == 0 {
		return
	}

	if !reflect.DeepEqual(got, want) {
		test.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

// One record in, its position out; the same value twice answers both,
// oldest first; a value nobody wrote answers nothing; a record without the
// column is skipped, because records are schemaless.
func TestLookupAnswersPositions(test *testing.T) {
	records := rows{{"id": "a1"}, {"id": "b2"}, {"id": "a1"}, {"body": "no id here"}}
	maintainer := open(test, test.TempDir(), rows{}, byID)
	records.appendThrough(test, maintainer, 0)

	expectPositions(test, "a1", lookup(test, maintainer, "by_id", "a1"), 0, 2)
	expectPositions(test, "b2", lookup(test, maintainer, "by_id", "b2"), 1)
	expectPositions(test, "unknown", lookup(test, maintainer, "by_id", "never-written"))
	expectPositions(test, "wrong kind", lookup(test, maintainer, "by_id", 42))
}

// Numbers land under one key whatever Go type carried them, and sort as
// numbers rather than as text: 10 is above 9, and -1 is below both.
func TestNumbersAreOneKindInNumericOrder(test *testing.T) {
	records := rows{{"seq": int64(5)}, {"seq": float64(5)}, {"seq": 10}, {"seq": 9}, {"seq": -1}, {"seq": "9"}}
	maintainer := open(test, test.TempDir(), rows{}, bySeq)
	records.appendThrough(test, maintainer, 0)

	expectPositions(test, "int64 and float64 5", lookup(test, maintainer, "by_seq", 5), 0, 1)
	expectPositions(test, "9 as a number, not the string", lookup(test, maintainer, "by_seq", 9), 3)
	expectPositions(test, "range 5..9", rangeOf(test, maintainer, "by_seq", 5, 9), 0, 1, 3)
	expectPositions(test, "range 9..open", rangeOf(test, maintainer, "by_seq", 9, nil), 2, 3)
	expectPositions(test, "range open..0", rangeOf(test, maintainer, "by_seq", nil, 0), 4)
}

// Strings range in byte order, and a zero byte inside one neither ends it
// nor reorders it.
func TestStringRangeAndEmbeddedZeroBytes(test *testing.T) {
	records := rows{{"id": "a"}, {"id": "a\x00"}, {"id": "ab"}, {"id": "b"}}
	maintainer := open(test, test.TempDir(), rows{}, byID)
	records.appendThrough(test, maintainer, 0)

	expectPositions(test, "a\\x00 exactly", lookup(test, maintainer, "by_id", "a\x00"), 1)
	expectPositions(test, "a..ab", rangeOf(test, maintainer, "by_id", "a", "ab"), 0, 1, 2)
}

// The rebuild oracle, the one that matters: a store built live through the
// tap answers the same as one built from nothing by replaying the rows.
func TestLiveBuildEqualsRebuild(test *testing.T) {
	records := rows{{"id": "a1", "seq": 1}, {"id": "b2", "seq": 2}, {"id": "a1", "seq": 3}, {"seq": 4}}

	live := open(test, test.TempDir(), rows{}, byID, bySeq)
	records.appendThrough(test, live, 0)

	rebuilt := open(test, test.TempDir(), records, byID, bySeq)

	for _, key := range []any{"a1", "b2", "missing"} {
		expectPositions(test, "id "+key.(string), lookup(test, rebuilt, "by_id", key), lookup(test, live, "by_id", key)...)
	}

	expectPositions(test, "seq range", rangeOf(test, rebuilt, "by_seq", 2, nil), rangeOf(test, live, "by_seq", 2, nil)...)

	if states := rebuilt.States(); states["by_id"].BuiltThrough != 3 || states["by_seq"].BuiltThrough != 3 {
		test.Fatalf("rebuilt marks %+v, want both built through 3", states)
	}
}

// A crash loses what Pebble had not flushed and nothing else. On reopen
// the marker says how far the flushed state reaches, and replaying the WAL
// from there gives the same answers as before the crash.
func TestCrashLosesOnlyTheUnflushedTail(test *testing.T) {
	records := rows{{"id": "a1"}, {"id": "b2"}, {"id": "a1"}, {"id": "c3"}, {"id": "a1"}}
	fileSystem := vfs.NewCrashableMem()
	directory := "namespace/index"

	beforeCrash, err := Open(context.Background(), directory, []Definition{byID}, rows{}, Options{fileSystem: fileSystem})
	if err != nil {
		test.Fatal(err)
	}

	// Three rows, then a flush: those are durable.
	rows(records[:3]).appendThrough(test, beforeCrash, 0)
	if err := beforeCrash.(*maintainer).store.db.Flush(); err != nil {
		test.Fatal(err)
	}

	// Two more rows that never reach disk.
	records.appendThrough(test, beforeCrash, 3)
	expectPositions(test, "before the crash", lookup(test, beforeCrash, "by_id", "a1"), 0, 2, 4)

	// The process dies: the clone holds only what was synced.
	afterCrash := fileSystem.CrashClone(vfs.CrashCloneCfg{})
	beforeCrash.(*maintainer).store.db.Close()

	// Reopen with the WAL as the scanner: recovery replays from the mark.
	recovered, err := Open(context.Background(), directory, []Definition{byID}, records, Options{fileSystem: afterCrash})
	if err != nil {
		test.Fatal(err)
	}

	defer recovered.Close()
	expectPositions(test, "after replay", lookup(test, recovered, "by_id", "a1"), 0, 2, 4)
	expectPositions(test, "the tail row", lookup(test, recovered, "by_id", "c3"), 3)
}

// A clean close flushes, so the next open finds its mark at the head and
// the replay visits no row.
func TestCleanCloseNeedsNoReplay(test *testing.T) {
	directory := test.TempDir()
	records := rows{{"id": "a1"}, {"id": "a1"}}

	first := open(test, directory, rows{}, byID)
	records.appendThrough(test, first, 0)
	if err := first.Close(); err != nil {
		test.Fatal(err)
	}

	counting := &countingScanner{rows: records}
	reopened := open(test, directory, counting, byID)
	expectPositions(test, "after reopen", lookup(test, reopened, "by_id", "a1"), 0, 1)
	if counting.visited != 0 {
		test.Fatalf("replay visited %d rows after a clean close, want none", counting.visited)
	}

	if reopened.States()["by_id"].BuiltThrough != 1 {
		test.Fatalf("mark %d after a clean close, want 1", reopened.States()["by_id"].BuiltThrough)
	}
}

// countingScanner is rows that also count how many the replay asked for.
type countingScanner struct {
	rows    rows
	visited int
}

func (scanner *countingScanner) ScanFrom(ctx context.Context, position int64, visit func(int64, types.Record) error) error {
	return scanner.rows.ScanFrom(ctx, position, func(position int64, record types.Record) error {
		scanner.visited++
		return visit(position, record)
	})
}

// Replaying rows an index already holds changes nothing: recovery may
// overshoot, and two indexes with different marks share one replay.
func TestReplayIsIdempotentAcrossIndexes(test *testing.T) {
	directory := test.TempDir()
	records := rows{{"id": "a1", "seq": 1}, {"id": "a1", "seq": 2}, {"id": "b2", "seq": 3}}

	// by_id is built through 2 and closed cleanly.
	first := open(test, directory, rows{}, byID)
	records.appendThrough(test, first, 0)
	first.Close()

	// by_seq is declared afterwards: it has no mark and is backfilled from
	// zero, while by_id sees every row again and ignores them all.
	second := open(test, directory, records, byID, bySeq)
	expectPositions(test, "by_id unchanged", lookup(test, second, "by_id", "a1"), 0, 1)
	expectPositions(test, "by_seq backfilled", rangeOf(test, second, "by_seq", nil, nil), 0, 1, 2)

	// Overshooting on the tap is equally harmless.
	records.appendThrough(test, second, 0)
	expectPositions(test, "after an overshooting replay", lookup(test, second, "by_id", "a1"), 0, 1)
}

// Truncating at a fork drops exactly the postings at or above it, moves the
// marks back, and lets the adopted timeline be appended in their place.
func TestTruncateDropsTheSuffixExactly(test *testing.T) {
	records := rows{{"id": "a1", "seq": 1}, {"id": "b2", "seq": 2}, {"id": "a1", "seq": 3}, {"id": "a1", "seq": 4}}
	maintainer := open(test, test.TempDir(), rows{}, byID, bySeq)
	records.appendThrough(test, maintainer, 0)

	if err := maintainer.OnTruncate(context.Background(), 2); err != nil {
		test.Fatal(err)
	}

	expectPositions(test, "a1 after truncate", lookup(test, maintainer, "by_id", "a1"), 0)
	expectPositions(test, "b2 kept", lookup(test, maintainer, "by_id", "b2"), 1)
	expectPositions(test, "seq after truncate", rangeOf(test, maintainer, "by_seq", nil, nil), 0, 1)
	if states := maintainer.States(); states["by_id"].BuiltThrough != 1 || states["by_seq"].BuiltThrough != 1 {
		test.Fatalf("marks %+v after truncate at 2, want 1", states)
	}

	// The adopted timeline replaces the suffix.
	adopted := rows{records[0], records[1], {"id": "z9", "seq": 9}}
	adopted.appendThrough(test, maintainer, 2)
	expectPositions(test, "adopted row", lookup(test, maintainer, "by_id", "z9"), 2)
	expectPositions(test, "old suffix gone", lookup(test, maintainer, "by_id", "a1"), 0)
}

// A declaration this package cannot build yet is refused at Open, by name.
func TestUnsupportedTypeIsRefused(test *testing.T) {
	_, err := Open(context.Background(), test.TempDir(), []Definition{{Name: "by_vec", Type: "vector", Column: "embedding"}}, rows{}, Options{})
	if err == nil {
		test.Fatal("a vector declaration opened; want ErrUnsupportedType")
	}
}
