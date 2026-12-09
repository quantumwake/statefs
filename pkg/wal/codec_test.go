package wal

import (
	"reflect"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	rec := types.Record{
		"s":     "hello",
		"i":     int64(42),
		"f":     3.14,
		"b":     true,
		"empty": "",
		"zero":  int64(0),
		"neg":   int64(-9000000000),
		"n":     nil,
	}
	got, err := DecodeRecord(EncodeRecord(rec))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !reflect.DeepEqual(rec, got) {
		t.Fatalf("round trip mismatch:\n want %#v\n got  %#v", rec, got)
	}
}

// Type fidelity is the whole point of TLV over JSON: an int64 must come back as
// int64 (not float64) so a post-recovery seal infers the same parquet column type.
func TestTypeFidelity(t *testing.T) {
	rec := types.Record{"count": int64(7), "ratio": float64(7)}
	got, err := DecodeRecord(EncodeRecord(rec))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := got["count"].(int64); !ok {
		t.Fatalf("count should decode as int64, got %T", got["count"])
	}
	if _, ok := got["ratio"].(float64); !ok {
		t.Fatalf("ratio should decode as float64, got %T", got["ratio"])
	}
}

// Non-canonical Go integer/float widths normalize to int64/float64, matching the
// parquet writer's type inference.
func TestNormalization(t *testing.T) {
	rec := types.Record{"i32": int32(5), "i": 6, "f32": float32(1.5), "u": uint(8)}
	got, err := DecodeRecord(EncodeRecord(rec))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, k := range []string{"i32", "i", "u"} {
		if _, ok := got[k].(int64); !ok {
			t.Errorf("%s should be int64, got %T", k, got[k])
		}
	}
	if v, ok := got["f32"].(float64); !ok || v != 1.5 {
		t.Errorf("f32 should be float64 1.5, got %T %v", got["f32"], got["f32"])
	}
}

func TestDecodeTruncated(t *testing.T) {
	b := EncodeRecord(types.Record{"k": "value"})
	for n := 0; n < len(b); n++ {
		if _, err := DecodeRecord(b[:n]); err == nil {
			t.Errorf("expected error decoding truncated payload of len %d", n)
		}
	}
}

func TestDecodeTrailingBytes(t *testing.T) {
	b := EncodeRecord(types.Record{"k": "v"})
	b = append(b, 0xFF)
	if _, err := DecodeRecord(b); err == nil {
		t.Fatal("expected error on trailing bytes")
	}
}

// A vector survives the codec as the same floats, with no text in between.
func TestEncodeDecodeVector(t *testing.T) {
	record := types.Record{"embedding": []float32{0.5, -2, 1e-7}, "id": "a"}
	decoded, err := DecodeRecord(EncodeRecord(record))
	if err != nil {
		t.Fatal(err)
	}

	vector, ok := decoded["embedding"].([]float32)
	if !ok || len(vector) != 3 || vector[0] != 0.5 || vector[1] != -2 || vector[2] != 1e-7 {
		t.Fatalf("vector decoded as %#v", decoded["embedding"])
	}
}

// TestEncodedSizeMatchesEncodeRecord pins EncodedSize to EncodeRecord for
// every value shape the codec knows, including the JSON fallback and the
// fmt.Sprint fallback under it. The write budget (RFC-0022 D-M8) admits a
// batch against EncodedSize and releases what the WAL writer actually
// wrote, so any drift between the two would leak or over-admit budget —
// this test is what stops a new tag being added to one and not the other.
func TestEncodedSizeMatchesEncodeRecord(t *testing.T) {
	cases := []struct {
		name string
		rec  types.Record
	}{
		{"empty", types.Record{}},
		{"nil value", types.Record{"n": nil}},
		{"string", types.Record{"s": "hello"}},
		{"empty string", types.Record{"s": ""}},
		{"bool true", types.Record{"b": true}},
		{"bool false", types.Record{"b": false}},
		{"int", types.Record{"i": 7}},
		{"int8", types.Record{"i": int8(7)}},
		{"int16", types.Record{"i": int16(7)}},
		{"int32", types.Record{"i": int32(7)}},
		{"int64", types.Record{"i": int64(7)}},
		{"uint", types.Record{"u": uint(7)}},
		{"uint8", types.Record{"u": uint8(7)}},
		{"uint16", types.Record{"u": uint16(7)}},
		{"uint32", types.Record{"u": uint32(7)}},
		{"uint64", types.Record{"u": uint64(7)}},
		{"float32", types.Record{"f": float32(1.5)}},
		{"float64", types.Record{"f": 1.5}},
		{"vector", types.Record{"v": []float32{1, 2, 3}}},
		{"empty vector", types.Record{"v": []float32{}}},
		{"json map fallback", types.Record{"m": map[string]any{"a": 1, "b": "two"}}},
		{"json slice fallback", types.Record{"l": []any{1, "two", nil}}},
		{"unmarshalable fallback", types.Record{"c": make(chan int)}},
		{"long key", types.Record{strings.Repeat("k", 300): "v"}},
		{"multi-field", types.Record{
			"s": "x", "i": int64(1), "f": 2.5, "b": true, "n": nil,
			"v": []float32{0.5}, "m": map[string]any{"z": 9},
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := len(EncodeRecord(tc.rec))
			if got := EncodedSize(tc.rec); got != want {
				t.Fatalf("EncodedSize = %d, len(EncodeRecord) = %d", got, want)
			}
		})
	}
}
