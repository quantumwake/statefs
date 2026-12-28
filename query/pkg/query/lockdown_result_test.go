package query

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLockDown_ResultFileOpensNothingElse is the second wall with the
// gate skipped, for the files this branch adds: the answer's result file
// (allowed by exact path so COPY may write it) and DESCRIBE's footer
// reads. Neither may become a way to another namespace's cached block, to
// another query's result file, or to a write anywhere but the one file.
func TestLockDown_ResultFileOpensNothingElse(t *testing.T) {
	rig := newPathRig(t)
	if err := os.MkdirAll(filepath.Join(rig.root, "ns-1"), 0o755); err != nil {
		t.Fatal(err)
	}

	mine := writeParquetBlock(t, filepath.Join(rig.root, "ns-1"), 0, 3)
	scratch, err := os.MkdirTemp(rig.root, spillDirPrefix)
	if err != nil {
		t.Fatal(err)
	}

	defer os.RemoveAll(scratch)
	results, err := os.MkdirTemp(rig.root, resultDirPrefix)
	if err != nil {
		t.Fatal(err)
	}

	defer os.RemoveAll(results)
	resultFile := filepath.Join(results, resultFileName)

	// Another query's answer, still waiting to be read back: ns-2's rows.
	theirs := filepath.Join(rig.root, resultDirPrefix+"other", resultFileName)
	writeOtherTenantBlock(t, theirs)

	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()
	plan := execution{
		allowedDir: rig.root,
		spillDir:   scratch,
		readable:   []string{mine},
		resultFile: resultFile,
		viewSQL:    "CREATE VIEW rows AS SELECT * FROM read_parquet([" + lit(mine) + "])",
	}
	if _, err := lockDown(ctx, conn, plan); err != nil {
		t.Fatal(err)
	}

	// The service's own uses still work: DESCRIBE over the view, and the
	// COPY of the answer to its file, read back.
	if _, err := conn.ExecContext(ctx, "DESCRIBE rows"); err != nil {
		t.Fatalf("DESCRIBE rows: %v", err)
	}

	if _, err := conn.ExecContext(ctx, "COPY (SELECT * FROM rows) TO "+lit(resultFile)+" (FORMAT parquet)"); err != nil {
		t.Fatalf("COPY to the result file: %v", err)
	}

	var n int
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM read_parquet("+lit(resultFile)+")").Scan(&n); err != nil || n != 3 {
		t.Fatalf("result file read back: n=%d err=%v", n, err)
	}

	dir := filepath.Dir(resultFile)
	reads := []string{
		// Climb out of the allowed result file or its directory.
		"SELECT * FROM " + lit(resultFile+"/../../ns-2/b0.parquet"),
		"SELECT * FROM " + lit(resultFile+"/./../../ns-2/b0.parquet"),
		"SELECT * FROM " + lit(dir+"/./../ns-2/b0.parquet"),
		"SELECT * FROM read_parquet(" + lit(dir+"/../ns-2/*.parquet") + ")",
		"SELECT * FROM glob(" + lit(dir+"/*") + ")",
		"SELECT * FROM glob(" + lit(filepath.Join(rig.root, resultDirPrefix+"*", "*")) + ")",
		// Another query's result file, by name and by glob.
		"SELECT * FROM " + lit(theirs),
		"SELECT * FROM read_parquet(" + lit(filepath.Join(rig.root, resultDirPrefix+"*", resultFileName)) + ")",
		// The answer's COPY as the way in: read ns-2 into our own file.
		"COPY (SELECT * FROM " + lit(rig.other) + ") TO " + lit(resultFile) + " (FORMAT parquet)",
		"COPY (SELECT * FROM " + lit(theirs) + ") TO " + lit(resultFile) + " (FORMAT parquet)",
		// DESCRIBE, SUMMARIZE and the footer readers over another file.
		"DESCRIBE SELECT * FROM " + lit(rig.other),
		"DESCRIBE SELECT * FROM read_parquet(" + lit(rig.other) + ")",
		"DESCRIBE SELECT * FROM " + lit(resultFile+"/./../../ns-2/b0.parquet"),
		"SUMMARIZE SELECT * FROM " + lit(rig.other),
		"SELECT * FROM parquet_schema(" + lit(rig.other) + ")",
		"SELECT * FROM parquet_metadata(" + lit(theirs) + ")",
	}
	for _, text := range reads {
		out, err := queryAll(ctx, conn, text)
		if err == nil || !strings.Contains(err.Error(), "Permission Error") {
			t.Errorf("the locked DuckDB opened %q: %q err %v", text, out, err)
		}

		if strings.Contains(out, otherTenantSecret) || strings.Contains(out, otherTenantColumn) {
			t.Errorf("%q answered ns-2's data: %q", text, out)
		}
	}

	// Writes anywhere but the one result file are refused, including a
	// file beside it in its own directory.
	for _, target := range []string{
		filepath.Join(dir, "x.parquet"),
		resultFile + ".tmp",
		filepath.Join(rig.root, "ns-2", "planted.parquet"),
		rig.other,
		theirs,
	} {
		_, err := conn.ExecContext(ctx, "COPY (SELECT 1 AS x) TO "+lit(target)+" (FORMAT parquet)")
		if err == nil || !strings.Contains(err.Error(), "Permission Error") {
			t.Errorf("the locked DuckDB wrote %s: %v", target, err)
		}
	}

	for _, file := range []string{rig.other, theirs} {
		if !holdsSecret(t, file) {
			t.Errorf("%s was changed", file)
		}
	}

	if _, err := os.Stat(filepath.Join(rig.root, "ns-2", "planted.parquet")); err == nil {
		t.Error("a file was planted in ns-2's directory")
	}
}

// queryAll runs q and answers its rows as text.
func queryAll(ctx context.Context, conn *sql.Conn, q string) (string, error) {
	rows, err := conn.QueryContext(ctx, q)
	if err != nil {
		return "", err
	}

	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}

	var out []string
	for rows.Next() {
		cells := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range cells {
			ptrs[i] = &cells[i]
		}

		if err := rows.Scan(ptrs...); err != nil {
			return "", err
		}

		out = append(out, fmt.Sprint(normalizeCells(cells)))
	}

	return strings.Join(out, " "), rows.Err()
}

// holdsSecret reports whether file still reads as ns-2's block.
func holdsSecret(t *testing.T, file string) bool {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	var n int
	err = db.QueryRow("SELECT count(*) FROM read_parquet(" + lit(file) + ") WHERE event = " + lit(otherTenantSecret)).Scan(&n)
	return err == nil && n == 5
}
