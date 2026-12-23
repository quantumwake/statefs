// Package verbs holds every CLI verb once. The two tools are thin mains
// that bind a connection from a context and register the subset their
// credential allows:
//
//	statefs        (cli/cmd/statefs)        a tenant seat: developers and
//	                                        tenant users
//	statefs-admin  (cli/cmd/statefs-admin)  an operator door: the console
//	                                        (basic auth) or the kube surface
//
// (This replaced RFC-0015 §6's three tools — statefsctl, statefsadm,
// statefsops — whose names survive one release as aliases; see
// cli/internal/legacy.)
package verbs

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/contexts"
	"github.com/quantumwake/statefs/pkg/identityfile"
)

// Conn is the connection every verb dials through. A main fills it from
// its context (pkg/contexts) and flags before Execute. Exactly one of
// Credentials / BasicAuth / Token is the door (RFC-0015 §3.1): a tenant
// seat, the console host, or the machine token.
var Conn struct {
	Directory string // directory (or console host) base URL
	Member    string // a member URL to read from directly (skips routing)
	Token     string // cluster token — machine door only
	Domain    string // ingress hostname suffix (kind rigs)
	Ingress   string // address serving *.<Domain> ("" = plain DNS)

	Credentials client.Credentials  // tenant seat
	BasicAuth   *contexts.BasicAuth // console door
	Tenant      string              // operator: the tenant named on namespace calls (?tenant=)
	Context     string              // the context name in use ("" = flags only)
}

// Apply fills Conn from a resolved context; flags set afterwards win.
func Apply(name string, x contexts.Context) {
	Conn.Context = name
	if x.Directory != "" {
		Conn.Directory = x.Directory
	}

	if x.Ingress != "" || x.Domain != "" {
		Conn.Ingress, Conn.Domain = x.Ingress, x.Domain
	}

	Conn.BasicAuth = x.BasicAuth
	Conn.Tenant = x.Tenant
	Conn.Credentials = client.Credentials{APIKey: x.APIKey, IDTokenCommand: x.IDTokenCommand, KeyFile: x.IdentityFile(), Tenant: x.Tenant}
	if x.OIDC() {
		// An oidc context gets its token in process, not through its id
		// token command (which is kept for other readers of the file).
		Conn.Credentials.IDTokenCommand = ""
		Conn.Credentials.IDTokenSource = contextSignIn{name: name, x: x}
	}
}

// Client builds the directory client for a verb (30 s per request).
func Client() *client.Client { return ClientTimeout(30 * time.Second) }

// ClientTimeout is Client with a request timeout (streaming verbs take
// longer).
func ClientTimeout(timeout time.Duration) *client.Client {
	var hc *http.Client
	if Conn.Ingress != "" {
		hc = client.NewIngressHTTPClient(Conn.Domain, Conn.Ingress, timeout)
	} else {
		hc = &http.Client{Timeout: timeout}
	}

	if Conn.BasicAuth != nil {
		hc.Transport = basicAuth{next: hc.Transport, user: Conn.BasicAuth.User, pass: Conn.BasicAuth.Password, tenant: Conn.Tenant}
	}

	// Never let an HTML page (a console, an ingress error page) reach the
	// terminal as raw markup: see htmlGuard.
	hc.Transport = htmlGuard{next: hc.Transport}
	c := client.New(Conn.Directory, Conn.Token, hc)
	c.Credentials = Conn.Credentials
	return c
}

// basicAuth is the console door: the ingress's basic-auth challenge,
// answered on every request; the console's nginx then adds the cluster
// token on its proxy hop.
type basicAuth struct {
	next       http.RoundTripper
	user, pass string
	tenant     string // operator acting inside a tenant: ?tenant= on namespace + tenant-plane calls
}

// consoleHeader is what the console's nginx demands of every mutating
// /api/ call (SR-27, ui/nginx.conf.template): a header a cross-site HTML
// form cannot set. statefs-admin comes through that same door, so it sends
// it too — without this, every console verb but the reads answers 403
// cross_site. It belongs HERE and not in client/: only the console door
// is guarded, a direct directory call is not.
const consoleHeader = "statefs-console"

func (b basicAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	next := b.next
	if next == nil {
		next = http.DefaultTransport
	}

	r := req.Clone(req.Context())
	r.SetBasicAuth(b.user, b.pass)
	r.Header.Set("X-Requested-With", consoleHeader)
	if b.tenant != "" && (strings.HasPrefix(r.URL.Path, "/api/v1/cluster/namespaces") || strings.HasPrefix(r.URL.Path, "/api/v1/tenant/")) && r.URL.Query().Get("tenant") == "" {
		q := r.URL.Query()
		q.Set("tenant", b.tenant)
		r.URL.RawQuery = q.Encode()
	}

	return next.RoundTrip(r)
}

// DefaultDomain is the installation a tool assumes when nothing names
// one. The open-source build has none, so every tool asks for a
// directory. A distribution build may set one at link time:
//
//	go build -ldflags "-X github.com/quantumwake/statefs/cli/internal/verbs.DefaultDomain=example.com" ./cmd/statefs
//
// (make install-cli CLI_DEFAULT_DOMAIN=example.com does the same).
// STATEFS_DOMAIN overrides it at run time; kind rigs name theirs with
// --directory / --domain.
var DefaultDomain = ""

// ErrNoDirectory is the refusal when no directory is named and the build
// carries no default domain.
var ErrNoDirectory = errors.New("no directory named: pass --directory https://directory.<your-domain>, or set DIRECTORY_URL, or STATEFS_DOMAIN=<your-domain>")

// ErrNoConsole is ErrNoDirectory for the console host.
var ErrNoConsole = errors.New("no console named: pass the console URL (login https://console.<your-domain>), or set CONSOLE_URL, or STATEFS_DOMAIN=<your-domain>")

// DefaultDirectory answers the directory URL for the default installation
// (DIRECTORY_URL wins, then https://directory.<domain>), or "" when there
// is none; callers refuse with ErrNoDirectory.
func DefaultDirectory() string {
	return defaultHost("DIRECTORY_URL", "directory")
}

// DirectoryFor answers the directory of a context that names none, which
// is how ~/.statefs/identity is used before any login: the default of the
// shell or of the build, and the directory the key enrolled with only when
// there is no default.
func DirectoryFor(x contexts.Context) string {
	if d := DefaultDirectory(); d != "" {
		return d
	}

	f, err := identityfile.Read(x.IdentityFile())
	if err != nil {
		return ""
	}

	return f.Directory
}

// DefaultConsole answers the console host for the default installation,
// or "" when there is none; callers refuse with ErrNoConsole.
func DefaultConsole() string {
	return defaultHost("CONSOLE_URL", "console")
}

// DirectoryHint answers the default directory for help text, or how to
// name one when the build has none.
func DirectoryHint() string {
	return hint(DefaultDirectory(), "none in this build: name it, or set DIRECTORY_URL or STATEFS_DOMAIN")
}

// ConsoleHint is DirectoryHint for the console host.
func ConsoleHint() string {
	return hint(DefaultConsole(), "none in this build: name it, or set CONSOLE_URL or STATEFS_DOMAIN")
}

func hint(url, none string) string {
	if url == "" {
		return none
	}

	return url
}

// defaultHost answers the URL in envURL, else https://<sub>.<domain>
// (STATEFS_DOMAIN, then DefaultDomain), else "".
func defaultHost(envURL, sub string) string {
	if v := os.Getenv(envURL); v != "" {
		return v
	}

	domain := EnvOr("STATEFS_DOMAIN", DefaultDomain)
	if domain == "" {
		return ""
	}

	return hostURL(sub, domain)
}

// hostURL answers the URL of host <sub>.<domain>: https, except plain
// http for a kind rig's *.localhost domain (its ingress serves http).
func hostURL(sub, domain string) string {
	if isLocalhost(domain) {
		return "http://" + sub + "." + domain
	}

	return "https://" + sub + "." + domain
}

// isLocalhost reports whether domain is localhost or under it.
func isLocalhost(domain string) bool {
	return domain == "localhost" || strings.HasSuffix(domain, ".localhost")
}

// EnvOr answers an environment variable or a default.
func EnvOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return def
}
