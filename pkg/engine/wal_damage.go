// wal_damage.go is what the engine does with a WAL file that it cannot read
// and that can hold rows: it keeps the file, and the namespace takes no rows
// until the file is gone.
//
// The rows in such a file have positions, and clients and followers know them.
// If the namespace took new rows, those would get the same positions. A
// follower that has the old rows would pass over the new ones as already
// applied, and the two members would differ with no message. So each path that
// adds rows asks here first: client appends, the feed, installed blocks and a
// transfer. Reads of the other rows go on.
//
// The rows behind such a file do not seal while it stands there. The sealed
// count would pass the rows in it, and recovery removes a file whose rows are
// sealed. An operator can find that the file is good and only could not be
// read; a restart then has each row again.
//
// An operator moves the file away (docs/guides/damaged-wal-file.md). The next
// append sees that it is gone and goes on, with no restart.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/quantumwake/statefs/pkg/wal"
)

// ErrWALDamaged is the class of DamagedWALError.
var ErrWALDamaged = errors.New("statefs: a WAL file of the namespace could not be read, and it can hold rows")

// DamagedWALError refuses new rows for a namespace. It says which file is in
// the way and what an operator must do.
type DamagedWALError struct {
	Namespace string
	Path      string
	Reason    string
}

func (e *DamagedWALError) Error() string {
	return fmt.Sprintf("statefs: namespace %q takes no new rows: its WAL file %s could not be read (%s) and can hold rows. "+
		"An operator must repair this: if the file is damaged, move it out of its directory to a safe place; "+
		"if it is good, remove the cause and restart the member. See docs/guides/damaged-wal-file.md",
		e.Namespace, e.Path, e.Reason)
}

func (e *DamagedWALError) Is(target error) bool { return target == ErrWALDamaged }

// damagedWALs is the files of one namespace that recovery could not read, by
// name, so in row order. It does not change once it is stored.
type damagedWALs []*DamagedWALError

// markDamaged stores what recovery found in a namespace. An empty list says
// that there is nothing.
func (e *Engine) markDamaged(namespace string, files damagedWALs) {
	if len(files) == 0 {
		e.damaged.Delete(namespace)
		return
	}

	e.damaged.Store(namespace, &files)
}

// WALDamage answers a DamagedWALError while a file that recovery could not
// read stands in the namespace's WAL directory, and nil when there is none.
// It looks at the disk only for a namespace with a mark, and it takes the mark
// away when the files are gone.
func (e *Engine) WALDamage(namespace string) error {
	mark, marked := e.damaged.Load(namespace)
	if !marked {
		return nil
	}

	for _, file := range *mark.(*damagedWALs) {
		if _, err := os.Lstat(file.Path); !errors.Is(err, fs.ErrNotExist) {
			return file
		}
	}

	if e.damaged.CompareAndDelete(namespace, mark) {
		e.logger.Info("the damaged wal files of the namespace are gone; it takes rows again", "namespace", namespace)
	}

	return nil
}

// DamagedWALFiles is how many such files stand now, for a status page.
func (e *Engine) DamagedWALFiles() int {
	n := 0
	e.damaged.Range(func(namespace, mark any) bool {
		if e.WALDamage(namespace.(string)) != nil {
			n += len(*mark.(*damagedWALs))
		}
		return true
	})

	return n
}

// keepDamaged reports a WAL file that recovery does not take, for reason, and
// answers its mark. It answers nil when the file holds nothing that a block
// does not have: the file is then removed, as each other file that a seal
// left behind.
func (e *Engine) keepDamaged(ctx context.Context, namespace, path string, reason error) *DamagedWALError {
	if e.inABlock(ctx, namespace, path) {
		e.logger.Warn("wal recovery: removed a damaged wal file; its rows are in a block",
			"namespace", namespace, "path", path, "error", reason)
		_ = os.Remove(path)
		return nil
	}

	e.logger.Error("wal recovery: a wal file cannot be read and can hold rows; it stays on disk, and its namespace takes no new rows until an operator moves it away (docs/guides/damaged-wal-file.md)",
		"namespace", namespace, "path", path, "error", reason)
	return &DamagedWALError{Namespace: namespace, Path: path, Reason: reason.Error()}
}

// inABlock says if the rows of the WAL file at path are in a sealed block. A
// segment seals as a whole, so its first row decides, and the file's name has
// it: the header may not be readable. The count of sealed rows does not
// decide, because a segment after a damaged one can be sealed. Nor does a
// block that has fewer rows than positions.
func (e *Engine) inABlock(ctx context.Context, namespace, path string) bool {
	row, ok := walFileRow(path)
	if !ok {
		return false
	}

	blocks, err := e.manifest.ListBlocksInRange(ctx, namespace, row, row)
	if err != nil || len(blocks) == 0 {
		return false
	}

	b := blocks[0]
	return int64(b.RowCount) == b.RowEnd-b.RowStart+1
}

// errRowsInNoBlock is a file that is good and has no place: rows after it are
// sealed, and its own are not. An older version, or a file that was away for
// some time, leaves that. The file is the only copy.
var errRowsInNoBlock = errors.New("the file is good, but later rows are sealed and its own are in no block")

// behindDamage answers the DamagedWALError of a file in front of the segment,
// and nil when the segment may seal.
func (e *Engine) behindDamage(namespace string, s *segment) error {
	row, damaged := e.firstDamagedRow(namespace)
	if !damaged || s.startRow() < row {
		return nil
	}

	return e.WALDamage(namespace)
}

// firstDamagedRow is the first row of the first file that recovery could not
// read, or false when the namespace has none.
func (e *Engine) firstDamagedRow(namespace string) (int64, bool) {
	var damaged *DamagedWALError
	if !errors.As(e.WALDamage(namespace), &damaged) {
		return 0, false
	}

	return walFileRow(damaged.Path)
}

// walFileRow is the first row of a WAL file, from its name (walFilePath).
func walFileRow(path string) (int64, bool) {
	row, err := strconv.ParseInt(strings.TrimSuffix(filepath.Base(path), ".wal"), 10, 64)
	return row, err == nil && row >= 0
}

// cutTornTail reports what OpenForAppend is about to cut from a file whose
// last records cannot be read. A crash inside an append leaves half a record,
// and that is no loss. Whole rows behind the bad record are one: they were
// written, and recovery stops before them. The file is then copied first,
// under a name that recovery does not read.
func (e *Engine) cutTornTail(namespace, path string, res *wal.ReplayResult) error {
	if !res.Truncated {
		return nil
	}

	behind, err := wal.RowBehind(path, res.ValidBytes)
	if err != nil {
		return err
	}

	if !behind {
		return nil
	}

	kept, err := wal.Keep(path)
	if err != nil {
		return fmt.Errorf("keep a copy before the cut: %w", err)
	}

	e.logger.Error("wal recovery: a damaged record stands before whole rows; the file is cut at the damage, and the rows behind it are only in the copy (docs/guides/damaged-wal-file.md)",
		"namespace", namespace, "path", path, "copy", kept,
		"next_row", res.Header.RowStart+int64(len(res.Records)), "cut_at_byte", res.ValidBytes)
	return nil
}
