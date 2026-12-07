package verbs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/quantumwake/statefs/client"
)

func TestIsLocalTarget(t *testing.T) {
	for _, tc := range []struct {
		directory, ingress string
		want               bool
	}{
		{"http://directory.statefs.localhost", "", true},
		{"http://directory.statefs.localhost", "127.0.0.1:80", true},
		{"http://directory.statefs.localhost", "localhost:8080", true},
		{"http://directory.statefs.localhost", "203.0.113.7:80", false},
		{"http://directory.statefs.localhost", "ingress.example.com:443", false},
		{"https://directory.statefs.io", "", false},
	} {
		if got := isLocalTarget(tc.directory, tc.ingress); got != tc.want {
			t.Errorf("isLocalTarget(%q, %q) = %v, want %v", tc.directory, tc.ingress, got, tc.want)
		}
	}
}

func TestIsLocalDirectory(t *testing.T) {
	for raw, want := range map[string]bool{
		"http://directory.statefs.localhost":       true,
		"http://directory.statefs.localhost:8476":  true,
		"http://localhost:8090":                    true,
		"http://127.0.0.1:8090":                    true,
		"http://[::1]:8090":                        true,
		"https://directory.statefs.io":             false,
		"https://directory.example.com":            false,
		"https://localhost.example.com":            false,
		"https://directory.statefs.localhost.evil": false,
		"":          false,
		"not a url": false,
	} {
		if got := isLocalDirectory(raw); got != want {
			t.Errorf("isLocalDirectory(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestParseRates(t *testing.T) {
	got, err := parseRates("100, 500,1k,2.5k")
	if err == nil {
		t.Fatalf("2.5k parsed as %v; only whole numbers are rates", got)
	}

	got, err = parseRates("100, 500,1k,10K")
	if err != nil || fmt.Sprint(got) != "[100 500 1000 10000]" {
		t.Errorf("parseRates = %v, %v", got, err)
	}

	for _, bad := range []string{"", ",", "0", "-5", "abc"} {
		if _, err := parseRates(bad); err == nil {
			t.Errorf("parseRates(%q) accepted", bad)
		}
	}
}

// fakeID is the id the fake directory mints, like the real one: names
// are display names, ids come from the server.
const fakeID = "0c6f1d9e-6a43-4f63-9d4b-5a1a2b3c4d5e"

// fakeDirectory serves the directory and member calls bench write makes,
// and counts every request so a test can prove none was made.
type fakeDirectory struct {
	srv      *httptest.Server
	requests atomic.Int64
	created  atomic.Bool
	writes   atomic.Int64
	name     string // the display name of the one namespace, once it exists
	foreign  bool   // the namespace was not made by bench write (no purpose in its scope)
	mu       sync.Mutex
	creates  []map[string]any
}

func newFakeDirectory(t *testing.T, existing string) *fakeDirectory {
	t.Helper()
	f := &fakeDirectory{name: existing}
	f.created.Store(existing != "")
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDirectory) serve(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/cluster/namespaces/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/cluster/namespaces/")
		if id != fakeID || !f.created.Load() {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"namespace":%q,"node_id":"group-a","display_name":%q,"scope":%s}`, fakeID, f.name, f.scope())
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/cluster/namespaces":
		q := r.URL.Query().Get("q")
		if !f.created.Load() || !strings.Contains(f.name, q) {
			fmt.Fprint(w, `{"namespaces":[]}`)
			return
		}
		fmt.Fprintf(w, `{"namespaces":[{"namespace":%q,"display_name":%q,"scope":%s}]}`, fakeID, f.name, f.scope())
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/cluster/namespaces":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.creates = append(f.creates, body)
		f.name, _ = body["display_name"].(string)
		f.mu.Unlock()
		f.created.Store(true)
		fmt.Fprintf(w, `{"namespace":%q,"display_name":%q,"node_id":"group-a"}`, fakeID, f.name)
	case strings.HasPrefix(r.URL.Path, "/api/v1/cluster/route/"+fakeID):
		fmt.Fprintf(w, `{"node_id":"group-a","primary":{"base_url":%q}}`, f.srv.URL)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/state/"+fakeID:
		f.writes.Add(1)
		fmt.Fprint(w, `{"position":0}`)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeDirectory) scope() string {
	if f.foreign {
		return `{"team":"payments"}`
	}

	return `{"purpose":"bench-write"}`
}

// withConn points Conn at directory for one test.
func withConn(t *testing.T, directory string) {
	t.Helper()
	saved := Conn
	t.Cleanup(func() { Conn = saved })
	Conn.Directory, Conn.Context, Conn.Ingress, Conn.Domain = directory, "test", "", ""
	Conn.BasicAuth, Conn.Token = nil, ""
	Conn.Credentials = client.Credentials{}
}

func runBench(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewBenchCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append([]string{"write"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

// A directory that is not local needs --yes, and the refusal comes after
// the plan is printed and before any request is made.
func TestBenchWriteRefusesProductionWithoutYes(t *testing.T) {
	f := newFakeDirectory(t, "bench-x")
	withConn(t, "https://directory.example.com")

	out, err := runBench(t, "-n", "bench-x", "--create")
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != benchExitRefusedTarget {
		t.Fatalf("err %v, want exit %d", err, benchExitRefusedTarget)
	}

	for _, want := range []string{"https://directory.example.com", "NOT LOCAL", "bench-x", "never deleted", "--yes", "p99 > 2s", "2000000 rows", "5m0s"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	if f.requests.Load() != 0 {
		t.Errorf("%d requests made before the refusal", f.requests.Load())
	}
}

func TestBenchWriteRefusesAMissingNamespace(t *testing.T) {
	f := newFakeDirectory(t, "")
	withConn(t, f.srv.URL)

	_, err := runBench(t, "-n", "bench-missing", "--rates", "100", "--step", "100ms")
	if err == nil || !strings.Contains(err.Error(), "--create") {
		t.Fatalf("err %v, want a refusal that names --create", err)
	}

	if f.created.Load() || f.writes.Load() != 0 {
		t.Error("a namespace was created or written without --create")
	}
}

func TestBenchWriteCreatesRunsAndWritesJSON(t *testing.T) {
	f := newFakeDirectory(t, "")
	withConn(t, f.srv.URL)
	path := filepath.Join(t.TempDir(), "bench.json")

	out, err := runBench(t, "-n", "bench-new", "--create", "--rates", "200,400", "--step", "250ms", "--batch", "10",
		"--concurrency", "2", "--sync-pct", "50", "--json", path)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	if len(f.creates) != 1 || f.creates[0]["display_name"] != "bench-new" || f.creates[0]["namespace"] != "" {
		t.Errorf("creates %v, want one with display name bench-new and a server-minted id", f.creates)
	}

	for _, want := range []string{"target/s", "async", "sync", "total", "every step ran", "bench-new (id " + fakeID, "group-a", "(created)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var got benchJSON
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}

	if got.Namespace != "bench-new" || got.NamespaceID != fakeID || !got.Created || got.Group != "group-a" || len(got.Result.Steps) != 2 || got.Result.RowsWritten != f.writes.Load()*10 {
		t.Errorf("json: ns %q created %v group %q steps %d rows %d (member writes %d)",
			got.Namespace, got.Created, got.Group, len(got.Result.Steps), got.Result.RowsWritten, f.writes.Load())
	}
}

func TestBenchWriteNeedsANamespace(t *testing.T) {
	withConn(t, "http://127.0.0.1:1")
	if _, err := runBench(t, "--rates", "100"); err == nil || !strings.Contains(err.Error(), "--namespace") {
		t.Errorf("err %v, want --namespace required", err)
	}
}

// An existing namespace is found by its display name or its id, and is
// never created again.
func TestBenchWriteFindsByNameOrID(t *testing.T) {
	for _, name := range []string{"bench-old", fakeID} {
		f := newFakeDirectory(t, "bench-old")
		withConn(t, f.srv.URL)
		out, err := runBench(t, "-n", name, "--create", "--rates", "400", "--step", "100ms", "--batch", "10")
		if err != nil {
			t.Fatalf("-n %s: %v\n%s", name, err, out)
		}

		if len(f.creates) != 0 || f.writes.Load() == 0 || !strings.Contains(out, "(found)") {
			t.Errorf("-n %s: %d creates, %d writes; want the existing namespace written\n%s", name, len(f.creates), f.writes.Load(), out)
		}
	}
}

// An existing namespace that bench write did not make is refused unless
// --any-namespace is given: a name collision must not put rows into a
// real namespace.
func TestBenchWriteRefusesAForeignNamespace(t *testing.T) {
	f := newFakeDirectory(t, "orders")
	f.foreign = true
	withConn(t, f.srv.URL)

	_, err := runBench(t, "-n", "orders", "--rates", "400", "--step", "100ms", "--batch", "10")
	if err == nil || !strings.Contains(err.Error(), "--any-namespace") || f.writes.Load() != 0 {
		t.Fatalf("err %v, %d writes; want a refusal naming --any-namespace and no write", err, f.writes.Load())
	}

	if out, err := runBench(t, "-n", "orders", "--any-namespace", "--rates", "400", "--step", "100ms", "--batch", "10"); err != nil || f.writes.Load() == 0 {
		t.Fatalf("with --any-namespace: err %v, %d writes\n%s", err, f.writes.Load(), out)
	}
}

// A kind directory name dialed through a remote ingress is not local.
func TestBenchWriteRemoteIngressNeedsYes(t *testing.T) {
	withConn(t, "http://directory.statefs.localhost")
	Conn.Ingress, Conn.Domain = "203.0.113.7:80", "statefs.localhost"
	_, err := runBench(t, "-n", "bench-x")
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != benchExitRefusedTarget {
		t.Fatalf("err %v, want exit %d", err, benchExitRefusedTarget)
	}
}
