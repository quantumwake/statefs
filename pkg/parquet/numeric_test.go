package parquet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// writeBoth writes records through both writers and answers each block's
// bytes: WriteBlock (the non-WAL append path) and StreamingWriter with
// small row groups (the WAL seal and compaction), so a rule is checked on
// every path that seals.
func writeBoth(t *testing.T, records []types.Record) map[string][]byte {
	t.Helper()

	whole, err := NewWriter().WriteBlock(records)
	if err != nil {
		t.Fatalf("WriteBlock: %v", err)
	}

	return map[string][]byte{"WriteBlock": whole, "StreamingWriter": streamed(t, DiscoverColumns(records), 2, records)}
}

// streamed writes records through a StreamingWriter with columns.
func streamed(t *testing.T, columns []types.ColumnInfo, rowGroup int, records []types.Record) []byte {
	t.Helper()

	var out bytes.Buffer
	sw, err := NewStreamingWriter(&out, columns, rowGroup)
	if err != nil {
		t.Fatalf("NewStreamingWriter: %v", err)
	}

	if err := sw.WriteRecords(records); err != nil {
		t.Fatalf("WriteRecords: %v", err)
	}

	if err := sw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	return out.Bytes()
}

// readAll reads a whole block back.
func readAll(t *testing.T, data []byte) []types.Record {
	t.Helper()

	got, err := NewReader().ReadBlock(data, 0, 1<<20)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	return got
}

// sameValue compares two values exactly: type and value, NaN equal to
// NaN, and the sign of zero.
func sameValue(a, b any) bool {
	fa, aok := a.(float64)
	fb, bok := b.(float64)
	if aok && bok {
		return math.Float64bits(fa) == math.Float64bits(fb) || (math.IsNaN(fa) && math.IsNaN(fb))
	}

	va, aok := a.([]float32)
	vb, bok := b.([]float32)
	if aok && bok && len(va) == len(vb) {
		for i := range va {
			if math.Float32bits(va[i]) != math.Float32bits(vb[i]) {
				return false
			}
		}
		return true
	}

	return reflect.DeepEqual(a, b)
}

// Integers at the int64 edges and beyond 2^53, negative integers,
// decimals and exponents round-trip exactly through both writers and the
// reader, each in its own column type.
func TestNumbersRoundTripExactly(t *testing.T) {
	records := []types.Record{
		{"i": int64(math.MaxInt64), "f": 1.5, "n": int64(-9007199254740993)},
		{"i": int64(math.MinInt64), "f": -2.5e-7, "n": int64(9007199254740993)},
		{"i": int64(1234567890123456789), "f": 1e300, "n": int64(0)},
	}

	for writer, data := range writeBoth(t, records) {
		for row, rec := range readAll(t, data) {
			for field, value := range records[row] {
				if !sameValue(rec[field], value) {
					t.Errorf("%s: row %d %s = %v (%T), want %v (%T)", writer, row, field, rec[field], rec[field], value, value)
				}
			}
		}
	}
}

// The column rule (columns.go), one block at a time: numbers stay
// numbers, and only a real mix of kinds is a JSON column. Every value reads
// back as it was written (or as the documented conversion), whichever row
// comes first. Before, a string or a bool in a number column was written as
// 0, and 1.5 after an integer as 1.
func TestColumnRuleKeepsEveryValue(t *testing.T) {
	for _, tc := range []struct {
		name     string
		values   []any
		wantType types.ColumnType
		want     []any // nil: the values themselves
	}{
		// Every value whole and inside int64: int64, numeric. An old float64
		// id keeps its numeric value (its digits print as an int64).
		{"whole floats and big ints", []any{float64(42), int64(9007199254740993), float64(1234567890123456789)},
			types.ColumnTypeInt64, []any{int64(42), int64(9007199254740993), int64(1234567890123456768)}},
		{"safe whole floats and ints (R-N4: int64, not float64)", []any{int64(1), 2.0, int64(3)},
			types.ColumnTypeInt64, []any{int64(1), int64(2), int64(3)}},
		// Any fraction: float64, numeric.
		{"safe ints and a fraction", []any{int64(1 << 53), int64(-5), 0.5}, types.ColumnTypeFloat64, []any{float64(1 << 53), -5.0, 0.5}},
		{"int first, then a fraction", []any{int64(1), 1.5}, types.ColumnTypeFloat64, []any{1.0, 1.5}},
		{"fraction first, then an int", []any{1.5, int64(2)}, types.ColumnTypeFloat64, []any{1.5, 2.0}},
		// The one value change the rule allows (counted, Report.Rounded).
		{"fraction and a big int rounds", []any{0.5, int64(9007199254740993)}, types.ColumnTypeFloat64, []any{0.5, 9007199254740992.0}},
		{"float at 2^63 and an int", []any{float64(1 << 63), int64(1)}, types.ColumnTypeFloat64, []any{float64(1 << 63), 1.0}},
		{"NaN and an int", []any{math.NaN(), int64(1)}, types.ColumnTypeFloat64, []any{math.NaN(), 1.0}},
		{"small integer kinds", []any{int8(-8), uint16(16), uint64(64), int32(-32), uint(9), int16(-300), uint8(200), uint32(4000000000)},
			types.ColumnTypeInt64, []any{int64(-8), int64(16), int64(64), int64(-32), int64(9), int64(-300), int64(200), int64(4000000000)}},
		// Any string: a string column; every other value is its exact JSON
		// text (P1; the string rule).
		{"number then string (P1)", []any{int64(10), "x"}, types.ColumnTypeString, []any{"10", "x"}},
		{"string then number (P1)", []any{"007", int64(7)}, types.ColumnTypeString, []any{"007", "7"}},
		{"string, bool, int, float (P1)", []any{"a", true, int64(1<<60 + 1), 0.25, 10.0}, types.ColumnTypeString,
			[]any{"a", "true", "1152921504606846977", "0.25", "10"}},
		{"special floats beside a string", []any{math.NaN(), math.Inf(1), math.Inf(-1), "s"}, types.ColumnTypeString, []any{"NaN", "+Inf", "-Inf", "s"}},
		// The text is encoding/json's form of each float (T-N7 V03).
		{"large and small floats beside a string", []any{1e21, 1e-7, 1e20, 0.000001, 7.0, math.Copysign(0, -1), "s"}, types.ColumnTypeString,
			[]any{"1e+21", "1e-7", "100000000000000000000", "0.000001", "7", "-0", "s"}},
		{"vector with NaN beside a string (R-L3)", []any{[]float32{float32(math.NaN()), 1.5}, "s"}, types.ColumnTypeString, []any{"[NaN,1.5]", "s"}},
		{"strings that look like numbers", []any{"1234567890123456789", "007", "1e5"}, types.ColumnTypeString, nil},
		{"structured beside a string", []any{[]any{int64(1), "x"}, "s"}, types.ColumnTypeString, []any{`[1,"x"]`, "s"}},
		{"objects only", []any{map[string]any{"a": int64(1)}, []any{"x"}}, types.ColumnTypeString, []any{`{"a":1}`, `["x"]`}},
		// A mix with no string: JSON, every value read back as it was.
		{"number then bool", []any{int64(10), true}, types.ColumnTypeJSON, nil},
		{"bool then float", []any{false, 2.5}, types.ColumnTypeJSON, nil},
		{"bool, wide int, fraction", []any{true, int64(1<<60 + 1), 0.25}, types.ColumnTypeJSON, nil},
		{"special floats beside a bool", []any{math.NaN(), math.Inf(1), math.Inf(-1), math.Copysign(0, -1), 3.0, true}, types.ColumnTypeJSON, nil},
		{"vector beside a number", []any{[]float32{1, 2.5, float32(math.NaN())}, int64(4)}, types.ColumnTypeJSON, nil},
		// T-N6: one shape. An object in a JSON column is an object, the same
		// shape a WAL-tail row has.
		{"structured beside a number", []any{map[string]any{"a": json.Number("1234567890123456789")}, int64(5)}, types.ColumnTypeJSON,
			[]any{map[string]any{"a": json.Number("1234567890123456789")}, int64(5)}},
		{"nulls only", []any{nil, nil}, types.ColumnTypeString, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := make([]types.Record, len(tc.values))
			for i, value := range tc.values {
				records[i] = types.Record{"v": value}
			}

			columns := DiscoverColumns(records)
			if len(columns) != 1 || columns[0].Type != tc.wantType {
				t.Fatalf("columns = %+v, want v as %s", columns, tc.wantType)
			}

			want := tc.want
			if want == nil {
				want = tc.values
			}

			for writer, data := range writeBoth(t, records) {
				got := readAll(t, data)
				for i, w := range want {
					if !sameValue(got[i]["v"], w) {
						t.Errorf("%s: row %d = %v (%T), want %v (%T)", writer, i, got[i]["v"], got[i]["v"], w, w)
					}
				}
			}
		})
	}
}

// N3: a value its column cannot hold unchanged fails the write; it is
// never stored as 0 or truncated.
func TestWriterRefusesAValueThatWouldChange(t *testing.T) {
	for _, tc := range []struct {
		column types.ColumnType
		value  any
	}{
		{types.ColumnTypeInt64, 1.5},
		{types.ColumnTypeInt64, "x"},
		{types.ColumnTypeInt64, uint64(math.MaxInt64) + 1},
		{types.ColumnTypeFloat64, true},
		{types.ColumnTypeBool, int64(1)},
		{types.ColumnTypeVector, "x"},
	} {
		var out bytes.Buffer
		sw, err := NewStreamingWriter(&out, []types.ColumnInfo{{Name: "v", Type: tc.column, Nullable: true}}, 10)
		if err != nil {
			t.Fatal(err)
		}

		err = sw.WriteRecords([]types.Record{{"v": tc.value}})
		var change errValueChange
		if !errors.As(err, &change) {
			t.Errorf("%v into %s: err = %v, want a refusal", tc.value, tc.column, err)
		}
	}

	if _, err := NewWriter().WriteBlock([]types.Record{{"v": uint64(math.MaxInt64) + 1}}); err == nil {
		t.Error("a uint64 above int64 was written; want a refusal")
	}
}

// A nested json.Number (the append route keeps nested numbers as the
// client sent them) persists as its own digits in the JSON text column.
func TestNestedNumberPersistsItsDigits(t *testing.T) {
	records := []types.Record{{"o": map[string]any{"id": json.Number("1234567890123456789")}}}
	for writer, data := range writeBoth(t, records) {
		if got := readAll(t, data)[0]["o"]; got != `{"id":1234567890123456789}` {
			t.Errorf("%s: o = %v, want the exact digits", writer, got)
		}
	}
}

// probeOver writes each record set as its own block and answers the
// blocks' schemas and a FileProbe over them.
func probeOver(t *testing.T, blocks ...[]types.Record) ([][]types.ColumnInfo, FileProbe) {
	t.Helper()

	schemas := make([][]types.ColumnInfo, len(blocks))
	probe := make(FileProbe, len(blocks))
	for i, records := range blocks {
		data, err := NewWriter().WriteBlock(records)
		if err != nil {
			t.Fatal(err)
		}

		if schemas[i], err = NewReader().ReadSchema(data); err != nil {
			t.Fatal(err)
		}

		probe[i] = FileSource{ReaderAt: bytes.NewReader(data), Size: int64(len(data))}
	}

	return schemas, probe
}

// The column rule across blocks (UnionSchema), in both block orders.
func TestUnionSchemaKeepsEveryValue(t *testing.T) {
	rows := func(values ...any) []types.Record {
		records := make([]types.Record, len(values))
		for i, value := range values {
			records[i] = types.Record{"v": value, "k": "x"}
		}
		return records
	}

	for _, tc := range []struct {
		name    string
		a, b    []types.Record
		want    types.ColumnType
		rounded bool
	}{
		{"whole doubles and big ints", rows(float64(5), float64(1234567890123456789)), rows(int64(1<<60 + 1)), types.ColumnTypeInt64, false},
		{"fraction and safe ints", rows(2.5), rows(int64(1 << 53)), types.ColumnTypeFloat64, false},
		{"fraction and an exact int", rows(2.5), rows(int64(1 << 60)), types.ColumnTypeFloat64, false},
		{"fraction and a wide int rounds", rows(2.5), rows(int64(1<<60 + 1)), types.ColumnTypeFloat64, true},
		{"-1e19 is whole but outside int64", rows(-1e19), rows(int64(1<<60 + 1)), types.ColumnTypeFloat64, true},
		{"a string and an int (P1)", rows("007"), rows(int64(7)), types.ColumnTypeString, false},
		{"a bool and an int (P1)", rows(true), rows(int64(7)), types.ColumnTypeJSON, false},
		{"an all-null column and an int", rows(nil), rows(int64(7)), types.ColumnTypeInt64, false},
		{"a JSON block and an int", rows(true, int64(1)), rows(int64(7)), types.ColumnTypeJSON, false},
		{"a JSON block and a string", rows(true, int64(1)), rows("s"), types.ColumnTypeString, false},
	} {
		for _, order := range [][2][]types.Record{{tc.a, tc.b}, {tc.b, tc.a}} {
			schemas, probe := probeOver(t, order[0], order[1])
			union, report, err := UnionSchema(context.Background(), probe, schemas...)
			if err != nil {
				t.Fatal(err)
			}

			for _, column := range union {
				if column.Name == "v" && column.Type != tc.want {
					t.Errorf("%s: v = %s, want %s", tc.name, column.Type, tc.want)
				}
			}

			if rounded := slices.Contains(report.Rounded, "v"); rounded != tc.rounded {
				t.Errorf("%s: rounded = %v, want %v", tc.name, rounded, tc.rounded)
			}
		}
	}
}

// N5 (3) and the R- survivor 10: the merge asks EVERY block, not only the
// first. Two DOUBLE blocks with the fraction only in the second give
// float64; two INT64 blocks with the wide integer only in the second report
// the rounding.
func TestUnionSchemaChecksEveryBlock(t *testing.T) {
	schemas, probe := probeOver(t,
		[]types.Record{{"v": float64(5)}},
		[]types.Record{{"v": 2.5}},
		[]types.Record{{"v": int64(3)}},
		[]types.Record{{"v": int64(1<<60 + 1)}})
	union, report, err := UnionSchema(context.Background(), probe, schemas...)
	if err != nil || union[0].Type != types.ColumnTypeFloat64 || !slices.Equal(report.Rounded, []string{"v"}) {
		t.Fatalf("union = %+v, report %+v (%v); want v as float64, reported rounded", union, report, err)
	}
}

// The Report names the columns a mix typed; a JSON column that a source
// held as JSON already is not named again (R- survivor 25).
func TestReportNamesMixedColumnsOnce(t *testing.T) {
	_, report := Discover([]types.Record{{"a": int64(1), "b": 0.5, "c": int64(1<<60 + 1), "d": "x", "e": map[string]any{}}, {"a": "x", "b": int64(1<<60 + 1), "c": 2.0, "d": "y", "e": "s"}})
	if !slices.Equal(report.Mixed, []string{"a"}) || !slices.Equal(report.Rounded, []string{"b"}) {
		t.Fatalf("seal report = %+v, want mixed [a], rounded [b]", report)
	}

	schemas, probe := probeOver(t, []types.Record{{"a": int64(1)}, {"a": true}}, []types.Record{{"a": int64(2)}})
	_, report, err := UnionSchema(context.Background(), probe, schemas...)
	if err != nil || len(report.Mixed) != 0 {
		t.Fatalf("merge of a JSON block: report %+v (%v), want nothing new", report, err)
	}

	schemas, probe = probeOver(t, []types.Record{{"a": "x"}}, []types.Record{{"a": int64(2)}})
	if _, report, err = UnionSchema(context.Background(), probe, schemas...); err != nil || !slices.Equal(report.Mixed, []string{"a"}) {
		t.Fatalf("merge of a string and a number block: report %+v (%v), want mixed [a]", report, err)
	}
}

// legacyBlock writes a block with no NumberColumnsKey, the way v0.7.4 and
// earlier wrote one, so the probe must scan.
func legacyBlock(t *testing.T, columns []types.ColumnInfo, rowGroup int, records []types.Record) []byte {
	t.Helper()

	var out bytes.Buffer
	sw, err := NewStreamingWriter(&out, columns, rowGroup)
	if err != nil {
		t.Fatal(err)
	}

	sw.legacy = true
	if err := sw.WriteRecords(records); err != nil {
		t.Fatal(err)
	}

	if err := sw.Close(); err != nil {
		t.Fatal(err)
	}

	return out.Bytes()
}

// FloatColumnIntegral, IntColumnNarrow and ColumnAllNull over legacy
// blocks (a scan) and new blocks (the footer), with the same answers.
func TestProbeAnswersScanAndFooterAlike(t *testing.T) {
	doubles := []types.ColumnInfo{{Name: "v", Type: types.ColumnTypeFloat64, Nullable: true}}
	ints := []types.ColumnInfo{{Name: "v", Type: types.ColumnTypeInt64, Nullable: true}}
	values := func(vs ...any) []types.Record {
		records := make([]types.Record, len(vs))
		for i, v := range vs {
			records[i] = types.Record{"v": v}
		}
		return records
	}

	// N5 (2): a fraction after the 1,024th value of ONE page.
	long := make([]any, 3000)
	for i := range long {
		long[i] = float64(i)
	}
	long[2500] = 0.5

	for _, tc := range []struct {
		name    string
		columns []types.ColumnInfo
		records []types.Record
		ask     func(context.Context, *bytes.Reader, int64) (bool, error)
		want    bool
	}{
		{"whole", doubles, values(1.0, -3.0, 1234567890123456768.0, -9223372036854775808.0), floatsWhole, true},
		{"whole with nulls", doubles, values(1.0, nil, 2.0), floatsWhole, true},
		{"fraction", doubles, values(1.0, 2.5), floatsWhole, false},
		{"2^63", doubles, values(float64(1 << 63)), floatsWhole, false},
		{"-1e19, below -2^63 (N5 1)", doubles, values(-1e19), floatsWhole, false},
		{"infinity", doubles, values(math.Inf(1)), floatsWhole, false},
		{"fraction late in one page (N5 2)", doubles, values(long...), floatsWhole, false},
		{"narrow", ints, values(int64(-1<<53), int64(-5), int64(1<<60)), intsNarrow, true},
		{"wide", ints, values(int64(1<<53 + 1)), intsNarrow, false},
		{"wide and negative", ints, values(int64(-(1<<53 + 1))), intsNarrow, false},
		{"int64 max", ints, values(int64(math.MaxInt64)), intsNarrow, false},
		{"all null", doubles, values(nil, nil), allNull, true},
		{"not all null", doubles, values(nil, 1.0), allNull, false},
	} {
		for _, legacy := range []bool{true, false} {
			var data []byte
			if legacy {
				data = legacyBlock(t, tc.columns, 1<<20, tc.records)
			} else {
				data = streamed(t, tc.columns, 1<<20, tc.records)
			}

			got, err := tc.ask(context.Background(), bytes.NewReader(data), int64(len(data)))
			if err != nil || got != tc.want {
				t.Errorf("%s (legacy %v): %v (%v), want %v", tc.name, legacy, got, err, tc.want)
			}
		}
	}

	// Many row groups: the scan reaches the last value of the last one.
	many := make([]any, 20000)
	for i := range many {
		many[i] = float64(i)
	}
	many[len(many)-1] = 0.5
	data := legacyBlock(t, doubles, 1000, values(many...))
	if got, err := floatsWhole(context.Background(), bytes.NewReader(data), int64(len(data))); err != nil || got {
		t.Errorf("fraction in the last row group: %v (%v), want false", got, err)
	}

	// A scan stops when its context ends.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := floatsWhole(canceled, bytes.NewReader(data), int64(len(data))); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled scan: err = %v, want context.Canceled", err)
	}
}

func floatsWhole(ctx context.Context, r *bytes.Reader, size int64) (bool, error) {
	return FloatColumnIntegral(ctx, r, size, "v")
}

func intsNarrow(ctx context.Context, r *bytes.Reader, size int64) (bool, error) {
	return IntColumnNarrow(ctx, r, size, "v")
}

func allNull(ctx context.Context, r *bytes.Reader, size int64) (bool, error) {
	return ColumnAllNull(ctx, r, size, "v")
}

// The probe's edge answers: a missing column, and the wrong leaf type.
func TestProbeEdges(t *testing.T) {
	data, err := NewWriter().WriteBlock([]types.Record{{"v": 1.0, "s": "x"}})
	if err != nil {
		t.Fatal(err)
	}

	if got, err := FloatColumnIntegral(context.Background(), bytes.NewReader(data), int64(len(data)), "absent"); err != nil || !got {
		t.Errorf("absent column: %v (%v), want true", got, err)
	}

	if _, err := FloatColumnIntegral(context.Background(), bytes.NewReader(data), int64(len(data)), "s"); err == nil {
		t.Error("string column: no error, want one")
	}

	if conflicts := NumericConflicts(
		[]types.ColumnInfo{{Name: "a", Type: types.ColumnTypeInt64}, {Name: "b", Type: types.ColumnTypeFloat64}},
		[]types.ColumnInfo{{Name: "a", Type: types.ColumnTypeFloat64}}); !slices.Equal(conflicts, []string{"a"}) {
		t.Errorf("conflicts = %v, want [a]", conflicts)
	}
}

// A block written with NumberColumnsKey is answered from its footer: no
// page is read, so even a canceled context gets the answer.
func TestProbeAnswersFromTheFooterWithoutAScan(t *testing.T) {
	data := streamed(t, []types.ColumnInfo{{Name: "v", Type: types.ColumnTypeFloat64, Nullable: true}}, 10, []types.Record{{"v": 1.0}, {"v": 2.0}})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := FloatColumnIntegral(canceled, bytes.NewReader(data), int64(len(data)), "v"); err != nil || !got {
		t.Fatalf("footer answer: %v (%v), want true with no scan", got, err)
	}
}

// R-N6: names fold as DuckDB folds them, ASCII letters only.
func TestFoldNameIsASCIIOnly(t *testing.T) {
	if FoldName("ID") != "id" || FoldName("É") == FoldName("é") || FoldName("Straße") != "straße" {
		t.Fatalf("FoldName: %q %q %q", FoldName("ID"), FoldName("É"), FoldName("Straße"))
	}
}
