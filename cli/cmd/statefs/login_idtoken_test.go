package main

// Phase 1 of the identity home (docs/design/identity-home.md):
// `statefs login --id-token-command` records a tenant context whose
// credential is a command that prints an OpenID Connect id_token. These
// tests run against a fake directory that accepts one fake id_token, in a
// temporary HOME: they never read or write the real ~/.statefs or
// ~/.parley, and never reach a real directory.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/cli/internal/verbs"
	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/contexts"
)

// fakeIDToken is the one id_token the fake directory accepts. Every test
// checks that it never appears in output, an error, or the context file.
const fakeIDToken = "fake-id-token-6f1c2b"

// fakeDirectory answers POST /auth/token: the fake id_token opens the
// account acct-alice in tenant acme; anything else is refused with 401.
type fakeDirectory struct {
	mu        sync.Mutex
	exchanges []map[string]string
}

func (f *fakeDirectory) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/auth/token" {
			http.NotFound(w, r)
			return
		}

		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}

		f.mu.Lock()
		f.exchanges = append(f.exchanges, body)
		f.mu.Unlock()
		if body["id_token"] != fakeIDToken {
			http.Error(w, `{"error":"invalid_token"}`, http.StatusUnauthorized)
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":       "acting-token",
			"expires_in":  300,
			"tenant":      "acme",
			"memberships": []string{"acme"},
			"claims":      map[string]any{"sub": "acct-alice", "kind": "account", "caps": []string{"read", "write"}, "is_admin": false},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeDirectory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.exchanges)
}

// isolate gives the test its own HOME, statefs home and parley home, and
// clears every variable that could pick a directory or a context.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(contexts.EnvHome, filepath.Join(home, ".statefs"))
	t.Setenv("PARLEY_HOME", filepath.Join(home, ".parley"))
	for _, k := range []string{contexts.EnvContext, "DIRECTORY_URL", "STATEFS_DOMAIN", "STATEFS_ID_TOKEN", "STATEFS_ID_TOKEN_COMMAND", "STATEFS_API_KEY", "STATEFS_KEY_FILE", "STATEFS_PRIVATE_KEY", "STATEFS_TENANT"} {
		t.Setenv(k, "")
	}

	return home
}

// tokenCommand is a command that records each run in a file, then prints
// what the token file holds. The test changes the token file to make the
// command fail or answer differently.
func tokenCommand(t *testing.T, dir string) (cmd, runs, tokenFile string) {
	t.Helper()
	runs = filepath.Join(dir, "runs")
	tokenFile = filepath.Join(dir, "token")
	writeFile(t, tokenFile, fakeIDToken+"\n")
	return fmt.Sprintf("echo run >> '%s'; cat '%s'", runs, tokenFile), runs, tokenFile
}

func writeFile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// runCount answers how many times the token command ran.
func runCount(t *testing.T, runs string) int {
	t.Helper()
	b, err := os.ReadFile(runs)
	if os.IsNotExist(err) {
		return 0
	}

	if err != nil {
		t.Fatal(err)
	}

	return strings.Count(string(b), "run\n")
}

// run executes one statefs command line and answers its output and error.
// verbs.Conn is process-wide; each run starts it empty, as a new process
// would.
func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	resetConn()
	root := newRoot()
	var out bytes.Buffer
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.Execute()
	return out.String(), err
}

// noToken fails the test if the fake id_token appears in s.
func noToken(t *testing.T, where, s string) {
	t.Helper()
	if strings.Contains(s, fakeIDToken) {
		t.Fatalf("%s spells the id_token: %s", where, s)
	}
}

func TestLoginWithAnIDTokenCommandThenWhoamiShowsTheAccount(t *testing.T) {
	home := isolate(t)
	dir := &fakeDirectory{}
	srv := dir.start(t)
	command, runs, _ := tokenCommand(t, home)

	out, err := run(t, "login", "--directory", srv.URL, "--id-token-command", command)
	if err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}

	noToken(t, "login output", out)
	if !strings.Contains(out, "acct-alice") || !strings.Contains(out, "acme") {
		t.Fatalf("login output does not name the account and tenant:\n%s", out)
	}

	raw, err := os.ReadFile(contexts.Path())
	if err != nil {
		t.Fatal(err)
	}

	noToken(t, "the context file", string(raw))
	cfg, err := contexts.Load()
	if err != nil {
		t.Fatal(err)
	}

	name := contexts.ContextName(contexts.Installation(srv.URL), "acct-alice")
	x, ok := cfg.Contexts[name]
	if !ok || cfg.Current != name {
		t.Fatalf("context %q not recorded as current: %+v", name, cfg)
	}

	if x.Kind != contexts.KindTenant || x.IDTokenCommand != command || x.Directory != srv.URL || x.Identity != "" || x.APIKey != "" {
		t.Fatalf("context = %+v, want a tenant context holding only the id token command", x)
	}

	if got := runCount(t, runs); got != 1 {
		t.Fatalf("login ran the command %d times, want 1", got)
	}

	out, err = run(t, "whoami")
	if err != nil {
		t.Fatalf("whoami: %v\n%s", err, out)
	}

	noToken(t, "whoami output", out)
	for _, want := range []string{"acct-alice", "account", "acme", "read,write"} {
		if !strings.Contains(out, want) {
			t.Fatalf("whoami output lacks %q:\n%s", want, out)
		}
	}

	out, err = run(t, "context", "list")
	if err != nil || !strings.Contains(out, "id token command") {
		t.Fatalf("context list: %v\n%s", err, out)
	}
}

// The command is the credential, not the token it printed once: every
// exchange runs it again and presents what it prints now.
func TestTheIDTokenCommandRunsOnEveryExchange(t *testing.T) {
	home := isolate(t)
	dir := &fakeDirectory{}
	srv := dir.start(t)
	command, runs, _ := tokenCommand(t, home)

	if out, err := run(t, "login", "--directory", srv.URL, "--id-token-command", command, "--name", "signed-in"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}

	for i := 0; i < 3; i++ {
		if out, err := run(t, "whoami", "--json"); err != nil {
			t.Fatalf("whoami %d: %v\n%s", i, err, out)
		}
	}

	if got := runCount(t, runs); got != 4 {
		t.Fatalf("the command ran %d times for 4 exchanges", got)
	}

	if got := dir.count(); got != 4 {
		t.Fatalf("the directory saw %d exchanges, want 4", got)
	}

	for i, body := range dir.exchanges {
		if body["id_token"] != fakeIDToken || body["api_key"] != "" || body["assertion"] != "" {
			t.Fatalf("exchange %d presented %v, want the id_token only", i, body)
		}
	}
}

// A command that fails stops login with its own words (stderr), never
// the token it may have printed, and records nothing.
func TestAFailingIDTokenCommandIsAClearErrorWithoutTheToken(t *testing.T) {
	home := isolate(t)
	dir := &fakeDirectory{}
	srv := dir.start(t)
	failing := fmt.Sprintf("echo %s; echo 'not signed in; run: parley login' >&2; exit 3", fakeIDToken)

	out, err := run(t, "login", "--directory", srv.URL, "--id-token-command", failing)
	if err == nil {
		t.Fatalf("login with a failing command succeeded:\n%s", out)
	}

	noToken(t, "the error", err.Error())
	noToken(t, "the output", out)
	if !strings.Contains(err.Error(), "not signed in; run: parley login") {
		t.Fatalf("the error does not pass the command's stderr through: %v", err)
	}

	if dir.count() != 0 {
		t.Fatalf("a failing command still reached the directory (%d exchanges)", dir.count())
	}

	if _, err := os.Stat(filepath.Join(home, ".statefs", "config.json")); !os.IsNotExist(err) {
		t.Fatalf("a failed login wrote the context file (%v)", err)
	}
}

// A token the directory refuses is a login error naming the refusal; no
// context is recorded.
func TestATokenTheDirectoryRefusesRecordsNothing(t *testing.T) {
	home := isolate(t)
	dir := &fakeDirectory{}
	srv := dir.start(t)

	_, err := run(t, "login", "--directory", srv.URL, "--id-token-command", "echo some-other-token")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("err = %v, want the directory's 401", err)
	}

	if strings.Contains(err.Error(), "some-other-token") {
		t.Fatalf("the error spells the token: %v", err)
	}

	if _, err := os.Stat(filepath.Join(home, ".statefs", "config.json")); !os.IsNotExist(err) {
		t.Fatalf("a refused login wrote the context file (%v)", err)
	}
}

// After login the command can stop working (the sign-in expired). Every
// verb then fails with the command's stderr, and never the token.
func TestACommandThatFailsAfterLoginFailsWhoamiClearly(t *testing.T) {
	home := isolate(t)
	dir := &fakeDirectory{}
	srv := dir.start(t)
	_, _, tokenFile := tokenCommand(t, home)
	command := fmt.Sprintf("t=$(cat '%s'); if [ \"$t\" = expired ]; then echo 'sign-in expired; run: parley login' >&2; exit 3; fi; echo \"$t\"", tokenFile)

	if out, err := run(t, "login", "--directory", srv.URL, "--id-token-command", command); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}

	writeFile(t, tokenFile, "expired\n")
	out, err := run(t, "whoami")
	if err == nil {
		t.Fatalf("whoami succeeded with a failing command:\n%s", out)
	}

	noToken(t, "the error", err.Error())
	if !strings.Contains(err.Error(), "sign-in expired; run: parley login") {
		t.Fatalf("err = %v, want the command's stderr", err)
	}
}

// --id-token-command is one credential: login refuses a second one beside
// it instead of choosing for the user, and an empty command.
func TestIDTokenCommandLoginRefusesAmbiguousInput(t *testing.T) {
	isolate(t)
	dir := &fakeDirectory{}
	srv := dir.start(t)
	cases := map[string][]string{
		"with --api-key":  {"login", "--directory", srv.URL, "--id-token-command", "echo x", "--api-key"},
		"with --identity": {"login", "--directory", srv.URL, "--id-token-command", "echo x", "--identity", "/nonexistent"},
		"with a URL":      {"login", "--directory", srv.URL, "--id-token-command", "echo x", srv.URL + "/enroll#en_x"},
		"empty":           {"login", "--directory", srv.URL, "--id-token-command", "  "},
		"no directory":    {"login", "--id-token-command", "echo x"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := run(t, args...); err == nil {
				t.Fatal("login accepted it")
			}
		})
	}

	if dir.count() != 0 {
		t.Fatalf("a refused login reached the directory (%d exchanges)", dir.count())
	}
}

// resetConn empties verbs.Conn, as a new process starts with it.
func resetConn() {
	verbs.Conn.Directory, verbs.Conn.Context, verbs.Conn.Tenant, verbs.Conn.Member = "", "", "", ""
	verbs.Conn.Ingress, verbs.Conn.Domain = "", ""
	verbs.Conn.Credentials = client.Credentials{}
}
