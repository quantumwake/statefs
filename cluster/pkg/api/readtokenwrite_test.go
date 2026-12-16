package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The read token (CLUSTER_READ_TOKEN) is for dashboards: it opens no route
// that changes a namespace, when it is not the same as the cluster token.
func TestReadTokenOpensNoWriteRoute(t *testing.T) {
	ts, _, _, srv := identityHarnessWithConsole(t, "")
	srv.Read = clustercredStatic("read-tok")
	made := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"chat","scope":{"team":"x"}}`)
	made.Body.Close()
	if made.StatusCode >= 300 {
		t.Fatalf("setup: %d", made.StatusCode)
	}

	base := "/api/v1/cluster/namespaces/chat"
	for _, c := range [][3]string{
		{"POST", "/api/v1/cluster/namespaces", `{"namespace":"other","scope":{"team":"x"}}`},
		{"PUT", base + "/allowed-kinds", `{"everyone":["post.decision"],"by_grant":[]}`},
		{"DELETE", base + "/allowed-kinds", ""},
		{"PATCH", base, `{"display_name":"renamed"}`},
		{"POST", base + "/cordon", ""},
		{"POST", base + "/uncordon", ""},
		{"PATCH", base + "/indexes", `{"indexes":[]}`},
		{"POST", base + "/indexes", `{"name":"i","column":"kind","type":"hash"}`},
		{"DELETE", base + "/indexes/i", ""},
		{"POST", base + "/indexes/i/rebuild", ""},
		{"POST", base + "/durability", `{"durability":"ack"}`},
		{"DELETE", base, ""},
		{"POST", base + "/restore", ""},
		{"POST", base + "/purge", `{"confirm":"chat"}`},
	} {
		status, body := readTokenCall(t, ts, c[0], c[1], c[2])
		if status != http.StatusUnauthorized {
			t.Errorf("%s %s with the read token: %d %s", c[0], c[1], status, body)
		}
	}
	if status, _ := readTokenCall(t, ts, "GET", "/api/v1/cluster/namespaces", ""); status != http.StatusOK {
		t.Errorf("the read token must still read: %d", status)
	}
}

func readTokenCall(t *testing.T, ts *httptest.Server, method, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("X-Cluster-Token", "read-tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}
