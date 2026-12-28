package query

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
	accesspkg "github.com/quantumwake/statefs/query/pkg/access"
)

// duckdbJSONSampleRows is the documented JSON sample. On the DuckDB this
// module pins (1.3.2) the type of a file also stops at the first read
// buffer, which is about 8 MiB. A short file is typed from the whole file.
// The rows below pass both limits: more than the documented sample, and a
// prefix larger than that buffer. The files are already local. That is the
// read after a block-cache miss and after a block-cache hit.
const duckdbJSONSampleRows = 20480

// TestViewKeepsAFractionAndAColumnPastTheJSONSample is the wrong sum.
// A long run of whole numbers, then a fraction, and a column that starts
// on the fraction rows. The sum, the late column, and the row count are
// checked with a sealed block and with the tail alone, on a cold schema
// cache and a warm one, and through the filtered view.
func TestViewKeepsAFractionAndAColumnPastTheJSONSample(t *testing.T) {
	const (
		blockRows = 2
		whole     = duckdbJSONSampleRows + 520
		fracs     = 4
		// Each tail row is wide enough that the whole-number prefix is past
		// the first read buffer. A one-line row is not.
		padWidth = 450
	)
	view := fractionPastSample(t, blockRows, whole, fracs, padWidth)
	wantSum := float64(blockRows+whole) + float64(fracs)*0.5
	wantRows := blockRows + whole + fracs

	clearNumericCache()
	assertFractionSum(t, "cold", view, wantSum, wantRows, fracs, true)
	assertFractionSum(t, "warm", view, wantSum, wantRows, fracs, true)

	tailOnly := &accesspkg.View{TailFile: view.TailFile, TailStart: 0}
	clearNumericCache()
	assertFractionSum(t, "tail", tailOnly, float64(whole)+float64(fracs)*0.5, whole+fracs, fracs, false)
}

// fractionPastSample writes a sealed block of whole scores and a tail whose
// first rows are whole scores. The fraction, and the column note, start
// after DuckDB's JSON sample. Kinds are recorded the way SDKTail records them.
func fractionPastSample(t *testing.T, blockRows, whole, fracs, padWidth int) *accesspkg.View {
	t.Helper()

	block := make([]types.Record, blockRows)
	for i := range block {
		block[i] = types.Record{"score": int64(1)}
	}

	view := blocksView(t, block)
	pad := strings.Repeat("p", padWidth)
	var b strings.Builder
	kinds := tailKindSet{}
	wholeLine := "{\"score\":1,\"pad\":\"" + pad + "\"}\n"
	fracLine := "{\"score\":0.5,\"note\":\"x\",\"pad\":\"" + pad + "\"}\n"
	for i := 0; i < whole; i++ {
		rec := types.Record{"score": int64(1), "pad": pad}
		kinds.observe(rec)
		b.WriteString(wholeLine)
	}

	for i := 0; i < fracs; i++ {
		rec := types.Record{"score": 0.5, "note": "x", "pad": pad}
		kinds.observe(rec)
		b.WriteString(fracLine)
	}

	view.TailFile = filepath.Join(t.TempDir(), "tail.jsonl")
	if err := os.WriteFile(view.TailFile, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	rememberTailKinds(view.TailFile, kinds)
	return view
}

func assertFractionSum(t *testing.T, name string, view *accesspkg.View, wantSum float64, wantRows, wantNotes int, filtered bool) {
	t.Helper()

	plan, err := planCasts(context.Background(), view.BlockFiles, view.TailFile)
	if err != nil {
		t.Fatal(err)
	}

	gotSum, gotRows, gotNotes, typ := readFractionSum(t, nil, bindViewSQL(view, plan), plan)
	if typ != "DOUBLE" || gotRows != wantRows || gotNotes != wantNotes || !near(gotSum, wantSum) {
		t.Errorf("%s unfiltered: type %s sum %v rows %d notes %d, want DOUBLE sum %v rows %d notes %d",
			name, typ, gotSum, gotRows, gotNotes, wantSum, wantRows, wantNotes)
	}

	if !filtered {
		return
	}

	positions := make([]int64, wantRows)
	for i := range positions {
		positions[i] = int64(i)
	}

	narrowed, err := bindFilteredView(view, positions, t.TempDir(), plan)
	if err != nil {
		t.Fatal(err)
	}
	defer narrowed.cleanup()

	gotSum, gotRows, gotNotes, typ = readFractionSum(t, narrowed.preSQL, narrowed.viewSQL, plan)
	if typ != "DOUBLE" || gotRows != wantRows || gotNotes != wantNotes || !near(gotSum, wantSum) {
		t.Errorf("%s filtered: type %s sum %v rows %d notes %d, want DOUBLE sum %v rows %d notes %d",
			name, typ, gotSum, gotRows, gotNotes, wantSum, wantRows, wantNotes)
	}
}

func readFractionSum(t *testing.T, preSQL []string, viewSQL string, plan castPlan) (float64, int, int, string) {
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
	if err := conn.QueryRowContext(context.Background(), "SELECT typeof(score) FROM rows LIMIT 1").Scan(&typ); err != nil {
		t.Fatal(err)
	}

	var sumText, rowsText string
	err = conn.QueryRowContext(context.Background(),
		"SELECT CAST(sum(score) AS VARCHAR), CAST(count(*) AS VARCHAR) FROM rows").
		Scan(&sumText, &rowsText)
	if err != nil {
		t.Fatalf("sum query (%s): %v", pinned, err)
	}

	var notesText string
	err = conn.QueryRowContext(context.Background(), "SELECT CAST(count(note) AS VARCHAR) FROM rows").Scan(&notesText)
	if err != nil {
		notesText = "-1"
	}

	sum, err := strconv.ParseFloat(sumText, 64)
	if err != nil {
		t.Fatal(err)
	}

	rows, err := strconv.Atoi(rowsText)
	if err != nil {
		t.Fatal(err)
	}

	notes, err := strconv.Atoi(notesText)
	if err != nil {
		t.Fatal(err)
	}

	return sum, rows, notes, typ
}

func near(got, want float64) bool {
	diff := got - want
	if diff < 0 {
		diff = -diff
	}

	return diff < 1e-6
}

func clearNumericCache() {
	numericCache.Lock()
	clear(numericCache.schemas)
	clear(numericCache.answers)
	numericCache.Unlock()
}

// shapeCase is one late shape in a tail whose first rows are past the JSON
// reader's first buffer. expr's argument is how many rows before the late
// rows this mode reads. want is the same text in every mode.
type shapeCase struct {
	name        string
	early, late types.Record
	expr        func(earlyRows int) string
	want        string
}

func lateShapeCases() []shapeCase {
	return []shapeCase{
		{"late lower-case column", types.Record{"a": 1}, types.Record{"a": 1, "note": "x"},
			func(int) string { return "CAST(count(note) AS VARCHAR)" }, "4"},
		{"late CamelCase column", types.Record{"a": 1}, types.Record{"a": 1, "NewText": "x"},
			func(int) string { return "CAST(count(NewText) AS VARCHAR)" }, "4"},
		{"late CamelCase number", types.Record{"a": 1}, types.Record{"a": 1, "NewScore": 0.5},
			func(int) string { return "CAST(sum(NewScore) AS VARCHAR)" }, "2.0"},
		{"late object column", types.Record{"a": 1}, types.Record{"a": 1, "obj": map[string]any{"k": 1}},
			func(int) string { return "CAST(count(obj) AS VARCHAR)" }, "4"},
		{"late field in an object", types.Record{"o": map[string]any{"k": 1}}, types.Record{"o": map[string]any{"k": 1, "z": "x"}},
			func(int) string { return "CAST(count(json_extract_string(to_json(o), '$.z')) AS VARCHAR)" }, "4"},
		{"late fraction in an object", types.Record{"o": map[string]any{"k": 1}}, types.Record{"o": map[string]any{"k": 0.5}},
			func(n int) string {
				return fmt.Sprintf("CAST(sum(CAST(json_extract_string(to_json(o), '$.k') AS DOUBLE)) - %d AS VARCHAR)", n)
			}, "2.0"},
		{"late fraction in a list", types.Record{"l": []any{1}}, types.Record{"l": []any{0.5}},
			func(int) string {
				return "CAST(count(*) FILTER (json_extract_string(to_json(l), '$[0]') = '0.5') AS VARCHAR)"
			}, "4"},
		{"late text in a number column", types.Record{"a": 1}, types.Record{"a": "x"},
			func(int) string { return "CAST(count(*) FILTER (CAST(a AS VARCHAR) = 'x') AS VARCHAR)" }, "4"},
		{"late text after dates", types.Record{"d": "2026-01-01"}, types.Record{"d": "hello"},
			func(int) string { return "CAST(count(*) FILTER (d = 'hello') AS VARCHAR)" }, "4"},
		{"late number after nulls", types.Record{"n": nil}, types.Record{"n": 0.5},
			func(int) string { return "CAST(sum(n) AS VARCHAR)" }, "2.0"},
	}
}

// TestViewKeepsShapesPastTheJSONSample is the ten late shapes: a sealed
// block, the tail alone, and the filtered view. The block holds the early
// shape. The late shape starts after the JSON reader's first buffer.
func TestViewKeepsShapesPastTheJSONSample(t *testing.T) {
	const (
		blockRows = 2
		earlyN    = duckdbJSONSampleRows + 520
		lateN     = 4
	)

	for _, c := range lateShapeCases() {
		t.Run(c.name, func(t *testing.T) {
			path, kinds := writeShapeTail(t, c.early, c.late, earlyN, lateN)
			block := make([]types.Record, blockRows)
			for i := range block {
				block[i] = copyRecord(c.early)
			}

			view := blocksView(t, block)
			view.TailFile = path
			rememberTailKinds(path, kinds)
			clearNumericCache()
			plan, err := planCasts(context.Background(), view.BlockFiles, path)
			if err != nil {
				t.Fatal(err)
			}

			rows := blockRows + earlyN + lateN
			if got := queryTailText(t, nil, bindViewSQL(view, plan), plan, c.expr(blockRows+earlyN)); got != c.want {
				t.Fatalf("sealed block: got %q want %q", got, c.want)
			}

			positions := make([]int64, rows)
			for i := range positions {
				positions[i] = int64(i)
			}

			narrowed, err := bindFilteredView(view, positions, t.TempDir(), plan)
			if err != nil {
				t.Fatal(err)
			}
			defer narrowed.cleanup()

			if got := queryTailText(t, narrowed.preSQL, narrowed.viewSQL, plan, c.expr(blockRows+earlyN)); got != c.want {
				t.Fatalf("filtered: got %q want %q", got, c.want)
			}

			rememberTailKinds(path, kinds)
			tailPlan, err := planCasts(context.Background(), nil, path)
			if err != nil {
				t.Fatal(err)
			}

			tail := &accesspkg.View{TailFile: path, TailStart: 0}
			if got := queryTailText(t, nil, bindViewSQL(tail, tailPlan), tailPlan, c.expr(earlyN)); got != c.want {
				t.Fatalf("tail: got %q want %q", got, c.want)
			}
		})
	}
}

// TestViewKeepsBothSpellingsOfOneColumn keeps Note and note in one tail.
// The two keys fold to one name. An explicit column list would null one.
func TestViewKeepsBothSpellingsOfOneColumn(t *testing.T) {
	const (
		blockRows = 2
		earlyN    = duckdbJSONSampleRows + 520
		lateN     = 4
	)

	path, kinds := writeShapeTail(t,
		types.Record{"Note": "early"},
		types.Record{"note": "late"},
		earlyN, lateN)
	block := []types.Record{{"Note": "block"}, {"Note": "block"}}
	view := blocksView(t, block)
	view.TailFile = path
	rememberTailKinds(path, kinds)
	clearNumericCache()
	plan, err := planCasts(context.Background(), view.BlockFiles, path)
	if err != nil {
		t.Fatal(err)
	}

	if plan.tailNames[parquet.FoldName("Note")] != "Note" {
		t.Fatalf("first spelling %q", plan.tailNames[parquet.FoldName("Note")])
	}

	assertSpellings(t, "sealed block", nil, bindViewSQL(view, plan), plan, 2, earlyN, lateN)

	rows := blockRows + earlyN + lateN
	positions := make([]int64, rows)
	for i := range positions {
		positions[i] = int64(i)
	}

	narrowed, err := bindFilteredView(view, positions, t.TempDir(), plan)
	if err != nil {
		t.Fatal(err)
	}
	defer narrowed.cleanup()

	assertSpellings(t, "filtered", narrowed.preSQL, narrowed.viewSQL, plan, 2, earlyN, lateN)

	rememberTailKinds(path, kinds)
	tailPlan, err := planCasts(context.Background(), nil, path)
	if err != nil {
		t.Fatal(err)
	}

	tail := &accesspkg.View{TailFile: path, TailStart: 0}
	assertSpellings(t, "tail", nil, bindViewSQL(tail, tailPlan), tailPlan, 0, earlyN, lateN)
}

func TestTailKindKeepsTheFirstWrittenName(t *testing.T) {
	kinds := tailKindSet{}
	kinds.observe(types.Record{"NewText": "x", "a": int64(1)})
	kinds.observe(types.Record{"newtext": "y"})
	if got := kinds[parquet.FoldName("NewText")].written; got != "NewText" {
		t.Fatalf("written %q", got)
	}
}

func writeShapeTail(t *testing.T, early, late types.Record, earlyN, lateN int) (string, tailKindSet) {
	t.Helper()

	pad := strings.Repeat("p", 450)
	var b strings.Builder
	kinds := tailKindSet{}
	write := func(rec types.Record, n int) {
		t.Helper()

		full := types.Record{"pad": pad}
		for key, value := range rec {
			full[key] = value
		}

		raw, err := json.Marshal(full)
		if err != nil {
			t.Fatal(err)
		}

		var back types.Record
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}

		line := append(append([]byte{}, raw...), '\n')
		for i := 0; i < n; i++ {
			kinds.observe(back)
			b.Write(line)
		}
	}

	write(early, earlyN)
	write(late, lateN)
	path := filepath.Join(t.TempDir(), "tail.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	return path, kinds
}

func copyRecord(rec types.Record) types.Record {
	out := make(types.Record, len(rec))
	for key, value := range rec {
		out[key] = value
	}

	return out
}

func queryTailText(t *testing.T, preSQL []string, viewSQL string, plan castPlan, expr string) string {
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

	var got sql.NullString
	if err := conn.QueryRowContext(context.Background(), "SELECT "+expr+" FROM rows").Scan(&got); err != nil {
		t.Fatalf("%s: %v", expr, err)
	}

	return got.String
}

func assertSpellings(t *testing.T, name string, preSQL []string, viewSQL string, plan castPlan, wantBlock, wantEarly, wantLate int) {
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

	if strings.Contains(pinned, "columns=") || !strings.Contains(pinned, "sample_size=-1") {
		t.Fatalf("%s pinned %s", name, pinned)
	}

	if _, err := conn.ExecContext(context.Background(), pinned); err != nil {
		t.Fatalf("%s bind %s: %v", name, pinned, err)
	}

	rows, err := conn.QueryContext(context.Background(), "SELECT * FROM rows")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}

	var noteCols []int
	for i, col := range cols {
		folded := parquet.FoldName(col)
		if folded == "note" || strings.HasPrefix(folded, "note_") {
			noteCols = append(noteCols, i)
		}
	}

	if len(noteCols) < 2 && wantBlock == 0 {
		t.Fatalf("%s note columns %v", name, cols)
	}

	block, early, late := 0, 0, 0
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}

		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}

		for _, i := range noteCols {
			switch vals[i].String {
			case "block":
				block++
			case "early":
				early++
			case "late":
				late++
			}
		}
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	if block != wantBlock || early != wantEarly || late != wantLate {
		t.Fatalf("%s block %d early %d late %d, want %d %d %d (columns %v)",
			name, block, early, late, wantBlock, wantEarly, wantLate, cols)
	}
}
