package query

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/pkg/types"
	accesspkg "github.com/quantumwake/statefs/query/pkg/access"
)

// A tail of whole numbers stays BIGINT. A pin to DOUBLE makes integer SQL
// fail and rounds a large integer, with no error.
func TestTailOfWholeNumbersStaysIntegral(t *testing.T) {
	view := tailView(t, []types.Record{
		{"k": int64(1), "s": "abc"},
		{"k": int64(2), "s": "de"},
		{"k": int64(3), "s": "f"},
	})
	plan := mustPlan(t, view)
	if plan.tailTypes["k"] != "" {
		t.Fatalf("whole numbers pinned to %q", plan.tailTypes["k"])
	}

	got := queryCells(t, nil, bindViewSQL(view, plan), plan,
		"SELECT typeof(k), CAST(k AS VARCHAR), CAST(k & 1 AS VARCHAR), substr(s, k), CAST([10, 20, 30][k] AS VARCHAR) FROM rows ORDER BY k")
	want := [][]string{
		{"BIGINT", "1", "1", "abc", "10"},
		{"BIGINT", "2", "0", "e", "20"},
		{"BIGINT", "3", "1", "", "30"},
	}
	if !sameCells(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

// A BIGINT block and a tail column of whole numbers stay BIGINT.
func TestBlockAndTailWholeNumbersStayIntegral(t *testing.T) {
	view := blocksView(t, []types.Record{{"w": int64(1)}})
	withTail(t, view, `{"v":2}`)
	plan := mustPlan(t, view)
	if plan.tailTypes["w"] != "" || plan.tailTypes["v"] != "" {
		t.Fatalf("whole numbers pinned to %v", plan.tailTypes)
	}

	got := queryCells(t, nil, bindViewSQL(view, plan), plan,
		"SELECT typeof(w), CAST(w AS VARCHAR), typeof(v), CAST(v AS VARCHAR) FROM rows ORDER BY coalesce(w, v)")
	want := [][]string{{"BIGINT", "1", "BIGINT", ""}, {"BIGINT", "", "BIGINT", "2"}}
	if !sameCells(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

// A wide tail whose top level folds to one map still returns a recorded
// column. The column is not in DESCRIBE, so the read adds it from the
// recorded kinds.
func TestFoldedTailKeepsARecordedColumn(t *testing.T) {
	const n = 300
	records := make([]types.Record, n)
	for i := 0; i < n; i++ {
		records[i] = types.Record{"k": int64(i), fmt.Sprintf("s%03d", i): int64(i)}
	}

	view := tailView(t, records)
	plan := mustPlan(t, view)
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	rows, err := db.QueryContext(context.Background(),
		"DESCRIBE SELECT * FROM read_json_auto('"+escapeLit(view.TailFile)+"', sample_size=-1)")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	listed := map[string]bool{}
	for rows.Next() {
		var name, typ string
		var rest [4]sql.NullString
		if err := rows.Scan(&name, &typ, &rest[0], &rest[1], &rest[2], &rest[3]); err != nil {
			t.Fatal(err)
		}
		listed[name] = true
		t.Logf("describe %s %s", name, typ)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	if listed["s299"] {
		t.Fatal("describe listed s299, so this shape does not fold")
	}

	got := queryCells(t, nil, bindViewSQL(view, plan), plan,
		"SELECT CAST(s299 AS VARCHAR) FROM rows WHERE k = 299")
	if len(got) != 1 || got[0][0] != "299" {
		t.Fatalf("folded column %v (describe %v)", got, listed)
	}
}

// The access path is the service call that passes the recorded columns.
// DESCRIBE of this tail is one map, so a dropped column list loses s299.
func TestAccessPathKeepsAFoldedColumn(t *testing.T) {
	const n = 300
	records := make([]map[string]any, n)
	for i := 0; i < n; i++ {
		records[i] = map[string]any{"k": i, fmt.Sprintf("s%03d", i): i}
	}

	svc, token, sdk, done := legacyService(t, records)
	defer done()
	layer, err := accesspkg.New(t.TempDir(), 1, accesspkg.ReplicaHash{}, zeroBlocks{}, SDKTail{SDK: sdk})
	if err != nil {
		t.Fatal(err)
	}

	svc.Access = layer
	rec, out := do(t, svc, token, "ns", "SELECT CAST(s299 AS VARCHAR) FROM rows WHERE k = 299")
	if rec.Code != http.StatusOK {
		t.Fatalf("access: %d %s", rec.Code, rec.Body.String())
	}

	got := resultTexts(out)
	if len(got) != 1 || got[0][0] != "299" {
		t.Fatalf("access folded %v", got)
	}
}

// A wide tail is one map. A number beside a text block is still a column.
func TestWideTailKeepsANumberBesideATextBlock(t *testing.T) {
	view := blocksView(t, []types.Record{{"v": "str"}})
	lines := []string{`{"v":7,"s000":0}`}
	for i := 1; i < 300; i++ {
		lines = append(lines, fmt.Sprintf("{\"s%03d\":%d}", i, i))
	}
	withTail(t, view, lines...)
	plan := mustPlan(t, view)
	if plan.tailColumns["v"] != "VARCHAR" {
		t.Fatalf("tail column %q", plan.tailColumns["v"])
	}

	got := queryCells(t, nil, bindViewSQL(view, plan), plan,
		"SELECT CAST(v AS VARCHAR) FROM rows WHERE v IS NOT NULL ORDER BY v")
	want := [][]string{{"7"}, {"str"}}
	if !sameCells(got, want) {
		t.Fatalf("got %v", got)
	}
}

// A wide tail is one map. A number beside a boolean block is still a column.
func TestWideTailKeepsANumberBesideABoolBlock(t *testing.T) {
	view := blocksView(t, []types.Record{{"v": true}})
	lines := []string{`{"v":7,"s000":0}`}
	for i := 1; i < 300; i++ {
		lines = append(lines, fmt.Sprintf("{\"s%03d\":%d}", i, i))
	}
	withTail(t, view, lines...)
	plan := mustPlan(t, view)
	if plan.tailColumns["v"] != "JSON" {
		t.Fatalf("tail column %q", plan.tailColumns["v"])
	}

	got := queryCells(t, nil, bindViewSQL(view, plan), plan,
		"SELECT CAST(v AS VARCHAR) FROM rows WHERE v IS NOT NULL ORDER BY length(CAST(v AS VARCHAR))")
	if len(got) != 2 || (got[0][0] != "7" && got[1][0] != "7") {
		t.Fatalf("got %v", got)
	}
}

// Many keys of one kind inside one object stay in the full read. A sample
// of that object drops a late fraction and a late column.
func TestSameKindNestedKeysKeepTheLateFraction(t *testing.T) {
	const early = 21000
	const late = 4
	pad := strings.Repeat("p", 450)
	records := make([]types.Record, 0, early+late)
	for i := 0; i < early; i++ {
		records = append(records, types.Record{
			"score": int64(1),
			"o":     map[string]any{fmt.Sprintf("k%d", i): int64(1)},
			"pad":   pad,
		})
	}

	for i := 0; i < late; i++ {
		records = append(records, types.Record{
			"score": 0.5,
			"note":  "x",
			"pad":   pad,
		})
	}

	view := tailView(t, records)
	plan := mustPlan(t, view)
	got := queryCells(t, nil, bindViewSQL(view, plan), plan,
		"SELECT CAST(sum(score) AS VARCHAR), CAST(count(note) AS VARCHAR) FROM rows")
	if len(got) != 1 || got[0][0] != "21002.0" || got[0][1] != "4" {
		t.Fatalf("got %v", got)
	}
}

// The sample sign is on the JSON answer, the NDJSON headers and the export.
func TestSampledTypesAreSignedInTheAnswer(t *testing.T) {
	row := map[string]any{}
	for i := 0; i < maxTypedJSONColumns+1; i++ {
		row[fmt.Sprintf("c%05d", i)] = 1
	}

	svc, token, _, done := legacyService(t, []map[string]any{row})
	defer done()
	svc.diskHeadroom = func() (uint64, error) { return 1 << 40, nil }

	rec, out := do(t, svc, token, "ns", "SELECT CAST(count(*) AS VARCHAR) FROM rows")
	if rec.Code != http.StatusOK {
		t.Fatalf("sample sign: %d %s", rec.Code, rec.Body.String())
	}

	got := resultTexts(out)
	if !out.TypesFromSample || len(got) != 1 || got[0][0] != "1" || !bytes.Contains(rec.Body.Bytes(), []byte(`"types_from_sample":true`)) {
		t.Fatalf("sign %v rows %v body %s", out.TypesFromSample, got, rec.Body.String())
	}

	nd := doRequest(t, svc, token, "/api/v1/query", map[string]any{
		"namespace": "ns", "sql": "SELECT CAST(count(*) AS VARCHAR) FROM rows", "format": "ndjson",
	}, nil)
	if nd.Code != http.StatusOK || nd.Header().Get("Statefs-Types-From-Sample") != "true" {
		t.Fatalf("ndjson %d header %q body %s", nd.Code, nd.Header().Get("Statefs-Types-From-Sample"), nd.Body.String())
	}

	ex := doRequest(t, svc, token, "/api/v1/query/export", map[string]any{
		"namespace": "ns", "sql": "SELECT CAST(count(*) AS VARCHAR) FROM rows",
	}, nil)
	if ex.Code != http.StatusOK || ex.Header().Get("Statefs-Types-From-Sample") != "true" {
		t.Fatalf("export %d header %q body %.200q", ex.Code, ex.Header().Get("Statefs-Types-From-Sample"), ex.Body.String())
	}
}

// lockDown passes the tail type pin. An all-null number column stays a number.
func TestLockDownPassesTheTailTypePin(t *testing.T) {
	view := blocksView(t, []types.Record{{"id": int64(5)}})
	withTail(t, view, `{"id":null}`)
	plan := mustPlan(t, view)
	if plan.tailTypes["id"] == "" {
		t.Fatal("id has no pin")
	}

	dir := t.TempDir()
	spill := filepath.Join(dir, "spill")
	if err := os.MkdirAll(spill, 0o755); err != nil {
		t.Fatal(err)
	}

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

	readable := append(append([]string{}, view.BlockFiles...), view.TailFile)
	if _, err := lockDown(context.Background(), conn, execution{
		allowedDir:  dir,
		spillDir:    spill,
		readable:    readable,
		viewSQL:     bindViewSQL(view, plan),
		tailTypes:   plan.tailTypes,
		tailColumns: plan.tailColumns,
		tailNames:   plan.tailNames,
	}); err != nil {
		t.Fatal(err)
	}

	var typ, n string
	err = conn.QueryRowContext(context.Background(),
		"SELECT ANY_VALUE(typeof(id)), CAST(count(id) AS VARCHAR) FROM rows").Scan(&typ, &n)
	if err != nil || typ != "BIGINT" || n != "1" {
		t.Fatalf("type %s count %s err %v", typ, n, err)
	}
}

// A sum of large integers keeps every digit. DOUBLE would round it.
func TestTailSumOfLargeIntegersKeepsItsDigits(t *testing.T) {
	const one = int64(4503599627370497)
	view := tailView(t, []types.Record{
		{"k": int64(9007199254740992), "id": one},
		{"k": int64(2), "id": one},
		{"k": int64(3), "id": one},
	})
	plan := mustPlan(t, view)
	got := queryCells(t, nil, bindViewSQL(view, plan), plan,
		"SELECT CAST(sum(id) AS VARCHAR), CAST(max(k) + 1 AS VARCHAR) FROM rows")
	if len(got) != 1 || got[0][0] != "13510798882111491" || got[0][1] != "9007199254740993" {
		t.Fatalf("got %v", got)
	}
}

// An empty key is a column DuckDB names itself. The read must bind.
func TestEmptyJSONKeyStillReads(t *testing.T) {
	plain := tailView(t, []types.Record{{"s": "y", "": "x"}})
	plan := mustPlan(t, plain)
	got := queryCells(t, nil, bindViewSQL(plain, plan), plan, "SELECT s, "+emptyKeyExpr(t, plain, plan)+" FROM rows")
	if len(got) != 1 || got[0][0] != "y" || got[0][1] != "x" {
		t.Fatalf("plain got %v", got)
	}

	// A date forces an explicit column list. The empty key must not make
	// that list fail to bind.
	dated := tailView(t, []types.Record{{"s": "y", "": "x", "d": "2026-01-01"}})
	plan = mustPlan(t, dated)
	got = queryCells(t, nil, bindViewSQL(dated, plan), plan, "SELECT s, CAST(d AS VARCHAR) FROM rows")
	if len(got) != 1 || got[0][0] != "y" || got[0][1] != "2026-01-01" {
		t.Fatalf("dated got %v", got)
	}
}

// Past the column limit the read is the sampled one, and the log says so.
func TestWideTailKeepsTheSampledRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wide.jsonl")
	if err := os.WriteFile(path, []byte("{\"a\":1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	columns := map[string]string{}
	for i := 0; i < maxTypedJSONColumns+1; i++ {
		columns[fmt.Sprintf("c%04d", i)] = "BIGINT"
	}

	var logged bytes.Buffer
	ctx := withLogger(context.Background(), slog.New(slog.NewTextHandler(&logged, nil)))
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	stmt := "SELECT * FROM read_json_auto('" + escapeLit(path) + "')"
	out, sampled, err := pinJSONStrings(ctx, db, stmt, nil, columns, nil)
	if err != nil {
		t.Fatal(err)
	}

	if out != stmt || strings.Contains(out, "sample_size") || strings.Contains(out, "columns=") {
		t.Fatalf("wide read was rewritten: %s", out)
	}

	if !sampled || !strings.Contains(logged.String(), "types come from a sample") {
		t.Fatalf("sampled %v log %q", sampled, logged.String())
	}
}

// A late field is read through an explicit column list. The list's struct
// type comes from a describe of every row. A describe of the first rows
// drops the field.
func TestRewrittenReadKeepsALateNestedField(t *testing.T) {
	const (
		earlyN = duckdbJSONSampleRows + 520
		lateN  = 4
	)

	pad := strings.Repeat("p", 450)
	var b strings.Builder
	kinds := tailKindSet{}
	write := func(rec types.Record, n int) {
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

	write(types.Record{"d": "2026-01-01", "o": map[string]any{"a": 1}}, earlyN)
	write(types.Record{"d": "2026-01-02", "o": map[string]any{"a": 1, "b": "x"}}, lateN)
	view := &accesspkg.View{TailFile: filepath.Join(t.TempDir(), "tail.jsonl")}
	if err := os.WriteFile(view.TailFile, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	rememberTailKinds(view.TailFile, kinds)
	plan := mustPlan(t, view)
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

	pinned, _, err := pinJSONStrings(context.Background(), conn, bindViewSQL(view, plan), plan.tailTypes, plan.tailColumns, plan.tailNames)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(pinned, "columns=") || !strings.Contains(pinned, "sample_size=-1") {
		t.Fatalf("the late field was not read from an explicit list: %s", pinned)
	}

	if _, err := conn.ExecContext(context.Background(), pinned); err != nil {
		t.Fatal(err)
	}

	var got string
	err = conn.QueryRowContext(context.Background(),
		"SELECT CAST(count(json_extract_string(to_json(o), '$.b')) AS VARCHAR) FROM rows").Scan(&got)
	if err != nil || got != "4" {
		t.Fatalf("late field %q (%v)", got, err)
	}
}

// The legacy scan is the service path: whole numbers stay integral, and a
// fraction after a long run of whole numbers is kept.
func TestLegacyScanKeepsWholeNumbersAndALateFraction(t *testing.T) {
	whole, token, _, done := legacyService(t, []map[string]any{
		{"k": int64(1), "s": "abc"},
		{"k": int64(2), "s": "de"},
		{"k": int64(3), "s": "f"},
	})
	defer done()

	rec, out := do(t, whole, token, "ns",
		"SELECT typeof(k), CAST(k AS VARCHAR), CAST(k & 1 AS VARCHAR) FROM rows ORDER BY k")
	if rec.Code != http.StatusOK {
		t.Fatalf("whole numbers: %d %s", rec.Code, rec.Body.String())
	}

	got := resultTexts(out)
	want := [][]string{{"BIGINT", "1", "1"}, {"BIGINT", "2", "0"}, {"BIGINT", "3", "1"}}
	if !sameCells(got, want) {
		t.Fatalf("legacy whole numbers %v", got)
	}

	const earlyN = duckdbJSONSampleRows + 520
	const lateN = 4
	pad := strings.Repeat("p", 450)
	rows := make([]map[string]any, 0, earlyN+lateN)
	for i := 0; i < earlyN; i++ {
		rows = append(rows, map[string]any{"score": int64(1), "pad": pad})
	}

	for i := 0; i < lateN; i++ {
		rows = append(rows, map[string]any{"score": 0.5, "note": "x", "pad": pad})
	}

	fraction, token, _, doneFraction := legacyService(t, rows)
	defer doneFraction()

	rec, out = do(t, fraction, token, "ns",
		"SELECT ANY_VALUE(typeof(score)), CAST(sum(score) AS VARCHAR), CAST(count(note) AS VARCHAR), CAST(count(*) AS VARCHAR) FROM rows")
	if rec.Code != http.StatusOK {
		t.Fatalf("fraction: %d %s", rec.Code, rec.Body.String())
	}

	got = resultTexts(out)
	if len(got) != 1 || got[0][0] != "DOUBLE" || got[0][2] != "4" || got[0][3] != strconv.Itoa(earlyN+lateN) {
		t.Fatalf("legacy fraction %v", got)
	}

	sum, err := strconv.ParseFloat(got[0][1], 64)
	wantSum := float64(earlyN) + float64(lateN)*0.5
	if err != nil || !near(sum, wantSum) {
		t.Fatalf("legacy sum %v want %v", got, wantSum)
	}
}

func tailView(t *testing.T, records []types.Record) *accesspkg.View {
	t.Helper()

	var b strings.Builder
	kinds := tailKindSet{}
	for _, rec := range records {
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}

		var back types.Record
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}

		kinds.observe(back)
		b.Write(raw)
		b.WriteByte('\n')
	}

	view := &accesspkg.View{TailFile: filepath.Join(t.TempDir(), "tail.jsonl")}
	if err := os.WriteFile(view.TailFile, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	rememberTailKinds(view.TailFile, kinds)
	return view
}

func mustPlan(t *testing.T, view *accesspkg.View) castPlan {
	t.Helper()

	plan, err := planCasts(context.Background(), view.BlockFiles, view.TailFile)
	if err != nil {
		t.Fatal(err)
	}

	return plan
}

func queryCells(t *testing.T, preSQL []string, viewSQL string, plan castPlan, query string) [][]string {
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
			t.Fatal(err)
		}
	}

	pinned, _, err := pinJSONStrings(context.Background(), conn, viewSQL, plan.tailTypes, plan.tailColumns, plan.tailNames)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := conn.ExecContext(context.Background(), pinned); err != nil {
		t.Fatalf("bind %s: %v", pinned, err)
	}

	rows, err := conn.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}

	var out [][]string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}

		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}

		line := make([]string, len(cols))
		for i := range vals {
			line[i] = vals[i].String
		}

		out = append(out, line)
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	return out
}

func sameCells(got, want [][]string) bool {
	if len(got) != len(want) {
		return false
	}

	for i := range got {
		if len(got[i]) != len(want[i]) {
			return false
		}

		for j := range got[i] {
			if got[i][j] != want[i][j] {
				return false
			}
		}
	}

	return true
}

// emptyKeyExpr is the column DuckDB gave the empty key, as SQL.
func emptyKeyExpr(t *testing.T, view *accesspkg.View, plan castPlan) string {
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

	pinned, _, err := pinJSONStrings(context.Background(), conn, bindViewSQL(view, plan), plan.tailTypes, plan.tailColumns, plan.tailNames)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := conn.ExecContext(context.Background(), pinned); err != nil {
		t.Fatalf("bind %s: %v", pinned, err)
	}

	rows, err := conn.QueryContext(context.Background(), "SELECT * FROM rows")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	names, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}

	if !rows.Next() {
		t.Fatal("no row")
	}

	vals := make([]sql.NullString, len(names))
	ptrs := make([]any, len(names))
	for i := range vals {
		ptrs[i] = &vals[i]
	}

	if err := rows.Scan(ptrs...); err != nil {
		t.Fatal(err)
	}

	for i, name := range names {
		if vals[i].String == "x" && name != "s" {
			return quoteIdent(name)
		}
	}

	t.Fatalf("empty key not in %v", names)
	return ""
}

func resultTexts(out QueryResult) [][]string {
	texts := make([][]string, len(out.Rows))
	for i, row := range out.Rows {
		texts[i] = make([]string, len(row))
		for j, cell := range row {
			texts[i][j] = fmt.Sprint(cell)
		}
	}

	return texts
}

func legacyService(t *testing.T, records []map[string]any) (*Service, string, *client.Client, func()) {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/cluster/route/{id}", func(w http.ResponseWriter, r *http.Request) {
		self := "http://" + r.Host
		_ = json.NewEncoder(w).Encode(map[string]any{
			"node_id": "g", "base_url": self, "primary": map[string]any{"base_url": self},
		})
	})
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/instances", func(w http.ResponseWriter, r *http.Request) {
		self := "http://" + r.Host
		_ = json.NewEncoder(w).Encode(map[string]any{
			"node_id": "g", "term": 9,
			"instances": []map[string]any{{
				"instance_id": "g-0", "role": "PRIMARY", "status": "ACTIVE",
				"base_url": self, "control_url": self, "written_total": len(records),
			}},
		})
	})
	mux.HandleFunc("GET /api/v1/cluster/namespaces/{ns}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"namespace": r.PathValue("ns"), "node_id": "g", "scope": map[string]any{"firm": "acme"},
		})
	})
	mux.HandleFunc("GET /api/v1/state/{ns}", func(w http.ResponseWriter, r *http.Request) {
		offset := atoiDefault(r.URL.Query().Get("offset"), 0)
		limit := atoiDefault(r.URL.Query().Get("limit"), 0)
		page := []map[string]any{}
		if limit > 0 {
			end := offset + limit
			if offset > len(records) {
				offset = len(records)
			}

			if end > len(records) {
				end = len(records)
			}

			page = records[offset:end]
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"records": page, "total_rows": len(records),
			"has_more": offset+len(page) < len(records), "next_offset": offset + len(page),
		})
	})
	srv := httptest.NewServer(mux)
	sdk := client.New(srv.URL, "", nil)
	j := auth.NewJWT([]byte("k"), nil)
	introspect := func(ctx context.Context, token string) (auth.Claims, bool) {
		claims, err := j.Validate(ctx, token)
		return claims, err == nil
	}
	token, err := j.Mint(auth.Claims{"firm": "acme", "sub": "alice"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	return New(sdk, introspect), token, sdk, srv.Close
}
