package wal

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReaderReadAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(makeRec(0, 20)); err != nil { // rows 0..19
		t.Fatal(err)
	}
	w.Sync()
	w.Close()

	r, err := OpenReader(path, 4) // stride 4 → checkpoints at records 0,4,8,12,16
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Count() != 20 {
		t.Fatalf("count %d != 20", r.Count())
	}
	if r.Header().Namespace != "ns" {
		t.Fatalf("header ns = %q", r.Header().Namespace)
	}

	cases := []struct{ from, n, wantStart, wantN int64 }{
		{0, 5, 0, 5},    // first checkpoint
		{7, 6, 7, 6},    // mid, skips within a checkpoint and spans the next
		{16, 10, 16, 4}, // last checkpoint, clipped at count
		{19, 5, 19, 1},  // last row
		{0, 20, 0, 20},  // whole segment
		{20, 5, 0, 0},   // past end → empty
		{-1, 5, 0, 0},   // negative → empty
	}
	for _, c := range cases {
		recs, err := r.ReadAt(c.from, c.n)
		if err != nil {
			t.Fatalf("ReadAt(%d,%d): %v", c.from, c.n, err)
		}
		if int64(len(recs)) != c.wantN {
			t.Fatalf("ReadAt(%d,%d): got %d records, want %d", c.from, c.n, len(recs), c.wantN)
		}
		for k, rec := range recs {
			want := c.wantStart + int64(k)
			got, ok := rec["i"].(int64)
			if !ok || got != want {
				t.Fatalf("ReadAt(%d,%d) rec %d: i=%v want %d", c.from, c.n, k, rec["i"], want)
			}
		}
	}
}

// OpenReader counts only intact records, skipping a torn tail.
func TestReaderTornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.wal")
	w, _ := Create(path, "ns", 0, 0)
	w.Append(makeRec(0, 10))
	w.Sync()
	w.Close()
	// Append a partial frame header (never a full record).
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	f.Write([]byte{0xAA, 0xBB, 0xCC})
	f.Close()

	r, err := OpenReader(path, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Count() != 10 {
		t.Fatalf("torn tail: count %d != 10", r.Count())
	}
	recs, _ := r.ReadAt(0, 10)
	if len(recs) != 10 {
		t.Fatalf("want 10 records, got %d", len(recs))
	}
}

// A default stride (0 → defaultIndexStride) works for a single record.
func TestReaderDefaultStride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.wal")
	w, _ := Create(path, "ns", 5, 0)
	w.Append(makeRec(5, 1))
	w.Sync()
	w.Close()
	r, err := OpenReader(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Count() != 1 {
		t.Fatalf("count %d != 1", r.Count())
	}
	recs, _ := r.ReadAt(0, 1)
	if len(recs) != 1 || recs[0]["i"].(int64) != 5 {
		t.Fatalf("unexpected record %+v", recs)
	}
}

// ReadAt verifies CRC per record (OpenReader trusts only length framing): a payload
// corrupted after writing is detected at read time.
func TestReaderReadAtBadCRC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crc.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Append(makeRec(0, 3))
	w.Sync()
	w.Close()

	// Flip a byte in the first record's payload (frame is 8 bytes after the header).
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	off := HeaderSize("ns") + 8
	var b [1]byte
	f.ReadAt(b[:], off)
	b[0] ^= 0xFF
	f.WriteAt(b[:], off)
	f.Close()

	r, err := OpenReader(path, 1024) // length framing intact → counts 3
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Count() != 3 {
		t.Fatalf("count %d != 3", r.Count())
	}
	if _, err := r.ReadAt(0, 3); err == nil {
		t.Fatal("ReadAt should fail on a CRC mismatch")
	}
}
