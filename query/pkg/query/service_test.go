package query

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	access "github.com/quantumwake/statefs/query/pkg/access"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

const total = 120

// stubCluster serves directory route+meta and the member read API.
func stubCluster(t *testing.T, nsScope map[string]any) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/v1/cluster/route/{id}", func(w http.ResponseWriter, r *http.Request) {
		self := "http://" + r.Host
		_ = json.NewEncoder(w).Encode(map[string]any{
			"node_id": "g", "base_url": self, "primary": map[string]any{"base_url": self},
		})
	})
	mux.HandleFunc("GET /api/v1/cluster/namespaces/{ns}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"namespace": r.PathValue("ns"), "node_id": "g", "scope": nsScope,
		})
	})
	mux.HandleFunc("GET /api/v1/state/{ns}", func(w http.ResponseWriter, r *http.Request) {
		offset := atoiDefault(r.URL.Query().Get("offset"), 0)
		limit := atoiDefault(r.URL.Query().Get("limit"), 0)
		recs := []map[string]any{}
		for i := offset; i < offset+limit && i < total; i++ {
			recs = append(recs, map[string]any{"i": i, "event": []string{"login", "click", "buy"}[i%3], "amount": float64(i)})
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"records": recs, "total_rows": total,
			"has_more": offset+len(recs) < total, "next_offset": offset + len(recs),
		})
	})

	return httptest.NewServer(mux)
}

func atoiDefault(s string, d int) int {
	n := d
	_, _ = json.Number(s).Int64()
	if v, err := json.Number(s).Int64(); err == nil {
		n = int(v)
	}

	return n
}

func newSvc(t *testing.T, nsScope map[string]any) (*Service, *auth.JWT, func()) {
	t.Helper()
	srv := stubCluster(t, nsScope)
	sdk := client.New(srv.URL, "", nil)
	j := auth.NewJWT([]byte("k"), nil)
	introspect := func(ctx context.Context, token string) (auth.Claims, bool) {
		c, err := j.Validate(ctx, token)
		return c, err == nil
	}

	return New(sdk, introspect), j, srv.Close
}

func do(t *testing.T, svc *Service, token, ns, sql string) (*httptest.ResponseRecorder, QueryResult) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"namespace": ns, "sql": sql})
	req := httptest.NewRequest("POST", "/api/v1/query", strings.NewReader(string(body)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	var out QueryResult
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

// TestQueryScopedAggregate: an in-scope caller runs a GROUP BY and gets
// server-side DuckDB results over the namespace snapshot.
func TestQueryScopedAggregate(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "acme", "sub": "alice"}, time.Hour)
	rec, out := do(t, svc, tok, "ns", "SELECT event, count(*) AS n FROM rows GROUP BY event ORDER BY event")
	if rec.Code != http.StatusOK {
		t.Fatalf("code %d: %s", rec.Code, rec.Body)
	}

	if out.Scanned != total || len(out.Rows) != 3 {
		t.Fatalf("scanned=%d rows=%d, want %d scanned / 3 groups", out.Scanned, len(out.Rows), total)
	}

	if out.Columns[0] != "event" || out.Columns[1] != "n" {
		t.Fatalf("columns = %v", out.Columns)
	}
}

// TestQueryScopeDenied: a caller whose claims don't match the namespace
// scope is refused BEFORE any data is touched.
func TestQueryScopeDenied(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "other", "sub": "bob"}, time.Hour)
	rec, _ := do(t, svc, tok, "ns", "SELECT * FROM rows")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("out-of-scope query code = %d, want 403", rec.Code)
	}
}

// TestQueryNoBearer: unauthenticated is rejected.
func TestQueryNoBearer(t *testing.T) {
	svc, _, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	rec, _ := do(t, svc, "", "ns", "SELECT * FROM rows")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no-bearer code = %d, want 401", rec.Code)
	}
}

// TestQueryExternalAccessDisabled: the caller's SQL cannot read the
// filesystem (external access is locked after the snapshot loads).
func TestQueryExternalAccessDisabled(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "acme"}, time.Hour)
	rec, _ := do(t, svc, tok, "ns", "SELECT * FROM read_csv('/etc/passwd')")
	if rec.Code == http.StatusOK {
		t.Fatal("filesystem read succeeded — external access not locked")
	}
}

func TestMain(m *testing.M) {
	// DuckDB opens are slow on first init; give the suite headroom.
	context.Background()
	m.Run()
}

// TestQueryRejectsWrites: the statement allowlist blocks anything that is
// not a single read-only query — before DuckDB is even opened.
func TestQueryRejectsWrites(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "acme"}, time.Hour)
	for _, bad := range []string{
		"CREATE TABLE x (a int)",
		"INSERT INTO rows VALUES (1)",
		"ATTACH 'evil.db'",
		"COPY rows TO '/tmp/x.csv'",
		"INSTALL httpfs",
		"SELECT 1; DROP TABLE rows",
		"SET enable_external_access=true",
	} {
		rec, _ := do(t, svc, tok, "ns", bad)
		if rec.Code == http.StatusOK {
			t.Fatalf("write/DDL accepted: %q", bad)
		}
	}
}

// TestQueryRejectsCrossNamespace: a query referencing any table other
// than `rows` (a cross-namespace join, a file TVF) is refused by the
// AST gate — one query = one namespace, regardless of join/subquery
// nesting. A self-join or subquery over `rows` is allowed.
func TestQueryRejectsCrossNamespace(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "acme"}, time.Hour)

	// Refused: other table / file functions / nested cross-ref / a bare
	// path source (which DuckDB serializes as a base table name, not a
	// function — the tables check refuses it just as it would any other
	// non-`rows` table).
	for _, bad := range []string{
		"SELECT * FROM rows r JOIN other o ON r.i = o.i",
		"SELECT * FROM read_parquet('/data/x.parquet')",
		"SELECT * FROM rows WHERE i IN (SELECT i FROM secrets)",
		"SELECT * FROM glob('/**')",
		"SELECT * FROM '/data/x.parquet'",
	} {
		rec, out := do(t, svc, tok, "ns", bad)
		if rec.Code == http.StatusOK {
			t.Fatalf("cross-ref accepted: %q -> %+v", bad, out)
		}
	}

	// Allowed: self-join and subquery, both only over `rows`.
	for _, ok := range []string{
		"SELECT a.event FROM rows a JOIN rows b ON a.i = b.i LIMIT 5",
		"SELECT * FROM rows WHERE i IN (SELECT i FROM rows WHERE amount > 0) LIMIT 5",
		"WITH x AS (SELECT event FROM rows) SELECT event, count(*) FROM x GROUP BY event",
	} {
		rec, out := do(t, svc, tok, "ns", ok)
		if rec.Code != http.StatusOK {
			t.Fatalf("legit query over rows refused: %q -> %d %+v", ok, rec.Code, out)
		}
	}
}

// TestQueryRejectsMetadataFunctions: S1 — DuckDB's parquet_metadata and
// its siblings walk PAST a name-prefix/denylist gate because none of them
// start with "read_" and none sat in the old fileFuncs list; over the
// cache root they answer every cached block's column min/max, which in a
// shared deployment is another tenant's data. The allowlist gate refuses
// every one of them regardless of name, because it permits NONE.
func TestQueryRejectsMetadataFunctions(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "acme"}, time.Hour)
	for _, bad := range []string{
		"SELECT * FROM parquet_metadata('/cache/*/*.parquet')",
		"SELECT * FROM parquet_schema('/cache/*/*.parquet')",
		"SELECT * FROM parquet_file_metadata('/cache/*/*.parquet')",
		"SELECT * FROM parquet_kv_metadata('/cache/*/*.parquet')",
		"SELECT * FROM parquet_scan('/cache/*/*.parquet')",
		"SELECT * FROM sniff_csv('/cache/*/*.parquet')",
		"SELECT * FROM read_text('/cache/x')",
		"SELECT * FROM read_blob('/cache/x')",
		"SELECT * FROM list_files('/cache/*')",
		"SELECT * FROM read('/cache/x')",
	} {
		rec, out := do(t, svc, tok, "ns", bad)
		if rec.Code == http.StatusOK {
			t.Fatalf("metadata/file function accepted: %q -> %+v", bad, out)
		}
	}
}

// TestQueryRejectsUnverifiableStatements: S1's second door. DuckDB's
// json_serialize_sql does not FAIL on a statement it cannot serialize — it
// answers {"error": true, …}, and a gate that walked that object found no
// tables and no functions and passed. On the pinned build (1.3.2) only
// SELECT serializes, so any statement carrying a PIVOT or an EXPLAIN takes
// that path, INCLUDING a plain SELECT that merely contains one: before the
// fix, `SELECT * FROM (PIVOT read_csv('<path>') …) x` passed the gate and
// returned the file's contents. The gate now refuses what it cannot read.
func TestQueryRejectsUnverifiableStatements(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "acme"}, time.Hour)
	for _, bad := range []string{
		"PIVOT read_csv('/cache/other/x.csv') ON a USING count(*)",
		"SELECT * FROM (PIVOT read_parquet('/cache/other/x.parquet') ON a USING count(*)) x",
		"WITH t AS (SELECT 1) PIVOT read_csv('/cache/other/x.csv') ON a USING count(*)",
		"EXPLAIN SELECT * FROM read_parquet('/cache/other/x.parquet')",
	} {
		rec, out := do(t, svc, tok, "ns", bad)
		if rec.Code == http.StatusOK {
			t.Fatalf("unverifiable statement accepted: %q -> %+v", bad, out)
		}
	}
}

// TestQueryRejectsCTELaunderedPath: S1's third door. The gate collected
// every CTE name in the statement into ONE flat set and then allowed any
// table sharing one of those names — so a CTE declared where it cannot be
// referenced laundered an arbitrary path past the single-namespace rule.
// Verified against the pinned build before the fix: the first query below
// bound the path only inside `t`, left the outer reference to DuckDB's
// replacement scan, and read the file. CTE names now count only where they
// are in scope — and an ordinary, properly scoped CTE still works.
func TestQueryRejectsCTELaunderedPath(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "acme"}, time.Hour)
	const path = "/cache/other-tenant/b0.parquet"
	for _, bad := range []string{
		fmt.Sprintf(`WITH t AS (WITH "%s" AS (SELECT 1) SELECT 1 AS z) SELECT * FROM "%s"`, path, path),
		fmt.Sprintf(`SELECT * FROM (WITH "%s" AS (SELECT 1) SELECT 1) u, "%s"`, path, path),
	} {
		rec, out := do(t, svc, tok, "ns", bad)
		if rec.Code == http.StatusOK {
			t.Fatalf("laundered path accepted: %q -> %+v", bad, out)
		}
	}

	rec, out := do(t, svc, tok, "ns",
		"WITH busy AS (SELECT event, count(*) AS n FROM rows GROUP BY event) SELECT count(*) AS kinds FROM busy")
	if rec.Code != http.StatusOK {
		t.Fatalf("a properly scoped CTE must still run: %d %+v (%s)", rec.Code, out, rec.Body.String())
	}
}

// TestQueryAllowsRowsAggregate: the allowlist gate (S1) still lets ordinary
// SQL over `rows` through — an empty function allowlist must not refuse
// the SCALAR functions (count, sum, min, max) a normal aggregate uses; it
// gates only table-function invocations.
func TestQueryAllowsRowsAggregate(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "acme"}, time.Hour)
	rec, out := do(t, svc, tok, "ns", "SELECT count(*) AS n, sum(amount) AS s, min(i) AS lo, max(i) AS hi FROM rows")
	if rec.Code != http.StatusOK {
		t.Fatalf("ordinary aggregate over rows refused: %d %+v (%s)", rec.Code, out, rec.Body.String())
	}
}

// ─── P14 S1b: the access-layer path ─────────────────────────────────────

// accessStub extends stubCluster with the group roster the access path
// resolves placement from (one ACTIVE primary = the stub itself; leader
// fallback serves).
func accessStub(t *testing.T, nsScope map[string]any) *httptest.Server {
	t.Helper()
	srv := stubCluster(t, nsScope)
	mux := srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/instances", func(w http.ResponseWriter, r *http.Request) {
		self := "http://" + r.Host
		_ = json.NewEncoder(w).Encode(map[string]any{
			"node_id": "g", "term": 9,
			"instances": []map[string]any{{
				"instance_id": "g-0", "role": "PRIMARY", "status": "ACTIVE",
				"base_url": self, "control_url": self, "written_total": total,
			}},
		})
	})
	return srv
}

// zeroBlocks: a namespace with nothing sealed — the whole log is tail.
type zeroBlocks struct{}

func (zeroBlocks) Manifest(context.Context, access.Member, string) (access.Manifest, error) {
	return access.Manifest{Watermark: 0}, nil
}

func (zeroBlocks) FetchBlock(context.Context, access.Member, string, access.BlockRef, string) error {
	return fmt.Errorf("no blocks to fetch")
}

// The S1b oracle: the access path answers BYTE-EQUAL results to the
// legacy scan path for the same SQL, and carries the as_of contract.
func TestAccessPath_EqualsLegacyPath(t *testing.T) {
	srv := accessStub(t, map[string]any{"firm": "acme"})
	defer srv.Close()
	sdk := client.New(srv.URL, "", nil)
	j := auth.NewJWT([]byte("k"), nil)
	introspect := func(ctx context.Context, token string) (auth.Claims, bool) {
		c, err := j.Validate(ctx, token)
		return c, err == nil
	}

	legacy := New(sdk, introspect)
	viaAccess := New(sdk, introspect)
	layer, err := access.New(t.TempDir(), 1, access.ReplicaHash{}, zeroBlocks{}, SDKTail{SDK: sdk})
	if err != nil {
		t.Fatal(err)
	}
	viaAccess.Access = layer

	tok, _ := j.Mint(auth.Claims{"sub": "a", "firm": "acme"}, time.Hour)
	sqlText := "SELECT event, count(*) AS n, sum(amount) AS amt FROM rows GROUP BY event ORDER BY event"

	_, legacyRes := do(t, legacy, tok, "ns-1", sqlText)
	rec, accessRes := do(t, viaAccess, tok, "ns-1", sqlText)
	if rec.Code != 200 {
		t.Fatalf("access path: HTTP %d: %s", rec.Code, rec.Body.String())
	}

	lj, _ := json.Marshal(legacyRes.Rows)
	aj, _ := json.Marshal(accessRes.Rows)
	if string(lj) != string(aj) {
		t.Fatalf("results diverge:\nlegacy: %s\naccess: %s", lj, aj)
	}

	if accessRes.AsOf == nil || accessRes.AsOf.Head != int64(total) || accessRes.AsOf.Term != 9 {
		t.Fatalf("as_of contract missing/wrong: %+v", accessRes.AsOf)
	}

	if legacyRes.AsOf != nil {
		t.Fatal("legacy path must not claim as_of")
	}
}

// parquetBlocks serves ONE real Parquet block (generated by DuckDB in
// the test) covering [0, watermark); the stub's tail serves the rest —
// the union must see every row exactly once.
type parquetBlocks struct {
	src       string
	watermark int64
}

func (b parquetBlocks) Manifest(context.Context, access.Member, string) (access.Manifest, error) {
	return access.Manifest{
		Blocks:    []access.BlockRef{{ID: "b0", RowStart: 0, RowEnd: b.watermark - 1}},
		Watermark: b.watermark,
	}, nil
}

func (b parquetBlocks) FetchBlock(_ context.Context, _ access.Member, _ string, _ access.BlockRef, dest string) error {
	data, err := os.ReadFile(b.src)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0o644)
}

func TestAccessPath_BlocksPlusTailUnion(t *testing.T) {
	srv := accessStub(t, map[string]any{"firm": "acme"})
	defer srv.Close()
	sdk := client.New(srv.URL, "", nil)
	j := auth.NewJWT([]byte("k"), nil)
	introspect := func(ctx context.Context, token string) (auth.Claims, bool) {
		c, err := j.Validate(ctx, token)
		return c, err == nil
	}

	// Build a real Parquet block holding rows [0, 40) — the same rows the
	// stub would serve — via DuckDB itself.
	watermark := int64(40)
	blockFile := filepath.Join(t.TempDir(), "b0.parquet")
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	rows := make([]string, 0, watermark)
	for i := int64(0); i < watermark; i++ {
		rows = append(rows, fmt.Sprintf("(%d, '%s', %d.0)", i, []string{"login", "click", "buy"}[i%3], i))
	}
	if _, err := db.Exec(fmt.Sprintf(
		"COPY (SELECT * FROM (VALUES %s) t(i, event, amount)) TO '%s' (FORMAT parquet)",
		strings.Join(rows, ","), blockFile)); err != nil {
		t.Fatal(err)
	}
	db.Close()

	svc := New(sdk, introspect)
	layer, err := access.New(t.TempDir(), 1, access.ReplicaHash{},
		parquetBlocks{src: blockFile, watermark: watermark}, SDKTail{SDK: sdk})
	if err != nil {
		t.Fatal(err)
	}
	svc.Access = layer

	tok, _ := j.Mint(auth.Claims{"sub": "a", "firm": "acme"}, time.Hour)
	rec, res := do(t, svc, tok, "ns-1", "SELECT count(*) AS n, min(i) AS lo, max(i) AS hi FROM rows")
	if rec.Code != 200 {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}

	got := fmt.Sprint(res.Rows)
	want := fmt.Sprintf("[[%d 0 %d]]", total, total-1)
	if got != want {
		t.Fatalf("union wrong: got %s want %s (block [0,40) + tail [40,%d))", got, want, total)
	}
}

// ─── RFC-0018 §4: the query filter ──────────────────────────────────────

// filterIndexStub extends accessStub with the index read surface a
// filtered query resolves through: a canned postings answer whatever key
// is asked (the resolution wire format is the client package's test), and
// the index state Indexes() reports.
func filterIndexStub(t *testing.T, nsScope map[string]any, indexName string, positions []int64, builtThrough int64) *httptest.Server {
	t.Helper()
	srv := accessStub(t, nsScope)
	mux := srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("GET /api/v1/index/{ns}/{name}/postings", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"positions": positions, "next": nil})
	})
	mux.HandleFunc("GET /api/v1/index/{ns}", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			indexName: map[string]any{"state": "ready", "built_through": builtThrough, "epoch": 1},
		})
	})
	return srv
}

// doFiltered is `do` for a request that also carries a filter.
func doFiltered(t *testing.T, svc *Service, token, ns, sql string, filter map[string]any) (*httptest.ResponseRecorder, QueryResult) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"namespace": ns, "sql": sql, "filter": filter})
	req := httptest.NewRequest("POST", "/api/v1/query", strings.NewReader(string(body)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	var out QueryResult
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

// TestQueryFilter_Malformed: a filter that names none, or more than one,
// of the three shapes is refused before any member is called.
func TestQueryFilter_Malformed(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "acme"}, time.Hour)
	cases := map[string]map[string]any{
		"no index":             {"key": "Bash"},
		"no shape":             {"index": "by_tool"},
		"key and range":        {"index": "by_tool", "key": "Bash", "low": 1},
		"key and vector":       {"index": "by_tool", "key": "Bash", "vector": []float32{1, 2}, "k": 3, "model": "m"},
		"vector without k":     {"index": "by_vec", "vector": []float32{1, 2}},
		"vector without model": {"index": "by_vec", "vector": []float32{1, 2}, "k": 3},
		"vector with k <= 0":   {"index": "by_vec", "vector": []float32{1, 2}, "k": -1, "model": "m"},
	}
	for name, filter := range cases {
		rec, out := doFiltered(t, svc, tok, "ns", "SELECT * FROM rows", filter)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: code = %d, want 400: %+v", name, rec.Code, out)
		}
	}
}

// TestQueryFilter_LegacyPathRefuses: without the access layer there is no
// block manifest to position rows against, so a filter is refused with a
// reason rather than silently ignored.
func TestQueryFilter_LegacyPathRefuses(t *testing.T) {
	svc, j, done := newSvc(t, map[string]any{"firm": "acme"})
	defer done()

	tok, _ := j.Mint(auth.Claims{"firm": "acme"}, time.Hour)
	rec, _ := doFiltered(t, svc, tok, "ns", "SELECT * FROM rows",
		map[string]any{"index": "by_tool", "key": "Bash"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", rec.Code)
	}

	if !strings.Contains(rec.Body.String(), "access layer") {
		t.Fatalf("refusal gives no reason: %s", rec.Body.String())
	}
}

// writeParquetBlock builds a real Parquet block holding rows
// [start, start+count) in the shape stubCluster's state endpoint serves,
// via DuckDB itself (as the other access-path tests do).
func writeParquetBlock(t *testing.T, dir string, start, count int64) string {
	t.Helper()
	file := filepath.Join(dir, fmt.Sprintf("block-%d.parquet", start))
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf(
		`COPY (SELECT i, list_value('login','click','buy')[(i %% 3) + 1] AS event, i::DOUBLE AS amount
		       FROM range(%d, %d) t(i)) TO '%s' (FORMAT parquet)`,
		start, start+count, file)); err != nil {
		t.Fatal(err)
	}

	return file
}

// twoBlocks serves two real Parquet blocks of `rows` rows each, covering
// [0, rows) and [rows, 2*rows); everything past that is the stub's tail.
type twoBlocks struct {
	first, second string
	rows          int64
}

func (b twoBlocks) Manifest(context.Context, access.Member, string) (access.Manifest, error) {
	return access.Manifest{
		Blocks: []access.BlockRef{
			{ID: "b0", RowStart: 0, RowEnd: b.rows - 1},
			{ID: "b1", RowStart: b.rows, RowEnd: 2*b.rows - 1},
		},
		Watermark: 2 * b.rows,
	}, nil
}

func (b twoBlocks) FetchBlock(_ context.Context, _ access.Member, _ string, ref access.BlockRef, dest string) error {
	src := b.first
	if ref.ID == "b1" {
		src = b.second
	}

	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}

	return os.WriteFile(dest, data, 0o644)
}

// filterRig is a Service wired over twoBlocks + the filter-serving stub:
// everything a filtered-query test drives, plus the cache root a spilled
// posting list would land in.
type filterRig struct {
	svc   *Service
	token string
	root  string
	close func()
}

// newFilterRig wires the rig. blockRows sets how many rows each of the
// two blocks holds, so a test can choose whether the tail is in play
// (blockRows small: the stub's `total` rows run past the watermark) or
// not (blockRows large: the whole namespace is sealed).
func newFilterRig(t *testing.T, indexName string, positions []int64, builtThrough, blockRows int64) filterRig {
	t.Helper()
	srv := filterIndexStub(t, map[string]any{"firm": "acme"}, indexName, positions, builtThrough)
	sdk := client.New(srv.URL, "", nil)
	j := auth.NewJWT([]byte("k"), nil)
	introspect := func(ctx context.Context, token string) (auth.Claims, bool) {
		c, err := j.Validate(ctx, token)
		return c, err == nil
	}

	blockDir := t.TempDir()
	root := t.TempDir()
	layer, err := access.New(root, 1, access.ReplicaHash{}, twoBlocks{
		first:  writeParquetBlock(t, blockDir, 0, blockRows),
		second: writeParquetBlock(t, blockDir, blockRows, blockRows),
		rows:   blockRows,
	}, SDKTail{SDK: sdk})
	if err != nil {
		t.Fatal(err)
	}

	svc := New(sdk, introspect)
	svc.Access = layer
	tok, _ := j.Mint(auth.Claims{"sub": "a", "firm": "acme"}, time.Hour)
	return filterRig{svc: svc, token: tok, root: root, close: srv.Close}
}

// spilledPostings answers the posting-list CSVs left in the rig's cache
// root — none, on every path, once a query has finished.
func (r filterRig) spilledPostings(t *testing.T) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(r.root, "statefs-postings-*.csv"))
	if err != nil {
		t.Fatal(err)
	}

	return left
}

// TestQueryFilter_RowGrainJoin: a filter resolving to positions in both
// blocks and the tail returns exactly those rows — no more, no less —
// and the response names the index it filtered by.
func TestQueryFilter_RowGrainJoin(t *testing.T) {
	rig := newFilterRig(t, "by_tool", []int64{3, 22, 41, 100}, 100, 20)
	defer rig.close()

	rec, res := doFiltered(t, rig.svc, rig.token, "ns-1", "SELECT i FROM rows ORDER BY i",
		map[string]any{"index": "by_tool", "key": "Bash"})
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}

	got := fmt.Sprint(res.Rows)
	want := "[[3] [22] [41] [100]]"
	if got != want {
		t.Fatalf("filtered rows = %s, want %s", got, want)
	}

	if res.AsOf == nil || res.AsOf.Head != int64(total) {
		t.Fatalf("as_of must survive a filter: %+v", res.AsOf)
	}

	if res.FilteredBy == nil || res.FilteredBy.Index != "by_tool" {
		t.Fatalf("filtered_by = %+v, want index by_tool", res.FilteredBy)
	}

	if res.FilteredBy.BuiltThrough == nil || *res.FilteredBy.BuiltThrough != 100 {
		t.Fatalf("filtered_by.built_through = %v, want 100", res.FilteredBy.BuiltThrough)
	}
}

// TestQueryFilter_EmptyPostings: a filter that resolves to no positions
// answers zero rows, not an error.
func TestQueryFilter_EmptyPostings(t *testing.T) {
	rig := newFilterRig(t, "by_tool", nil, 0, 20)
	defer rig.close()

	rec, res := doFiltered(t, rig.svc, rig.token, "ns-1", "SELECT count(*) AS n FROM rows",
		map[string]any{"index": "by_tool", "key": "nothing-matches"})
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}

	if got := fmt.Sprint(res.Rows); got != "[[0]]" {
		t.Fatalf("empty-postings count = %s, want [[0]]", got)
	}
}

// TestQueryFilter_SpillsLongPostingList: past the inline limit the
// posting list is written to a CSV under the allowed directory and read
// back through it. The join must answer exactly as many rows as there are
// positions, and the file must be gone when the query is.
func TestQueryFilter_SpillsLongPostingList(t *testing.T) {
	const blockRows = 8_000
	const wanted = 12_000

	// 6,000 positions in each block — well past postingsInlineLimit, and
	// past the head of neither (the whole namespace is sealed here).
	positions := make([]int64, 0, wanted)
	for i := int64(0); i < wanted/2; i++ {
		positions = append(positions, i, blockRows+i)
	}

	rig := newFilterRig(t, "by_tool", positions, 2*blockRows, blockRows)
	defer rig.close()

	if len(positions) <= postingsInlineLimit {
		t.Fatalf("test does not exercise the spill: %d positions", len(positions))
	}

	rec, res := doFiltered(t, rig.svc, rig.token, "ns-1",
		"SELECT count(*) AS n, min(i) AS lo, max(i) AS hi FROM rows",
		map[string]any{"index": "by_tool", "key": "Bash"})
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}

	got := fmt.Sprint(res.Rows)
	want := fmt.Sprintf("[[%d 0 %d]]", wanted, blockRows+wanted/2-1)
	if got != want {
		t.Fatalf("spilled join = %s, want %s", got, want)
	}

	if left := rig.spilledPostings(t); len(left) != 0 {
		t.Fatalf("spilled posting list left behind: %v", left)
	}
}

// TestQueryFilter_SpillErrorHidesPath: S2 — a forced spill-file failure
// must answer the caller a reason, not the cache path DuckDB's own errors
// (and the old postings-file errors) used to quote. The namespace's own
// directory is left writable so OpenView's block/tail I/O still succeeds;
// only the layer's ROOT — where a spilled posting list is written — is
// made read-only, isolating the failure to postingsSetup's CreateTemp.
func TestQueryFilter_SpillErrorHidesPath(t *testing.T) {
	const blockRows = 8_000
	const wanted = 12_000

	positions := make([]int64, 0, wanted)
	for i := int64(0); i < wanted/2; i++ {
		positions = append(positions, i, blockRows+i)
	}

	rig := newFilterRig(t, "by_tool", positions, 2*blockRows, blockRows)
	defer rig.close()

	sql := "SELECT count(*) AS n FROM rows"
	filter := map[string]any{"index": "by_tool", "key": "Bash"}

	// First run: normal — this also seeds the namespace's own cache
	// subdirectory so the second run's OpenView needs no write under root.
	if rec, _ := doFiltered(t, rig.svc, rig.token, "ns-1", sql, filter); rec.Code != http.StatusOK {
		t.Fatalf("seeding run failed: HTTP %d", rec.Code)
	}

	if err := os.Chmod(rig.root, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(rig.root, 0o755) // so t.TempDir()'s cleanup can remove it

	rec, out := doFiltered(t, rig.svc, rig.token, "ns-1", sql, filter)
	if rec.Code == http.StatusOK {
		t.Fatalf("spill succeeded against a read-only root: %+v", out)
	}

	body := rec.Body.String()
	if strings.Contains(body, "/") {
		t.Fatalf("response leaks a path: %s", body)
	}

	if !strings.Contains(body, "could not prepare filter positions") {
		t.Fatalf("response gives no stable reason: %s", body)
	}
}

// TestPostingsSetup_SpillFileLifecycle: the spill itself — past the
// inline limit the statements read a CSV that really exists under the
// allowed directory, holds every position in order, and is removed by the
// cleanup the caller defers.
func TestPostingsSetup_SpillFileLifecycle(t *testing.T) {
	dir := t.TempDir()
	positions := make([]int64, postingsInlineLimit+1)
	for i := range positions {
		positions[i] = int64(i) * 2
	}

	stmts, cleanup, _, err := postingsSetup(positions, dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(stmts) != 2 || !strings.Contains(stmts[1], "read_csv") {
		t.Fatalf("long list must load from CSV, got %v", stmts)
	}

	spilled, err := filepath.Glob(filepath.Join(dir, "statefs-postings-*.csv"))
	if err != nil || len(spilled) != 1 {
		t.Fatalf("spill file = %v (err %v), want exactly one under %s", spilled, err, dir)
	}

	data, err := os.ReadFile(spilled[0])
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != len(positions) || lines[0] != "0" || lines[len(lines)-1] != fmt.Sprint(positions[len(positions)-1]) {
		t.Fatalf("spill holds %d lines (%q … %q), want %d positions", len(lines), lines[0], lines[len(lines)-1], len(positions))
	}

	cleanup()
	if left, _ := filepath.Glob(filepath.Join(dir, "statefs-postings-*.csv")); len(left) != 0 {
		t.Fatalf("cleanup left %v behind", left)
	}

	cleanup() // idempotent: a second call must not panic
}

// TestPostingsSetup_Inline: at or below the inline limit nothing is
// written to disk — the positions ride in the statement itself.
func TestPostingsSetup_Inline(t *testing.T) {
	dir := t.TempDir()
	stmts, cleanup, _, err := postingsSetup([]int64{7, 9}, dir)
	if err != nil {
		t.Fatal(err)
	}

	defer cleanup()
	if len(stmts) != 2 || stmts[1] != "INSERT INTO postings VALUES (7),(9)" {
		t.Fatalf("inline statements = %v", stmts)
	}

	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
		t.Fatalf("inline list must write nothing, found %v", left)
	}
}

// TestBindFilteredView_PrunesBlocks: block grain — a block whose
// [RowStart, RowEnd] holds none of the resolved positions is left out of
// the bound view entirely, and the tail is left out unless a position
// reaches its watermark.
func TestBindFilteredView_PrunesBlocks(t *testing.T) {
	view := &access.View{
		BlockFiles: []string{"/cache/ns/b0.parquet", "/cache/ns/b1.parquet"},
		Blocks: []access.BlockRef{
			{ID: "b0", RowStart: 0, RowEnd: 19},
			{ID: "b1", RowStart: 20, RowEnd: 39},
		},
		TailFile:  "/cache/ns/tail.jsonl",
		TailStart: 40,
	}

	filtered, err := bindFilteredView(view, []int64{25, 26}, t.TempDir(), castPlan{})
	if err != nil {
		t.Fatal(err)
	}

	defer filtered.cleanup()
	if strings.Contains(filtered.viewSQL, "b0.parquet") {
		t.Fatalf("block b0 should have been pruned: %s", filtered.viewSQL)
	}

	if !strings.Contains(filtered.viewSQL, "b1.parquet") {
		t.Fatalf("block b1 should survive: %s", filtered.viewSQL)
	}

	if strings.Contains(filtered.viewSQL, "tail.jsonl") {
		t.Fatalf("tail should have been pruned (positions below its watermark): %s", filtered.viewSQL)
	}

	// A position at the watermark brings the tail back, and only it.
	filtered, err = bindFilteredView(view, []int64{40}, t.TempDir(), castPlan{})
	if err != nil {
		t.Fatal(err)
	}

	defer filtered.cleanup()
	if !strings.Contains(filtered.viewSQL, "tail.jsonl") || strings.Contains(filtered.viewSQL, ".parquet") {
		t.Fatalf("watermark position must bind the tail alone: %s", filtered.viewSQL)
	}
}

// TestBindFilteredView_InconsistentView: a view whose block refs and
// block files disagree is refused, not indexed out of range.
func TestBindFilteredView_InconsistentView(t *testing.T) {
	view := &access.View{
		BlockFiles: []string{"/cache/ns/b0.parquet"},
		Blocks: []access.BlockRef{
			{ID: "b0", RowStart: 0, RowEnd: 19},
			{ID: "b1", RowStart: 20, RowEnd: 39},
		},
	}

	if _, err := bindFilteredView(view, []int64{25}, t.TempDir(), castPlan{}); err == nil {
		t.Fatal("a view with more refs than files must be refused")
	}
}

// ─── P1: block-grain fetch ───────────────────────────────────────────────

// countingBlocks serves three real Parquet blocks and counts how many
// times EACH is fetched — the P1 oracle. Before the fix, OpenView fetched
// and pinned every block up front and pruning only shrank what DuckDB
// scanned afterward; a filter hitting one block still paid for all three.
type countingBlocks struct {
	files []string
	rows  int64

	mu      sync.Mutex
	fetched map[string]int
}

func (b *countingBlocks) Manifest(context.Context, access.Member, string) (access.Manifest, error) {
	blocks := make([]access.BlockRef, len(b.files))
	for i := range b.files {
		blocks[i] = access.BlockRef{ID: fmt.Sprintf("b%d", i), RowStart: int64(i) * b.rows, RowEnd: int64(i+1)*b.rows - 1}
	}

	return access.Manifest{Blocks: blocks, Watermark: int64(len(b.files)) * b.rows}, nil
}

func (b *countingBlocks) FetchBlock(_ context.Context, _ access.Member, _ string, ref access.BlockRef, dest string) error {
	b.mu.Lock()
	if b.fetched == nil {
		b.fetched = map[string]int{}
	}
	b.fetched[ref.ID]++
	b.mu.Unlock()

	var idx int
	fmt.Sscanf(ref.ID, "b%d", &idx)
	data, err := os.ReadFile(b.files[idx])
	if err != nil {
		return err
	}

	return os.WriteFile(dest, data, 0o644)
}

// totalFetches answers how many block fetches happened across every block
// ID — the count a selective filter must keep to exactly the blocks it
// needs, not the namespace's whole block count.
func (b *countingBlocks) totalFetches() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, c := range b.fetched {
		n += c
	}

	return n
}

// TestQueryFilter_FetchesOnlyMatchingBlock: a filter resolving to a
// position inside exactly one of three sealed blocks must fetch that block
// alone — P1's "block grain" is only real if the fetch happens AFTER the
// filter resolves, not before.
func TestQueryFilter_FetchesOnlyMatchingBlock(t *testing.T) {
	const blockRows = 10

	srv := filterIndexStub(t, map[string]any{"firm": "acme"}, "by_tool", []int64{15}, 30)
	defer srv.Close()

	sdk := client.New(srv.URL, "", nil)
	j := auth.NewJWT([]byte("k"), nil)
	introspect := func(ctx context.Context, token string) (auth.Claims, bool) {
		c, err := j.Validate(ctx, token)
		return c, err == nil
	}

	blockDir := t.TempDir()
	blocks := &countingBlocks{rows: blockRows, files: []string{
		writeParquetBlock(t, blockDir, 0, blockRows),
		writeParquetBlock(t, blockDir, blockRows, blockRows),
		writeParquetBlock(t, blockDir, 2*blockRows, blockRows),
	}}

	layer, err := access.New(t.TempDir(), 1, access.ReplicaHash{}, blocks, SDKTail{SDK: sdk})
	if err != nil {
		t.Fatal(err)
	}

	svc := New(sdk, introspect)
	svc.Access = layer
	tok, _ := j.Mint(auth.Claims{"sub": "a", "firm": "acme"}, time.Hour)

	// Position 15 sits inside the SECOND block ([10, 19]) — the first and
	// third must never be fetched.
	rec, res := doFiltered(t, svc, tok, "ns-1", "SELECT i FROM rows",
		map[string]any{"index": "by_tool", "key": "Bash"})
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}

	if got := fmt.Sprint(res.Rows); got != "[[15]]" {
		t.Fatalf("filtered rows = %s, want [[15]]", got)
	}

	if n := blocks.totalFetches(); n != 1 {
		t.Fatalf("fetched %d blocks, want exactly 1 (block grain must run before fetch, not after)", n)
	}
}

// TestQueryFilter_SkippedTailKeepsTrueHead: narrowing what a filtered
// query FETCHES must not narrow what it REPORTS. Every position here sits
// below the watermark, so the tail is not materialized — but as_of.head
// must still be the member's head (120), not the watermark (40). Reporting
// the watermark would tell every selective caller the namespace is shorter
// than it is, and RFC-0018 §4 has readers compare filtered_by.built_through
// against exactly this number.
func TestQueryFilter_SkippedTailKeepsTrueHead(t *testing.T) {
	const blockRows = 20 // two blocks, watermark 40, the stub's head is `total`

	rig := newFilterRig(t, "by_tool", []int64{3, 22}, 100, blockRows)
	defer rig.close()

	rec, res := doFiltered(t, rig.svc, rig.token, "ns-1", "SELECT i FROM rows ORDER BY i",
		map[string]any{"index": "by_tool", "key": "Bash"})
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}

	if got := fmt.Sprint(res.Rows); got != "[[3] [22]]" {
		t.Fatalf("filtered rows = %s, want [[3] [22]]", got)
	}

	if res.AsOf == nil || res.AsOf.Head != int64(total) {
		t.Fatalf("as_of.head = %+v, want the member's head %d — a skipped tail must not lower it", res.AsOf, total)
	}

	if res.Scanned != int64(total) {
		t.Fatalf("scanned = %d, want %d", res.Scanned, total)
	}

	// The comparison RFC-0018 §4 asks for only works if both halves are here.
	if res.FilteredBy == nil || res.FilteredBy.BuiltThrough == nil || *res.FilteredBy.BuiltThrough != 100 {
		t.Fatalf("filtered_by = %+v, want built_through 100", res.FilteredBy)
	}
}

// TestPublicMessage_HidesServerDetail: the S2 contract in one place — a
// wrapped cause keeps its full text for the log and answers the caller
// only its public half, an unwrapped error is passed through unchanged
// (gate refusals and DuckDB's own bind errors must stay readable), and
// redactDir scrubs the cache root out of a message the caller still needs.
func TestPublicMessage_HidesServerDetail(t *testing.T) {
	wrapped := fmt.Errorf("bind filtered view: %w",
		&callerError{public: "could not prepare filter positions", cause: fmt.Errorf("create postings file in /var/cache/statefs: permission denied")})
	if got := publicMessage(wrapped); got != "could not prepare filter positions" {
		t.Fatalf("publicMessage = %q, want the public half only", got)
	}

	if !strings.Contains(wrapped.Error(), "/var/cache/statefs") {
		t.Fatalf("the log must keep the full cause: %s", wrapped)
	}

	plain := fmt.Errorf("only read-only queries are allowed")
	if got := publicMessage(plain); got != plain.Error() {
		t.Fatalf("an error carrying no server detail must pass through, got %q", got)
	}

	duckErr := fmt.Errorf(`Binder Error: referenced column "nope" not found in read_parquet('/var/cache/statefs/ns-1/b0.parquet')`)
	redacted := publicMessage(redactDir(duckErr, "/var/cache/statefs"))
	if strings.Contains(redacted, "/var/cache/statefs") {
		t.Fatalf("redacted message still names the cache root: %s", redacted)
	}

	if !strings.Contains(redacted, `column "nope" not found`) {
		t.Fatalf("redaction must keep what the caller can act on: %s", redacted)
	}

	if got := publicMessage(redactDir(plain, "/var/cache/statefs")); got != plain.Error() {
		t.Fatalf("an error that never names the root must be untouched, got %q", got)
	}
}
