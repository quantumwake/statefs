package wal

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"

	"github.com/quantumwake/statefs/pkg/types"
)

// payload tags for a single value. A typed TLV (not JSON) is used deliberately:
// statefs infers a column's parquet type from the first non-nil Go value of that
// column (see pkg/parquet writer inferType — int64 vs float64). JSON collapses
// both to "number", so a WAL→Parquet seal after a crash would drift the schema
// away from what a direct WriteBlock(records) would have produced. Encoding the
// Go type explicitly guarantees a recovered memtable seals to the same schema.
type tag byte

const (
	tagNull    tag = 0
	tagString  tag = 1
	tagInt64   tag = 2
	tagFloat64 tag = 3
	tagBool    tag = 4
	// tagVector carries a []float32 as a u32 count followed by the raw
	// little-endian floats: a memcpy on both sides, never a parse, so a
	// vector that entered the engine as floats stays floats through the WAL,
	// the replica feed (which uses this codec), and recovery.
	tagVector tag = 5
)

// EncodeRecord serializes one record as:
//
//	fieldCount u32
//	repeated: keyLen u32 | key | tag u8 | value(tag)
//
// Map order is irrelevant — DecodeRecord rebuilds the map. Values are normalized
// to the canonical Go types statefs's parquet writer expects, so the decoded
// record infers the same column type as the original:
//   - any signed/unsigned integer -> int64
//   - float32/float64             -> float64
//   - string/bool/nil             -> as-is
//   - []float32                   -> as-is (tagVector, raw bytes)
//   - anything else               -> a JSON string (fmt "%v" only if it cannot
//     be marshaled); matches the parquet writer's string fallback, so the
//     sealed column type is identical
func EncodeRecord(rec types.Record) []byte {
	buf := make([]byte, 0, 64)
	var u32 [4]byte
	binary.LittleEndian.PutUint32(u32[:], uint32(len(rec)))
	buf = append(buf, u32[:]...)

	for k, v := range rec {
		binary.LittleEndian.PutUint32(u32[:], uint32(len(k)))
		buf = append(buf, u32[:]...)
		buf = append(buf, k...)
		buf = appendValue(buf, v)
	}
	return buf
}

// EncodedSize answers len(EncodeRecord(rec)) WITHOUT encoding it — the same
// arithmetic over the same layout, so it is exact, not an estimate. The write
// budget (pkg/engine/write_budget.go, RFC-0022 D-M8) admits a batch against
// the exact WAL payload bytes it is about to write, and doing that by
// encoding the batch a second time would copy every payload twice per append
// (measured: an 82 MiB run of 250 KiB rows allocated a second 82 MiB of
// short-lived encode buffers). Only the JSON fallback branch — the one
// EncodeRecord itself cannot size without rendering — actually renders.
//
// codec_test.go's TestEncodedSizeMatchesEncodeRecord pins the two together
// over every value shape; any new tag must be added to BOTH or that test
// fails.
func EncodedSize(rec types.Record) int {
	n := 4 // fieldCount u32
	for k, v := range rec {
		n += 4 + len(k) // keyLen u32 + key
		n += valueSize(v)
	}
	return n
}

// valueSize is appendValue's length, byte for byte. Keep the two in step.
func valueSize(v any) int {
	switch val := v.(type) {
	case nil:
		return 1 // tag only
	case string:
		return 1 + 4 + len(val)
	case bool:
		return 1 + 1
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return 1 + 8
	case float32, float64:
		return 1 + 8
	case []float32:
		return 1 + 4 + 4*len(val)
	default:
		// The one shape whose size is only knowable by rendering it —
		// appendValue renders the same string through the same helper.
		return 1 + 4 + len(jsonFallback(val))
	}
}

// appendValue appends one tagged value (tag byte + encoding) to buf, applying
// the type normalization documented on EncodeRecord.
func appendValue(buf []byte, v any) []byte {
	var u32 [4]byte
	var u64 [8]byte
	switch val := v.(type) {
	case nil:
		return append(buf, byte(tagNull))
	case string:
		buf = append(buf, byte(tagString))
		binary.LittleEndian.PutUint32(u32[:], uint32(len(val)))
		buf = append(buf, u32[:]...)
		return append(buf, val...)
	case bool:
		buf = append(buf, byte(tagBool))
		if val {
			return append(buf, 1)
		}
		return append(buf, 0)
	case int:
		return appendInt64(buf, int64(val))
	case int8:
		return appendInt64(buf, int64(val))
	case int16:
		return appendInt64(buf, int64(val))
	case int32:
		return appendInt64(buf, int64(val))
	case int64:
		return appendInt64(buf, val)
	case uint:
		return appendInt64(buf, int64(val))
	case uint8:
		return appendInt64(buf, int64(val))
	case uint16:
		return appendInt64(buf, int64(val))
	case uint32:
		return appendInt64(buf, int64(val))
	case uint64:
		return appendInt64(buf, int64(val))
	case float32:
		return appendFloat64(buf, float64(val))
	case float64:
		return appendFloat64(buf, val)
	case []float32:
		buf = append(buf, byte(tagVector))
		binary.LittleEndian.PutUint32(u32[:], uint32(len(val)))
		buf = append(buf, u32[:]...)
		for _, element := range val {
			binary.LittleEndian.PutUint32(u32[:], math.Float32bits(element))
			buf = append(buf, u32[:]...)
		}
		return buf
	default:
		// Structured values (maps, slices) persist as JSON — parseable and
		// round-trippable. fmt.Sprint's Go syntax ("map[k:v]") was an
		// IRREVERSIBLE mangle: unparseable, and floats inside lost
		// precision through %v. Mirrors the parquet writer's fallback.
		s := jsonFallback(val)
		buf = append(buf, byte(tagString))
		binary.LittleEndian.PutUint32(u32[:], uint32(len(s)))
		buf = append(buf, u32[:]...)
		_ = u64
		return append(buf, s...)
	}
}

// jsonFallback renders a non-scalar value as JSON, falling back to
// fmt.Sprint only when it cannot be marshaled (channels, funcs).
func jsonFallback(val any) string {
	if b, err := json.Marshal(val); err == nil {
		return string(b)
	}

	return fmt.Sprintf("%v", val)
}

// appendInt64 appends tagInt64 + the value as little-endian u64.
func appendInt64(buf []byte, v int64) []byte {
	var u64 [8]byte
	buf = append(buf, byte(tagInt64))
	binary.LittleEndian.PutUint64(u64[:], uint64(v))
	return append(buf, u64[:]...)
}

// appendFloat64 appends tagFloat64 + the value's IEEE-754 bits as little-endian u64.
func appendFloat64(buf []byte, v float64) []byte {
	var u64 [8]byte
	buf = append(buf, byte(tagFloat64))
	binary.LittleEndian.PutUint64(u64[:], math.Float64bits(v))
	return append(buf, u64[:]...)
}

// DecodeRecord is the inverse of EncodeRecord. It returns an error on any
// truncation or malformed field so a torn payload is detected as corruption
// (callers stop replay at the first such record).
func DecodeRecord(b []byte) (types.Record, error) {
	r := &cursor{b: b}
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	// Cap the map pre-size hint by the payload size: each field needs at least 5
	// bytes (klen u32 + tag), so a payload can hold at most len(b)/5 fields. Trusting
	// a corrupt fieldCount here would drive a multi-GB allocation (OOM) before the
	// per-field reads below catch the truncation.
	hint := int(n)
	if maxFields := len(b)/5 + 1; hint > maxFields {
		hint = maxFields
	}
	rec := make(types.Record, hint)
	for i := uint32(0); i < n; i++ {
		klen, err := r.u32()
		if err != nil {
			return nil, err
		}
		key, err := r.bytes(int(klen))
		if err != nil {
			return nil, err
		}
		val, err := r.value()
		if err != nil {
			return nil, err
		}
		rec[string(key)] = val
	}
	if r.off != len(r.b) {
		return nil, fmt.Errorf("trailing bytes in record payload: %d unread", len(r.b)-r.off)
	}
	return rec, nil
}

// cursor is a bounds-checked sequential reader over a record payload; every
// read returns an error instead of panicking on truncated input.
type cursor struct {
	b   []byte
	off int
}

func (c *cursor) u32() (uint32, error) {
	if c.off+4 > len(c.b) {
		return 0, fmt.Errorf("short read: want u32 at %d", c.off)
	}
	v := binary.LittleEndian.Uint32(c.b[c.off:])
	c.off += 4
	return v, nil
}

func (c *cursor) u64() (uint64, error) {
	if c.off+8 > len(c.b) {
		return 0, fmt.Errorf("short read: want u64 at %d", c.off)
	}
	v := binary.LittleEndian.Uint64(c.b[c.off:])
	c.off += 8
	return v, nil
}

func (c *cursor) byte1() (byte, error) {
	if c.off+1 > len(c.b) {
		return 0, fmt.Errorf("short read: want byte at %d", c.off)
	}
	v := c.b[c.off]
	c.off++
	return v, nil
}

func (c *cursor) bytes(n int) ([]byte, error) {
	if n < 0 || c.off+n > len(c.b) {
		return nil, fmt.Errorf("short read: want %d bytes at %d", n, c.off)
	}
	v := c.b[c.off : c.off+n]
	c.off += n
	return v, nil
}

// value decodes one tagged value (the inverse of appendValue).
func (c *cursor) value() (any, error) {
	t, err := c.byte1()
	if err != nil {
		return nil, err
	}
	switch tag(t) {
	case tagNull:
		return nil, nil
	case tagString:
		n, err := c.u32()
		if err != nil {
			return nil, err
		}
		s, err := c.bytes(int(n))
		if err != nil {
			return nil, err
		}
		return string(s), nil
	case tagInt64:
		v, err := c.u64()
		if err != nil {
			return nil, err
		}
		return int64(v), nil
	case tagFloat64:
		v, err := c.u64()
		if err != nil {
			return nil, err
		}
		return math.Float64frombits(v), nil
	case tagBool:
		v, err := c.byte1()
		if err != nil {
			return nil, err
		}
		return v != 0, nil
	case tagVector:
		count, err := c.u32()
		if err != nil {
			return nil, err
		}
		raw, err := c.bytes(int(count) * 4)
		if err != nil {
			return nil, err
		}
		vector := make([]float32, count)
		for index := range vector {
			vector[index] = math.Float32frombits(binary.LittleEndian.Uint32(raw[index*4:]))
		}
		return vector, nil
	default:
		return nil, fmt.Errorf("unknown value tag %d at %d", t, c.off-1)
	}
}
