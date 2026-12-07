package engine

import (
	"context"
	"errors"
	"testing"
)

// 2d: AppendAt dedups by position — exact duplicates, overlapping prefixes, and
// gaps behave per the idempotent-apply contract.
func TestAppendAtIdempotent(t *testing.T) {
	cfg := walConfig(t.TempDir())
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// Fresh namespace: apply [0..2].
	res, err := e.AppendAt(ctx, "ns", makeRecs(0, 3), 0)
	if err != nil {
		t.Fatalf("append at 0: %v", err)
	}
	if res.RowStart != 0 || res.RowEnd != 2 {
		t.Fatalf("want [0,2], got [%d,%d]", res.RowStart, res.RowEnd)
	}

	// Redeliver the SAME batch → no duplicate rows, same reported range.
	res, err = e.AppendAt(ctx, "ns", makeRecs(0, 3), 0)
	if err != nil {
		t.Fatalf("redeliver: %v", err)
	}
	if res.RowEnd != 2 {
		t.Fatalf("redeliver range: want RowEnd=2, got %d", res.RowEnd)
	}

	// Overlapping batch [1..4] at 1 → rows 1,2 skipped, 3,4 appended.
	if _, err = e.AppendAt(ctx, "ns", makeRecs(1, 4), 1); err != nil {
		t.Fatalf("overlap: %v", err)
	}

	rr, err := e.Read(ctx, "ns", 0, 100)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(rr.Records) != 5 {
		t.Fatalf("want 5 rows after dedup (0..4), got %d", len(rr.Records))
	}
	assertContiguous(t, rr.Records, 0)

	// Gap: applying at 10 when head is 5 → ErrPositionGap.
	if _, err = e.AppendAt(ctx, "ns", makeRecs(10, 2), 10); !errors.Is(err, ErrPositionGap) {
		t.Fatalf("gap: want ErrPositionGap, got %v", err)
	}
}

// 2d + 2a.1 + 2a.2 end-to-end: a primary→replica pipe (cursor → AppendAt) is
// idempotent under redelivery — re-consuming the whole stream from position 0
// leaves the replica byte-identical.
func TestReplicaPipeIdempotentRedelivery(t *testing.T) {
	pCfg := walConfig(t.TempDir())
	pCfg.MaxRowsPerFile = 4
	primary := openEngine(t, pCfg)
	defer primary.Close()

	rCfg := walConfig(t.TempDir())
	replica := openEngine(t, rCfg)
	defer replica.Close()
	ctx := context.Background()

	// Retain the primary's full history (slot at 0) so the cursor can stream
	// through sealed ranges.
	primary.SetReplicationFloor("ns", 0)
	for _, start := range []int{0, 4, 8} {
		if _, err := primary.Append(ctx, "ns", makeRecs(start, 4)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := primary.Append(ctx, "ns", makeRecs(12, 2)); err != nil {
		t.Fatal(err)
	}

	// ship replays the primary's log from `from`, applying to the replica at the
	// stream position (idempotent apply). Small maxN so batches cross segments.
	ship := func(from int64) {
		t.Helper()
		cur := primary.OpenReplicaCursor("ns", from)
		for {
			recs, err := cur.Next(3)
			if err != nil {
				t.Fatalf("cursor: %v", err)
			}
			if len(recs) == 0 {
				return
			}
			pos := cur.Position() - int64(len(recs))
			if _, err := replica.AppendAt(ctx, "ns", recs, pos); err != nil {
				t.Fatalf("apply at %d: %v", pos, err)
			}
		}
	}

	ship(0) // initial catch-up
	rr, err := replica.Read(ctx, "ns", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rr.Records) != 14 {
		t.Fatalf("replica after catch-up: want 14 rows, got %d", len(rr.Records))
	}
	assertContiguous(t, rr.Records, 0)

	ship(0) // full redelivery (crash + re-subscribe from 0) → must be a no-op
	rr, err = replica.Read(ctx, "ns", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rr.Records) != 14 {
		t.Fatalf("replica after redelivery: want 14 rows, got %d (duplicates!)", len(rr.Records))
	}
	assertContiguous(t, rr.Records, 0)

	// New writes on the primary → incremental ship from the replica's head.
	if _, err := primary.Append(ctx, "ns", makeRecs(14, 3)); err != nil {
		t.Fatal(err)
	}
	ship(14)
	rr, err = replica.Read(ctx, "ns", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rr.Records) != 17 {
		t.Fatalf("replica after tail ship: want 17 rows, got %d", len(rr.Records))
	}
	assertContiguous(t, rr.Records, 0)
}
