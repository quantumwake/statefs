package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var testParquet = []byte("PAR1" + strings.Repeat("x", 5000) + "PAR1")

// queryStub is a directory and a query service in one server.
func queryStub(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var self string
	mux.HandleFunc("GET /api/v1/query/endpoint", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"tenant": "acme", "url": self + "/"})
	})
	mux.HandleFunc("POST /api/v1/query", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		if strings.Contains(body["sql"].(string), "huge") {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "the result is larger than 16777216 bytes"})
			return
		}

		if body["format"] == "ndjson" {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte("{\"i\":0,\"big\":9007199254740993}\n{\"i\":1,\"big\":2}\n"))
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"columns": []string{"n"}, "rows": [][]any{{9007199254740993}}, "scanned": 3, "elapsed": "1ms"})
	})
	mux.HandleFunc("POST /api/v1/query/export", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		sql := body["sql"].(string)
		w.Header().Set("Trailer", "Statefs-Export-Status, Statefs-Export-Rows")
		w.WriteHeader(http.StatusOK)
		switch {
		case strings.Contains(sql, "cut"):
			_, _ = w.Write(testParquet[:100])
			http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		case strings.Contains(sql, "nofooter"):
			_, _ = w.Write(testParquet[:len(testParquet)-4])
		default:
			_, _ = w.Write(testParquet)
			w.Header().Set("Statefs-Export-Status", "complete")
			w.Header().Set("Statefs-Export-Rows", "120")
		}
	})

	srv := httptest.NewServer(mux)
	self = srv.URL
	return srv
}

func queryClient(srv *httptest.Server) *Client {
	c := New(srv.URL, "", nil)
	c.Bearer = "tok"
	return c
}

func TestQuery_JSONAndNDJSON(t *testing.T) {
	srv := queryStub(t)
	defer srv.Close()
	c := queryClient(srv)
	ctx := context.Background()

	res, err := c.Query(ctx, QueryRequest{Namespace: "ns-1", SQL: "SELECT count(*) AS n FROM rows"})
	if err != nil || res.Rows[0][0].(json.Number).String() != "9007199254740993" {
		t.Fatalf("Query: %v %v", res, err)
	}

	var rows []map[string]any
	err = c.QueryRows(ctx, QueryRequest{Namespace: "ns-1", SQL: "SELECT * FROM rows"}, func(row map[string]any) error {
		rows = append(rows, row)
		return nil
	})
	if err != nil || len(rows) != 2 || rows[0]["big"].(json.Number).String() != "9007199254740993" {
		t.Fatalf("QueryRows: %v %v", rows, err)
	}

	_, err = c.Query(ctx, QueryRequest{Namespace: "ns-1", SQL: "SELECT huge FROM rows"})
	var refusal *QueryError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusRequestEntityTooLarge || !strings.Contains(refusal.Reason, "larger than") {
		t.Fatalf("refusal: %v", err)
	}
}

func TestExport_CompleteAndCut(t *testing.T) {
	srv := queryStub(t)
	defer srv.Close()
	c := queryClient(srv)
	ctx := context.Background()

	var out bytes.Buffer
	var seen int64
	res, err := c.Export(ctx, QueryRequest{Namespace: "ns-1", SQL: "SELECT * FROM rows"}, &out, func(n int64) { seen = n })
	if err != nil || res.Bytes != int64(len(testParquet)) || res.Rows != 120 || !bytes.Equal(out.Bytes(), testParquet) || seen != res.Bytes {
		t.Fatalf("Export: %+v %v (progress %d)", res, err, seen)
	}

	for _, sql := range []string{"SELECT cut FROM rows", "SELECT nofooter FROM rows"} {
		out.Reset()
		if _, err := c.Export(ctx, QueryRequest{Namespace: "ns-1", SQL: sql}, &out, nil); !errors.Is(err, ErrExportCut) {
			t.Fatalf("%q: err = %v, want ErrExportCut", sql, err)
		}
	}
}
