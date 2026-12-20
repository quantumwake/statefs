package types

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
)

// NumberValue keeps an integer literal exact as an int64 and reads every
// other literal as the nearest float64; a number with no exact home is
// refused.
func TestNumberValue(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want any
	}{
		{"0", int64(0)},
		{"-0", math.Copysign(0, -1)}, // only a float encoder writes -0 (N2)
		{"42", int64(42)},
		{"-42", int64(-42)},
		{"9007199254740993", int64(9007199254740993)},
		{"-9007199254740993", int64(-9007199254740993)},
		{"1234567890123456789", int64(1234567890123456789)},
		{"9223372036854775807", int64(math.MaxInt64)},
		{"-9223372036854775808", int64(math.MinInt64)},
		{"1.5", 1.5},
		{"3.0", 3.0},
		{"1e3", 1000.0},
		{"1E3", 1000.0},
		{"-2.5e-7", -2.5e-7},
		{"0.1", 0.1},
		{"1.7976931348623157e308", math.MaxFloat64},
		{"1e-400", 0.0},
		{"9007199254740993.0", 9007199254740992.0}, // a float literal is a float
		// B1: a whole float64 at or above 2^63, as Go and JavaScript write it.
		{"10000000000000000000", 1e19},
		{"-10000000000000000000", -1e19},
		{"18446744073709552000", 18446744073709552000.0},
		{"9223372036854775808", float64(1 << 63)},
		{"100000000000000000000", 1e20},
	} {
		got, err := NumberValue(json.Number(tc.in))
		if f, ok := tc.want.(float64); ok && f == 0 && math.Signbit(f) {
			if g, ok := got.(float64); !ok || g != 0 || !math.Signbit(g) {
				t.Errorf("NumberValue(%s) = %v (%T), want negative zero", tc.in, got, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("NumberValue(%s) = %v (%T), %v; want %v (%T)", tc.in, got, got, err, tc.want, tc.want)
		}
	}

	// Refused: an integer that a float64 would change, and a number beyond
	// the float64 range.
	for _, in := range []string{"9223372036854775809", "-9223372036854775809", "18446744073709551615", "18446744073709551617", "9223372036854775807000", "1e400", "-1e400"} {
		if _, err := NumberValue(json.Number(in)); !errors.Is(err, ErrNumberOutOfRange) {
			t.Errorf("NumberValue(%s): err = %v, want ErrNumberOutOfRange", in, err)
		}
	}

	if _, err := NumberValue(json.Number("abc")); err == nil || errors.Is(err, ErrNumberOutOfRange) {
		t.Errorf("NumberValue(abc): err = %v, want a not-a-number error", err)
	}
}

// DecodeRecord: top-level numbers become engine values; a nested number
// stays a json.Number whose text is the client's own; any number out of
// range, at any depth, fails the decode; data after the object fails it.
func TestDecodeRecord(t *testing.T) {
	rec, err := DecodeRecord([]byte(`{"id":1234567890123456789,"f":2.5,"s":"x","b":true,"z":null,` +
		`"o":{"big":9007199254740993,"l":[1.0,18]}}`))
	if err != nil {
		t.Fatal(err)
	}

	if rec["id"] != int64(1234567890123456789) || rec["f"] != 2.5 || rec["s"] != "x" || rec["b"] != true || rec["z"] != nil {
		t.Fatalf("top level = %#v", rec)
	}

	nested, err := json.Marshal(rec["o"])
	if err != nil || string(nested) != `{"big":9007199254740993,"l":[1.0,18]}` {
		t.Fatalf("nested = %s (%v), want the client's own digits", nested, err)
	}

	for _, body := range []string{
		`{"n":9223372036854775809}`,
		`{"o":{"n":-9223372036854775809}}`,
		`{"l":[1,2,1e999]}`,
	} {
		if _, err := DecodeRecord([]byte(body)); !errors.Is(err, ErrNumberOutOfRange) {
			t.Errorf("DecodeRecord(%s): err = %v, want ErrNumberOutOfRange", body, err)
		}
	}

	for _, body := range []string{`{"a":1} {"b":2}`, `[1]`, `{"a":`, `1`} {
		if _, err := DecodeRecord([]byte(body)); err == nil || errors.Is(err, ErrNumberOutOfRange) {
			t.Errorf("DecodeRecord(%s): err = %v, want a decode error", body, err)
		}
	}

	if rec, err := DecodeRecord([]byte(`null`)); err != nil || rec != nil {
		t.Errorf("DecodeRecord(null) = %v, %v; want a nil record, as json.Unmarshal gives", rec, err)
	}
}

// ReadNumber never refuses: what NumberValue refuses is the nearest
// float64 when there is one, else its text.
func TestReadNumber(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want any
	}{
		{"1234567890123456789", int64(1234567890123456789)},
		{"10000000000000000000", 1e19},
		{"18446744073709551615", 18446744073709551615.0},
		{"2.5", 2.5},
		{"1e400", "1e400"},
	} {
		if got := ReadNumber(json.Number(tc.in)); got != tc.want {
			t.Errorf("ReadNumber(%s) = %v (%T), want %v (%T)", tc.in, got, got, tc.want, tc.want)
		}
	}
}
