package engine

import (
	"context"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
)

// newIndexedEngine opens a WAL-mode engine that seals every three rows, so
// a handful of appends exercise the memtable, the seal, and the blocks.
func newIndexedEngine(test *testing.T, directory string) *Engine {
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

var byName = []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}

func appendRows(test *testing.T, engine *Engine, namespace string, records ...types.Record) {
	test.Helper()

	for _, record := range records {
		if _, err := engine.Append(context.Background(), namespace, []types.Record{record}); err != nil {
			test.Fatal(err)
		}
	}
}

func lookupName(test *testing.T, engine *Engine, namespace, name string) []int64 {
	test.Helper()

	found, release, err := engine.IndexOf(context.Background(), namespace, "by_name")
	if err != nil {
		test.Fatal(err)
	}

	defer release()
	positions, err := found.(index.PointIndex).Lookup(context.Background(), name)
	if err != nil {
		test.Fatal(err)
	}

	return positions
}

func expect(test *testing.T, what string, got []int64, want ...int64) {
	test.Helper()

	if len(got) == 0 && len(want) == 0 {
		return
	}

	if !reflect.DeepEqual(got, want) {
		test.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

// Rows appended after the declaration are found as soon as Append returns,
// across seals, and again after a clean restart, where nothing is
// replayed and the marks are at the head.
func TestIndexFollowsAppendsAcrossSealsAndRestart(test *testing.T) {
	directory := test.TempDir()
	engine := newIndexedEngine(test, directory)
	ctx := context.Background()

	if err := engine.SetIndexes(ctx, "people", byName); err != nil {
		test.Fatal(err)
	}

	appendRows(test, engine, "people",
		types.Record{"name": "alice"}, types.Record{"name": "bob"}, types.Record{"name": "alice"},
		types.Record{"name": "carol"}, types.Record{"name": "alice"})
	expect(test, "alice live", lookupName(test, engine, "people", "alice"), 0, 2, 4)
	expect(test, "carol live", lookupName(test, engine, "people", "carol"), 3)

	if err := engine.Close(); err != nil {
		test.Fatal(err)
	}

	reopened := newIndexedEngine(test, directory)
	if states, err := reopened.IndexStates(ctx, "people"); err != nil || states != nil {
		test.Fatalf("a heartbeat opened the indexes: %v (%v)", states, err)
	}

	expect(test, "alice after restart", lookupName(test, reopened, "people", "alice"), 0, 2, 4)

	states, err := reopened.IndexStates(ctx, "people")
	if err != nil || states["by_name"].BuiltThrough != 4 {
		test.Fatalf("states after restart %+v (%v), want built through 4", states, err)
	}

	appendRows(test, reopened, "people", types.Record{"name": "bob"})
	expect(test, "bob after restart", lookupName(test, reopened, "people", "bob"), 1, 5)
}

// An index declared after the data is backfilled from position zero
// through the same replay, over sealed blocks and the unsealed tail alike.
func TestIndexDeclaredLaterIsBackfilled(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()

	appendRows(test, engine, "people",
		types.Record{"name": "alice"}, types.Record{"name": "bob"}, types.Record{"name": "alice"},
		types.Record{"name": "alice"})
	if err := engine.SetIndexes(ctx, "people", byName); err != nil {
		test.Fatal(err)
	}

	expect(test, "alice backfilled", lookupName(test, engine, "people", "alice"), 0, 2, 3)

	// Dropping the declaration removes the index and its files.
	if err := engine.SetIndexes(ctx, "people", nil); err != nil {
		test.Fatal(err)
	}

	if _, release, err := engine.IndexOf(ctx, "people", "by_name"); err == nil {
		release()
		test.Fatal("a dropped index still answers")
	}

	if _, err := os.Stat(engine.indexDirectory("people")); !os.IsNotExist(err) {
		test.Fatalf("index directory survives a drop: %v", err)
	}
}

// Cutting a namespace back to a fork cuts its index to the same head, and
// the adopted rows that follow are indexed at their positions.
func TestIndexFollowsTruncateToFork(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()

	if err := engine.SetIndexes(ctx, "people", byName); err != nil {
		test.Fatal(err)
	}

	appendRows(test, engine, "people",
		types.Record{"name": "alice"}, types.Record{"name": "bob"}, types.Record{"name": "alice"},
		types.Record{"name": "alice"}, types.Record{"name": "alice"})
	if _, err := engine.TruncateToFork(ctx, "people", 3, "test"); err != nil {
		test.Fatal(err)
	}

	expect(test, "alice after truncate", lookupName(test, engine, "people", "alice"), 0, 2)

	if _, err := engine.AppendAt(ctx, "people", []types.Record{{"name": "zed"}, {"name": "alice"}}, 3); err != nil {
		test.Fatal(err)
	}

	expect(test, "adopted zed", lookupName(test, engine, "people", "zed"), 3)
	expect(test, "adopted alice", lookupName(test, engine, "people", "alice"), 0, 2, 4)
}

// Deleting a namespace deletes its indexes with it.
func TestDeleteNamespaceDropsItsIndexes(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()

	if err := engine.SetIndexes(ctx, "people", byName); err != nil {
		test.Fatal(err)
	}

	appendRows(test, engine, "people", types.Record{"name": "alice"})
	if err := engine.DeleteNamespace(ctx, "people"); err != nil {
		test.Fatal(err)
	}

	if _, err := os.Stat(engine.indexDirectory("people")); !os.IsNotExist(err) {
		test.Fatalf("index directory survives a delete: %v", err)
	}
}

// A reader's first touch of the indexes takes no namespace lock, so a
// delete can run while that open is in progress. The delete waits for the
// open, then closes its store and removes the directory. Before the fix
// the delete removed the directory under the open, and the open then kept
// a store for a namespace that no longer existed.
func TestDeleteNamespaceWaitsForAFirstTouchOpen(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()
	if err := engine.SetIndexes(ctx, "people", byName); err != nil {
		test.Fatal(err)
	}

	appendRows(test, engine, "people", types.Record{"name": "alice"}, types.Record{"name": "bob"})
	engine.closeIndexes("people") // what the idle janitor does

	deleted := make(chan error, 1)
	var once sync.Once
	engine.indexes.beforeOpen = func(namespace string) {
		once.Do(func() {
			go func() { deleted <- engine.DeleteNamespace(ctx, namespace) }()
			// Without the fix the delete finishes during the open. With
			// it the delete waits for the open, so this wait ends at its
			// bound.
			select {
			case err := <-deleted:
				deleted <- err
			case <-time.After(200 * time.Millisecond):
			}
		})
	}

	_, release, err := engine.IndexOf(ctx, "people", "by_name") // a reader's first touch
	release()
	if err := <-deleted; err != nil {
		test.Fatal(err)
	}

	if open := engine.IndexStoresOpen(); open != 0 {
		test.Fatalf("%d index stores open after the delete (the first touch answered %v)", open, err)
	}

	if _, statErr := os.Stat(engine.indexDirectory("people")); !os.IsNotExist(statErr) {
		test.Fatalf("index directory survives a delete that ran during an open: %v (the first touch answered %v)", statErr, err)
	}
}

var byEmbedding = []index.Definition{{Name: "by_embedding", Type: "vector", Column: "embedding", Dimensions: 2, Metric: index.MetricCosine, Model: "test-model"}}

func nearestIDs(test *testing.T, engine *Engine, namespace string, query []float32, k int) []int64 {
	test.Helper()

	found, release, err := engine.IndexOf(context.Background(), namespace, "by_embedding")
	if err != nil {
		test.Fatal(err)
	}

	defer release()
	hits, err := found.(index.VectorIndex).Nearest(context.Background(), "test-model", query, k, nil)
	if err != nil {
		test.Fatal(err)
	}

	positions := make([]int64, len(hits))
	for at, hit := range hits {
		positions[at] = hit.Position
	}

	return positions
}

// A vector column written as JSON arrives canonical, is searchable when the
// append returns, survives seals and a restart, and a wrong-length vector
// is refused before anything is written.
func TestVectorIndexThroughTheEngine(test *testing.T) {
	directory := test.TempDir()
	engine := newIndexedEngine(test, directory)
	ctx := context.Background()

	if err := engine.SetIndexes(ctx, "sessions", byEmbedding); err != nil {
		test.Fatal(err)
	}

	appendRows(test, engine, "sessions",
		types.Record{"embedding": []any{1.0, 0.0}}, types.Record{"embedding": []any{0.0, 1.0}},
		types.Record{"embedding": []any{-1.0, 0.0}}, types.Record{"embedding": []any{1.0, 1.0}},
		types.Record{"text": "no vector"})
	expect(test, "live", nearestIDs(test, engine, "sessions", []float32{1, 0}, 3), 0, 3, 1)

	if _, err := engine.Append(ctx, "sessions", []types.Record{{"embedding": []any{1.0}}}); err == nil {
		test.Fatal("a wrong-length vector was appended")
	}

	read, err := engine.Read(ctx, "sessions", 0, 1)
	if err != nil || !reflect.DeepEqual(read.Records[0]["embedding"], []float32{1, 0}) {
		test.Fatalf("the stored column is %#v, want canonical []float32", read.Records[0]["embedding"])
	}

	engine.Close()
	reopened := newIndexedEngine(test, directory)
	expect(test, "after restart", nearestIDs(test, reopened, "sessions", []float32{1, 0}, 3), 0, 3, 1)

	states, err := reopened.IndexStates(ctx, "sessions")
	if err != nil || states["by_embedding"].BuiltThrough < 2 {
		test.Fatalf("vector mark after restart %+v (%v); the block sealed at 3 rows so it should be at least 2", states, err)
	}
}

// A vector index declared over existing data is backfilled, and the blocks
// that sealed before the declaration get their sidecars from catch-up
// seals, so the mark reaches the sealed rows rather than staying at -1.
//
// The seal of the first three rows is asynchronous. The test waits for it
// in the manifest before the declaration; otherwise the seal can come after
// SetIndexes and the mark is still -1 when the test reads it.
func TestVectorIndexDeclaredLaterGetsSidecars(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()

	appendRows(test, engine, "sessions",
		types.Record{"embedding": []any{1.0, 0.0}}, types.Record{"embedding": []any{0.0, 1.0}},
		types.Record{"embedding": []any{-1.0, 0.0}}, types.Record{"embedding": []any{1.0, 1.0}})
	waitForSealed(test, engine, "sessions", 3)
	if err := engine.SetIndexes(ctx, "sessions", byEmbedding); err != nil {
		test.Fatal(err)
	}

	expect(test, "backfilled", nearestIDs(test, engine, "sessions", []float32{1, 0}, 2), 0, 3)

	states, err := engine.IndexStates(ctx, "sessions")
	if err != nil || states["by_embedding"].BuiltThrough != 2 {
		test.Fatalf("mark %+v (%v), want 2: the first block of three rows sealed before the declaration", states, err)
	}
}

// A seal that commits while a declaration opens the indexes, after the
// catch-up read the sealed rows and before the Maintainer is in the
// registry, still reaches the index. Before the fix that seal found nothing
// open: its block got no sidecar, and the mark stayed at -1 while the index
// reported ready.
func TestSealDuringDeclarationReachesTheIndex(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()

	gate := make(chan struct{})
	engine.beforeSeal = func() { <-gate }
	appendRows(test, engine, "sessions",
		types.Record{"embedding": []any{1.0, 0.0}}, types.Record{"embedding": []any{0.0, 1.0}},
		types.Record{"embedding": []any{-1.0, 0.0}}, types.Record{"embedding": []any{1.0, 1.0}})

	var once sync.Once
	engine.indexes.afterCatchUp = func(namespace string) {
		once.Do(func() {
			close(gate) // the seal of the first three rows goes on now
			waitForSealed(test, engine, namespace, 3)
			// Without the fix the seal finishes in this window and its
			// block is lost. With the fix it waits for the open, so this
			// wait ends at its bound.
			for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if view := engine.loadView(namespace); view == nil || len(view.pending) == 0 {
					return
				}
			}
		})
	}

	if err := engine.SetIndexes(ctx, "sessions", byEmbedding); err != nil {
		test.Fatal(err)
	}

	waitForRetired(test, engine, "sessions") // the seal, its index call included, is done
	states, err := engine.IndexStates(ctx, "sessions")
	if err != nil || states["by_embedding"].BuiltThrough != 2 {
		test.Fatalf("mark %+v (%v), want 2: the block of three rows sealed during the declaration", states, err)
	}
}

// The first touch after an idle close (or a restart) opens the indexes
// with the same catch-up as a declaration, so it has the same window: a
// seal that commits after the catch-up read and before the Maintainer is
// in the registry. That seal still reaches the index.
func TestSealDuringFirstTouchReachesTheIndex(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()
	if err := engine.SetIndexes(ctx, "sessions", byEmbedding); err != nil {
		test.Fatal(err)
	}

	gate := make(chan struct{})
	engine.beforeSeal = func() { <-gate }
	appendRows(test, engine, "sessions",
		types.Record{"embedding": []any{1.0, 0.0}}, types.Record{"embedding": []any{0.0, 1.0}},
		types.Record{"embedding": []any{-1.0, 0.0}}, types.Record{"embedding": []any{1.0, 1.0}})
	engine.closeIndexes("sessions") // what the idle janitor does

	var once sync.Once
	engine.indexes.afterCatchUp = func(namespace string) {
		once.Do(func() {
			close(gate) // the seal of the first three rows goes on now
			waitForSealed(test, engine, namespace, 3)
			// Without the fix the seal finishes in this window and its
			// block is lost. With the fix it waits for the open, so this
			// wait ends at its bound.
			for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if view := engine.loadView(namespace); view == nil || len(view.pending) == 0 {
					return
				}
			}
		})
	}

	_, release, err := engine.IndexOf(ctx, "sessions", "by_embedding") // a reader's first touch
	if err != nil {
		test.Fatal(err)
	}
	release()

	waitForRetired(test, engine, "sessions") // the seal, its index call included, is done
	states, err := engine.IndexStates(ctx, "sessions")
	if err != nil || states["by_embedding"].BuiltThrough != 2 {
		test.Fatalf("mark %+v (%v), want 2: the block of three rows sealed during the first touch", states, err)
	}
}

// A declaration that cannot be built is refused without leaving a
// declaration behind, so the namespace stays writable.
func TestFailedDeclarationLeavesNamespaceWritable(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()
	appendRows(test, engine, "people", types.Record{"name": "alice"})

	bad := []index.Definition{{Name: "by_region", Type: "bitmap", Column: "region"}}
	if err := engine.SetIndexes(ctx, "people", bad); err == nil {
		test.Fatal("a bitmap declaration was accepted")
	}

	if definitions, _ := engine.IndexDefinitions("people"); definitions != nil {
		test.Fatalf("a failed declaration was persisted: %v", definitions)
	}

	appendRows(test, engine, "people", types.Record{"name": "bob"})
	if read, err := engine.Read(ctx, "people", 0, 10); err != nil || read.TotalRows != 2 {
		test.Fatalf("the namespace is not writable after a failed declaration: %v (%v)", read, err)
	}
}
