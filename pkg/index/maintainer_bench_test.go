package index

// Benchmarks of the tap: what one appended batch costs the index
// subsystem, apart from the engine that calls it. OnAppend is on the
// critical path of every write, so its per-row allocations show up
// directly in the append rate; run it with -benchmem and read ns/op as
// "per batch of benchAppendBatch rows".
//
//	go test ./pkg/index/ -run xxx -bench OnAppend -benchmem
//
// The store is a real one on a temp directory, not a memory file system:
// flushes and compactions are part of what a batch costs, and a memory FS
// would hide them.

import (
	"context"
	"strconv"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// benchAppendBatch is the batch size the engine's own benchmark uses
// (demos/index-bench appends a thousand rows at a time), so the numbers
// here line up with the ones it reports.
const benchAppendBatch = 1000

// benchUsers is how many distinct values the by_user column takes, so that
// one column has many postings per value and another has one.
const benchUsers = 1000

// benchRecords builds one batch of the rows index-bench generates, minus
// the vector: a unique id, one of benchUsers users, and the position as a
// number.
func benchRecords(first, count int) []types.Record {
	records := make([]types.Record, count)
	for offset := range records {
		position := first + offset
		records[offset] = types.Record{
			"id":   "id-" + strconv.Itoa(position),
			"user": "user-" + strconv.Itoa(position%benchUsers),
			"seq":  int64(position),
		}
	}

	return records
}

// benchDefinitions are the three store-backed indexes index-bench
// declares: two hash, one btree, so a batch writes three postings a row.
func benchDefinitions() []Definition {
	return []Definition{
		{Name: "by_id", Type: "hash", Column: "id"},
		{Name: "by_user", Type: "hash", Column: "user"},
		{Name: "by_seq", Type: "btree", Column: "seq"},
	}
}

// emptyScanner has no rows to replay, which is what a freshly declared
// index over an empty namespace sees.
type emptyScanner struct{}

func (emptyScanner) ScanFrom(context.Context, int64, func(int64, types.Record) error) error {
	return nil
}

// BenchmarkOnAppend measures one batch through the tap with three indexes
// declared: encoding three posting keys a row, the Pebble batch they ride
// in, and the apply that commits it.
func BenchmarkOnAppend(b *testing.B) {
	maintainer, err := Open(context.Background(), b.TempDir(), benchDefinitions(), emptyScanner{}, Options{})
	if err != nil {
		b.Fatal(err)
	}

	defer maintainer.Close()

	// Build every batch up front: generating records is the caller's cost,
	// not the tap's, and it would otherwise dominate the allocation count.
	batches := make([][]types.Record, b.N)
	for iteration := range batches {
		batches[iteration] = benchRecords(iteration*benchAppendBatch, benchAppendBatch)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for iteration := 0; iteration < b.N; iteration++ {
		if err := maintainer.OnAppend(int64(iteration*benchAppendBatch), batches[iteration]); err != nil {
			b.Fatal(err)
		}
	}

	// OnAppend only enqueues; settling applies every batch, so the
	// figure below is the whole cost of the tap, not the enqueue.
	if err := settleBench(maintainer); err != nil {
		b.Fatal(err)
	}

	b.StopTimer()
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*benchAppendBatch), "ns/row")
}

// BenchmarkPostingKey measures one posting through the same path onRow
// takes: build the key, hand it to the batch. It is here to keep an eye on
// the allocations, which should be none — the key buffer is built by
// appending and handed to Batch.Set, which copies it, so Go proves it does
// not escape and builds it on the stack (go build -gcflags=-m on
// point.go). An edit that makes the key outlive the call would show up
// here as allocations per posting.
func BenchmarkPostingKey(b *testing.B) {
	store, err := openStore(b.TempDir(), Options{})
	if err != nil {
		b.Fatal(err)
	}

	defer store.close()
	index := &pointIndex{definition: Definition{Name: "by_id", Type: "hash", Column: "id"}, store: store}
	record := types.Record{"id": "id-1234567"}
	batch := store.db.NewBatch()
	defer batch.Close()

	b.ResetTimer()
	b.ReportAllocs()
	for iteration := 0; iteration < b.N; iteration++ {
		if err := index.onRow(batch, int64(iteration), record); err != nil {
			b.Fatal(err)
		}

		// One batch holds one append, so reset at the batch size the
		// engine appends with rather than letting one grow without
		// bound, which would measure the growth and not the key.
		if iteration%benchAppendBatch == benchAppendBatch-1 {
			batch.Reset()
		}
	}
}

// settleBench applies the queue of a Maintainer built by a benchmark.
func settleBench(built Maintainer) error {
	return built.(*maintainer).settle()
}
