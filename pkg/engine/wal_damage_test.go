package engine

// wal_damage_test.go pins what a WAL file that cannot be read does to its
// namespace (wal_damage.go): no path gives its rows out again, the other rows
// stay readable, and the repair in docs/guides/damaged-wal-file.md works.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

// logBuffer collects the log of an engine whose goroutines write to it.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// line answers the log line at level that holds each part.
func (b *logBuffer) line(level string, parts ...string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, line := range strings.Split(b.buf.String(), "\n") {
		found := strings.Contains(line, "level="+level)
		for _, part := range parts {
			found = found && strings.Contains(line, part)
		}
		if found {
			return line, true
		}
	}

	return "", false
}

func openLogged(t *testing.T, cfg Config) (*Engine, *logBuffer) {
	t.Helper()
	log := &logBuffer{}
	e, err := NewEngine(cfg, slog.New(slog.NewTextHandler(log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e, log
}

// threeSegments leaves namespace ns as a crash does, with rows 0-19, 20-39 and
// 40-59 in one WAL file each, and answers the path of each file.
func threeSegments(t *testing.T, cfg Config) [3]string {
	t.Helper()
	e, paths := liveSegments(t, cfg)
	e.stopSealer()
	crash(e)
	return paths
}

// liveSegments is the same with the engine still open. It cannot seal.
func liveSegments(t *testing.T, cfg Config) (*Engine, [3]string) {
	t.Helper()
	e := openEngine(t, cfg)
	e.sealErr = func() error { return errors.New("injected: no seal") }
	var paths [3]string
	for i := range paths {
		if i > 0 {
			e.rotateActive(context.Background(), "ns")
		}
		mustAppend(t, e, "ns", makeRecs(20*i, 20))
		paths[i] = e.walFilePath("ns", int64(20*i))
	}
	return e, paths
}

// spoil changes a file in place.
func spoil(t *testing.T, path string, change func(content []byte)) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	change(content)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func spoilHeader(content []byte)      { content[2] ^= 0xFF }
func spoilFirstRecord(content []byte) { content[wal.HeaderSize("ns")+9] ^= 0xFF }

// refusesNewRows checks each path that adds rows, at position at.
func refusesNewRows(t *testing.T, e *Engine, namespace, path string, at int) {
	t.Helper()
	ctx := context.Background()
	calls := map[string]func() error{
		"client append": func() error { _, err := e.Append(ctx, namespace, makeRecs(at, 1)); return err },
		"replica apply": func() error { _, err := e.AppendAt(ctx, namespace, makeRecs(at, 1), int64(at)); return err },
		"transfer":      func() error { _, err := e.SealTail(ctx, namespace, true); return err },
		"installed block": func() error {
			return e.InstallBlock(ctx, &types.Block{ID: "b-1", Namespace: namespace, RowStart: 0, RowEnd: 99, RowCount: 100}, []byte("x"))
		},
	}
	for name, call := range calls {
		var damaged *DamagedWALError
		err := call()
		if !errors.Is(err, ErrWALDamaged) || !errors.As(err, &damaged) || damaged.Path != path {
			t.Errorf("%s: err = %v, want a DamagedWALError for %s", name, err, path)
			continue
		}
		for _, part := range []string{path, namespace, "docs/guides/damaged-wal-file.md"} {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("%s: %q does not say %q", name, err, part)
			}
		}
	}
	if e.isFrozen(namespace) {
		t.Error("the refused transfer froze the namespace")
	}
}

// TestDamagedFileRefusesNewRows: before, the segment in front of the damaged
// file became the active one, and rows 20 to 39 were given out a second time.
func TestDamagedFileRefusesNewRows(t *testing.T) {
	for name, damage := range map[string]func([]byte){"header": spoilHeader, "first record": spoilFirstRecord} {
		t.Run(name, func(t *testing.T) {
			cfg := noSweepConfig(t.TempDir())
			paths := threeSegments(t, cfg)
			if err := os.Remove(paths[2]); err != nil {
				t.Fatal(err)
			}
			spoil(t, paths[1], damage)

			e, log := openLogged(t, cfg)
			if _, ok := log.line("ERROR", paths[1], "namespace=ns", "docs/guides/damaged-wal-file.md"); !ok {
				t.Error("no error line names the file, its namespace and the guide")
			}
			refusesNewRows(t, e, "ns", paths[1], 20)
			if rows := readAll(t, e, "ns", 100); len(rows) != 20 {
				t.Fatalf("%d rows are readable, want the 20 good ones", len(rows))
			}
			mustAppend(t, e, "other", makeRecs(0, 1)) // the other namespaces go on
			if n := e.DamagedWALFiles(); n != 1 {
				t.Fatalf("DamagedWALFiles = %d, want 1", n)
			}

			// The repair, with no restart.
			if err := os.Rename(paths[1], filepath.Join(t.TempDir(), "kept.wal")); err != nil {
				t.Fatal(err)
			}
			if n := e.DamagedWALFiles(); n != 0 {
				t.Fatalf("DamagedWALFiles = %d after the repair, want 0", n)
			}
			applyAndRead(t, e, "ns", 20, 5)
			mustAppend(t, e, "ns", makeRecs(25, 5))
			if head, err := e.SealTail(context.Background(), "ns", false); err != nil || head != 30 {
				t.Fatalf("SealTail after the repair = %d, %v, want 30", head, err)
			}
		})
	}
}

// TestDamagedFileBetweenGoodOnes: the rows behind it stay readable. They do not
// seal while the file is there, and a restart does not change that.
func TestDamagedFileBetweenGoodOnes(t *testing.T) {
	ctx := context.Background()
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	spoil(t, paths[1], spoilHeader)
	e := openEngine(t, cfg)
	refusesNewRows(t, e, "ns", paths[1], 60)
	if err := e.Close(); err != nil { // seals 0-19
		t.Fatal(err)
	}

	e2 := openEngine(t, cfg)
	defer e2.Close()
	if head, err := e2.Head(ctx, "ns"); err != nil || head != 60 {
		t.Fatalf("head = %d, %v, want 60", head, err)
	}
	if sealed := sealedRows(t, e2, "ns"); sealed != 20 {
		t.Fatalf("sealed = %d, want 20: the rows in front of the file and no more", sealed)
	}
	if err := e2.forceRotate(ctx, "ns"); !errors.Is(err, ErrWALDamaged) {
		t.Fatalf("a seal of the whole tail: %v, want ErrWALDamaged", err)
	}
	refusesNewRows(t, e2, "ns", paths[1], 60)

	// The repair guide, on a primary: the rows behind the gap stay.
	if err := os.Rename(paths[1], filepath.Join(t.TempDir(), "kept.wal")); err != nil {
		t.Fatal(err)
	}
	mustAppend(t, e2, "ns", makeRecs(60, 5))
	if head, err := e2.SealTail(ctx, "ns", false); err != nil || head != 65 {
		t.Fatalf("SealTail = %d, %v, want 65", head, err)
	}
	if rows := readFrom(t, e2, "ns", 40); len(rows) != 25 {
		t.Fatalf("%d rows from 40 on, want 25", len(rows))
	}
	if _, err := e2.ReadWithOptions(ctx, "ns", 20, 10, ReadOptions{}); !errors.Is(err, ErrRowsUnavailable) {
		t.Fatalf("a page inside the gap: %v, want ErrRowsUnavailable", err)
	}
	// A page that is longer than the gap steps over it, as the guide says.
	page, err := e2.ReadWithOptions(ctx, "ns", 0, 100, ReadOptions{})
	if err != nil || len(page.Records) != 45 || page.NextOffset != 65 {
		t.Fatalf("a page over the gap: %+v, %v, want 45 rows and next 65", page, err)
	}
}

func readFrom(t *testing.T, e *Engine, namespace string, from int64) []types.Record {
	t.Helper()
	res, err := e.Read(context.Background(), namespace, from, 100)
	if err != nil {
		t.Fatal(err)
	}
	assertContiguous(t, res.Records, int(from))
	return res.Records
}

// TestDamagedFileOfSealedRows: the block has its rows. The file goes away with
// a warning, and it does not cry at each start.
func TestDamagedFileOfSealedRows(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	content, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	e := openEngine(t, cfg)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	spoilHeader(content)
	if err := os.WriteFile(paths[0], content, 0o600); err != nil {
		t.Fatal(err)
	}

	e2, log := openLogged(t, cfg)
	if _, ok := log.line("WARN", paths[0]); !ok {
		t.Error("no warning names the removed file")
	}
	if line, ok := log.line("ERROR"); ok {
		t.Errorf("an error for rows that are sealed: %s", line)
	}
	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Errorf("the file stays (err=%v)", err)
	}
	applyAndRead(t, e2, "ns", 60, 1)
}

// TestFileThatCannotBeRead: nothing is known about it, so it stays and counts
// as damaged. When the cause is gone, a restart has its rows again.
func TestFileThatCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every file")
	}
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	if err := os.Chmod(paths[2], 0); err != nil {
		t.Fatal(err)
	}
	e, _ := openLogged(t, cfg)
	refusesNewRows(t, e, "ns", paths[2], 40)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(paths[2], 0o600); err != nil {
		t.Fatal(err)
	}
	e2, _ := openLogged(t, cfg)
	applyAndRead(t, e2, "ns", 60, 1)
}

// TestFileThatCannotBeWritten: the file was read to its end, and it cannot be
// opened for more rows. Nothing in it is damaged and its rows are in memory.
// So they seal from there, and the namespace goes on.
func TestFileThatCannotBeWritten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every file")
	}
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	if err := os.Chmod(paths[2], 0o400); err != nil {
		t.Fatal(err)
	}

	// No seal works in the first run, so the file stays the durable copy of
	// its rows, and the next start has them again.
	blocks := filepath.Join(cfg.LocalPath, "ns", "blocks")
	if err := os.WriteFile(blocks, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e, log := openLogged(t, cfg)
	if _, ok := log.line("ERROR", paths[2]); !ok {
		t.Error("no error names the file that takes no more rows")
	}
	if n := e.DamagedWALFiles(); n != 0 {
		t.Fatalf("DamagedWALFiles = %d, want 0: the file was read to its end", n)
	}
	if rows := readFrom(t, e, "ns", 0); len(rows) != 60 {
		t.Fatalf("%d rows, want 60", len(rows))
	}
	crash(e)
	if err := os.Remove(blocks); err != nil {
		t.Fatal(err)
	}

	e2, _ := openLogged(t, cfg)
	applyAndRead(t, e2, "ns", 60, 1)
	waitForSealed(t, e2, "ns", 60)
	deadline := time.Now().Add(testPatience)
	for { // the file goes a moment after its segment
		_, err := os.Stat(paths[2])
		if os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sealed file stays (err=%v)", err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestAMarkGoesWithARecovery: a truncate fails and stands the namespace up
// again. The file that could not be read is good by then, so its rows are
// there and the namespace takes new ones.
func TestAMarkGoesWithARecovery(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every file")
	}
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	if err := os.Chmod(paths[1], 0); err != nil {
		t.Fatal(err)
	}
	e, _ := openLogged(t, cfg)
	refusesNewRows(t, e, "ns", paths[1], 60)
	if err := os.Chmod(paths[1], 0o600); err != nil {
		t.Fatal(err)
	}

	// A directory has the name that the file would get in the archive.
	taken := filepath.Join(cfg.LocalPath, "ns", "forked", "t1", filepath.Base(paths[1]))
	if err := os.MkdirAll(taken, 0o755); err != nil {
		t.Fatal(err)
	}
	if report, err := e.TruncateToFork(context.Background(), "ns", 50, "t1"); err == nil {
		t.Fatalf("the truncate worked: %+v", report)
	}
	if rows := readFrom(t, e, "ns", 0); len(rows) != 60 {
		t.Fatalf("%d rows, want 60", len(rows))
	}
	applyAndRead(t, e, "ns", 60, 1)
}

// TestAMarkStaysWhenTheLookFails: only a file that is not there is repaired.
// An error of another kind says nothing about it.
func TestAMarkStaysWhenTheLookFails(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	spoil(t, paths[2], spoilHeader)
	e, _ := openLogged(t, cfg)
	refusesNewRows(t, e, "ns", paths[2], 40)

	// A file in the place of the directory: the look fails with "not a
	// directory".
	walDir, aside := filepath.Dir(paths[2]), filepath.Join(t.TempDir(), "wal")
	if err := os.Rename(walDir, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(walDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.WALDamage("ns"); !errors.Is(err, ErrWALDamaged) {
		t.Errorf("WALDamage = %v while nobody can look, want ErrWALDamaged", err)
	}
	if err := os.Remove(walDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(aside, walDir); err != nil {
		t.Fatal(err)
	}
	refusesNewRows(t, e, "ns", paths[2], 40)
}

// TestADamagedFileWithNoRowInItsName: nobody can tell where its rows belong,
// so no block has them, and the file stays.
func TestADamagedFileWithNoRowInItsName(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	path := filepath.Join(filepath.Dir(paths[0]), "copy.wal")
	if err := os.WriteFile(path, []byte("a file with a header that nobody can read"), 0o600); err != nil {
		t.Fatal(err)
	}
	e, _ := openLogged(t, cfg)
	refusesNewRows(t, e, "ns", path, 60)
}

// TestTruncateToForkWithADamagedFile: a follower that must give up its rows
// from the fork on gives up the ones from the damaged file on as well. The
// feed brings them back. Without this the member could follow no namespace,
// because the truncate comes before the feed.
func TestTruncateToForkWithADamagedFile(t *testing.T) {
	ctx := context.Background()
	known := func(t *testing.T, cfg Config) (*Engine, [3]string) {
		paths := threeSegments(t, cfg)
		spoil(t, paths[1], spoilFirstRecord)
		return openEngine(t, cfg), paths
	}
	found := func(t *testing.T, cfg Config) (*Engine, [3]string) {
		e, paths := liveSegments(t, cfg)
		spoil(t, paths[1], spoilFirstRecord)
		if report, err := e.TruncateToFork(ctx, "ns", 50, "t0"); err == nil {
			t.Fatalf("the truncate cut through a file it cannot read: %+v", report)
		}
		refusesNewRows(t, e, "ns", paths[1], 60)
		return e, paths
	}
	for name, setUp := range map[string]func(*testing.T, Config) (*Engine, [3]string){"known since the start": known, "found by the truncate": found} {
		t.Run(name, func(t *testing.T) {
			cfg := noSweepConfig(t.TempDir())
			e, paths := setUp(t, cfg)
			defer e.Close()
			report, err := e.TruncateToFork(ctx, "ns", 50, "t1")
			if err != nil || report == nil {
				t.Fatalf("truncate = %+v, %v", report, err)
			}
			archived := filepath.Join(cfg.LocalPath, report.Dir, filepath.Base(paths[1]))
			if _, err := os.Stat(archived); err != nil {
				t.Errorf("the damaged file is not in the archive: %v", err)
			}
			if head, err := e.Head(ctx, "ns"); err != nil || head != 20 {
				t.Fatalf("head = %d, %v, want 20", head, err)
			}
			applyAndRead(t, e, "ns", 20, 40)
		})
	}
}

// TestWholeRowsBehindADamagedRecord: the replay stops at the damage. In the
// first record the whole file is damaged. Behind good rows, the file is cut
// there as before, but now it is copied first and the log says so.
func TestWholeRowsBehindADamagedRecord(t *testing.T) {
	start := int(wal.HeaderSize("ns"))
	tooLong := func(at int) func([]byte) {
		return func(content []byte) { binary.LittleEndian.PutUint32(content[at:], uint32(len(content))) }
	}

	t.Run("the first", func(t *testing.T) {
		cfg := noSweepConfig(t.TempDir())
		paths := threeSegments(t, cfg)
		spoil(t, paths[2], tooLong(start))
		e, _ := openLogged(t, cfg)
		refusesNewRows(t, e, "ns", paths[2], 40)
	})

	t.Run("the second", func(t *testing.T) {
		cfg := noSweepConfig(t.TempDir())
		paths := threeSegments(t, cfg)
		content, err := os.ReadFile(paths[2])
		if err != nil {
			t.Fatal(err)
		}
		second := start + 8 + int(binary.LittleEndian.Uint32(content[start:]))
		spoil(t, paths[2], tooLong(second))
		damaged, err := os.ReadFile(paths[2])
		if err != nil {
			t.Fatal(err)
		}

		e, log := openLogged(t, cfg)
		if _, ok := log.line("ERROR", paths[2], paths[2]+".kept-1", "next_row=41"); !ok {
			t.Error("no error names the file, its copy and the row where it was cut")
		}
		if kept, err := os.ReadFile(paths[2] + ".kept-1"); err != nil || !bytes.Equal(kept, damaged) {
			t.Errorf("the copy is not the file as it was (err=%v)", err)
		}
		applyAndRead(t, e, "ns", 41, 5)
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		e2, log := openLogged(t, cfg)
		if line, ok := log.line("ERROR"); ok {
			t.Errorf("the copy counts as a WAL file at the next start: %s", line)
		}
		applyAndRead(t, e2, "ns", 46, 1)
	})

	t.Run("the second, and no room for a copy", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes into every directory")
		}
		cfg := noSweepConfig(t.TempDir())
		paths := threeSegments(t, cfg)
		content, err := os.ReadFile(paths[2])
		if err != nil {
			t.Fatal(err)
		}
		spoil(t, paths[2], tooLong(start+8+int(binary.LittleEndian.Uint32(content[start:]))))
		damaged, err := os.ReadFile(paths[2])
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(paths[2])
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(dir, 0o755) }()
		e, _ := openLogged(t, cfg)
		if _, err := e.Append(context.Background(), "ns", makeRecs(41, 1)); !errors.Is(err, ErrWALDamaged) || !strings.Contains(err.Error(), "keep a copy") {
			t.Errorf("append = %v, want ErrWALDamaged with the cause", err)
		}
		if after, err := os.ReadFile(paths[2]); err != nil || !bytes.Equal(after, damaged) {
			t.Errorf("the file was cut with no copy (err=%v)", err)
		}
	})

	t.Run("none: a cut write", func(t *testing.T) {
		cfg := noSweepConfig(t.TempDir())
		paths := threeSegments(t, cfg)
		info, err := os.Stat(paths[2])
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(paths[2], info.Size()-3); err != nil {
			t.Fatal(err)
		}
		e, log := openLogged(t, cfg)
		if line, ok := log.line("ERROR"); ok {
			t.Errorf("an error for an ordinary crash: %s", line)
		}
		applyAndRead(t, e, "ns", 59, 1)
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}

		// Inside the first record of a file: it goes away with a warning.
		path := e.walFilePath("ns", 60)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		w, err := wal.Create(path, "ns", 60, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Append(makeRecs(60, 1)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, wal.HeaderSize("ns")+15); err != nil {
			t.Fatal(err)
		}
		e2, log := openLogged(t, cfg)
		if _, ok := log.line("WARN", path, "bytes="); !ok {
			t.Error("no warning names the removed file and its size")
		}
		applyAndRead(t, e2, "ns", 60, 1)
	})
}

// manifestDown is a manifest whose row counts cannot be read.
type manifestDown struct{ types.Manifest }

func (manifestDown) GetNamespaceRowCount(context.Context, string) (int64, error) {
	return 0, errors.New("injected: the manifest cannot be read")
}

// TestAppendWithNoPlaceForItsSegment: no segment opens at a row that is a
// guess, and none without its file. The cause goes to the caller, and when it
// is gone the namespace goes on.
func TestAppendWithNoPlaceForItsSegment(t *testing.T) {
	ctx := context.Background()
	e := openEngine(t, noSweepConfig(t.TempDir()))
	defer e.Close()
	mustAppend(t, e, "ns", makeRecs(0, 20))
	if _, err := e.SealTail(ctx, "ns", false); err != nil {
		t.Fatal(err)
	}
	up := e.manifest
	e.manifest = manifestDown{up}
	if _, err := e.Append(ctx, "ns", makeRecs(20, 1)); err == nil || !strings.Contains(err.Error(), "the manifest cannot be read") {
		t.Fatalf("append with no row count: %v", err)
	}
	e.manifest = up
	applyAndRead(t, e, "ns", 20, 1)

	inTheWay := filepath.Join(e.config.LocalPath, "blocked")
	if err := os.WriteFile(inTheWay, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Append(ctx, "blocked", makeRecs(0, 1)); err == nil || !strings.Contains(err.Error(), "create wal dir") {
		t.Fatalf("append with no directory: %v", err)
	}
	if err := os.Remove(inTheWay); err != nil {
		t.Fatal(err)
	}
	applyAndRead(t, e, "blocked", 0, 1)
}

// TestRecoveryThatCannotRemoveAFile: a file with no rows stands at the next
// row, and the directory takes no change. The start works, it says so, and the
// namespace is refused for that reason. A restart with the cause gone has it
// back.
func TestRecoveryThatCannotRemoveAFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into every directory")
	}
	cfg := noSweepConfig(t.TempDir())
	e := openEngine(t, cfg)
	path := e.walFilePath("ns", 0)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path, path + ".new"} {
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lock := func(mode os.FileMode) {
		t.Helper()
		if err := os.Chmod(filepath.Dir(path), mode); err != nil {
			t.Fatal(err)
		}
	}
	lock(0o555)
	defer func() { _ = os.Chmod(filepath.Dir(path), 0o755) }()
	e2, log := openLogged(t, cfg)
	if _, ok := log.line("WARN", path+".new"); !ok {
		t.Error("no warning names the staging file that stays")
	}
	if _, err := e2.Append(context.Background(), "ns", makeRecs(0, 1)); !errors.Is(err, ErrWALDamaged) || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("append = %v, want ErrWALDamaged with the cause", err)
	}
	if err := e2.Close(); err != nil {
		t.Fatal(err)
	}
	lock(0o755)
	e3, _ := openLogged(t, cfg)
	applyAndRead(t, e3, "ns", 0, 1)
}

// TestRecoveryWithNoRowCount: a good file whose place nobody can tell is not
// passed over. The next start with the manifest back has its rows.
func TestRecoveryWithNoRowCount(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	e := openEngine(t, cfg)
	mustAppend(t, e, "ns", makeRecs(0, 20))
	crash(e)
	e = openEngine(t, cfg) // one open segment: nothing seals beside the test
	path := e.walFilePath("ns", 0)
	got := func() recovered {
		up := e.manifest
		e.manifest = manifestDown{up}
		defer func() { e.manifest = up }()
		return e.recoverSegment(context.Background(), "ns", path)
	}()
	if got.damage == nil || got.segment != nil || got.stale {
		t.Fatalf("recoverSegment = %+v, want damage only", got)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the file: %v", err)
	}
	applyAndRead(t, e, "ns", 20, 1)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestAGoodFileComesBack is the other half of the repair: the file is good,
// and only its reading failed. When the cause is gone, a restart has each row.
// So nothing behind the file may seal while it is out of reach: the sealed
// count would pass its rows, and the restart would take it for a leftover.
func TestAGoodFileComesBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads each file")
	}
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	if err := os.Chmod(paths[1], 0); err != nil {
		t.Fatal(err)
	}
	e := openEngine(t, cfg)
	refusesNewRows(t, e, "ns", paths[1], 60)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(paths[1], 0o600); err != nil {
		t.Fatal(err)
	}
	e2 := openEngine(t, cfg)
	applyAndRead(t, e2, "ns", 60, 5)
	if err := e2.Close(); err != nil {
		t.Fatal(err)
	}
	e3 := openEngine(t, cfg)
	defer e3.Close()
	if sealed := sealedRows(t, e3, "ns"); sealed != 65 {
		t.Fatalf("sealed = %d after the repair, want 65", sealed)
	}
}

// TestAFileWhoseRowsAreInNoBlock: the sealed count is above the file's rows,
// but no block has them. The start takes them and seals them at their place
// (sealUnderBlocks).
func TestAFileWhoseRowsAreInNoBlock(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	away := filepath.Join(t.TempDir(), "away.wal")
	if err := os.Rename(paths[1], away); err != nil {
		t.Fatal(err)
	}
	e := openEngine(t, cfg)
	if err := e.Close(); err != nil { // seals 0-19 and 40-59
		t.Fatal(err)
	}
	if err := os.Rename(away, paths[1]); err != nil {
		t.Fatal(err)
	}
	e2 := openEngine(t, cfg)
	defer e2.Close()
	if sealed := sealedRows(t, e2, "ns"); sealed != 60 {
		t.Fatalf("sealed = %d, want 60", sealed)
	}
	if faults := e2.RowFaults(); faults != (RowFaultCounts{}) {
		t.Fatalf("%+v", faults)
	}
	applyAndRead(t, e2, "ns", 60, 5)
}

// TestTwoDamagedFiles: the repair of one of them is not enough.
func TestTwoDamagedFiles(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	spoil(t, paths[1], spoilHeader)
	spoil(t, paths[2], spoilFirstRecord)
	e, _ := openLogged(t, cfg)
	if n := e.DamagedWALFiles(); n != 2 {
		t.Fatalf("DamagedWALFiles = %d, want 2", n)
	}
	if err := os.Remove(paths[1]); err != nil {
		t.Fatal(err)
	}
	refusesNewRows(t, e, "ns", paths[2], 20)
	if err := os.Remove(paths[2]); err != nil {
		t.Fatal(err)
	}
	applyAndRead(t, e, "ns", 20, 1)
}

// mergedOverAGap is a manifest with one block over the rows 0 to 59 that has
// only 40 of them: compaction merged the blocks on both sides of a gap.
type mergedOverAGap struct{ types.Manifest }

func (mergedOverAGap) ListBlocksInRange(context.Context, string, int64, int64) ([]*types.Block, error) {
	return []*types.Block{{RowStart: 0, RowEnd: 59, RowCount: 40}}, nil
}

// TestABlockOverAGapHasNotTheRows: such a block does not prove that the rows
// of a file in the gap are sealed.
func TestABlockOverAGapHasNotTheRows(t *testing.T) {
	e := openEngine(t, noSweepConfig(t.TempDir()))
	defer e.Close()
	up := e.manifest
	defer func() { e.manifest = up }()
	e.manifest = mergedOverAGap{up}
	if e.inABlock(context.Background(), "ns", e.walFilePath("ns", 20)) {
		t.Fatal("a block with fewer rows than positions counts as the home of row 20")
	}
	e.manifest = noRanges{up}
	if e.inABlock(context.Background(), "ns", e.walFilePath("ns", 20)) {
		t.Fatal("with no answer from the manifest, row 20 counts as sealed")
	}
}

// noRanges is a manifest whose blocks cannot be read.
type noRanges struct{ types.Manifest }

func (noRanges) ListBlocksInRange(context.Context, string, int64, int64) ([]*types.Block, error) {
	return nil, errors.New("injected: the manifest cannot be read")
}

// TestASealBehindADamagedFileIsNotAFailure: each sweep offers the held rows to
// the sealer. That is no news, and it must not log an error each time.
func TestASealBehindADamagedFileIsNotAFailure(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	spoil(t, paths[1], spoilHeader)
	e, log := openLogged(t, cfg)
	h, ok := e.nsHandleFor("ns", false)
	if !ok {
		t.Fatal("the namespace has no tail")
	}
	e.rotateActive(context.Background(), "ns") // rows 40 to 59 are pending now
	e.drainSeals(context.Background(), "ns", h)
	if view := e.loadView("ns"); len(view.pending) != 1 || view.pending[0].startRow() != 40 {
		t.Fatalf("pending = %d segments, want the one from row 40", len(view.pending))
	}
	if line, ok := log.line("ERROR", "seal failed"); ok {
		t.Fatalf("a held seal is logged as a failure: %s", line)
	}
	if h.reliefHold.Load() == 0 {
		t.Error("the relief would pick the held segment again in each round")
	}
	if err := e.behindDamage("ns", &segment{rowStart: 20}); !errors.Is(err, ErrWALDamaged) {
		t.Errorf("a segment at the first damaged row: %v, want ErrWALDamaged", err)
	}
	if err := e.behindDamage("ns", &segment{rowStart: 19}); err != nil {
		t.Errorf("a segment in front of the damage: %v", err)
	}
}
