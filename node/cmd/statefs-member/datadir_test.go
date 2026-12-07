package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A missing data folder is refused with a message that names the folder
// and the fix, not the manifest's SQLite error.
func TestCheckDataDirMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")

	err := checkDataDir(missing)
	if err == nil {
		t.Fatal("a missing data folder was accepted")
	}
	if !strings.Contains(err.Error(), "does not exist") || !strings.Contains(err.Error(), missing) {
		t.Fatalf("error does not name the folder and the cause: %v", err)
	}
	if _, statErr := os.Stat(missing); statErr == nil {
		t.Fatal("checkDataDir created the folder; it must only check")
	}
}

func TestCheckDataDirNotAFolder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	err := checkDataDir(file)
	if err == nil || !strings.Contains(err.Error(), "is not a folder") {
		t.Fatalf("a file was accepted as the data folder: %v", err)
	}
}

func TestCheckDataDirNotWritable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("folder permissions do not stop this user")
	}

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	err := checkDataDir(dir)
	if err == nil || !strings.Contains(err.Error(), "not writable") {
		t.Fatalf("a read-only folder was accepted: %v", err)
	}
}

// A usable folder passes and is left as it was: the write probe is removed.
func TestCheckDataDirAcceptsAndLeavesNoProbe(t *testing.T) {
	dir := t.TempDir()

	if err := checkDataDir(dir); err != nil {
		t.Fatalf("a usable folder was refused: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("checkDataDir left %d entries behind", len(entries))
	}
}
