package query

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	access "github.com/quantumwake/statefs/query/pkg/access"
)

// coldBlocks serves real Parquet blocks — rows [0, perBlock*len(files)),
// perBlock to a block — and makes every fetch take delay, counting
// fetches per block. It is the production symptom in a test: a cold
// namespace whose fetch takes longer than the query's deadline.
type coldBlocks struct {
	files    []string
	perBlock int64
	delay    time.Duration

	mu      sync.Mutex
	fetches map[string]int
}

func (c *coldBlocks) Manifest(context.Context, access.Member, string) (access.Manifest, error) {
	m := access.Manifest{Watermark: c.perBlock * int64(len(c.files))}
	for i := range c.files {
		start := int64(i) * c.perBlock
		m.Blocks = append(m.Blocks, access.BlockRef{ID: fmt.Sprintf("b%d", i), RowStart: start, RowEnd: start + c.perBlock - 1})
	}

	return m, nil
}

func (c *coldBlocks) FetchBlock(ctx context.Context, _ access.Member, _ string, ref access.BlockRef, dest string) error {
	c.mu.Lock()
	if c.fetches == nil {
		c.fetches = map[string]int{}
	}
	c.fetches[ref.ID]++
	c.mu.Unlock()

	select {
	case <-time.After(c.delay):
	case <-ctx.Done():
		return ctx.Err()
	}

	var i int
	fmt.Sscanf(ref.ID, "b%d", &i)
	data, err := os.ReadFile(c.files[i])
	if err != nil {
		return err
	}

	return os.WriteFile(dest, data, 0o644)
}

func (c *coldBlocks) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.fetches {
		n += v
	}

	return n
}

// writeBlocks writes n Parquet blocks of perBlock rows each, holding the
// same rows the stub cluster serves (i, event, amount), so blocks plus
// tail are the stub's `total` rows.
func writeBlocks(t *testing.T, n int, perBlock int64) []string {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	dir := t.TempDir()
	files := make([]string, 0, n)
	for b := 0; b < n; b++ {
		dest := filepath.Join(dir, fmt.Sprintf("b%d.parquet", b))
		stmt := fmt.Sprintf(`COPY (SELECT i, ['login','click','buy'][i %% 3 + 1] AS event, i::DOUBLE AS amount
			FROM range(%d, %d) t(i)) TO '%s' (FORMAT parquet)`, int64(b)*perBlock, int64(b+1)*perBlock, dest)
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}

		files = append(files, dest)
	}

	return files
}

// coldService is a service on the access path over blocks.
func coldService(t *testing.T, blocks access.BlockSource) (*Service, string) {
	t.Helper()
	srv := accessStub(t, map[string]any{"firm": "acme"})
	t.Cleanup(srv.Close)
	sdk := client.New(srv.URL, "", nil)
	j := auth.NewJWT([]byte("k"), nil)
	svc := New(sdk, func(ctx context.Context, token string) (auth.Claims, bool) {
		c, err := j.Validate(ctx, token)
		return c, err == nil
	})

	layer, err := access.New(t.TempDir(), 1, access.ReplicaHash{}, blocks, SDKTail{SDK: sdk})
	if err != nil {
		t.Fatal(err)
	}

	svc.Access = layer
	tok, _ := j.Mint(auth.Claims{"sub": "a", "firm": "acme"}, time.Hour)
	return svc, tok
}

// TestColdNamespace_RefusalThenSuccess: (a) a cold namespace whose fetch
// takes longer than the query timeout is refused with 503, a Retry-After
// and the progress — not the transport's "RST_STREAM CANCEL"; (b) the
// fetch goes on, and a later query is answered from the cache without a
// second fetch.
func TestColdNamespace_RefusalThenSuccess(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 8, 5), perBlock: 5, delay: 80 * time.Millisecond}
	svc, tok := coldService(t, blocks)
	svc.Timeout = 120 * time.Millisecond

	rec, _ := do(t, svc, tok, "ns-1", "SELECT count(*) AS n FROM rows")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("cold namespace: HTTP %d %s, want 503", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	if !strings.Contains(body, "the namespace is being cached for queries (") || !strings.Contains(body, "of 8 blocks ready); retry shortly") {
		t.Fatalf("refusal must name the progress: %s", body)
	}

	if strings.Contains(body, svc.Access.Root) || strings.Contains(body, "context deadline") {
		t.Fatalf("refusal leaks internal detail: %s", body)
	}

	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("a warming refusal must carry Retry-After")
	}

	svc.Timeout = 5 * time.Second
	deadline := time.Now().Add(10 * time.Second)
	for blocks.total() < 8 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	time.Sleep(50 * time.Millisecond) // the last block lands after its fetch returns
	rec, res := do(t, svc, tok, "ns-1", "SELECT count(*) AS n FROM rows")
	if rec.Code != http.StatusOK {
		t.Fatalf("after the fill: HTTP %d %s", rec.Code, rec.Body.String())
	}

	if fmt.Sprint(res.Rows) != fmt.Sprintf("[[%d]]", total) {
		t.Fatalf("count = %v, want %d (blocks [0,40) + tail)", res.Rows, total)
	}

	if blocks.total() != 8 {
		t.Fatalf("%d fetches for 8 blocks: the fill restarted", blocks.total())
	}
}

// TestDescribeRows_FetchesOneBlock: (d) DESCRIBE rows is answered from the
// newest sealed block and the tail — one fetch on a cold namespace of
// eight blocks — and lists the namespace's columns.
func TestDescribeRows_FetchesOneBlock(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 8, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)

	for _, text := range []string{"DESCRIBE rows", "desc rows"} {
		rec, res := do(t, svc, tok, "ns-1", text)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d %s", text, rec.Code, rec.Body.String())
		}

		var names []string
		for _, row := range res.Rows {
			names = append(names, fmt.Sprint(row[0]))
		}

		if got := strings.Join(names, ","); got != "i,event,amount" {
			t.Fatalf("%s: columns %s, want i,event,amount", text, got)
		}
	}

	if blocks.total() != 1 {
		t.Fatalf("DESCRIBE rows fetched %d blocks, want only the newest", blocks.total())
	}
}

// TestShowTables_NoData: SHOW TABLES names the one table and fetches
// nothing.
func TestShowTables_NoData(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 2, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)

	rec, res := do(t, svc, tok, "ns-1", "SHOW TABLES")
	if rec.Code != http.StatusOK || fmt.Sprint(res.Rows) != "[[rows]]" {
		t.Fatalf("SHOW TABLES: HTTP %d %s", rec.Code, rec.Body.String())
	}

	if blocks.total() != 0 {
		t.Fatalf("SHOW TABLES fetched %d blocks", blocks.total())
	}
}

// TestCatalogEscapes_RefusedBeforeAnyFetch: (e) DESCRIBE/SHOW forms that
// name a file, a function or another catalog are refused over HTTP — and
// refused BEFORE the view, so a cold namespace pays no fetch for them.
func TestCatalogEscapes_RefusedBeforeAnyFetch(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 2, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)

	for _, bad := range []string{
		"DESCRIBE read_parquet('/cache/other/b0.parquet')",
		"SHOW somecatalog.main.rows",
		"DESCRIBE SELECT * FROM read_csv('/etc/passwd')",
		"SHOW TABLES LIKE 'r%'",
		"SHOW ALL TABLES",
		"SUMMARIZE read_csv('/etc/passwd')",
		"SELECT * FROM rows LIMIT 1000001", // one over the default row cap (defaultMaxRows)
	} {
		rec, _ := do(t, svc, tok, "ns-1", bad)
		if rec.Code == http.StatusOK {
			t.Fatalf("escape admitted: %q", bad)
		}
	}

	if blocks.total() != 0 {
		t.Fatalf("refused statements fetched %d blocks", blocks.total())
	}
}

// TestRowCap_Truncated: a result stopped by the service's own cap says so;
// a LIMIT the caller wrote does not.
func TestRowCap_Truncated(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 2, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)
	svc.MaxRows = 10

	rec, res := do(t, svc, tok, "ns-1", "SELECT * FROM rows")
	if rec.Code != http.StatusOK || len(res.Rows) != 10 || !res.Truncated {
		t.Fatalf("capped result: HTTP %d rows %d truncated %v", rec.Code, len(res.Rows), res.Truncated)
	}

	rec, res = do(t, svc, tok, "ns-1", "SELECT * FROM rows LIMIT 10")
	if rec.Code != http.StatusOK || len(res.Rows) != 10 || res.Truncated {
		t.Fatalf("caller's LIMIT: HTTP %d rows %d truncated %v", rec.Code, len(res.Rows), res.Truncated)
	}

	rec, _ = do(t, svc, tok, "ns-1", "SELECT * FROM rows LIMIT 11")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at most 10 rows") {
		t.Fatalf("LIMIT over the cap: HTTP %d %s", rec.Code, rec.Body.String())
	}
}

// TestDescribeRows_UnionOfFooters: blocks whose schemas differ. Cold,
// DESCRIBE rows reads the newest block's footer (and the tail) and says
// the list is not complete; once the namespace is cached, it reads every
// block's footer and lists the column only an older block carries — with
// its type, in DuckDB's DESCRIBE shape.
func TestDescribeRows_UnionOfFooters(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	older := filepath.Join(dir, "b0.parquet")
	newer := filepath.Join(dir, "b1.parquet")
	for file, stmt := range map[string]string{
		older: "SELECT i, ['login','click','buy'][i % 3 + 1] AS event, i::DOUBLE AS amount, 'only-here' AS legacy_note FROM range(0, 5) t(i)",
		newer: "SELECT i, ['login','click','buy'][i % 3 + 1] AS event, i::DOUBLE AS amount FROM range(5, 10) t(i)",
	} {
		if _, err := db.Exec(fmt.Sprintf("COPY (%s) TO '%s' (FORMAT parquet)", stmt, file)); err != nil {
			t.Fatal(err)
		}
	}

	db.Close()
	blocks := &coldBlocks{files: []string{older, newer}, perBlock: 5}
	svc, tok := coldService(t, blocks)

	describe := func() (map[string]string, *ColumnsFrom, []string) {
		rec, res := do(t, svc, tok, "ns-1", "DESCRIBE rows")
		if rec.Code != http.StatusOK {
			t.Fatalf("DESCRIBE rows: HTTP %d %s", rec.Code, rec.Body.String())
		}

		types := map[string]string{}
		for _, row := range res.Rows {
			types[fmt.Sprint(row[0])] = fmt.Sprint(row[1])
		}

		return types, res.ColumnsFrom, res.Columns
	}

	cold, from, header := describe()
	if header[0] != "column_name" || header[1] != "column_type" {
		t.Fatalf("DESCRIBE shape: %v, want column_name, column_type first", header)
	}

	if _, ok := cold["legacy_note"]; ok || from == nil || from.Complete || from.Blocks != 1 || from.SealedBlocks != 2 {
		t.Fatalf("cold DESCRIBE: columns %v, from %+v; want the newest block only, marked incomplete", cold, from)
	}

	if cold["i"] != "BIGINT" || cold["amount"] != "DOUBLE" || cold["event"] != "VARCHAR" {
		t.Fatalf("column types: %v", cold)
	}

	if rec, _ := do(t, svc, tok, "ns-1", "SELECT count(*) FROM rows"); rec.Code != http.StatusOK {
		t.Fatalf("warming query: HTTP %d %s", rec.Code, rec.Body.String())
	}

	warm, from, _ := describe()
	if warm["legacy_note"] != "VARCHAR" || from == nil || !from.Complete || from.Blocks != 2 {
		t.Fatalf("warm DESCRIBE: columns %v, from %+v; want legacy_note from the older footer, complete", warm, from)
	}
}
