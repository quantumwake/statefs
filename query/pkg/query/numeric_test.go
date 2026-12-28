package query

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
	accesspkg "github.com/quantumwake/statefs/query/pkg/access"
)

// writeBlock writes records with statefs' own block writer, the bytes a
// member seals.
func writeBlock(t *testing.T, dir, name string, records []types.Record) string {
	t.Helper()

	data, err := parquet.NewWriter().WriteBlock(records)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	return path
}

// blocksView writes one block per record set, rows numbered from 0 in
// order, and answers the view over them.
func blocksView(t *testing.T, blocks ...[]types.Record) *accesspkg.View {
	t.Helper()

	dir := t.TempDir()
	view := &accesspkg.View{}
	var start int64
	for i, records := range blocks {
		view.BlockFiles = append(view.BlockFiles, writeBlock(t, dir, "b"+string(rune('0'+i))+".parquet", records))
		end := start + int64(len(records)) - 1
		view.Blocks = append(view.Blocks, accesspkg.BlockRef{ID: "b", RowStart: start, RowEnd: end})
		start = end + 1
	}

	view.TailStart = start
	return view
}

// withTail adds a JSONL tail to view.
func withTail(t *testing.T, view *accesspkg.View, lines ...string) {
	t.Helper()

	view.TailFile = filepath.Join(t.TempDir(), "tail.jsonl")
	if err := os.WriteFile(view.TailFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// oldAndNewBlocks writes the mixed case: b0 as a block sealed before the
// fix (its integers rounded to float64 at write), b1 as one sealed after
// (int64, exact). The weird column name carries a double quote, so the
// CAST's identifier quoting is exercised.
func oldAndNewBlocks(t *testing.T, oldID float64) *accesspkg.View {
	t.Helper()

	return blocksView(t,
		[]types.Record{{"id": oldID, `we"ird`: float64(7), "f": 1.5}},
		[]types.Record{{"id": int64(9007199254740993), `we"ird`: int64(1234567890123456789), "f": 2.5}})
}

// runView runs the view the way executeLocked does (pinJSONStrings, then
// the view) and answers typeof(probe) of the first row and the rows of
// SELECT columns FROM rows ORDER BY f, each cell as text.
func runView(t *testing.T, preSQL []string, viewSQL string, plan castPlan, probe, columns string) (string, [][]string) {
	t.Helper()

	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	for _, stmt := range preSQL {
		if _, err := conn.ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	pinned, _, err := pinJSONStrings(context.Background(), conn, viewSQL, plan.tailTypes, plan.tailColumns, plan.tailNames, plan.nestedKeys)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := conn.ExecContext(context.Background(), pinned); err != nil {
		t.Fatalf("bind %s: %v", pinned, err)
	}

	var typ string
	if err := conn.QueryRowContext(context.Background(), "SELECT typeof("+probe+") FROM rows LIMIT 1").Scan(&typ); err != nil {
		t.Fatal(err)
	}

	rows, err := conn.QueryContext(context.Background(), "SELECT "+columns+" FROM rows ORDER BY f")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	names, _ := rows.Columns()
	var out [][]string
	for rows.Next() {
		cells := make([]sql.NullString, len(names))
		ptrs := make([]any, len(cells))
		for i := range cells {
			ptrs[i] = &cells[i]
		}

		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}

		row := make([]string, len(cells))
		for i, cell := range cells {
			row[i] = cell.String
		}

		out = append(out, row)
	}

	return typ, out
}

// both runs columns through the unfiltered and the filtered view of every
// row and checks both against want.
func both(t *testing.T, view *accesspkg.View, probe, columns, wantType string, want [][]string) {
	t.Helper()

	plan, err := planCasts(context.Background(), view.BlockFiles, view.TailFile)
	if err != nil {
		t.Fatal(err)
	}

	typ, got := runView(t, nil, bindViewSQL(view, plan), plan, probe, columns)
	if typ != wantType || !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("unfiltered: %s %v, want %s %v", typ, got, wantType, want)
	}

	var positions []int64
	for p := int64(0); p < int64(len(want)); p++ {
		positions = append(positions, p)
	}

	filtered, err := bindFilteredView(view, positions, t.TempDir(), plan)
	if err != nil {
		t.Fatal(err)
	}
	defer filtered.cleanup()

	typ, got = runView(t, filtered.preSQL, filtered.viewSQL, plan, probe, columns)
	if typ != wantType || !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("filtered: %s %v, want %s %v", typ, got, wantType, want)
	}
}

// The query service's leg of the defect: an old DOUBLE block and a new
// INT64 block of the same column. Without the cast, read_parquet's union
// is DOUBLE and the new block's 9007199254740993 answers as
// 9007199254740992. With it, the union is BIGINT and every value is the
// one stored.
func TestViewReadsOldDoubleAndNewIntegerBlocksAsBigint(t *testing.T) {
	view := oldAndNewBlocks(t, float64(5))
	both(t, view, "id", `id, "we""ird"`, "BIGINT",
		[][]string{{"5", "7"}, {"9007199254740993", "1234567890123456789"}})

	// The same files without the plan: the defect, for the record.
	typ, got := runView(t, nil, bindViewSQL(view, castPlan{}), castPlan{}, "id", "CAST(id AS VARCHAR)")
	if typ != "DOUBLE" || got[1][0] == "9007199254740993" {
		t.Errorf("without casts: %s %v, want DOUBLE and a rounded value", typ, got)
	}
}

// A real fraction in the old block, with safe integers: DOUBLE is exact
// for every value, so nothing is cast.
func TestViewKeepsDoubleWhenOldBlockHoldsAFraction(t *testing.T) {
	view := blocksView(t,
		[]types.Record{{"id": 0.5, "f": 1.0}},
		[]types.Record{{"id": int64(1 << 53), "f": 2.0}})
	both(t, view, "id", "CAST(id AS VARCHAR)", "DOUBLE", [][]string{{"0.5"}, {"9007199254740992.0"}})
}

// The v0.7.4 shape: the old block holds an id rounded at write time
// (1.2345678901234568e18), the new block exact ids. Every value is whole,
// so the column is BIGINT (numbers stay numbers): the new id is exact, and
// the old one keeps its numeric value, printed as an int64.
func TestViewReadsOldBigDoubleAndNewIntegerAsBigint(t *testing.T) {
	view := oldAndNewBlocks(t, float64(1234567890123456789))
	both(t, view, "id", "CAST(id AS VARCHAR)", "BIGINT", [][]string{{"1234567890123456768"}, {"9007199254740993"}})
}

// A fraction beside an integer with no exact float64: the column stays
// DOUBLE (numeric SQL keeps working) and that integer rounds, the one value
// change the rule allows, as at the member's own compaction.
func TestViewReadsFractionAndWideIntegerAsDouble(t *testing.T) {
	view := blocksView(t,
		[]types.Record{{"id": 0.5, "f": 1.0}},
		[]types.Record{{"id": int64(1<<60 + 1), "f": 2.0}})
	both(t, view, "id", "CAST(id AS VARCHAR)", "DOUBLE", [][]string{{"0.5"}, {"1.152921504606847e+18"}})
}

// M2: every block is an old DOUBLE block and the new integers are still
// in the tail. The tail counts as an integer source: the DOUBLE blocks are
// read as BIGINT and the tail's integer stays exact.
func TestViewReadsTailIntegersExactlyOverOldDoubleBlocks(t *testing.T) {
	view := blocksView(t, []types.Record{{"id": float64(5), "f": 1.0}})
	withTail(t, view, `{"id":1152921504606846977,"f":2.0}`)
	both(t, view, "id", "CAST(id AS VARCHAR)", "BIGINT", [][]string{{"5"}, {"1152921504606846977"}})
}

// A tail that holds an integer beyond 2^53 and a fraction in one column:
// numbers only, so DOUBLE, as the member's seal would store it.
func TestViewReadsTailWideIntegerAndFractionAsDouble(t *testing.T) {
	view := blocksView(t, []types.Record{{"id": int64(3), "f": 1.0}})
	withTail(t, view, `{"id":1152921504606846977,"f":2.0}`, `{"id":2.5,"f":3.0}`)
	both(t, view, "id", "CAST(id AS VARCHAR)", "DOUBLE", [][]string{{"3.0"}, {"1.152921504606847e+18"}, {"2.5"}})
}

// M3: one file holds "ID" and "id". DuckDB renames one of them, and a cast
// list naming both is a bind error, so the plan leaves that name alone and
// the query answers as main did.
func TestViewLeavesColumnsThatDifferOnlyInCase(t *testing.T) {
	view := blocksView(t,
		[]types.Record{{"ID": float64(5), "id": float64(1), "f": 1.0}},
		[]types.Record{{"ID": int64(1<<60 + 1), "id": int64(2), "f": 2.0}})
	plan, err := planCasts(context.Background(), view.BlockFiles, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(plan.files) != 0 {
		t.Fatalf("plan = %v, want no cast for a folded name with two columns", plan.files)
	}

	typ, got := runView(t, nil, bindViewSQL(view, plan), castPlan{}, "id", "CAST(id AS VARCHAR)")
	if typ == "" || len(got) != 2 {
		t.Fatalf("%s %v, want the query to answer", typ, got)
	}
}

// N1: "ID" in one block and "id" in another are one column to DuckDB, so
// they are one column to the plan.
func TestViewFoldsColumnNamesAcrossBlocks(t *testing.T) {
	view := blocksView(t,
		[]types.Record{{"ID": float64(5), "f": 1.0}},
		[]types.Record{{"id": int64(1<<60 + 1), "f": 2.0}})
	both(t, view, "id", "CAST(id AS VARCHAR)", "BIGINT", [][]string{{"5"}, {"1152921504606846977"}})
}

// P2: a record column named "position" or "file_row_number" no longer
// breaks the filtered view.
func TestFilteredViewWithPositionAndFileRowNumberColumns(t *testing.T) {
	view := blocksView(t,
		[]types.Record{{"position": "p0", "file_row_number": int64(70), "f": 1.0}, {"position": "p1", "file_row_number": int64(71), "f": 2.0}},
		[]types.Record{{"position": "p2", "f": 3.0}})
	withTail(t, view, `{"position":"p3","f":4.0}`)
	both(t, view, "position", "position, CAST(file_row_number AS VARCHAR)", "VARCHAR",
		[][]string{{"p0", "70"}, {"p1", "71"}, {"p2", ""}, {"p3", ""}})

	filtered, err := bindFilteredView(view, []int64{1, 3}, t.TempDir(), castPlan{rowNumbered: map[string]bool{view.BlockFiles[0]: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer filtered.cleanup()

	_, got := runView(t, filtered.preSQL, filtered.viewSQL, castPlan{}, "position", "position")
	if !slices.EqualFunc(got, [][]string{{"p1"}, {"p3"}}, slices.Equal) {
		t.Errorf("positions 1 and 3 = %v, want p1 p3", got)
	}
}

// P3: the tail writes a whole float64 outside int64 in exponent form, so
// DuckDB reads it as a DOUBLE instead of failing on the integer literal.
func TestTailRecordWritesHugeWholeFloatsWithAnExponent(t *testing.T) {
	rec := types.Record{"h": 1e19, "n": -1e19, "k": float64(3), "i": int64(math.MaxInt64)}
	line, err := json.Marshal(tailRecord(rec))
	if err != nil {
		t.Fatal(err)
	}

	if rec["h"] != 1e19 {
		t.Fatal("tailRecord changed its argument")
	}

	view := blocksView(t, []types.Record{{"f": 0.0}})
	withTail(t, view, strings.Replace(string(line), "{", `{"f":1.0,`, 1))
	_, got := runView(t, nil, bindViewSQL(view, castPlan{}), castPlan{}, "h", "CAST(h AS VARCHAR), CAST(n AS VARCHAR), CAST(k AS VARCHAR), CAST(i AS VARCHAR)")
	if len(got) != 2 || got[1][0] != "1e+19" || got[1][1] != "-1e+19" || got[1][2] != "3" || got[1][3] != "9223372036854775807" {
		t.Errorf("tail read back %v (line %s)", got, line)
	}
}

// N5 (4): the cache key holds the file's mtime, so a file rewritten at
// the same path with the same SIZE is read again. The old block is written
// by DuckDB (no statefs footer key, so the answer comes from a scan, and a
// cached scan answer is what must be dropped).
func TestCastPlanCacheDropsARewrittenFile(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.parquet")
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	write := func(value string) os.FileInfo {
		if _, err := db.Exec("COPY (SELECT " + value + "::DOUBLE AS id, 1.0::DOUBLE AS f) TO '" + escapeLit(old) + "' (FORMAT parquet)"); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(old)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}

	before := write("5")
	view := blocksView(t, []types.Record{{"id": int64(1<<60 + 1), "f": 2.0}})
	files := []string{old, view.BlockFiles[0]}
	plan, err := planCasts(context.Background(), files, "")
	if err != nil || len(plan.castsOf(old)) != 1 || plan.castsOf(old)[0].to != "BIGINT" {
		t.Fatalf("plan = %v (%v), want id read as BIGINT", plan.files, err)
	}

	after := write("0.5")
	if after.Size() != before.Size() {
		t.Skipf("the rewrite changed the size (%d → %d); the test needs the same size", before.Size(), after.Size())
	}

	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(old, later, later); err != nil {
		t.Fatal(err)
	}

	plan, err = planCasts(context.Background(), files, "")
	if err != nil {
		t.Fatal(err)
	}

	for _, cast := range plan.castsOf(old) {
		if cast.to == "BIGINT" {
			t.Fatalf("plan = %v: a cached answer survived the rewrite (id now holds 0.5)", plan.files)
		}
	}
}

// The service's locked execution, the COPY and the read-back included: a
// query over the old and the new block answers the new integer exactly.
func TestQueryAnswersBigIntegersExactlyAcrossOldAndNewBlocks(t *testing.T) {
	view := oldAndNewBlocks(t, float64(5))
	plan := viewCastPlan(context.Background(), view)
	svc := &Service{MaxRows: 10, MaxResultBytes: 1 << 20}
	out, err := svc.executeLocked(context.Background(), execution{
		allowedDir: filepath.Dir(view.BlockFiles[0]),
		readable:   view.BlockFiles,
		viewSQL:    bindViewSQL(view, plan),
		tailTypes:  plan.tailTypes,
		userSQL:    "SELECT id FROM rows ORDER BY f",
		started:    time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := json.Marshal(resultRows(t, out))
	if err != nil {
		t.Fatal(err)
	}

	if string(encoded) != "[[5],[9007199254740993]]" {
		t.Fatalf("rows = %s, want [[5],[9007199254740993]]", encoded)
	}
}

// A block written with this release's writer answers the plan from its
// footer: the same plan comes back with the probe's scan made impossible
// (the column's pages are not read).
func TestCastPlanUsesTheFooterAnswer(t *testing.T) {
	view := oldAndNewBlocks(t, float64(5))
	key, _, err := footerSchema(view.BlockFiles[0])
	if err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(view.BlockFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	whole, err := parquet.FloatColumnIntegral(canceled, f, key.size, "id")
	if err != nil || !whole {
		t.Fatalf("footer answer = %v (%v), want true with no scan (a scan would see the canceled context)", whole, err)
	}
}

// What SDKTail records while it writes the tail is what a read of the file
// answers, so the plan is the same either way.
func TestTailKindsRecordedEqualTailKindsRead(t *testing.T) {
	records := []types.Record{
		{"id": int64(1<<60 + 1), "f": 2.5, "s": "x", "b": true, "n": nil, "h": 1e19},
		{"id": int64(7), "f": 0.25, "o": map[string]any{"a": 1}},
	}

	recorded := tailKindSet{}
	var lines []string
	for _, rec := range records {
		recorded.observe(rec)
		line, err := json.Marshal(tailRecord(rec))
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(line))
	}

	view := &accesspkg.View{}
	withTail(t, view, lines...)
	read, err := tailKinds(view.TailFile)
	if err != nil {
		t.Fatal(err)
	}

	for name, kind := range recorded {
		got := read[name]
		if kind.seen != got.seen || kind.numbers != got.numbers || kind.realInts != got.realInts ||
			kind.inexact != got.inexact || kind.fractional != got.fractional || kind.strings != got.strings ||
			kind.texts != got.texts || kind.objects != got.objects || kind.bools != got.bools ||
			kind.written != got.written || kind.nested != got.nested {
			t.Errorf("%s: recorded %+v, read %+v", name, kind, got)
		}
	}

	rememberTailKinds(view.TailFile, recorded)
	if again, _ := tailKinds(view.TailFile); len(again) != len(recorded) {
		t.Errorf("recorded kinds not used: %+v", again)
	}
}

// mixedBlocks writes one block per value of column id, with f ordering
// the rows.
func mixedBlocks(t *testing.T, blocks ...[]any) *accesspkg.View {
	t.Helper()

	var sets [][]types.Record
	f := 1.0
	for _, values := range blocks {
		records := make([]types.Record, len(values))
		for i, value := range values {
			records[i] = types.Record{"id": value, "f": f}
			f++
		}
		sets = append(sets, records)
	}

	return blocksView(t, sets...)
}

// R-B1, R-D3 and the string rule: a column that holds any string is
// VARCHAR. Every other block (DOUBLE, BIGINT, BOOLEAN, JSON) is read as
// each value's JSON text, and the tail column as VARCHAR, so the query
// answers, string SQL works, and the string "7" stays the string "7".
func TestViewReadsEveryKindBesideAStringAsText(t *testing.T) {
	view := mixedBlocks(t,
		[]any{"str", "7"},       // VARCHAR
		[]any{int64(10), true},  // JSON (a number beside a bool)
		[]any{2.5},              // DOUBLE
		[]any{int64(1<<60 + 1)}, // BIGINT
		[]any{false},            // BOOLEAN
		[]any{`{"a":1}`})        // VARCHAR holding JSON text
	withTail(t, view, `{"id":"tail","f":20.0}`, `{"id":8,"f":21.0}`)
	both(t, view, "id", "id", "VARCHAR", [][]string{
		{"str"}, {"7"}, {"10"}, {"true"}, {"2.5"}, {"1152921504606846977"}, {"false"}, {`{"a":1}`}, {"tail"}, {"8"},
	})

	plan, err := planCasts(context.Background(), view.BlockFiles, view.TailFile)
	if err != nil {
		t.Fatal(err)
	}

	_, got := runView(t, nil, bindViewSQL(view, plan), plan, "id",
		"CAST(count(*) AS VARCHAR) FROM rows WHERE id = 'str' OR id IN ('7', 'tail') OR id LIKE 'tr%' --")
	if len(got) != 1 || got[0][0] != "4" {
		t.Fatalf("string SQL answered %v, want 4 rows (str, 7, tail, true)", got)
	}
}

// T-N7 (mutation 14): a string block and a number block, with no JSON
// block, are planned too: the number block is read as text.
// The text is the value's JSON (to_json), as the member's writer stores
// it: 1e-7 and NaN, where DuckDB's own cast writes 1e-07 and nan.
func TestViewReadsANumberBlockBesideAStringBlockAsText(t *testing.T) {
	view := mixedBlocks(t, []any{"a", "b"}, []any{int64(7)}, []any{1e-7, math.NaN()})
	both(t, view, "id", "id", "VARCHAR", [][]string{{"a"}, {"b"}, {"7"}, {"1e-7"}, {"NaN"}})
}

// A mix with no string: JSON. Every non-JSON block is read with to_json,
// and the tail column as JSON.
func TestViewReadsANumberAndBoolMixAsJSON(t *testing.T) {
	view := mixedBlocks(t,
		[]any{int64(10), true},  // JSON
		[]any{2.5},              // DOUBLE
		[]any{int64(1<<60 + 1)}, // BIGINT
		[]any{false})            // BOOLEAN
	withTail(t, view, `{"id":true,"f":20.0}`, `{"id":8,"f":21.0}`)
	both(t, view, "id", "CAST(id AS VARCHAR)", "JSON", [][]string{
		{"10"}, {"true"}, {"2.5"}, {"1152921504606846977"}, {"false"}, {"true"}, {"8"},
	})
}

// T-B1: an object or array column (parley's record shape: content, an
// object; tags, a list of strings) answers as main does whether or not
// the tail holds a row. A block stores such a value as its JSON text; the
// tail holds the object itself; they are one kind, so DuckDB's own union
// runs, and JSON paths, len and list_contains work on every row.
func TestViewKeepsObjectAndArrayColumnsWithATailRow(t *testing.T) {
	view := blocksView(t,
		[]types.Record{
			{"content": map[string]any{"text": "hello"}, "tags": []any{"a"}, "f": 1.0},
			{"content": map[string]any{"text": "two"}, "tags": []any{}, "f": 2.0},
		})
	withTail(t, view, `{"content":{"text":"bye"},"tags":["a","b"],"f":3.0}`)

	plan, err := planCasts(context.Background(), view.BlockFiles, view.TailFile)
	if err != nil || len(plan.files) != 0 || plan.tailTypes["content"] != "" || plan.tailTypes["tags"] != "" {
		t.Fatalf("plan = %+v (%v), want no pin on the object columns", plan, err)
	}

	_, got := runView(t, nil, bindViewSQL(view, plan), plan, "content",
		"content->>'text', CAST(len(tags) AS VARCHAR), CAST(list_contains(tags, 'a') AS VARCHAR)")
	want := [][]string{{"hello", "1", "true"}, {"two", "0", "false"}, {"bye", "2", "true"}}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("answered %v, want %v", got, want)
	}

	filtered, err := bindFilteredView(view, []int64{0, 2}, t.TempDir(), plan)
	if err != nil {
		t.Fatal(err)
	}
	defer filtered.cleanup()

	_, got = runView(t, filtered.preSQL, filtered.viewSQL, plan, "content", "content->>'text'")
	if !slices.EqualFunc(got, [][]string{{"hello"}, {"bye"}}, slices.Equal) {
		t.Fatalf("filtered answered %v", got)
	}
}

// T-N2: a numbers column whose tail rows hold only nulls stays numeric
// (DuckDB would type the all-null tail column JSON).
func TestViewKeepsANumberColumnWithAnAllNullTail(t *testing.T) {
	view := mixedBlocks(t, []any{2.5, 3.5})
	withTail(t, view, `{"id":null,"f":9.0}`)
	both(t, view, "id", "CAST(id AS VARCHAR)", "DOUBLE", [][]string{{"2.5"}, {"3.5"}, {""}})
}

// T-N3: an all-null VARCHAR block and an all-null tail beside BOOLEAN
// blocks stay BOOLEAN.
func TestViewKeepsABoolColumnWithAllNullSources(t *testing.T) {
	view := blocksView(t, []types.Record{{"id": nil, "f": 1.0}}, []types.Record{{"id": true, "f": 2.0}})
	withTail(t, view, `{"id":null,"f":9.0}`)
	both(t, view, "id", "CAST(id AS VARCHAR)", "BOOLEAN", [][]string{{""}, {"true"}, {""}})
}

// T-N1: the tail pin folds names as the plan does (ASCII): "É" is not
// "é" to DuckDB. A mixed "É" column with a string in the tail answers, and
// a number "É" column whose tail rows are null stays DOUBLE (the pin is
// what keeps it from JSON).
func TestViewPinsANonASCIITailColumn(t *testing.T) {
	view := blocksView(t, []types.Record{{"É": int64(7), "f": 1.0}})
	withTail(t, view, `{"É":"x","f":2.0}`)
	both(t, view, `"É"`, `"É"`, "VARCHAR", [][]string{{"7"}, {"x"}})

	view = blocksView(t, []types.Record{{"É": 2.5, "f": 1.0}})
	withTail(t, view, `{"É":null,"f":2.0}`)
	both(t, view, `"É"`, `CAST("É" AS VARCHAR)`, "DOUBLE", [][]string{{"2.5"}, {""}})
}

// R-B1: a VARCHAR block and a string tail alone stay VARCHAR (no JSON).
func TestViewLeavesStringsAlone(t *testing.T) {
	view := mixedBlocks(t, []any{"str", "7"})
	withTail(t, view, `{"id":"tail","f":9.0}`)
	both(t, view, "id", "id", "VARCHAR", [][]string{{"str"}, {"7"}, {"tail"}})
}

// R-B2: blocks written from float64 values beyond 2^53 (nanosecond
// timestamps), and a tail written the way SDKTail writes it from rows the
// Go client read: the member writes the float64 1.785086675490693e18 as
// 1785086675490693000, and the client reads that as an int64. That value
// is a float64's, so the column stays DOUBLE and numeric SQL works whether
// the tail holds a row or not.
func TestViewKeepsADoubleColumnWhenTheTailHoldsFloatSpelledIntegers(t *testing.T) {
	view := mixedBlocks(t, []any{1.785086675490691e18, 200.0}, []any{1.785086675490692e18})
	wire, err := json.Marshal(map[string]any{"id": 1.785086675490693e18, "f": 9.0})
	if err != nil {
		t.Fatal(err)
	}

	read, err := types.DecodeRecord(wire) // the Go client's read: an int64
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := read["id"].(int64); !ok {
		t.Fatalf("the client read %T, the case needs an int64", read["id"])
	}

	recorded := tailKindSet{}
	recorded.observe(read)
	line, _ := json.Marshal(tailRecord(read))
	withTail(t, view, string(line))
	rememberTailKinds(view.TailFile, recorded)
	plan, err := planCasts(context.Background(), view.BlockFiles, view.TailFile)
	if err != nil || len(plan.files) != 0 || plan.tailTypes["id"] != "DOUBLE" {
		t.Fatalf("plan = %+v (%v), want the tail read as DOUBLE", plan, err)
	}

	typ, got := runView(t, nil, bindViewSQL(view, plan), plan, "id", "CAST(count(*) AS VARCHAR), CAST(max(id) AS VARCHAR) FROM rows WHERE id > 1000 --")
	if typ != "DOUBLE" || len(got) != 1 || got[0][0] != "3" || got[0][1] != "1.785086675490693e+18" {
		t.Fatalf("%s %v, want DOUBLE, 3 rows over 1000, max 1.785086675490693e+18", typ, got)
	}
}

// A VARCHAR block whose column holds only nulls does not make a number
// column VARCHAR: it is cast to the number type.
func TestViewCastsAnAllNullVarcharBlockToTheNumberType(t *testing.T) {
	view := blocksView(t,
		[]types.Record{{"id": nil, "f": 1.0}},
		[]types.Record{{"id": int64(1<<60 + 1), "f": 2.0}})
	both(t, view, "id", "CAST(id AS VARCHAR)", "BIGINT", [][]string{{""}, {"1152921504606846977"}})
}

// R-M1: a JSON column's integer beyond 2^53 comes back exact from the
// service's result path, as raw JSON (go-duckdb would decode it to a
// float64 and round it).
func TestQueryAnswersAJSONColumnWithItsDigits(t *testing.T) {
	view := mixedBlocks(t, []any{int64(1<<60 + 1), true, 2.5})
	plan := viewCastPlan(context.Background(), view)
	svc := &Service{MaxRows: 10, MaxResultBytes: 1 << 20}
	out, err := svc.executeLocked(context.Background(), execution{
		allowedDir: filepath.Dir(view.BlockFiles[0]),
		readable:   view.BlockFiles,
		viewSQL:    bindViewSQL(view, plan),
		tailTypes:  plan.tailTypes,
		userSQL:    "SELECT id FROM rows ORDER BY f",
		started:    time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := json.Marshal(resultRows(t, out))
	if err != nil {
		t.Fatal(err)
	}

	if string(encoded) != `[[1152921504606846977],[true],[2.5]]` {
		t.Fatalf("rows = %s, want the JSON values with every digit", encoded)
	}
}

// R-L1: a record column named like the filtered view's helper column gets
// a helper of another name, and the filtered view answers.
func TestFilteredViewWithAColumnNamedLikeTheHelper(t *testing.T) {
	view := blocksView(t, []types.Record{{"__STATEFS_POSITION": "p0", "f": 1.0}, {"__statefs_position_": "p1", "f": 2.0}})
	withTail(t, view, `{"__statefs_position":"p2","f":3.0}`)
	plan, err := planCasts(context.Background(), view.BlockFiles, view.TailFile)
	if err != nil || plan.positionName() != "__statefs_position__" {
		t.Fatalf("helper = %q (%v), want __statefs_position__", plan.positionName(), err)
	}

	filtered, err := bindFilteredView(view, []int64{0, 2}, t.TempDir(), plan)
	if err != nil {
		t.Fatal(err)
	}
	defer filtered.cleanup()

	_, got := runView(t, filtered.preSQL, filtered.viewSQL, castPlan{}, "f", "CAST(f AS VARCHAR)")
	if !slices.EqualFunc(got, [][]string{{"1.0"}, {"3.0"}}, slices.Equal) {
		t.Fatalf("rows = %v, want positions 0 and 2", got)
	}
}

// T-N5: the query plan logs a column that DuckDB reads as DOUBLE with an
// integer beyond 2^53 in it (the rounding the seal and compaction log).
func TestPlanLogsARoundingColumn(t *testing.T) {
	var logged bytes.Buffer
	ctx := withLogger(context.Background(), slog.New(slog.NewTextHandler(&logged, nil)))
	view := mixedBlocks(t, []any{0.5}, []any{int64(1<<60 + 1)})
	if _, err := planCasts(ctx, view.BlockFiles, ""); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(logged.String(), "rounds those integers") {
		t.Fatalf("log = %q, want the rounding warning", logged.String())
	}

	logged.Reset()
	view = mixedBlocks(t, []any{0.5}, []any{int64(1 << 52)})
	if _, err := planCasts(ctx, view.BlockFiles, ""); err != nil || logged.Len() != 0 {
		t.Fatalf("log = %q (%v), want nothing for integers a float64 holds", logged.String(), err)
	}
}

// stringBlocks writes n blocks of columns string columns each, and a tail
// row that holds them all: parley's shape (every column a string).
func stringBlocks(t testing.TB, dir string, n, columns int) ([]string, string) {
	t.Helper()

	var files []string
	for b := 0; b < n; b++ {
		rec := types.Record{}
		for c := 0; c < columns; c++ {
			rec[fmt.Sprintf("c%d", c)] = fmt.Sprintf("v%d-%d", b, c)
		}

		data, err := parquet.NewWriter().WriteBlock([]types.Record{rec})
		if err != nil {
			t.Fatal(err)
		}

		file := filepath.Join(dir, fmt.Sprintf("b%d.parquet", b))
		if err := os.WriteFile(file, data, 0o644); err != nil {
			t.Fatal(err)
		}

		files = append(files, file)
	}

	tail := map[string]any{}
	for c := 0; c < columns; c++ {
		tail[fmt.Sprintf("c%d", c)] = "tail"
	}

	line, _ := json.Marshal(tail)
	tailFile := filepath.Join(dir, "tail.jsonl")
	if err := os.WriteFile(tailFile, append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	return files, tailFile
}

// Q-M1: a namespace of string columns with a tail row opens no block file
// to plan: the plan never probes a column of strings only.
func TestPlanOpensNoBlockForStringColumns(t *testing.T) {
	files, tailFile := stringBlocks(t, t.TempDir(), 40, 12)
	before := probeOpens.Load()
	plan, err := planCasts(context.Background(), files, tailFile)
	if err != nil || len(plan.files) != 0 || len(plan.tailTypes) != 0 {
		t.Fatalf("plan = %+v (%v), want none", plan, err)
	}

	if opened := probeOpens.Load() - before; opened != 0 {
		t.Fatalf("the plan opened %d block files for string columns, want 0", opened)
	}
}

// BenchmarkPlanCastsStringColumnsWithTail is Q-M1's case at scale: 200
// blocks of 12 string columns and a tail row, planned cold each time. It
// fails if the plan opens a block file.
func BenchmarkPlanCastsStringColumnsWithTail(b *testing.B) {
	files, tailFile := stringBlocks(b, b.TempDir(), 200, 12)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		numericCache.Lock()
		clear(numericCache.schemas)
		clear(numericCache.answers)
		numericCache.Unlock()
		before := probeOpens.Load()
		if _, err := planCasts(context.Background(), files, tailFile); err != nil {
			b.Fatal(err)
		}

		if opened := probeOpens.Load() - before; opened != 0 {
			b.Fatalf("the plan opened %d block files for string columns, want 0", opened)
		}
	}
}

// Q-D1: a string column whose tail rows hold only nulls is read as
// VARCHAR (DuckDB would type the tail column JSON and parse every string).
func TestViewKeepsAStringColumnWithAnAllNullTail(t *testing.T) {
	view := mixedBlocks(t, []any{"a", "b"})
	withTail(t, view, `{"id":null,"f":9.0}`)
	both(t, view, "id", "id", "VARCHAR", [][]string{{"a"}, {"b"}, {""}})
}

// Q-D2: a string column whose tail holds a string and an object is read
// as VARCHAR, the object as its JSON text.
func TestViewReadsAStringAndAnObjectInTheTailAsText(t *testing.T) {
	view := mixedBlocks(t, []any{"a", "b"})
	withTail(t, view, `{"id":"c","f":9.0}`, `{"id":{"b":1,"a":"x"},"f":10.0}`)
	plan, err := planCasts(context.Background(), view.BlockFiles, view.TailFile)
	if err != nil || plan.tailTypes["id"] != "VARCHAR" {
		t.Fatalf("plan = %+v (%v), want the tail pinned VARCHAR", plan, err)
	}

	_, got := runView(t, nil, bindViewSQL(view, plan), plan, "id", "id")
	if len(got) != 4 || got[2][0] != "c" || !strings.Contains(got[3][0], `"a":"x"`) {
		t.Fatalf("answered %v, want a, b, c and the object's text", got)
	}
}

// Q-D3: the plan's text for a number block is the seal's text: Go's JSON
// form (7, not 7.0; 1e+21; 0.000001; -0), and the same for a JSON block's
// numbers. Checked against the member's own writer: the same values sealed
// into a string column.
func TestViewTextOfNumbersIsTheSealsText(t *testing.T) {
	values := []any{7.0, 1766180000123.0, 2.5, 1e20, 1e21, 1.5e-7, 0.000001, math.Copysign(0, -1), 1.2345678901234568e18, math.NaN(), math.Inf(-1)}
	sealed := make([]types.Record, 0, len(values)+1)
	for _, value := range values {
		sealed = append(sealed, types.Record{"v": value})
	}
	sealed = append(sealed, types.Record{"v": "s"})

	data, err := parquet.NewWriter().WriteBlock(sealed)
	if err != nil {
		t.Fatal(err)
	}

	rows, err := parquet.NewReader().ReadBlock(data, 0, 100)
	if err != nil {
		t.Fatal(err)
	}

	var want [][]string
	for _, row := range rows[:len(values)] {
		want = append(want, []string{row["v"].(string)})
	}
	want = append(want, []string{"s"})

	view := mixedBlocks(t, values, []any{"s"})
	both(t, view, "id", "id", "VARCHAR", want)

	// A JSON block's numbers, beside a string block.
	view = mixedBlocks(t, []any{5.0, 2.5, true, int64(1<<60 + 1)}, []any{"s"})
	both(t, view, "id", "id", "VARCHAR", [][]string{{"5"}, {"2.5"}, {"true"}, {"1152921504606846977"}, {"s"}})
}

// T-N7 V07: a tail object beside number blocks is a string mix: the
// number blocks are read as text and the tail as VARCHAR.
func TestViewReadsNumberBlocksBesideATailObjectAsText(t *testing.T) {
	view := mixedBlocks(t, []any{int64(7), 2.5})
	withTail(t, view, `{"id":{"a":1},"f":9.0}`)
	both(t, view, "id", "id", "VARCHAR", [][]string{{"7"}, {"2.5"}, {`{"a":1}`}})
}

// T-N7 V20: a bool in the tail beside string blocks is a string mix.
func TestViewReadsATailBoolBesideStringsAsText(t *testing.T) {
	view := mixedBlocks(t, []any{"a"})
	withTail(t, view, `{"id":true,"f":9.0}`)
	plan, err := planCasts(context.Background(), view.BlockFiles, view.TailFile)
	if err != nil || plan.tailTypes["id"] != "VARCHAR" {
		t.Fatalf("plan = %+v (%v), want the tail pinned VARCHAR", plan, err)
	}

	both(t, view, "id", "id", "VARCHAR", [][]string{{"a"}, {"true"}})
}

// T-N7 V24: a bool block beside a number block, with no JSON block, is a
// mix with no string: JSON, so true stays true (DuckDB's own union would
// read it as 1).
func TestViewReadsABoolBlockBesideANumberBlockAsJSON(t *testing.T) {
	view := mixedBlocks(t, []any{true}, []any{int64(5)})
	both(t, view, "id", "CAST(id AS VARCHAR)", "JSON", [][]string{{"true"}, {"5"}})
}

// W04: a string block, a number block and a tail that holds the column
// only as nulls: the string mix pins the tail VARCHAR (DuckDB would type
// the null-only tail column JSON and parse every string).
func TestViewReadsAStringMixWithAnAllNullTail(t *testing.T) {
	view := mixedBlocks(t, []any{"a"}, []any{int64(7)})
	withTail(t, view, `{"id":null,"f":9.0}`)
	both(t, view, "id", "id", "VARCHAR", [][]string{{"a"}, {"7"}, {""}})
}

// W10: NaN and the infinities of a JSON block, read beside a string
// block, are the text the seal writes (NaN, +Inf, -Inf), with no quotes.
func TestViewReadsSpecialFloatsOfAJSONBlockAsText(t *testing.T) {
	view := mixedBlocks(t, []any{math.NaN(), math.Inf(1), math.Inf(-1), true}, []any{"s"})
	both(t, view, "id", "id", "VARCHAR", [][]string{{"NaN"}, {"+Inf"}, {"-Inf"}, {"true"}, {"s"}})
}
