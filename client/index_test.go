package client

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
)

// stubDirectory answers Route (pointing at member) and, when a bearer is
// configured, the ticket mint — so a test can assert the ticket header set
// lands on the member request without standing up real identity.
func stubDirectory(t *testing.T, memberURL, rawTicket string) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/cluster/route/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"namespace": strings.TrimPrefix(r.URL.Path, "/api/v1/cluster/route/"),
				"node_id":   "g1",
				"base_url":  memberURL,
				"primary":   map[string]string{"base_url": memberURL, "control_url": memberURL},
			})

		case r.URL.Path == "/auth/ticket":
			if rawTicket == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"ticket": rawTicket,
				"exp":    time.Now().Add(time.Minute).Unix(),
			})

		case strings.HasPrefix(r.URL.Path, "/api/v1/cluster/namespaces/"):
			// SetIndexes: echo the path back so the test can assert on it
			// via a header instead of parsing the body twice.
			w.Header().Set("X-Test-Path", r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// mintTestTicket builds a real, verifiable-shaped ticket (a fresh Ed25519
// key signs it) so ticket.SignRequest's MACKey derivation succeeds — the
// member in these tests never verifies it, only checks the header lands.
func mintTestTicket(t *testing.T) string {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := ticket.Mint(priv, ticket.Payload{
		Sub: "test", Namespace: "ns", Verbs: []string{ticket.VerbRead}, Exp: time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

// TestIndexesFetchesState covers the plain routed GET: path, ticket header,
// and decoding the per-index state map.
func TestIndexesFetchesState(t *testing.T) {
	raw := mintTestTicket(t)
	var gotPath string
	var gotTicket string

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotTicket = r.Header.Get(ticket.HeaderTicket)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]IndexState{
			"by_id": {State: IndexStateReady, BuiltThrough: 42, Epoch: 3},
		})
	}))
	defer member.Close()

	dir := stubDirectory(t, member.URL, raw)
	defer dir.Close()

	c := New(dir.URL, "", nil)
	c.Bearer = "opaque-bearer" // any non-empty bearer counts as a customer credential

	states, err := c.Indexes(context.Background(), "ns1")
	if err != nil {
		t.Fatal(err)
	}

	if gotPath != "/api/v1/index/ns1" {
		t.Fatalf("path = %q, want /api/v1/index/ns1", gotPath)
	}

	if gotTicket == "" {
		t.Fatal("member request carried no ticket header")
	}

	st, ok := states["by_id"]
	if !ok || st.State != IndexStateReady || st.BuiltThrough != 42 || st.Epoch != 3 {
		t.Fatalf("states[by_id] = %+v, ok=%v", st, ok)
	}
}

// TestLookupWalksAllPages: the posting list spans two pages, answered the
// way the member actually answers (RFC-0018 §2 — a non-null cursor on
// EVERY non-empty page, including the last, so the walk ends on the empty
// page that follows). Lookup must walk all three, hand back positions in
// order, and send key/kind on every page plus the cursor after the first.
func TestLookupWalksAllPages(t *testing.T) {
	var paths []string
	var queries []string

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Query().Get("next") {
		case "":
			_ = json.NewEncoder(w).Encode(map[string]any{"positions": []int64{5, 20}, "next": int64(20)})
		case "20":
			_ = json.NewEncoder(w).Encode(map[string]any{"positions": []int64{35}, "next": int64(35)})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"positions": []int64{}, "next": nil})
		}
	}))
	defer member.Close()

	dir := stubDirectory(t, member.URL, "")
	defer dir.Close()

	c := New(dir.URL, "", nil)
	positions, err := c.Lookup(context.Background(), "ns1", "by_id", "bash")
	if err != nil {
		t.Fatal(err)
	}

	want := []int64{5, 20, 35}
	if len(positions) != len(want) {
		t.Fatalf("positions = %v, want %v", positions, want)
	}

	for i := range want {
		if positions[i] != want[i] {
			t.Fatalf("positions = %v, want %v", positions, want)
		}
	}

	if len(paths) != 3 || paths[0] != "/api/v1/index/ns1/by_id/postings" {
		t.Fatalf("expected three calls to the postings path, got %v", paths)
	}

	if !strings.Contains(queries[0], "key=bash") || !strings.Contains(queries[0], "kind=string") {
		t.Fatalf("first page query = %q, want key=bash&kind=string", queries[0])
	}

	if !strings.Contains(queries[1], "next=20") || !strings.Contains(queries[1], "key=bash") {
		t.Fatalf("second page query = %q, want the cursor alongside the key", queries[1])
	}
}

// TestLookupStopsOnAnEmptyPage: a page with no positions ends the walk
// even when the member still names a cursor — otherwise the last page of
// a posting list would be asked for forever.
func TestLookupStopsOnAnEmptyPage(t *testing.T) {
	var calls int

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("next") == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"positions": []int64{5}, "next": int64(5)})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"positions": []int64{}, "next": int64(5)})
	}))
	defer member.Close()

	dir := stubDirectory(t, member.URL, "")
	defer dir.Close()

	c := New(dir.URL, "", nil)
	positions, err := c.Lookup(context.Background(), "ns1", "by_id", "bash")
	if err != nil {
		t.Fatal(err)
	}

	if len(positions) != 1 || positions[0] != 5 || calls != 2 {
		t.Fatalf("positions = %v after %d calls, want [5] after 2", positions, calls)
	}
}

// TestLookupRefusesAStuckCursor: a member that answers the same cursor
// twice would loop the walk forever; the client stops and says so.
func TestLookupRefusesAStuckCursor(t *testing.T) {
	var calls int

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"positions": []int64{5}, "next": int64(5)})
	}))
	defer member.Close()

	dir := stubDirectory(t, member.URL, "")
	defer dir.Close()

	c := New(dir.URL, "", nil)
	_, err := c.Lookup(context.Background(), "ns1", "by_id", "bash")
	if err == nil {
		t.Fatal("expected a refusal, not an endless walk")
	}

	if !strings.Contains(err.Error(), "did not advance") {
		t.Fatalf("error = %v, want it to name the stuck cursor", err)
	}

	if calls != 2 {
		t.Fatalf("calls = %d, want the walk to stop on the second page", calls)
	}
}

// TestRangeSendsNumberKind: an integer low/high is sent as kind=number,
// formatted as plain decimal text.
func TestRangeSendsNumberKind(t *testing.T) {
	var query string

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"positions": []int64{1, 2, 3}, "next": nil})
	}))
	defer member.Close()

	dir := stubDirectory(t, member.URL, "")
	defer dir.Close()

	c := New(dir.URL, "", nil)
	positions, err := c.Range(context.Background(), "ns1", "by_seq", 10, 20)
	if err != nil {
		t.Fatal(err)
	}

	if len(positions) != 3 {
		t.Fatalf("positions = %v", positions)
	}

	if !strings.Contains(query, "low=10") || !strings.Contains(query, "high=20") || !strings.Contains(query, "kind=number") {
		t.Fatalf("query = %q, want low=10&high=20&kind=number", query)
	}
}

// TestRangeKindMismatchRefusesLocally: low and high of different kinds is
// refused before any network call — a client bug, not a server refusal.
func TestRangeKindMismatchRefusesLocally(t *testing.T) {
	c := New("", "", nil) // no directory: a network call would fail loudly
	_, err := c.Range(context.Background(), "ns1", "by_seq", "10", 20)
	if err == nil {
		t.Fatal("expected an error for mismatched low/high kinds")
	}

	if !strings.Contains(err.Error(), "string") || !strings.Contains(err.Error(), "number") {
		t.Fatalf("error = %v, want it to name both kinds", err)
	}
}

// TestRangeOpenBound: a nil bound is an OPEN bound — the member reads an
// absent low or high that way — so only the named bound and the kind go
// on the query line. Both nil has nothing to ask and is refused locally.
func TestRangeOpenBound(t *testing.T) {
	var query string

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"positions": []int64{}, "next": nil})
	}))
	defer member.Close()

	dir := stubDirectory(t, member.URL, "")
	defer dir.Close()

	c := New(dir.URL, "", nil)
	if _, err := c.Range(context.Background(), "ns1", "by_seq", nil, 20); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(query, "low=") || !strings.Contains(query, "high=20") || !strings.Contains(query, "kind=number") {
		t.Fatalf("query = %q, want high=20&kind=number with no low", query)
	}

	if _, err := c.Range(context.Background(), "ns1", "by_seq", nil, nil); err == nil {
		t.Fatal("expected a refusal when neither bound is given")
	}
}

// TestRowsSplitsLongAsks: a posting list longer than one URL can carry is
// asked for in batches, and the answers concatenate in the order asked.
func TestRowsSplitsLongAsks(t *testing.T) {
	var batches [][]string

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.URL.Query().Get("positions"), ",")
		batches = append(batches, parts)

		rows := make([]map[string]any, 0, len(parts))
		for _, part := range parts {
			position, _ := strconv.ParseInt(part, 10, 64)
			rows = append(rows, map[string]any{"position": position, "record": map[string]any{"n": position}})
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"rows": rows})
	}))
	defer member.Close()

	dir := stubDirectory(t, member.URL, "")
	defer dir.Close()

	positions := make([]int64, rowsPerRequest*2+3)
	for i := range positions {
		positions[i] = int64(i)
	}

	c := New(dir.URL, "", nil)
	rows, err := c.Rows(context.Background(), "ns1", positions)
	if err != nil {
		t.Fatal(err)
	}

	if len(batches) != 3 || len(batches[0]) != rowsPerRequest || len(batches[2]) != 3 {
		t.Fatalf("batches sized %d/%d/%d, want %d/%d/3", len(batches[0]), len(batches[1]), len(batches[2]), rowsPerRequest, rowsPerRequest)
	}

	if len(rows) != len(positions) {
		t.Fatalf("rows = %d, want %d", len(rows), len(positions))
	}

	for i := range rows {
		if rows[i].Position != positions[i] {
			t.Fatalf("rows[%d].Position = %d, want %d (order must survive batching)", i, rows[i].Position, positions[i])
		}
	}
}

// TestIndexCallsRefuseAnUnreachableGroup: a group the directory knows but
// that has no member URL is refused by name, not by building a relative
// request URL that fails somewhere inside net/http.
func TestIndexCallsRefuseAnUnreachableGroup(t *testing.T) {
	dir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns1", "node_id": "g1", "base_url": ""})
	}))
	defer dir.Close()

	c := New(dir.URL, "", nil)
	_, err := c.Lookup(context.Background(), "ns1", "by_id", "x")
	if err == nil || !strings.Contains(err.Error(), "no reachable member") {
		t.Fatalf("error = %v, want it to name the unreachable group", err)
	}
}

// TestSearchSendsBodyAndTicket covers the one write-shaped (POST) call:
// the body carries model/vector/k/filter, the ticket header is the READ
// verb (a search reads, it does not write), and hits decode back.
func TestSearchSendsBodyAndTicket(t *testing.T) {
	raw := mintTestTicket(t)
	var gotPath string
	var gotTicket string
	var gotBody struct {
		Model  string    `json:"model"`
		Vector []float32 `json:"vector"`
		K      int       `json:"k"`
		Filter struct {
			Positions []int64 `json:"positions"`
		} `json:"filter"`
	}

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotTicket = r.Header.Get(ticket.HeaderTicket)
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hits": []SearchHit{{Position: 7, Score: 0.9}, {Position: 3, Score: 0.5}},
		})
	}))
	defer member.Close()

	dir := stubDirectory(t, member.URL, raw)
	defer dir.Close()

	c := New(dir.URL, "", nil)
	c.Bearer = "opaque-bearer"

	hits, err := c.Search(context.Background(), "ns1", "by_vec", "text-embed", []float32{0.1, 0.2}, 5, []int64{3, 7, 9})
	if err != nil {
		t.Fatal(err)
	}

	if gotPath != "/api/v1/index/ns1/by_vec/search" {
		t.Fatalf("path = %q", gotPath)
	}

	if gotTicket == "" {
		t.Fatal("search carried no ticket header")
	}

	if gotBody.Model != "text-embed" || gotBody.K != 5 || len(gotBody.Vector) != 2 {
		t.Fatalf("body = %+v", gotBody)
	}

	if len(gotBody.Filter.Positions) != 3 {
		t.Fatalf("filter.positions = %v", gotBody.Filter.Positions)
	}

	if len(hits) != 2 || hits[0].Position != 7 || hits[1].Position != 3 {
		t.Fatalf("hits = %+v", hits)
	}
}

// TestRowsBuildsPositionsQueryAndPreservesBigInts: the query string joins
// positions with commas per RFC-0018 §2's example, and a value past 2^53
// survives (json.Number handling, mirroring Scan's normalizeNumbers).
func TestRowsBuildsPositionsQueryAndPreservesBigInts(t *testing.T) {
	var query string

	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"rows":[
			{"position":4112,"record":{"id":"a","big":1785086675490691000}},
			{"position":913,"record":{"id":"b","big":7}}
		]}`))
	}))
	defer member.Close()

	dir := stubDirectory(t, member.URL, "")
	defer dir.Close()

	c := New(dir.URL, "", nil)
	rows, err := c.Rows(context.Background(), "ns1", []int64{4112, 7, 913})
	if err != nil {
		t.Fatal(err)
	}

	if query != "positions=4112,7,913" {
		t.Fatalf("query = %q, want positions=4112,7,913", query)
	}

	if len(rows) != 2 || rows[0].Position != 4112 || rows[1].Position != 913 {
		t.Fatalf("rows = %+v", rows)
	}

	big, ok := rows[0].Record["big"].(int64)
	if !ok || big != 1785086675490691000 {
		t.Fatalf("rows[0].big = %v (%T), want the exact int64", rows[0].Record["big"], rows[0].Record["big"])
	}
}

// TestRowsEmptyPositionsSkipsTheCall: an empty ask answers empty without a
// round trip (there is nothing to route to sensibly).
func TestRowsEmptyPositionsSkipsTheCall(t *testing.T) {
	c := New("", "", nil)
	rows, err := c.Rows(context.Background(), "ns1", nil)
	if err != nil || rows != nil {
		t.Fatalf("rows=%v err=%v, want nil,nil", rows, err)
	}
}

// TestSetIndexesPatchesTheDirectory: SetIndexes goes to the directory,
// not a member (RFC-0018 §3) — the directory validates and fans the
// declaration out, so the client only has to send the right shape there.
func TestSetIndexesPatchesTheDirectory(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody struct {
		Indexes []IndexDefinition `json:"indexes"`
	}

	dir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer dir.Close()

	c := New(dir.URL, "", nil)
	defs := []IndexDefinition{{Name: "by_id", Type: "hash", Column: "id"}}
	if err := c.SetIndexes(context.Background(), "ns1", defs); err != nil {
		t.Fatal(err)
	}

	if gotMethod != http.MethodPatch || gotPath != "/api/v1/cluster/namespaces/ns1/indexes" {
		t.Fatalf("%s %s, want PATCH /api/v1/cluster/namespaces/ns1/indexes", gotMethod, gotPath)
	}

	if len(gotBody.Indexes) != 1 || gotBody.Indexes[0].Name != "by_id" {
		t.Fatalf("body = %+v", gotBody)
	}
}

// TestIndexReadRefusals: the member's 400 (bad request — e.g. unknown
// index or wrong kind), 404, and 409 (not ready) all surface as errors
// naming the status, exactly like every other member call.
func TestIndexReadRefusals(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte("refused"))
			}))
			defer member.Close()

			dir := stubDirectory(t, member.URL, "")
			defer dir.Close()

			c := New(dir.URL, "", nil)
			_, err := c.Lookup(context.Background(), "ns1", "by_id", "x")
			if err == nil {
				t.Fatal("expected an error")
			}

			if !strings.Contains(err.Error(), "HTTP "+strconv.Itoa(status)) {
				t.Fatalf("error = %v, want it to name HTTP %d", err, status)
			}
		})
	}
}

// namedKey and namedFlag stand in for a caller's own column types — the
// reason encodeKind falls back to reflect instead of a bare type switch.
type namedKey string

type namedFlag bool

// TestEncodeKind covers the three kinds the wire distinguishes, the named
// types a caller's records actually carry, and the refusal.
func TestEncodeKind(t *testing.T) {
	cases := []struct {
		in       any
		text     string
		kind     string
		wantsErr bool
	}{
		{in: "bash", text: "bash", kind: "string"},
		{in: true, text: "true", kind: "bool"},
		{in: false, text: "false", kind: "bool"},
		{in: 42, text: "42", kind: "number"},
		{in: int64(-7), text: "-7", kind: "number"},
		{in: uint8(9), text: "9", kind: "number"},
		{in: 3.5, text: "3.5", kind: "number"},
		// 32-bit precision, or this would go out as 0.10000000149011612.
		{in: float32(0.1), text: "0.1", kind: "number"},
		{in: namedKey("tag"), text: "tag", kind: "string"},
		{in: namedFlag(true), text: "true", kind: "bool"},
		{in: nil, wantsErr: true},
		{in: []string{"nope"}, wantsErr: true},
	}

	for _, tc := range cases {
		text, kind, err := encodeKind(tc.in)
		if tc.wantsErr {
			if err == nil {
				t.Fatalf("encodeKind(%v): expected an error", tc.in)
			}

			continue
		}

		if err != nil {
			t.Fatalf("encodeKind(%v): %v", tc.in, err)
		}

		if text != tc.text || kind != tc.kind {
			t.Fatalf("encodeKind(%v) = (%q, %q), want (%q, %q)", tc.in, text, kind, tc.text, tc.kind)
		}
	}
}
