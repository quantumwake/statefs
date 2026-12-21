// wal_files.go is what recovery and a truncate do with a WAL file they find
// on disk: take its rows, remove it because it proves to hold none, or keep
// it and say so.
//
// A file with no rows is not harmless. Its name is the first row it was made
// for, and that is where the namespace's next segment starts. A segment opens
// only at a name that is free, so a file left there refuses each append and
// each replica apply of a quiet namespace, across restarts, until someone
// removes it.
package engine

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/quantumwake/statefs/pkg/wal"
)

// replayWAL replays one WAL file of a namespace. It answers nil when there
// is nothing to take from the file:
//
//   - it holds no row: removed;
//   - it cannot be read, and rows may stand in it: kept under its name, and
//     err says so. The caller reports it. Nobody but an operator can say if
//     those rows may go.
func (e *Engine) replayWAL(namespace, path string) (*wal.ReplayResult, error) {
	res, err := wal.Replay(path)
	if err == nil && len(res.Records) > 0 {
		return res, nil
	}

	rowless, proofErr := wal.HoldsNoRow(path, namespace)
	if proofErr != nil {
		return nil, proofErr
	}

	if !rowless {
		return nil, fmt.Errorf("%w: %s (%s)", errUnreadableWAL, path, whyUnreadable(err))
	}

	info, statErr := os.Stat(path)
	if err := os.Remove(path); err != nil {
		return nil, fmt.Errorf("remove a wal file with no rows: %w", err)
	}

	if err != nil || statErr != nil || info.Size() > res.ValidBytes {
		// Not the everyday empty segment: this one had a part of a header,
		// or a part of a first record.
		e.logger.Warn("wal recovery: removed a wal file with no whole row; a crash in its first write left it",
			"namespace", namespace, "path", path, "bytes", sizeOf(info))
	}

	return nil, nil
}

// errUnreadableWAL is a WAL file that is damaged and may hold rows.
var errUnreadableWAL = fmt.Errorf("wal file is damaged and may hold rows")

func sizeOf(info os.FileInfo) int64 {
	if info == nil {
		return 0
	}

	return info.Size()
}

// whyUnreadable names the damage: a header that Replay refused, or a first
// record that failed its check.
func whyUnreadable(headerErr error) string {
	if headerErr != nil {
		return headerErr.Error()
	}

	return "the first record fails its check"
}

// removeStagedWALs removes the files a crash inside wal.Create left under
// their staging name. No rows are ever written under that name.
func (e *Engine) removeStagedWALs(walDirs string) {
	staged, _ := filepath.Glob(filepath.Join(walDirs, "*.wal"+wal.StagingSuffix))
	for _, path := range staged {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			e.logger.Warn("wal recovery: remove a staged wal file failed", "path", path, "error", err)
		}
	}
}

// walFileNamespace is the namespace that owns the WAL file at path
// (<root>/<namespace>/wal/<row>.wal).
func walFileNamespace(path string) string {
	return filepath.Base(filepath.Dir(filepath.Dir(path)))
}
