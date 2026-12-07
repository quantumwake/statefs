package wal

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

func recs(n int) []types.Record {
	out := make([]types.Record, n)
	for i := range out {
		out[i] = types.Record{"i": int64(i), "s": "row"}
	}
	return out
}

func TestWriteReplayRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	w, err := Create(path, "ns1", 100, 123)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := w.Append(recs(3)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := w.Sync(); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	res, err := Replay(path)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if res.Truncated {
		t.Fatal("clean wal reported truncated")
	}
	if res.Header.Namespace != "ns1" || res.Header.RowStart != 100 {
		t.Fatalf("bad header: %+v", res.Header)
	}
	if len(res.Records) != 3 {
		t.Fatalf("want 3 records, got %d", len(res.Records))
	}
	if res.Records[2]["i"] != int64(2) {
		t.Fatalf("bad record content: %#v", res.Records[2])
	}
	// ValidBytes should equal the on-disk file size for a clean WAL.
	fi, _ := os.Stat(path)
	if res.ValidBytes != fi.Size() {
		t.Fatalf("validBytes %d != file size %d", res.ValidBytes, fi.Size())
	}
}

// A torn record tail (crash mid-write, never fsync-acked) is dropped on replay,
// not treated as a hard error, and ValidBytes points just past the last good record.
func TestReplayTornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	w, _ := Create(path, "ns", 0, 0)
	w.Append(recs(2))
	w.Sync()
	w.Close()

	good, _ := Replay(path)
	if good.Truncated || len(good.Records) != 2 {
		t.Fatalf("setup replay wrong: trunc=%v n=%d", good.Truncated, len(good.Records))
	}

	// Simulate a torn write: append a partial frame past the good prefix.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	var frame [8]byte
	binary.LittleEndian.PutUint32(frame[0:], 9999) // claims a big payload that isn't there
	binary.LittleEndian.PutUint32(frame[4:], 0xDEADBEEF)
	f.Write(frame[:])
	f.Write([]byte{1, 2, 3}) // truncated payload
	f.Close()

	res, err := Replay(path)
	if err != nil {
		t.Fatalf("replay torn: %v", err)
	}
	if !res.Truncated {
		t.Fatal("expected Truncated=true")
	}
	if len(res.Records) != 2 {
		t.Fatalf("torn tail should drop to 2 good records, got %d", len(res.Records))
	}
	if res.ValidBytes != good.ValidBytes {
		t.Fatalf("validBytes shifted: %d != %d", res.ValidBytes, good.ValidBytes)
	}
}

// A flipped byte in a record payload fails CRC and stops replay at that record.
func TestReplayBadCRC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	w, _ := Create(path, "ns", 0, 0)
	w.Append(recs(3))
	w.Sync()
	w.Close()

	// Corrupt the very last byte of the file (inside the 3rd record's payload).
	f, _ := os.OpenFile(path, os.O_RDWR, 0o644)
	fi, _ := f.Stat()
	f.WriteAt([]byte{0xFF}, fi.Size()-1)
	f.Close()

	res, err := Replay(path)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !res.Truncated {
		t.Fatal("expected corruption to set Truncated")
	}
	if len(res.Records) != 2 {
		t.Fatalf("bad CRC should stop at 2 good records, got %d", len(res.Records))
	}
}

// After a torn tail, OpenForAppend truncates the garbage and lets new records be
// appended cleanly; a subsequent replay sees old-good + new records.
func TestOpenForAppendAfterTear(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	w, _ := Create(path, "ns", 0, 0)
	w.Append(recs(2))
	w.Sync()
	w.Close()
	res, _ := Replay(path)

	// Append junk to simulate a torn write past the good prefix.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	f.Write([]byte{0, 0, 0, 0, 9, 9})
	f.Close()

	w2, hdr, err := OpenForAppend(path, res.ValidBytes)
	if err != nil {
		t.Fatalf("open for append: %v", err)
	}
	if hdr.Namespace != "ns" {
		t.Fatalf("bad header on reopen: %+v", hdr)
	}
	if _, err := w2.Append([]types.Record{{"i": int64(99), "s": "new"}}); err != nil {
		t.Fatalf("append after reopen: %v", err)
	}
	w2.Sync()
	w2.Close()

	final, _ := Replay(path)
	if final.Truncated {
		t.Fatal("reopened wal should be clean")
	}
	if len(final.Records) != 3 {
		t.Fatalf("want 3 records (2 old + 1 new), got %d", len(final.Records))
	}
	if final.Records[2]["i"] != int64(99) {
		t.Fatalf("new record missing: %#v", final.Records[2])
	}
}

func TestBytesTracksPayload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.wal")
	w, _ := Create(path, "ns", 0, 0)
	n, _ := w.Append(recs(5))
	if w.Bytes() != n {
		t.Fatalf("Bytes()=%d want %d", w.Bytes(), n)
	}
	w.Close()
}
