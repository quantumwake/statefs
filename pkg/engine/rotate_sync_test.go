package engine

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestRotateFsyncsTheFrozenSegmentUnderInterval pins STAB-ENG-6: with
// WALSync=interval the ticker only ever reaches the segment being appended
// to, so the frozen segment's tail was never fsynced until its seal. Now
// rotation fsyncs it once. The interval is an hour so the per-append path
// never syncs, and seals are held so the frozen segment stays observable.
func TestRotateFsyncsTheFrozenSegmentUnderInterval(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.WALSync = "interval"
	cfg.WALSyncInterval = time.Hour
	e := openEngine(t, cfg)
	e.sealErr = func() error { return errors.New("seal held") }
	ctx := context.Background()

	if _, err := e.Append(ctx, "ns", makeRecs(0, 50)); err != nil {
		t.Fatal(err)
	}
	frozen := e.loadView("ns").active
	before := time.Now()
	if _, err := e.Append(ctx, "ns", makeRecs(50, 50)); err != nil { // reaches MaxRowsPerFile=100: rotates
		t.Fatal(err)
	}

	v := e.loadView("ns")
	if len(v.pending) != 1 || v.pending[0] != frozen {
		t.Fatalf("the segment written to did not become the frozen head: pending=%d", len(v.pending))
	}
	if !frozen.lastSyncAt().After(before) {
		t.Fatalf("the frozen segment was not fsynced at rotation: last sync %v, rotation after %v (an OS crash now loses its tail below rows the new segment will sync)",
			frozen.lastSyncAt(), before)
	}
}
