package wal

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

var errDisk = errors.New("injected: the disk fails")

// badFile fails the operation named by fail, one time or for ever.
type badFile struct {
	File
	fail   string
	once   bool
	writes int
	syncs  int
	closed bool
}

func (b *badFile) hit(op string) bool {
	if b.fail != op {
		return false
	}
	if b.once {
		b.fail = ""
	}

	return true
}

func (b *badFile) Write(p []byte) (int, error) {
	b.writes++
	if b.hit("write") {
		n, _ := b.File.Write(p[:len(p)/2]) // a full disk takes a part
		return n, errDisk
	}

	return b.File.Write(p)
}

func (b *badFile) Sync() error {
	b.syncs++
	if b.hit("sync") {
		return errDisk
	}

	return b.File.Sync()
}

func (b *badFile) Close() error {
	b.closed = true
	if b.hit("close") {
		_ = b.File.Close()
		return errDisk
	}

	return b.File.Close()
}

func rowsOf(marks ...string) []types.Record {
	out := make([]types.Record, len(marks))
	for i, mark := range marks {
		out[i] = types.Record{"m": mark}
	}

	return out
}

func newWriterOn(t *testing.T, bad *badFile) *Writer {
	t.Helper()
	w, err := Create(filepath.Join(t.TempDir(), "0.wal"), "ns", 0, 1)
	if err != nil {
		t.Fatal(err)
	}

	w.WrapFile(func(f File) File { bad.File = f; return bad })
	return w
}

// TestWriterStopsAfterAFailure: after one failed write or sync the file takes
// nothing more, also when the disk works again, and a sync never answers nil.
func TestWriterStopsAfterAFailure(t *testing.T) {
	for _, op := range []string{"write", "sync"} {
		t.Run(op, func(t *testing.T) {
			bad := &badFile{}
			w := newWriterOn(t, bad)
			if _, err := w.Append(rowsOf("a", "b")); err != nil {
				t.Fatal(err)
			}
			if err := w.Sync(); err != nil {
				t.Fatal(err)
			}

			bad.fail, bad.once = op, true
			if _, err := w.Append(rowsOf("refused")); err != nil {
				t.Fatal(err) // still in the buffer
			}
			err := w.Sync()
			if !errors.Is(err, errDisk) || errors.Is(err, ErrFailed) {
				t.Fatalf("the failing sync answers %v, want the disk's own error", err)
			}

			before, _ := os.ReadFile(w.Path())
			writes, syncs := bad.writes, bad.syncs
			if n, err := w.Append(rowsOf("late")); n != 0 || !errors.Is(err, ErrFailed) || !errors.Is(err, errDisk) {
				t.Fatalf("append after the failure: %d, %v; want ErrFailed with its cause", n, err)
			}
			if err := w.Flush(); !errors.Is(err, ErrFailed) {
				t.Fatalf("flush after the failure: %v", err)
			}
			if err := w.Sync(); !errors.Is(err, ErrFailed) {
				t.Fatalf("sync after the failure: %v", err)
			}
			if err := w.Close(); err != nil || !bad.closed {
				t.Fatalf("close: %v, closed=%v", err, bad.closed)
			}
			if bad.writes != writes || bad.syncs != syncs {
				t.Fatalf("the file was used after its failure: %d writes, %d syncs more", bad.writes-writes, bad.syncs-syncs)
			}
			after, _ := os.ReadFile(w.Path())
			if !bytes.Equal(before, after) {
				t.Fatal("the file changed after its failure")
			}
		})
	}
}

// TestWriterFailsInTheMiddleOfABatch: a batch larger than the buffer reaches
// the file in parts, inside Append.
func TestWriterFailsInTheMiddleOfABatch(t *testing.T) {
	bad := &badFile{fail: "write", once: true}
	w := newWriterOn(t, bad)
	if _, err := w.Append(rowsOf(strings.Repeat("x", 3000), strings.Repeat("y", 9000), "z")); !errors.Is(err, errDisk) {
		t.Fatalf("append: %v", err)
	}
	if err := w.Sync(); !errors.Is(err, ErrFailed) {
		t.Fatalf("sync after half a batch: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestWriterFrameWriteFails: the 8 bytes before a payload can be the write
// that fails.
func TestWriterFrameWriteFails(t *testing.T) {
	bad := &badFile{}
	w := newWriterOn(t, bad)
	fill := make([]types.Record, 0, 600)
	for range 600 {
		fill = append(fill, types.Record{})
	}
	bad.fail = "write"
	if _, err := w.Append(fill); !errors.Is(err, errDisk) || !strings.Contains(err.Error(), "frame") {
		t.Fatalf("append: %v, want the failure of a frame", err)
	}
	if _, err := w.Append(rowsOf("late")); !errors.Is(err, ErrFailed) {
		t.Fatalf("append after it: %v", err)
	}
}

// TestCloseAnswersItsOwnFailure: the last flush and the close can fail too.
func TestCloseAnswersItsOwnFailure(t *testing.T) {
	for _, op := range []string{"write", "close"} {
		w := newWriterOn(t, &badFile{fail: op})
		if _, err := w.Append(rowsOf("a")); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); !errors.Is(err, errDisk) {
			t.Fatalf("close with a failing %s: %v", op, err)
		}
	}
}

// TestNewFailedWriter: it answers for its file and does nothing.
func TestNewFailedWriter(t *testing.T) {
	w := NewFailedWriter("/x/5.wal", Header{Namespace: "ns", RowStart: 5}, errDisk)
	if w.Path() != "/x/5.wal" || w.Header().RowStart != 5 {
		t.Fatalf("path %q, header %+v", w.Path(), w.Header())
	}
	if _, err := w.Append(rowsOf("a")); !errors.Is(err, ErrFailed) || !errors.Is(err, errDisk) {
		t.Fatalf("append: %v", err)
	}
	if err := w.Sync(); !errors.Is(err, ErrFailed) {
		t.Fatalf("sync: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// lossyFile is a file on a disk that lost some pages: their fsync failed, the
// process that knew it is gone, and the kernel calls them clean. The bytes
// read correctly from memory. onDisk is what a power loss leaves.
type lossyFile struct {
	*os.File
	onDisk, dirty []byte // dirty: 1 for each byte that the next sync writes
	fail          string
	order         []string
}

func (l *lossyFile) step(op string) error {
	l.order = append(l.order, op)
	if l.fail == op {
		return errDisk
	}

	return nil
}

func (l *lossyFile) Truncate(n int64) error {
	if err := l.step("truncate"); err != nil {
		return err
	}

	l.onDisk, l.dirty = l.onDisk[:n], l.dirty[:n]
	return l.File.Truncate(n)
}

func (l *lossyFile) WriteAt(p []byte, off int64) (int, error) {
	if err := l.step("write"); err != nil {
		return 0, err
	}

	for i := range p {
		l.dirty[off+int64(i)] = 1
	}
	return l.File.WriteAt(p, off)
}

func (l *lossyFile) ReadAt(p []byte, off int64) (int, error) {
	if l.fail == "read" {
		return 0, errDisk
	}
	if l.fail == "short" {
		return 0, io.EOF
	}

	return l.File.ReadAt(p, off)
}

func (l *lossyFile) Seek(off int64, whence int) (int64, error) {
	if err := l.step("seek"); err != nil {
		return 0, err
	}

	return l.File.Seek(off, whence)
}

func (l *lossyFile) Sync() error {
	if err := l.step("sync"); err != nil {
		return err
	}

	cached, err := os.ReadFile(l.Name())
	if err != nil {
		return err
	}
	for i := range l.dirty {
		if l.dirty[i] == 1 {
			l.onDisk[i], l.dirty[i] = cached[i], 0
		}
	}
	return nil
}

func openLossy(t *testing.T, fail string) (*lossyFile, string, int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "0.wal")
	w, err := Create(path, "ns", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(rowsOf(strings.Repeat("a", 50_000), "b", "c")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	res, err := Replay(path)
	if err != nil {
		t.Fatal(err)
	}

	lossy := &lossyFile{fail: fail}
	real := openAgain
	t.Cleanup(func() { openAgain = real })
	openAgain = func(path string) (reopened, error) {
		f, err := os.OpenFile(path, os.O_RDWR, 0o644)
		if err != nil {
			return nil, err
		}
		lossy.File = f
		lossy.onDisk = make([]byte, res.ValidBytes) // nothing but the header is on the disk
		lossy.dirty = make([]byte, res.ValidBytes)
		cached, err := os.ReadFile(path)
		copy(lossy.onDisk, cached[:HeaderSize("ns")])
		return lossy, err
	}
	return lossy, path, res.ValidBytes
}

// TestOpenForAppendPutsTheOldBytesOnTheDisk: the sync of a reopened file
// proves the old rows too, although the kernel holds their pages as clean.
func TestOpenForAppendPutsTheOldBytesOnTheDisk(t *testing.T) {
	lossy, path, valid := openLossy(t, "")
	w, hdr, err := OpenForAppend(path, valid)
	if err != nil || hdr.Namespace != "ns" {
		t.Fatalf("open: %+v, %v", hdr, err)
	}

	cached, _ := os.ReadFile(path)
	if !bytes.Equal(lossy.onDisk, cached) {
		t.Fatal("after the reopen the disk does not hold what the file reads as")
	}
	if _, err := w.Append(rowsOf("d")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	res, err := Replay(path)
	if err != nil || len(res.Records) != 4 || res.Truncated || res.Records[3]["m"] != "d" {
		t.Fatalf("replay after the reopen: %+v, %v", res, err)
	}
}

// TestOpenForAppendFails: each step that fails is an error, and the rows that
// a replay finds stay the same.
func TestOpenForAppendFails(t *testing.T) {
	for _, op := range []string{"truncate", "read", "short", "write", "seek", "sync"} {
		t.Run(op, func(t *testing.T) {
			lossy, path, valid := openLossy(t, op)
			if w, _, err := OpenForAppend(path, valid); err == nil || w != nil {
				t.Fatalf("open with a failing %s: %v", op, err)
			}
			if err := lossy.File.Close(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("the file was left open: %v", err)
			}

			res, err := Replay(path)
			if err != nil || len(res.Records) != 3 || res.Truncated {
				t.Fatalf("replay: %+v, %v", res, err)
			}
		})
	}

	if _, _, err := OpenForAppend(filepath.Join(t.TempDir(), "missing"), 10); !os.IsNotExist(errors.Unwrap(err)) {
		t.Fatalf("open of a missing file: %v", err)
	}
}

// TestWriterRefusesAnOversizeRecordForGood: the records before it in the
// batch are in the buffer, and the next flush would write them.
func TestWriterRefusesAnOversizeRecordForGood(t *testing.T) {
	if testing.Short() {
		t.Skip("encodes a record of 256 MiB")
	}

	w := newWriterOn(t, &badFile{})
	batch := append(rowsOf("refused"), types.Record{"m": strings.Repeat("x", maxRecord)})
	if _, err := w.Append(batch); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("append: %v", err)
	}
	if err := w.Sync(); !errors.Is(err, ErrFailed) {
		t.Fatalf("sync after it: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if res, err := Replay(w.Path()); err != nil || len(res.Records) != 0 {
		t.Fatalf("the file holds rows of the refused batch: %+v, %v", res, err)
	}
}
