// wal_fault_test.go fails writes, syncs and closes of WAL files, and checks
// that each acknowledged row keeps its content and its position, and that a
// refused row takes no position of an acknowledged one (wal_failed.go).
// wal_fault_model_test.go does the same with random faults.
package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

var errDisk = errors.New("injected: the disk fails")

// faultDisk is the disk under the WAL files of one engine. next decides, for
// each operation, how much of it is done before it fails; a nil next never
// fails. It also knows what a power loss would leave of each file.
type faultDisk struct {
	mu    sync.Mutex
	next  func(op, path string) (share float64, fails bool)
	files map[string]*faultFile
}

func newFaultDisk() *faultDisk { return &faultDisk{files: map[string]*faultFile{}} }

// attach puts the disk under each WAL file that e opens from now on.
func (d *faultDisk) attach(e *Engine) { e.wrapWAL = d.wrap }

// wrap puts the disk under one file, one time. attachOpen asks for every
// open file of a namespace after a truncate, and the age sweep can rotate
// between the truncate and that call: the fresh active file came through
// e.wrapWAL, so it is under the disk already. A second wrap would put the
// disk under itself. The disk only learns the file again, because forget
// dropped it with the files the truncate archived.
func (d *faultDisk) wrap(real wal.File) wal.File {
	if f, wrapped := real.(*faultFile); wrapped {
		d.mu.Lock()
		d.files[f.path] = f
		d.mu.Unlock()
		return f
	}

	// A file can get its name by a rename; *os.File keeps the one it opened.
	// The file still has its staging name: <path>.<number>.new.
	path, _, _ := strings.Cut(real.(*os.File).Name(), ".wal.")
	path = strings.TrimSuffix(path, ".wal") + ".wal"
	f := &faultFile{File: real, disk: d, path: path}
	f.cached, _ = os.ReadFile(f.path) // the header, or what recovery wrote again and synced
	f.clean = len(f.cached)
	d.mu.Lock()
	d.files[f.path] = f
	d.mu.Unlock()
	return f
}

// fail makes the next operation op fail, one time, after share of its bytes.
func (d *faultDisk) fail(op string, share float64) { d.failAfter(op, 0, share) }

// failAfter is fail for the operation op that comes after skip good ones.
func (d *faultDisk) failAfter(op string, skip int, share float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.next = func(got, _ string) (float64, bool) {
		if got != op {
			return 0, false
		}

		if skip--; skip >= 0 {
			return 0, false
		}

		d.next = nil // called with mu held
		return share, true
	}
}

func (d *faultDisk) decide(op, path string) (float64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.next == nil {
		return 0, false
	}

	return d.next(op, path)
}

// faultFile is one WAL file. An fsync that fails drops the pages it did not
// write: the kernel calls them clean, and no later fsync writes them.
type faultFile struct {
	wal.File
	disk *faultDisk
	path string

	mu     sync.Mutex
	cached []byte   // what the file reads as
	clean  int      // bytes below this are not dirty
	lost   [][2]int // clean, and not on the disk
}

// afterPowerLoss is what the disk holds of the file.
func (f *faultFile) afterPowerLoss() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := bytes.Clone(f.cached[:f.clean])
	for _, hole := range f.lost {
		clear(out[hole[0]:hole[1]])
	}

	return out
}

func (f *faultFile) Write(p []byte) (int, error) {
	share, fails := f.disk.decide("write", f.path)
	if fails {
		p = p[:int(float64(len(p))*share)]
	}

	n, err := f.File.Write(p)
	f.mu.Lock()
	f.cached = append(f.cached, p[:n]...)
	f.mu.Unlock()
	if err == nil && fails {
		err = errDisk
	}

	return n, err
}

func (f *faultFile) Sync() error {
	_, fails := f.disk.decide("sync", f.path)
	f.mu.Lock()
	defer f.mu.Unlock()
	if fails && len(f.cached) > f.clean {
		f.lost = append(f.lost, [2]int{f.clean, len(f.cached)})
	}
	f.clean = len(f.cached)
	if fails {
		return errDisk
	}

	return nil // no real fsync: a test kills no kernel
}

func (f *faultFile) Close() error {
	_, fails := f.disk.decide("close", f.path)
	if err := f.File.Close(); err != nil {
		return err
	}
	if fails {
		return errDisk
	}

	return nil
}

// marked are n rows that say where they belong and if they were refused.
func marked(first, n int, mark string) []types.Record {
	out := make([]types.Record, n)
	for k := range out {
		out[k] = types.Record{"i": int64(first + k), "mark": mark}
	}

	return out
}

// checkMarked wants exactly the acknowledged rows first to first+n-1.
func checkMarked(t *testing.T, when string, rows []types.Record, first, n int) {
	t.Helper()
	if len(rows) != n {
		t.Fatalf("%s: %d rows, want %d: %v", when, len(rows), n, rows)
	}
	for k, row := range rows {
		if row["i"] != int64(first+k) || row["mark"] != "acked" {
			t.Fatalf("%s: row %d is i=%v (%v), want the acknowledged row", when, first+k, row["i"], row["mark"])
		}
	}
}

func ackMarked(t *testing.T, e *Engine, first, n int) {
	t.Helper()
	res, err := e.Append(context.Background(), "ns", marked(first, n, "acked"))
	if err != nil {
		t.Fatalf("append at %d: %v", first, err)
	}
	if res.RowStart != int64(first) || res.RowEnd != int64(first+n-1) {
		t.Fatalf("append at %d was given rows %d to %d", first, res.RowStart, res.RowEnd)
	}
}

func refuseMarked(t *testing.T, e *Engine, first, n int) {
	t.Helper()
	if _, err := e.Append(context.Background(), "ns", marked(first, n, "REFUSED")); err == nil {
		t.Fatalf("the append at %d was acknowledged", first)
	}
}

// sealSwitch holds each seal of an engine while it is on.
type sealSwitch struct{ atomic.Bool }

func holdSeals(e *Engine) *sealSwitch {
	s := &sealSwitch{}
	e.sealErr = func() error {
		if s.Load() {
			return errInjected
		}
		return nil
	}
	return s
}

// kill stops the engine's goroutines and nothing else: the WAL files and the
// manifest stay as they are at that moment.
func kill(e *Engine) {
	e.stopWALSweeper()
	e.stopSealer()
	_ = e.manifest.Close()
}

// faultConfig rotates, seals and sweeps only when a test says so.
func faultConfig(dir, walSync string) Config {
	cfg := walConfig(dir)
	cfg.MaxRowsPerFile = 50_000
	cfg.WALSync = walSync
	cfg.WALSyncInterval = time.Nanosecond
	if walSync == "interval-between" { // an append between two syncs
		cfg.WALSync, cfg.WALSyncInterval = "interval", time.Hour
	}
	cfg.WriteBudgetBytes = 1 << 20
	return cfg
}

func waitNoTail(t *testing.T, e *Engine) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if v := e.loadView("ns"); v == nil || len(v.pending) == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the pending segments did not seal")
}

// TestFailedWALTakesNoPosition is the fault of old: five rows are
// acknowledged, the next append fails at each point it can fail, and the one
// after it is acknowledged. Then each way to read the rows must give the ten
// acknowledged ones.
func TestFailedWALTakesNoPosition(t *testing.T) {
	type fault struct {
		op    string
		share float64
	}
	all := []fault{{"write", 0}, {"write", 0.5}, {"write", 1}, {"sync", 0}}
	noSync := all[:3]
	modes := map[string][]fault{"always": all, "interval": all, "interval-between": noSync, "rotate": noSync, "off": noSync}
	ends := map[string]func(t *testing.T, e *Engine, cfg Config){
		"crash": func(t *testing.T, e *Engine, cfg Config) {
			kill(e)
			e = openEngine(t, cfg)
			defer e.Close()
			checkMarked(t, "after a crash and a restart", readAll(t, e, "ns", 50), 0, 10)
		},
		"stop": func(t *testing.T, e *Engine, cfg Config) {
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			e = openEngine(t, cfg)
			defer e.Close()
			checkMarked(t, "after a stop and a start", readAll(t, e, "ns", 50), 0, 10)
			ackMarked(t, e, 10, 1)
		},
		"follower across the seal": func(t *testing.T, e *Engine, _ Config) {
			defer e.Close()
			cursor := e.OpenReplicaCursor("ns", 5) // rows 0 to 4 are a block by now
			first, err := cursor.Next(2)
			if err != nil {
				t.Fatal(err)
			}
			e.rotateActive(context.Background(), "ns")
			waitNoTail(t, e)
			rest, err := cursor.Next(50)
			if err != nil {
				t.Fatal(err)
			}
			checkMarked(t, "the follower's rows", append(first, rest...), 5, 5)
			checkMarked(t, "a read after the seal", readAll(t, e, "ns", 50), 0, 10)
		},
		"wal-floor": func(t *testing.T, e *Engine, _ Config) {
			defer e.Close()
			seals := holdSeals(e)
			seals.Store(true)
			e.config.MemtableMode, e.config.InMemTailMaxBytes = "wal-floor", 1
			e.rotateActive(context.Background(), "ns")
			ackMarked(t, e, 10, 1)
			if v := e.loadView("ns"); len(v.pending) != 1 || !v.pending[0].isEvicted() {
				t.Fatal("the frozen segment is not read from its file")
			}
			checkMarked(t, "a read from the WAL file", readAll(t, e, "ns", 50), 0, 11)
			seals.Store(false)
			if _, err := e.SealTail(context.Background(), "ns", false); err != nil {
				t.Fatal(err)
			}
			checkMarked(t, "a read of the block", readAll(t, e, "ns", 50), 0, 11)
		},
	}

	for mode, faults := range modes {
		for _, f := range faults {
			for end, check := range ends {
				t.Run(fmt.Sprintf("%s/%s %v/%s", mode, f.op, f.share, end), func(t *testing.T) {
					t.Parallel() // each has its own engine; they wait for syncs
					cfg := faultConfig(t.TempDir(), mode)
					cfg.WALRetainUnacked = true // as a member of a group has it
					e := openEngine(t, cfg)
					disk := newFaultDisk()
					disk.attach(e)
					ackMarked(t, e, 0, 5)
					held := budgetHeld(e)

					disk.fail(f.op, f.share)
					refuseMarked(t, e, 5, 5)
					checkMarked(t, "after the refusal", readAll(t, e, "ns", 50), 0, 5)
					if now := budgetHeld(e); now > held {
						t.Fatalf("the refused append still holds %d bytes of the budget", now-held)
					}

					ackMarked(t, e, 5, 5)
					checkMarked(t, "after the next append", readAll(t, e, "ns", 50), 0, 10)
					waitNoTail(t, e)
					if now := budgetHeld(e); now != held {
						t.Fatalf("the budget holds %d bytes, want the %d of the five rows that are not sealed", now, held)
					}
					check(t, e, cfg)
				})
			}
		}
	}
}

// TestFailedWALBlocksAppendsUntilItsRowsAreSealed: while the seal fails too,
// each try again is refused, changes nothing and holds no budget. A crash
// then can bring back rows of the refused append, and they have positions that
// nobody else was given.
func TestFailedWALBlocksAppendsUntilItsRowsAreSealed(t *testing.T) {
	for _, crashNow := range []bool{true, false} {
		t.Run(fmt.Sprintf("crash %v", crashNow), func(t *testing.T) {
			cfg := faultConfig(t.TempDir(), "always")
			e := openEngine(t, cfg)
			disk, seals := newFaultDisk(), holdSeals(e)
			disk.attach(e)
			ackMarked(t, e, 0, 5)
			held := budgetHeld(e)
			seals.Store(true)
			disk.fail("sync", 0)
			refuseMarked(t, e, 5, 3)
			for range 20 {
				_, err := e.Append(context.Background(), "ns", marked(5, 3, "REFUSED"))
				if !errors.Is(err, errInjected) {
					t.Fatalf("append while the seal fails: %v, want the reason of the seal", err)
				}
			}
			checkMarked(t, "while the seal fails", readAll(t, e, "ns", 50), 0, 5)
			if now := budgetHeld(e); now != held {
				t.Fatalf("the budget holds %d bytes, want %d", now, held)
			}

			if !crashNow {
				seals.Store(false)
				ackMarked(t, e, 5, 5)
				checkMarked(t, "after the seal works again", readAll(t, e, "ns", 50), 0, 10)
				if err := e.Close(); err != nil {
					t.Fatal(err)
				}
				return
			}

			kill(e)
			e = openEngine(t, cfg)
			defer e.Close()
			rows := readAll(t, e, "ns", 50)
			checkMarked(t, "the acknowledged rows after a crash", rows[:5], 0, 5)
			if len(rows) != 8 || rows[5]["mark"] != "REFUSED" || rows[7]["i"] != int64(7) {
				t.Fatalf("after a crash before the seal: %v, want the append that was in flight", rows[5:])
			}
			ackMarked(t, e, 8, 2)
		})
	}
}

// TestFailedWALBehindAGoodSegment: the failed file is the second unsealed one.
// The seal of the first is not enough: the next append waits for both.
func TestFailedWALBehindAGoodSegment(t *testing.T) {
	cfg := faultConfig(t.TempDir(), "always")
	cfg.MaxRowsPerFile = 5
	e := openEngine(t, cfg)
	defer crash(e)
	disk, seals := newFaultDisk(), holdSeals(e)
	disk.attach(e)
	seals.Store(true)
	ackMarked(t, e, 0, 5) // a full segment, which waits for its seal
	ackMarked(t, e, 5, 3)
	disk.fail("sync", 0)
	refuseMarked(t, e, 8, 2)
	e.stopSealer() // from here on, only the appends seal
	if v := e.loadView("ns"); len(v.pending) != 2 || v.pending[0].failed() || !v.pending[1].failed() {
		t.Fatalf("%d pending segments, want a good one and a failed one", len(v.pending))
	}

	allowed := 1
	e.sealErr = func() error {
		if allowed--; allowed >= 0 {
			return nil
		}
		return errInjected
	}
	if _, err := e.Append(context.Background(), "ns", marked(8, 2, "REFUSED")); !errors.Is(err, errInjected) {
		t.Fatalf("append behind a failed file: %v, want the reason of its seal", err)
	}
	if v := e.loadView("ns"); len(v.pending) != 1 || !v.failed() {
		t.Fatalf("%d pending segments, want the failed one", len(v.pending))
	}

	allowed = 1
	ackMarked(t, e, 8, 4)
	if e.loadView("ns").failed() {
		t.Fatal("an append was accepted behind a failed file")
	}
	checkMarked(t, "after both seals", readAll(t, e, "ns", 50), 0, 12)
}

// TestFailedWALSealsWithNoMoreAppends: the rows acknowledged since the last
// good sync have no proven copy on the disk. They get one when the file
// fails, also when no client comes back.
func TestFailedWALSealsWithNoMoreAppends(t *testing.T) {
	e := openEngine(t, faultConfig(t.TempDir(), "interval-between"))
	defer e.Close()
	disk := newFaultDisk()
	disk.attach(e)
	ackMarked(t, e, 0, 5)
	disk.fail("write", 0)
	refuseMarked(t, e, 5, 3)

	deadline := time.Now().Add(20 * time.Second)
	for {
		blocks, err := e.SealedBlocks(context.Background(), "ns")
		if err != nil {
			t.Fatal(err)
		}
		if len(blocks) == 1 && blocks[0].RowEnd == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no block holds the acknowledged rows: %v", blocks)
		}
		time.Sleep(time.Millisecond)
	}
	checkMarked(t, "after the seal", readAll(t, e, "ns", 50), 0, 5)
}

// TestFailedWALInTheMiddleOfALargeBatch: a batch that is larger than the
// buffer of the writer reaches the disk row by row, so the write fails with
// whole refused rows in the file, before any flush.
func TestFailedWALInTheMiddleOfALargeBatch(t *testing.T) {
	cfg := faultConfig(t.TempDir(), "always")
	e := openEngine(t, cfg)
	disk := newFaultDisk()
	disk.attach(e)
	ackMarked(t, e, 0, 5)
	held := budgetHeld(e)
	large := marked(5, 6, "REFUSED")
	for _, row := range large {
		row["pad"] = strings.Repeat("x", 100_000)
	}
	disk.failAfter("write", 3, 0.5)
	if _, err := e.Append(context.Background(), "ns", large); err == nil || !strings.Contains(err.Error(), "wal append") {
		t.Fatalf("the large append: %v, want a failure in the batch", err)
	}
	if now := budgetHeld(e); now > held {
		t.Fatalf("the refused batch still holds %d bytes of the budget", now-held)
	}

	ackMarked(t, e, 5, 3)
	checkMarked(t, "after the next append", readAll(t, e, "ns", 50), 0, 8)
	kill(e)
	e = openEngine(t, cfg)
	defer e.Close()
	checkMarked(t, "after a crash", readAll(t, e, "ns", 50), 0, 8)
}

// TestCloseWithAFailedWALThatDoesNotSeal: the engine stops all the same, and
// the next start has every acknowledged row.
func TestCloseWithAFailedWALThatDoesNotSeal(t *testing.T) {
	cfg := faultConfig(t.TempDir(), "always")
	e := openEngine(t, cfg)
	disk, seals := newFaultDisk(), holdSeals(e)
	disk.attach(e)
	ackMarked(t, e, 0, 5)
	seals.Store(true)
	disk.fail("sync", 0)
	refuseMarked(t, e, 5, 3)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e = openEngine(t, cfg)
	defer e.Close()
	rows := readAll(t, e, "ns", 50)
	checkMarked(t, "the acknowledged rows", rows[:5], 0, 5)
	if len(rows) != 8 || rows[5]["mark"] != "REFUSED" {
		t.Fatalf("after the start: %v, want the append that was in flight", rows[5:])
	}
	ackMarked(t, e, 8, 2)
}

// TestFailedWALWithNoRows: the first append of a namespace, and the first one
// after a rotation, can be the one that fails. Its file holds refused rows
// only and has the name that the next file needs.
func TestFailedWALWithNoRows(t *testing.T) {
	for _, before := range []int{0, 5} {
		for _, end := range []string{"append", "sweep", "close", "crash", "seal tail"} {
			t.Run(fmt.Sprintf("%d rows before/%s", before, end), func(t *testing.T) {
				cfg := faultConfig(t.TempDir(), "always")
				e := openEngine(t, cfg)
				disk, seals := newFaultDisk(), holdSeals(e)
				disk.attach(e)
				if before > 0 {
					ackMarked(t, e, 0, before)
					seals.Store(true)
					e.rotateActive(context.Background(), "ns")
				}
				disk.fail("sync", 0)
				refuseMarked(t, e, before, 3)
				seals.Store(false)
				if held := e.loadView("ns").active.writeBudgetReserved(); held != 0 {
					t.Fatalf("the refused append still holds %d bytes", held)
				}

				path := e.walFilePath("ns", int64(before))
				switch end {
				case "append":
				case "sweep":
					e.sweepAgedSegments(context.Background())
				case "seal tail":
					if head, err := e.SealTail(context.Background(), "ns", false); err != nil || head != int64(before) {
						t.Fatalf("seal tail: head %d, %v", head, err)
					}
				case "crash":
					ackMarked(t, e, before, 2)
					kill(e)
				case "close":
					if err := e.Close(); err != nil {
						t.Fatal(err)
					}
				}
				if end == "sweep" || end == "close" {
					if res, err := wal.Replay(path); err != nil || len(res.Records) != 0 {
						t.Fatalf("the file still holds the refused rows: %+v, %v", res, err)
					}
				}

				next := before
				if end == "close" || end == "crash" {
					e = openEngine(t, cfg)
				}
				if end == "crash" {
					next += 2
				}
				defer e.Close()
				checkMarked(t, "before the next append", readAll(t, e, "ns", 50), 0, next)
				ackMarked(t, e, next, 4)
				checkMarked(t, "after it", readAll(t, e, "ns", 50), 0, next+4)
			})
		}
	}
}

// TestAnEmptyFailedFileFreesOnlyItsOwnBudget: the rows of the segments before
// it are still in memory.
func TestAnEmptyFailedFileFreesOnlyItsOwnBudget(t *testing.T) {
	e := openEngine(t, faultConfig(t.TempDir(), "always"))
	defer e.Close()
	disk, seals := newFaultDisk(), holdSeals(e)
	disk.attach(e)
	seals.Store(true)
	ackMarked(t, e, 0, 5)
	e.rotateActive(context.Background(), "ns")
	held := budgetHeld(e)
	disk.fail("sync", 0)
	refuseMarked(t, e, 5, 3)
	e.sweepAgedSegments(context.Background())
	if v := e.loadView("ns"); v.failed() || len(v.pending) != 1 {
		t.Fatal("the sweep did not replace the empty file and keep the segment before it")
	}
	if now := budgetHeld(e); now != held || held == 0 {
		t.Fatalf("the budget holds %d bytes, want the %d of the unsealed rows", now, held)
	}
	seals.Store(false)
}

// TestFailedWALFileThatCannotBeReplaced: when the old file cannot be removed,
// or the new one cannot be made, no append is accepted, and the next one tries
// again.
func TestFailedWALFileThatCannotBeReplaced(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to every directory")
	}

	cfg := faultConfig(t.TempDir(), "always")
	e := openEngine(t, cfg)
	defer e.Close()
	disk := newFaultDisk()
	disk.attach(e)
	disk.fail("write", 1)
	refuseMarked(t, e, 0, 3)

	dir := e.walDir("ns")
	step := func(what string, mode os.FileMode, gone bool, reason string) {
		t.Helper()
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		refuseMarked(t, e, 0, 3)
		if _, err := e.SealTail(context.Background(), "ns", false); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s: a seal of the tail answers %v, want the reason %q", what, err, reason)
		}
		e.rotateActive(context.Background(), "ns") // the sweep logs it and goes on
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(e.walFilePath("ns", 0)); os.IsNotExist(err) != gone {
			t.Fatalf("%s: the file is gone = %v, want %v", what, !gone, gone)
		}
	}
	step("the directory takes no change", 0o500, false, "remove ")
	step("the directory cannot be synced", 0o300, true, "sync wal dir")

	// The old file is gone, and something else has the name.
	if err := os.Mkdir(e.walFilePath("ns", 0), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.walFilePath("ns", 0), "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	refuseMarked(t, e, 0, 3)
	if err := os.RemoveAll(e.walFilePath("ns", 0)); err != nil {
		t.Fatal(err)
	}

	ackMarked(t, e, 0, 4)
	checkMarked(t, "at the end", readAll(t, e, "ns", 50), 0, 4)
}

// TestSyncNamespaceNeverClaimsAFailedFile: the durability step of a sync
// append fails. The rows are in memory and stay. The next call must not
// answer nil until they are in a block, and with no append at all the sweep
// brings them there.
func TestSyncNamespaceNeverClaimsAFailedFile(t *testing.T) {
	ctx := context.Background()
	e := openEngine(t, faultConfig(t.TempDir(), "off"))
	defer e.Close()
	disk, seals := newFaultDisk(), holdSeals(e)
	disk.attach(e)
	ackMarked(t, e, 0, 5)
	seals.Store(true)
	disk.fail("sync", 0)
	for range 3 {
		if err := e.SyncNamespace(ctx, "ns"); !errors.Is(err, errDisk) {
			t.Fatalf("sync: %v, want the failure of the disk", err)
		}
	}
	e.sweepAgedSegments(ctx)
	if err := e.SyncNamespace(ctx, "ns"); !errors.Is(err, errDisk) {
		t.Fatalf("sync after a sweep that sealed nothing: %v", err)
	}
	checkMarked(t, "while the seal fails", readAll(t, e, "ns", 50), 0, 5)

	seals.Store(false)
	e.sweepAgedSegments(ctx)
	waitNoTail(t, e)
	if mark := sealedWatermark(t, e, "ns"); mark != 5 {
		t.Fatalf("the sweep sealed up to row %d, want 5", mark)
	}
	if err := e.SyncNamespace(ctx, "ns"); err != nil {
		t.Fatalf("sync when the rows are in a block: %v", err)
	}
	ackMarked(t, e, 5, 5)
	checkMarked(t, "at the end", readAll(t, e, "ns", 50), 0, 10)
}

// TestRotationWithAFailedSync: the sync at a rotation fails. The segment is
// not kept for followers, not read from its file, and nothing is
// acknowledged after it before it is a block.
func TestRotationWithAFailedSync(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"rotate", "interval-between"} {
		t.Run(mode, func(t *testing.T) {
			cfg := faultConfig(t.TempDir(), mode)
			cfg.WALRetainUnacked = true
			cfg.MemtableMode, cfg.InMemTailMaxBytes = "wal-floor", 1
			e := openEngine(t, cfg)
			defer e.Close()
			disk, seals := newFaultDisk(), holdSeals(e)
			disk.attach(e)
			ackMarked(t, e, 0, 5)
			seals.Store(true)
			disk.fail("sync", 0)
			e.rotateActive(ctx, "ns")
			if v := e.loadView("ns"); len(v.pending) != 1 || !v.pending[0].failed() || v.active == nil {
				t.Fatalf("the view after the rotation: %+v", v)
			}
			refuseMarked(t, e, 5, 1)
			h, _ := e.nsHandleFor("ns", false)
			e.enforceFloor("ns", h)
			if e.loadView("ns").pending[0].isEvicted() {
				t.Fatal("the rows went to a file that failed")
			}

			seals.Store(false)
			ackMarked(t, e, 5, 5)
			if mark := sealedWatermark(t, e, "ns"); mark != 5 {
				t.Fatalf("an append was acknowledged with the blocks at row %d, want 5", mark)
			}
			if h.retainedFor(0) != nil {
				t.Fatal("the failed file is kept for the followers")
			}
			if _, err := e.OpenReplicaCursor("ns", 0).Next(10); !errors.Is(err, ErrBelowWatermark) {
				t.Fatalf("a follower at row 0: %v, want the bootstrap answer", err)
			}
			if _, err := os.Stat(e.walFilePath("ns", 0)); !os.IsNotExist(err) {
				t.Fatalf("the failed file is still there: %v", err)
			}
			checkMarked(t, "at the end", readAll(t, e, "ns", 50), 0, 10)
		})
	}
}

// TestCloseOfAKeptWALFails: a file whose close fails is not kept for the
// followers.
func TestCloseOfAKeptWALFails(t *testing.T) {
	cfg := faultConfig(t.TempDir(), "always")
	cfg.WALRetainUnacked = true
	e := openEngine(t, cfg)
	defer e.Close()
	disk := newFaultDisk()
	disk.attach(e)
	ackMarked(t, e, 0, 5)
	disk.fail("close", 0)
	if _, err := e.SealTail(context.Background(), "ns", false); err != nil {
		t.Fatal(err)
	}
	h, _ := e.nsHandleFor("ns", false)
	if h.retainedFor(0) != nil {
		t.Fatal("the file whose close failed is kept for the followers")
	}
	checkMarked(t, "after the seal", readAll(t, e, "ns", 50), 0, 5)

	// With no fault the next one is kept.
	ackMarked(t, e, 5, 5)
	if _, err := e.SealTail(context.Background(), "ns", false); err != nil {
		t.Fatal(err)
	}
	if h.retainedFor(5) == nil {
		t.Fatal("a good file is not kept")
	}
}

// TestReplicaApplyWithAFailedWAL: the follower's apply fails, its head stays,
// and the batch that the leader sends again is applied one time.
func TestReplicaApplyWithAFailedWAL(t *testing.T) {
	ctx := context.Background()
	cfg := faultConfig(t.TempDir(), "always")
	e := openEngine(t, cfg)
	disk := newFaultDisk()
	disk.attach(e)
	for _, first := range []int{0, 5} { // a file with no rows, a file with rows
		disk.fail("sync", 0)
		if _, err := e.AppendAt(ctx, "ns", marked(first, 5, "REFUSED"), int64(first)); !errors.Is(err, errDisk) {
			t.Fatalf("apply at %d: %v", first, err)
		}
		if head, err := e.Head(ctx, "ns"); err != nil || head != int64(first) {
			t.Fatalf("head after a failed apply: %d, %v; want %d", head, err, first)
		}
		for range 2 { // the second one is a redelivery
			if _, err := e.AppendAt(ctx, "ns", marked(first, 5, "acked"), int64(first)); err != nil {
				t.Fatalf("apply again at %d: %v", first, err)
			}
		}
	}
	checkMarked(t, "the follower", readAll(t, e, "ns", 50), 0, 10)
	kill(e)
	e = openEngine(t, cfg)
	defer e.Close()
	checkMarked(t, "the follower after a crash", readAll(t, e, "ns", 50), 0, 10)
}

// TestTruncateToForkWithAFailedWAL: a truncate works from the files, and the
// failed file holds more than the acknowledged rows.
func TestTruncateToForkWithAFailedWAL(t *testing.T) {
	ctx := context.Background()
	e := openEngine(t, faultConfig(t.TempDir(), "always"))
	defer e.Close()
	disk, seals := newFaultDisk(), holdSeals(e)
	disk.attach(e)
	ackMarked(t, e, 0, 5)
	seals.Store(true)
	disk.fail("sync", 0)
	refuseMarked(t, e, 5, 5)
	if report, err := e.TruncateToFork(ctx, "ns", 5, "at-head"); err != nil || report != nil {
		t.Fatalf("a truncate to the head: %+v, %v; want nothing to do", report, err)
	}
	if _, err := e.TruncateToFork(ctx, "ns", 3, "below"); err != nil {
		t.Fatal(err)
	}
	seals.Store(false)
	checkMarked(t, "after the truncate", readAll(t, e, "ns", 50), 0, 3)
	ackMarked(t, e, 3, 4)
	checkMarked(t, "after the next append", readAll(t, e, "ns", 50), 0, 7)
}

// TestRecoveryKeepsRowsOfAFileItCannotReopen: the rows of a file that opens
// for reads only are acknowledged rows. They must be there after the start,
// and the next append goes after them.
func TestRecoveryKeepsRowsOfAFileItCannotReopen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every file")
	}

	for _, readOnly := range [][]int{{5}, {0}, {0, 5}} {
		t.Run(fmt.Sprint(readOnly), func(t *testing.T) {
			cfg := faultConfig(t.TempDir(), "always")
			e := openEngine(t, cfg)
			holdSeals(e).Store(true)
			ackMarked(t, e, 0, 5)
			e.rotateActive(context.Background(), "ns")
			ackMarked(t, e, 5, 5)
			for _, row := range readOnly {
				if err := os.Chmod(e.walFilePath("ns", int64(row)), 0o400); err != nil {
					t.Fatal(err)
				}
			}
			kill(e)

			e = openEngine(t, cfg)
			checkMarked(t, "after the start", readAll(t, e, "ns", 50), 0, 10)
			ackMarked(t, e, 10, 5)
			kill(e)
			e = openEngine(t, cfg)
			defer e.Close()
			checkMarked(t, "after one more crash", readAll(t, e, "ns", 50), 0, 15)
		})
	}
}

// TestTruncateKeepsRowsOfAFileItCannotReopen is the same for the recovery of
// one namespace at run time.
func TestTruncateKeepsRowsOfAFileItCannotReopen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every file")
	}

	e := openEngine(t, faultConfig(t.TempDir(), "always"))
	defer e.Close()
	seals := holdSeals(e)
	seals.Store(true)
	ackMarked(t, e, 0, 5)
	e.rotateActive(context.Background(), "ns")
	ackMarked(t, e, 5, 5)
	if err := os.Chmod(e.walFilePath("ns", 0), 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := e.TruncateToFork(context.Background(), "ns", 8, ""); err != nil {
		t.Fatal(err)
	}
	checkMarked(t, "after the truncate", readAll(t, e, "ns", 50), 0, 8)
	seals.Store(false)
	ackMarked(t, e, 8, 4)
	if mark := sealedWatermark(t, e, "ns"); mark < 5 {
		t.Fatalf("an append was acknowledged with the blocks at row %d", mark)
	}
	checkMarked(t, "after the next append", readAll(t, e, "ns", 50), 0, 12)
}

// oldWALFile writes a WAL file the way v0.7.5 could leave one.
func oldWALFile(t *testing.T, e *Engine, rowStart int, batches ...[]types.Record) {
	t.Helper()
	if err := os.MkdirAll(e.walDir("ns"), 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := wal.Create(e.walFilePath("ns", int64(rowStart)), "ns", int64(rowStart), 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, batch := range batches {
		if _, err := w.Append(batch); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestRecoveryDropsRefusedRowsBelowTheNextFile: v0.7.5 could leave a file
// with refused rows at its end and open the next one at their positions. The
// next file has the acknowledged ones.
func TestRecoveryDropsRefusedRowsBelowTheNextFile(t *testing.T) {
	cfg := faultConfig(t.TempDir(), "always")
	cfg.WALRetainUnacked = true
	e := openEngine(t, cfg)
	oldWALFile(t, e, 0, marked(0, 3, "acked"), marked(3, 2, "acked"), marked(5, 4, "REFUSED"))
	oldWALFile(t, e, 5, marked(5, 3, "acked"))
	oldWALFile(t, e, 8, marked(8, 2, "acked"))
	kill(e)

	e = openEngine(t, cfg)
	checkMarked(t, "after the start", readAll(t, e, "ns", 50), 0, 10)
	waitNoTail(t, e)
	checkMarked(t, "when the older files are sealed", readAll(t, e, "ns", 50), 0, 10)
	rows, err := e.OpenReplicaCursor("ns", 0).Next(50)
	if err != nil {
		t.Fatal(err)
	}
	checkMarked(t, "a follower that reads the kept file", rows, 0, 5)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e = openEngine(t, cfg)
	defer e.Close()
	checkMarked(t, "after a stop and a start", readAll(t, e, "ns", 50), 0, 10)
}

// TestTruncateDropsRefusedRowsBelowTheNextFile is the same for the recovery
// of one namespace at run time, with a good file before the one to cut.
func TestTruncateDropsRefusedRowsBelowTheNextFile(t *testing.T) {
	e := openEngine(t, faultConfig(t.TempDir(), "always"))
	defer e.Close()
	oldWALFile(t, e, 0, marked(0, 2, "acked"))
	oldWALFile(t, e, 2, marked(2, 3, "acked"), marked(5, 1, "REFUSED"))
	oldWALFile(t, e, 5, marked(5, 3, "acked"))
	lock := e.getNamespaceLock("ns")
	lock.Lock()
	err := e.recoverNamespace(context.Background(), "ns")
	lock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	checkMarked(t, "after the recovery", readAll(t, e, "ns", 50), 0, 8)
	for _, seg := range e.loadView("ns").allSegments() {
		if rows, first, n, err := seg.snapshotRecords(); err != nil || len(rows) != n {
			t.Fatalf("the seal of the segment at %d would write %d rows and claim %d (%v)", first, len(rows), n, err)
		}
	}
}

// TestSealRefusesAShortWALFile: a segment that lives in its file only, and
// the file answers fewer rows than it took. A seal must not make a block that
// claims the missing ones and then remove the file.
func TestSealRefusesAShortWALFile(t *testing.T) {
	cfg := faultConfig(t.TempDir(), "always")
	cfg.MemtableMode, cfg.InMemTailMaxBytes = "wal-floor", 1
	e := openEngine(t, cfg)
	defer e.Close()
	seals := holdSeals(e)
	seals.Store(true)
	ackMarked(t, e, 0, 5)
	e.rotateActive(context.Background(), "ns")
	ackMarked(t, e, 5, 1)
	head := e.loadView("ns").pending[0]
	if !head.isEvicted() {
		t.Fatal("the segment is not in its file only")
	}

	info, err := os.Stat(head.path())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(head.path(), info.Size()-3); err != nil {
		t.Fatal(err)
	}
	seals.Store(false)
	if _, err := e.SealTail(context.Background(), "ns", false); err == nil || !strings.Contains(err.Error(), "4 rows of 5") {
		t.Fatalf("seal: %v, want a refusal", err)
	}
	if mark := sealedWatermark(t, e, "ns"); mark != 0 {
		t.Fatalf("a block up to row %d was made", mark)
	}
	if _, err := os.Stat(head.path()); err != nil {
		t.Fatalf("the file with the last copy is gone: %v", err)
	}
}

// TestAFailedFileIsReportedOnce: one ERROR line for a file, with what an
// operator needs, however many appends it refuses, and one line when its rows
// are safe.
func TestAFailedFileIsReportedOnce(t *testing.T) {
	var mu sync.Mutex
	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return out.Write(p)
	}), nil))
	cfg := faultConfig(t.TempDir(), "off")
	e, err := NewEngine(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	disk, seals := newFaultDisk(), holdSeals(e)
	disk.attach(e)
	ackMarked(t, e, 0, 5)
	seals.Store(true)
	disk.fail("sync", 0)
	if err := e.SyncNamespace(context.Background(), "ns"); !errors.Is(err, errDisk) {
		t.Fatalf("the sync answers %v", err)
	}
	mu.Lock()
	first := out.String()
	mu.Unlock()
	if !strings.Contains(first, "a wal file failed and takes no more rows") {
		t.Fatalf("the failed sync is not in the log:\n%s", first)
	}
	for range 3 {
		refuseMarked(t, e, 5, 1)
		_ = e.SyncNamespace(context.Background(), "ns")
	}
	seals.Store(false)
	ackMarked(t, e, 5, 1)

	// An error that is no failure of the file is not a report of one.
	e.reportFailedWAL("ns", e.loadView("ns").active, errSegmentRetired)

	mu.Lock()
	defer mu.Unlock()
	text := out.String()
	if n := strings.Count(text, "a wal file failed and takes no more rows"); n != 1 {
		t.Fatalf("%d reports, want 1:\n%s", n, text)
	}
	for _, want := range []string{"level=ERROR", "namespace=ns", "row_start=0", "rows=5", errDisk.Error(), e.walFilePath("ns", 0), "sealed the rows of a failed wal file"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the log does not say %q:\n%s", want, text)
		}
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// TestReadersOfAFailedSegment: a query and an index see the acknowledged rows
// and never the refused ones, before and after the seal.
func TestReadersOfAFailedSegment(t *testing.T) {
	ctx := context.Background()
	e := newIndexedEngine(t, t.TempDir())
	disk, seals := newFaultDisk(), holdSeals(e)
	disk.attach(e)
	if err := e.SetIndexes(ctx, "ns", byName); err != nil {
		t.Fatal(err)
	}
	appendRows(t, e, "ns", types.Record{"name": "kept"}, types.Record{"name": "kept"})
	seals.Store(true)
	disk.fail("sync", 0)
	if _, err := e.Append(ctx, "ns", []types.Record{{"name": "refused"}}); err == nil {
		t.Fatal("acknowledged")
	}

	check := func(when string, kept []int64) {
		t.Helper()
		expect(t, when+": kept", lookupName(t, e, "ns", "kept"), kept...)
		expect(t, when+": refused", lookupName(t, e, "ns", "refused"))
		var rows int
		paths, cleanup, err := e.MaterializeLocal(ctx, "ns")
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			records, err := e.reader.ReadBlock(data, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			rows += len(records)
		}
		if rows != len(kept) {
			t.Fatalf("%s: a query sees %d rows, want %d", when, rows, len(kept))
		}
	}
	check("while the seal fails", []int64{0, 1})
	seals.Store(false)
	appendRows(t, e, "ns", types.Record{"name": "kept"})
	check("after the next append", []int64{0, 1, 2})
}
