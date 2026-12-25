package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

// newPrecisionEngine opens a WAL-mode engine under dir: the member's own
// shape, where an append lands in the memtable first and seals later.
func newPrecisionEngine(t *testing.T, dir string) *engine.Engine {
	t.Helper()

	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.SegmentMaxAge = 0
	cfg.Compaction.MinBlocksToCompact = 2
	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	return eng
}

// decodeThroughRoute runs body through the append route's own decode step.
func decodeThroughRoute(t *testing.T, eng *engine.Engine, ns, body string) []types.Record {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/state/"+ns, strings.NewReader(body))
	w := httptest.NewRecorder()
	records, _, ok := prepareAppend(w, req, newCapsTestMember(t, eng), newTicketGate(nil, nil, admission{}), defaultTestCaps(), ns)
	if !ok {
		t.Fatalf("prepareAppend refused: %d %s", w.Code, w.Body.String())
	}

	return records
}

// readExact reads the namespace through the member's GET route and decodes
// the answer with UseNumber, so the test sees the exact text the member
// wrote, not a float64 the test itself rounded.
func readExact(t *testing.T, eng *engine.Engine, ns string) []map[string]any {
	t.Helper()

	server := newCapsTestServer(t, eng, newCapsTestMember(t, eng), defaultTestCaps())
	resp, err := http.Get(server.URL + "/api/v1/state/" + ns + "?offset=0&limit=100")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read status %d", resp.StatusCode)
	}

	var out struct {
		Records []map[string]any `json:"records"`
	}
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("decode read: %v", err)
	}

	return out.Records
}

// P1 through the append route: a string or a bool in a column whose first
// value is a number is kept after the seal, not stored as 0. The column
// holds a string, so it is a string column and each other value reads back
// as its JSON text. At v0.7.4 the member answered 10, 0, 0 here once the
// tail sealed.
func TestAppendKeepsMixedKindsAfterTheSeal(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	eng := newPrecisionEngine(t, dir)
	defer eng.Close()

	records := decodeThroughRoute(t, eng, "mix-ns", `[{"p":10},{"p":"x"},{"p":true},{"p":"007"},{"p":1.5}]`)
	if _, err := eng.Append(ctx, "mix-ns", records); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.SealTail(ctx, "mix-ns", false); err != nil {
		t.Fatal(err)
	}

	rows := readExact(t, eng, "mix-ns")
	got, _ := json.Marshal(rows)
	if string(got) != `[{"p":"10"},{"p":"x"},{"p":"true"},{"p":"007"},{"p":"1.5"}]` {
		t.Fatalf("after the seal: %s", got)
	}
}

// N4: a tail-only namespace's schema names each column with the type a
// seal would give it over every sampled value, not the first value's type.
func TestSampleColumnsUseTheSealRule(t *testing.T) {
	for _, tc := range []struct {
		values []any
		want   string
	}{
		{[]any{int64(10), 10.5}, "float64"},
		{[]any{int64(10), int64(11)}, "int64"},
		{[]any{int8(1), uint64(2)}, "int64"},
		{[]any{int64(1<<60 + 1), 0.5}, "float64"},
		{[]any{int64(1<<60 + 1), 2.0}, "int64"},
		{[]any{int64(10), "x"}, "string"},
		{[]any{int64(10), true}, "json"},
		{[]any{"a", "b"}, "string"},
		{[]any{nil}, ""},
	} {
		set := map[string]bool{}
		var values []types.Record
		for _, value := range tc.values {
			if kind := sampleType(value); kind != "" {
				set[kind] = true
				values = append(values, types.Record{"v": value})
			}
		}

		if got := resolveSampleType(set, values); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.values, got, tc.want)
		}
	}
}
