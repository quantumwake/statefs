package query

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// resultRows reads a result's rows (from memory or its result file) and
// releases it.
func resultRows(t *testing.T, out *QueryResult) [][]any {
	t.Helper()
	defer out.release()
	rows := [][]any{}
	if err := out.eachRow(context.Background(), func(row []any) error {
		rows = append(rows, row)
		return nil
	}); err != nil {
		t.Fatalf("read the result: %v", err)
	}

	return rows
}

// typesView is a `rows` of 50 rows with no file behind it.
const typesView = "CREATE VIEW rows AS SELECT i, 'e' || (i % 3) AS event FROM range(50) t(i)"

// directAnswer is the read before COPY: the checked statement through
// go-duckdb into memory (collectRows), on a connection locked as
// executeLocked locks it.
func directAnswer(t *testing.T, svc *Service, plan execution) *QueryResult {
	t.Helper()
	ctx := context.Background()
	plan.spillDir, plan.memoryLimit = t.TempDir(), svc.duckDBMemoryLimit()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { conn.Close() })
	if _, err := lockDown(ctx, conn, plan); err != nil {
		t.Fatal(err)
	}

	checked, err := checkStatement(ctx, conn, plan.userSQL, svc.maxRows())
	if err != nil {
		t.Fatalf("%q: %v", plan.userSQL, err)
	}

	out, err := svc.collectRows(ctx, conn, checked)
	if err != nil {
		t.Fatalf("%q: %v", plan.userSQL, err)
	}

	return out
}

// answerBytes writes result as the handler does, with a fixed elapsed.
func answerBytes(t *testing.T, result *QueryResult, format answerFormat) []byte {
	t.Helper()
	result.Elapsed, result.started = "1ms", time.Time{}
	rec := httptest.NewRecorder()
	if err := writeAnswer(context.Background(), rec, format, result, 1<<30); err != nil {
		t.Fatalf("write the answer: %v", err)
	}

	return rec.Body.Bytes()
}

// TestJSONAnswer_SameBytesAsEncoder: the streamed JSON answer is byte for
// byte what json.NewEncoder(w).Encode(result) wrote, every field set.
func TestJSONAnswer_SameBytesAsEncoder(t *testing.T) {
	built := int64(7)
	result := &QueryResult{
		Columns: []string{"a", "<b>", "a"},
		Rows: [][]any{
			{int64(1), "x & y", nil},
			{2.5, map[string]any{"z": 1, "a": []any{"<"}}, time.Date(2024, 1, 2, 3, 4, 5, 6000, time.UTC)},
		},
		Scanned: 120, Elapsed: "1ms",
		AsOf:            &AsOf{Head: 120, Term: 3},
		FilteredBy:      &FilteredBy{Index: "by_event", BuiltThrough: &built},
		Truncated:       true,
		ColumnsFrom:     &ColumnsFrom{Blocks: 1, SealedBlocks: 2},
		TypesFromSample: true,
	}

	var want bytes.Buffer
	if err := json.NewEncoder(&want).Encode(result); err != nil {
		t.Fatal(err)
	}

	if got := answerBytes(t, result, formatJSON); !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("streamed answer differs:\n got %s\nwant %s", got, want.Bytes())
	}

	empty := &QueryResult{Columns: []string{"n"}, Rows: [][]any{}, Elapsed: "1ms"}
	want.Reset()
	_ = json.NewEncoder(&want).Encode(empty)
	if got := answerBytes(t, empty, formatJSON); !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("empty answer differs:\n got %s\nwant %s", got, want.Bytes())
	}
}

// TestSpillAnswer_SameAsDirectRead: for each statement, the answer read
// back from the COPYed result file is byte for byte the answer the direct
// read gave — including the types Parquet cannot hold as they are
// (HUGEINT from sum, TIME WITH TIME ZONE), a struct field named like a
// type, repeated column names, and ORDER BY order. (go-duckdb reads no
// BIT, VARINT or UHUGEINT value either way.)
func TestSpillAnswer_SameAsDirectRead(t *testing.T) {
	svc := &Service{MaxRows: 1000, MaxResultBytes: 1 << 20, DuckDBMemoryLimit: 256 << 20}
	for _, text := range []string{
		"SELECT i, i::HUGEINT * 1000000000000000000000 AS h, sum(i) OVER (ORDER BY i) AS running FROM rows ORDER BY i DESC",
		"SELECT event, sum(i) AS total, count(*) AS n FROM rows GROUP BY event ORDER BY event",
		"SELECT {'a': i::BIGINT, 'b\"\" HUGEINT': event} AS st, [i::BIGINT] AS l FROM rows ORDER BY i",
		"SELECT '01:02:03+05'::TIMETZ AS tz, TIMETZ '23:59:59-08' AS tz2, i FROM rows ORDER BY i LIMIT 3",
		`SELECT 1.5::DECIMAL(38,10) AS d, TIMESTAMP '2024-01-02 03:04:05.123456' AS ts, TIMESTAMPTZ '2024-01-02 03:04:05+02' AS tstz,
			INTERVAL 3 DAY AS iv, DATE '2024-01-01' AS dt, TIME '01:02:03' AS tm, 'abc'::BLOB AS bl, NULL AS nothing,
			'{"a":[1,2]}'::JSON AS j, '8f1f2c46-6f4b-4b8e-9a1e-0a2f6f6c1e11'::UUID AS u, '<&>' AS html, 2.25::FLOAT AS f,
			TIMESTAMP_MS '2024-01-01 00:00:00.123' AS ms, [1, 2]::INTEGER[2] AS arr FROM rows LIMIT 2`,
		"SELECT i AS a, i + 1 AS a FROM rows ORDER BY i DESC LIMIT 5",
		"FROM rows SELECT i ORDER BY i DESC",
		"VALUES (1, 'x'), (2, 'y')",
		"SELECT * FROM rows WHERE false",
		"WITH t AS (SELECT i FROM rows) SELECT count(*) AS n FROM t -- a trailing comment",
		"SELECT * FROM rows ORDER BY i LIMIT 7 OFFSET 3",
		"SELECT * FROM rows",
	} {
		plan := execution{allowedDir: t.TempDir(), viewSQL: typesView, userSQL: text, kind: kindData, started: time.Now()}
		want := answerBytes(t, directAnswer(t, svc, plan), formatJSON)
		out, err := svc.executeLocked(context.Background(), plan)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}

		if out.spill == nil {
			t.Fatalf("%q: answered without COPY", text)
		}

		got := answerBytes(t, out, formatJSON)
		out.release()
		if !bytes.Equal(got, want) {
			t.Fatalf("%q: the COPY answer differs from the direct read:\n got %s\nwant %s", text, got, want)
		}

		if left, _ := filepath.Glob(filepath.Join(plan.allowedDir, resultDirPrefix+"*")); len(left) != 0 {
			t.Fatalf("%q: result directory left behind: %v", text, left)
		}
	}
}

// TestSpill_SizeCapStopsTheCopy: a result larger than MaxResultBytes is
// refused with the size error while COPY runs (it does not write the
// whole result first), and its result directory is removed.
func TestSpill_SizeCapStopsTheCopy(t *testing.T) {
	svc := &Service{MaxRows: 1_000_000, MaxResultBytes: 1 << 20, DuckDBMemoryLimit: 256 << 20}
	root := t.TempDir()
	plan := execution{
		allowedDir: root,
		// 200,000 rows of 10 KB: 2 GB if COPY ran to the end.
		viewSQL: "CREATE VIEW rows AS SELECT i, repeat(md5(i::VARCHAR), 312) AS wide FROM range(200000) t(i)",
		userSQL: "SELECT * FROM rows",
		kind:    kindData,
		started: time.Now(),
	}

	started := time.Now()
	_, err := svc.executeLocked(context.Background(), plan)
	if !errors.Is(err, errResultTooLarge) {
		t.Fatalf("err = %v, want the size refusal", err)
	}

	if msg := publicMessage(err); !strings.Contains(msg, "larger than 1048576 bytes") || !strings.Contains(msg, "use export") {
		t.Fatalf("refusal = %q", msg)
	}

	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("the refusal took %s: COPY was not stopped at the cap", took)
	}

	for _, prefix := range []string{spillDirPrefix, resultDirPrefix} {
		if left, _ := filepath.Glob(filepath.Join(root, prefix+"*")); len(left) != 0 {
			t.Fatalf("directories left behind: %v", left)
		}
	}
}

// TestSpill_ErrorRemovesTheResultDirectory: a statement that fails while
// COPY runs leaves no result directory, and its error is DuckDB's.
func TestSpill_ErrorRemovesTheResultDirectory(t *testing.T) {
	svc := &Service{MaxRows: 1000, MaxResultBytes: 1 << 20, DuckDBMemoryLimit: 256 << 20}
	root := t.TempDir()
	plan := execution{allowedDir: root, viewSQL: typesView, userSQL: "SELECT CAST(event AS INTEGER) FROM rows", kind: kindData, started: time.Now()}
	_, err := svc.executeLocked(context.Background(), plan)
	if err == nil || !strings.Contains(publicMessage(err), "Conversion Error") {
		t.Fatalf("err = %v, want DuckDB's conversion error", err)
	}

	if left, _ := filepath.Glob(filepath.Join(root, resultDirPrefix+"*")); len(left) != 0 {
		t.Fatalf("result directory left behind: %v", left)
	}
}

// TestSpillSource_Types: a column of exactly one of textTypes is COPYed
// as text and cast back to that constant type; a column that nests one,
// or holds a UNION, is refused; quoted field names and enum values never
// decide either way.
func TestSpillSource_Types(t *testing.T) {
	for typ, want := range map[string]string{
		"HUGEINT": "cast", "UHUGEINT": "cast", "VARINT": "cast", "BIT": "cast", "TIME WITH TIME ZONE": "cast",
		"BIGINT": "plain", "VARCHAR": "plain", "DECIMAL(38,10)": "plain", "TIMESTAMP WITH TIME ZONE": "plain",
		`STRUCT("hugeint" BIGINT, "bit" VARCHAR)`: "plain", "INTEGER[2]": "plain", "JSON": "raw",
		`ENUM('HUGEINT', 'UNION')`: "plain", `STRUCT("a'b" VARCHAR)`: "plain",
		"HUGEINT[]": "refused", `STRUCT("a" HUGEINT)`: "refused", "UNION(k INTEGER)": "refused",
		`STRUCT("a'b" HUGEINT)`: "refused", `MAP(VARCHAR, TIME WITH TIME ZONE)`: "refused",
		// An enum value holding a double quote must not hide the HUGEINT
		// beside it (security review, 2026-12-06).
		`STRUCT(a ENUM('x"'), h HUGEINT, b ENUM('y"'))`:          "refused",
		`STRUCT(a ENUM('x"'), u UNION(k INTEGER), b ENUM('y"'))`: "refused",
		`STRUCT("x'" VARCHAR, h HUGEINT, "y'" VARCHAR)`:          "refused",
		// An unquoted field named like a type is a name, not a type.
		"STRUCT(HUGEINT INTEGER)": "plain", "STRUCT(BIT BIT)": "refused", "STRUCT(\"UNION\" INTEGER, u INTEGER)": "plain",
	} {
		source, read, rawJSON, err := spillSource("SELECT 1", []resultColumn{{name: "c", typ: typ}})
		got := "plain"
		switch {
		case err != nil:
			got = "refused"
		case len(rawJSON) == 1 && rawJSON[0]:
			// A JSON column is COPYed as its text and read back as text
			// (answered as raw JSON).
			got = "raw"
			if !strings.Contains(source, "CAST(c0 AS VARCHAR)") || read != "c0" {
				t.Errorf("%s: source %q read %q", typ, source, read)
			}
		case read != "*":
			got = "cast"
			if !strings.Contains(source, "CAST(c0 AS VARCHAR)") || read != "CAST(c0 AS "+typ+") AS c0" {
				t.Errorf("%s: source %q read %q", typ, source, read)
			}
		}

		if got != want {
			t.Errorf("type %s: %s, want %s", typ, got, want)
		}
	}
}

// TestSpill_RefusesWhatItCannotAnswer: a nested HUGEINT or a UNION is
// refused with a hint (not answered through the direct read, which would
// hold the whole result in memory), and an answer whose JSON is larger
// than the budget is refused even when its file is small (a list of NULLs;
// constant columns): both cases from the security review of 2026-12-06.
func TestSpill_RefusesWhatItCannotAnswer(t *testing.T) {
	svc := &Service{MaxRows: 1_000_000, MaxResultBytes: 1 << 20, DuckDBMemoryLimit: 256 << 20}
	for text, want := range map[string]string{
		"SELECT {'h': 1::HUGEINT, 's': [']']} AS x FROM rows LIMIT 1":                                          "cannot answer exactly",
		"SELECT union_value(k := i) AS u FROM rows":                                                            "cannot answer exactly",
		"SELECT repeat([NULL::BOOLEAN], 3000000) AS l FROM rows LIMIT 1":                                       "larger than 1048576 bytes",
		"SELECT 1 AS a, 2 AS b, 3 AS c, NULL AS d, NULL AS e FROM rows x, rows y, rows z, rows w LIMIT 500000": "larger than 1048576 bytes",
		// Under the budget as JSON text, far over it as Go values (second
		// round of the review): each struct in the list is a Go map.
		"SELECT repeat([{'a': 1}], 100000) AS l FROM rows LIMIT 1": "larger than 1048576 bytes",
		// The JSON encoder writes < as 6 bytes.
		"SELECT repeat('<', 300000) AS s FROM rows LIMIT 1": "larger than 1048576 bytes",
	} {
		root := t.TempDir()
		_, err := svc.executeLocked(context.Background(), execution{allowedDir: root, viewSQL: typesView, userSQL: text, kind: kindData, started: time.Now()})
		if err == nil || !strings.Contains(publicMessage(err), want) {
			t.Fatalf("%q: err = %v, want %q", text, err, want)
		}

		if left, _ := filepath.Glob(filepath.Join(root, resultDirPrefix+"*")); len(left) != 0 {
			t.Fatalf("%q: result directory left behind: %v", text, left)
		}
	}
}

// TestCheckEmbedding: every statement the gate admits keeps its meaning
// inside the service's parentheses.
func TestCheckEmbedding(t *testing.T) {
	conn := gateConn(t)
	ctx := context.Background()
	for _, text := range []string{
		"SELECT * FROM rows", "SELECT 1 -- trailing", "SELECT 1 /* block */", "WITH x AS (SELECT 1 AS a) SELECT * FROM x",
		"FROM rows", "TABLE rows", "VALUES (1)", "SELECT 1 UNION ALL SELECT 2 ORDER BY 1", "SELECT $$ ) TO 'x' $$ AS s",
		"SELECT ') TO ''x.csv'' --' AS s", `SELECT 1 AS ") TO 'x'"`,
	} {
		if err := checkEmbedding(ctx, conn, text); err != nil {
			t.Errorf("%q: %v", text, err)
		}
	}
}

// TestNDJSONAnswer: format ndjson (or Accept: application/x-ndjson) gives
// one object per row, keys in column order, the facts in headers.
func TestNDJSONAnswer(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 2, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)
	for name, prepare := range map[string]func(body map[string]any, req *http.Request){
		"field": func(body map[string]any, _ *http.Request) { body["format"] = "ndjson" },
		"accept": func(_ map[string]any, req *http.Request) {
			req.Header.Set("Accept", "application/json;q=0.5, application/x-ndjson")
		},
	} {
		rec := doRequest(t, svc, tok, "/api/v1/query", map[string]any{"namespace": "ns-1", "sql": "SELECT i, event AS \"a<b\" FROM rows ORDER BY i LIMIT 4"}, prepare)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != ndjsonType {
			t.Fatalf("%s: HTTP %d %s %s", name, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}

		lines := strings.Split(strings.TrimSuffix(rec.Body.String(), "\n"), "\n")
		if len(lines) != 4 || lines[0] != "{\"i\":0,\"a\\u003cb\":\"login\"}" {
			t.Fatalf("%s: lines = %q", name, lines)
		}

		if rec.Header().Get("Statefs-Rows") != "4" || rec.Header().Get("Statefs-As-Of-Head") == "" {
			t.Fatalf("%s: headers = %v", name, rec.Header())
		}
	}

	rec := doRequest(t, svc, tok, "/api/v1/query", map[string]any{"namespace": "ns-1", "sql": "SELECT 1", "format": "csv"}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("format csv: HTTP %d", rec.Code)
	}

	// NDJSON repeats each column name on every line: counted too.
	svc.MaxResultBytes = 100 << 10
	long := "SELECT i AS \"" + strings.Repeat("n", 2000) + "\" FROM rows"
	if rec := doRequest(t, svc, tok, "/api/v1/query", map[string]any{"namespace": "ns-1", "sql": long, "format": "ndjson"}, nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("NDJSON over the budget by its names: HTTP %d %.200s", rec.Code, rec.Body.String())
	}

	if rec := doRequest(t, svc, tok, "/api/v1/query", map[string]any{"namespace": "ns-1", "sql": long}, nil); rec.Code != http.StatusOK {
		t.Fatalf("the same as JSON: HTTP %d %.200s", rec.Code, rec.Body.String())
	}

	svc.MaxResultBytes = 0
	rec = doRequest(t, svc, tok, "/api/v1/query", map[string]any{"namespace": "ns-1", "sql": "DESCRIBE rows", "format": "ndjson"}, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"column_name":"i"`) {
		t.Fatalf("DESCRIBE as ndjson: HTTP %d %s", rec.Code, rec.Body.String())
	}

	if left, _ := filepath.Glob(filepath.Join(svc.Access.Root, resultDirPrefix+"*")); len(left) != 0 {
		t.Fatalf("result directories left behind: %v", left)
	}
}

// doRequest posts body to path as the bearer, letting prepare adjust the
// body and the request first.
func doRequest(t *testing.T, svc *Service, token, path string, body map[string]any, prepare func(map[string]any, *http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, nil)
	if prepare != nil {
		prepare(body, req)
	}

	encoded, _ := json.Marshal(body)
	req.Body = readCloser{bytes.NewReader(encoded)}
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	return rec
}

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

// TestAnswerCut_AfterTheFirstBytes: a failure after the status was sent
// cuts the connection; the client never sees a short answer that looks
// complete.
func TestAnswerCut_AfterTheFirstBytes(t *testing.T) {
	result := &QueryResult{Columns: []string{"s"}, Rows: [][]any{}}
	for i := 0; i < 2000; i++ {
		result.Rows = append(result.Rows, []any{strings.Repeat("x", 100)})
	}

	result.Rows = append(result.Rows, []any{func() {}}) // json cannot encode a func
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := writeAnswer(r.Context(), w, formatJSON, result, 1<<30); err != nil {
			(&Service{}).answerFailed(w, discardLogger(), err)
		}
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()
	if _, err := bufio.NewReader(resp.Body).WriteTo(&bytes.Buffer{}); err == nil {
		t.Fatalf("HTTP %d answer read to its end without an error", resp.StatusCode)
	}
}

// discardLogger is a logger that writes nowhere.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
