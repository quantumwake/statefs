package tier

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestLocalWriteSyncsTheDirectory: a write is done only when the file's name
// is durable too. The caller then removes the only other copy of the rows, so
// a directory that cannot be synced fails the write.
func TestLocalWriteSyncsTheDirectory(t *testing.T) {
	root := t.TempDir()
	storage, err := NewLocalStorage(root)
	if err != nil {
		t.Fatal(err)
	}

	real := syncDir
	defer func() { syncDir = real }()

	var synced []string
	syncDir = func(dir string) error {
		if _, err := os.Stat(filepath.Join(dir, "b.parquet")); err != nil {
			t.Errorf("the directory was synced before the file was in it: %v", err)
		}

		synced = append(synced, dir)
		return real(dir)
	}
	n, err := storage.Write(context.Background(), "ns/blocks/b.parquet", bytes.NewReader([]byte("rows")))
	if err != nil || n != 4 {
		t.Fatalf("write: n=%d err=%v", n, err)
	}

	want := filepath.Join(root, "ns", "blocks")
	if len(synced) != 1 || synced[0] != want {
		t.Fatalf("synced directories = %v, want only %s", synced, want)
	}

	injected := errors.New("injected: the directory sync fails")
	syncDir = func(string) error { return injected }
	if _, err := storage.Write(context.Background(), "ns/blocks/c.parquet", bytes.NewReader(nil)); !errors.Is(err, injected) {
		t.Fatalf("write with a failed directory sync: err = %v, want the injected one", err)
	}
}
