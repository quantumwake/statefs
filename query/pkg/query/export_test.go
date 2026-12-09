package query

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// postExport posts an export to a real server (so a cut connection is a
// cut connection) and answers the response with its body read.
func postExport(t *testing.T, srv *httptest.Server, token string, body map[string]any) (*http.Response, []byte, error) {
	t.Helper()
	encoded, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", srv.URL+"/api/v1/query/export", bytes.NewReader(encoded))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()
	data, readErr := io.ReadAll(resp.Body)
	return resp, data, readErr
}

// parquetRows answers how many rows a Parquet file holds, read by DuckDB.
func parquetRows(t *testing.T, data []byte) int64 {
	t.Helper()
	file := filepath.Join(t.TempDir(), "x.parquet")
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	var n int64
	if err := db.QueryRow("SELECT count(*) FROM read_parquet('" + escapeLit(file) + "')").Scan(&n); err != nil {
		t.Fatalf("the export is not a readable Parquet file: %v", err)
	}

	return n
}

// TestExport_WholeNamespace: an export answers every row (no row cap, a
// LIMIT over the query cap admitted) as one Parquet file, ends with the
// complete trailer, and leaves no result directory.
func TestExport_WholeNamespace(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 4, 30), perBlock: 30}
	svc, tok := coldService(t, blocks)
	svc.MaxRows = 10
	svc.diskHeadroom = func() (uint64, error) { return 1 << 40, nil }
	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()

	for _, text := range []string{"SELECT * FROM rows ORDER BY i", "SELECT i, event FROM rows LIMIT 5000000"} {
		resp, data, err := postExport(t, srv, tok, map[string]any{"namespace": "ns-1", "sql": text})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%q: HTTP %d %v %s", text, resp.StatusCode, err, data)
		}

		if resp.Header.Get("Content-Type") != "application/vnd.apache.parquet" || !strings.Contains(resp.Header.Get("Content-Disposition"), `filename="ns-1.parquet"`) {
			t.Fatalf("%q: headers %v", text, resp.Header)
		}

		if !bytes.HasSuffix(data, []byte(parquetMagic)) || resp.Trailer.Get("Statefs-Export-Status") != "complete" {
			t.Fatalf("%q: not a complete export (trailer %v)", text, resp.Trailer)
		}

		if n := parquetRows(t, data); n != total || resp.Trailer.Get("Statefs-Export-Rows") != "120" {
			t.Fatalf("%q: %d rows in the file, trailer %q; want %d", text, n, resp.Trailer.Get("Statefs-Export-Rows"), total)
		}
	}

	if left, _ := filepath.Glob(filepath.Join(svc.Access.Root, resultDirPrefix+"*")); len(left) != 0 {
		t.Fatalf("result directories left behind: %v", left)
	}
}

// TestExport_Refusals: what an export refuses, and with which status —
// all before any block is fetched.
func TestExport_Refusals(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 2, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)
	headroom := uint64(1 << 40)
	svc.diskHeadroom = func() (uint64, error) { return headroom, nil }
	for _, c := range []struct {
		body map[string]any
		code int
		says string
	}{
		{map[string]any{"namespace": "ns-1", "sql": "DESCRIBE rows"}, http.StatusBadRequest, "DESCRIBE"},
		{map[string]any{"namespace": "ns-1", "sql": "SUMMARIZE rows"}, http.StatusBadRequest, "DESCRIBE"},
		{map[string]any{"namespace": "ns-1", "sql": "SELECT * FROM rows", "format": "csv"}, http.StatusBadRequest, "parquet"},
		{map[string]any{"namespace": "ns-1", "sql": "COPY rows TO 'x.csv'"}, http.StatusBadRequest, "read-only"},
	} {
		rec := doRequest(t, svc, tok, "/api/v1/query/export", c.body, nil)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.says) {
			t.Fatalf("%v: HTTP %d %s", c.body, rec.Code, rec.Body.String())
		}
	}

	headroom = exportMinHeadroom - 1
	rec := doRequest(t, svc, tok, "/api/v1/query/export", map[string]any{"namespace": "ns-1", "sql": "SELECT * FROM rows"}, nil)
	if rec.Code != http.StatusInsufficientStorage || !strings.Contains(rec.Body.String(), "free disk space") {
		t.Fatalf("low disk: HTTP %d %s", rec.Code, rec.Body.String())
	}

	headroom = 1 << 40
	svc.MaxConcurrent = 1
	release, ok := svc.acquire(context.Background())
	if !ok {
		t.Fatal("could not take the one slot")
	}

	rec = doRequest(t, svc, tok, "/api/v1/query/export", map[string]any{"namespace": "ns-1", "sql": "SELECT * FROM rows"}, nil)
	release()
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("busy: HTTP %d %s", rec.Code, rec.Body.String())
	}

	if blocks.total() != 0 {
		t.Fatalf("refused exports fetched %d blocks", blocks.total())
	}
}

// TestExport_OverTheCap: an export that passes its size cap after its
// first row group was sent is cut: the client gets an error, never a
// file that looks complete. The disk-bound cap behaves the same way.
func TestExport_OverTheCap(t *testing.T) {
	blocks := &coldBlocks{files: writeBlocks(t, 2, 5), perBlock: 5}
	svc, tok := coldService(t, blocks)
	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()

	// 120³ rows of 3.2 KB of random text (zstd cannot shrink it much): GBs
	// if nothing stopped it.
	wide := "SELECT a.i, b.i AS j, c.i AS k, array_to_string(list_transform(range(100), x -> md5((random() + x)::VARCHAR)), '') AS pad FROM rows a, rows b, rows c"
	for name, setup := range map[string]func(){
		"MaxExportBytes": func() {
			svc.MaxExportBytes = 32 << 20
			svc.diskHeadroom = func() (uint64, error) { return 1 << 40, nil }
		},
		"headroom": func() {
			svc.MaxExportBytes = 0
			svc.diskHeadroom = func() (uint64, error) { return exportMinHeadroom, nil }
		},
	} {
		setup()
		began := time.Now()
		resp, data, err := postExport(t, srv, tok, map[string]any{"namespace": "ns-1", "sql": wide})
		t.Logf("%s: HTTP %d, %d bytes, read error %v, after %s", name, resp.StatusCode, len(data), err, time.Since(began).Round(time.Millisecond))
		complete := err == nil && resp.StatusCode == http.StatusOK && resp.Trailer.Get("Statefs-Export-Status") == "complete"
		if complete {
			t.Fatalf("%s: an export over its cap came back complete (%d bytes)", name, len(data))
		}

		if resp.StatusCode == http.StatusOK && err == nil {
			t.Fatalf("%s: a cut export read to its end without an error", name)
		}

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusRequestEntityTooLarge && resp.StatusCode != http.StatusInsufficientStorage {
			t.Fatalf("%s: HTTP %d %s", name, resp.StatusCode, data)
		}
	}

	if left, _ := filepath.Glob(filepath.Join(svc.Access.Root, resultDirPrefix+"*")); len(left) != 0 {
		t.Fatalf("result directories left behind: %v", left)
	}
}
