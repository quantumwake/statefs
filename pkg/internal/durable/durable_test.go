package durable

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMkdirAll(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "a", "b", "c")
	for range 2 { // the second call finds it there
		if err := MkdirAll(deep, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(deep); err != nil || !info.IsDir() {
		t.Fatalf("stat %s: %v", deep, err)
	}

	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MkdirAll(filepath.Join(file, "x"), 0o755); err == nil {
		t.Fatal("a directory under a file was made")
	}
}

// TestMkdirAllSyncsTheParent: a directory without the read permission takes a
// new name and cannot be synced, so the call must not say that the name is
// durable.
func TestMkdirAllSyncsTheParent(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads each directory")
	}

	parent := filepath.Join(t.TempDir(), "parent")
	if err := os.Mkdir(parent, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

	if err := MkdirAll(filepath.Join(parent, "new"), 0o755); !os.IsPermission(err) {
		t.Fatalf("err = %v, want the failure of the parent's sync", err)
	}
}

func TestSyncDir(t *testing.T) {
	if err := SyncDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := SyncDir(filepath.Join(t.TempDir(), "missing")); !os.IsNotExist(err) {
		t.Fatalf("err = %v, want not exist", err)
	}
}
