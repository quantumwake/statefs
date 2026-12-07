package main

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// check-token against the shipped example config's shape, with the
// local-development IdP over httptest standing in for the real one.
func TestCheckToken(t *testing.T) {
	srv := httptest.NewServer(nil)
	t.Cleanup(srv.Close)
	idp, err := localdevidp.New(srv.URL, "statefs", nil)
	if err != nil {
		t.Fatal(err)
	}

	srv.Config.Handler = idp.Handler()
	example, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "oidc", "localdev-idp.json"))
	if err != nil {
		t.Fatal(err)
	}

	cfg := filepath.Join(t.TempDir(), "oidc.json")
	if err := os.WriteFile(cfg, bytes.ReplaceAll(example, []byte("http://127.0.0.1:5556"), []byte(srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdin string
	run := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		code := runCheckToken(args, strings.NewReader(stdin), &out, &errOut)
		return code, out.String() + errOut.String()
	}

	good, _ := idp.MintSubject(localdevidp.Subject{User: "alice", Scope: "openid statefs:tenant:demo"}, 0)
	stdin = good + "\n"
	code, out := run("-config", cfg, "-") // the documented form: the token on stdin
	t.Logf("passing token:\n%s", out)
	if code != 0 || !strings.Contains(out, "accepted") || !strings.Contains(out, "tenant:  demo  seat: alice  caps: read,write,own (default)") {
		t.Fatalf("good token on stdin: %d\n%s", code, out)
	}

	code, out = run("-config", cfg, good) // the argument form still works
	if code != 0 || !strings.Contains(out, "accepted") {
		t.Fatalf("good token as an argument: %d\n%s", code, out)
	}

	bad, _ := idp.MintSubject(localdevidp.Subject{User: "alice", Scope: "openid statefs:tenant:acme"}, 0)
	stdin = bad
	code, out = run("-config", cfg, "-")
	t.Logf("failing token:\n%s", out)
	if code != 1 || !strings.Contains(out, `reason:  tenant rule (claim "scope", prefix "statefs:tenant:"): no allowed tenant (produced acme; tenants allows demo)`) {
		t.Fatalf("bad token: %d\n%s", code, out)
	}

	if code, _ := run(good); code != 2 {
		t.Fatalf("no -config: %d", code)
	}

	if code, out := run("-config", filepath.Join(t.TempDir(), "absent.json"), good); code != 2 || !strings.Contains(out, "config") {
		t.Fatalf("absent config: %d %s", code, out)
	}
}
