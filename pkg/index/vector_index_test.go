package index

import (
	"context"
	"math"
	"reflect"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

var byEmbedding = Definition{Name: "by_embedding", Type: "vector", Column: "embedding", Dimensions: 2, Metric: MetricCosine, Model: "test-model"}

// vectorRecords is a small namespace: four vectors in the plane and one row
// without the column. Cosine similarity to (1, 0) orders them 0, 3, 1, 2.
var vectorRecords = rows{
	{"id": "east", "embedding": []any{1.0, 0.0}},
	{"id": "north", "embedding": []any{0.0, 1.0}},
	{"id": "west", "embedding": []any{-1.0, 0.0}},
	{"id": "northeast", "embedding": []any{1.0, 1.0}},
	{"id": "no vector"},
}

func nearest(test *testing.T, maintainer Maintainer, query []float32, k int, filter []int64) []int64 {
	test.Helper()

	found, _ := maintainer.Index("by_embedding")
	hits, err := found.(VectorIndex).Nearest(context.Background(), "test-model", query, k, filter)
	if err != nil {
		test.Fatal(err)
	}

	positions := make([]int64, len(hits))
	for index, hit := range hits {
		positions[index] = hit.Position
	}

	return positions
}

// The tap feeds the tail; a seal moves rows to a sidecar; neither changes
// an answer, and a reopen adopts the sidecar with nothing to replay.
func TestNearestAcrossTailSealAndReopen(test *testing.T) {
	directory := test.TempDir()
	maintainer := open(test, directory, rows{}, byEmbedding)
	vectorRecords.appendThrough(test, maintainer, 0)

	east := []float32{1, 0}
	expectPositions(test, "from the tail", nearest(test, maintainer, east, 3, nil), 0, 3, 1)

	if err := maintainer.OnSeal(context.Background(), 0, 2); err != nil {
		test.Fatal(err)
	}

	expectPositions(test, "sidecar plus tail", nearest(test, maintainer, east, 3, nil), 0, 3, 1)
	if maintainer.States()["by_embedding"].BuiltThrough != 2 {
		test.Fatalf("mark %d after sealing through 2", maintainer.States()["by_embedding"].BuiltThrough)
	}

	maintainer.Close()

	counting := &countingScanner{rows: vectorRecords}
	reopened := open(test, directory, counting, byEmbedding)
	if counting.visited != 2 {
		test.Fatalf("replay visited %d rows, want the 2 above the sidecar", counting.visited)
	}

	expectPositions(test, "after reopen", nearest(test, reopened, east, 3, nil), 0, 3, 1)
}

// A crash after a seal but before the next loses the tail; replay from the
// sidecar's end refills it and the answers are the same.
func TestVectorCrashRefillsTheTail(test *testing.T) {
	directory := test.TempDir()
	before := open(test, directory, rows{}, byEmbedding)
	vectorRecords.appendThrough(test, before, 0)
	if err := before.OnSeal(context.Background(), 0, 1); err != nil {
		test.Fatal(err)
	}

	// The process dies here: the tail (positions 2 to 4) is gone.
	before.(*maintainer).store.db.Close()
	before.(*maintainer).closed = true

	after := open(test, directory, vectorRecords, byEmbedding)
	expectPositions(test, "after replay", nearest(test, after, []float32{1, 0}, 3, nil), 0, 3, 1)
}

// Live-built equals rebuilt from the rows, sidecars included.
func TestVectorLiveEqualsRebuild(test *testing.T) {
	live := open(test, test.TempDir(), rows{}, byEmbedding)
	vectorRecords.appendThrough(test, live, 0)
	live.OnSeal(context.Background(), 0, 2)

	rebuilt := open(test, test.TempDir(), vectorRecords, byEmbedding)
	rebuilt.OnSeal(context.Background(), 0, 2)

	for _, query := range [][]float32{{1, 0}, {0, 1}, {-1, -1}} {
		expectPositions(test, "rebuilt equals live", nearest(test, rebuilt, query, 4, nil), nearest(test, live, query, 4, nil)...)
	}
}

// A filter restricts the candidates; a query from another model, of another
// length, or with no k is refused; a wrong-length vector is refused before
// the WAL by Validate.
func TestVectorFilterAndRefusals(test *testing.T) {
	maintainer := open(test, test.TempDir(), rows{}, byEmbedding)
	vectorRecords.appendThrough(test, maintainer, 0)

	expectPositions(test, "filtered", nearest(test, maintainer, []float32{1, 0}, 3, []int64{1, 2}), 1, 2)

	found, _ := maintainer.Index("by_embedding")
	vector := found.(VectorIndex)
	if _, err := vector.Nearest(context.Background(), "other-model", []float32{1, 0}, 1, nil); err == nil {
		test.Fatal("a query from another model was answered")
	}

	if _, err := vector.Nearest(context.Background(), "test-model", []float32{1, 0, 0}, 1, nil); err == nil {
		test.Fatal("a query of the wrong length was answered")
	}

	if _, err := vector.Nearest(context.Background(), "test-model", []float32{1, 0}, 0, nil); err == nil {
		test.Fatal("k of zero was answered")
	}

	if err := maintainer.Validate([]types.Record{{"embedding": []any{1.0, 2.0, 3.0}}}); err == nil {
		test.Fatal("a wrong-length vector passed Validate")
	}

	if err := maintainer.Validate([]types.Record{{"id": "no vector"}, {"embedding": []any{1.0, 2.0}}}); err != nil {
		test.Fatalf("valid records refused: %v", err)
	}
}

// Truncating inside a sidecar rewrites it with the rows below the fork,
// removes the sidecars above, and drops the tail from the fork on.
func TestVectorTruncateStraddlingSidecar(test *testing.T) {
	indexed := open(test, test.TempDir(), rows{}, byEmbedding)
	records := rows{
		{"embedding": []any{1.0, 0.0}}, {"embedding": []any{1.0, 0.1}}, {"embedding": []any{1.0, 0.2}},
		{"embedding": []any{1.0, 0.3}}, {"embedding": []any{1.0, 0.4}}, {"embedding": []any{1.0, 0.5}},
		{"embedding": []any{1.0, 0.6}},
	}
	records.appendThrough(test, indexed, 0)
	indexed.OnSeal(context.Background(), 0, 2)
	indexed.OnSeal(context.Background(), 3, 5)

	if err := indexed.OnTruncate(context.Background(), 4); err != nil {
		test.Fatal(err)
	}

	expectPositions(test, "after truncate at 4", nearest(test, indexed, []float32{1, 0}, 10, nil), 0, 1, 2, 3)
	if names, _ := indexed.(*maintainer).indexes["by_embedding"].(*vectorIndex).sidecarNames(); !reflect.DeepEqual(names, []string{sidecarName(0, 2), sidecarName(3, 3)}) {
		test.Fatalf("sidecars after truncate: %v", names)
	}

	if indexed.States()["by_embedding"].BuiltThrough != 3 {
		test.Fatalf("mark %d after truncate at 4, want 3", indexed.States()["by_embedding"].BuiltThrough)
	}
}

// Each metric orders as it should: cosine ignores length, dot rewards it,
// l2 is nearest by distance, so (0,1) at squared distance 2 beats (3,0) at 4.
func TestVectorMetrics(test *testing.T) {
	records := rows{{"embedding": []any{1.0, 0.0}}, {"embedding": []any{3.0, 0.0}}, {"embedding": []any{0.0, 1.0}}}
	for metric, want := range map[string][]int64{MetricCosine: {0, 1, 2}, MetricDot: {1, 0, 2}, MetricL2: {0, 2, 1}} {
		definition := byEmbedding
		definition.Metric = metric
		maintainer := open(test, test.TempDir(), rows{}, definition)
		records.appendThrough(test, maintainer, 0)

		got := nearest(test, maintainer, []float32{1, 0}, 3, nil)
		if metric == MetricCosine {
			// 0 and 1 tie exactly under cosine; ties break by position.
			got = got[:1]
			want = want[:1]
		}

		expectPositions(test, metric, got, want...)
	}
}

// A sidecar written to disk reads back exactly.
func TestSidecarRoundTrip(test *testing.T) {
	index, err := newVectorIndex(byEmbedding, test.TempDir())
	if err != nil {
		test.Fatal(err)
	}

	var written vectorRows
	written.dimensions = 2
	written.add(7, []float32{0.5, -0.25})
	written.add(9, []float32{float32(math.Pi), 1e-9})
	if err := index.writeSidecar(sidecarName(0, 9), &written); err != nil {
		test.Fatal(err)
	}

	read, err := index.readSidecar(sidecarName(0, 9))
	if err != nil {
		test.Fatal(err)
	}

	if !reflect.DeepEqual(read, &written) {
		test.Fatalf("read back %+v, wrote %+v", read, written)
	}
}
