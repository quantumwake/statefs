package engine

import (
	"context"
	"os"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// P6: segment.readRange clamp/skip branches as a pure unit.
func TestSegmentReadRangeUnit(t *testing.T) {
	s := &segment{
		rowStart: 100,
		batches:  [][]types.Record{makeRecs(100, 5), makeRecs(105, 5)}, // rows 100..109 in two batches
		rowCount: 10,
	}
	// Spans both batches: rows 103,104,105,106.
	out, err := s.readRange(103, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 4 {
		t.Fatalf("want 4 rows, got %d", len(out))
	}
	assertContiguous(t, out, 103)

	// Offset before rowStart clamps to the segment start (defensive; engine calls
	// with offset>=rowStart).
	out, _ = s.readRange(50, 3)
	if len(out) != 3 {
		t.Fatalf("clamp: want 3 rows, got %d", len(out))
	}
	assertContiguous(t, out, 100)

	// Offset at/after the end returns nil.
	if got, _ := s.readRange(200, 5); got != nil {
		t.Fatalf("past-end readRange should be nil, got %d rows", len(got))
	}
}

// P2: forceRotate over an empty active WITH a non-empty pending list (the
// drop-empty-active branch), and its error return when a seal fails.
func TestForceRotateEmptyActiveWithPendingError(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 20
	cfg.MaxPendingSegments = 100
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	e.sealErr = func() error { return errInjected } // seals fail → pending accumulates

	// Exactly one full segment → rotation → pending=[seg0(20)] + a fresh EMPTY active
	// (rowStart 20, 0 rows). The injected seal failure means the pending segment is
	// never retired, so this shape is stable.
	if _, err := e.Append(ctx, "ns", makeRecs(0, 20)); err != nil {
		t.Fatal(err)
	}

	// forceRotate drops the empty active, then seals the pending inline → the
	// injected failure surfaces as an error (rather than hanging).
	if err := e.forceRotate(ctx, "ns"); err == nil {
		t.Fatal("forceRotate should return the seal error")
	}
	// Rows remain readable from the frozen pending memtable.
	assertContiguous(t, readAll(t, e, "ns", 20), 0)
}

// P1: a rotation whose replacement-segment open fails is deferred — the full
// active stays in place, rows stay readable, and a later append retries.
func TestWALRotateDeferredOnOpenFailure(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 20
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// Open the active segment (first WAL file).
	if _, err := e.Append(ctx, "ns", makeRecs(0, 5)); err != nil {
		t.Fatal(err)
	}
	// Make the wal dir read-only so opening the replacement WAL fails at rotation.
	walDir := e.walDir("ns")
	if err := os.Chmod(walDir, 0o555); err != nil {
		t.Fatal(err)
	}

	// Cross the row cap → rotate → openSegment fails → rotation deferred.
	if _, err := e.Append(ctx, "ns", makeRecs(5, 20)); err != nil {
		t.Fatalf("append should still succeed (rows durable) even if rotation defers: %v", err)
	}
	if sealed, _ := e.manifest.GetNamespaceRowCount(ctx, "ns"); sealed != 0 {
		t.Fatalf("rotation should have deferred (no seal), sealed=%d", sealed)
	}
	// All 25 rows remain readable from the still-active segment.
	assertContiguous(t, readAll(t, e, "ns", 25), 0)

	// Restore write access; the next append retries the (now possible) rotation.
	if err := os.Chmod(walDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Append(ctx, "ns", makeRecs(25, 5)); err != nil {
		t.Fatal(err)
	}
	waitForSealed(t, e, "ns", 25)
	assertContiguous(t, readAll(t, e, "ns", 30), 0)
}
