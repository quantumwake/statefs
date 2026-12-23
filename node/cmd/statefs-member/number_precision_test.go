package main

// number_precision_test.go pins that a JSON number keeps its value on the
// way in through POST /api/v1/state/{ns}: an integer beyond 2^53 is stored
// and read back exactly, through the memtable, after a restart (the sealed
// parquet block), through a point index, and after compaction merges the
// new blocks with blocks written before the fix (whose integers were
// already rounded to float64 at write time).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
)

// precisionBody is one record with every number shape the append path
// must keep: integers beyond 2^53, int64 max and min, an ordinary small
// integer, a decimal, an exponent and a negative fraction, plus a nested
// object and a vector-shaped array.
const precisionBody = `[{"id":1234567890123456789,"big":9007199254740993,"neg":-9007199254740993,` +
	`"max":9223372036854775807,"min":-9223372036854775808,"small":42,"zero":0,` +
	`"dec":1.5,"exp":1e3,"frac":-2.5e-7,"name":"bigint",` +
	`"nested":{"id":1234567890123456789,"list":[9007199254740993,0.25]}}]`

// wantInts are the fields that must read back as these exact integers.
var wantInts = map[string]string{
	"id":    "1234567890123456789",
	"big":   "9007199254740993",
	"neg":   "-9007199254740993",
	"max":   "9223372036854775807",
	"min":   "-9223372036854775808",
	"small": "42",
	"zero":  "0",
}

// wantFloats are the fields that must read back as these float64 values.
var wantFloats = map[string]float64{
	"dec":  1.5,
	"exp":  1000,
	"frac": -2.5e-7,
}

// checkExact asserts one read-back record against wantInts and wantFloats.
// skip names integer fields the stage does not check.
func checkExact(t *testing.T, stage string, rec map[string]any, skip ...string) {
	t.Helper()

	for field, want := range wantInts {
		if slices.Contains(skip, field) {
			continue
		}

		got, ok := rec[field].(json.Number)
		if !ok || got.String() != want {
			t.Errorf("%s: %s = %v (%T), want exactly %s", stage, field, rec[field], rec[field], want)
		}
	}

	for field, want := range wantFloats {
		got, ok := rec[field].(json.Number)
		if !ok {
			t.Errorf("%s: %s = %v (%T), want a number", stage, field, rec[field], rec[field])
			continue
		}

		f, err := got.Float64()
		if err != nil || f != want {
			t.Errorf("%s: %s = %s, want %v", stage, field, got, want)
		}
	}

	// A nested object persists as JSON text once sealed, and as the object
	// itself before that; either way its numbers must keep their digits.
	nested := fmt.Sprint(rec["nested"])
	if s, ok := rec["nested"].(string); ok {
		nested = s
	}

	if !strings.Contains(nested, "1234567890123456789") || !strings.Contains(nested, "9007199254740993") {
		t.Errorf("%s: nested = %s, want its integers exact", stage, nested)
	}
}

// TestAppendKeepsBigIntegersExact is the defect report's reproduction,
// end to end through the member: the append route's decode, the engine's
// memtable, a restart (the tail sealed to parquet and read back), a point
// index on the integer column, and compaction.
func TestAppendKeepsBigIntegersExact(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	const ns = "precision-ns"

	eng := newPrecisionEngine(t, dir)
	if err := eng.SetIndexes(ctx, ns, []index.Definition{{Name: "by_id", Type: "hash", Column: "id"}}); err != nil {
		t.Fatalf("set indexes: %v", err)
	}

	records := decodeThroughRoute(t, eng, ns, precisionBody)
	if _, ok := records[0]["id"].(int64); !ok {
		t.Errorf("route decoded id as %T, want int64", records[0]["id"])
	}

	if _, err := eng.Append(ctx, ns, records); err != nil {
		t.Fatalf("append: %v", err)
	}

	checkExact(t, "memtable", readExact(t, eng, ns)[0])

	// A restart: Close seals the tail, so the reopened engine reads the
	// row back from its parquet block.
	if err := eng.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	eng = newPrecisionEngine(t, dir)
	defer eng.Close()
	checkExact(t, "parquet after restart", readExact(t, eng, ns)[0])

	found, release, err := eng.IndexOf(ctx, ns, "by_id")
	if err != nil {
		t.Fatalf("index: %v", err)
	}

	positions, err := found.(index.PointIndex).Lookup(ctx, int64(1234567890123456789))
	release()
	if err != nil || len(positions) != 1 || positions[0] != 0 {
		t.Fatalf("lookup id: %v (%v), want [0]", positions, err)
	}
}

// TestAppendBigIntegersSurviveCompactionWithOldBlocks is the mixed-data
// case: a block written before the fix holds the column as float64 (every
// JSON number was a float64 then), a block written after holds it as
// int64. Compaction merges the two. The new row must stay exact, and the
// old row keeps the value it was stored with.
func TestAppendBigIntegersSurviveCompactionWithOldBlocks(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	const ns = "mixed-ns"

	eng := newPrecisionEngine(t, dir)
	defer eng.Close()

	// The old block: what v0.7.4 stored for the same body. Its decode
	// rounded every number to float64 before the engine saw it.
	var old []types.Record
	if err := json.Unmarshal([]byte(precisionBody), &old); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Append(ctx, ns, old); err != nil {
		t.Fatalf("append old: %v", err)
	}

	if _, err := eng.SealTail(ctx, ns, false); err != nil {
		t.Fatalf("seal old: %v", err)
	}

	if _, err := eng.Append(ctx, ns, decodeThroughRoute(t, eng, ns, precisionBody)); err != nil {
		t.Fatalf("append new: %v", err)
	}

	if _, err := eng.SealTail(ctx, ns, false); err != nil {
		t.Fatalf("seal new: %v", err)
	}

	before, err := eng.SealedBlocks(ctx, ns)
	if err != nil || len(before) != 2 {
		t.Fatalf("sealed blocks before compaction: %d (%v), want 2", len(before), err)
	}

	if err := eng.Compact(ctx, ns); err != nil {
		t.Fatalf("compact: %v", err)
	}

	after, err := eng.SealedBlocks(ctx, ns)
	if err != nil || len(after) != 1 {
		t.Fatalf("sealed blocks after compaction: %d (%v), want 1 merged block", len(after), err)
	}

	rows := readExact(t, eng, ns)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}

	// "max" is the one field the merge rounds, by the documented rule: the
	// old block holds int64 max rounded up to 2^63, a whole float64 outside
	// the int64 range, so the merged column is float64 and the new row's
	// int64 max rounds to 2^63 too (counted in mixed_columns). The member
	// writes that float64 as 9223372036854776000.
	checkExact(t, "new row after compaction", rows[1], "max")
	if got := rows[1]["max"].(json.Number).String(); got != "9223372036854776000" {
		t.Errorf("new row max after compaction = %s, want the float64 2^63, written 9223372036854776000", got)
	}

	if eng.CompactionStats().MixedColumns != 1 {
		t.Errorf("mixed_columns = %d, want 1 (the max column rounds)", eng.CompactionStats().MixedColumns)
	}

	// The old row was rounded at write time; it keeps that value. The
	// merged id column is int64 (every value whole), so the old id prints
	// as an int64: 1234567890123456768, the number its float64 always was.
	if got := rows[0]["id"].(json.Number).String(); got != "1234567890123456768" {
		t.Errorf("old row id after compaction = %s, want 1234567890123456768", got)
	}

	for field, rounded := range map[string]float64{"id": 1234567890123456789, "big": 9007199254740993, "small": 42} {
		got, ok := rows[0][field].(json.Number)
		if !ok {
			t.Fatalf("old row %s = %T", field, rows[0][field])
		}

		f, err := got.Float64()
		if err != nil || f != rounded {
			t.Errorf("old row %s = %s, want the stored value %v", field, got, rounded)
		}
	}
}

// TestAppendRefusesAnIntegerThatWouldChange pins the documented choice for
// a number with no exact home: an integer literal that neither int64 nor
// float64 holds unchanged is refused with 400 bad_number, never rounded.
func TestAppendRefusesAnIntegerThatWouldChange(t *testing.T) {
	eng := newCapsTestEngine(t)
	for _, body := range []string{
		`[{"n":9223372036854775809}]`,
		`[{"n":-9223372036854775809}]`,
		`[{"n":18446744073709551615}]`,
		`[{"ok":1},{"nested":{"n":99999999999999999999}}]`,
		`[{"n":1e400}]`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/state/refuse-ns", bytes.NewReader([]byte(body)))
		w := httptest.NewRecorder()
		if _, _, ok := prepareAppend(w, req, newCapsTestMember(t, eng), newTicketGate(nil, nil, admission{}), defaultTestCaps(), "refuse-ns"); ok {
			t.Errorf("%s: accepted, want a refusal", body)
			continue
		}

		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"bad_number"`) {
			t.Errorf("%s: %d %s, want 400 bad_number", body, w.Code, w.Body.String())
		}
	}
}

// B1: a whole float64 outside the int64 range arrives as an integer
// literal, because Go's and JavaScript's float encoders write it that way
// (and so does this member's own GET). The route accepts it as that
// float64, and the member reads it back the same way, so a read-then-append
// copy of a row is accepted.
func TestAppendAcceptsWhatAFloatEncoderWrites(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	eng := newPrecisionEngine(t, dir)
	defer eng.Close()

	body, err := json.Marshal([]map[string]any{{"g": 1e19, "u": 18446744073709551615.0, "p": float64(1 << 63), "n": -1e20}})
	if err != nil {
		t.Fatal(err)
	}

	records := decodeThroughRoute(t, eng, "float-ns", string(body))
	want := map[string]float64{"g": 1e19, "u": 18446744073709551616, "p": 1 << 63, "n": -1e20}
	for field, value := range want {
		if records[0][field] != value {
			t.Errorf("route decoded %s = %v (%T), want float64 %v", field, records[0][field], records[0][field], value)
		}
	}

	if _, err := eng.Append(ctx, "float-ns", records); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.SealTail(ctx, "float-ns", false); err != nil {
		t.Fatal(err)
	}

	read := readExact(t, eng, "float-ns")
	again, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := types.DecodeRecords(again, 1); err != nil {
		t.Fatalf("the member refuses the row it answered (%s): %v", again, err)
	}
}
