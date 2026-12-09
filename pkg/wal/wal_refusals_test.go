package wal

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpenForAppend_RefusesAForeignFileUntouched: recovery reopens a WAL
// and truncates its torn tail. A file that is not a WAL (wrong magic, a
// newer version, a header cut short) is refused BEFORE the truncate, so a
// mis-pointed recovery never shortens a file it does not own.
func TestOpenForAppend_RefusesAForeignFileUntouched(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.wal")
	w, err := Create(good, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	header, _ := os.ReadFile(good)

	newer := append([]byte(nil), header...)
	binary.LittleEndian.PutUint32(newer[magicLen:], formatVer+1)

	for name, content := range map[string][]byte{
		"not a wal":      bytes.Repeat([]byte("parquet!"), 16),
		"newer version":  append(newer, bytes.Repeat([]byte{0xAB}, 64)...),
		"header cut off": header[:headerFixed-3],
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}

		if w, _, err := OpenForAppend(path, HeaderSize("ns")); err == nil {
			w.Close()
			t.Fatalf("%s: opened for append", name)
		}

		after, _ := os.ReadFile(path)
		if !bytes.Equal(after, content) {
			t.Fatalf("%s: refused, but the file changed (%d bytes -> %d)", name, len(content), len(after))
		}

		if _, err := OpenReader(path, 4); err == nil {
			t.Fatalf("%s: opened for reading", name)
		}
	}

	if _, err := OpenReader(filepath.Join(dir, "missing.wal"), 4); err == nil {
		t.Fatal("OpenReader opened a missing file")
	}
}

// TestWriter_ClosedRefusesToAck: after Close, Sync must fail. A writer
// that answered nil would let the engine ack records that never reached
// the file.
func TestWriter_ClosedRefusesToAck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := w.Append(makeRec(0, 3)); err != nil {
		t.Fatal(err)
	}

	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Enough bytes to overflow the buffer, so the write itself reaches the
	// closed file.
	big := makeRec(0, 1)
	big[0]["blob"] = strings.Repeat("x", 8<<10)
	_, appendErr := w.Append(big)
	syncErr := w.Sync()
	if appendErr == nil && syncErr == nil {
		t.Fatal("a closed writer acknowledged an append")
	}

	if err := w.Flush(); err == nil {
		t.Fatal("a closed writer flushed")
	}

	if err := w.Close(); err == nil {
		t.Fatal("a second Close succeeded")
	}

	// The synced prefix is intact.
	res, err := Replay(path)
	if err != nil || len(res.Records) != 3 {
		t.Fatalf("replay after close: %d records, %v", len(res.Records), err)
	}
}

// TestReader_ReadAtRefusesCorruptFrames: OpenReader counts frames by their
// lengths only, so a frame whose payload is damaged after the count (bad
// CRC) or whose CRC-valid payload does not decode is caught by ReadAt and
// answered as an error with the rows before it, never as data.
func TestReader_ReadAtRefusesCorruptFrames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := w.Append(makeRec(0, 2)); err != nil {
		t.Fatal(err)
	}

	w.Sync()
	w.Close()

	// A third frame: CRC-valid, undecodable (an absurd field count).
	payload := []byte{0xFF, 0xFF, 0xFF, 0x7F}
	var frame [8]byte
	binary.LittleEndian.PutUint32(frame[0:], uint32(len(payload)))
	binary.LittleEndian.PutUint32(frame[4:], crc32Checksum(payload))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(frame[:])
	f.Write(payload)
	f.Close()

	r, err := OpenReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if r.Count() != 3 {
		t.Fatalf("count %d, want 3 frames", r.Count())
	}

	recs, err := r.ReadAt(0, 3)
	if err == nil || !strings.Contains(err.Error(), "decode at local row 2") || len(recs) != 2 {
		t.Fatalf("undecodable frame: %d rows, %v", len(recs), err)
	}

	// Flip a payload byte of row 1: its CRC no longer matches.
	data, _ := os.ReadFile(path)
	off := HeaderSize("ns")
	first := int64(binary.LittleEndian.Uint32(data[off:]))
	data[off+8+first+8] ^= 0xFF
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	r2, err := OpenReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()

	recs, err = r2.ReadAt(0, 2)
	if err == nil || !strings.Contains(err.Error(), "bad crc at local row 1") || len(recs) != 1 {
		t.Fatalf("bad crc: %d rows, %v", len(recs), err)
	}
}
