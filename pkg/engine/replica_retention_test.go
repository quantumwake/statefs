package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// walFiles lists a namespace's on-disk WAL files (sorted; zero-padded names).
func walFiles(t *testing.T, e *Engine, ns string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(e.walDir(ns), "*.wal"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// waitRetained polls until the namespace holds want retained segments.
func waitRetained(t *testing.T, e *Engine, ns string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h, ok := e.nsHandleFor(ns, false); ok {
			h.retainMu.Lock()
			n := len(h.retained)
			h.retainMu.Unlock()
			if n >= want {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d retained segments", want)
}

// 2a.2: with a replication slot, sealed segments' WAL files are retained and the
// cursor streams THROUGH the sealed range (no bootstrap); advancing the floor
// prunes retained files and re-exposes ErrBelowWatermark below it.
func TestReplicationFloorRetainsAndPrunes(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 3
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// Register the slot BEFORE any append → full history retained from birth.
	e.SetReplicationFloor("ns", 0)

	// 4 rotations with sealing ENABLED → segments seal to blocks, retire, and
	// (because of the slot) their WAL files are retained.
	for _, start := range []int{0, 3, 6, 9} {
		if _, err := e.Append(ctx, "ns", makeRecs(start, 3)); err != nil {
			t.Fatalf("append %d: %v", start, err)
		}
	}
	waitForSealed(t, e, "ns", 12)
	waitRetained(t, e, "ns", 4)

	if files := walFiles(t, e, "ns"); len(files) < 4 {
		t.Fatalf("want ≥4 retained wal files on disk, got %d", len(files))
	}

	// Cursor from 0 streams ALL rows: retained WAL below the watermark, then the
	// (empty) active tail — uniform path, no bootstrap needed.
	cur := e.OpenReplicaCursor("ns", 0)
	got := drainCursor(t, cur)
	if len(got) != 12 {
		t.Fatalf("want 12 rows through retained WAL, got %d", len(got))
	}
	assertContiguous(t, got, 0)

	// Advance the floor past the first two segments (rows 0-5): their files are
	// deleted; the later two survive.
	e.SetReplicationFloor("ns", 6)
	if files := walFiles(t, e, "ns"); len(files) != 3 { // segs [6-8],[9-11] + active
		t.Fatalf("after floor=6: want 3 wal files (2 retained + active), got %d: %v", len(files), files)
	}

	// Below the floor → bootstrap required; at the floor → streams fine.
	if _, err := e.OpenReplicaCursor("ns", 0).Next(100); !errors.Is(err, ErrBelowWatermark) {
		t.Fatalf("below floor: want ErrBelowWatermark, got %v", err)
	}
	tail := drainCursor(t, e.OpenReplicaCursor("ns", 6))
	if len(tail) != 6 {
		t.Fatalf("from floor: want 6 rows, got %d", len(tail))
	}
	assertContiguous(t, tail, 6)

	// The floor never regresses: a stale lower mark is ignored.
	e.SetReplicationFloor("ns", 3)
	if f, ok := e.ReplicationFloor("ns"); !ok || f != 6 {
		t.Fatalf("floor regressed: want 6, got %d (set=%v)", f, ok)
	}
}

// 2a.2: without a slot, behavior is unchanged — sealed WAL is deleted at retire.
func TestNoSlotDeletesWALOnSeal(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 3
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	for _, start := range []int{0, 3} {
		if _, err := e.Append(ctx, "ns", makeRecs(start, 3)); err != nil {
			t.Fatal(err)
		}
	}
	waitForSealed(t, e, "ns", 6)

	// Only the active segment's WAL should remain (sealed ones deleted).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(walFiles(t, e, "ns")) == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("sealed wal not deleted without a slot: %v", walFiles(t, e, "ns"))
}

// 2a.2: DeleteNamespace with retained segments releases readers and removes the
// wal dir (no leaked fds, no leftover files).
func TestDeleteNamespaceWithRetained(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 3
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	e.SetReplicationFloor("ns", 0)
	if _, err := e.Append(ctx, "ns", makeRecs(0, 3)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Append(ctx, "ns", makeRecs(3, 3)); err != nil {
		t.Fatal(err)
	}
	waitForSealed(t, e, "ns", 6)
	waitRetained(t, e, "ns", 2)

	// Touch a retained read so a lazy reader is actually open, then delete.
	if _, err := e.OpenReplicaCursor("ns", 0).Next(2); err != nil {
		t.Fatalf("prime retained reader: %v", err)
	}
	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatalf("delete namespace: %v", err)
	}
	if _, err := os.Stat(e.walDir("ns")); !os.IsNotExist(err) {
		t.Fatalf("wal dir should be gone, stat err=%v", err)
	}
}
