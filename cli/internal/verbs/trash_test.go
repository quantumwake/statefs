package verbs

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/pkg/contexts"
)

// fakeTrashDirectory is a directory that answers the three trash routes.
// It records every request it saw ("METHOD path?query"). refuse, when
// set, is the 403 body every DELETE and restore gets (a non-owner).
type fakeTrashDirectory struct {
	mu      sync.Mutex
	seen    []string
	refuse  string
	noTrash bool // answer DELETE as an immediate teardown
	purge   time.Time
}

func (f *fakeTrashDirectory) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

func (f *fakeTrashDirectory) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, r.Method+" "+r.URL.RequestURI())
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if f.refuse != "" && r.Method != http.MethodGet {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": f.refuse})
			return
		}

		switch {
		case r.Method == http.MethodDelete && f.noTrash:
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": "orders", "members": map[string]string{"m-1": "deleted"}, "complete": true})
		case r.Method == http.MethodDelete:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"namespace": "orders", "deleted_at": f.purge.Add(-30 * 24 * time.Hour), "purge_after": f.purge,
				"days_left": 30, "members": map[string]string{"m-2": "cordoned", "m-1": "cordoned"},
			})
		case r.Method == http.MethodGet && r.URL.Query().Get("deleted") == "true":
			_ = json.NewEncoder(w).Encode(map[string]any{"count": 1, "retention_days": 30, "namespaces": []map[string]any{{
				"namespace": "orders", "display_name": "Orders", "deleted_at": f.purge.Add(-30 * 24 * time.Hour),
				"purge_after": f.purge, "days_left": 30,
			}}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/restore"):
			_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "orders", "restored": true, "cordoned": true, "members": map[string]string{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// trashRoot is the tenant tool's shape: the three verbs under a root
// named statefs, dialling dir. Conn is restored after the test.
func trashRoot(t *testing.T, dir string, args ...string) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	saved := Conn
	t.Cleanup(func() { Conn = saved })
	Conn.Directory, Conn.Ingress, Conn.BasicAuth, Conn.Tenant = dir, "", nil, ""

	root := &cobra.Command{Use: "statefs", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(NewDeleteCmd(), NewRestoreCmd(), NewTrashCmd())
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	return root, &out, &errOut
}

// A delete with no --yes asks for the name; a wrong name or no answer
// sends nothing.
func TestDeleteRefusesWithoutTheTypedName(t *testing.T) {
	for _, typed := range []string{"order\n", "", "ORDERS\n"} {
		f := &fakeTrashDirectory{purge: time.Now().Add(30 * 24 * time.Hour)}
		root, _, errOut := trashRoot(t, f.serve(t).URL, "delete", "-n", "orders")
		root.SetIn(strings.NewReader(typed))
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), "aborted") {
			t.Fatalf("typed %q: err %v, want aborted", typed, err)
		}

		if !strings.Contains(errOut.String(), "Type the namespace to confirm") {
			t.Fatalf("typed %q: no prompt on stderr: %q", typed, errOut.String())
		}

		if got := f.requests(); len(got) != 0 {
			t.Fatalf("typed %q: the directory saw %v, want nothing", typed, got)
		}
	}
}

// The typed name confirms; the answer names the purge date and the
// restore command.
func TestDeleteWithTheTypedNameMovesToTheTrash(t *testing.T) {
	purge := time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)
	f := &fakeTrashDirectory{purge: purge}
	root, out, _ := trashRoot(t, f.serve(t).URL, "delete", "-n", "orders")
	root.SetIn(strings.NewReader("orders\n"))
	if err := root.Execute(); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if got := f.requests(); len(got) != 1 || got[0] != "DELETE /api/v1/cluster/namespaces/orders" {
		t.Fatalf("requests: %v", got)
	}

	want := "m-1: cordoned\nm-2: cordoned\norders moved to the trash; restore it with `statefs restore -n orders` until 2027-01-04T12:00:00Z (30 days left)\n"
	if out.String() != want {
		t.Fatalf("output:\n%s\nwant:\n%s", out.String(), want)
	}
}

// --yes skips the question (scripts).
func TestDeleteYesSkipsThePrompt(t *testing.T) {
	f := &fakeTrashDirectory{purge: time.Now().Add(24 * time.Hour)}
	root, _, errOut := trashRoot(t, f.serve(t).URL, "delete", "-n", "orders", "--yes")
	root.SetIn(strings.NewReader(""))
	if err := root.Execute(); err != nil {
		t.Fatalf("delete --yes: %v", err)
	}

	if errOut.Len() != 0 {
		t.Fatalf("--yes still prompted: %q", errOut.String())
	}

	if got := f.requests(); len(got) != 1 {
		t.Fatalf("requests: %v", got)
	}
}

// A directory with no trash removes the namespace at once; the verb does
// not claim it can be restored.
func TestDeleteWithoutATrashSaysItIsGone(t *testing.T) {
	f := &fakeTrashDirectory{noTrash: true}
	root, out, _ := trashRoot(t, f.serve(t).URL, "delete", "-n", "orders", "-y")
	if err := root.Execute(); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if !strings.Contains(out.String(), "orders deleted at once") || strings.Contains(out.String(), "restore it") {
		t.Fatalf("output: %q", out.String())
	}
}

// The server's refusal (a non-owner) reaches the user as an error, and
// nothing is printed as done.
func TestDeleteAndRestoreSurfaceTheRefusal(t *testing.T) {
	for _, args := range [][]string{{"delete", "-n", "orders", "--yes"}, {"restore", "-n", "orders"}} {
		f := &fakeTrashDirectory{refuse: "namespace is owned by another member"}
		root, out, _ := trashRoot(t, f.serve(t).URL, args...)
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "owned by another member") {
			t.Fatalf("%v: err %v, want the 403 refusal", args, err)
		}

		if out.Len() != 0 {
			t.Fatalf("%v printed %q on a refusal", args, out.String())
		}
	}
}

// --namespace is required on both verbs that take one.
func TestDeleteAndRestoreNeedANamespace(t *testing.T) {
	for _, args := range [][]string{{"delete", "--yes"}, {"restore"}} {
		f := &fakeTrashDirectory{}
		root, _, _ := trashRoot(t, f.serve(t).URL, args...)
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "--namespace is required") {
			t.Fatalf("%v: %v", args, err)
		}

		if got := f.requests(); len(got) != 0 {
			t.Fatalf("%v sent %v", args, got)
		}
	}
}

// restore posts to /restore and says when the old cordon is back.
func TestRestore(t *testing.T) {
	f := &fakeTrashDirectory{}
	root, out, _ := trashRoot(t, f.serve(t).URL, "restore", "-n", "orders")
	if err := root.Execute(); err != nil {
		t.Fatalf("restore: %v", err)
	}

	if got := f.requests(); len(got) != 1 || got[0] != "POST /api/v1/cluster/namespaces/orders/restore" {
		t.Fatalf("requests: %v", got)
	}

	if !strings.Contains(out.String(), "orders restored (still cordoned") {
		t.Fatalf("output: %q", out.String())
	}
}

// trash lists the deleted namespaces as a table, or JSON.
func TestTrashListing(t *testing.T) {
	f := &fakeTrashDirectory{purge: time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)}
	dir := f.serve(t).URL
	root, out, _ := trashRoot(t, dir, "trash")
	if err := root.Execute(); err != nil {
		t.Fatalf("trash: %v", err)
	}

	if got := f.requests(); len(got) != 1 || got[0] != "GET /api/v1/cluster/namespaces?deleted=true" {
		t.Fatalf("requests: %v", got)
	}

	for _, want := range []string{"NAMESPACE", "DAYS LEFT", "orders", "Orders", "2027-01-04T12:00:00Z", "30"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("trash table lacks %q:\n%s", want, out.String())
		}
	}

	root, out, _ = trashRoot(t, dir, "trash", "--json")
	if err := root.Execute(); err != nil {
		t.Fatalf("trash --json: %v", err)
	}

	var recs []map[string]any
	if err := json.Unmarshal(out.Bytes(), &recs); err != nil || len(recs) != 1 || recs[0]["namespace"] != "orders" {
		t.Fatalf("trash --json: %s (%v)", out.String(), err)
	}
}

// Through the console door (statefs-admin), the verbs carry the
// operator's --tenant and the console's basic auth, and the restore hint
// names statefs-admin's own path.
func TestTrashVerbsThroughTheConsoleDoor(t *testing.T) {
	f := &fakeTrashDirectory{purge: time.Now().Add(48 * time.Hour)}
	dir := f.serve(t).URL
	saved := Conn
	t.Cleanup(func() { Conn = saved })
	Conn.Directory, Conn.Ingress, Conn.Tenant = dir, "", "demo"
	Conn.BasicAuth = &contexts.BasicAuth{User: "ops", Password: "pw"}

	root := &cobra.Command{Use: "statefs-admin", SilenceUsage: true, SilenceErrors: true}
	ns := &cobra.Command{Use: "namespaces"}
	ns.AddCommand(NewDeleteCmd(), NewRestoreCmd(), NewTrashCmd())
	root.AddCommand(ns)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})

	for _, args := range [][]string{{"namespaces", "delete", "-n", "orders", "-y"}, {"namespaces", "trash"}, {"namespaces", "restore", "-n", "orders"}} {
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}

	want := []string{
		"DELETE /api/v1/cluster/namespaces/orders?tenant=demo",
		"GET /api/v1/cluster/namespaces?deleted=true&tenant=demo",
		"POST /api/v1/cluster/namespaces/orders/restore?tenant=demo",
	}
	if got := f.requests(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	if !strings.Contains(out.String(), "`statefs-admin namespaces restore -n orders`") {
		t.Fatalf("restore hint: %q", out.String())
	}
}
