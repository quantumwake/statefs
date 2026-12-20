package verbs

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/parquet"
)

// memberStub answers GET /api/v1/state/{ns} over rows, the way a member
// does (the JSON the client reads with UseNumber).
func memberStub(t *testing.T, rows []map[string]any) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		limit, _ := strconv.ParseInt(r.URL.Query().Get("limit"), 10, 64)
		end := min(offset+limit, int64(len(rows)))
		page := []map[string]any{}
		if offset < end {
			page = rows[offset:end]
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"records": page, "total_rows": len(rows), "has_more": end < int64(len(rows)), "next_offset": end,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// R-D2: a Parquet export types each column from EVERY page, by the seal's
// rule, so a later page's kind neither fails the export nor changes a
// value. One row per page, so every case crosses a page.
func TestExportParquetTypesColumnsFromEveryPage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []any
		want   []any
	}{
		{"null, then a number", []any{nil, json.Number("7")}, []any{nil, int64(7)}},
		{"a whole price, then 10.5", []any{json.Number("10"), json.Number("10.5")}, []any{10.0, 10.5}},
		{"a string, then a number", []any{"x", json.Number("7")}, []any{"x", "7"}},
		{"a number, then a string", []any{json.Number("7"), "x"}, []any{"7", "x"}},
		{"a number, then a bool", []any{json.Number("7"), true}, []any{int64(7), true}},
		{"a fraction, then a wide integer", []any{json.Number("0.5"), json.Number("1152921504606846977")}, []any{0.5, float64(1152921504606846977)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := make([]map[string]any, len(tc.values))
			for i, value := range tc.values {
				rows[i] = map[string]any{"k": i}
				if value != nil {
					rows[i]["a"] = value
				}
			}

			srv := memberStub(t, rows)
			var out bytes.Buffer
			err := runExport(context.Background(), client.New(srv.URL, "", nil), srv.URL, "ns", client.ScanOptions{Page: 1}, "parquet", &out, false)
			if err != nil {
				t.Fatalf("export: %v", err)
			}

			got, err := parquet.NewReader().ReadBlock(out.Bytes(), 0, 10)
			if err != nil || len(got) != len(tc.want) {
				t.Fatalf("read back %v (%v)", got, err)
			}

			for i, want := range tc.want {
				if got[i]["a"] != want {
					t.Errorf("row %d: a = %v (%T), want %v (%T)", i, got[i]["a"], got[i]["a"], want, want)
				}
			}
		})
	}
}

// T-N7 (mutation 12): the writing read is pinned to the end the typing
// read reached, so a row appended between the two reads is not exported
// (its kind was never typed).
func TestExportParquetPinsTheSecondReadToTheFirst(t *testing.T) {
	rows := []map[string]any{{"a": json.Number("1")}, {"a": json.Number("2")}}
	scans := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		limit, _ := strconv.ParseInt(r.URL.Query().Get("limit"), 10, 64)
		if limit == 0 { // the head request of a scan
			scans++
			if scans == 2 {
				rows = append(rows, map[string]any{"a": "x"}) // a row of another kind arrives
			}
		}

		end := min(offset+limit, int64(len(rows)))
		page := []map[string]any{}
		if offset < end {
			page = rows[offset:end]
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"records": page, "total_rows": len(rows), "has_more": end < int64(len(rows)), "next_offset": end})
	}))
	defer srv.Close()

	var out bytes.Buffer
	if err := runExport(context.Background(), client.New(srv.URL, "", nil), srv.URL, "ns", client.ScanOptions{Page: 1}, "parquet", &out, false); err != nil {
		t.Fatalf("export: %v", err)
	}

	got, err := parquet.NewReader().ReadBlock(out.Bytes(), 0, 10)
	if err != nil || len(got) != 2 || got[0]["a"] != int64(1) || got[1]["a"] != int64(2) {
		t.Fatalf("exported %v (%v), want the 2 rows the typing read saw", got, err)
	}
}

// T-N7 V16: the export names a column it rounds and a column of mixed
// kinds.
func TestExportParquetNamesRoundedAndMixedColumns(t *testing.T) {
	srv := memberStub(t, []map[string]any{
		{"r": json.Number("0.5"), "m": "x"},
		{"r": json.Number("1152921504606846977"), "m": json.Number("7")},
	})

	var warnings bytes.Buffer
	exportWarnings = &warnings
	defer func() { exportWarnings = os.Stderr }()

	var out bytes.Buffer
	if err := runExport(context.Background(), client.New(srv.URL, "", nil), srv.URL, "ns", client.ScanOptions{Page: 1}, "parquet", &out, false); err != nil {
		t.Fatal(err)
	}

	text := warnings.String()
	if !strings.Contains(text, `column "r" holds fractions`) || !strings.Contains(text, `column "m" holds values of different kinds`) {
		t.Fatalf("warnings = %q, want r rounded and m mixed", text)
	}
}
