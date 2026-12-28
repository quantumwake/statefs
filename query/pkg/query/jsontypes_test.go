package query

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	accesspkg "github.com/quantumwake/statefs/query/pkg/access"
)

// viewOver builds the `rows` view the way lockDown does: bindViewSQL over
// one Parquet block (from blockSQL) and one JSONL tail, then
// pinJSONStrings, then the view. It answers the connection.
func viewOver(t *testing.T, blockSQL, tail string) (*sql.Conn, string) {
	t.Helper()
	dir := t.TempDir()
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

	v := &accesspkg.View{TailFile: filepath.Join(dir, "it's tail.jsonl")} // a quote in the path
	if err := os.WriteFile(v.TailFile, []byte(tail), 0o644); err != nil {
		t.Fatal(err)
	}
	if blockSQL != "" {
		b := filepath.Join(dir, "b0.parquet")
		if _, err := conn.ExecContext(context.Background(), fmt.Sprintf("COPY (%s) TO '%s' (FORMAT parquet)", blockSQL, escapeLit(b))); err != nil {
			t.Fatal(err)
		}
		v.BlockFiles = []string{b}
	}
	stmt, _, err := pinJSONStrings(context.Background(), conn, bindViewSQL(v, castPlan{}), nil, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), stmt); err != nil {
		t.Fatalf("bind %s: %v", stmt, err)
	}
	return conn, stmt
}

func column(t *testing.T, conn *sql.Conn, q string) []string {
	t.Helper()
	rows, err := conn.QueryContext(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s.String)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// The production case (2026-12-14, the games-studio conversation): the
// sealed block holds `to` = "everyone", the tail's only `to` is a session
// UUID. Without the pin the tail binds `to` as UUID, and SELECT * fails
// with "Could not convert string 'everyone' to INT128".
func TestPinJSONStrings_UUIDInTailUnionsWithBlockStrings(t *testing.T) {
	conn, _ := viewOver(t,
		"SELECT 0::BIGINT AS seq, 'everyone' AS \"to\"",
		`{"seq": 1, "to": "25FDE3BF-8C08-4B6A-957B-23FEAF07EE33"}`+"\n")
	got := column(t, conn, `SELECT "to" FROM rows ORDER BY seq`)
	// the text as written: not lower-cased by a UUID round trip
	if strings.Join(got, ",") != "everyone,25FDE3BF-8C08-4B6A-957B-23FEAF07EE33" {
		t.Fatalf("got %v", got)
	}
	if typ := column(t, conn, `SELECT typeof("to") FROM rows LIMIT 1`); typ[0] != "VARCHAR" {
		t.Fatalf("type %v", typ)
	}
}

// Dates, times and timestamps in strings are strings too.
func TestPinJSONStrings_DateLikeStringsKeepTheirText(t *testing.T) {
	conn, _ := viewOver(t, "",
		`{"d": "2026-12-13", "ts": "2026-12-13T10:00:00Z", "tm": "10:00:00", "n": 3, "x": 1.5, "b": true, "s": "plain"}`+"\n")
	got := column(t, conn, `SELECT concat_ws('|', d, ts, tm, typeof(n), typeof(x), typeof(b), s) FROM rows`)
	if got[0] != "2026-12-13|2026-12-13T10:00:00Z|10:00:00|BIGINT|DOUBLE|BOOLEAN|plain" {
		t.Fatalf("got %v", got)
	}
}

// A file with no string-born column is read exactly as before.
func TestPinJSONStrings_NoChangeWhenNothingIsGuessed(t *testing.T) {
	_, stmt := viewOver(t, "SELECT 0::BIGINT AS seq, 'a' AS s", `{"seq": 1, "s": "b"}`+"\n")
	if !strings.Contains(stmt, "read_json_auto(") || !strings.Contains(stmt, "sample_size=-1") || strings.Contains(stmt, "columns=") {
		t.Fatalf("rewrote a read that needed no column list: %s", stmt)
	}
}

// The filtered path's tail (tailSourceSQL) is pinned the same way.
func TestPinJSONStrings_FilteredTailSource(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "tail.jsonl")
	os.WriteFile(f, []byte(`{"to": "25fde3bf-8c08-4b6a-957b-23feaf07ee33"}`+"\n"), 0o644)
	db, _ := sql.Open("duckdb", "")
	defer db.Close()
	stmt, _, err := pinJSONStrings(context.Background(), db, tailSourceSQL(f, 7, positionColumn), nil, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var typ, pos string
	if err := db.QueryRow("SELECT typeof(\"to\"), CAST("+positionColumn+" AS VARCHAR) FROM ("+stmt+")").Scan(&typ, &pos); err != nil {
		t.Fatal(err)
	}
	if typ != "VARCHAR" || pos != "7" {
		t.Fatalf("type %s position %s (%s)", typ, pos, stmt)
	}
}

// Nested guesses: a struct field, a list, and a list of structs. A block
// stores a nested value as JSON text, and the union casts that text to
// the tail's type.
func TestPinJSONStrings_NestedGuesses(t *testing.T) {
	const u = "25fde3bf-8c08-4b6a-957b-23feaf07ee33"
	cases := []struct{ name, block, tail string }{
		{"struct", `SELECT 0::BIGINT AS seq, '{"to":"everyone"}' AS m`, `{"seq":1,"m":{"to":"` + u + `"}}`},
		{"list", `SELECT 0::BIGINT AS seq, '["everyone"]' AS m`, `{"seq":1,"m":["` + u + `"]}`},
		{"list of struct", `SELECT 0::BIGINT AS seq, '[{"at":"x"}]' AS m`, `{"seq":1,"m":[{"at":"2026-12-13T10:00:00Z"}]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conn, stmt := viewOver(t, c.block, c.tail+"\n")
			got := column(t, conn, `SELECT CAST(m AS VARCHAR) FROM rows ORDER BY seq`)
			if len(got) != 2 {
				t.Fatalf("got %v (%s)", got, stmt)
			}
		})
	}
}

func TestStringTyped(t *testing.T) {
	for in, want := range map[string]string{
		`UUID`:                                  `VARCHAR`,
		`TIMESTAMP WITH TIME ZONE`:              `VARCHAR`,
		`TIMESTAMP_NS[]`:                        `VARCHAR[]`,
		`STRUCT("to" UUID, n BIGINT)`:           `STRUCT("to" VARCHAR, n BIGINT)`,
		`STRUCT("DATE" DATE, "a""UUID" UUID)[]`: `STRUCT("DATE" VARCHAR, "a""UUID" VARCHAR)[]`,
		`STRUCT(updated BIGINT, "x" TIME)`:      `STRUCT(updated BIGINT, "x" VARCHAR)`,
		`MAP(VARCHAR, JSON)`:                    `MAP(VARCHAR, JSON)`,
		`DECIMAL(18,3)`:                         `DECIMAL(18,3)`,
	} {
		if got, _ := stringTyped(in); got != want {
			t.Errorf("%s: got %s want %s", in, got, want)
		}
	}
}

// Keys that differ only by case are renamed by the reader (a_1); explicit
// columns would read the renamed one as NULL, so the read is left as it was.
func TestPinJSONStrings_CaseDuplicateKeysKeepTheAutoRead(t *testing.T) {
	_, stmt := viewOver(t, "", `{"d":"2026-12-13","A":1,"a":2}`+"\n")
	if !strings.Contains(stmt, "sample_size=-1") || strings.Contains(stmt, "columns=") {
		t.Fatalf("rewrote a read with case-duplicate keys: %s", stmt)
	}
}

// A column the reader did not return is added under the spelling first
// written in the tail. The folded name is not the JSON key.
func TestJSONColumnsAddsAMissedColumnUnderItsWrittenName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tail.jsonl")
	if err := os.WriteFile(path, []byte("{\"a\":1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	stmt := "SELECT * FROM read_json_auto('" + escapeLit(path) + "')"
	out, _, err := pinJSONStrings(context.Background(), db, stmt, nil,
		map[string]string{"newtext": "VARCHAR"},
		map[string]string{"newtext": "NewText"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(out, "'NewText': 'VARCHAR'") || strings.Contains(out, "'newtext'") {
		t.Fatalf("folded name in the column list: %s", out)
	}

	if !strings.Contains(out, "sample_size=-1") {
		t.Fatalf("the read does not cover the whole file: %s", out)
	}
}
