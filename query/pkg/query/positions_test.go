package query

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
	access "github.com/quantumwake/statefs/query/pkg/access"
)

// manyRanges answers n ranges of one row each, none touching another.
func manyRanges(n int) [][]int64 {
	ranges := make([][]int64, n)
	for i := range ranges {
		ranges[i] = []int64{int64(2 * i), int64(2 * i)}
	}

	return ranges
}

func TestDecodePositions(t *testing.T) {
	most, _ := json.Marshal(manyRanges(maxPositionRanges))
	tooMany, _ := json.Marshal(manyRanges(maxPositionRanges + 1))
	for name, c := range map[string]struct {
		raw  string
		want access.Ranges
		says string // part of the refusal; "" = accepted
	}{
		"absent":              {"", nil, ""},
		"null":                {"null", nil, ""},
		"one row":             {"[[0, 0]]", access.Ranges{{From: 0, To: 0}}, ""},
		"unsorted, touching":  {"[[10, 19], [0, 9]]", access.Ranges{{From: 0, To: 19}}, ""},
		"the largest int64":   {"[[0, 9223372036854775807]]", access.Ranges{{From: 0, To: math.MaxInt64}}, ""},
		"empty list":          {"[]", nil, "empty list"},
		"too many":            {string(tooMany), nil, "1001 ranges; the most is 1000"},
		"not a list":          {`{"from": 1}`, nil, "must be a list"},
		"a string":            {`"0-9"`, nil, "must be a list"},
		"a flat pair":         {"[1, 2]", nil, "positions[0]: a range is exactly two integers"},
		"one integer":         {"[[0, 1], [5]]", nil, "positions[1]: a range is exactly two integers"},
		"three integers":      {"[[1, 2, 3]]", nil, "exactly two integers"},
		"no integers":         {"[[]]", nil, "exactly two integers"},
		"a null element":      {"[null]", nil, "exactly two integers"},
		"a null start":        {"[[null, 5]]", nil, "exactly two integers"},
		"a null end":          {"[[5, null]]", nil, "exactly two integers"},
		"a fraction":          {"[[0, 1.5]]", nil, "exactly two integers"},
		"a string number":     {`[["0", "5"]]`, nil, "exactly two integers"},
		"past int64":          {"[[0, 9223372036854775808]]", nil, "exactly two integers"},
		"a negative start":    {"[[-1, 5]]", nil, "negative position"},
		"both ends negative":  {"[[-5, -1]]", nil, "negative position"},
		"starts after it end": {"[[6, 5]]", nil, "starts after it ends"},
	} {
		got, err := decodePositions(json.RawMessage(c.raw))
		if c.says == "" && (err != nil || !reflect.DeepEqual(got, c.want)) {
			t.Errorf("%s: %v, %v; want %v", name, got, err, c.want)
		}

		if c.says != "" && (err == nil || !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%s: err = %v, want %q", name, err, c.says)
		}
	}

	if got, err := decodePositions(most); err != nil || len(got) != maxPositionRanges {
		t.Errorf("%d ranges: %d kept, %v", maxPositionRanges, len(got), err)
	}
}

// positionsRig is three sealed blocks of 30 rows, [0, 90), and a tail with
// the rest of the stub's 120 rows, [90, 120).
func positionsRig(t *testing.T) (*Service, string, *coldBlocks) {
	t.Helper()
	blocks := &coldBlocks{files: writeBlocks(t, 3, 30), perBlock: 30}
	svc, tok := coldService(t, blocks)
	svc.diskHeadroom = func() (uint64, error) { return 1 << 40, nil }
	return svc, tok, blocks
}

// askPositions posts a query; positions nil leaves the field out.
func askPositions(t *testing.T, svc *Service, tok, text string, positions any) (*httptest.ResponseRecorder, QueryResult) {
	t.Helper()
	body := map[string]any{"namespace": "ns-1", "sql": text}
	if positions != nil {
		body["positions"] = positions
	}

	rec := doRequest(t, svc, tok, "/api/v1/query", body, nil)
	var out QueryResult
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

// TestPositions_Refused: both routes answer 400 before any block is
// fetched, and say why.
func TestPositions_Refused(t *testing.T) {
	svc, tok, blocks := positionsRig(t)
	for name, c := range map[string]struct {
		extra map[string]any
		says  string
	}{
		"malformed":            {map[string]any{"positions": [][]int64{{1}}}, "exactly two integers"},
		"empty list":           {map[string]any{"positions": [][]int64{}}, "empty list"},
		"with a filter":        {map[string]any{"positions": [][]int64{{0, 1}}, "filter": map[string]any{"index": "by_tool", "key": "x"}}, "filter or positions, not both"},
		"to is the next row":   {map[string]any{"positions": [][]int64{{0, 120}}}, "[0, 120] ends after the last row: the last position is 119"},
		"from is the next row": {map[string]any{"positions": [][]int64{{3, 4}, {120, 120}}}, "the last position is 119"},
		"far past the head":    {map[string]any{"positions": [][]int64{{0, math.MaxInt64}}}, "the last position is 119"},
	} {
		for _, route := range []string{"/api/v1/query", "/api/v1/query/export"} {
			body := map[string]any{"namespace": "ns-1", "sql": "SELECT * FROM rows"}
			for k, v := range c.extra {
				body[k] = v
			}

			rec := doRequest(t, svc, tok, route, body, nil)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.says) {
				t.Errorf("%s, %s: HTTP %d %s", name, route, rec.Code, rec.Body.String())
			}

			if strings.Contains(rec.Body.String(), svc.Access.Root) || strings.Contains(rec.Body.String(), "access view") {
				t.Errorf("%s, %s: the refusal shows an internal detail: %s", name, route, rec.Body.String())
			}
		}
	}

	if blocks.total() != 0 {
		t.Fatalf("refused queries fetched %d blocks", blocks.total())
	}
}

// TestPositions_Rows: a query with positions answers the rows a WHERE over
// the whole namespace answers, each once, counts them, and fetches only the
// blocks a range touches. In this rig column i IS the position.
func TestPositions_Rows(t *testing.T) {
	for name, c := range map[string]struct {
		positions [][]int64
		where     string
		rows      int64
		blocks    []string
	}{
		"inside one block":         {[][]int64{{35, 40}}, "i BETWEEN 35 AND 40", 6, []string{"b1"}},
		"one row":                  {[][]int64{{0, 0}}, "i = 0", 1, []string{"b0"}},
		"across a block border":    {[][]int64{{29, 30}}, "i BETWEEN 29 AND 30", 2, []string{"b0", "b1"}},
		"across the tail border":   {[][]int64{{89, 90}}, "i BETWEEN 89 AND 90", 2, []string{"b2"}},
		"the tail only":            {[][]int64{{95, 119}}, "i >= 95", 25, nil},
		"the last row":             {[][]int64{{119, 119}}, "i = 119", 1, nil},
		"overlapping and unsorted": {[][]int64{{100, 105}, {5, 10}, {8, 12}, {8, 12}, {13, 14}}, "i BETWEEN 5 AND 14 OR i BETWEEN 100 AND 105", 16, []string{"b0"}},
		"around a block":           {[][]int64{{10, 19}, {60, 61}}, "i BETWEEN 10 AND 19 OR i IN (60, 61)", 12, []string{"b0", "b2"}},
		"every row":                {[][]int64{{0, 119}}, "true", 120, []string{"b0", "b1", "b2"}},
	} {
		svc, tok, blocks := positionsRig(t)
		// The columns are named: in SELECT * they come in the order of the
		// first source read, and the tail's order is not this rig's blocks'.
		const read = "SELECT i, event, amount FROM rows"
		rec, got := askPositions(t, svc, tok, read, c.positions)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: HTTP %d %s", name, rec.Code, rec.Body.String())
			continue
		}

		fetched := map[string]int{}
		for _, id := range c.blocks {
			fetched[id] = 1
		}

		if len(blocks.fetches) != len(fetched) || len(fetched) > 0 && !reflect.DeepEqual(blocks.fetches, fetched) {
			t.Errorf("%s: fetched %v, want %v", name, blocks.fetches, fetched)
		}

		// No ORDER BY: the rows of a view with positions keep scan order too.
		_, want := askPositions(t, svc, tok, read+" WHERE "+c.where, nil)
		if !reflect.DeepEqual(got.Columns, want.Columns) || !reflect.DeepEqual(got.Rows, want.Rows) {
			t.Errorf("%s: rows %v %v\nwant %v %v", name, got.Columns, got.Rows, want.Columns, want.Rows)
		}

		if got.ViewRows == nil || *got.ViewRows != c.rows || int64(len(got.Rows)) != c.rows {
			t.Errorf("%s: view_rows %v, %d rows, want %d", name, got.ViewRows, len(got.Rows), c.rows)
		}

		if got.Scanned != total || got.AsOf == nil || got.AsOf.Head != total {
			t.Errorf("%s: scanned %d, as_of %+v: both stay the namespace's head", name, got.Scanned, got.AsOf)
		}
	}
}

// TestPositions_ViewRowsIsNotTheAnswersRows: view_rows counts the view, not
// what the SQL kept of it.
func TestPositions_ViewRowsIsNotTheAnswersRows(t *testing.T) {
	svc, tok, _ := positionsRig(t)
	_, out := askPositions(t, svc, tok, "SELECT i FROM rows WHERE i = 95 LIMIT 1", [][]int64{{80, 99}})
	if len(out.Rows) != 1 || out.ViewRows == nil || *out.ViewRows != 20 {
		t.Fatalf("rows %v, view_rows %v; want 1 row of 20", out.Rows, out.ViewRows)
	}
}

// TestPositions_AbsentChangesNothing: no positions (or null) leaves
// view_rows and its header out.
func TestPositions_AbsentChangesNothing(t *testing.T) {
	svc, tok, _ := positionsRig(t)
	for _, positions := range []any{nil, json.RawMessage("null")} {
		rec, out := askPositions(t, svc, tok, "SELECT count(*) FROM rows", positions)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "view_rows") || fmt.Sprint(out.Rows) != "[[120]]" {
			t.Fatalf("positions %v: HTTP %d %s", positions, rec.Code, rec.Body.String())
		}
	}

	for _, route := range []string{"/api/v1/query", "/api/v1/query/export"} {
		body := map[string]any{"namespace": "ns-1", "sql": "SELECT i FROM rows"}
		rec := doRequest(t, svc, tok, route, body, func(_ map[string]any, r *http.Request) { r.Header.Set("Accept", ndjsonType) })
		if _, set := rec.Header()["Statefs-View-Rows"]; rec.Code != http.StatusOK || set {
			t.Fatalf("%s: HTTP %d, headers %v", route, rec.Code, rec.Header())
		}
	}
}

// missingBlock is coldBlocks without its middle block: a member that lost
// the rows [30, 60). The manifest has no other sign of it.
type missingBlock struct{ *coldBlocks }

func (m missingBlock) Manifest(ctx context.Context, member access.Member, ns string) (access.Manifest, error) {
	manifest, err := m.coldBlocks.Manifest(ctx, member, ns)
	manifest.Blocks = append(manifest.Blocks[:1:1], manifest.Blocks[2:]...)
	return manifest, err
}

// TestPositions_ViewRowsCountsRealRows: positions that no block holds are
// not counted, and a view with no row says 0 in every format. It never
// leaves the number out.
func TestPositions_ViewRowsCountsRealRows(t *testing.T) {
	svc, tok := coldService(t, missingBlock{&coldBlocks{files: writeBlocks(t, 3, 30), perBlock: 30}})
	svc.diskHeadroom = func() (uint64, error) { return 1 << 40, nil }
	rec, out := askPositions(t, svc, tok, "SELECT count(*) FROM rows", [][]int64{{20, 69}})
	if out.ViewRows == nil || *out.ViewRows != 20 || fmt.Sprint(out.Rows) != "[[20]]" {
		t.Fatalf("a range over missing rows: HTTP %d %s, want 20 of its 50 positions", rec.Code, rec.Body.String())
	}

	gap := map[string]any{"namespace": "ns-1", "sql": "SELECT count(*) AS n FROM rows", "positions": [][]int64{{35, 40}}}
	rec = doRequest(t, svc, tok, "/api/v1/query", gap, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"view_rows":0,`) || !strings.Contains(rec.Body.String(), `"rows":[[0]]`) {
		t.Fatalf("json over missing rows: HTTP %d %s", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, svc, tok, "/api/v1/query", gap, func(body map[string]any, _ *http.Request) { body["format"] = "ndjson" })
	if rec.Header().Get("Statefs-View-Rows") != "0" {
		t.Fatalf("ndjson over missing rows: HTTP %d, headers %v", rec.Code, rec.Header())
	}

	delete(gap, "format")
	rec = doRequest(t, svc, tok, "/api/v1/query/export", gap, nil)
	if rec.Header().Get("Statefs-View-Rows") != "0" {
		t.Fatalf("export over missing rows: HTTP %d, headers %v", rec.Code, rec.Header())
	}
}

// emptyTail is a namespace with no rows.
type emptyTail struct{}

func (emptyTail) Head(context.Context, access.Member, string) (int64, error) { return 0, nil }

func (emptyTail) WriteTail(context.Context, access.Member, string, int64, string) (int64, error) {
	return 0, nil
}

func TestPositions_EmptyNamespace(t *testing.T) {
	svc, tok := coldService(t, zeroBlocks{})
	svc.Access.Tail = emptyTail{}
	rec, _ := askPositions(t, svc, tok, "SELECT * FROM rows", [][]int64{{0, 0}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "the namespace has no rows") {
		t.Fatalf("HTTP %d %s", rec.Code, rec.Body.String())
	}
}

func TestPositions_NDJSONAndExport(t *testing.T) {
	svc, tok, _ := positionsRig(t)
	body := map[string]any{"namespace": "ns-1", "sql": "SELECT i FROM rows WHERE i > 88", "positions": [][]int64{{85, 91}}}
	rec := doRequest(t, svc, tok, "/api/v1/query", body, func(b map[string]any, _ *http.Request) { b["format"] = "ndjson" })
	if rec.Code != http.StatusOK || rec.Body.String() != "{\"i\":89}\n{\"i\":90}\n{\"i\":91}\n" {
		t.Fatalf("ndjson: HTTP %d %s", rec.Code, rec.Body.String())
	}

	if h := rec.Header(); h.Get("Statefs-View-Rows") != "7" || h.Get("Statefs-Rows") != "3" || h.Get("Statefs-Scanned") != "120" {
		t.Fatalf("ndjson headers: %v", h)
	}

	delete(body, "format")
	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()
	resp, data, err := postExport(t, srv, tok, body)
	if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Statefs-View-Rows") != "7" || resp.Trailer.Get("Statefs-Export-Rows") != "3" {
		t.Fatalf("export: HTTP %d %v, headers %v, trailers %v", resp.StatusCode, err, resp.Header, resp.Trailer)
	}

	if n := parquetRows(t, data); n != 3 {
		t.Fatalf("the export holds %d rows, want 3", n)
	}
}

// TestPositions_CatalogStatements: DESCRIBE and SHOW TABLES carry view_rows
// too. SHOW TABLES reads no rows, so its view has 0.
func TestPositions_CatalogStatements(t *testing.T) {
	svc, tok, _ := positionsRig(t)
	for text, want := range map[string]int64{"DESCRIBE rows": 5, "SUMMARIZE rows": 5, "SHOW TABLES": 0} {
		rec, out := askPositions(t, svc, tok, text, [][]int64{{0, 4}})
		if rec.Code != http.StatusOK || out.ViewRows == nil || *out.ViewRows != want {
			t.Errorf("%s: HTTP %d %s, want view_rows %d", text, rec.Code, rec.Body.String(), want)
		}
	}
}

// TestPositions_LegacyPathRefuses: the scan path has no block manifest, so
// it says no; it must not answer over every row.
func TestPositions_LegacyPathRefuses(t *testing.T) {
	svc, tok, _ := positionsRig(t)
	svc.Access = nil
	rec, _ := askPositions(t, svc, tok, "SELECT * FROM rows", [][]int64{{0, 1}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "positions needs the access layer") {
		t.Fatalf("HTTP %d %s", rec.Code, rec.Body.String())
	}
}

// TestPositions_HelpersAreHidden: the caller's SQL sees the record's own
// columns and no table but rows.
func TestPositions_HelpersAreHidden(t *testing.T) {
	svc, tok, _ := positionsRig(t)
	for _, text := range []string{
		"SELECT " + positionColumn + " FROM rows",
		"SELECT rows." + positionColumn + " FROM rows",
		"SELECT _positioned.i FROM rows",
		"SELECT * FROM _positioned",
		"SELECT * FROM postings",
	} {
		if rec, _ := askPositions(t, svc, tok, text, [][]int64{{80, 99}}); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: HTTP %d %s", text, rec.Code, rec.Body.String())
		}
	}

	_, out := askPositions(t, svc, tok, "SELECT * FROM rows", [][]int64{{80, 99}})
	if !reflect.DeepEqual(out.Columns, []string{"i", "event", "amount"}) {
		t.Fatalf("columns %v", out.Columns)
	}
}

// rangesCells binds a view for ranges and answers the query's cells.
func rangesCells(t *testing.T, view *access.View, ranges access.Ranges, query string) [][]string {
	t.Helper()
	plan := mustPlan(t, view)
	viewSQL, err := bindRangesView(view, ranges, plan)
	if err != nil {
		t.Fatal(err)
	}

	return queryCells(t, nil, viewSQL, plan, query)
}

// TestBindRangesView_NamesTheHelpersUse: records with a column named like
// the helper column, "position" or file_row_number keep those values, in a
// block and in the tail.
func TestBindRangesView_NamesTheHelpersUse(t *testing.T) {
	record := func(i int64) types.Record {
		return types.Record{positionColumn: 100 + i, "position": 200 + i, "file_row_number": 300 + i}
	}
	view := blocksView(t, []types.Record{record(0), record(1), record(2)}, []types.Record{record(3), record(4), record(5)})
	withTail(t, view,
		`{"__statefs_position":106,"position":206,"file_row_number":306}`,
		`{"__statefs_position":107,"position":207,"file_row_number":307}`)

	got := rangesCells(t, view, access.Ranges{{From: 2, To: 3}, {From: 7, To: 7}},
		`SELECT "__statefs_position", position, file_row_number FROM rows ORDER BY position`)
	want := [][]string{{"102", "202", "302"}, {"103", "203", "303"}, {"107", "207", "307"}}
	if !sameCells(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestBindRangesView_Types: a column has the type the unfiltered view gives
// it when the sources that decide the type are in the view. When a range
// leaves those sources out, the column has the type of the sources that are
// left, exactly as an index filter over the same rows does.
func TestBindRangesView_Types(t *testing.T) {
	view := blocksView(t,
		[]types.Record{{"n": int64(1)}, {"n": int64(2)}},
		[]types.Record{{"n": "three"}, {"n": "four"}})
	withTail(t, view, `{"n":5,"day":"2026-01-02"}`, `{"n":6,"day":"2026-01-03"}`)
	const q = "SELECT typeof(n), n FROM rows"
	plan := mustPlan(t, view)
	whole := queryCells(t, nil, bindViewSQL(view, plan), plan, q)
	if got := rangesCells(t, view, access.Ranges{{From: 0, To: 5}}, q); !sameCells(got, whole) || len(got) != 6 {
		t.Fatalf("every row: %v, want the unfiltered view's %v", got, whole)
	}

	if got := rangesCells(t, view, access.Ranges{{From: 5, To: 5}}, "SELECT typeof(day), day FROM rows"); !sameCells(got, [][]string{{"VARCHAR", "2026-01-03"}}) {
		t.Fatalf("a date string in the tail: %v", got)
	}

	// The view the access layer opens for [0, 1]: the first block alone.
	pruned := &access.View{Blocks: view.Blocks[:1], BlockFiles: view.BlockFiles[:1], TailStart: view.TailStart, AsOfHead: view.AsOfHead}
	got := rangesCells(t, pruned, access.Ranges{{From: 0, To: 1}}, q)
	prunedPlan := mustPlan(t, pruned)
	filtered, err := bindFilteredView(pruned, []int64{0, 1}, t.TempDir(), prunedPlan)
	if err != nil {
		t.Fatal(err)
	}

	defer filtered.cleanup()
	byFilter := queryCells(t, filtered.preSQL, filtered.viewSQL, prunedPlan, q)
	if !sameCells(got, byFilter) || !sameCells(got, [][]string{{"BIGINT", "1"}, {"BIGINT", "2"}}) {
		t.Fatalf("a pruned view: %v, by filter %v", got, byFilter)
	}
}

// TestBindRangesView_InconsistentView: refs and files that do not pair up
// are refused, not indexed out of range.
func TestBindRangesView_InconsistentView(t *testing.T) {
	view := &access.View{BlockFiles: []string{"/cache/ns/b0.parquet"}, Blocks: []access.BlockRef{{RowEnd: 9}, {RowStart: 10, RowEnd: 19}}}
	if _, err := bindRangesView(view, access.Ranges{{From: 0, To: 19}}, castPlan{}); err == nil {
		t.Fatal("a view with more refs than files must be refused")
	}
}

// TestRangesPredicate: the binary search keeps exactly the positions in a
// range, for the most ranges a request may name.
func TestRangesPredicate(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	for _, n := range []int{1, 2, 3, 7, maxPositionRanges} {
		// Runs of 1, 2 or 3 rows, with 2 or more rows between them.
		var ranges access.Ranges
		var rows, sum int64
		for i := range int64(n) {
			r := access.Range{From: 5*i + 1, To: 5*i + 1 + i%3}
			ranges = append(ranges, r)
			for p := r.From; p <= r.To; p++ {
				rows, sum = rows+1, sum+p
			}
		}

		var gotRows, gotSum int64
		query := fmt.Sprintf("SELECT count(*), sum(p) FROM range(%d) t(p) WHERE %s", 5*n+20, rangesPredicate("p", ranges))
		if err := db.QueryRow(query).Scan(&gotRows, &gotSum); err != nil {
			t.Fatalf("%d ranges: %v", n, err)
		}

		if gotRows != rows || gotSum != sum {
			t.Errorf("%d ranges: %d rows, sum %d; want %d, %d", n, gotRows, gotSum, rows, sum)
		}
	}
}

// TestNumbersByScan: insertion order is kept when a source is numbered by
// scan order, and only then.
func TestNumbersByScan(t *testing.T) {
	for name, c := range map[string]struct {
		view  access.View
		casts castPlan
		want  bool
	}{
		"plain blocks": {access.View{BlockFiles: []string{"b0"}}, castPlan{rowNumbered: map[string]bool{}}, false},
		"a tail":       {access.View{TailFile: "tail"}, castPlan{}, true},
		"a block with its own file_row_number": {access.View{BlockFiles: []string{"b0"}},
			castPlan{rowNumbered: map[string]bool{"b0": true}}, true},
	} {
		if got := numbersByScan(&c.view, c.casts); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// TestPositions_LeaveNoFiles: the tail file and the spill and result
// directories are gone when a query and a refused query have ended.
func TestPositions_LeaveNoFiles(t *testing.T) {
	svc, tok, _ := positionsRig(t)
	for _, text := range []string{"SELECT i FROM rows", "SELECT nosuch FROM rows"} {
		askPositions(t, svc, tok, text, [][]int64{{80, 99}})
	}

	err := filepath.WalkDir(svc.Access.Root, func(path string, entry os.DirEntry, err error) error {
		if strings.HasPrefix(entry.Name(), "tail-") || strings.HasPrefix(entry.Name(), "~") {
			t.Errorf("left behind: %s", path)
		}

		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
