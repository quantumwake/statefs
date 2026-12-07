package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cli/internal/verbs"
	"github.com/quantumwake/statefs/pkg/contexts"
)

// seed writes one context of each kind into a temp STATEFS_HOME.
func seed(t *testing.T) {
	t.Helper()
	t.Setenv(contexts.EnvHome, t.TempDir())
	t.Setenv(contexts.EnvContext, "")
	cfg, err := contexts.Load()
	if err != nil {
		t.Fatal(err)
	}

	cfg.Set("tenant", contexts.Context{Kind: contexts.KindTenant, Directory: "http://127.0.0.1:1", APIKey: "k"})
	cfg.Set("console", contexts.Context{Kind: contexts.KindCluster, Directory: "http://127.0.0.1:1", BasicAuth: &contexts.BasicAuth{User: "ops", Password: "x"}})
	cfg.Set("surface", contexts.Context{Kind: contexts.KindSurface, Directory: "http://127.0.0.1:1", Surface: &contexts.Surface{Kind: "kube", KubeContext: "kind-fake", Namespace: "statefs"}})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
}

func run(invoked string, args ...string) error {
	root := newRoot(invoked)
	root.SetArgs(args)
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	return root.Execute()
}

// Every verb refuses the other door's context — before any network or
// kubectl call — and names the door it needs.
func TestDoorsRefuseTheWrongContext(t *testing.T) {
	seed(t)
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--context", "surface", "tenants"}, "needs the console door"},
		{[]string{"--context", "surface", "namespaces", "find", "--name", "x"}, "needs the console door"},
		{[]string{"--context", "surface", "namespaces", "delete", "-n", "x", "--yes"}, "needs the console door"},
		{[]string{"--context", "surface", "namespaces", "restore", "-n", "x"}, "needs the console door"},
		{[]string{"--context", "surface", "namespaces", "trash"}, "needs the console door"},
		{[]string{"--context", "console", "namespaces", "cordon", "-n", "x"}, "needs the kube door"},
		{[]string{"--context", "console", "namespaces", "uncordon", "-n", "x"}, "needs the kube door"},
		{[]string{"--context", "console", "groups"}, "needs the kube door"},
		{[]string{"--context", "tenant", "tenants"}, "tenant seat"},
		{[]string{"--context", "tenant", "groups"}, "tenant seat"},
	}

	for _, c := range cases {
		err := run("statefs-admin", c.args...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: got %v, want %q", c.args, err, c.want)
		}
	}
}

// The old top-level paths and the removed verbs exist only under a
// retired name.
func TestLegacyPathsOnlyUnderRetiredNames(t *testing.T) {
	seed(t)
	if err := run("statefs-admin", "--context", "console", "cordon", "-n", "x"); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("statefs-admin cordon: %v, want unknown command", err)
	}

	if err := run("sfsops", "--context", "console", "cordon", "-n", "x"); err == nil || !strings.Contains(err.Error(), "needs the kube door") {
		t.Fatalf("sfsops cordon: %v, want the kube-door refusal", err)
	}

	for _, args := range [][]string{{"secrets", "show"}, {"s3", "probe", "--bucket", "b"}, {"secrets", "set", "jwtSecret", "--from-env", "X"}} {
		err := run("sfsops", args...)
		if err == nil || !strings.Contains(err.Error(), "chart values") {
			t.Errorf("sfsops %v: %v, want the chart-values refusal", args, err)
		}
	}
}

// login refuses a mix of the two doors' flags before it prompts or runs
// kubectl; the old sfsops root flags are accepted (and ignored) under the
// sfsops names only.
func TestLoginDoorFlagsAndOldOpsFlags(t *testing.T) {
	seed(t)
	for _, args := range [][]string{
		{"login", "https://console.example.com", "--kube-context", "x"},
		{"login", "--user", "ops", "--namespace", "statefs"},
		{"login", "--tenant", "demo", "--kube"},
		{"login", "--release", "r", "--user", "ops"},
		{"login", "--kubeconfig", "kc", "--user", "ops"},
	} {
		err := run("statefs-admin", args...)
		if err == nil || !strings.Contains(err.Error(), "one at a time") {
			t.Errorf("%v: %v, want the one-door refusal", args, err)
		}
	}

	if err := run("sfsops", "--context", "console", "groups", "--kube-context", "x", "--namespace", "statefs"); err == nil || !strings.Contains(err.Error(), "needs the kube door") {
		t.Fatalf("sfsops groups with old flags: %v, want the door refusal (flags accepted)", err)
	}

	if err := run("statefs-admin", "--context", "console", "groups", "--kube-context", "x"); err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("statefs-admin groups --kube-context: %v, want unknown flag", err)
	}
}

// The namespace verbs carry the door they declare; login and context
// carry none.
func TestTreeDeclaresDoors(t *testing.T) {
	root := newRoot("statefs-admin")
	want := map[string]contexts.Kind{
		"tenants": console, "groups": kube, "login": "", "context": "",
		"namespaces find": console, "namespaces create": console, "namespaces scope": console,
		"namespaces durability": console, "namespaces route": console, "namespaces delete": console,
		"namespaces restore": console, "namespaces trash": console,
		"namespaces cordon": kube, "namespaces uncordon": kube,
	}

	for path, door := range want {
		cmd, _, err := root.Find(strings.Fields(path))
		if err != nil || cmd.Name() != strings.Fields(path)[len(strings.Fields(path))-1] {
			t.Fatalf("%s: not found (%v)", path, err)
		}

		if got := verbs.DoorOf(cmd); got != door {
			t.Errorf("%s: door %q, want %q", path, got, door)
		}
	}
}
