package verbs

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/pkg/contexts"
)

// loginRoot is statefs-admin's login under a root that carries the
// --domain flag, as cli/cmd/statefs-admin builds it.
func loginRoot(args ...string) error {
	root := &cobra.Command{Use: "statefs-admin", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().String("domain", "", "")
	root.AddCommand(NewOperatorLoginCmd(false))
	root.SetArgs(args)
	return root.Execute()
}

// fakeConsole answers the console door's one check (groups) for ops/pw.
func fakeConsole(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "ops" || p != "pw" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// isolateLogin gives a test its own STATEFS_HOME, a password on stdin,
// and a clean Conn dialled through ingress (the role of --ingress).
func isolateLogin(t *testing.T, ingress, domain string) {
	t.Helper()
	t.Setenv(contexts.EnvHome, t.TempDir())
	t.Setenv(contexts.EnvContext, "")
	t.Setenv("CONSOLE_URL", "")
	saved := stdin
	stdin = bufio.NewReader(strings.NewReader("pw\n"))
	Conn.Directory, Conn.BasicAuth, Conn.Ingress, Conn.Domain = "", nil, ingress, domain
	t.Cleanup(func() {
		stdin = saved
		Conn.Directory, Conn.BasicAuth, Conn.Ingress, Conn.Domain = "", nil, "", ""
	})
}

// --domain names the console host and, by default, the context.
func TestConsoleLoginByDomain(t *testing.T) {
	srv := fakeConsole(t)
	isolateLogin(t, srv.Listener.Addr().String(), "abc.inst.localhost")

	if err := loginRoot("login", "--domain", "abc.inst.localhost", "--user", "ops"); err != nil {
		t.Fatal(err)
	}

	cfg, _ := contexts.Load()
	x, ok := cfg.Contexts["console.abc.inst.localhost/ops"]
	if !ok || x.Kind != contexts.KindCluster || x.Directory != "http://console.abc.inst.localhost" || cfg.Current != "console.abc.inst.localhost/ops" {
		t.Fatalf("contexts after login: %+v", cfg)
	}
}

// A real domain is https, and the flag wins over STATEFS_DOMAIN. The
// ingress dial goes to the local fake, which speaks plain http, so the
// error names the URL that was tried.
func TestConsoleDomainFlagWinsOverTheEnvironment(t *testing.T) {
	srv := fakeConsole(t)
	isolateLogin(t, srv.Listener.Addr().String(), "example.com")
	t.Setenv("STATEFS_DOMAIN", "other.example.com")

	err := loginRoot("login", "--domain", "abc.inst.example.com", "--user", "ops")
	if err == nil || !strings.Contains(err.Error(), "https://console.abc.inst.example.com/") {
		t.Fatalf("err = %v, want a try at https://console.abc.inst.example.com", err)
	}
}

// A console URL argument is more exact than --domain, and wins.
func TestConsoleURLWinsOverDomain(t *testing.T) {
	srv := fakeConsole(t)
	isolateLogin(t, srv.Listener.Addr().String(), "abc.inst.localhost")

	if err := loginRoot("login", "http://console.abc.inst.localhost", "--domain", "xyz.inst.localhost", "--user", "ops", "--name", "abc"); err != nil {
		t.Fatal(err)
	}

	cfg, _ := contexts.Load()
	if cfg.Contexts["abc"].Directory != "http://console.abc.inst.localhost" {
		t.Fatalf("contexts after login: %+v", cfg)
	}
}

func TestHostURLAndLocalIngress(t *testing.T) {
	if got := hostURL("directory", "abc.inst.example.com"); got != "https://directory.abc.inst.example.com" {
		t.Fatal(got)
	}

	if got := hostURL("console", "statefs.localhost"); got != "http://console.statefs.localhost" {
		t.Fatal(got)
	}

	t.Cleanup(func() { Conn.Ingress, Conn.Domain = "", "" })
	Conn.Ingress, Conn.Domain = "", ""
	localIngress("abc.inst.example.com")
	if Conn.Ingress != "" {
		t.Fatalf("a public domain set an ingress: %q", Conn.Ingress)
	}

	localIngress("statefs.localhost")
	if Conn.Ingress != "127.0.0.1:80" || Conn.Domain != "statefs.localhost" {
		t.Fatalf("kind domain: ingress %q domain %q", Conn.Ingress, Conn.Domain)
	}

	Conn.Ingress = "127.0.0.1:8080"
	localIngress("statefs.localhost")
	if Conn.Ingress != "127.0.0.1:8080" {
		t.Fatalf("--ingress was overridden: %q", Conn.Ingress)
	}
}
