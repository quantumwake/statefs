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

// truncEngine builds a small-block WAL engine for the truncate oracles.
func truncEngine(t *testing.T, dir string) *Engine {
	t.Helper()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 10
	cfg.SegmentMaxAge = 0
	cfg.WALRetainUnacked = true
	// A 1-byte free-space floor: the default floor (10% of the disk) makes
	// the disk cache evict on a host with little free space, and the
	// result then depends on the host, not on the code.
	cfg.DiskCacheMinFreeBytes = 1

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	e, err := NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// fill appends rows carrying their position, in batches of batch.
func fill(t *testing.T, e *Engine, ns string, from, to, batch int64) {
	t.Helper()
	ctx := context.Background()
	for i := from; i < to; i += batch {
		n := batch
		if i+n > to {
			n = to - i
		}

		recs := make([]types.Record, n)
		for j := range recs {
			recs[j] = types.Record{"i": i + int64(j)}
		}

		if _, err := e.Append(ctx, ns, recs); err != nil {
			t.Fatal(err)
		}
	}
}

// verifyPrefix reads [0, want) and checks exact row identity + head.
func verifyPrefix(t *testing.T, e *Engine, ns string, want int64) {
	t.Helper()
	ctx := context.Background()
	head, err := e.Head(ctx, ns)
	if err != nil {
		t.Fatal(err)
	}

	if head != want {
		t.Fatalf("head = %d, want %d", head, want)
	}

	res, err := e.Read(ctx, ns, 0, want+10)
	if err != nil {
		t.Fatal(err)
	}

	if int64(len(res.Records)) != want || res.TotalRows != want {
		t.Fatalf("rows = %d (total %d), want exactly %d", len(res.Records), res.TotalRows, want)
	}

	for i, rec := range res.Records {
		if rec["i"] != int64(i) {
			t.Fatalf("row %d = %v after truncate", i, rec["i"])
		}
	}
}

// TestTruncateSuffixTailFork: fork in the WAL tail (the common case) —
// the suffix is archived, the prefix survives byte-exact, appends resume
// at the fork, and a full engine restart recovers the truncated state.
func TestTruncateSuffixTailFork(t *testing.T) {
	dir := t.TempDir()
	e := truncEngine(t, dir)
	ctx := context.Background()

	// 25 rows: [0,10) and [10,20) seal into blocks; [20,25) is WAL tail.
	fill(t, e, "ns", 0, 25, 5)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if n, _ := e.manifest.GetNamespaceRowCount(ctx, "ns"); n >= 20 {
			break
		}

		time.Sleep(20 * time.Millisecond)
	}

	// Fork at 22: rows 22..24 are the orphaned suffix (straddles the tail).
	rep, err := e.TruncateToFork(ctx, "ns", 22, "term-9")
	if err != nil {
		t.Fatal(err)
	}

	if rep == nil || rep.Mode != "suffix" || rep.Rows != 3 {
		t.Fatalf("report = %+v, want suffix mode, 3 rows archived", rep)
	}

	verifyPrefix(t, e, "ns", 22)

	// The archive exists, is self-describing, and holds the original file.
	archive := filepath.Join(dir, "blocks", "ns", "forked", "term-9")
	if _, err := os.Stat(filepath.Join(archive, "ARCHIVE.json")); err != nil {
		t.Fatalf("archive descriptor missing: %v", err)
	}

	entries, _ := os.ReadDir(archive)
	if len(entries) < 2 { // descriptor + ≥1 archived wal
		t.Fatalf("archive holds %d entries, want the suffix wal + descriptor", len(entries))
	}

	// Appends resume exactly at the fork.
	fill(t, e, "ns", 22, 30, 4)
	verifyPrefix(t, e, "ns", 30)

	// Restart: recovery must accept the rewritten segment (no torn state).
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e2 := truncEngine(t, dir)
	defer e2.Close()
	verifyPrefix(t, e2, "ns", 30)
}

// TestTruncateNoOpAtOrPastHead: fork at/above head does nothing.
func TestTruncateNoOpAtOrPastHead(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	fill(t, e, "ns", 0, 5, 5)

	rep, err := e.TruncateToFork(context.Background(), "ns", 5, "")
	if err != nil || rep != nil {
		t.Fatalf("truncate at head = (%+v, %v), want (nil, nil)", rep, err)
	}
}

// TestTruncateDeepForkArchivesNamespace: fork below the sealed watermark
// — v1 archives EVERYTHING (no block surgery) and resets the namespace
// empty; nothing is deleted.
func TestTruncateDeepForkArchivesNamespace(t *testing.T) {
	dir := t.TempDir()
	e := truncEngine(t, dir)
	defer e.Close()
	ctx := context.Background()

	fill(t, e, "ns", 0, 30, 5)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if n, _ := e.manifest.GetNamespaceRowCount(ctx, "ns"); n >= 30 {
			break
		}

		time.Sleep(20 * time.Millisecond)
	}

	// Fork at 15 — inside sealed history.
	rep, err := e.TruncateToFork(ctx, "ns", 15, "term-4")
	if err != nil {
		t.Fatal(err)
	}

	if rep.Mode != "namespace" {
		t.Fatalf("mode = %q, want namespace (deep fork)", rep.Mode)
	}

	// Namespace is empty; the archive holds the block files.
	head, _ := e.Head(ctx, "ns")
	if head != 0 {
		t.Fatalf("head after deep-fork archive = %d, want 0", head)
	}

	entries, _ := os.ReadDir(filepath.Join(dir, "blocks", "ns", "forked", "term-4"))
	if len(entries) < 3 { // ≥2 block/wal files + descriptor
		t.Fatalf("deep archive holds %d entries", len(entries))
	}
}
