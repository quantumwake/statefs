package engine

// Tests for the background index build (pkg/index build.go): an index
// declared over a namespace that already holds rows is filled after
// SetIndexes returns, answers for old and new rows once it is ready,
// refuses reads while it builds, keeps the append path open, keeps to the
// member-wide pace, resumes after a restart, and is rebuilt when its
// generation is raised.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
)

// newBuildEngine opens a WAL engine whose index opens build any backlog
// over syncRows in the background at rate rows per second (negative: no
// pace). Blocks seal every 500 rows, so a backfill reads sealed blocks
// and the unsealed tail.
func newBuildEngine(test *testing.T, directory string, syncRows, rate int) *Engine {
	test.Helper()

	config := DefaultConfig()
	config.LocalPath = directory + "/blocks"
	config.ManifestPath = directory + "/statefs.db"
	config.WALEnabled = true
	config.MaxRowsPerFile = 500
	config.IndexSyncBuildRows = syncRows
	config.IndexBuildRowsPerSecond = rate

	engine, err := NewEngine(config, nil)
	if err != nil {
		test.Fatalf("new engine: %v", err)
	}

	test.Cleanup(func() { engine.Close() })
	return engine
}

// appendBulk appends count rows {user: u<i mod 10>, seq: i} from seq
// start, in batches of 500.
func appendBulk(test *testing.T, engine *Engine, namespace string, start, count int) {
	test.Helper()

	for done := 0; done < count; {
		size := min(500, count-done)
		batch := make([]types.Record, size)
		for i := range batch {
			seq := start + done + i
			batch[i] = types.Record{"user": fmt.Sprintf("u%d", seq%10), "seq": seq}
		}

		if _, err := engine.Append(context.Background(), namespace, batch); err != nil {
			test.Fatal(err)
		}

		done += size
	}
}

// indexState answers the one index's reported state.
func indexState(test *testing.T, engine *Engine, namespace, name string) index.State {
	test.Helper()

	states, err := engine.IndexStates(context.Background(), namespace)
	if err != nil {
		test.Fatal(err)
	}

	return states[name]
}

// waitReady waits until the index reports ready, failing after timeout.
func waitReady(test *testing.T, engine *Engine, namespace, name string, timeout time.Duration) {
	test.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if indexState(test, engine, namespace, name).State == index.StateReady {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	test.Fatalf("index %s.%s not ready after %v: %+v", namespace, name, timeout, indexState(test, engine, namespace, name))
}

// lookupUser answers the positions an index named by_user holds for key.
func lookupUser(test *testing.T, engine *Engine, namespace, key string) []int64 {
	test.Helper()

	found, release, err := engine.IndexOf(context.Background(), namespace, "by_user")
	if err != nil {
		test.Fatal(err)
	}

	defer release()
	positions, err := found.(index.PointIndex).Lookup(context.Background(), key)
	if err != nil {
		test.Fatal(err)
	}

	return positions
}

var byUser = []index.Definition{{Name: "by_user", Type: "hash", Column: "user"}}

// checkUser checks the by_user answer for u<key> is exactly the positions
// p with p mod 10 == key, for every p below rows.
func checkUser(test *testing.T, engine *Engine, namespace string, key, rows int) {
	test.Helper()

	got := lookupUser(test, engine, namespace, fmt.Sprintf("u%d", key))
	want := (rows - key + 9) / 10
	if len(got) != want {
		test.Fatalf("u%d: %d positions, want %d", key, len(got), want)
	}

	for _, position := range got {
		if position%10 != int64(key) {
			test.Fatalf("u%d answered position %d", key, position)
		}
	}
}

// An index declared over existing rows is built after SetIndexes returns.
// While it builds it reports building with a rising mark and refuses
// reads through requireReady's rule (State is not ready); appends go on
// and are not held behind it; once ready it answers for the rows that
// existed before the declaration and for the rows appended during and
// after the build.
func TestIndexBuildsInBackgroundOverExistingRows(test *testing.T) {
	engine := newBuildEngine(test, test.TempDir(), 100, 20000)
	ctx := context.Background()
	appendBulk(test, engine, "events", 0, 20000)

	started := time.Now()
	if err := engine.SetIndexes(ctx, "events", byUser); err != nil {
		test.Fatal(err)
	}

	if took := time.Since(started); took > 500*time.Millisecond {
		test.Fatalf("SetIndexes took %v: the backfill ran inside it", took)
	}

	state := indexState(test, engine, "events", "by_user")
	if state.State != index.StateBuilding {
		test.Fatalf("state right after the declaration: %+v, want building", state)
	}

	// Appends during the build are not held behind it.
	for i := 0; i < 5; i++ {
		appendStarted := time.Now()
		appendBulk(test, engine, "events", 20000+i*100, 100)
		if took := time.Since(appendStarted); took > 250*time.Millisecond {
			test.Fatalf("an append during the build took %v", took)
		}
	}

	waitReady(test, engine, "events", "by_user", 30*time.Second)
	appendBulk(test, engine, "events", 20500, 500)

	for key := 0; key < 10; key++ {
		checkUser(test, engine, "events", key, 21000)
	}
}

// The pace is a ceiling on the rows every build reads per second: a
// 20,000-row backlog at 10,000 rows per second cannot finish in much less
// than two seconds (the first step is not paced, so allow one step).
func TestIndexBuildKeepsToThePace(test *testing.T) {
	engine := newBuildEngine(test, test.TempDir(), 100, 10000)
	ctx := context.Background()
	appendBulk(test, engine, "paced", 0, 20000)

	started := time.Now()
	if err := engine.SetIndexes(ctx, "paced", byUser); err != nil {
		test.Fatal(err)
	}

	waitReady(test, engine, "paced", "by_user", 30*time.Second)
	if took := time.Since(started); took < 1500*time.Millisecond {
		test.Fatalf("a 20,000-row build at 10,000 rows/s finished in %v", took)
	}

	checkUser(test, engine, "paced", 3, 20000)
}

// A part-built index survives a restart: the next touch opens it, the
// build goes on from its durable mark, and the finished index is exact.
func TestIndexBuildResumesAfterRestart(test *testing.T) {
	directory := test.TempDir()
	engine := newBuildEngine(test, directory, 100, 5000)
	ctx := context.Background()
	appendBulk(test, engine, "resume", 0, 20000)

	if err := engine.SetIndexes(ctx, "resume", byUser); err != nil {
		test.Fatal(err)
	}

	time.Sleep(400 * time.Millisecond)
	partial := indexState(test, engine, "resume", "by_user")
	if partial.State != index.StateBuilding {
		test.Fatalf("expected a build in progress, got %+v", partial)
	}

	if err := engine.Close(); err != nil {
		test.Fatal(err)
	}

	reopened := newBuildEngine(test, directory, 100, -1)
	appendBulk(test, reopened, "resume", 20000, 100) // the touch that reopens it
	waitReady(test, reopened, "resume", "by_user", 30*time.Second)
	for key := 0; key < 10; key++ {
		checkUser(test, reopened, "resume", key, 20100)
	}
}

// Raising a definition's generation is the rebuild: the index is dropped
// and built again from position zero, and answers exactly as before.
func TestIndexRebuildByGeneration(test *testing.T) {
	engine := newBuildEngine(test, test.TempDir(), 100, -1)
	ctx := context.Background()
	appendBulk(test, engine, "rebuild", 0, 5000)

	if err := engine.SetIndexes(ctx, "rebuild", byUser); err != nil {
		test.Fatal(err)
	}

	waitReady(test, engine, "rebuild", "by_user", 30*time.Second)

	again := []index.Definition{{Name: "by_user", Type: "hash", Column: "user", Generation: 1}}
	if err := engine.SetIndexes(ctx, "rebuild", again); err != nil {
		test.Fatal(err)
	}

	waitReady(test, engine, "rebuild", "by_user", 30*time.Second)
	checkUser(test, engine, "rebuild", 7, 5000)

	definitions, err := engine.IndexDefinitions("rebuild")
	if err != nil || len(definitions) != 1 || definitions[0].Generation != 1 {
		test.Fatalf("definitions after rebuild: %+v (%v)", definitions, err)
	}
}

// A vector index declared over existing rows builds in the background too,
// writing its files step by step over sealed rows and taking the
// unsealed tail into memory when it goes live; a search then finds a row
// that existed before the declaration.
func TestVectorIndexBuildsInBackground(test *testing.T) {
	engine := newBuildEngine(test, test.TempDir(), 100, -1)
	ctx := context.Background()
	for start := 0; start < 3000; start += 500 {
		batch := make([]types.Record, 500)
		for i := range batch {
			seq := start + i
			batch[i] = types.Record{"embedding": []float32{float32(seq), 1, 0}}
		}

		if _, err := engine.Append(ctx, "vectors", batch); err != nil {
			test.Fatal(err)
		}
	}

	definition := []index.Definition{{Name: "by_vec", Type: "vector", Column: "embedding", Dimensions: 3, Metric: "l2", Model: "test"}}
	if err := engine.SetIndexes(ctx, "vectors", definition); err != nil {
		test.Fatal(err)
	}

	waitReady(test, engine, "vectors", "by_vec", 30*time.Second)
	found, release, err := engine.IndexOf(ctx, "vectors", "by_vec")
	if err != nil {
		test.Fatal(err)
	}

	defer release()
	hits, err := found.(index.VectorIndex).Nearest(ctx, "test", []float32{1234, 1, 0}, 1, nil)
	if err != nil {
		test.Fatal(err)
	}

	if len(hits) != 1 || hits[0].Position != 1234 {
		test.Fatalf("nearest to row 1234: %+v", hits)
	}
}

// The idle janitor does not close a store while it builds: closing it
// would stop the build until the namespace's next touch.
func TestIdleJanitorSkipsABuildingStore(test *testing.T) {
	engine := newBuildEngine(test, test.TempDir(), 100, 2000)
	ctx := context.Background()
	appendBulk(test, engine, "busy", 0, 10000)

	if err := engine.SetIndexes(ctx, "busy", byUser); err != nil {
		test.Fatal(err)
	}

	engine.closeIdleIndexes(-time.Hour) // every store looks idle
	if engine.IndexStoresOpen() != 1 {
		test.Fatal("the janitor closed a store with a build in progress")
	}

	state := indexState(test, engine, "busy", "by_user")
	if state.State != index.StateBuilding {
		test.Fatalf("expected a build in progress, got %+v", state)
	}

}

// A restart in the middle of a build resumes it with no touch at all: the
// engine keeps the namespaces with a build in progress on a list beside
// the manifest and opens them when it starts. Once the build is done the
// janitor's sweep takes the namespace off the list.
func TestIndexBuildResumesAfterRestartWithoutATouch(test *testing.T) {
	directory := test.TempDir()
	engine := newBuildEngine(test, directory, 100, 5000)
	ctx := context.Background()
	appendBulk(test, engine, "quiet", 0, 20000)

	if err := engine.SetIndexes(ctx, "quiet", byUser); err != nil {
		test.Fatal(err)
	}

	time.Sleep(300 * time.Millisecond)
	if got := engine.indexes.pendingBuilds.list(); len(got) != 1 || got[0] != "quiet" {
		test.Fatalf("pending builds during the build: %v, want [quiet]", got)
	}

	if err := engine.Close(); err != nil {
		test.Fatal(err)
	}

	reopened := newBuildEngine(test, directory, 100, -1)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if indexState(test, reopened, "quiet", "by_user").State == index.StateReady {
			break
		}

		time.Sleep(20 * time.Millisecond)
	}

	waitReady(test, reopened, "quiet", "by_user", time.Second)
	checkUser(test, reopened, "quiet", 4, 20000)

	reopened.sweepFinishedBuilds()
	if got := reopened.indexes.pendingBuilds.list(); len(got) != 0 {
		test.Fatalf("pending builds after the build: %v, want none", got)
	}
}

// A ready vector index is not "building" when it reopens over a long
// unsealed tail: its mark moves only at a seal, so the tail is replayed
// into its memory on every open, and only sealed rows count as backlog.
func TestVectorIndexReopensReadyOverAnUnsealedTail(test *testing.T) {
	config := DefaultConfig()
	directory := test.TempDir()
	config.LocalPath = directory + "/blocks"
	config.ManifestPath = directory + "/statefs.db"
	config.WALEnabled = true
	config.MaxRowsPerFile = 100000 // nothing seals
	config.IndexSyncBuildRows = 100
	engine, err := NewEngine(config, nil)
	if err != nil {
		test.Fatal(err)
	}

	test.Cleanup(func() { engine.Close() })
	ctx := context.Background()
	definition := []index.Definition{{Name: "by_vec", Type: "vector", Column: "embedding", Dimensions: 3, Metric: "l2", Model: "test"}}
	if err := engine.SetIndexes(ctx, "tail", definition); err != nil {
		test.Fatal(err)
	}

	batch := make([]types.Record, 3000)
	for i := range batch {
		batch[i] = types.Record{"embedding": []float32{float32(i), 1, 0}}
	}

	if _, err := engine.Append(ctx, "tail", batch); err != nil {
		test.Fatal(err)
	}

	engine.closeIndexes("tail") // what the idle janitor or a restart does
	_, release, err := engine.IndexOf(ctx, "tail", "by_vec")
	if err != nil {
		test.Fatal(err)
	}

	release()
	if state := indexState(test, engine, "tail", "by_vec"); state.State != index.StateReady {
		test.Fatalf("vector index over a 3,000-row unsealed tail reopened as %+v, want ready", state)
	}
}
