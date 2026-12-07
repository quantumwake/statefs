package engine

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestNamespaceSizes: the metering surface reports real rows and real
// bytes, split by component — sealed blocks vs WAL tail — and empties out
// when the namespace is deleted.
func TestNamespaceSizes(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 100 // seal quickly so BOTH components exist
	cfg.SegmentMaxAge = 0

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	e, err := NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}

	defer e.Close()
	ctx := context.Background()

	// An unknown namespace measures as zero, never as an error.
	empty, err := e.NamespaceSize(ctx, "ghost")
	if err != nil || empty != (NamespaceSize{}) {
		t.Fatalf("ghost size = %+v (%v), want zeros", empty, err)
	}

	// 250 rows in 25-row batches: rotation happens on append boundaries, so
	// batching past MaxRowsPerFile yields sealed blocks + an unsealed tail.
	for base := 0; base < 250; base += 25 {
		recs := make([]types.Record, 25)
		for j := range recs {
			recs[j] = types.Record{"i": int64(base + j), "pad": "0123456789abcdef"}
		}

		if _, err := e.Append(ctx, "m", recs); err != nil {
			t.Fatal(err)
		}
	}

	// Seals are asynchronous: wait until the sealed blocks show up.
	var size NamespaceSize
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		size, err = e.NamespaceSize(ctx, "m")
		if err != nil {
			t.Fatal(err)
		}

		if size.BlockBytes > 0 {
			break
		}

		time.Sleep(20 * time.Millisecond)
	}

	if size.Rows != 250 {
		t.Fatalf("rows = %d, want 250", size.Rows)
	}

	if size.BlockBytes <= 0 || size.WALBytes <= 0 {
		t.Fatalf("bytes = blocks %d, wal %d — want both components > 0", size.BlockBytes, size.WALBytes)
	}

	if size.TotalBytes != size.BlockBytes+size.WALBytes {
		t.Fatalf("total %d != blocks %d + wal %d", size.TotalBytes, size.BlockBytes, size.WALBytes)
	}

	if size.AvgRowBytes <= 0 {
		t.Fatalf("avg row bytes = %d, want > 0", size.AvgRowBytes)
	}

	// INCREMENTAL: the counter is seeded now; further seals must ADD to it
	// (seal-fed, no rescan). 100 more rows = one more sealed block.
	before := size.BlockBytes
	for base := 250; base < 350; base += 25 {
		recs := make([]types.Record, 25)
		for j := range recs {
			recs[j] = types.Record{"i": int64(base + j), "pad": "0123456789abcdef"}
		}

		if _, err := e.Append(ctx, "m", recs); err != nil {
			t.Fatal(err)
		}
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		size, _ = e.NamespaceSize(ctx, "m")
		if size.BlockBytes > before {
			break
		}

		time.Sleep(20 * time.Millisecond)
	}

	if size.BlockBytes <= before {
		t.Fatalf("block bytes did not grow after more seals: %d -> %d", before, size.BlockBytes)
	}

	if size.Rows != 350 {
		t.Fatalf("rows = %d, want 350", size.Rows)
	}

	// Compaction invalidates -> reseed keeps the number honest (merged
	// blocks may compress differently; it just must stay > 0 and match a
	// fresh manifest walk).
	if err := e.Compact(ctx, "m"); err != nil {
		t.Fatal(err)
	}

	after, err := e.NamespaceSize(ctx, "m")
	if err != nil || after.Rows != 350 || after.BlockBytes <= 0 {
		t.Fatalf("post-compaction size = %+v (%v), want 350 rows with positive block bytes", after, err)
	}

	// The bulk call reports the same namespace.
	all, err := e.NamespaceSizes(ctx)
	if err != nil || all["m"].Rows != 350 {
		t.Fatalf("bulk sizes = %+v (%v), want m at 350 rows", all, err)
	}

	// Deletion empties the ledger (and the size cache with it).
	if err := e.DeleteNamespace(ctx, "m"); err != nil {
		t.Fatal(err)
	}

	gone, err := e.NamespaceSize(ctx, "m")
	if err != nil || gone.Rows != 0 || gone.BlockBytes != 0 {
		t.Fatalf("post-delete size = %+v (%v), want zeros", gone, err)
	}
}
