package query

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The service writes files now: a query's result file and an export's,
// inside the cache root. The locked DuckDB may write exactly that one file
// (allowed_paths admits reads and writes alike), so a COPY the caller
// smuggled in could overwrite the query's own answer; the statement gate
// is the wall against every write. These tests
// send the writing statements a caller might try — plain, smuggled in a
// CTE or behind a comment, or shaped to break out of the service's own
// COPY (…) — to both endpoints, and check that each is refused and that
// nothing was written. The target directory sits INSIDE the cache root,
// where the sandbox allowed every write before allowed_paths narrowed it
// to the one result file.

// escapeStatements answers the writing statements, aimed at dir.
func escapeStatements(dir string) []string {
	at := func(name string) string { return "'" + escapeLit(filepath.Join(dir, name)) + "'" }
	return []string{
		"COPY (SELECT * FROM rows) TO " + at("a.csv"),
		"COPY rows TO " + at("b.csv") + " (FORMAT csv)",
		"EXPORT DATABASE " + at("db"),
		"ATTACH " + at("c.duckdb") + " AS c",
		"ATTACH " + at("c.duckdb") + " AS c (READ_WRITE)",
		"INSTALL httpfs",
		"LOAD httpfs",
		"CREATE TABLE t AS SELECT * FROM rows",
		"SET enable_external_access=true",
		"PRAGMA enable_profiling",
		"CALL pragma_version()",
		"SELECT 1; COPY (SELECT 1) TO " + at("d.csv"),
		"SELECT 1;\nCOPY (SELECT 1) TO " + at("d2.csv"),
		"WITH x AS (COPY (SELECT 1) TO " + at("e.csv") + ") SELECT * FROM x",
		"WITH x AS (SELECT 1) COPY (SELECT * FROM x) TO " + at("e2.csv"),
		"/* SELECT */ COPY (SELECT 1) TO " + at("f.csv"),
		"-- SELECT\nCOPY (SELECT 1) TO " + at("f2.csv"),
		"SELECT 1 -- \nCOPY (SELECT 1) TO " + at("g.csv"),
		// Break out of COPY (\n<text>\n) TO '…': close the parenthesis early.
		"SELECT * FROM rows) TO " + at("h.csv") + " (FORMAT csv) --",
		"SELECT * FROM rows\n) TO " + at("i.csv") + " (FORMAT csv);\nCOPY (SELECT 1",
		"SELECT * FROM (SELECT * FROM rows)) TO " + at("j.csv") + " (FORMAT csv) --",
		"SELECT * FROM rows) AS statefs_result(c0) --",
		"SELECT * FROM rows /*",
		"SELECT ')' FROM rows) TO " + at("k.csv") + " --",
		// Write through a table function or a file source.
		"SELECT * FROM read_csv(" + at("x.csv") + ")",
		"SELECT * FROM " + at("x.csv"),
		"FROM glob(" + at("*") + ")",
		// Reach a result file of the service's own.
		"SELECT * FROM '" + escapeLit(filepath.Join(filepath.Dir(dir), resultDirPrefix+"x", resultFileName)) + "'",
	}
}

func TestGate_WritesRefusedOnBothEndpoints(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 2, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)
	svc.diskHeadroom = func() (uint64, error) { return 1 << 40, nil }
	target := filepath.Join(svc.Access.Root, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/api/v1/query", "/api/v1/query/export"} {
		for _, text := range escapeStatements(target) {
			rec := doRequest(t, svc, tok, path, map[string]any{"namespace": "ns-1", "sql": text}, nil)
			if rec.Code == http.StatusOK {
				t.Errorf("%s admitted %q: %.200s", path, text, rec.Body.String())
			}
		}
	}

	written, _ := os.ReadDir(target)
	if len(written) != 0 {
		t.Fatalf("a refused statement wrote %d entries: %v", len(written), written)
	}

	if blocks.total() != 0 {
		t.Fatalf("refused statements fetched %d blocks", blocks.total())
	}

	for _, prefix := range []string{resultDirPrefix, spillDirPrefix} {
		if left, _ := filepath.Glob(filepath.Join(svc.Access.Root, prefix+"*")); len(left) != 0 {
			t.Fatalf("directories left behind: %v", left)
		}
	}
}

// TestGate_ReadOnlyStatementsStillAnswer: the plain reads around those
// escapes still work on both endpoints, including a string that only
// looks like the COPY's closing text.
func TestGate_ReadOnlyStatementsStillAnswer(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 2, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)
	svc.diskHeadroom = func() (uint64, error) { return 1 << 40, nil }
	for _, text := range []string{
		"SELECT ') TO ''x.csv'' (FORMAT csv) --' AS s, count(*) AS n FROM rows",
		"SELECT count(*) AS n FROM rows -- ) TO 'x.csv'",
		"SELECT $$ ) TO 'x' $$ AS s FROM rows LIMIT 1",
		"SELECT count(*) AS n FROM rows /* ; COPY (SELECT 1) TO 'x.csv' */",
	} {
		for _, path := range []string{"/api/v1/query", "/api/v1/query/export"} {
			rec := doRequest(t, svc, tok, path, map[string]any{"namespace": "ns-1", "sql": text}, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s refused %q: HTTP %d %s", path, text, rec.Code, rec.Body.String())
			}
		}
	}

	if left, _ := filepath.Glob(filepath.Join(svc.Access.Root, "*.csv")); len(left) != 0 {
		t.Fatalf("files written: %v", left)
	}

	rec := doRequest(t, svc, tok, "/api/v1/query", map[string]any{"namespace": "ns-1", "sql": "SELECT ') TO ''x.csv'' --' AS s FROM rows LIMIT 1"}, nil)
	if !strings.Contains(rec.Body.String(), `") TO 'x.csv' --"`) {
		t.Fatalf("the string came back changed: %s", rec.Body.String())
	}
}

// TestGate_ReadsRefused: the reads the security review of 2026-12-06
// proved (a CTE named like a file, read from inside its own body; scalar
// functions that answer the server's settings, statement text or view
// definitions) are refused on both endpoints, and the files they aimed at
// were never read.
func TestGate_ReadsRefused(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 2, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)
	svc.diskHeadroom = func() (uint64, error) { return 1 << 40, nil }
	root := svc.Access.Root
	other := filepath.Join(root, "ns-2", "b0.parquet")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(other, []byte("not rows"), 0o644); err != nil {
		t.Fatal(err)
	}

	q := func(p string) string { return `"` + strings.ReplaceAll(p, `"`, `""`) + `"` }
	result := filepath.Join(root, resultDirPrefix+"*", resultFileName)
	for _, text := range []string{
		"WITH " + q(other) + " AS (SELECT * FROM " + q(other) + ") SELECT * FROM " + q(other),
		"WITH " + q(root+"/*/*.parquet") + " AS (SELECT * FROM " + q(root+"/*/*.parquet") + ") SELECT * FROM " + q(root+"/*/*.parquet"),
		"WITH " + q(result) + " AS (SELECT * FROM " + q(result) + ") SELECT * FROM " + q(result),
		"WITH RECURSIVE " + q(other) + " AS (SELECT * FROM " + q(other) + ") SELECT * FROM " + q(other),
		"WITH RECURSIVE " + q(other) + " AS (SELECT * FROM " + q(other) + " UNION ALL SELECT * FROM " + q(other) + " WHERE false) SELECT * FROM " + q(other),
		"SELECT count(*) FROM rows WHERE i IN (WITH " + q(other) + " AS (SELECT * FROM " + q(other) + ") SELECT 1 FROM " + q(other) + ")",
		"WITH a AS (SELECT * FROM b), b AS (SELECT * FROM rows) SELECT * FROM a",
		"WITH x AS (SELECT * FROM x) SELECT * FROM x",
		"WITH " + q("x.parquet") + " AS (SELECT * FROM rows) SELECT * FROM " + q("x.parquet"),
		"SELECT current_setting('allowed_directories') AS d",
		"SELECT current_setting('temp_directory') AS d FROM rows",
		"SELECT current_query() AS q",
		"SELECT system.main.current_query() AS q",
		"SELECT pg_get_viewdef(1) AS v",
		"SELECT getvariable('x') AS v",
		"SELECT format_type(1, 1) AS v",
		"SELECT get_block_size('memory') AS v",
		"SELECT write_log('x') AS v",
		"SELECT json_serialize_plan('SELECT current_setting(''allowed_directories'') AS d', optimize := true) AS p",
		"SELECT json_serialize_plan('SELECT * FROM " + strings.ReplaceAll(q(other), "'", "''") + "') AS p FROM rows",
	} {
		for _, path := range []string{"/api/v1/query", "/api/v1/query/export"} {
			rec := doRequest(t, svc, tok, path, map[string]any{"namespace": "ns-1", "sql": text}, nil)
			if rec.Code == http.StatusOK {
				t.Errorf("%s admitted %q: %.200s", path, text, rec.Body.String())
			}

			// A refusal may quote the caller's own text; it must not
			// name the root to a caller who did not write it.
			if !strings.Contains(text, root) && strings.Contains(rec.Body.String(), root) {
				t.Errorf("%s: the refusal of %q names the cache root: %s", path, text, rec.Body.String())
			}
		}
	}

	if blocks.total() != 0 {
		t.Fatalf("refused statements fetched %d blocks", blocks.total())
	}
}

// TestGate_CTEsStillAnswerOnTheColdService: WITH as people write it — a
// CTE read by a later one, and a recursive CTE — still works through the
// cold-fetch service and the COPY answer. (The macro coverage test this
// file also carried is TestDeniedScalarFuncs_CoverCatalogMacros in
// gate_path_test.go, identical.)
func TestGate_CTEsStillAnswerOnTheColdService(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 2, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)
	for text, want := range map[string]string{
		"WITH a AS (SELECT i FROM rows), b AS (SELECT count(*) AS n FROM a) SELECT n FROM b":                                            "[[120]]",
		"WITH RECURSIVE t(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM t WHERE n < 4) SELECT count(*) AS c FROM t":                       "[[4]]",
		"WITH RECURSIVE t(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM t WHERE n < 3), u AS (SELECT * FROM t) SELECT sum(n) AS s FROM u": "[[6]]",
		"WITH x AS (WITH y AS (SELECT i FROM rows) SELECT * FROM y) SELECT count(*) AS n FROM x":                                        "[[120]]",
	} {
		rec, res := do(t, svc, tok, "ns-1", text)
		if rec.Code != http.StatusOK || fmt.Sprint(res.Rows) != want {
			t.Fatalf("%q: HTTP %d rows %v (%s), want %s", text, rec.Code, res.Rows, rec.Body.String(), want)
		}
	}
}
