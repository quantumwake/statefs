package query

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

// gateCap is the row cap the statement tests run under.
const gateCap = 100

// gateConn answers a locked DuckDB connection whose `rows` holds 1000
// rows — more than gateCap, so a statement that escapes the cap shows it.
func gateConn(t *testing.T) *sql.Conn {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { db.Close() })
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { conn.Close() })
	for _, stmt := range []string{
		"CREATE VIEW rows AS SELECT i, 'e' || (i % 3) AS event FROM range(1000) t(i)",
		"SET enable_external_access=false",
		"SET lock_configuration=true",
	} {
		if _, err := conn.ExecContext(context.Background(), stmt); err != nil {
			t.Fatal(err)
		}
	}

	return conn
}

// countRows runs a checked statement and answers how many rows it gave.
func countRows(t *testing.T, conn *sql.Conn, checked checkedStatement) int {
	t.Helper()
	rows, err := conn.QueryContext(context.Background(), checked.sql)
	if err != nil {
		t.Fatalf("admitted statement %q did not run: %v", checked.sql, err)
	}

	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}

	return n
}

// TestCheckStatement_Admits: the statements the gate admits, the kind it
// gives each, whether it appended the cap, and — the property that
// matters — that no admitted data statement answers more than the cap.
func TestCheckStatement_Admits(t *testing.T) {
	conn := gateConn(t)
	cases := []struct {
		sql    string
		kind   statementKind
		capped bool
	}{
		{"SELECT * FROM rows", kindData, true},
		{"select * from rows;", kindData, true},
		{"FROM rows", kindData, true},
		{"SELECT * FROM rows LIMIT 5", kindData, false},
		{"SELECT * FROM rows LIMIT 100", kindData, false},
		{"SELECT * FROM rows LIMIT 0", kindData, false},
		{"SELECT * FROM rows LIMIT 5 OFFSET 2", kindData, false},
		{"SELECT * FROM rows OFFSET 3", kindData, true},
		{"SELECT * FROM rows ORDER BY i DESC", kindData, true},
		{"SELECT event, count(*) FROM rows GROUP BY event", kindData, true},
		// Only the OUTERMOST limit counts: a subquery's or a CTE's is not
		// the result's, and the cap is appended.
		{"SELECT * FROM (SELECT * FROM rows LIMIT 1000000) t", kindData, true},
		{"WITH x AS (SELECT * FROM rows LIMIT 1000000) SELECT * FROM x", kindData, true},
		{"SELECT * FROM rows WHERE i IN (SELECT i FROM rows LIMIT 1000000)", kindData, true},
		// A MATERIALIZED CTE puts the main query under a CTE_NODE.
		{"WITH x AS MATERIALIZED (SELECT * FROM rows) SELECT * FROM x", kindData, true},
		{"WITH x AS MATERIALIZED (SELECT * FROM rows) SELECT * FROM x LIMIT 5", kindData, false},
		{"WITH x AS MATERIALIZED (SELECT * FROM rows LIMIT 5) SELECT * FROM x", kindData, true},
		{"WITH x AS MATERIALIZED (SELECT * FROM rows), y AS MATERIALIZED (SELECT * FROM x) SELECT * FROM y", kindData, true},
		// A set operation's limit applies to the whole set.
		{"SELECT i FROM rows UNION ALL SELECT i FROM rows", kindData, true},
		{"SELECT i FROM rows UNION ALL SELECT i FROM rows LIMIT 7", kindData, false},
		{"SELECT i FROM rows EXCEPT SELECT i FROM rows WHERE i < 10", kindData, true},
		// A trailing line comment ends at the newline the cap goes after.
		{"SELECT * FROM rows -- the cap must not be swallowed", kindData, true},
		{"SELECT * FROM rows /* closed */", kindData, true},
		// Catalog statements: no cap, and a kind of their own when exact.
		{"DESCRIBE rows", kindDescribeRows, false},
		{"desc rows", kindDescribeRows, false},
		{"SHOW rows", kindDescribeRows, false},
		{"DESCRIBE TABLE rows", kindDescribeRows, false},
		{`DESCRIBE "ROWS"`, kindDescribeRows, false},
		{"DESCRIBE rows;", kindDescribeRows, false},
		{"SHOW TABLES", kindShowTables, false},
		{"show tables;", kindShowTables, false},
		{"DESCRIBE SELECT i FROM rows", kindData, false},
		{"SUMMARIZE rows", kindData, false},
	}

	for _, c := range cases {
		checked, err := checkStatement(context.Background(), conn, c.sql, gateCap)
		if err != nil {
			t.Fatalf("%q refused: %v", c.sql, err)
		}

		if checked.kind != c.kind || checked.capped != c.capped {
			t.Fatalf("%q: kind %d capped %v, want kind %d capped %v", c.sql, checked.kind, checked.capped, c.kind, c.capped)
		}

		if checked.kind == kindShowTables {
			continue // lists tables; checked over the empty view by the service tests
		}

		if n := countRows(t, conn, checked); n > gateCap {
			t.Fatalf("%q answered %d rows, more than the cap %d", c.sql, n, gateCap)
		}
	}
}

// TestCheckStatement_RowCapRefusals: an outermost LIMIT that is over the
// cap or not a whole number written out is refused, naming the cap.
func TestCheckStatement_RowCapRefusals(t *testing.T) {
	conn := gateConn(t)
	for _, bad := range []string{
		"SELECT * FROM rows LIMIT 101",
		"SELECT * FROM rows LIMIT 1000000",
		"SELECT * FROM rows LIMIT ALL",
		"SELECT * FROM rows LIMIT NULL",
		"SELECT * FROM rows LIMIT 10%",
		"SELECT * FROM rows LIMIT 1+1",
		"SELECT * FROM rows LIMIT '5'",
		"SELECT * FROM rows LIMIT 5::BIGINT",
		"SELECT * FROM rows LIMIT -1",
		"SELECT * FROM rows LIMIT (SELECT 5)",
		"SELECT * FROM rows LIMIT 99999999999999999999",
		"SELECT i FROM rows UNION ALL SELECT i FROM rows LIMIT 1000",
		"WITH x AS (SELECT * FROM rows) SELECT * FROM x LIMIT 500",
		"WITH x AS MATERIALIZED (SELECT * FROM rows) SELECT * FROM x LIMIT 500",
	} {
		_, err := checkStatement(context.Background(), conn, bad, gateCap)
		if err == nil {
			t.Fatalf("%q admitted past the row cap", bad)
		}

		if !errors.Is(err, errRowCap) && !strings.Contains(err.Error(), "row cap") {
			t.Fatalf("%q refused, but not by the row cap: %v", bad, err)
		}

		if !strings.Contains(err.Error(), "100") {
			t.Fatalf("%q: the refusal must name the cap: %v", bad, err)
		}
	}
}

// TestCheckStatement_CannotHideTheCap: attempts to make the appended cap
// part of a comment, a string or a second statement. Each is refused, or
// admitted only with the cap in force — never run uncapped.
func TestCheckStatement_CannotHideTheCap(t *testing.T) {
	conn := gateConn(t)
	for _, sneaky := range []string{
		"SELECT * FROM rows /* never closed",
		"SELECT * FROM rows /* never closed */ /*",
		"SELECT * FROM rows --",
		"SELECT * FROM rows;\n-- trailing",
		"SELECT * FROM rows; SELECT * FROM rows",
		"SELECT * FROM rows;;",
		"SELECT * FROM rows WHERE event <> '",
		"SELECT * FROM rows WHERE event <> $$",
		"SELECT * FROM rows LIMIT 5; SELECT * FROM rows",
		"SELECT * FROM rows\\",
	} {
		checked, err := checkStatement(context.Background(), conn, sneaky, gateCap)
		if err != nil {
			continue
		}

		if n := countRows(t, conn, checked); n > gateCap {
			t.Fatalf("%q ran past the cap: %d rows (as %q)", sneaky, n, checked.sql)
		}
	}
}

// TestCheckStatement_CatalogEscapes: DESCRIBE and SHOW are refused when
// they name anything but `rows` — a file, a function, another catalog or
// schema, a catalog listing — and never reach a view. The refusal of a
// DESCRIBE/SHOW form names the supported ones.
func TestCheckStatement_CatalogEscapes(t *testing.T) {
	conn := gateConn(t)
	for _, bad := range []string{
		"DESCRIBE read_parquet('/cache/other/b0.parquet')",
		"DESCRIBE SELECT * FROM read_csv('/etc/passwd')",
		"DESCRIBE SELECT * FROM rows, read_csv('/etc/passwd')",
		"DESCRIBE 'x.parquet'",
		"DESCRIBE '/cache/other/b0.parquet'",
		"DESCRIBE main.rows",
		"DESCRIBE memory.main.rows",
		"DESCRIBE postings",
		"DESCRIBE",
		"SHOW somecatalog.main.rows",
		"SHOW ALL TABLES",
		"SHOW DATABASES",
		"SHOW",
		"SHOW TABLES LIKE 'r%'",
		"SHOW TABLES FROM main",
		"SHOW COLUMNS FROM rows",
		"SHOW SELECT * FROM glob('/*')",
		"SHOW TABLES; SELECT * FROM read_csv('/etc/passwd')",
		"SUMMARIZE read_csv('/etc/passwd')",
		"SUMMARIZE SELECT * FROM parquet_metadata('/cache/*/*.parquet')",
		"DESC (SELECT * FROM read_text('/etc/passwd'))",
		"PRAGMA table_info('rows')",
		// SHOW TABLES's fixed catalog name is admitted for that exact
		// statement only, never as a table elsewhere or under a CTE.
		`SELECT * FROM "tables"`,
		`WITH x AS (SELECT * FROM "tables") SELECT * FROM x`,
		// DESCRIBE of a query goes through every rule of the gate,
		// the server-introspection functions included.
		"DESCRIBE SELECT current_setting('temp_directory') FROM rows",
		"SUMMARIZE SELECT json_serialize_plan('SELECT 1') FROM rows",
	} {
		_, err := checkStatement(context.Background(), conn, bad, gateCap)
		if err == nil {
			t.Fatalf("catalog escape admitted: %q", bad)
		}

		switch leadingKeyword(bad) {
		case "DESCRIBE", "DESC", "SHOW":
			if !strings.Contains(err.Error(), catalogHint) {
				t.Fatalf("%q: the refusal must name DESCRIBE rows and SHOW TABLES: %v", bad, err)
			}
		}
	}
}

// TestCheckStatement_SameOnTheSharedParser: the preflight's shared parser
// gives the same answer as an executing connection, so the kind it picks
// the view by is the kind executeLocked checks again.
func TestCheckStatement_SameOnTheSharedParser(t *testing.T) {
	conn := gateConn(t)
	svc := &Service{MaxRows: gateCap}
	for _, text := range []string{"SELECT * FROM rows", "DESCRIBE rows", "SHOW TABLES", "SELECT * FROM rows LIMIT 3"} {
		fromParser, err := svc.preflight(context.Background(), text, gateCap)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}

		fromConn, err := checkStatement(context.Background(), conn, text, gateCap)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}

		if fromParser != fromConn {
			t.Fatalf("%q: parser %+v, connection %+v", text, fromParser, fromConn)
		}
	}
}
