package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// checkDataDir refuses a data folder the engine cannot use, before the
// engine opens it. Without this check a missing folder surfaces as the
// manifest's SQLite error ("unable to open database file: out of memory
// (14)"), which names neither the folder nor the cause.
//
// The member does not create the folder. A mistyped DATA_DIR that the
// member silently created would start an empty member beside the real
// data; in a container the image and the volume mount supply /data.
func checkDataDir(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("data folder %q does not exist: create it, or set DATA_DIR (-data) to an existing folder", path)
	}
	if err != nil {
		return fmt.Errorf("data folder %q cannot be read: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("data folder %q is not a folder: set DATA_DIR (-data) to a folder", path)
	}

	probe, err := os.CreateTemp(path, ".statefs-write-probe-*")
	if err != nil {
		return fmt.Errorf("data folder %q is not writable by this process: %w", path, err)
	}

	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return nil
}
