package index

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// A batch that starts past what an index has seen is refused, nothing is
// written, and a later open replays the gap.
func TestAppendPastTheIndexIsRefused(test *testing.T) {
	directory := test.TempDir()
	records := rows{{"id": "a"}, {"id": "b"}, {"id": "c"}, {"id": "d"}, {"id": "e"}, {"id": "f"}}
	maintainer := open(test, directory, rows{}, byID)
	rows(records[:3]).appendThrough(test, maintainer, 0)

	err := maintainer.OnAppend(5, []types.Record{records[5]})
	if !errors.Is(err, ErrBehind) {
		test.Fatalf("an append past the index answered %v, want ErrBehind", err)
	}

	expectPositions(test, "nothing written", lookup(test, maintainer, "by_id", "f"))
	if maintainer.States()["by_id"].BuiltThrough != 2 {
		test.Fatalf("mark moved to %d", maintainer.States()["by_id"].BuiltThrough)
	}

	maintainer.Close()
	reopened := open(test, directory, records, byID)
	expectPositions(test, "after replay", lookup(test, reopened, "by_id", "f"), 5)
	expectPositions(test, "the gap", lookup(test, reopened, "by_id", "d"), 3)
}

// Replaying for a newly declared index never moves an existing index's
// mark backward, so an index ahead of a shortened namespace stays ahead
// and the cut that follows finds it.
func TestReplayForANewIndexNeverMovesAnotherBack(test *testing.T) {
	directory := test.TempDir()
	records := rows{{"id": "a", "seq": 1}, {"id": "b", "seq": 2}, {"id": "a", "seq": 3}, {"id": "a", "seq": 4}, {"id": "a", "seq": 5}}
	first := open(test, directory, rows{}, byID)
	records.appendThrough(test, first, 0)
	first.Close()

	// The namespace was cut to three rows meanwhile; by_seq is new.
	shortened := rows(records[:3])
	reopened := open(test, directory, shortened, byID, bySeq)
	states := reopened.States()
	if states["by_id"].BuiltThrough != 4 || states["by_seq"].BuiltThrough != 2 {
		test.Fatalf("marks after replay %+v, want by_id still 4 and by_seq 2", states)
	}

	if err := reopened.OnTruncate(context.Background(), 3); err != nil {
		test.Fatal(err)
	}

	expectPositions(test, "by_id after the cut", lookup(test, reopened, "by_id", "a"), 0, 2)
	if reopened.States()["by_id"].BuiltThrough != 2 {
		test.Fatalf("by_id mark %d after the cut, want 2", reopened.States()["by_id"].BuiltThrough)
	}
}

// A name declared again over another column is rebuilt from scratch, and
// a name no longer declared leaves nothing behind.
func TestRedeclaredAndUndeclaredIndexesAreDropped(test *testing.T) {
	directory := test.TempDir()
	records := rows{{"name": "alice", "email": "a@x"}, {"name": "bob", "email": "b@x"}}
	first := open(test, directory, rows{}, Definition{Name: "by_x", Type: "hash", Column: "name"}, bySeq)
	records.appendThrough(test, first, 0)
	first.Close()

	second := open(test, directory, records, Definition{Name: "by_x", Type: "hash", Column: "email"})
	expectPositions(test, "old column", lookup(test, second, "by_x", "alice"))
	expectPositions(test, "new column", lookup(test, second, "by_x", "b@x"), 1)

	stored, err := second.(*maintainer).store.definitions()
	if err != nil || len(stored) != 1 {
		test.Fatalf("stored definitions %v (%v), want only by_x", stored, err)
	}

	prefix := indexPrefix("by_seq")
	if leftovers, _ := second.(*maintainer).store.positions(prefix, upperBound(prefix)); len(leftovers) != 0 {
		test.Fatalf("by_seq left %v behind", leftovers)
	}
}

// sidecarRecords is seven rows over one column, enough for two sealed
// blocks and a tail.
var sidecarRecords = rows{
	{"embedding": []any{1.0, 0.0}}, {"embedding": []any{1.0, 0.1}}, {"embedding": []any{1.0, 0.2}},
	{"embedding": []any{1.0, 0.3}}, {"embedding": []any{1.0, 0.4}}, {"embedding": []any{1.0, 0.5}},
	{"embedding": []any{1.0, 0.6}},
}

// A sidecar a crash left unsound ends the covered prefix: it and
// everything after it are deleted, and replay rebuilds from there. Both
// shapes of damage a crash leaves are checked, because sidecars are
// written without an fsync: a file cut short, and a file of exactly the
// length its header describes whose body never reached the disk. Only the
// checksum catches the second.
func TestTornSidecarEndsTheCoveredPrefix(test *testing.T) {
	damages := map[string]func(*testing.T, string){
		"cut short":                cutSidecarShort,
		"right length, wrong body": corruptSidecarBody,
	}

	for damage, apply := range damages {
		test.Run(damage, func(test *testing.T) {
			directory := test.TempDir()
			first := open(test, directory, rows{}, byEmbedding)
			sidecarRecords.appendThrough(test, first, 0)
			first.OnSeal(context.Background(), 0, 2)
			first.OnSeal(context.Background(), 3, 5)
			first.Close()

			torn := filepath.Join(directory, "by_embedding", sidecarName(3, 5))
			apply(test, torn)

			reopened := open(test, directory, sidecarRecords, byEmbedding)
			if mark := reopened.States()["by_embedding"].BuiltThrough; mark != 2 {
				test.Fatalf("mark %d after a torn sidecar, want 2", mark)
			}

			if _, err := os.Stat(torn); !os.IsNotExist(err) {
				test.Fatal("the torn sidecar survived")
			}

			expectPositions(test, "after replay", nearest(test, reopened, []float32{1, 0.6}, 1, nil), 6)
			expectPositions(test, "every row", nearest(test, reopened, []float32{1, 0}, 7, nil), 0, 1, 2, 3, 4, 5, 6)
		})
	}
}

// cutSidecarShort is the crash that leaves half a file behind.
func cutSidecarShort(test *testing.T, path string) {
	test.Helper()

	info, err := os.Stat(path)
	if err != nil {
		test.Fatal(err)
	}

	if err := os.Truncate(path, info.Size()/2); err != nil {
		test.Fatal(err)
	}
}

// corruptSidecarBody is the crash that leaves a file of the right length
// whose last bytes are not the ones that were written: the file system
// allocated the blocks and what reaches them after a crash is zeroes or
// whatever stood there before.
func corruptSidecarBody(test *testing.T, path string) {
	test.Helper()

	contents, err := os.ReadFile(path)
	if err != nil {
		test.Fatal(err)
	}

	for at := len(contents) - 8; at < len(contents); at++ {
		contents[at] ^= 0xff
	}

	if err := os.WriteFile(path, contents, 0o644); err != nil {
		test.Fatal(err)
	}
}

// A sidecar written by a build from before the checksum still opens and is
// still adopted: version 1 carries no checksum field and is taken on its
// length, exactly as the build that wrote it took it.
func TestVersionOneSidecarsStillOpen(test *testing.T) {
	directory := test.TempDir()
	first := open(test, directory, rows{}, byEmbedding)
	sidecarRecords.appendThrough(test, first, 0)
	first.OnSeal(context.Background(), 0, 2)
	first.Close()

	path := filepath.Join(directory, "by_embedding", sidecarName(0, 2))
	if err := os.WriteFile(path, downgradedSidecar(test, path), 0o644); err != nil {
		test.Fatal(err)
	}

	reopened := open(test, directory, sidecarRecords, byEmbedding)
	if mark := reopened.States()["by_embedding"].BuiltThrough; mark != 2 {
		test.Fatalf("mark %d from a version 1 sidecar, want 2: it was not adopted", mark)
	}

	expectPositions(test, "every row", nearest(test, reopened, []float32{1, 0}, 7, nil), 0, 1, 2, 3, 4, 5, 6)
}

// downgradedSidecar answers the version 1 file an older build would have
// written for the same rows: the version byte back to 1 and the checksum
// field, the four bytes that close a version 2 header, taken out.
func downgradedSidecar(test *testing.T, path string) []byte {
	test.Helper()

	contents, err := os.ReadFile(path)
	if err != nil {
		test.Fatal(err)
	}

	header := sidecarFixedBytes + len(byEmbedding.Model)
	contents[len(sidecarMagic)] = 1
	return append(contents[:header:header], contents[header+sidecarChecksumBytes:]...)
}

// Every call after Close answers ErrClosed instead of reaching the store.
func TestCallsAfterCloseAnswerErrClosed(test *testing.T) {
	maintainer := open(test, test.TempDir(), rows{}, byID)
	maintainer.Close()

	if err := maintainer.OnSeal(context.Background(), 0, 0); !errors.Is(err, ErrClosed) {
		test.Fatalf("OnSeal after close: %v", err)
	}

	if err := maintainer.OnAppend(0, []types.Record{{"id": "a"}}); !errors.Is(err, ErrClosed) {
		test.Fatalf("OnAppend after close: %v", err)
	}

	if err := maintainer.OnTruncate(context.Background(), 0); !errors.Is(err, ErrClosed) {
		test.Fatalf("OnTruncate after close: %v", err)
	}
}

// A truncate below a vector index's sealed mark still drops the tail rows
// above the fork.
func TestTruncateBelowTheSidecarMarkDropsTailRows(test *testing.T) {
	indexed := open(test, test.TempDir(), rows{}, byEmbedding)
	vectorRecords.appendThrough(test, indexed, 0)
	indexed.OnSeal(context.Background(), 0, 1)

	if err := indexed.OnTruncate(context.Background(), 3); err != nil {
		test.Fatal(err)
	}

	expectPositions(test, "after truncate at 3", nearest(test, indexed, []float32{1, 0}, 10, nil), 0, 1, 2)
	if next := indexed.(*maintainer).indexes["by_embedding"].expectsNext(); next != 3 {
		test.Fatalf("the vector index expects %d next, want 3", next)
	}

	// The adopted rows land at their positions.
	rows{vectorRecords[0], vectorRecords[1], vectorRecords[2], {"embedding": []any{1.0, 0.0}}}.appendThrough(test, indexed, 3)
	expectPositions(test, "adopted row", nearest(test, indexed, []float32{1, 0}, 1, nil), 0)
	expectPositions(test, "all rows: the two (1,0) rows tie, then (0,1), then (-1,0)", nearest(test, indexed, []float32{1, 0}, 10, nil), 0, 3, 1, 2)
}

// Searching while seals move rows from the tail to sidecars never misses
// a row and never answers it twice.
func TestNearestSeesEveryRowAcrossConcurrentSeals(test *testing.T) {
	indexed := open(test, test.TempDir(), rows{}, byEmbedding)
	const total = 400
	records := make(rows, total)
	for position := range records {
		records[position] = types.Record{"embedding": []any{1.0, float64(position) / total}}
	}

	records.appendThrough(test, indexed, 0)

	var wait sync.WaitGroup
	wait.Add(2)
	go func() {
		defer wait.Done()
		for rowEnd := int64(9); rowEnd < total; rowEnd += 10 {
			if err := indexed.OnSeal(context.Background(), rowEnd-9, rowEnd); err != nil {
				test.Error(err)
				return
			}
		}
	}()

	go func() {
		defer wait.Done()
		for round := 0; round < 200; round++ {
			hits := nearest(test, indexed, []float32{1, 0.5}, total, nil)
			if len(hits) != total {
				test.Errorf("round %d answered %d rows, want %d", round, len(hits), total)
				return
			}
		}
	}()

	wait.Wait()
}
