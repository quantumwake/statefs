package index

import (
	"errors"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/quantumwake/statefs/pkg/types"
)

// The oracles for RFC-0018 §8, the parallel apply: one worker per index,
// drained batches coalesced into one Pebble batch per index, the shared
// bounds counted once per batch and released once, and a failure on one
// index's worker leaving the others' marks correct.

// Every index — three store-backed, one file-backed — holds its postings
// and stands at the last appended position once a settle has drained
// every worker.
func TestEveryIndexHoldsItsPostingsAfterASettle(test *testing.T) {
	definitions := append(benchDefinitions(), byEmbedding)
	built := open(test, test.TempDir(), rows{}, definitions...)

	const total = 500
	records := make(rows, total)
	for position := range records {
		records[position] = types.Record{
			"id":        "id-" + strconv.Itoa(position),
			"user":      "user-" + strconv.Itoa(position%benchUsers),
			"seq":       int64(position),
			"embedding": []any{1.0, float64(position) / total},
		}
	}

	records.appendThrough(test, built, 0)

	// The three store-backed indexes stand built through the last row
	// once their worker has applied it; the vector index's mark only
	// moves at a seal, so it is checked separately below.
	states := built.States()
	for _, name := range []string{"by_id", "by_user", "by_seq"} {
		if states[name].BuiltThrough != total-1 {
			test.Fatalf("%s built through %d, want %d", name, states[name].BuiltThrough, total-1)
		}
	}

	for position := 0; position < total; position++ {
		key := "id-" + strconv.Itoa(position)
		expectPositions(test, key, lookup(test, built, "by_id", key), int64(position))
	}

	if hits := nearest(test, built, []float32{1, 0}, total, nil); len(hits) != total {
		test.Fatalf("nearest found %d rows, want %d", len(hits), total)
	}

	if err := built.OnSeal(test.Context(), 0, total-1); err != nil {
		test.Fatalf("seal: %v", err)
	}

	if mark := built.States()["by_embedding"].BuiltThrough; mark != total-1 {
		test.Fatalf("by_embedding built through %d after its seal, want %d", mark, total-1)
	}
}

// An Open that fails part way closes what it built, before any index has
// a worker, and that close must answer rather than reach for the workers
// it never started.
func TestOpenThatFailsPartWayClosesCleanly(test *testing.T) {
	if _, err := Open(test.Context(), test.TempDir(), []Definition{byID, byID}, rows{}, Options{}); err == nil {
		test.Fatal("a name declared twice was accepted")
	}
}

// A settle waits for what was accepted before it and no more, so a read
// returns while another goroutine appends without pause, and every row
// appended before the read is found by it.
func TestSettleWaitsOnlyForTheAppendsBeforeIt(test *testing.T) {
	built := open(test, test.TempDir(), rows{}, byID, bySeq, byEmbedding)

	const total = 2000
	appended := make(chan struct{})
	go func() {
		defer close(appended)
		for position := int64(0); position < total; position++ {
			record := types.Record{"id": "x", "seq": position, "embedding": []any{1.0, float64(position)}}
			if err := built.OnAppend(position, []types.Record{record}); err != nil {
				test.Errorf("append %d: %v", position, err)
				return
			}
		}
	}()

	for round := 0; round < 50; round++ {
		found := lookup(test, built, "by_id", "x")
		if len(found) > total {
			test.Fatalf("round %d found %d rows, more than were appended", round, len(found))
		}
	}

	<-appended
	if found := lookup(test, built, "by_id", "x"); len(found) != total {
		test.Fatalf("after every append, %d rows found, want %d", len(found), total)
	}
}

// failingOnRow wraps a builtIndex and answers an injected error from onRow
// once armed, so a test can fail one index's worker without touching the
// others. Everything else is the wrapped index's own behaviour.
type failingOnRow struct {
	builtIndex
	armed atomic.Bool
}

// errInjectedFailure is what an armed failingOnRow answers from onRow.
var errInjectedFailure = errors.New("index: injected failure for a test")

func (failing *failingOnRow) arm() {
	failing.armed.Store(true)
}

func (failing *failingOnRow) onRow(batch *pebble.Batch, position int64, record types.Record) error {
	if failing.armed.Load() {
		return errInjectedFailure
	}

	return failing.builtIndex.onRow(batch, position, record)
}

// A worker failure on one index is answered by settle and by the next
// OnAppend, while the other index's worker keeps applying and its mark
// stays right.
func TestWorkerFailureOnOneIndexLeavesTheOthersCorrect(test *testing.T) {
	failingDefinition := Definition{Name: "by_fail", Type: "hash", Column: "id"}
	built := open(test, test.TempDir(), rows{}, byID, failingDefinition)
	target := built.(*maintainer)

	failing := &failingOnRow{builtIndex: target.indexes["by_fail"]}
	target.indexes["by_fail"] = failing
	target.workers["by_fail"].index = failing

	for position := int64(0); position < 3; position++ {
		if err := built.OnAppend(position, []types.Record{{"id": "x"}}); err != nil {
			test.Fatalf("append %d: %v", position, err)
		}
	}

	if err := target.settle(); err != nil {
		test.Fatalf("settle before the failure: %v", err)
	}

	if states := built.States(); states["by_id"].BuiltThrough != 2 || states["by_fail"].BuiltThrough != 2 {
		test.Fatalf("marks before the failure %+v, want both built through 2", states)
	}

	failing.arm()

	// The append itself only enqueues, so it may succeed even though the
	// batch it queued will fail to apply; settle is what surfaces it.
	built.OnAppend(3, []types.Record{{"id": "y"}})

	if err := target.settle(); !errors.Is(err, errInjectedFailure) {
		test.Fatalf("settle after the failure answered %v, want the injected error", err)
	}

	if err := built.OnAppend(4, []types.Record{{"id": "z"}}); !errors.Is(err, errInjectedFailure) {
		test.Fatalf("OnAppend after the failure answered %v, want the injected error", err)
	}

	states := built.States()
	if states["by_id"].BuiltThrough != 3 {
		test.Fatalf("by_id mark %d after by_fail's worker failed, want 3", states["by_id"].BuiltThrough)
	}

	if states["by_fail"].BuiltThrough != 2 {
		test.Fatalf("by_fail mark %d after it failed, want unmoved at 2", states["by_fail"].BuiltThrough)
	}
}

// The member-wide QueueLimit is acquired once per batch, whatever the
// namespace's index count, and released once, when the last of that
// batch's workers has applied it: Held never climbs past the limit plus
// one batch, and it returns to zero once every append has settled.
func TestSharedQueueLimitReleasedOncePerBatchAcrossIndexes(test *testing.T) {
	limit := NewQueueLimit(6)
	definitions := []Definition{byID, bySeq, {Name: "by_user", Type: "hash", Column: "user"}}
	built, err := Open(test.Context(), test.TempDir(), definitions, rows{}, Options{QueueLimit: limit})
	if err != nil {
		test.Fatal(err)
	}

	defer built.Close()

	const batches = 60
	const batchRows = 2
	for batch := 0; batch < batches; batch++ {
		records := []types.Record{
			{"id": "a", "seq": int64(batch), "user": "u1"},
			{"id": "b", "seq": int64(batch), "user": "u2"},
		}

		if err := built.OnAppend(int64(batch*batchRows), records); err != nil {
			test.Fatalf("append %d: %v", batch, err)
		}

		if held := limit.Held(); held > 6+batchRows {
			test.Fatalf("batch %d: the member holds %d rows, over a limit of 6 plus one batch", batch, held)
		}
	}

	if err := built.(*maintainer).settle(); err != nil {
		test.Fatal(err)
	}

	if held := limit.Held(); held != 0 {
		test.Fatalf("the member still holds %d rows after settle, want 0", held)
	}
}
