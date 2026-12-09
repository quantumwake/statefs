package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cli/internal/verbs"
	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/contexts"
)

// fakeKubectl puts a kubectl on PATH that logs each argv line and
// answers the calls the kube door makes. No cluster is touched. It
// answers the argv log's path.
func fakeKubectl(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "argv")
	script := `#!/bin/sh
printf '%s\n' "$*" >> ` + log + `
case "$*" in
  *"config get-contexts"*) echo kind-one ;;
  *"config current-context"*) echo kind-one ;;
  *"get deploy -o name"*) echo deployment.apps/directory ;;
  *"get ingress"*) printf 'directory.one.localhost\nconsole.one.localhost\n' ;;
  *"get secret"*) printf '{"data":{"registerToken":"%s"}}' "$(printf tok | base64)" ;;
  *"get ns"*) echo default statefs ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// A kubectl that read the ambient kubeconfig would find nothing here.
	t.Setenv("KUBECONFIG", filepath.Join(dir, "no-ambient-kubeconfig"))
	return log
}

// isolateAdmin gives a test its own STATEFS_HOME and a clean connection.
func isolateAdmin(t *testing.T) {
	t.Helper()
	t.Setenv(contexts.EnvHome, t.TempDir())
	t.Setenv(contexts.EnvContext, "")
	reset := func() {
		verbs.Conn.Directory, verbs.Conn.Token, verbs.Conn.Domain, verbs.Conn.Ingress = "", "", "", ""
		verbs.Conn.BasicAuth, verbs.Conn.Tenant, verbs.Conn.Context = nil, "", ""
		verbs.Conn.Credentials = client.Credentials{}
		verbs.Surface = nil
	}
	reset()
	t.Cleanup(reset)
}

// argvLines answers the logged kubectl calls.
func argvLines(t *testing.T, log string) []string {
	t.Helper()
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("no kubectl call logged: %v", err)
	}

	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// kubeconfigFile writes an (empty) kubeconfig file in a fresh working
// directory, and answers its relative name and its absolute path.
func kubeconfigFile(t *testing.T) (string, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)
	if err := os.WriteFile("kc", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	return "kc", filepath.Join(dir, "kc")
}

// The kube door with its own kubeconfig: login stores the absolute path,
// and every kubectl call — at login and on each kube-door verb — names
// that file. --domain names the directory and the context.
func TestKubeDoorUsesItsOwnKubeconfig(t *testing.T) {
	isolateAdmin(t)
	log := fakeKubectl(t)
	rel, abs := kubeconfigFile(t)

	if err := run("statefs-admin", "login", "--kubeconfig", rel, "--kube-context", "kind-one", "--namespace", "default", "--domain", "one.inst.example.com"); err != nil {
		t.Fatal(err)
	}

	cfg, _ := contexts.Load()
	x, ok := cfg.Contexts["one.inst.example.com/kube"]
	if !ok || x.Kind != contexts.KindSurface || x.Directory != "https://directory.one.inst.example.com" || x.Surface.Kubeconfig != abs || x.Surface.KubeContext != "kind-one" || x.Surface.Namespace != "default" {
		t.Fatalf("contexts after login: %+v / %+v", cfg, x.Surface)
	}

	if x.Ingress != "" {
		t.Fatalf("a public domain recorded an ingress: %q", x.Ingress)
	}

	// groups: the token is read through the same kubeconfig.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Cluster-Token") != "tok" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}

		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()
	if err := run("statefs-admin", "--context", "one.inst.example.com/kube", "--directory", srv.URL, "groups"); err != nil {
		t.Fatal(err)
	}

	lines := argvLines(t, log)
	if len(lines) < 2 {
		t.Fatalf("kubectl calls: %q", lines)
	}

	for _, l := range lines {
		if !strings.HasPrefix(l, "--kubeconfig "+abs+" --context kind-one -n default ") {
			t.Errorf("kubectl call without the context's kubeconfig: %q", l)
		}
	}

	if !strings.Contains(lines[len(lines)-1], "get secret statefs-secrets") {
		t.Fatalf("groups read no secret: %q", lines)
	}
}

// A kubeconfig path that does not exist is refused before kubectl runs.
func TestKubeDoorRefusesAMissingKubeconfig(t *testing.T) {
	isolateAdmin(t)
	log := fakeKubectl(t)

	err := run("statefs-admin", "login", "--kubeconfig", filepath.Join(t.TempDir(), "absent"), "--kube-context", "kind-one")
	if err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("err = %v, want the missing-file refusal", err)
	}

	if _, err := os.Stat(log); err == nil {
		t.Fatalf("kubectl ran: %q", argvLines(t, log))
	}

	cfg, _ := contexts.Load()
	if len(cfg.Contexts) != 0 {
		t.Fatalf("a context was saved: %+v", cfg)
	}
}

// --kubeconfig alone picks the kube door, and the picker lists the
// contexts of that file. Without --domain, the directory comes from the
// ingress and the name stays <kube-context>/<namespace>.
func TestKubePickerReadsTheGivenKubeconfig(t *testing.T) {
	isolateAdmin(t)
	log := fakeKubectl(t)
	rel, abs := kubeconfigFile(t)

	if err := run("statefs-admin", "login", "--kubeconfig", rel, "--namespace", "statefs"); err != nil {
		t.Fatal(err)
	}

	lines := argvLines(t, log)
	if lines[0] != "--kubeconfig "+abs+" config get-contexts -o name" {
		t.Fatalf("picker call %q", lines[0])
	}

	for _, l := range lines {
		if !strings.HasPrefix(l, "--kubeconfig "+abs+" ") {
			t.Errorf("kubectl call without the kubeconfig: %q", l)
		}
	}

	cfg, _ := contexts.Load()
	x, ok := cfg.Contexts["kind-one/statefs"]
	if !ok || x.Directory != "http://directory.one.localhost" || x.Ingress != "127.0.0.1:80" || x.Surface.Kubeconfig != abs {
		t.Fatalf("contexts after login: %+v", cfg)
	}
}

// context list names each context's door and installation, and for the
// kube door its kube context and kubeconfig file.
func TestContextListShowsInstallations(t *testing.T) {
	isolateAdmin(t)
	cfg, _ := contexts.Load()
	cfg.Set("console.abc.inst.example.com/ops", contexts.Context{Kind: contexts.KindCluster, Directory: "https://console.abc.inst.example.com", BasicAuth: &contexts.BasicAuth{User: "ops", Password: "secret-pw"}})
	cfg.Set("abc.inst.example.com/kube", contexts.Context{Kind: contexts.KindSurface, Directory: "https://directory.abc.inst.example.com",
		Surface: &contexts.Surface{Kind: "kube", KubeContext: "do-abc", Namespace: "statefs", Kubeconfig: "/home/ops/abc/kubeconfig"}})
	cfg.Set("old/statefs", contexts.Context{Kind: contexts.KindSurface, Directory: "https://directory.example.com",
		Surface: &contexts.Surface{Kind: "kube", KubeContext: "old", Namespace: "statefs"}})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	root := newRoot("statefs-admin")
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"context", "list"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}

	want := map[string][]string{
		"console.abc.inst.example.com/ops": {" console ", "https://console.abc.inst.example.com", "basic auth ops"},
		"abc.inst.example.com/kube":        {" kube ", "https://directory.abc.inst.example.com", "kube do-abc/statefs", "kubeconfig /home/ops/abc/kubeconfig"},
		"old/statefs":                      {" kube ", "kube old/statefs", "kubeconfig (kubectl default)"},
	}

	for _, line := range strings.Split(out.String(), "\n") {
		for name, parts := range want {
			if !strings.Contains(line, " "+name+" ") {
				continue
			}

			for _, p := range parts {
				if !strings.Contains(line, p) {
					t.Errorf("%s: line %q lacks %q", name, line, p)
				}
			}

			delete(want, name)
		}
	}

	if len(want) != 0 || strings.Contains(out.String(), "secret-pw") {
		t.Fatalf("context list:\n%s\nmissing %v", out.String(), want)
	}
}

// A context whose kubeconfig file is gone is refused before any kubectl
// call, with the context, the path, and the login that fixes it.
func TestKubeDoorRefusesAMovedKubeconfig(t *testing.T) {
	isolateAdmin(t)
	log := fakeKubectl(t)
	rel, abs := kubeconfigFile(t)

	if err := run("statefs-admin", "login", "--kubeconfig", rel, "--kube-context", "kind-one", "--namespace", "default", "--domain", "one.inst.example.com"); err != nil {
		t.Fatal(err)
	}

	before := len(argvLines(t, log))
	if err := os.Remove(abs); err != nil {
		t.Fatal(err)
	}

	err := run("statefs-admin", "--context", "one.inst.example.com/kube", "--directory", "http://127.0.0.1:1", "groups")
	for _, want := range []string{`context "one.inst.example.com/kube"`, abs, "no longer exists", "statefs-admin login --kubeconfig <file> --kube-context kind-one --namespace default --name one.inst.example.com/kube"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to contain %q", err, want)
		}
	}

	if after := len(argvLines(t, log)); after != before {
		t.Fatalf("kubectl ran after the kubeconfig was gone: %q", argvLines(t, log)[before:])
	}
}

// The kube-door refusal names the kubeconfig login too.
func TestKubeDoorHelpNamesTheKubeconfigLogin(t *testing.T) {
	seed(t)
	err := run("statefs-admin", "--context", "console", "groups")
	if err == nil || !strings.Contains(err.Error(), "login --kubeconfig <file> --kube-context <ctx>") || !strings.Contains(err.Error(), "--domain <domain>") {
		t.Fatalf("err = %v, want the kubeconfig login in the refusal", err)
	}
}
