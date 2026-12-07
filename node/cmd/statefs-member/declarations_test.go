package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
)

// declarationsAdminToken is the cluster token every test server in this
// file is configured with, so a request that omits it exercises the same
// refusal path as an unauthenticated durability or cordon push.
const declarationsAdminToken = "test-cluster-token"

// newDeclarationsServer serves only POST /admin/indexes/{ns} against eng,
// gated by declarationsAdminToken — the smallest rig this route needs
// (see newIndexRouteServer, above, for why a full replicated node is not
// it).
func newDeclarationsServer(t *testing.T, eng *engine.Engine) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	registerDeclarationRoutes(mux, eng, logger, declarationsAdminToken)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// postDeclaration POSTs body to url with token as the cluster credential
// (empty = omit the header entirely, exercising the unauthenticated
// path), decoding a JSON response when out is non-nil.
func postDeclaration(t *testing.T, url, token, body string, out any) int {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(clustercred.Header, token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}

	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}

	return resp.StatusCode
}

func TestDeclarationsHandlerDeclareAndLookup(t *testing.T) {
	eng := newIndexRouteEngine(t)
	server := newDeclarationsServer(t, eng)
	ctx := context.Background()

	var out map[string]any
	body := `{"indexes":[{"name":"by_name","type":"hash","column":"name"}]}`
	if status := postDeclaration(t, server.URL+"/admin/indexes/ns1", declarationsAdminToken, body, &out); status != http.StatusOK {
		t.Fatalf("declare: status %d, body %v", status, out)
	}

	if out["namespace"] != "ns1" || out["indexes"] != float64(1) {
		t.Fatalf("declare response: %v", out)
	}

	appendRecords(t, eng, "ns1", types.Record{"name": "alice"}, types.Record{"name": "bob"}, types.Record{"name": "alice"})

	defs, err := eng.IndexDefinitions("ns1")
	if err != nil {
		t.Fatalf("index definitions: %v", err)
	}

	if len(defs) != 1 || defs[0].Name != "by_name" {
		t.Fatalf("definitions after declare: %+v", defs)
	}

	found, release, err := eng.IndexOf(ctx, "ns1", "by_name")
	if err != nil {
		t.Fatalf("index of: %v", err)
	}

	defer release()
	positions, err := found.(index.PointIndex).Lookup(ctx, "alice")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}

	if !int64sEqual(positions, []int64{0, 2}) {
		t.Fatalf("alice positions: %v", positions)
	}
}

func TestDeclarationsHandlerEmptyListDrops(t *testing.T) {
	eng := newIndexRouteEngine(t)
	server := newDeclarationsServer(t, eng)

	declareBody := `{"indexes":[{"name":"by_name","type":"hash","column":"name"}]}`
	if status := postDeclaration(t, server.URL+"/admin/indexes/ns2", declarationsAdminToken, declareBody, nil); status != http.StatusOK {
		t.Fatalf("declare: status %d", status)
	}

	indexDir := filepath.Join(eng.Config().LocalPath, "ns2", "index")
	if _, err := os.Stat(indexDir); err != nil {
		t.Fatalf("index directory missing after declare: %v", err)
	}

	var out map[string]any
	if status := postDeclaration(t, server.URL+"/admin/indexes/ns2", declarationsAdminToken, `{"indexes":[]}`, &out); status != http.StatusOK {
		t.Fatalf("drop: status %d, body %v", status, out)
	}

	if out["indexes"] != float64(0) {
		t.Fatalf("drop response: %v", out)
	}

	defs, err := eng.IndexDefinitions("ns2")
	if err != nil {
		t.Fatalf("index definitions: %v", err)
	}

	if defs != nil {
		t.Fatalf("definitions after drop: %+v, want nil", defs)
	}

	if _, err := os.Stat(indexDir); !os.IsNotExist(err) {
		t.Fatalf("index directory after drop: %v, want not-exist", err)
	}
}

func TestDeclarationsHandlerMalformedBodyRefused(t *testing.T) {
	eng := newIndexRouteEngine(t)
	server := newDeclarationsServer(t, eng)

	var out map[string]string
	status := postDeclaration(t, server.URL+"/admin/indexes/ns3", declarationsAdminToken, `{"indexes": not-json`, &out)
	if status != http.StatusBadRequest {
		t.Fatalf("malformed body: status %d, body %v", status, out)
	}

	if out["error"] == "" {
		t.Fatalf("malformed body: no error message: %v", out)
	}
}

func TestDeclarationsHandlerInvalidDeclarationKeepsPrevious(t *testing.T) {
	eng := newIndexRouteEngine(t)
	server := newDeclarationsServer(t, eng)

	declareBody := `{"indexes":[{"name":"by_name","type":"hash","column":"name"}]}`
	if status := postDeclaration(t, server.URL+"/admin/indexes/ns4", declarationsAdminToken, declareBody, nil); status != http.StatusOK {
		t.Fatalf("declare: status %d", status)
	}

	cases := map[string]string{
		"unsupported type":          `{"indexes":[{"name":"by_id","type":"bitmap","column":"id"}]}`,
		"vector without dimensions": `{"indexes":[{"name":"by_vec","type":"vector","column":"vec","metric":"cosine","model":"m1"}]}`,
	}

	for name, body := range cases {
		var out map[string]string
		status := postDeclaration(t, server.URL+"/admin/indexes/ns4", declarationsAdminToken, body, &out)
		if status != http.StatusBadRequest {
			t.Fatalf("%s: status %d, body %v", name, status, out)
		}

		if out["error"] == "" {
			t.Fatalf("%s: no error message: %v", name, out)
		}

		defs, err := eng.IndexDefinitions("ns4")
		if err != nil {
			t.Fatalf("%s: index definitions: %v", name, err)
		}

		if len(defs) != 1 || defs[0].Name != "by_name" || defs[0].Type != "hash" {
			t.Fatalf("%s: previous declaration did not survive: %+v", name, defs)
		}
	}
}

func TestDeclarationsHandlerRequiresAdminToken(t *testing.T) {
	eng := newIndexRouteEngine(t)
	server := newDeclarationsServer(t, eng)

	var out map[string]string
	body := `{"indexes":[{"name":"by_name","type":"hash","column":"name"}]}`
	status := postDeclaration(t, server.URL+"/admin/indexes/ns5", "", body, &out)
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated declare: status %d, body %v", status, out)
	}

	if out["error"] != "invalid cluster token" {
		t.Fatalf("unauthenticated declare: error %q", out["error"])
	}

	if defs, err := eng.IndexDefinitions("ns5"); err != nil || defs != nil {
		t.Fatalf("declaration applied despite refusal: %+v (%v)", defs, err)
	}
}

// appendRecords appends records to namespace one at a time, matching how
// pkg/engine's own index tests exercise Append (see appendRows in
// pkg/engine/index_test.go).
func appendRecords(t *testing.T, eng *engine.Engine, namespace string, records ...types.Record) {
	t.Helper()

	for _, record := range records {
		if _, err := eng.Append(context.Background(), namespace, []types.Record{record}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
}
