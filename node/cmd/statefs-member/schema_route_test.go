package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/types"
)

// getSchema asks the schema route for ns with token (empty: no header).
func getSchema(t *testing.T, server *httptest.Server, ns, token string) (int, schemaAnswer) {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, server.URL+"/admin/schema/"+ns, nil)
	if err != nil {
		t.Fatal(err)
	}

	if token != "" {
		req.Header.Set(clustercred.Header, token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()
	var out schemaAnswer
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

type schemaAnswer struct {
	Source  string         `json:"source"`
	Columns []schemaColumn `json:"columns"`
}

// TestSchemaRoute: the cluster credential is required; a namespace with
// no rows answers no columns; rows still in the tail answer the sampled
// fields, sorted, typed by their first non-null value.
func TestSchemaRoute(t *testing.T) {
	eng := newIndexRouteEngine(t)
	mux := http.NewServeMux()
	registerSchemaRoute(mux, eng, declarationsAdminToken)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	if status, _ := getSchema(t, server, "schema-ns", ""); status != http.StatusUnauthorized {
		t.Fatalf("no credential: %d, want 401", status)
	}

	status, empty := getSchema(t, server, "schema-ns", declarationsAdminToken)
	if status != http.StatusOK || empty.Source != "none" || len(empty.Columns) != 0 {
		t.Fatalf("empty namespace: %d %+v", status, empty)
	}

	records := []types.Record{{"user": "alice", "note": nil}, {"user": "bob", "note": "hi", "ok": true}}
	if _, err := eng.Append(context.Background(), "schema-ns", records); err != nil {
		t.Fatal(err)
	}

	status, sampled := getSchema(t, server, "schema-ns", declarationsAdminToken)
	if status != http.StatusOK || sampled.Source != "sample" {
		t.Fatalf("tail-only namespace: %d %+v", status, sampled)
	}

	want := []schemaColumn{{"note", "string"}, {"ok", "bool"}, {"user", "string"}}
	if len(sampled.Columns) != len(want) {
		t.Fatalf("sampled columns %+v, want %+v", sampled.Columns, want)
	}

	for i := range want {
		if sampled.Columns[i] != want[i] {
			t.Fatalf("sampled columns %+v, want %+v", sampled.Columns, want)
		}
	}
}
