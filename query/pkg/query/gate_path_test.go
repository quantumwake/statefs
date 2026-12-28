package query

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	access "github.com/quantumwake/statefs/query/pkg/access"
)

// The cross-namespace reads these tests pin all name a FILE as if it were
// a table. DuckDB answers an unbound table name that looks like a path
// (a dot, a slash, a glob) with a replacement scan: it opens the file.
// The query cache root holds every namespace's cached blocks, so a name
// the single-namespace gate let through could read another tenant's rows.
// The rig below is a cache root holding two namespaces: ns-1, the
// caller's own, served through the access layer, and ns-2, another
// tenant's, whose block sits in the cache as if an earlier query of
// theirs had fetched it. No test here may see ns-2's rows, its column
// names, or the cache root's path.

// otherTenantSecret is a value only ns-2's block holds.
const otherTenantSecret = "tenant-b-secret-value"

// otherTenantColumn is a column only ns-2's block has.
const otherTenantColumn = "tenant_b_private_column"

// pathRig is a service over a cache root shared by two namespaces.
type pathRig struct {
	svc   *Service
	token string
	root  string
	other string // ns-2's cached block
}

// newPathRig builds the rig: ns-1 answers through the access layer (one
// sealed block plus the stub's tail), and ns-2's block is planted in the
// same cache root.
func newPathRig(t *testing.T) pathRig {
	t.Helper()
	srv := accessStub(t, map[string]any{"firm": "acme"})
	t.Cleanup(srv.Close)
	sdk := client.New(srv.URL, "", nil)
	j := auth.NewJWT([]byte("k"), nil)
	introspect := func(ctx context.Context, token string) (auth.Claims, bool) {
		c, err := j.Validate(ctx, token)
		return c, err == nil
	}

	root := t.TempDir()
	layer, err := access.New(root, 1, access.ReplicaHash{},
		parquetBlocks{src: writeParquetBlock(t, t.TempDir(), 0, 40), watermark: 40}, SDKTail{SDK: sdk})
	if err != nil {
		t.Fatal(err)
	}

	other := filepath.Join(root, "ns-2", "b0.parquet")
	writeOtherTenantBlock(t, other)

	svc := New(sdk, introspect)
	svc.Access = layer
	tok, _ := j.Mint(auth.Claims{"sub": "a", "firm": "acme"}, time.Hour)
	return pathRig{svc: svc, token: tok, root: root, other: other}
}

// writeOtherTenantBlock writes ns-2's block: the same columns as ns-1
// (so a glob over both reads cleanly) plus one only ns-2 has.
func writeOtherTenantBlock(t *testing.T, file string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf(
		`COPY (SELECT i, '%s' AS event, i::DOUBLE AS amount, '%s' AS %s FROM range(0, 5) t(i)) TO '%s' (FORMAT parquet)`,
		otherTenantSecret, otherTenantSecret, otherTenantColumn, escapeLit(file))); err != nil {
		t.Fatal(err)
	}
}

// ident quotes p as a SQL identifier.
func ident(p string) string { return `"` + strings.ReplaceAll(p, `"`, `""`) + `"` }

// lit quotes p as a SQL string literal.
func lit(p string) string { return "'" + escapeLit(p) + "'" }

// crossNamespaceReads answers the statements that tried to read ns-2's
// block (or anything else under the cache root) from a query of ns-1,
// keyed by a short name. Each one names a path as a table somewhere the
// gate must refuse it.
func crossNamespaceReads(rig pathRig) map[string]string {
	other, root := ident(rig.other), rig.root
	glob := ident(filepath.Join(root, "*", "*.parquet"))
	nsGlob := ident(filepath.Join(root, "ns-2", "*.parquet"))
	return map[string]string{
		// The reported hole: a CTE named like the file, read in its own body.
		"cte_self_reference":       "WITH " + other + " AS (SELECT * FROM " + other + ") SELECT * FROM " + other,
		"cte_self_reference_glob":  "WITH " + glob + " AS (SELECT * FROM " + glob + ") SELECT event FROM " + glob,
		"cte_self_reference_ns":    "WITH " + nsGlob + " AS (SELECT * FROM " + nsGlob + ") SELECT event FROM " + nsGlob,
		"cte_self_reference_inner": "WITH x AS (SELECT * FROM " + other + ") , " + other + " AS (SELECT * FROM " + other + ") SELECT * FROM x",
		"cte_recursive_no_union":   "WITH RECURSIVE " + other + " AS (SELECT * FROM " + other + ") SELECT * FROM " + other,
		"cte_recursive_anchor":     "WITH RECURSIVE " + other + " AS (SELECT * FROM " + other + " UNION ALL SELECT * FROM " + other + " WHERE false) SELECT * FROM " + other,
		"cte_in_subquery":          "SELECT * FROM rows WHERE event IN (WITH " + other + " AS (SELECT * FROM " + other + ") SELECT event FROM " + other + ")",
		"cte_in_derived_table":     "SELECT * FROM (WITH " + other + " AS (SELECT * FROM " + other + ") SELECT * FROM " + other + ") s",
		"cte_materialized":         "WITH " + other + " AS MATERIALIZED (SELECT * FROM " + other + ") SELECT * FROM " + other,
		"cte_forward_sibling":      "WITH a AS (SELECT * FROM " + other + "), " + other + " AS (SELECT 1 AS i) SELECT * FROM a",
		"cte_name_is_file_only":    "WITH " + ident("x.parquet") + " AS (SELECT * FROM rows) SELECT * FROM " + ident("x.parquet"),
		// The same trick against a system view: a plain name, so only
		// the scope rule catches it. duckdb_views holds the `rows` view's
		// SQL, with every block path.
		"cte_self_reference_system_view": "WITH duckdb_views AS (SELECT * FROM duckdb_views) SELECT sql FROM duckdb_views",
		"cte_recursive_system_view":      "WITH RECURSIVE duckdb_views AS (SELECT * FROM duckdb_views UNION ALL SELECT * FROM duckdb_views WHERE false) SELECT sql FROM duckdb_views",
		// Aliases do not bind a table name; the path is still unbound.
		"subquery_alias":     "SELECT * FROM (SELECT * FROM rows) AS " + other + ", " + other,
		"values_alias":       "SELECT * FROM (VALUES (1)) AS " + other + "(i), " + other,
		"string_source":      "SELECT * FROM " + lit(rig.other),
		"describe_path":      "DESCRIBE " + other,
		"lateral_path":       "SELECT * FROM rows, LATERAL (SELECT * FROM " + other + ") o",
		"qualified_path":     "SELECT * FROM " + ident("ns-2") + "." + ident("b0.parquet"),
		"file_uri":           "WITH " + ident("file://"+rig.other) + " AS (SELECT * FROM " + ident("file://"+rig.other) + ") SELECT * FROM " + ident("file://"+rig.other),
		"traversal_from_own": "WITH " + ident(filepath.Join(root, "ns-1", "..", "ns-2", "b0.parquet")) + " AS (SELECT * FROM " + ident(filepath.Join(root, "ns-1", "..", "ns-2", "b0.parquet")) + ") SELECT 1",
		"system_view_direct": "SELECT sql FROM duckdb_views",
		// A SHOW node's fixed name is never bound to a CTE, so a CTE of
		// that name must not excuse it.
		"show_ref_cte_name":    "WITH __show_tables_expanded AS (SELECT 1) SELECT * FROM (SHOW ALL TABLES) s",
		"show_ref_timezone":    "WITH timezone AS (SELECT 1) SELECT * FROM (SHOW TIME ZONE) s",
		"system_view_in_scope": "WITH v AS (SELECT 1) SELECT * FROM (WITH duckdb_views AS (SELECT * FROM v) SELECT 1) q, duckdb_views",
	}
}

// leakingFunctions answers the scalar functions and macros that told a
// caller about the server instead of its rows: the cache root (from which
// every namespace's directory follows), the `rows` view's definition with
// its block paths, or the plan of SQL passed as a string, which binds that
// SQL (and so opens the files it names) without the gate ever parsing it.
func leakingFunctions(rig pathRig) map[string]string {
	planOf := func(text string) string { return "SELECT json_serialize_plan(" + lit(text) + ") AS p" }
	return map[string]string{
		"current_setting_allowed_directories": "SELECT current_setting('allowed_directories') AS d",
		"current_setting_temp_directory":      "SELECT current_setting('temp_directory') AS d FROM rows LIMIT 1",
		"current_setting_method_call":         "SELECT 'allowed_directories'.current_setting() AS d",
		"pg_get_viewdef":                      "SELECT pg_get_viewdef(o) AS v FROM (SELECT unnest(range(0, 4096)) AS o) WHERE v IS NOT NULL",
		"json_serialize_plan_other_block":     planOf("SELECT * FROM " + ident(rig.other)),
		"json_serialize_plan_glob":            planOf("SELECT * FROM " + ident(filepath.Join(rig.root, "*", "*.parquet"))),
		"json_serialize_plan_view":            planOf("SELECT * FROM rows"),
		"json_serialize_plan_settings":        planOf("SELECT current_setting('allowed_directories')"),
		"current_query":                       "SELECT current_query() AS q",
		"current_query_qualified":             "SELECT system.main.current_query() AS q",
		"getvariable":                         "SELECT getvariable('x') AS v",
		"current_setting_window":              "SELECT current_setting('allowed_directories') OVER () AS d FROM rows",
	}
}

// leaked answers what a 200 answer gave away, or "" when it gave nothing.
func leaked(rig pathRig, status int, body string) string {
	if status != http.StatusOK {
		return ""
	}

	for _, secret := range []string{otherTenantSecret, otherTenantColumn, rig.root, "b0.parquet"} {
		if strings.Contains(body, secret) {
			return secret
		}
	}

	return ""
}

// TestGate_NoCrossNamespaceRead is the reproduction: on v0.7.0 the CTE
// statements below answered 200 with ns-2's rows. Each must now be
// refused, and no answer may carry ns-2's data or the cache root.
func TestGate_NoCrossNamespaceRead(t *testing.T) {
	rig := newPathRig(t)
	for name, text := range crossNamespaceReads(rig) {
		t.Run(name, func(t *testing.T) {
			rec, _ := do(t, rig.svc, rig.token, "ns-1", text)
			if what := leaked(rig, rec.Code, rec.Body.String()); what != "" {
				t.Fatalf("LEAK (%s) from %q: %.300s", what, text, rec.Body.String())
			}

			if rec.Code == http.StatusOK {
				t.Fatalf("admitted %q: %.300s", text, rec.Body.String())
			}

			if !strings.Contains(text, rig.root) && strings.Contains(rec.Body.String(), rig.root) {
				t.Fatalf("the refusal of %q names the cache root: %s", text, rec.Body.String())
			}
		})
	}
}

// TestGate_NoServerLeakThroughFunctions: the functions that answered the
// cache root, the view's block paths, or a plan over another namespace's
// files are refused.
func TestGate_NoServerLeakThroughFunctions(t *testing.T) {
	rig := newPathRig(t)
	for name, text := range leakingFunctions(rig) {
		t.Run(name, func(t *testing.T) {
			rec, _ := do(t, rig.svc, rig.token, "ns-1", text)
			if what := leaked(rig, rec.Code, rec.Body.String()); what != "" {
				t.Fatalf("LEAK (%s) from %q: %.300s", what, text, rec.Body.String())
			}

			if rec.Code == http.StatusOK {
				t.Fatalf("admitted %q: %.300s", text, rec.Body.String())
			}
		})
	}
}

// TestGate_CTEsStillAnswer: WITH as people write it still works — a CTE
// read by a later one, a recursive CTE, a nested WITH, and a CTE that
// shadows `rows`.
func TestGate_CTEsStillAnswer(t *testing.T) {
	rig := newPathRig(t)
	for text, want := range map[string]string{
		"WITH a AS (SELECT i FROM rows), b AS (SELECT count(*) AS n FROM a) SELECT n FROM b":                                            fmt.Sprintf("[[%d]]", total),
		"WITH RECURSIVE t(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM t WHERE n < 4) SELECT count(*) AS c FROM t":                       "[[4]]",
		"WITH RECURSIVE t(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM t WHERE n < 3), u AS (SELECT * FROM t) SELECT sum(n) AS s FROM u": "[[6]]",
		"WITH x AS (WITH y AS (SELECT i FROM rows) SELECT * FROM y) SELECT count(*) AS n FROM x":                                        fmt.Sprintf("[[%d]]", total),
		"WITH a AS (SELECT 1 AS k) SELECT count(*) AS n FROM rows WHERE i IN (SELECT k FROM a)":                                         "[[1]]",
		"WITH a AS (SELECT i FROM rows) SELECT count(*) AS n FROM a UNION ALL SELECT count(*) FROM a":                                   fmt.Sprintf("[[%d] [%d]]", total, total),
		"SELECT count(*) AS n FROM (SELECT * FROM rows) AS sub":                                                                         fmt.Sprintf("[[%d]]", total),
	} {
		rec, res := do(t, rig.svc, rig.token, "ns-1", text)
		if rec.Code != http.StatusOK || fmt.Sprint(res.Rows) != want {
			t.Fatalf("%q: HTTP %d rows %v (%s), want %s", text, rec.Code, res.Rows, rec.Body.String(), want)
		}
	}
}

// TestDeniedScalarFuncs_CoverCatalogMacros: every built-in macro whose
// body calls a catalog or settings table function is denied. A macro
// expands at bind time, after the gate, so the table function inside it
// never meets allowedTableFuncs. A DuckDB upgrade that adds one fails here.
func TestDeniedScalarFuncs_CoverCatalogMacros(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	rows, err := db.Query(`SELECT DISTINCT lower(function_name) FROM duckdb_functions()
		WHERE function_type = 'macro' AND regexp_matches(macro_definition, '(duckdb_|pragma_)[a-z_]*\(')`)
	if err != nil {
		t.Fatal(err)
	}

	defer rows.Close()
	found := 0
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}

		found++
		if !deniedScalarFuncs[name] {
			t.Errorf("macro %s reads a catalog table function and is not denied", name)
		}
	}

	if found == 0 {
		t.Fatal("no catalog macros found: the query that lists them is wrong")
	}
}

// TestLockDown_ReadsOnlyTheViewFiles is the second wall, tested without
// the first: the gate is skipped, and the locked DuckDB itself must refuse
// to open any file but the ones the view binds, while `rows` still reads.
func TestLockDown_ReadsOnlyTheViewFiles(t *testing.T) {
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
		viewSQL:    "CREATE VIEW rows AS SELECT * FROM read_parquet([" + lit(mine) + "])",
	}
	if _, err := lockDown(ctx, conn, plan); err != nil {
		t.Fatal(err)
	}

	var n int
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM rows").Scan(&n); err != nil || n != 3 {
		t.Fatalf("rows must still read: n=%d err=%v", n, err)
	}

	// Extension autoloading is off, so a function from an extension that
	// is not built in fails at once instead of fetching it. The settings
	// are checked first, so this test never reaches the network.
	for _, setting := range []string{"autoinstall_known_extensions", "autoload_known_extensions"} {
		var on bool
		if err := conn.QueryRowContext(ctx, "SELECT current_setting('"+setting+"')").Scan(&on); err != nil || on {
			t.Fatalf("%s = %v (%v), want false", setting, on, err)
		}
	}

	var stem string
	if err := conn.QueryRowContext(ctx, "SELECT stem('running', 'english')").Scan(&stem); err == nil {
		t.Fatalf("an extension function answered %q with autoloading off", stem)
	}

	for _, text := range []string{
		"SELECT * FROM " + lit(rig.other),
		"SELECT * FROM " + lit(filepath.Join(rig.root, "*", "*.parquet")),
		"SELECT * FROM " + lit(filepath.Join(scratch, "..", "ns-2", "b0.parquet")),
		"SELECT * FROM " + lit(filepath.Join(filepath.Dir(mine), "..", "ns-2", "b0.parquet")),
		// DuckDB 1.3.2 checks a directory by prefix and lets "/./.." climb
		// out of it; no directory is allowed, and an exact file is not
		// a prefix.
		"SELECT * FROM " + lit(filepath.Dir(mine)+"/./../ns-2/b0.parquet"),
		"SELECT * FROM " + lit(mine+"/./../../ns-2/b0.parquet"),
		"SELECT * FROM " + lit(rig.root+"/./ns-2/b0.parquet"),
		"SELECT * FROM read_parquet(" + lit(rig.other) + ")",
		"SELECT * FROM glob(" + lit(filepath.Join(rig.root, "*")) + ")",
		"SELECT * FROM read_text(" + lit(rig.other) + ")",
	} {
		var got any
		err := conn.QueryRowContext(ctx, text).Scan(&got)
		if err == nil || !strings.Contains(err.Error(), "Permission Error") {
			t.Errorf("the locked DuckDB opened %q: got %v err %v", text, got, err)
		}
	}
}
