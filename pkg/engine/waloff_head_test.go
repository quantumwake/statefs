package engine

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestWALDisabledAppendAdvancesTheHead pins PERF-3b: on a WAL-disabled
// engine (the library default) a read at the head seeds the in-memory
// head, and a later append must move it — Head, TotalRows and a read at
// the old head all see the new rows.
func TestWALDisabledAppendAdvancesTheHead(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	e, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()
	if _, err := e.Append(ctx, "ns", []types.Record{{"i": int64(0)}, {"i": int64(1)}}); err != nil {
		t.Fatal(err)
	}
	if head, _ := e.Head(ctx, "ns"); head != 2 {
		t.Fatalf("head after the first append = %d, want 2", head)
	}
	if r, _ := e.ReadWithOptions(ctx, "ns", 2, 10, ReadOptions{}); r == nil || r.TotalRows != 2 || len(r.Records) != 0 {
		t.Fatalf("read at the head before the second append: %+v", r)
	}

	if _, err := e.Append(ctx, "ns", []types.Record{{"i": int64(2)}}); err != nil {
		t.Fatal(err)
	}
	if head, _ := e.Head(ctx, "ns"); head != 3 {
		t.Fatalf("head after the second append = %d, want 3 (the WAL-disabled append never advanced it)", head)
	}
	r, err := e.ReadWithOptions(ctx, "ns", 2, 10, ReadOptions{})
	if err != nil || r.TotalRows != 3 || len(r.Records) != 1 {
		t.Fatalf("read at the old head after the second append: %+v err=%v, want total 3 and the one new row", r, err)
	}
}
