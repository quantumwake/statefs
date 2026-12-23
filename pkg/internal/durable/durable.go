// Package durable makes directory changes survive a power loss. An fsync of a
// file keeps its bytes. It does not keep the file's NAME: the name is in the
// directory, and the directory needs an fsync of its own.
package durable

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// SyncDir makes the names in dir durable: files made, renamed or removed
// there. A file system that cannot sync a directory answers nil, because the
// caller has no better thing to do there.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}

	defer d.Close()
	err = d.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return nil
	}

	return err
}

// MkdirAll is os.MkdirAll with each new directory's name made durable in its
// parent. A directory that exists costs one stat.
func MkdirAll(dir string, perm os.FileMode) error {
	info, err := os.Stat(dir)
	if err == nil && info.IsDir() {
		return nil
	}

	parent := filepath.Dir(dir)
	if parent != dir {
		if err := MkdirAll(parent, perm); err != nil {
			return err
		}
	}

	// os.MkdirAll and not os.Mkdir: another caller can make it first.
	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}

	return SyncDir(parent)
}
