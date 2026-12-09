package wal

import (
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// All Go numeric/scalar types normalize to the canonical types the parquet writer
// expects (int* / uint* → int64, float32/64 → float64), so a recovered + sealed
// record infers the same column schema as a direct WriteBlock.
func TestEncodeValueTypeNormalization(t *testing.T) {
	rec := types.Record{
		"i":    int(1),
		"i8":   int8(2),
		"i16":  int16(3),
		"i32":  int32(4),
		"i64":  int64(5),
		"u":    uint(6),
		"u8":   uint8(7),
		"u16":  uint16(8),
		"u32":  uint32(9),
		"u64":  uint64(10),
		"f32":  float32(1.5),
		"f64":  float64(2.5),
		"b":    true,
		"s":    "x",
		"null": nil,
	}
	got, err := DecodeRecord(EncodeRecord(rec))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, k := range []string{"i", "i8", "i16", "i32", "i64", "u", "u8", "u16", "u32", "u64"} {
		if _, ok := got[k].(int64); !ok {
			t.Fatalf("%s should normalize to int64, got %T", k, got[k])
		}
	}
	if _, ok := got["f32"].(float64); !ok {
		t.Fatalf("f32 should normalize to float64, got %T", got["f32"])
	}
	if v, ok := got["f64"].(float64); !ok || v != 2.5 {
		t.Fatalf("f64 wrong: %T %v", got["f64"], got["f64"])
	}
	if v, ok := got["b"].(bool); !ok || !v {
		t.Fatalf("b wrong: %T %v", got["b"], got["b"])
	}
	if got["null"] != nil {
		t.Fatalf("null should stay nil, got %v", got["null"])
	}
}

// An unsupported value type falls back to its fmt string (mirrors the parquet
// writer's string fallback so the sealed column type is identical).
func TestEncodeUnsupportedTypeStringifies(t *testing.T) {
	// Structured values persist as JSON — parseable, round-trippable
	// (fmt.Sprint's "map[k:v]" Go syntax was an irreversible mangle).
	type custom struct{ A int }
	got, err := DecodeRecord(EncodeRecord(types.Record{
		"c": custom{A: 7},
		"m": map[string]any{"device": "ios"},
		"l": []string{"a", "b"},
	}))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	for key, want := range map[string]string{"c": `{"A":7}`, "m": `{"device":"ios"}`, "l": `["a","b"]`} {
		s, ok := got[key].(string)
		if !ok {
			t.Fatalf("%s should persist as a JSON string, got %T", key, got[key])
		}

		if s != want {
			t.Fatalf("%s = %q, want %q", key, s, want)
		}
	}
}

// Accessors and the non-fsync Flush path.
func TestWriterAccessorsAndFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if w.Path() != path {
		t.Fatalf("Path() = %q want %q", w.Path(), path)
	}
	if h := w.Header(); h.Namespace != "ns" || h.RowStart != 0 {
		t.Fatalf("Header() = %+v", h)
	}
	n, err := w.Append(makeRec(0, 3))
	if err != nil || n <= 0 {
		t.Fatalf("append: n=%d err=%v", n, err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if w.Bytes() != n {
		t.Fatalf("Bytes() = %d want %d", w.Bytes(), n)
	}
}

func TestCreateRejectsExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if _, err := Create(path, "ns", 0, 0); err == nil {
		t.Fatal("Create must fail on an existing file (no silent append to a stale WAL)")
	}
}

func TestReadHeaderRejectsBadMagic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.wal")
	if err := os.WriteFile(path, []byte("NOTASTFSWAL........."), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Replay(path); err == nil {
		t.Fatal("Replay must reject a file with a bad magic")
	}
}

func TestOpenForAppendMissingFile(t *testing.T) {
	if _, _, err := OpenForAppend(filepath.Join(t.TempDir(), "nope.wal"), 0); err == nil {
		t.Fatal("OpenForAppend must fail on a missing file")
	}
}

// makeRec builds n simple records for codec/writer tests.
func makeRec(start, n int) []types.Record {
	out := make([]types.Record, n)
	for j := 0; j < n; j++ {
		out[j] = types.Record{"i": int64(start + j)}
	}
	return out
}

// A frame whose payload passes CRC but won't decode (e.g. a corrupt field count)
// is treated as a torn/corrupt tail: Replay stops there with Truncated set.
func TestReplayStopsOnUndecodablePayload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Close() // header only

	// Append a raw frame [len|crc|payload] whose payload has a valid CRC but an
	// absurd field count, so DecodeRecord fails.
	payload := []byte{0xFF, 0xFF, 0xFF, 0x7F} // fieldCount ~2^31
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	var frame [8]byte
	binaryLE32(frame[0:], uint32(len(payload)))
	binaryLE32(frame[4:], crc32cChecksum(payload))
	f.Write(frame[:])
	f.Write(payload)
	f.Close()

	res, err := Replay(path)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(res.Records) != 0 {
		t.Fatalf("undecodable frame should yield 0 records, got %d", len(res.Records))
	}
	if !res.Truncated {
		t.Fatal("undecodable frame should mark Truncated")
	}
}

func binaryLE32(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}
func crc32cChecksum(p []byte) uint32 { return crc32Checksum(p) }

func crc32Checksum(p []byte) uint32 { return crc32.Checksum(p, crcTable) }

// A frame claiming a payload larger than maxRecord is rejected as a torn/corrupt
// tail (guards against a corrupt length driving a huge allocation).
func TestReplayRejectsOversizeFrame(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.wal")
	w, err := Create(path, "ns", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(makeRec(0, 1)); err != nil { // one good record first
		t.Fatal(err)
	}
	w.Sync()
	w.Close()

	// Append a frame header with plen > maxRecord.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	var frame [8]byte
	binaryLE32(frame[0:], 0xFFFFFFFF) // plen way over maxRecord
	binaryLE32(frame[4:], 0)
	f.Write(frame[:])
	f.Close()

	res, err := Replay(path)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(res.Records) != 1 {
		t.Fatalf("should recover the 1 good record before the oversize frame, got %d", len(res.Records))
	}
	if !res.Truncated {
		t.Fatal("oversize frame should mark Truncated")
	}
}
