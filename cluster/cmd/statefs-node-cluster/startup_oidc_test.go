package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMainHelper runs main() in a child process (see
// TestStartupFailsClosedOnABadOIDCConfig); it does nothing otherwise.
func TestMainHelper(t *testing.T) {
	if os.Getenv("STATEFS_TEST_RUN_MAIN") != "1" {
		t.Skip("helper process only")
	}

	os.Args = []string{"statefs-node-cluster"}
	main()
}

// The directory refuses to start on any trust file it cannot accept, and
// does so before it looks at a DSN: no DSN is set here at all.
func TestStartupFailsClosedOnABadOIDCConfig(t *testing.T) {
	dir := t.TempDir()
	good := `{"issuers":[{"issuer":"https://i.example","audience":"statefs","tenants":["demo"],"tenant":{"claim":"scope","prefix":"statefs:tenant:"},"seat":{"claim":"sub"}}]}`
	cases := map[string]string{
		"unknown field": `{"issuers":[],"x":1}`,
		"trailing data": good + `{}`,
		"null":          `null`,
		"no issuers":    `{"issuers":[]}`,
		"invalid rule":  strings.Replace(good, `"tenants":["demo"]`, `"tenants":["_cluster"]`, 1),
	}

	paths := map[string]string{"unreadable": filepath.Join(dir, "absent.json")}
	for name, body := range cases {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		paths[name] = p
	}

	for name, path := range paths {
		out, code := runMain(t, "AUTH_OIDC_CONFIG="+path, "DSN=", "AUTH_JWT_SECRET=s")
		if code != 1 || !strings.Contains(out, "AUTH_OIDC_CONFIG invalid") {
			t.Fatalf("%s: exit %d\n%s", name, code, out)
		}
	}

	// A valid file the directory could not act on is fatal too. The DSN
	// names nothing reachable: the refusal comes before any connection.
	valid := filepath.Join(dir, "valid.json")
	if err := os.WriteFile(valid, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		env    []string
		reason string
	}{
		"no DSN":             {[]string{"DSN=", "AUTH_JWT_SECRET=s"}, "AUTH_OIDC_CONFIG set without DSN"},
		"no AUTH_JWT_SECRET": {[]string{"DSN=postgres://nobody@127.0.0.1:1/none", "AUTH_JWT_SECRET="}, "AUTH_OIDC_CONFIG set without AUTH_JWT_SECRET"},
	} {
		out, code := runMain(t, append(c.env, "AUTH_OIDC_CONFIG="+valid)...)
		if code != 1 || !strings.Contains(out, c.reason) {
			t.Fatalf("%s: exit %d\n%s", name, code, out)
		}
	}
}

// runMain runs main() in a child process with env added; it answers the
// combined output and the exit code.
func runMain(t *testing.T, env ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	cmd.Env = append(os.Environ(), append([]string{"STATEFS_TEST_RUN_MAIN=1", "CLUSTER_DEV_MODE=true"}, env...)...)
	out, err := cmd.CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("main did not exit with an error: %v\n%s", err, out)
	}

	return string(out), exit.ExitCode()
}
