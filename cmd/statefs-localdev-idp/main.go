// Command statefs-localdev-idp is the local-development OpenID Connect
// identity provider: it lets a local statefs directory (the kind
// cluster, a laptop) validate id_tokens without a real provider. It
// serves discovery and a JWKS and signs ES256 id_tokens for the users
// registered with it. It is a MOCK for local development only: every
// token says local_development_only, which the directory accepts only
// from an issuer configured with allow_insecure_http. The logic lives in
// pkg/localdevidp, where tests run it in-process.
//
// Who may sign in: only a registered user, with their password, on every
// path. Users live in a SQLite file, -db (default
// ./statefs-localdev-idp.db; created 0600), and come from:
//
//   - -seed <file>: written into the store on every start (idempotent);
//
//   - the user subcommand, against the same file, even while serving:
//
//     statefs-localdev-idp user add -db idp.db -email ana@example.test ana   # password from the terminal, or stdin's first line
//     statefs-localdev-idp user list -db idp.db                              # never prints a hash
//     statefs-localdev-idp user remove -db idp.db ana
//
//   - -allow-signup (off by default): the MOCK sign-up page at /signup
//     (username, email, password), linked from the sign-in pages.
//
// -allow-mint (off by default) serves the mint form, POST /token with no
// grant_type, which signs ANY user and scope it is asked for, no password:
//
//	statefs-localdev-idp -allow-mint -issuer http://127.0.0.1:5556 -audience statefs -key-file idp.pem
//	curl -s -d user=alice -d scope='openid statefs:tenant:demo' http://127.0.0.1:5556/token
//
// Serve (on 127.0.0.1 unless -listen or STATEFS_LOCALDEV_IDP_LISTEN says
// otherwise; a container inside a cluster sets 0.0.0.0:5556), with a
// browser sign-in (the authorization-code flow with PKCE, behind a page
// marked MOCK) for each -client registered with its exact redirect URIs:
//
//	statefs-localdev-idp -issuer http://idp.statefs.localhost -client statefs=http://home.statefs.localhost/sso/callback
//
// A native public client (a CLI such as parley): loopback redirects
// http://127.0.0.1/callback and http://[::1]/callback on any port, the
// device grant at /device_authorization and /device, and a rotating
// refresh token for a sign-in that asks for offline_access:
//
//	statefs-localdev-idp -issuer http://idp.statefs.localhost -client parley=native
//
// The admin page (admin.go here, pkg/localdevidp/admin.go): -dev-admin
// serves /admin, where a person sees and manages the users, sees what was
// issued (decoded claims), exports the users as seed.json and resets to
// the seed. It needs an admin password (-admin-password-file, or
// STATEFS_LOCALDEV_IDP_ADMIN_PASSWORD) and HTTP Basic authentication on
// every /admin path; without -dev-admin every /admin path is 404:
//
//	statefs-localdev-idp -dev-admin -admin-password-file admin.pw -issuer http://127.0.0.1:5556
//
// Mint one token to stdout and exit (pass the server's -key-file and
// -issuer so the token verifies against the running server's JWKS; this
// needs the key file itself, so it is no network route and -allow-mint
// does not govern it):
//
//	statefs-localdev-idp -mint -key-file idp.pem -user alice -scope 'openid statefs:tenant:demo'
//	statefs-localdev-idp -mint -key-file idp.pem -user alice -scope 'statefs:demo:alice:active statefs:demo:cap:read'
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// DefaultDB is the user store's file when -db names none.
const DefaultDB = "statefs-localdev-idp.db"

// listenEnv overrides the default listen address (the container image
// sets it to 0.0.0.0:5556 only where other pods must reach it).
const listenEnv = "STATEFS_LOCALDEV_IDP_LISTEN"

// listFlags collects a repeated flag.
type listFlags []string

func (l *listFlags) String() string { return strings.Join(*l, ",") }

func (l *listFlags) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// claimFlags collects repeated -claim name=value flags.
type claimFlags map[string]string

func (c claimFlags) String() string { return fmt.Sprint(map[string]string(c)) }

func (c claimFlags) Set(v string) error {
	name, value, ok := strings.Cut(v, "=")
	if !ok || name == "" {
		return errors.New("want name=value")
	}

	c[name] = value
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "statefs-localdev-idp:", err)
		os.Exit(1)
	}
}

// config is what the serve and -mint flags say.
type config struct {
	issuer, audience, listen, keyFile, seedFile, db string
	mint, allowSignup, allowMint, trustXFF          bool
	devAdmin, adminTokens                           bool
	adminUser, adminPasswordFile                    string
	user, firm, scope, name, loginScope             string
	groups, clients                                 listFlags
	extra                                           claimFlags
	ttl, loginTTL                                   time.Duration
}

// parseFlags reads the serve and -mint flags; help is (config{}, flag.ErrHelp).
func parseFlags(args []string, stderr io.Writer) (config, error) {
	c := config{extra: claimFlags{}}
	fs := flag.NewFlagSet("statefs-localdev-idp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, localdevidp.Banner)
		fmt.Fprintln(stderr, "\nUsage: statefs-localdev-idp [flags]")
		fmt.Fprintln(stderr, "       statefs-localdev-idp user add|list|remove [-db file] ...")
		fmt.Fprintln(stderr, "\nServes GET /.well-known/openid-configuration and GET /jwks.json.")
		fmt.Fprintln(stderr, "Only a user registered in -db signs in, with their password (-seed, the user")
		fmt.Fprintln(stderr, "subcommand, or the /signup page with -allow-signup).")
		fmt.Fprintln(stderr, "Each -client gets the MOCK browser sign-in: GET/POST /authorize and POST /token")
		fmt.Fprintln(stderr, "grant_type=authorization_code (PKCE S256), CORS for the client's redirect origins.")
		fmt.Fprintln(stderr, "A -client <id>=native is a CLI: loopback redirects on any port, the device grant")
		fmt.Fprintln(stderr, "(POST /device_authorization, the /device page, grant_type="+localdevidp.DeviceGrantType+"), no CORS.")
		fmt.Fprintln(stderr, "scope offline_access earns a rotating refresh token (grant_type=refresh_token).")
		fmt.Fprintln(stderr, "-allow-mint adds the mint form: POST /token with no grant_type (form: user, firm, scope,")
		fmt.Fprintln(stderr, "group (repeatable), claim.<name>=<value>, ttl seconds; or name=<seed user>) signs anything asked.")
		fmt.Fprintln(stderr, "-dev-admin serves the admin page at /admin (HTTP Basic: -admin-user and the password from")
		fmt.Fprintln(stderr, "-admin-password-file or "+adminPasswordEnv+"): users, recent sign-ins, seed export, reset.")
		fmt.Fprintln(stderr, "-mint prints one token and exits. Never run it where a real credential is trusted.")
		fmt.Fprintln(stderr, "\nFlags:")
		fs.PrintDefaults()
	}

	fs.StringVar(&c.issuer, "issuer", "http://127.0.0.1:5556", "issuer URL (iss); also the base of the jwks_uri it advertises")
	fs.StringVar(&c.audience, "audience", "statefs", "audience (aud) of every token")
	fs.StringVar(&c.listen, "listen", envOr(listenEnv, "127.0.0.1:5556"), "listen address (default from "+listenEnv+" when set)")
	fs.StringVar(&c.keyFile, "key-file", "", "PEM file holding the ES256 key; created when absent (default: a fresh key per start)")
	fs.StringVar(&c.db, "db", DefaultDB, "SQLite file of the registered users; created 0600 when absent")
	fs.StringVar(&c.seedFile, "seed", "", "JSON seed file of named users, written into -db on every start: {\"alice\":{\"user\":\"alice\",\"password\":\"...\",\"scope\":\"openid statefs:tenant:demo\",\"groups\":[\"statefs-read\"],\"claims\":{\"email\":\"alice@example.test\"}}}")
	fs.BoolVar(&c.allowSignup, "allow-signup", false, "serve the MOCK sign-up page (/signup: username, email, password); off = 404")
	fs.BoolVar(&c.allowMint, "allow-mint", false, "serve the mint form (POST /token with no grant_type), which signs ANY claims asked for; off = 404")
	fs.BoolVar(&c.mint, "mint", false, "print one token to stdout and exit instead of serving")
	fs.StringVar(&c.user, "user", "", "-mint: the user claim")
	fs.StringVar(&c.firm, "firm", "", "-mint: the firm claim")
	fs.StringVar(&c.scope, "scope", "", "-mint: the scope claim, space-separated (e.g. 'openid statefs:tenant:demo')")
	fs.Var(&c.groups, "group", "-mint: a groups claim entry (repeatable)")
	fs.StringVar(&c.name, "name", "", "-mint: a seed user (needs -seed)")
	fs.DurationVar(&c.ttl, "ttl", localdevidp.DefaultTTL, "-mint: token lifetime (at most 720h, as for POST /token)")
	fs.Var(&c.clients, "client", "a sign-in client (repeatable): <client_id>=<redirect_uri>[,<redirect_uri>...] (browser, exact URIs), or <client_id>=native[,http://127.0.0.1/<path>...] (a CLI: loopback on any port, device grant)")
	fs.StringVar(&c.loginScope, "login-scope", localdevidp.DefaultLoginScope, "added to \"openid\" in a sign-in's scope for a user with no scope of its own; {user} is the username (default: nothing, no tenant scope)")
	fs.BoolVar(&c.trustXFF, "trust-forwarded-for", false, "count /device wrong entries per last X-Forwarded-For entry (only behind a proxy that sets it, e.g. ingress-nginx)")
	fs.DurationVar(&c.loginTTL, "login-ttl", localdevidp.DefaultTTL, "a sign-in's id_token lifetime (code, device and refresh grants; at most 720h)")
	fs.Var(c.extra, "claim", "-mint: an extra claim name=value (repeatable)")
	fs.BoolVar(&c.devAdmin, "dev-admin", false, "serve the admin page at /admin (LOCAL DEVELOPMENT ONLY; needs an admin password); off = 404")
	fs.StringVar(&c.adminPasswordFile, "admin-password-file", "", "-dev-admin: file holding the admin password (default: "+adminPasswordEnv+")")
	fs.StringVar(&c.adminUser, "admin-user", localdevidp.DefaultAdminUsername, "-dev-admin: the admin page's username")
	fs.BoolVar(&c.adminTokens, "admin-tokens", false, "-dev-admin: the admin page may sign a test id_token for a user")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}

	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("unexpected argument %q (subcommands: user)", fs.Arg(0))
	}

	return c, nil
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "user" {
		return runUser(args[1:], stdin, stdout, stderr)
	}

	c, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}

	if err != nil {
		return err
	}

	idp, err := newIdP(c)
	if err != nil {
		return err
	}

	if c.mint {
		subject := localdevidp.Subject{User: c.user, Firm: c.firm, Scope: c.scope, Groups: c.groups, Claims: c.extra}
		return mintOnce(idp, c.keyFile, c.name, subject, c.ttl)
	}

	if err := openUsers(idp, c); err != nil {
		return err
	}

	defer idp.Users.Close()
	return serve(idp, c.listen)
}

// newIdP builds the provider the flags describe, without its user store.
func newIdP(c config) (*localdevidp.IdP, error) {
	key, err := localdevidp.LoadOrCreateKey(c.keyFile)
	if err != nil {
		return nil, err
	}

	idp, err := localdevidp.New(c.issuer, c.audience, key)
	if err != nil {
		return nil, err
	}

	if c.seedFile != "" {
		if idp.Seed, err = localdevidp.LoadSeed(c.seedFile); err != nil {
			return nil, err
		}
	}

	if err := localdevidp.CheckTTL(c.loginTTL); err != nil {
		return nil, fmt.Errorf("-login-ttl: %w", err)
	}

	idp.LoginScope, idp.LoginTTL, idp.TrustForwardedFor = c.loginScope, c.loginTTL, c.trustXFF
	idp.AllowSignup, idp.AllowMint = c.allowSignup, c.allowMint
	if idp.Admin, err = adminConfig(c); err != nil {
		return nil, err
	}

	for _, v := range c.clients {
		cl, err := localdevidp.ParseClient(v)
		if err != nil {
			return nil, fmt.Errorf("-client %s: %w", v, err)
		}

		if err := idp.RegisterClient(cl); err != nil {
			return nil, err
		}
	}

	return idp, nil
}

// openUsers opens -db and writes the seed users into it.
func openUsers(idp *localdevidp.IdP, c config) error {
	store, err := localdevidp.OpenStore(c.db)
	if err != nil {
		return err
	}

	if err := localdevidp.SeedStore(context.Background(), store, idp.Seed, ""); err != nil {
		_ = store.Close()
		return err
	}

	idp.Users = store
	return nil
}

func mintOnce(idp *localdevidp.IdP, keyFile, name string, explicit localdevidp.Subject, ttl time.Duration) error {
	if keyFile == "" {
		fmt.Fprintln(os.Stderr, "warning: no -key-file, so no running server shares this key and the token will not validate")
	}

	if err := localdevidp.CheckTTL(ttl); err != nil {
		return fmt.Errorf("-ttl: %w", err)
	}

	for k := range explicit.Claims {
		if idp.ReservedClaim(k) {
			return fmt.Errorf("-claim %s is set by the provider itself", k)
		}
	}

	subject, err := mergeSeed(idp, name, explicit)
	if err != nil {
		return err
	}

	if subject.User == "" {
		return errors.New("-mint needs -user (or -name with -seed)")
	}

	token, err := idp.MintSubject(subject, ttl)
	if err != nil {
		return err
	}

	fmt.Println(token)
	return nil
}

// mergeSeed starts from the seed user name names (if any); explicit
// flags win.
func mergeSeed(idp *localdevidp.IdP, name string, explicit localdevidp.Subject) (localdevidp.Subject, error) {
	if name == "" {
		return explicit, nil
	}

	seeded, ok := idp.Seed[strings.ToLower(name)]
	if !ok {
		return localdevidp.Subject{}, fmt.Errorf("no seed user %q", name)
	}

	s := seeded.Subject()
	s.User = firstNonEmpty(explicit.User, s.User)
	s.Firm = firstNonEmpty(explicit.Firm, s.Firm)
	s.Scope = firstNonEmpty(explicit.Scope, s.Scope)
	if explicit.Groups != nil {
		s.Groups = explicit.Groups
	}

	for k, v := range explicit.Claims {
		s.Claims[k] = v
	}

	return s, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}

	return b
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}

	return fallback
}

func serve(idp *localdevidp.IdP, listen string) error {
	srv := &http.Server{Addr: listen, Handler: idp.Handler(), ReadHeaderTimeout: 5 * time.Second}
	n, _ := idp.Users.Count(context.Background())
	fmt.Fprintln(os.Stderr, localdevidp.Banner)
	fmt.Fprintf(os.Stderr, "issuer %s  audience %s  kid %s  listening on %s\n", idp.Issuer, idp.Audience, idp.KeyID(), listen)
	fmt.Fprintf(os.Stderr, "users %d (%s)  sign-up %s  mint form %s  admin page %s\n", n, idp.Users.Path(), onOff(idp.AllowSignup), onOff(idp.AllowMint), onOff(idp.Admin != nil))
	warnAdmin(os.Stderr, idp)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

func onOff(b bool) string {
	if b {
		return "on"
	}

	return "off"
}
