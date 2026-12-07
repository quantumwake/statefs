package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
	"log/slog"
	"os"
	"path/filepath"
)

// drainCursor pulls a cursor until it reports caught-up (nil), returning all rows.
func drainCursor(t *testing.T, c *ReplicaCursor) []types.Record {
	t.Helper()
	var out []types.Record
	for {
		recs, err := c.Next(100)
		if err != nil {
			t.Fatalf("cursor Next: %v", err)
		}
		if len(recs) == 0 {
			return out
		}
		out = append(out, recs...)
	}
}

// 2a.1: one uniform ReplicaCursor path streams a namespace's append log across
// rotations and then tails the growing active segment.
func TestReplicaCursorAcrossRotationsAndTail(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 3       // rotate every 3 rows
	cfg.MaxPendingSegments = 100 // no backpressure while seals are blocked
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// Block sealing so frozen segments stay in `pending` (readable via the cursor)
	// instead of being sealed to blocks + WAL-removed mid-test.
	e.sealErr = func() error { return errInjected }

	// Append in batches of 3 → a rotation after each → pending=[0-2],[3-5],[6-8],
	// active=[9]. (Rotation is checked once per Append, so batch the appends.)
	for _, start := range []int{0, 3, 6} {
		if _, err := e.Append(ctx, "ns", makeRecs(start, 3)); err != nil {
			t.Fatalf("append %d: %v", start, err)
		}
	}
	if _, err := e.Append(ctx, "ns", makeRecs(9, 1)); err != nil {
		t.Fatalf("append 9: %v", err)
	}

	// A cursor from position 0 streams all 10 rows, in order, across the boundaries.
	cur := e.OpenReplicaCursor("ns", 0)
	got := drainCursor(t, cur)
	if len(got) != 10 {
		t.Fatalf("catch-up: want 10 rows, got %d", len(got))
	}
	assertContiguous(t, got, 0)
	if cur.Position() != 10 {
		t.Fatalf("want position 10, got %d", cur.Position())
	}

	// Caught up: Next returns (nil, nil) — the wait-for-more signal.
	if recs, err := cur.Next(100); err != nil || recs != nil {
		t.Fatalf("caught-up Next: want (nil,nil), got (%d rows, %v)", len(recs), err)
	}

	// Append more → the SAME cursor tails the new rows (catch-up == tail, one path).
	if _, err := e.Append(ctx, "ns", makeRecs(10, 5)); err != nil {
		t.Fatalf("append tail: %v", err)
	}
	tail := drainCursor(t, cur)
	if len(tail) != 5 {
		t.Fatalf("tail: want 5 rows, got %d", len(tail))
	}
	assertContiguous(t, tail, 10)
	if cur.Position() != 15 {
		t.Fatalf("want position 15, got %d", cur.Position())
	}
}

// 2a.1: a position below the unsealed watermark (rows sealed to blocks + WAL
// removed) returns ErrBelowWatermark — the caller must bootstrap.
func TestReplicaCursorBelowWatermark(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 3
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// Let sealing proceed (no sealErr) so early rows seal to blocks and their WAL is
	// removed, advancing the watermark above row 0.
	if _, err := e.Append(ctx, "ns", makeRecs(0, 12)); err != nil {
		t.Fatalf("append: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if v := e.loadView("ns"); v != nil && v.watermark() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if v := e.loadView("ns"); v == nil || v.watermark() == 0 {
		t.Fatal("watermark did not advance (no segment sealed+retired)")
	}

	cur := e.OpenReplicaCursor("ns", 0)
	if _, err := cur.Next(100); !errors.Is(err, ErrBelowWatermark) {
		t.Fatalf("want ErrBelowWatermark at position 0, got %v", err)
	}
}

// TestCursorSealedOnlyNamespaceDemandsBootstrap: a namespace whose ENTIRE
// history is sealed into blocks (WAL gone — e.g. reopened after the floor
// released everything) must answer ErrBelowWatermark, never a silent
// "caught up" — that silence stalled real followers at zero (2026-07-26
// incident).
func TestCursorSealedOnlyNamespaceDemandsBootstrap(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 10
	cfg.SegmentMaxAge = 0

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	e, err := NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	for i := 0; i < 30; i += 10 {
		recs := make([]types.Record, 10)
		for j := range recs {
			recs[j] = types.Record{"i": int64(i + j)}
		}

		if _, err := e.Append(ctx, "sealed", recs); err != nil {
			t.Fatal(err)
		}
	}

	// Let everything seal, release the WAL (floor past the head), close,
	// and REOPEN: no WAL files -> no view -> the incident's exact state.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if v := e.loadView("sealed"); v == nil || v.watermark() >= 30 {
			break
		}

		time.Sleep(20 * time.Millisecond)
	}

	e.SetReplicationFloor("sealed", 30)
	_ = e.Close()

	e2, err := NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}

	defer e2.Close()

	head, _ := e2.Head(ctx, "sealed")
	if head != 30 {
		t.Fatalf("head after reopen = %d, want 30 (blocks hold the history)", head)
	}

	// From 0 (below all-sealed history): bootstrap, NOT silence.
	_, err = e2.OpenReplicaCursor("sealed", 0).Next(10)
	if !errors.Is(err, ErrBelowWatermark) {
		t.Fatalf("cursor at 0 over sealed-only history: err = %v, want ErrBelowWatermark", err)
	}

	// At the head: genuinely caught up -> silent wait is correct.
	if _, err := e2.OpenReplicaCursor("sealed", 30).Next(10); err != nil {
		t.Fatalf("cursor at head: err = %v, want nil (wait)", err)
	}
}
