package tier

import (
	"bytes"
	"context"
	"io"
	"os"
	"testing"
)

func TestLocalStorageRoundTrip(t *testing.T) {
	dir, err := os.MkdirTemp("", "statefs-local-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	ls, err := NewLocalStorage(dir)
	if err != nil {
		t.Fatalf("new local storage: %v", err)
	}

	ctx := context.Background()
	data := []byte("hello statefs")

	// Write.
	n, err := ls.Write(ctx, "ns/test.parquet", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if n != int64(len(data)) {
		t.Errorf("expected %d bytes, wrote %d", len(data), n)
	}

	// Exists.
	exists, err := ls.Exists(ctx, "ns/test.parquet")
	if err != nil {
		t.Fatalf("exists: %v", err)
	}
	if !exists {
		t.Fatal("expected file to exist")
	}

	// Read.
	rc, err := ls.Read(ctx, "ns/test.parquet")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	defer rc.Close()
	got, _ := io.ReadAll(rc)
	if !bytes.Equal(got, data) {
		t.Errorf("expected '%s', got '%s'", data, got)
	}

	// Delete.
	if err := ls.Delete(ctx, "ns/test.parquet"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	exists, _ = ls.Exists(ctx, "ns/test.parquet")
	if exists {
		t.Fatal("file should be deleted")
	}
}

// TestLocalStorageList covers the optional types.TierLister capability:
// tier-relative paths under a prefix, walking subdirectories, and a missing
// prefix answering nothing rather than an error — the shape
// pkg/compaction's sweepStagedBlocks relies on when it tidies the staging
// directory a killed merge left behind.
func TestLocalStorageList(t *testing.T) {
	dir := t.TempDir()
	ls, err := NewLocalStorage(dir)
	if err != nil {
		t.Fatalf("new local storage: %v", err)
	}
	ctx := context.Background()

	if paths, err := ls.List(ctx, ".compaction-tmp"); err != nil || len(paths) != 0 {
		t.Fatalf("missing prefix: got %v, %v; want no paths and no error", paths, err)
	}

	for _, path := range []string{".compaction-tmp/a.parquet", ".compaction-tmp/nested/b.parquet", "ns/block.parquet"} {
		if _, err := ls.Write(ctx, path, bytes.NewReader([]byte("x"))); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	paths, err := ls.List(ctx, ".compaction-tmp")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := map[string]bool{}
	for _, path := range paths {
		got[path] = true
	}
	if len(got) != 2 || !got[".compaction-tmp/a.parquet"] || !got[".compaction-tmp/nested/b.parquet"] {
		t.Fatalf("listed %v, want exactly the two files under the prefix", paths)
	}
}
