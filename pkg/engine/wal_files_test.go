package engine

// wal_files_test.go pins that a namespace takes appends again after a crash
// or a failed seal, whatever file or segment that left, and that no file
// which may hold rows is removed.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/wal"
)

// noSweepConfig keeps every tail where the test puts it.
func noSweepConfig(dir string) Config {
	cfg := walConfig(dir)
	cfg.MaxRowsPerFile = 50_000
	cfg.SegmentMaxAge = time.Hour
	return cfg
}

// applyAndRead applies n rows at from, as a follower does, and checks that
// the namespace then holds rows 0 to from+n-1 once each.
func applyAndRead(t *testing.T, e *Engine, namespace string, from, n int) {
	t.Helper()
	if _, err := e.AppendAt(context.Background(), namespace, makeRecs(from, n), int64(from)); err != nil {
		t.Fatalf("replica apply at %d: %v", from, err)
	}
	rows := readAll(t, e, namespace, from+n+100)
	if len(rows) != from+n {
		t.Fatalf("%s has %d rows, want %d", namespace, len(rows), from+n)
	}
	assertContiguous(t, rows, 0)
}

// TestAppendAfterAFailedSealTail: SealTail freezes the active segment before
// it seals. When the seal fails, the frozen rows are above the sealed count,
// and the next segment starts after them.
func TestAppendAfterAFailedSealTail(t *testing.T) {
	ctx := context.Background()
	cfg := noSweepConfig(t.TempDir())
	e := openEngine(t, cfg)
	mustAppend(t, e, "ns", makeRecs(0, 20))
	e.sealErr = func() error { return errors.New("injected: no space left on device") }

	if _, err := e.SealTail(ctx, "ns", false); err == nil {
		t.Fatal("SealTail did not report the failed seal")
	}
	if head, err := e.Head(ctx, "ns"); err != nil || head != 20 {
		t.Fatalf("head after the failed seal = %d, %v, want 20", head, err)
	}
	applyAndRead(t, e, "ns", 20, 5)

	// Again, with one frozen segment there already, and as a client.
	if _, err := e.SealTail(ctx, "ns", false); err == nil {
		t.Fatal("the second SealTail did not report the failed seal")
	}
	mustAppend(t, e, "ns", makeRecs(25, 5))

	// A rotation leaves an empty active segment; SealTail drops it.
	e.rotateActive(ctx, "ns")
	if _, err := e.SealTail(ctx, "ns", false); err == nil {
		t.Fatal("the third SealTail did not report the failed seal")
	}
	applyAndRead(t, e, "ns", 30, 5)

	// A crash now leaves several files, and recovery puts them in order.
	e.stopSealer()
	crash(e)
	e2 := openEngine(t, cfg)
	defer e2.Close()
	applyAndRead(t, e2, "ns", 35, 5)
	if head, err := e2.SealTail(ctx, "ns", false); err != nil || head != 40 {
		t.Fatalf("SealTail with the disk back = %d, %v, want 40", head, err)
	}
	applyAndRead(t, e2, "ns", 40, 1)
}

// TestRestartClearsAWALFileWithNoRows: v0.7.5 and before could leave such a
// file at the row where the namespace's next segment starts, or at row 0 of a
// namespace whose first append never ended. Every append and apply was then
// refused with "file exists".
func TestRestartClearsAWALFileWithNoRows(t *testing.T) {
	header := make([]byte, wal.HeaderSize("quiet")-1) // cut one byte short
	copy(header, "STFSWAL\x01")
	for name, leftover := range map[string][]byte{"no bytes": nil, "a cut header": header, "zeros": make([]byte, 16)} {
		t.Run(name, func(t *testing.T) {
			cfg := noSweepConfig(t.TempDir())
			e := openEngine(t, cfg)
			mustAppend(t, e, "quiet", makeRecs(0, 20))
			plant := func(path string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, leftover, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			plant(e.walFilePath("quiet", 20))
			plant(e.walFilePath("newer", 0))
			plant(e.walFilePath("quiet", 20) + ".new")
			plant(e.walFilePath("quiet", 20) + ".0123456789abcdef.new")
			crash(e)

			// A clean stop seals the tail, so the next segment starts at 20.
			e2 := openEngine(t, cfg)
			if err := e2.Close(); err != nil {
				t.Fatal(err)
			}

			e3 := openEngine(t, cfg)
			defer e3.Close()
			for _, path := range []string{
				e3.walFilePath("quiet", 20), e3.walFilePath("newer", 0),
				e3.walFilePath("quiet", 20) + ".new", e3.walFilePath("quiet", 20) + ".0123456789abcdef.new",
			} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("%s is still there (err=%v)", path, err)
				}
			}
			applyAndRead(t, e3, "quiet", 20, 3)
			mustAppend(t, e3, "quiet", makeRecs(23, 1))
			applyAndRead(t, e3, "newer", 0, 3)
		})
	}
}

// TestRestartKeepsADamagedWALFile: a file that may hold rows is not removed
// and not passed over in silence. The rows before it stay readable.
func TestRestartKeepsADamagedWALFile(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	e := openEngine(t, cfg)
	mustAppend(t, e, "ns", makeRecs(0, 20))
	mustAppend(t, e, "donor", makeRecs(0, 20))
	crash(e)

	whole, err := os.ReadFile(e.walFilePath("donor", 0))
	if err != nil {
		t.Fatal(err)
	}
	tornHeader := bytes.Clone(whole)
	copy(tornHeader, "\x00\x00\x00\x00")
	badRecord := bytes.Clone(whole)
	badRecord[wal.HeaderSize("donor")+9] ^= 0xFF
	damaged := map[string][]byte{
		e.walFilePath("ns", 20):   tornHeader,
		e.walFilePath("donor", 0): badRecord,
	}
	for path, content := range damaged {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var log bytes.Buffer
	e2, err := NewEngine(cfg, slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	rows := readAll(t, e2, "ns", 100)
	if len(rows) != 20 {
		t.Fatalf("ns has %d rows, want 20", len(rows))
	}
	// The rows of a damaged file are not given out again (wal_damage_test.go).
	if _, err := e2.Append(context.Background(), "donor", makeRecs(0, 1)); !errors.Is(err, ErrWALDamaged) {
		t.Fatalf("append over a damaged file: err = %v, want ErrWALDamaged", err)
	}
	if err := e2.Close(); err != nil {
		t.Fatal(err)
	}
	for path, content := range damaged {
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, content) {
			t.Errorf("%s changed (err=%v)", path, err)
		}
		reported := false
		for _, line := range strings.Split(log.String(), "\n") {
			reported = reported || strings.Contains(line, "level=ERROR") && strings.Contains(line, path)
		}
		if !reported {
			t.Errorf("no error names %s; the log is:\n%s", path, log.String())
		}
	}
}

// TestTruncateToForkPassesARowlessFile: a follower that meets a fork must be
// able to cut it although a crash left a file with no rows.
func TestTruncateToForkPassesARowlessFile(t *testing.T) {
	ctx := context.Background()
	e := openEngine(t, noSweepConfig(t.TempDir()))
	defer e.Close()
	mustAppend(t, e, "ns", makeRecs(0, 20))
	if err := os.WriteFile(e.walFilePath("ns", 20), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := e.TruncateToFork(ctx, "ns", 12, "t1")
	if err != nil || report == nil || report.Rows != 8 {
		t.Fatalf("truncate = %+v, %v, want 8 rows archived", report, err)
	}
	applyAndRead(t, e, "ns", 12, 3)
	if _, err := e.SealTail(ctx, "ns", false); err != nil {
		t.Fatal(err)
	}
	applyAndRead(t, e, "ns", 15, 10)
}
