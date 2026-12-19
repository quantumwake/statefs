package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// SR-39 (security review 2026-09-25): a tenant member could create
// "victim-ns#x", own it, and on delete or cordon have the directory send
// `DELETE <member>/admin/namespace/victim-ns` with the cluster token —
// another tenant's namespace, gone. The create now refuses every name
// that is not letters, digits and . _ - : @, on the operator path, the
// application path and resolve's first-writer pin; and no member sees a
// request for a name it was not asked about.
func TestNamespaceNameWall_RefusesNamesThatRewriteTheMemberURL(t *testing.T) {
	ts, fid, _, srv := identityHarnessWithConsole(t, "")
	srv.ChosenIDs = api.ChosenIDsMinted // the binary's default, pinned here
	instances := &fakeInstances{byGroup: map[string][]cluster.Instance{}, terms: map[string][]cluster.TermRecord{}}

	var mu sync.Mutex
	var seen []string
	member := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
	}))
	t.Cleanup(member.Close)
	instances.byGroup["g"] = []cluster.Instance{{ID: "m1", NodeID: "g", Status: cluster.InstanceActive, ControlURL: member.URL}}
	srv.WithInstances(instances)

	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"evilco","admin":{"username":"mallory","password":"pw"}}`)
	mallory, _ := exchange(t, ts, `{"username":"mallory","password":"pw"}`, http.StatusOK)

	for _, bad := range []string{"victim-ns#x", "victim-ns?x", "victim-ns/x", "victim-ns%23x", "*", "a[b", "with space", "..", "tenant.ns", "alice-1"} {
		resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", mallory, `{"namespace":`+quote(bad)+`}`)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("create %q: %d %s, want 400", bad, resp.StatusCode, b)
		}

		// The name never became a pin, so its delete and cordon find nothing
		// to fan out — and the member sees no request either way.
		resp = call(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/"+pathEscape(bad), mallory, ``)
		resp.Body.Close()
		resp = call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/"+pathEscape(bad)+"/cordon", mallory, ``)
		resp.Body.Close()
		// Resolve is the operator's first-writer pin; it refuses the same
		// names (".." never reaches the handler: the router answers 404).
		resp = opCall(t, ts, http.MethodPost, "/api/v1/cluster/resolve/"+pathEscape(bad), ``)
		b, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		// The operator keeps naming rights, so a merely chosen name resolves.
		chosen := bad == "tenant.ns" || bad == "alice-1"
		if !chosen && resp.StatusCode != http.StatusBadRequest && !(bad == ".." && resp.StatusCode == http.StatusNotFound) {
			t.Errorf("resolve %q: %d %s, want 400", bad, resp.StatusCode, b)
		}
	}

	// A namespace pinned BEFORE the wall (evilco's own, named with a "#")
	// keeps working: its idempotent create answers 200 with the record,
	// and the operator's resolve still routes it. Only births are held to
	// the allowlist; the escape keeps the member URL whole for this name.
	// The store keeps owner and scope on the same pin row; the fakes keep
	// them apart, so the test plants both. The create of an existing name
	// answers what the record route answers, and that reads the scope.
	fid.owners["legacy#ns"] = [2]string{fid.tenants["evilco"].ID, ""}
	fid.scopes.scopes["legacy#ns"] = map[string]any{"tenant": "evilco"}
	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", mallory, `{"namespace":"legacy#ns"}`)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("legacy name, idempotent create: %d %s, want 200", resp.StatusCode, b)
	}
	resp = opCall(t, ts, http.MethodPost, "/api/v1/cluster/resolve/legacy%23ns", ``)
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("legacy name, resolve: %d %s, want 200", resp.StatusCode, b)
	}

	resp = call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", mallory, `{"namespace":"kQ7pX2mN9vB4cR8tW1yZ3a"}`)
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a good name: %d %s", resp.StatusCode, b)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, s := range seen {
		if !strings.Contains(s, "kQ7pX2mN9vB4cR8tW1yZ3a") && !strings.Contains(s, "legacy%23ns") {
			t.Errorf("member saw a request for a refused name: %s", s)
		}
	}
}

func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func pathEscape(s string) string {
	return strings.NewReplacer("#", "%23", "?", "%3F", "/", "%2F", "%", "%25", " ", "%20", "[", "%5B").Replace(s)
}
