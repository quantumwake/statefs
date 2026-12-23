// Package tier provides storage tier implementations (local disk, S3).
package tier

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/quantumwake/statefs/pkg/internal/durable"
)

// LocalStorage implements types.TierStorage for local disk. All paths are
// resolved relative to basePath.
type LocalStorage struct {
	basePath string // root directory; created by NewLocalStorage
}

// NewLocalStorage creates a new local disk tier rooted at basePath.
// The directory is created if it doesn't exist.
func NewLocalStorage(basePath string) (*LocalStorage, error) {
	if err := durable.MkdirAll(basePath, 0755); err != nil {
		return nil, fmt.Errorf("create base dir: %w", err)
	}
	return &LocalStorage{basePath: basePath}, nil
}

// Write creates (or truncates) the file at path, streams data into it, and
// fsyncs the file and then its directory before it returns the byte count.
// The caller records the block in the manifest next and can then remove the
// only other copy of its rows (a WAL file, the source blocks of a merge), so
// the block must keep its name as well as its bytes after a power loss.
func (l *LocalStorage) Write(ctx context.Context, path string, data io.Reader) (int64, error) {
	fullPath := l.fullPath(path)

	// Ensure parent directory exists.
	dir := filepath.Dir(fullPath)
	if err := durable.MkdirAll(dir, 0755); err != nil {
		return 0, fmt.Errorf("create dir %s: %w", dir, err)
	}

	f, err := os.Create(fullPath)
	if err != nil {
		return 0, fmt.Errorf("create file: %w", err)
	}
	defer f.Close()

	n, err := io.Copy(f, data)
	if err != nil {
		return n, fmt.Errorf("write file: %w", err)
	}

	if err := f.Sync(); err != nil {
		return n, fmt.Errorf("sync file: %w", err)
	}

	if err := syncDir(dir); err != nil {
		return n, fmt.Errorf("sync dir %s: %w", dir, err)
	}

	return n, nil
}

// syncDir is durable.SyncDir. Tests put a failing one in its place, because
// only a power loss can show that this sync is missing.
var syncDir = durable.SyncDir

// Read opens the file at path; the caller must Close it.
func (l *LocalStorage) Read(ctx context.Context, path string) (io.ReadCloser, error) {
	fullPath := l.fullPath(path)
	f, err := os.Open(fullPath)
	if err != nil {
		return nil, fmt.Errorf("open file: %w", err)
	}
	return f, nil
}

// Delete removes the file at path; a missing file is not an error.
func (l *LocalStorage) Delete(ctx context.Context, path string) error {
	fullPath := l.fullPath(path)
	if err := os.Remove(fullPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete file: %w", err)
	}
	return nil
}

// Exists reports whether a file is present at path (via os.Stat).
func (l *LocalStorage) Exists(ctx context.Context, path string) (bool, error) {
	fullPath := l.fullPath(path)
	_, err := os.Stat(fullPath)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, fmt.Errorf("stat file: %w", err)
}

// Size returns the file's size in bytes without reading it.
func (l *LocalStorage) Size(ctx context.Context, path string) (int64, error) {
	fi, err := os.Stat(l.fullPath(path))
	if err != nil {
		return 0, fmt.Errorf("stat file: %w", err)
	}
	return fi.Size(), nil
}

// List answers the tier-relative paths of every file under prefix, walking
// subdirectories. A prefix that does not exist answers no paths and no
// error — nothing to list is not a failure. This is an OPTIONAL capability
// (types.TierLister), the way TierCopier is: only callers that need to
// enumerate — today only compaction, sweeping the staging directory it owns
// after a crash (pkg/compaction's sweepStagedBlocks) — ask for it, and they
// degrade rather than fail when a tier does not offer it.
func (l *LocalStorage) List(ctx context.Context, prefix string) ([]string, error) {
	root := l.fullPath(prefix)
	var paths []string
	err := filepath.WalkDir(root, func(full string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(l.basePath, full)
		if relErr != nil {
			return relErr
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", prefix, err)
	}
	return paths, nil
}

// fullPath resolves a tier-relative path under basePath.
func (l *LocalStorage) fullPath(path string) string {
	return filepath.Join(l.basePath, path)
}
