package verbs

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/contexts"
)

// fakeIndexDirectory answers the index routes for namespace ns: the add,
// then a detail that reports building for the first two polls and ready
// after that.
func fakeIndexDirectory(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cluster/namespaces/ns/indexes":
			var def client.IndexDefinition
			_ = json.NewDecoder(r.Body).Decode(&def)
			if def.Name != "by_user" || def.Column != "user" || def.Type != "hash" {
				http.Error(w, "unexpected definition", http.StatusBadRequest)
				return
			}

			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/cluster/namespaces/ns/indexes":
			mu.Lock()
			polls++
			state, built := "building", int64(499999)
			if polls > 2 {
				state, built = "ready", 999999
			}
			mu.Unlock()
			head := int64(1000000)
			_ = json.NewEncoder(w).Encode(client.IndexDetail{Namespace: "ns", Head: &head, Indexes: []client.IndexDetailRow{{
				IndexDefinition: client.IndexDefinition{Name: "by_user", Type: "hash", Column: "user"},
				Members: []client.IndexMemberState{
					{InstanceID: "m-0", Role: "PRIMARY", Status: "ACTIVE", State: state, BuiltThrough: &built},
					{InstanceID: "m-1", Role: "REPLICA", Status: "DEAD", State: "unreported", Reason: "namespace_not_in_heartbeat"},
				},
			}}})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/cluster/namespaces/ns/indexes/by_user",
			r.Method == http.MethodPost && r.URL.Path == "/api/v1/cluster/namespaces/ns/indexes/by_user/rebuild":
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// runIndex runs `statefs index <args>` against the fake directory and
// answers what it printed.
func runIndex(t *testing.T, directory string, args ...string) (string, error) {
	t.Helper()
	t.Setenv(contexts.EnvHome, t.TempDir())
	Conn.Directory = directory
	t.Cleanup(func() { Conn.Directory = "" })

	root := &cobra.Command{Use: "statefs", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(NewIndexCmd())
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs(append([]string{"index"}, args...))
	err := root.Execute()
	return out.String(), err
}

// add --wait declares the index and prints progress until every live
// member is ready; a dead member does not hold the wait.
func TestIndexAddWaitsForTheBuild(t *testing.T) {
	srv, calls := fakeIndexDirectory(t)
	out, err := runIndex(t, srv.URL, "add", "by_user", "-n", "ns", "--column", "user", "--wait")
	if err != nil {
		t.Fatalf("index add --wait: %v\n%s", err, out)
	}

	for _, want := range []string{"index by_user (hash on user) declared on ns", "building", "50%  500,000 / 1,000,000 rows", "ready", "100%  1,000,000 / 1,000,000 rows"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}

	if (*calls)[0] != "POST /api/v1/cluster/namespaces/ns/indexes" {
		t.Fatalf("first call %q, want the add", (*calls)[0])
	}
}

// list prints one row per (index, member); drop and rebuild reach their
// routes; a missing -n is refused before any call.
func TestIndexListDropRebuild(t *testing.T) {
	srv, calls := fakeIndexDirectory(t)
	out, err := runIndex(t, srv.URL, "list", "-n", "ns")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"ns: 1 index(es), head 1,000,000 rows", "INDEX", "by_user", "m-0", "500,000", "unreported (namespace not in heartbeat)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list output lacks %q:\n%s", want, out)
		}
	}

	if _, err := runIndex(t, srv.URL, "drop", "by_user", "-n", "ns"); err != nil {
		t.Fatal(err)
	}

	if _, err := runIndex(t, srv.URL, "rebuild", "by_user", "-n", "ns"); err != nil {
		t.Fatal(err)
	}

	got := strings.Join(*calls, "\n")
	for _, want := range []string{"DELETE /api/v1/cluster/namespaces/ns/indexes/by_user", "POST /api/v1/cluster/namespaces/ns/indexes/by_user/rebuild"} {
		if !strings.Contains(got, want) {
			t.Fatalf("calls lack %q:\n%s", want, got)
		}
	}

	if _, err := runIndex(t, srv.URL, "list"); err == nil || !strings.Contains(err.Error(), "--namespace") {
		t.Fatalf("list without -n: %v", err)
	}
}

func TestGroupDigits(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -4500: "-4,500"} {
		if got := groupDigits(n); got != want {
			t.Errorf("groupDigits(%d) = %q, want %q", n, got, want)
		}
	}
}
