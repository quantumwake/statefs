// Package contexts is the client-side CONFIGURATION of "who am I talking
// to, as whom" (RFC-0014, RFC-0015 §3.1). One installation of statefs is
// a directory (tenant users), a console host (operators), or a surface
// the cluster is installed on (a kube context today). A CONTEXT names
// one of those plus the credential that opens it; several contexts cover
// several clusters, several tenants, several identities.
//
// Layout under $STATEFS_HOME (default ~/.statefs):
//
//	config.json                       {"current": "...", "contexts": {...}}   0600
//	identities/<installation>/<user>  identity files (pkg/identityfile)       0600
//	identity                          the legacy single file; still honoured as the
//	                                  implicit context "default" when config has none
//
// Both tools read the same file and refuse a context of the wrong kind:
// statefs takes tenant contexts; statefs-admin takes cluster and surface
// contexts, and each of its verbs names the one it needs
// (cli/internal/verbs/doors.go). The file and its kinds predate the two
// tools (the retired statefsctl, statefsadm and statefsops wrote it) and
// are unchanged. Secrets in the file are stored with mode 0600; a keyring
// is the recorded follow-up. Fields a newer tool wrote that this binary
// does not know survive a Load and Save unchanged (unknown.go).
package contexts

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Kind is what a context opens.
type Kind string

const (
	// KindTenant: a tenant seat at a directory — an identity file, api key,
	// id token command, or (never stored) password exchanged for acting
	// tokens. statefs.
	KindTenant Kind = "tenant"
	// KindCluster: the cluster plane through a door — basic auth at the
	// console host today, an operator token later. statefs-admin's
	// console door.
	KindCluster Kind = "cluster"
	// KindSurface: where the cluster is installed — a kube context today.
	// statefs-admin's kube door.
	KindSurface Kind = "surface"
)

// EnvContext names the context to use, ahead of the config's current.
const EnvContext = "STATEFS_CONTEXT"

// EnvHome overrides the ~/.statefs directory.
const EnvHome = "STATEFS_HOME"

// BasicAuth is the console-host door: the ingress's basic-auth user.
type BasicAuth struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// Surface is where a cluster is installed. Kube is the one surface today;
// the shape leaves room for another without renaming anything.
type Surface struct {
	Kind        string `json:"kind"` // "kube"
	KubeContext string `json:"kube_context,omitempty"`
	Namespace   string `json:"namespace,omitempty"`
	Release     string `json:"release,omitempty"` // helm release prefix
	// Kubeconfig is the kubeconfig file that holds KubeContext (an
	// absolute path). Empty = kubectl's default (KUBECONFIG, then
	// ~/.kube/config). Give each installation its own file, so a context
	// never reaches another installation's cluster by a stray
	// current-context.
	Kubeconfig string `json:"kubeconfig,omitempty"`
}

// Context is one row of the config.
type Context struct {
	Kind Kind `json:"kind"`

	// Directory is the base URL the tool talks to: the directory for a
	// tenant context, the console host for a cluster context.
	Directory string `json:"directory,omitempty"`
	// Tenant is the acting tenant (tenant contexts; required when the
	// identity holds several seats). For cluster contexts it is the
	// default --tenant.
	Tenant string `json:"tenant,omitempty"`

	// Identity is an identity file path (absolute, or relative to Home).
	Identity string `json:"identity,omitempty"`
	// APIKey is an api-key credential (tenant contexts).
	APIKey string `json:"api_key,omitempty"`
	// IDTokenCommand is a shell command that prints a current OpenID
	// Connect id_token (tenant contexts). The client runs it on every
	// token exchange and presents its output at the directory; the token
	// itself is never stored here. A sign-in tool keeps the token fresh,
	// for example `parley --profile <p> auth id-token`.
	IDTokenCommand string `json:"id_token_command,omitempty"`
	// Auth names how the context signs in, when it is not plain from the
	// v1 fields. Only the oidc kind is written today: `statefs login
	// --directory` signs in at the identity provider the directory
	// advertises, and the sign-in lives in ContextDir(name)/tokens/oidc.json,
	// never here. An oidc context also keeps IDTokenCommand ("statefs auth
	// id-token --context <name>"), so a tool that reads only the v1 fields
	// still finds a credential (docs/design/identity-home.md section 4).
	Auth *Auth `json:"auth,omitempty"`
	// BasicAuth opens the console door (cluster contexts).
	BasicAuth *BasicAuth `json:"basic_auth,omitempty"`
	// Surface is the install surface (surface contexts).
	Surface *Surface `json:"surface,omitempty"`

	// Ingress + Domain: dial *.<Domain> hosts through Ingress — the kind
	// rig's 127.0.0.1:80. Empty = plain DNS.
	Ingress string `json:"ingress,omitempty"`
	Domain  string `json:"domain,omitempty"`

	// unknown keeps the fields a newer tool wrote that this one does not
	// know; Save writes them back unchanged (unknown.go).
	unknown Unknown
}

// AuthOIDC is the auth kind of a context that signs in at an OpenID
// Connect provider.
const AuthOIDC = "oidc"

// Auth is a context's auth block. For the oidc kind it carries only
// public values: the issuer, the public client id, the scopes and the
// flow. A client secret is never stored (a CLI is a public client).
type Auth struct {
	Kind         string   `json:"kind"`
	Issuer       string   `json:"issuer,omitempty"`
	ClientID     string   `json:"client_id,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	Flow         string   `json:"flow,omitempty"`
	RedirectPort int      `json:"redirect_port,omitempty"`
}

// OIDC answers whether the context signs in at an identity provider.
func (x Context) OIDC() bool { return x.Auth != nil && x.Auth.Kind == AuthOIDC }

// ContextDir is the state directory of one context:
// <Home>/contexts/<name>, the name path-escaped so a "/" in it makes no
// subdirectory. A name of dots only ("." or "..") is escaped too, so it
// never names contexts/ or Home. An oidc context keeps its sign-in in
// tokens/ there.
func ContextDir(name string) string {
	seg := url.PathEscape(name)
	if strings.Trim(seg, ".") == "" {
		seg = strings.ReplaceAll(seg, ".", "%2E") + "%00"
	}

	return filepath.Join(Home(), "contexts", seg)
}

// Config is the whole file.
type Config struct {
	Current  string             `json:"current,omitempty"`
	Contexts map[string]Context `json:"contexts"`

	unknown Unknown // fields a newer tool wrote (unknown.go)
}

// Home answers the config directory.
func Home() string {
	if h := os.Getenv(EnvHome); h != "" {
		return h
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return ".statefs"
	}

	return filepath.Join(home, ".statefs")
}

// Path answers the config file path.
func Path() string { return filepath.Join(Home(), "config.json") }

// LegacyIdentityPath is the pre-contexts single identity file.
func LegacyIdentityPath() string { return filepath.Join(Home(), "identity") }

// Load reads the config; a missing file is an empty config.
func Load() (Config, error) {
	c := Config{Contexts: map[string]Context{}}
	raw, err := os.ReadFile(Path())
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}

	if err != nil {
		return c, err
	}

	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("%s: %w", Path(), err)
	}

	if c.Contexts == nil {
		c.Contexts = map[string]Context{}
	}

	if err := checkCommandFileMode(c); err != nil {
		return c, err
	}

	return c, nil
}

// checkCommandFileMode refuses a config that holds an id token command
// when users other than the owner may write the file: whoever can write
// it chooses a command this tool runs. The same rule ssh applies to a
// loose key. Windows has no such mode bits; the check is skipped there.
func checkCommandFileMode(c Config) error {
	if runtime.GOOS == "windows" || !c.hasCommand() {
		return nil
	}

	info, err := os.Stat(Path())
	if err != nil {
		return err
	}

	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by other users (mode %v) and holds an id token command: run chmod 600 %s", Path(), info.Mode().Perm(), Path())
	}

	return nil
}

// hasCommand reports whether any context holds an id token command.
func (c Config) hasCommand() bool {
	for _, x := range c.Contexts {
		if x.IDTokenCommand != "" {
			return true
		}
	}

	return false
}

// Save writes the config with mode 0600 (it may hold credentials).
func (c Config) Save() error {
	if err := os.MkdirAll(Home(), 0o700); err != nil {
		return err
	}

	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}

	tmp := Path() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}

	return os.Rename(tmp, Path())
}

// Names lists context names, sorted.
func (c Config) Names() []string {
	out := make([]string, 0, len(c.Contexts))
	for n := range c.Contexts {
		out = append(out, n)
	}

	sort.Strings(out)
	return out
}

// Set adds or replaces a context; the first context added becomes current.
func (c *Config) Set(name string, x Context) {
	if c.Contexts == nil {
		c.Contexts = map[string]Context{}
	}

	c.Contexts[name] = x
	if c.Current == "" {
		c.Current = name
	}
}

// Use makes a context current.
func (c *Config) Use(name string) error {
	if _, ok := c.Contexts[name]; !ok {
		return fmt.Errorf("no context %q (have: %s)", name, strings.Join(c.Names(), ", "))
	}

	c.Current = name
	return nil
}

// Remove deletes a context (and clears current if it pointed there).
func (c *Config) Remove(name string) error {
	if _, ok := c.Contexts[name]; !ok {
		return fmt.Errorf("no context %q", name)
	}

	delete(c.Contexts, name)
	if c.Current == name {
		c.Current = ""
	}

	return nil
}

// Resolve picks the context to act as: the explicit name, then
// $STATEFS_CONTEXT, then the config's current, then the legacy identity
// file as an implicit tenant context named "default". want narrows to a
// kind; a context of another kind is refused by name, so a tenant tool
// never speaks the cluster plane by accident.
func Resolve(explicit string, want Kind) (string, Context, error) {
	cfg, err := Load()
	if err != nil {
		return "", Context{}, err
	}

	name := explicit
	if name == "" {
		name = os.Getenv(EnvContext)
	}

	if name == "" {
		name = cfg.Current
	}

	if name == "" {
		x, ok := legacy()
		if ok && (want == "" || x.Kind == want) {
			return "default", x, nil
		}

		return "", Context{}, fmt.Errorf("no %s context yet: run `login` first (or set --context / %s)", kindWord(want), EnvContext)
	}

	x, ok := cfg.Contexts[name]
	if !ok {
		return "", Context{}, fmt.Errorf("no context %q (have: %s)", name, strings.Join(cfg.Names(), ", "))
	}

	if want != "" && x.Kind != want {
		return "", Context{}, fmt.Errorf("context %q is a %s context; this tool needs a %s context", name, x.Kind, want)
	}

	return name, x, nil
}

// kindWord names a kind in an error, or "current" when any kind will do.
func kindWord(k Kind) string {
	if k == "" {
		return "current"
	}

	return string(k)
}

// legacy answers the implicit context from ~/.statefs/identity, if present.
func legacy() (Context, bool) {
	p := LegacyIdentityPath()
	if _, err := os.Stat(p); err != nil {
		return Context{}, false
	}

	return Context{Kind: KindTenant, Identity: p}, true
}

// IdentityFile resolves a context's identity path against Home.
func (x Context) IdentityFile() string {
	if x.Identity == "" || filepath.IsAbs(x.Identity) {
		return x.Identity
	}

	return filepath.Join(Home(), x.Identity)
}

// Installation names the installation a URL belongs to: its host. Used
// to name contexts and identity directories, so several clusters never
// collide.
func Installation(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(rawURL, "https://"), "http://"), "/")
	}

	return u.Host
}

// IdentityPath is where a new identity for <installation>/<username>
// lives, relative to Home (what a context stores).
func IdentityPath(installation, username string) string {
	return filepath.Join("identities", safe(installation), safe(username))
}

// ContextName is the default name for a seat: <installation>/<username>.
func ContextName(installation, username string) string {
	return installation + "/" + username
}

// safe keeps path segments free of separators.
func safe(s string) string {
	return strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(s)
}
