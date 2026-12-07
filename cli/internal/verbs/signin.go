// signin.go is native sign-in (docs/design/identity-home.md, phase 4):
// `statefs login --directory <url>` signs a person in at the OpenID
// Connect provider the directory advertises, with no other tool
// installed.
//
//	statefs login --directory https://directory.example.com   # a device code (or a browser), once
//	statefs whoami                                            # the account, its organization, its caps
//
// The steps:
//
//  1. GET <directory>/auth/providers (client.Providers): the issuer and
//     the public client id a command-line tool signs in as. The directory
//     reads them from its trust file, so they are the operator's values;
//     this tool carries none. --issuer and --client-id override them.
//  2. The device grant (the default), or PKCE with a browser (--flow
//     pkce_loopback), through pkg/oidcauth. The sign-in (refresh token
//     and last id_token) is stored in
//     ~/.statefs/contexts/<name>/tokens/oidc.json, mode 0600. It is never
//     printed and never written to config.json.
//  3. The organization: the account's only one, --org, or a choice on a
//     terminal (RFC-0031 accounts). A directory without accounts gets the
//     id_token exchange, and its "choose a tenant" answer is the list.
//  4. A tenant context with an oidc auth block. In this tool an oidc
//     context gets its token in process (client.IDTokenSource, no shell).
//     It also keeps id_token_command ("statefs auth id-token --context
//     <name>"), so another reader of config.json finds a credential.
//
// `statefs auth id-token` is that command: one token and a newline on
// stdout, or one line on stderr and exit 3 when a sign-in is needed. It
// never prompts. `statefs auth status` shows the sign-in, never a token.
package verbs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/contexts"
	"github.com/quantumwake/statefs/pkg/oidcauth"
)

// appName is the name pkg/oidcauth shows on the browser page and the
// name an id token command runs from PATH.
const appName = "statefs"

// SignInOptions are added to every sign-in client this tool makes, after
// its own. Tests set an opener or a sign-in prompt callback here; the
// command line never does.
var SignInOptions []oidcauth.Option

// ExitError ends a command with a given exit code. Its message, if any,
// was already written; main prints nothing more.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// oidcFlags are the flags of a native sign-in.
type oidcFlags struct {
	issuer    string
	clientID  string
	flow      string
	org       string
	noBrowser bool
}

// set answers whether any of them was given: a sign-in was asked for.
func (f oidcFlags) set() bool {
	return f.issuer != "" || f.clientID != "" || f.flow != "" || f.org != "" || f.noBrowser
}

// signInConfig is the oidcauth config a context's auth block names.
func signInConfig(a *contexts.Auth) oidcauth.Config {
	return oidcauth.Config{
		Issuer: a.Issuer, ClientID: a.ClientID, Scopes: a.Scopes,
		Flow: oidcauth.Flow(a.Flow), RedirectPort: a.RedirectPort,
	}
}

// signInClient is the sign-in of the oidc context name.
func signInClient(name string, x contexts.Context, opts ...oidcauth.Option) (*oidcauth.Client, error) {
	if !x.OIDC() {
		return nil, fmt.Errorf("context %s does not sign in at an identity provider", name)
	}

	return newSignInClient(signInConfig(x.Auth), contexts.ContextDir(name), opts...)
}

// newSignInClient makes a sign-in client over stateDir with this tool's
// name and the test options.
func newSignInClient(cfg oidcauth.Config, stateDir string, opts ...oidcauth.Option) (*oidcauth.Client, error) {
	all := append([]oidcauth.Option{oidcauth.WithAppName(appName)}, opts...)
	all = append(all, SignInOptions...)
	return oidcauth.New(cfg, stateDir, all...)
}

// loginHint is the command that signs the context name in again.
func loginHint(name string, x contexts.Context) string {
	return fmt.Sprintf("%s login --directory %s --name %s", appName, x.Directory, shellWord(name))
}

// shellWord quotes s for a shell only when it needs it.
func shellWord(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:@") == "" {
		return s
	}

	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// contextSignIn is an oidc context's token source for the client
// (client.IDTokenSource). It makes the sign-in client on first use, so a
// verb that never exchanges never reads the token store. It never
// prompts and never opens a browser.
type contextSignIn struct {
	name string
	x    contexts.Context
}

// IDToken answers a current id_token, refreshing it when it is stale.
func (s contextSignIn) IDToken(ctx context.Context) (string, error) {
	c, err := signInClient(s.name, s.x, oidcauth.WithPrompt(io.Discard), oidcauth.WithOpener(refuseBrowser))
	if err != nil {
		return "", err
	}

	token, err := c.IDToken(ctx)
	if errors.Is(err, oidcauth.ErrSignInRequired) {
		return "", fmt.Errorf("%w; run: %s", err, loginHint(s.name, s.x))
	}

	return token, err
}

// CacheKey names the sign-in for the ticket cache: the issuer, the client
// and the context's state directory. It holds no token.
func (s contextSignIn) CacheKey() string {
	return "oidc\x00" + s.x.Auth.Issuer + "\x00" + s.x.Auth.ClientID + "\x00" + contexts.ContextDir(s.name)
}

// refuseBrowser is the opener of a path that must never sign in.
func refuseBrowser(string) error { return errors.New("this command never opens a browser") }

// loginOIDC is `statefs login --directory <url>`: native sign-in (file
// doc). name "" names the context after the person.
func loginOIDC(cmd *cobra.Command, cfg *contexts.Config, directory, name string, f oidcFlags) error {
	if directory == "" {
		return ErrNoDirectory
	}

	Conn.Directory = directory
	Conn.Credentials = client.Credentials{}
	oc, err := signInSettings(cmd.Context(), f)
	if err != nil {
		return err
	}

	stateDir, final, err := signInDir(name)
	if err != nil {
		return err
	}

	opts := []oidcauth.Option{oidcauth.WithPrompt(cmd.ErrOrStderr())}
	if f.noBrowser {
		opts = append(opts, oidcauth.WithOpener(func(string) error { return errors.New("--no-browser") }))
	}

	sc, err := newSignInClient(oc, stateDir, opts...)
	if err != nil {
		dropStaging(stateDir, final)
		return err
	}

	id, err := sc.Login(cmd.Context())
	if err != nil {
		dropStaging(stateDir, final)
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "signed in to %s as %s\n", id.Issuer, id.Subject)
	Conn.Credentials = client.Credentials{IDTokenSource: sc}
	seat, err := settleOrg(cmd, f.org)
	if err != nil {
		forgetSignIn(cmd.Context(), sc, stateDir, final)
		return err
	}

	if name == "" {
		name = contexts.ContextName(contexts.Installation(directory), seat.who(id.Subject))
	}

	if !final {
		if err := placeSignIn(cmd.Context(), stateDir, name); err != nil {
			forgetSignIn(cmd.Context(), sc, stateDir, final)
			return err
		}
	}

	x := contexts.Context{
		Kind: contexts.KindTenant, Directory: directory, Tenant: seat.tenant,
		Auth:           &contexts.Auth{Kind: contexts.AuthOIDC, Issuer: oc.Issuer, ClientID: oc.ClientID, Scopes: oc.Scopes, Flow: string(oc.Flow), RedirectPort: oc.RedirectPort},
		IDTokenCommand: oidcauth.IDTokenCommand(appName, selfPath(), "auth", "id-token", "--context", name),
		Ingress:        Conn.Ingress, Domain: Conn.Domain,
	}
	cfg.Set(name, x)
	if err := cfg.Use(name); err != nil {
		return err
	}

	if err := cfg.Save(); err != nil {
		return err
	}

	seat.print(cmd.OutOrStdout(), name, directory)
	return nil
}

// signInSettings answers the provider to sign in at: --issuer and
// --client-id when both are given, else the directory's advertised one,
// with either flag overriding its part. The flow is --flow, else the
// device grant: a provider a directory advertises is a shared client, and
// the device grant needs no registered redirect.
func signInSettings(ctx context.Context, f oidcFlags) (oidcauth.Config, error) {
	cfg := oidcauth.Config{Issuer: f.issuer, ClientID: f.clientID, Flow: oidcauth.Flow(f.flow)}
	if cfg.Flow == "" {
		cfg.Flow = oidcauth.FlowDevice
	}

	if cfg.Issuer != "" && cfg.ClientID != "" {
		return cfg, cfg.Validate()
	}

	list, err := Client().Providers(ctx)
	if errors.Is(err, client.ErrNoProvidersRoute) {
		return cfg, fmt.Errorf("%s: %w; pass --issuer and --client-id", Conn.Directory, err)
	}

	if err != nil {
		return cfg, err
	}

	p, err := client.PickProvider(list, f.issuer)
	if errors.Is(err, client.ErrNoProvider) {
		return cfg, fmt.Errorf("%s lists no sign-in provider: its operator gives an issuer a public client (the trust file's \"public\" block), or pass --issuer and --client-id", Conn.Directory)
	}

	if err != nil {
		return cfg, fmt.Errorf("%s: %w (--issuer)", Conn.Directory, err)
	}

	cfg.Issuer = p.Issuer
	if cfg.ClientID == "" {
		cfg.ClientID = p.ClientID
	}

	cfg.Scopes = p.Scopes()
	return cfg, cfg.Validate()
}

// signInDir answers where the sign-in is stored while it runs. With a
// name, it is that context's directory (final = true). Without one, the
// name comes from the person, so the sign-in starts in a new directory
// beside the contexts and moves when the name is known.
func signInDir(name string) (dir string, final bool, err error) {
	if name != "" {
		return contexts.ContextDir(name), true, nil
	}

	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", false, err
	}

	dir = filepath.Join(contexts.Home(), "contexts", ".signin-"+hex.EncodeToString(b))
	return dir, false, os.MkdirAll(dir, 0o700)
}

// placeSignIn moves a finished sign-in's tokens/ from the staging
// directory dir into the context name's directory, then removes dir. A
// sign-in already there (the same person signing in again) is signed out
// first, best effort, then replaced. Nothing else in the context's
// directory is touched.
func placeSignIn(ctx context.Context, dir, name string) error {
	dest := contexts.ContextDir(name)
	if cfg, err := contexts.Load(); err == nil {
		if old, ok := cfg.Contexts[name]; ok && old.OIDC() {
			if c, err := signInClient(name, old, oidcauth.WithPrompt(io.Discard)); err == nil {
				_, _ = c.Logout(ctx)
			}
		}
	}

	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}

	if err := os.RemoveAll(filepath.Join(dest, "tokens")); err != nil {
		return err
	}

	if err := os.Rename(filepath.Join(dir, "tokens"), filepath.Join(dest, "tokens")); err != nil {
		return err
	}

	return os.RemoveAll(dir)
}

// forgetSignIn signs out a sign-in that did not become a context, so no
// refresh token is left behind with nothing pointing at it.
func forgetSignIn(ctx context.Context, c *oidcauth.Client, dir string, final bool) {
	_, _ = c.Logout(context.WithoutCancel(ctx))
	dropStaging(dir, final)
}

// dropStaging removes a staging directory. A context's own directory
// (final) is left: the sign-in in it is already cleared, and it may hold
// more than the sign-in.
func dropStaging(dir string, final bool) {
	if final {
		return
	}

	os.RemoveAll(dir)
}

// selfPath is this executable's path, for the id token command; "" when
// it cannot be read (the command then runs statefs from PATH).
func selfPath() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}

	return p
}

// seat is what settling the organization found.
type seat struct {
	tenant  string // "" = no organization yet
	sub     string // the acting identity in tenant
	caps    []string
	account client.Account
	note    string // what to tell the person when there is no seat
}

// who names the person for a context name: the acting identity, else the
// account's username or email, else the provider's subject.
func (s seat) who(subject string) string {
	for _, v := range []string{s.sub, s.account.Username, s.account.Email} {
		if v != "" {
			return v
		}
	}

	return subject
}

func (s seat) print(w io.Writer, name, directory string) {
	if s.tenant == "" {
		fmt.Fprintf(w, "context %s (current) → %s, in no organization yet\n%s", name, directory, s.note)
		return
	}

	fmt.Fprintf(w, "context %s (current) → %s as %s in %s (caps %s)\nthe sign-in is stored in %s, mode 0600; no token is printed\n",
		name, directory, s.sub, s.tenant, strings.Join(s.caps, ","), filepath.Join(contexts.ContextDir(name), "tokens"))
}

// settleOrg chooses the organization a fresh sign-in acts in and proves
// it with one exchange. asked is --org. Conn.Credentials holds the
// sign-in.
func settleOrg(cmd *cobra.Command, asked string) (seat, error) {
	ctx := cmd.Context()
	acct, err := Client().EnsureAccount(ctx)
	if client.DirectoryCode(err) == "signup_closed" && client.DirectorySignup(err) == "invite" {
		return seat{note: "sign-up on this directory is by invitation: run `" + appName + " org join <invitation link or code>`\n"}, nil
	}

	if accountless(err) {
		return settleWithoutAccounts(cmd, asked)
	}

	if err != nil {
		return seat{}, fmt.Errorf("signed in, but the directory %s did not answer for the account: %w", Conn.Directory, err)
	}

	orgs := acct.Orgs()
	slug, pick, err := client.PickOrg(client.Slugs(orgs), asked, "")
	if err != nil {
		return seat{}, err
	}

	switch pick {
	case client.PickNone:
		return seat{account: acct, note: noOrgNote(acct)}, nil
	case client.PickAsk:
		if slug, err = askOrg(orgs); err != nil {
			return seat{}, err
		}
	}

	s, err := proveSeat(ctx, slug)
	s.account = acct
	return s, err
}

// accountless reports an answer meaning "no account path here": the
// directory has no account routes, or the issuer keys no accounts and its
// sign-up is closed. The id_token exchange is then the whole story.
func accountless(err error) bool {
	return errors.Is(err, client.ErrNoAccounts) || client.DirectoryCode(err) == "signup_closed"
}

// settleWithoutAccounts exchanges with --org (or no tenant); when the
// identity holds several seats and none is named, it chooses among the
// ones the directory lists.
func settleWithoutAccounts(cmd *cobra.Command, asked string) (seat, error) {
	ctx := cmd.Context()
	if asked != "" {
		return proveSeat(ctx, asked)
	}

	s, err := proveSeat(ctx, "")
	if err == nil {
		return s, nil
	}

	tenants := client.ChooseTenants(err)
	if len(tenants) == 0 {
		return seat{}, err
	}

	orgs := make([]client.Org, 0, len(tenants))
	for _, t := range tenants {
		orgs = append(orgs, client.Org{Slug: t, Mapped: true})
	}

	slug, err := askOrg(orgs)
	if err != nil {
		return seat{}, err
	}

	return proveSeat(ctx, slug)
}

// proveSeat exchanges the sign-in once in tenant ("" = the directory's
// choice) and answers the seat it opened.
func proveSeat(ctx context.Context, tenant string) (seat, error) {
	Conn.Credentials.Tenant = tenant
	w, err := Client().Whoami(ctx)
	if err != nil {
		if tenant == "" {
			return seat{}, err
		}

		return seat{}, fmt.Errorf("the directory %s did not let this sign-in act in %s: %w", Conn.Directory, tenant, err)
	}

	caps, _ := w.Claims["caps"].([]any)
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		out = append(out, fmt.Sprint(c))
	}

	return seat{tenant: w.Tenant, sub: fmt.Sprint(w.Claims["sub"]), caps: out}, nil
}

// askOrg asks which of several organizations to use, on a terminal only;
// with nobody to ask it says how to name one.
func askOrg(orgs []client.Org) (string, error) {
	slugs := client.Slugs(orgs)
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", fmt.Errorf("this account is in several organizations (%s): choose one with --org <slug>", strings.Join(slugs, ", "))
	}

	labels := make([]string, 0, len(orgs))
	for _, o := range orgs {
		labels = append(labels, orgLabel(o))
	}

	return pickOne("organization", labels, slugs)
}

// orgLabel is an organization in one line: slug, name, role.
func orgLabel(o client.Org) string {
	label := o.Slug
	if o.DisplayName != "" && o.DisplayName != o.Slug {
		label += "  (" + o.DisplayName + ")"
	}

	switch {
	case o.Mapped:
		return label + "  through the identity provider"
	case o.IsAdmin:
		return label + "  admin"
	}

	return label + "  member"
}

// noOrgNote says how a signed-in account with no organization gets one.
func noOrgNote(acct client.Account) string {
	var b strings.Builder
	b.WriteString("this account is in no organization yet. To get one:\n")
	if console := consoleURL(Conn.Directory); console != "" {
		fmt.Fprintf(&b, "  - create or join one in the console: %s\n", console)
	}

	if acct.CanCreate {
		fmt.Fprintf(&b, "  - create one here (you become its admin): %s org create \"<name>\"\n", appName)
	}

	fmt.Fprintf(&b, "  - redeem an invitation an admin sent you: %s org join <invitation link or code>\n", appName)
	return b.String()
}

// consoleURL is the console beside a directory, by the convention
// directory.<domain> → home.<domain>; "" when it does not follow it.
func consoleURL(directory string) string {
	scheme, rest, ok := strings.Cut(directory, "://")
	if !ok {
		return ""
	}

	host, ok := strings.CutPrefix(rest, "directory.")
	if !ok {
		return ""
	}

	return scheme + "://home." + strings.TrimRight(host, "/")
}

// NewAuthCmd is `statefs auth id-token|status`: the sign-in of an oidc
// context.
func NewAuthCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "auth", Short: "The identity provider sign-in of an oidc context"}
	cmd.AddCommand(&cobra.Command{
		Use:   "id-token",
		Short: "Print one current id_token for the context (exit 3: sign in again). Never prompts",
		Long: "Print one current OpenID Connect id_token and a newline, refreshing it when it is about to expire.\n" +
			"With no usable sign-in, print one line on stderr and exit 3. It never prompts and never opens a browser.\n" +
			"Other tools run it as their id token command; this tool gets the token in process.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return authIDToken(cmd)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show the context's auth kind and sign-in state (never a token)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return authStatus(cmd)
		},
	})

	return cmd
}

// authIDToken is `statefs auth id-token`: oidcauth.RunIDToken over the
// resolved context, with its exit code.
func authIDToken(cmd *cobra.Command) error {
	stderr := cmd.ErrOrStderr()
	name, x, err := contexts.Resolve(Conn.Context, contexts.KindTenant)
	if err != nil {
		fmt.Fprintln(stderr, appName+" auth id-token:", err)
		return &ExitError{Code: oidcauth.ExitFailure}
	}

	if !x.OIDC() {
		fmt.Fprintf(stderr, "%s auth id-token: context %s does not sign in at an identity provider\n", appName, name)
		return &ExitError{Code: oidcauth.ExitFailure}
	}

	c, err := signInClient(name, x, oidcauth.WithPrompt(io.Discard), oidcauth.WithOpener(refuseBrowser))
	if err != nil {
		fmt.Fprintln(stderr, appName+" auth id-token:", err)
		return &ExitError{Code: oidcauth.ExitFailure}
	}

	if code := oidcauth.RunIDToken(cmd.Context(), c, cmd.OutOrStdout(), stderr, loginHint(name, x)); code != oidcauth.ExitOK {
		return &ExitError{Code: code}
	}

	return nil
}

// authStatus is `statefs auth status`.
func authStatus(cmd *cobra.Command) error {
	w := cmd.OutOrStdout()
	name, x, err := contexts.Resolve(Conn.Context, contexts.KindTenant)
	if err != nil {
		return err
	}

	fmt.Fprintf(w, "context:    %s\ndirectory:  %s\ntenant:     %s\nauth:       %s\n", name, x.Directory, noneIfEmpty(x.Tenant), authKind(x))
	if !x.OIDC() {
		return nil
	}

	c, err := signInClient(name, x, oidcauth.WithPrompt(io.Discard), oidcauth.WithOpener(refuseBrowser))
	if err != nil {
		return err
	}

	cfg := c.Config()
	fmt.Fprintf(w, "issuer:     %s\nclient_id:  %s\nflow:       %s\n", cfg.Issuer, cfg.ClientID, noneIfEmpty(string(cfg.Flow)))
	st, err := c.Status()
	switch {
	case err != nil:
		fmt.Fprintf(w, "signed in:  unreadable (%v)\n", err)
	case !st.SignedIn:
		fmt.Fprintf(w, "signed in:  no (run: %s)\n", loginHint(name, x))
	default:
		until := "id_token until "
		if time.Until(st.Expiry) <= 0 {
			until = "id_token expired "
		}

		fmt.Fprintf(w, "signed in:  yes, subject %s, %s%s, refresh %s\n", st.Subject, until, st.Expiry.Local().Format(time.RFC3339), yesNo(st.CanRefresh))
	}

	return nil
}

// authKind names how a context signs in (design section 4, rule 1).
func authKind(x contexts.Context) string {
	switch {
	case x.Auth != nil:
		return x.Auth.Kind
	case x.Identity != "":
		return "keypair"
	case x.IDTokenCommand != "":
		return "command"
	case x.APIKey != "":
		return "api_key"
	case x.BasicAuth != nil:
		return "basic"
	case x.Surface != nil:
		return "kube"
	}

	return "none"
}

func noneIfEmpty(s string) string {
	if s == "" {
		return "(none)"
	}

	return s
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}

	return "no"
}

// logoutOIDC signs an oidc context out: it revokes the refresh token at
// the provider when the provider offers revocation, deletes the token
// store and the context's directory, and forgets the context.
func logoutOIDC(cmd *cobra.Command, cfg *contexts.Config, name string, x contexts.Context) error {
	c, err := signInClient(name, x, oidcauth.WithPrompt(io.Discard), oidcauth.WithOpener(refuseBrowser))
	if err != nil {
		return err
	}

	revokeErr, err := c.Logout(cmd.Context())
	if err != nil {
		return err
	}

	if err := os.RemoveAll(contexts.ContextDir(name)); err != nil {
		return err
	}

	_ = cfg.Remove(name)
	if err := cfg.Save(); err != nil {
		return err
	}

	if revokeErr != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "signed out of %s locally; the provider did not confirm revocation (%v)\nforgot %s\n", x.Auth.Issuer, revokeErr, name)
		return nil
	}

	fmt.Fprintf(cmd.OutOrStdout(), "signed out of %s (the refresh token is revoked where the provider offers revocation)\nforgot %s\n", x.Auth.Issuer, name)
	return nil
}
