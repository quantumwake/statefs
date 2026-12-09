package query

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSpill_ReadsEveryNamespaceDirectoryAndCleansUp: the per-query spill
// directory must not hide any cache path from DuckDB (its allowed-path
// check uses the nearest entry that sorts before a path, see
// spillDirPrefix), DuckDB must really spill into it under a small
// memory_limit, and it is gone when the query ends. The view's files are
// the plan's readable list: the locked DuckDB opens nothing else
// (allowed_paths, lockDown).
func TestSpill_ReadsEveryNamespaceDirectoryAndCleansUp(t *testing.T) {
	root := t.TempDir()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	// Namespace directories that sort before and after the spill
	// directory's would-be neighbours, as access.safeName can name them.
	var files, readable []string
	for _, ns := range []string{"0-first", "Z_upper", "ns-1", "zzzz", "a.b"} {
		dir := filepath.Join(root, ns)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		file := filepath.Join(dir, "b0.parquet")
		stmt := fmt.Sprintf("COPY (SELECT i, md5(i::VARCHAR) || md5((i+1)::VARCHAR) AS s FROM range(300000) t(i)) TO '%s' (FORMAT parquet)", file)
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}

		files = append(files, "'"+escapeLit(file)+"'")
		readable = append(readable, file)
	}

	db.Close()
	svc := &Service{MaxRows: 10, MaxResultBytes: 1 << 20, DuckDBMemoryLimit: 64 << 20}
	out, err := svc.executeLocked(context.Background(), execution{
		allowedDir: root,
		readable:   readable,
		viewSQL:    "CREATE VIEW rows AS SELECT * FROM read_parquet([" + strings.Join(files, ", ") + "])",
		// A full sort of 1.5M rows of 64-byte strings does not fit in
		// 64 MiB: it completes only by spilling. (48 MiB failed about one run
		// in five: the window operator asked for an 8 MiB block it could not
		// spill.)
		userSQL: "SELECT count(*) AS n, min(r) AS lo FROM (SELECT s, row_number() OVER (ORDER BY s DESC) AS r FROM rows)",
		started: time.Now(),
	})
	if err != nil {
		t.Fatalf("query over every namespace directory under a small memory_limit: %v", err)
	}

	if rows := resultRows(t, out); fmt.Sprint(rows) != "[[1500000 1]]" {
		t.Fatalf("rows = %v, want [[1500000 1]]", rows)
	}

	for _, prefix := range []string{spillDirPrefix, resultDirPrefix} {
		leftovers, _ := filepath.Glob(filepath.Join(root, prefix+"*"))
		if len(leftovers) != 0 {
			t.Fatalf("directories left behind: %v", leftovers)
		}
	}
}

// TestRemoveLeftoverSpill: what a killed process left (spill and result
// directories) is removed at start,
// and nothing else under the root is touched.
func TestRemoveLeftoverSpill(t *testing.T) {
	root := t.TempDir()
	keep := filepath.Join(root, "ns-1", "b0.parquet")
	if err := os.MkdirAll(filepath.Dir(keep), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	var leftovers []string
	for _, name := range []string{spillDirPrefix + "123", resultDirPrefix + "456"} {
		leftover := filepath.Join(root, name)
		if err := os.MkdirAll(leftover, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(leftover, "duckdb_temp_storage.tmp"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}

		leftovers = append(leftovers, leftover)
	}

	RemoveLeftoverSpill(root)
	for _, leftover := range leftovers {
		if _, err := os.Stat(leftover); !os.IsNotExist(err) {
			t.Fatalf("leftover directory still there: %v", err)
		}
	}

	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("a cached block was removed: %v", err)
	}
}
