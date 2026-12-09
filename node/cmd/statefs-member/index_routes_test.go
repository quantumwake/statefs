package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// newIndexRouteEngine opens a fresh WAL-mode engine under the test's own
// temp directory — everything the index routes need and nothing a full
// replicated member would add.
func newIndexRouteEngine(t *testing.T) *engine.Engine {
	t.Helper()

	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true

	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	t.Cleanup(func() { eng.Close() })
	return eng
}

// newIndexRouteServer declares indexes, appends the given records
// (directly through the engine — the append route needs a full
// replicated *node.Node, which is a heavier rig than these handler tests
// need; see the task report for why), and returns an httptest server
// serving only the routes this file adds.
func newIndexRouteServer(t *testing.T, eng *engine.Engine, verifier *ticket.Verifier, definitions []index.Definition, ns string, records ...types.Record) *httptest.Server {
	t.Helper()

	return newIndexRouteServerWithGate(t, eng, newTicketGate(verifier, nil, admission{}), definitions, ns, records...)
}

// newIndexRouteServerWithGate is newIndexRouteServer for the one test
// that needs the WHOLE gate rather than a bare verifier: D-A9's
// per-tenant origin narrowing, which reads a *node.Node the ordinary
// handler tests have no use for.
func newIndexRouteServerWithGate(t *testing.T, eng *engine.Engine, gate ticketGate, definitions []index.Definition, ns string, records ...types.Record) *httptest.Server {
	t.Helper()

	if len(definitions) > 0 {
		if err := eng.SetIndexes(context.Background(), ns, definitions); err != nil {
			t.Fatalf("set indexes: %v", err)
		}
	}

	for _, record := range records {
		if _, err := eng.Append(context.Background(), ns, []types.Record{record}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	mux := http.NewServeMux()
	registerIndexRoutes(mux, eng, gate, 0, &node.ReadMeter{}) // 0 = no clamp, unless a test overrides it
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// getJSON issues a GET and decodes the JSON body into out, answering the
// status code.
func getJSON(t *testing.T, url string, out any) int {
	t.Helper()

	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}

	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode %s: %v", url, err)
		}
	}

	return resp.StatusCode
}

func TestIndexStatesHandler(t *testing.T) {
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}
	server := newIndexRouteServer(t, eng, nil, definitions, "ns1", types.Record{"name": "a"})

	var states map[string]index.State
	if status := getJSON(t, server.URL+"/api/v1/index/ns1", &states); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}

	got, ok := states["by_name"]
	if !ok || got.State != index.StateReady {
		t.Fatalf("by_name state = %+v, ok=%v", got, ok)
	}

	// A namespace with nothing declared answers an empty map, not null.
	var empty map[string]index.State
	body := getRaw(t, server.URL+"/api/v1/index/no-such-ns")
	if err := json.Unmarshal(body, &empty); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected an empty (non-null) map, got %v (raw %s)", empty, body)
	}
}

// getRaw is getJSON without decoding, for asserting the raw shape (e.g.
// "{}" rather than "null").
func getRaw(t *testing.T, url string) []byte {
	t.Helper()

	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}

	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	return body
}

type postingsPage struct {
	Positions []int64 `json:"positions"`
	Next      *int64  `json:"next"`
}

func TestPostingsHandlerLookupAndPaging(t *testing.T) {
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}
	names := []types.Record{{"name": "bash"}, {"name": "bash"}, {"name": "grep"}, {"name": "bash"}, {"name": "bash"}}
	server := newIndexRouteServer(t, eng, nil, definitions, "ns1", names...)

	// Plain lookup: positions 0, 1, 3, 4 carry "bash".
	var page postingsPage
	if status := getJSON(t, server.URL+"/api/v1/index/ns1/by_name/postings?key=bash", &page); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}

	if got, want := page.Positions, []int64{0, 1, 3, 4}; !int64sEqual(got, want) {
		t.Fatalf("positions = %v, want %v", got, want)
	}

	if page.Next == nil || *page.Next != 4 {
		t.Fatalf("next = %v, want 4", page.Next)
	}

	// Paged: limit=2 answers the first two, next=1; a second call with
	// next=1 continues from position 3.
	var first postingsPage
	getJSON(t, server.URL+"/api/v1/index/ns1/by_name/postings?key=bash&limit=2", &first)
	if got, want := first.Positions, []int64{0, 1}; !int64sEqual(got, want) {
		t.Fatalf("page 1 = %v, want %v", got, want)
	}

	var second postingsPage
	getJSON(t, server.URL+"/api/v1/index/ns1/by_name/postings?key=bash&limit=2&next=1", &second)
	if got, want := second.Positions, []int64{3, 4}; !int64sEqual(got, want) {
		t.Fatalf("page 2 = %v, want %v", got, want)
	}

	// A key that indexes nothing answers an empty page with a null next.
	var none postingsPage
	getJSON(t, server.URL+"/api/v1/index/ns1/by_name/postings?key=nope", &none)
	if len(none.Positions) != 0 || none.Next != nil {
		t.Fatalf("expected empty page with null next, got %+v", none)
	}

	// Walking off the end: a cursor at the last position answers an empty
	// page with a null next, which is how a client's paging loop ends.
	var past postingsPage
	getJSON(t, server.URL+"/api/v1/index/ns1/by_name/postings?key=bash&next=4", &past)
	if len(past.Positions) != 0 || past.Next != nil {
		t.Fatalf("expected exhausted page, got %+v", past)
	}

	// An enormous limit answers the whole (short) list rather than trying
	// to reserve room for it.
	var huge postingsPage
	if status := getJSON(t, server.URL+"/api/v1/index/ns1/by_name/postings?key=bash&limit=9223372036854775807", &huge); status != http.StatusOK {
		t.Fatalf("huge limit: status %d", status)
	}

	if got, want := huge.Positions, []int64{0, 1, 3, 4}; !int64sEqual(got, want) {
		t.Fatalf("huge limit: positions = %v, want %v", got, want)
	}

	// An empty page is [] on the wire, never null, so a caller can iterate
	// it without a nil check.
	if body := getRaw(t, server.URL+"/api/v1/index/ns1/by_name/postings?key=nope"); !strings.Contains(string(body), `"positions":[]`) {
		t.Fatalf("empty page should carry [], got %s", body)
	}
}

// TestPostingsPagingRefusals checks that a paging argument that cannot be
// read is refused rather than quietly replaced by its default: a cursor
// silently ignored would serve the head of the list forever.
func TestPostingsPagingRefusals(t *testing.T) {
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}
	server := newIndexRouteServer(t, eng, nil, definitions, "ns1", types.Record{"name": "a"})

	for _, url := range []string{
		"/api/v1/index/ns1/by_name/postings?key=a&limit=abc",
		"/api/v1/index/ns1/by_name/postings?key=a&limit=0",
		"/api/v1/index/ns1/by_name/postings?key=a&limit=-3",
		"/api/v1/index/ns1/by_name/postings?key=a&next=abc",
	} {
		var out map[string]any
		if status := getJSON(t, server.URL+url, &out); status != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (body %v)", url, status, out)
		}
	}
}

func TestPostingsHandlerKinds(t *testing.T) {
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{
		{Name: "by_count", Type: "hash", Column: "count"},
		{Name: "by_flag", Type: "hash", Column: "flag"},
	}
	records := []types.Record{{"count": 7.0, "flag": true}, {"count": 7.0, "flag": false}}
	server := newIndexRouteServer(t, eng, nil, definitions, "ns1", records...)

	var numbers postingsPage
	getJSON(t, server.URL+"/api/v1/index/ns1/by_count/postings?key=7&kind=number", &numbers)
	if got, want := numbers.Positions, []int64{0, 1}; !int64sEqual(got, want) {
		t.Fatalf("number kind: positions = %v, want %v", got, want)
	}

	var flags postingsPage
	getJSON(t, server.URL+"/api/v1/index/ns1/by_flag/postings?key=true&kind=bool", &flags)
	if got, want := flags.Positions, []int64{0}; !int64sEqual(got, want) {
		t.Fatalf("bool kind: positions = %v, want %v", got, want)
	}
}

func TestPostingsHandlerRefusals(t *testing.T) {
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}
	server := newIndexRouteServer(t, eng, nil, definitions, "ns1", types.Record{"name": "a"})

	cases := []struct {
		name string
		url  string
		want int
	}{
		{"missing key", "/api/v1/index/ns1/by_name/postings", http.StatusBadRequest},
		{"bad kind", "/api/v1/index/ns1/by_name/postings?key=a&kind=nonsense", http.StatusBadRequest},
		{"bad number", "/api/v1/index/ns1/by_name/postings?key=nope&kind=number", http.StatusBadRequest},
		{"unknown index", "/api/v1/index/ns1/no_such_index/postings?key=a", http.StatusNotFound},
		{"undeclared namespace", "/api/v1/index/other-ns/by_name/postings?key=a", http.StatusNotFound},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out map[string]any
			if status := getJSON(t, server.URL+c.url, &out); status != c.want {
				t.Fatalf("status = %d, want %d (body %v)", status, c.want, out)
			}
		})
	}
}

func TestRangeHandler(t *testing.T) {
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_score", Type: "btree", Column: "score"}}
	records := []types.Record{{"score": 1.0}, {"score": 5.0}, {"score": 9.0}, {"score": 3.0}}
	server := newIndexRouteServer(t, eng, nil, definitions, "ns1", records...)

	// Range answers positions ascending by POSITION (not by value), so
	// with scores [1.0, 5.0, 9.0, 3.0] at positions [0,1,2,3]:
	var closed postingsPage
	getJSON(t, server.URL+"/api/v1/index/ns1/by_score/range?low=2&high=9&kind=number", &closed)
	if got, want := closed.Positions, []int64{1, 2, 3}; !int64sEqual(got, want) {
		t.Fatalf("closed range = %v, want %v", got, want)
	}

	var openLow postingsPage
	getJSON(t, server.URL+"/api/v1/index/ns1/by_score/range?high=5&kind=number", &openLow)
	if got, want := openLow.Positions, []int64{0, 1, 3}; !int64sEqual(got, want) {
		t.Fatalf("open-low range = %v, want %v", got, want)
	}

	// Asking a range of a vector-only index is the wrong kind of index.
	vecDefs := []index.Definition{{Name: "by_vec", Type: "vector", Column: "v", Dimensions: 2, Metric: index.MetricCosine, Model: "m"}}
	if err := eng.SetIndexes(context.Background(), "ns1", append(definitions, vecDefs...)); err != nil {
		t.Fatalf("set indexes: %v", err)
	}

	var refusal map[string]any
	if status := getJSON(t, server.URL+"/api/v1/index/ns1/by_vec/range?low=1", &refusal); status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %v", status, refusal)
	}

	// Neither bound named: the whole index, every position it holds.
	var open postingsPage
	if status := getJSON(t, server.URL+"/api/v1/index/ns1/by_score/range", &open); status != http.StatusOK {
		t.Fatalf("open range: status %d", status)
	}

	if got, want := open.Positions, []int64{0, 1, 2, 3}; !int64sEqual(got, want) {
		t.Fatalf("open range = %v, want %v", got, want)
	}

	// A kind nobody can read is refused even when no bound uses it — a
	// typo must not be quietly answered as "the whole index".
	var badKind map[string]any
	if status := getJSON(t, server.URL+"/api/v1/index/ns1/by_score/range?kind=nonsense", &badKind); status != http.StatusBadRequest {
		t.Fatalf("bad kind with no bounds: status = %d, want 400", status)
	}
}

// ─── the read-rate meter (postings/range/rows) ─────────────────────

// TestPostingsHandlerRecordsThePageReturned pins the meter counts
// the PAGE the response body actually carries (writePage's own cap), not
// the full posting list a lookup found.
func TestPostingsHandlerRecordsThePageReturned(t *testing.T) {
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}
	if err := eng.SetIndexes(context.Background(), "ns1", definitions); err != nil {
		t.Fatalf("set indexes: %v", err)
	}

	for _, name := range []string{"bash", "bash", "grep", "bash"} {
		if _, err := eng.Append(context.Background(), "ns1", []types.Record{{"name": name}}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	reads := &node.ReadMeter{}
	mux := http.NewServeMux()
	registerIndexRoutes(mux, eng, newTicketGate(nil, nil, admission{}), 0, reads)
	server := httptest.NewServer(mux)
	defer server.Close()

	// Full lookup: all 3 "bash" positions come back in one page.
	var page postingsPage
	if status := getJSON(t, server.URL+"/api/v1/index/ns1/by_name/postings?key=bash", &page); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}

	requests, rows := reads.Totals()
	if requests != 1 || rows != int64(len(page.Positions)) {
		t.Fatalf("got (%d, %d), want (1, %d)", requests, rows, len(page.Positions))
	}

	// A page-limited call records only the page actually returned (1 row),
	// never the full 3-position list the lookup found underneath.
	var limited postingsPage
	getJSON(t, server.URL+"/api/v1/index/ns1/by_name/postings?key=bash&limit=1", &limited)

	requests, rows = reads.Totals()
	wantRows := int64(len(page.Positions)) + int64(len(limited.Positions))
	if requests != 2 || rows != wantRows {
		t.Fatalf("got (%d, %d), want (2, %d)", requests, rows, wantRows)
	}
}

// TestPostingsHandlerRefusalRecordsNothing pins the other half: a refused
// postings call (an unknown index, 404) must not touch the meter at all.
func TestPostingsHandlerRefusalRecordsNothing(t *testing.T) {
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}
	if err := eng.SetIndexes(context.Background(), "ns1", definitions); err != nil {
		t.Fatalf("set indexes: %v", err)
	}

	reads := &node.ReadMeter{}
	mux := http.NewServeMux()
	registerIndexRoutes(mux, eng, newTicketGate(nil, nil, admission{}), 0, reads)
	server := httptest.NewServer(mux)
	defer server.Close()

	var out map[string]any
	if status := getJSON(t, server.URL+"/api/v1/index/ns1/no_such_index/postings?key=a", &out); status != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", status)
	}

	if requests, rows := reads.Totals(); requests != 0 || rows != 0 {
		t.Fatalf("refused postings call recorded (%d, %d), want (0, 0)", requests, rows)
	}
}

// TestRangeHandlerRecordsSuccessfulReads pins the read rate for /range: one
// request plus the rows the page actually carries.
func TestRangeHandlerRecordsSuccessfulReads(t *testing.T) {
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_score", Type: "btree", Column: "score"}}
	if err := eng.SetIndexes(context.Background(), "ns1", definitions); err != nil {
		t.Fatalf("set indexes: %v", err)
	}

	for _, score := range []float64{1.0, 5.0, 9.0} {
		if _, err := eng.Append(context.Background(), "ns1", []types.Record{{"score": score}}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	reads := &node.ReadMeter{}
	mux := http.NewServeMux()
	registerIndexRoutes(mux, eng, newTicketGate(nil, nil, admission{}), 0, reads)
	server := httptest.NewServer(mux)
	defer server.Close()

	var page postingsPage
	if status := getJSON(t, server.URL+"/api/v1/index/ns1/by_score/range?low=2&high=9&kind=number", &page); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}

	requests, rows := reads.Totals()
	if requests != 1 || rows != int64(len(page.Positions)) {
		t.Fatalf("got (%d, %d), want (1, %d)", requests, rows, len(page.Positions))
	}
}

// TestRowsHandlerRecordsSuccessfulReads pins the read rate for /rows: one request
// plus the rows the engine actually answered.
func TestRowsHandlerRecordsSuccessfulReads(t *testing.T) {
	eng := newIndexRouteEngine(t)
	for i := 0; i < 3; i++ {
		if _, err := eng.Append(context.Background(), "rows-meter", []types.Record{{"i": i}}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	reads := &node.ReadMeter{}
	mux := http.NewServeMux()
	registerIndexRoutes(mux, eng, newTicketGate(nil, nil, admission{}), 0, reads)
	server := httptest.NewServer(mux)
	defer server.Close()

	resp, err := http.Get(server.URL + "/api/v1/state/rows-meter/rows?positions=0,1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	if requests, rows := reads.Totals(); requests != 1 || rows != 2 {
		t.Fatalf("got (%d, %d), want (1, 2)", requests, rows)
	}
}

// TestRowsHandlerRefusalRecordsNothing pins the other half: the
// too_many_positions refusal must not touch the meter.
func TestRowsHandlerRefusalRecordsNothing(t *testing.T) {
	eng := newIndexRouteEngine(t)
	if _, err := eng.Append(context.Background(), "rows-meter-refused", []types.Record{{"a": 1}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	reads := &node.ReadMeter{}
	mux := http.NewServeMux()
	registerIndexRoutes(mux, eng, newTicketGate(nil, nil, admission{}), 1, reads) // cap of 1
	server := httptest.NewServer(mux)
	defer server.Close()

	resp, err := http.Get(server.URL + "/api/v1/state/rows-meter-refused/rows?positions=0,1,2")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (too_many_positions)", resp.StatusCode)
	}

	if requests, rows := reads.Totals(); requests != 0 || rows != 0 {
		t.Fatalf("refused rows call recorded (%d, %d), want (0, 0)", requests, rows)
	}
}

func TestSearchHandler(t *testing.T) {
	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_vec", Type: "vector", Column: "v", Dimensions: 2, Metric: index.MetricCosine, Model: "m1"}}
	records := []types.Record{
		{"v": []float64{1, 0}},
		{"v": []float64{0, 1}},
		{"v": []float64{0.9, 0.1}},
	}
	server := newIndexRouteServer(t, eng, nil, definitions, "ns1", records...)

	body := `{"model":"m1","vector":[1,0],"k":2}`
	resp, err := http.Post(server.URL+"/api/v1/index/ns1/by_vec/search", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	var out struct {
		Hits []index.Hit `json:"hits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if len(out.Hits) != 2 || out.Hits[0].Position != 0 {
		t.Fatalf("hits = %+v, want position 0 first", out.Hits)
	}

	// An omitted model is not a wrong model: both SDKs send the smaller
	// body against a single-model index, and the index answers on its own
	// declared model.
	resp3, err := http.Post(server.URL+"/api/v1/index/ns1/by_vec/search", "application/json", strings.NewReader(`{"vector":[1,0],"k":1}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}

	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("search without a model: status %d, want 200", resp3.StatusCode)
	}

	// Wrong model, wrong dimensions, and k<=0 are all 400s: a bad argument
	// is the caller's fault, checked against the index's own declaration.
	refusals := []string{
		`{"model":"wrong","vector":[1,0],"k":2}`,
		`{"model":"","vector":[1,0],"k":2}`,
		`{"model":"m1","vector":[1,0,0],"k":2}`,
		`{"model":"m1","vector":[1,0],"k":0}`,
		`{"model":"m1","vector":[1,0],"k":-1}`,
		`not json at all`,
	}
	for _, body := range refusals {
		resp, err := http.Post(server.URL+"/api/v1/index/ns1/by_vec/search", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("post: %v", err)
		}

		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("body %s: status %d, want 400", body, resp.StatusCode)
		}
	}

	// A non-vector index refuses search as the wrong kind of index.
	hashDefs := append(definitions, index.Definition{Name: "by_name", Type: "hash", Column: "name"})
	if err := eng.SetIndexes(context.Background(), "ns1", hashDefs); err != nil {
		t.Fatalf("set indexes: %v", err)
	}

	resp2, err := http.Post(server.URL+"/api/v1/index/ns1/by_name/search", "application/json", strings.NewReader(`{"model":"m1","vector":[1,0],"k":1}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}

	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", resp2.StatusCode)
	}
}

func TestRowsHandler(t *testing.T) {
	eng := newIndexRouteEngine(t)
	records := make([]types.Record, 5)
	for i := range records {
		records[i] = types.Record{"n": i}
	}

	server := newIndexRouteServer(t, eng, nil, nil, "ns1", records...)

	var out struct {
		Rows []engine.PositionedRecord `json:"rows"`
	}
	// Order preserved, a duplicate answered twice, position 99 past the
	// head omitted.
	if status := getJSON(t, server.URL+"/api/v1/state/ns1/rows?positions=3,1,1,99", &out); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}

	wantPositions := []int64{3, 1, 1}
	if len(out.Rows) != len(wantPositions) {
		t.Fatalf("rows = %+v, want %d entries", out.Rows, len(wantPositions))
	}

	for i, want := range wantPositions {
		if out.Rows[i].Position != want {
			t.Fatalf("row %d: position %d, want %d", i, out.Rows[i].Position, want)
		}
	}

	// A malformed position is a bad request.
	var refusal map[string]any
	if status := getJSON(t, server.URL+"/api/v1/state/ns1/rows?positions=abc", &refusal); status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", status)
	}

	if status := getJSON(t, server.URL+"/api/v1/state/ns1/rows?positions=-1", &refusal); status != http.StatusBadRequest {
		t.Fatalf("negative position: status = %d, want 400", status)
	}

	// Asking for nothing answers [] rather than null, so a caller can
	// iterate the answer without a nil check.
	if body := getRaw(t, server.URL+"/api/v1/state/ns1/rows"); !strings.Contains(string(body), `"rows":[]`) {
		t.Fatalf("empty rows should carry [], got %s", body)
	}

	// Scattered positions inside one coalesced run still answer exactly
	// what was asked for, in order.
	var scattered struct {
		Rows []engine.PositionedRecord `json:"rows"`
	}
	if status := getJSON(t, server.URL+"/api/v1/state/ns1/rows?positions=4,0", &scattered); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}

	if len(scattered.Rows) != 2 || scattered.Rows[0].Position != 4 || scattered.Rows[1].Position != 0 {
		t.Fatalf("rows = %+v, want positions 4 then 0", scattered.Rows)
	}
}

// TestRequireReadyRefusesWithState exercises the 409 "not ready" branch
// directly: pkg/index has no state other than "ready" reachable today
// (Open recovers synchronously), so this drives requireReady with a fake
// index.Index rather than waiting for a real one to be behind.
func TestRequireReadyRefusesWithState(t *testing.T) {
	fake := fakeBuildingIndex{}
	rec := httptest.NewRecorder()
	if requireReady(rec, fake) {
		t.Fatal("expected requireReady to refuse a non-ready index")
	}

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}

	var state index.State
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if state.State != "building" || state.BuiltThrough != 42 {
		t.Fatalf("state = %+v", state)
	}
}

type fakeBuildingIndex struct{}

func (fakeBuildingIndex) Definition() index.Definition { return index.Definition{Name: "fake"} }
func (fakeBuildingIndex) State() index.State {
	return index.State{State: "building", BuiltThrough: 42, Epoch: 1}
}

// TestIndexRoutesRequireReadTicket checks that every route in this file
// shares the exact gate GET /api/v1/state/{ns} uses: no ticket -> 401,
// a valid read ticket -> through.
func TestIndexRoutesRequireReadTicket(t *testing.T) {
	pub, priv := mustKeypair(t)
	verifier := ticket.NewVerifier(pub, 30*time.Second)

	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}
	server := newIndexRouteServer(t, eng, verifier, definitions, "ns1", types.Record{"name": "a"})

	url := server.URL + "/api/v1/index/ns1"
	if status := getJSON(t, url, nil); status != http.StatusUnauthorized {
		t.Fatalf("no ticket: status %d, want 401", status)
	}

	now := time.Now()
	raw, err := ticket.Mint(priv, ticket.Payload{Namespace: "ns1", Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	if err := ticket.SignRequest(req, raw, nil, now); err != nil {
		t.Fatalf("sign: %v", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("with ticket: status %d, want 200", resp.StatusCode)
	}
}

// TestSearchTicketBindsTheBody is the regression test for the one route
// here that carries a body: pkg/ticket's MAC covers the body's SHA-256, so
// the member must verify against the exact bytes the caller signed. Both
// SDKs sign the search body (client/index.go postJSONData, the Python
// client's _data_request), so a member that authorized against a nil body
// would answer 401 to every correctly signed search.
func TestSearchTicketBindsTheBody(t *testing.T) {
	pub, priv := mustKeypair(t)
	verifier := ticket.NewVerifier(pub, 30*time.Second)

	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_vec", Type: "vector", Column: "v", Dimensions: 2, Metric: index.MetricCosine, Model: "m1"}}
	server := newIndexRouteServer(t, eng, verifier, definitions, "ns1", types.Record{"v": []float64{1, 0}})

	url := server.URL + "/api/v1/index/ns1/by_vec/search"
	body := []byte(`{"model":"m1","vector":[1,0],"k":1}`)

	now := time.Now()
	raw, err := ticket.Mint(priv, ticket.Payload{Namespace: "ns1", Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	// Signed over the body it sends: through.
	if status := postSigned(t, url, body, raw, body, now); status != http.StatusOK {
		t.Fatalf("body-signed search: status %d, want 200", status)
	}

	// Signed over nothing while sending a body: refused.
	if status := postSigned(t, url, body, raw, nil, now); status != http.StatusUnauthorized {
		t.Fatalf("search signed over an empty body: status %d, want 401", status)
	}

	// Signed over a different body than the one sent: refused.
	if status := postSigned(t, url, body, raw, []byte(`{"k":99}`), now); status != http.StatusUnauthorized {
		t.Fatalf("search signed over the wrong body: status %d, want 401", status)
	}

	// No ticket at all: refused.
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}

	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned search: status %d, want 401", resp.StatusCode)
	}
}

// postSigned POSTs sent to url with a ticket whose MAC is computed over
// signed, which is the same bytes in the honest case and different bytes
// in the tampering cases.
func postSigned(t *testing.T, url string, sent []byte, rawTicket string, signed []byte, now time.Time) int {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(sent))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")
	if err := ticket.SignRequest(req, rawTicket, signed, now); err != nil {
		t.Fatalf("sign: %v", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}

	defer resp.Body.Close()
	return resp.StatusCode
}

func mustKeypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	return pub, priv
}

func int64sEqual(got, want []int64) bool {
	if len(got) != len(want) {
		return false
	}

	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}

	return true
}

// TestIndexRoutesApplyTheTighterOriginCheck closes RFC-0019 §15.5's own
// disclosed gap: the index read surface shares the state routes' gate,
// so a ticket for a tenant application A created is refused (403) when
// application B's origin presents it, even though B's origin is on the
// cluster-wide union the CORS middleware admits. A request with no
// Origin header — every non-browser client — is unaffected.
func TestIndexRoutesApplyTheTighterOriginCheck(t *testing.T) {
	pub, priv := mustKeypair(t)
	member := &node.Node{}
	member.SetCORSOrigins(
		[]string{"https://a.example", "https://b.example"},
		map[string][]string{"tenant-a": {"https://a.example"}},
	)

	eng := newIndexRouteEngine(t)
	definitions := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}
	gate := newTicketGate(ticket.NewVerifier(pub, 30*time.Second), member, admission{})
	server := newIndexRouteServerWithGate(t, eng, gate, definitions, "ns1", types.Record{"name": "a"})

	now := time.Now()
	url := server.URL + "/api/v1/index/ns1"
	cases := []struct {
		name, origin string
		want         int
	}{
		{"no origin header is not a browser call", "", http.StatusOK},
		{"the tenant's own application origin passes", "https://a.example", http.StatusOK},
		{"another application's union-listed origin is refused", "https://b.example", http.StatusForbidden},
		{"an origin off the union entirely is refused", "https://evil.example", http.StatusForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := ticket.Mint(priv, ticket.Payload{
				Namespace: "ns1", Tenant: "tenant-a",
				Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
			if err != nil {
				t.Fatalf("mint: %v", err)
			}

			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}

			if err := ticket.SignRequest(req, raw, nil, now); err != nil {
				t.Fatalf("sign: %v", err)
			}

			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("do: %v", err)
			}

			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}
