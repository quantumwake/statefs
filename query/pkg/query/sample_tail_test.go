package query

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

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

	pinned, err := pinJSONStrings(context.Background(), conn, viewSQL, plan.tailTypes, plan.tailColumns)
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
