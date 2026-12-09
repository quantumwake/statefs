package index

import (
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// An append returns before the store applies it, a read applies the queue
// first and finds the row, and the mark reports only what applied.
func TestAppendsAreQueuedAndReadsDrain(test *testing.T) {
	maintainer := open(test, test.TempDir(), rows{}, byID)
	if err := maintainer.OnAppend(0, []types.Record{{"id": "a1"}, {"id": "b2"}}); err != nil {
		test.Fatal(err)
	}

	// The read sees the rows whether or not the worker has run yet.
	expectPositions(test, "read after append", lookup(test, maintainer, "by_id", "a1"), 0)
	if maintainer.States()["by_id"].BuiltThrough != 1 {
		test.Fatalf("after a read the mark is %d, want 1", maintainer.States()["by_id"].BuiltThrough)
	}

	// Backpressure: a tiny bound makes the second append wait for the
	// worker rather than fail or grow without limit.
	bounded, err := Open(test.Context(), test.TempDir(), []Definition{byID}, rows{}, Options{MaxQueuedRows: 2})
	if err != nil {
		test.Fatal(err)
	}

	defer bounded.Close()
	for position := int64(0); position < 50; position++ {
		if err := bounded.OnAppend(position, []types.Record{{"id": "x"}}); err != nil {
			test.Fatalf("append %d under backpressure: %v", position, err)
		}
	}

	if positions := lookup(test, bounded, "by_id", "x"); len(positions) != 50 {
		test.Fatalf("%d rows found under backpressure, want 50", len(positions))
	}
}

// A member-wide limit throttles appends across namespaces: with a limit of
// four rows shared by two namespaces, both keep appending, the limit never
// holds more than a batch over it, and every row is found afterwards.
func TestSharedQueueLimitThrottlesAcrossNamespaces(test *testing.T) {
	limit := NewQueueLimit(4)
	first, err := Open(test.Context(), test.TempDir(), []Definition{byID}, rows{}, Options{QueueLimit: limit})
	if err != nil {
		test.Fatal(err)
	}

	defer first.Close()
	second, err := Open(test.Context(), test.TempDir(), []Definition{byID}, rows{}, Options{QueueLimit: limit})
	if err != nil {
		test.Fatal(err)
	}

	defer second.Close()
	for batch := int64(0); batch < 40; batch++ {
		for _, target := range []Maintainer{first, second} {
			if err := target.OnAppend(batch*2, []types.Record{{"id": "x"}, {"id": "y"}}); err != nil {
				test.Fatalf("append %d: %v", batch, err)
			}
		}

		if held := limit.Held(); held > 6 {
			test.Fatalf("the member holds %d rows, over a limit of 4 plus one batch", held)
		}
	}

	for _, target := range []Maintainer{first, second} {
		if positions := lookup(test, target, "by_id", "x"); len(positions) != 40 {
			test.Fatalf("%d rows found, want 40", len(positions))
		}
	}

	if limit.Held() != 0 {
		test.Fatalf("the member still holds %d rows after every read", limit.Held())
	}
}
