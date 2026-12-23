// Context verbs (RFC-0014): login, context, whoami, logout — how a tool
// comes to hold a seat. Shared by the two tools: statefs registers them
// for tenant contexts, statefs-admin for its two operator doors (console
// and kube surface). The context file and its kinds are the same for both.
package verbs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/contexts"
	"github.com/quantumwake/statefs/pkg/identityfile"
)

// NewContextCmd manages the context file: list, use, rm, current. kinds
// are the context kinds the calling tool acts with; list marks the rest,
// use refuses them.
func NewContextCmd(kinds ...contexts.Kind) *cobra.Command {
	cmd := &cobra.Command{Use: "context", Short: "Contexts: which installation, as whom (" + contexts.Path() + ")"}

	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List contexts: door (tenant, console, kube), installation, credential; * marks the current one",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := contexts.Load()
			if err != nil {
				return err
			}

			if len(cfg.Contexts) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "no contexts yet — run `%s login --help`\n", cmd.Root().Name())
				return nil
			}

			for _, n := range cfg.Names() {
				x := cfg.Contexts[n]
				mark := " "
				if n == cfg.Current {
					mark = "*"
				}

				usable := ""
				if !anyKind(kinds, x.Kind) {
					usable = "  (not for " + cmd.Root().Name() + ")"
				}

				fmt.Fprintf(cmd.OutOrStdout(), "%s %-40s %-8s %s%s\n", mark, n, doorLabel(x.Kind), describe(x), usable)
			}

			return nil
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "use [name]",
		Short: "Make a context current (no name: choose from a list)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := contexts.Load()
			if err != nil {
				return err
			}

			name := ""
			if len(args) == 1 {
				name = args[0]
			}

			if name == "" {
				var names []string
				for _, n := range cfg.Names() {
					if anyKind(kinds, cfg.Contexts[n].Kind) {
						names = append(names, n)
					}
				}

				if len(names) == 0 {
					return fmt.Errorf("no %s contexts yet — run `%s login --help`", kindList(kinds), cmd.Root().Name())
				}

				labels := make([]string, 0, len(names))
				for _, n := range names {
					x := cfg.Contexts[n]
					mark := "  "
					if n == cfg.Current {
						mark = "* "
					}

					labels = append(labels, fmt.Sprintf("%s%-36s %-8s %s", mark, n, doorLabel(x.Kind), describe(x)))
				}

				if name, err = pickOne("context", labels, names); err != nil {
					return err
				}
			}

			if x, ok := cfg.Contexts[name]; ok && !anyKind(kinds, x.Kind) {
				return fmt.Errorf("context %q is a %s context; %s uses %s contexts", name, x.Kind, cmd.Root().Name(), kindList(kinds))
			}

			if err := cfg.Use(name); err != nil {
				return err
			}

			if err := cfg.Save(); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "current context: %s\n", name)
			return nil
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "rm <name>",
		Short: "Forget a context (server-side credentials are untouched)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := contexts.Load()
			if err != nil {
				return err
			}

			if err := cfg.Remove(args[0]); err != nil {
				return err
			}

			return cfg.Save()
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "current",
		Short: "Print the context this tool would act as",
		RunE: func(cmd *cobra.Command, _ []string) error {
			name, x, err := contexts.Resolve(Conn.Context, "")
			if err != nil {
				return err
			}

			if !anyKind(kinds, x.Kind) {
				return fmt.Errorf("context %q is a %s context; %s uses %s contexts", name, x.Kind, cmd.Root().Name(), kindList(kinds))
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  %s\n", name, doorLabel(x.Kind), describe(x))
			return nil
		},
	})

	return cmd
}

// anyKind answers whether k is one of kinds (no kinds: any).
func anyKind(kinds []contexts.Kind, k contexts.Kind) bool {
	if len(kinds) == 0 {
		return true
	}

	for _, want := range kinds {
		if want == k {
			return true
		}
	}

	return false
}

// kindList renders kinds as "tenant" or "cluster or surface".
func kindList(kinds []contexts.Kind) string {
	words := make([]string, 0, len(kinds))
	for _, k := range kinds {
		words = append(words, string(k))
	}

	return strings.Join(words, " or ")
}

// doorLabel names what a context opens, in the words the help uses: a
// tenant seat, or statefs-admin's console or kube door.
func doorLabel(k contexts.Kind) string {
	switch k {
	case contexts.KindCluster:
		return "console"
	case contexts.KindSurface:
		return "kube"
	}

	return string(k)
}

// describe renders a context's non-secret fields on one line: the
// installation's URL first, then the credential or the kube surface (its
// kube context, namespace and kubeconfig file).
func describe(x contexts.Context) string {
	var parts []string
	if x.Directory != "" {
		parts = append(parts, x.Directory)
	}
	if x.Tenant != "" {
		parts = append(parts, "tenant "+x.Tenant)
	}

	switch {
	case x.Identity != "":
		parts = append(parts, "identity "+x.Identity)
	case x.APIKey != "":
		parts = append(parts, "api key")
	case x.OIDC():
		parts = append(parts, "signs in at "+x.Auth.Issuer)
	case x.IDTokenCommand != "":
		parts = append(parts, "id token command")
	case x.BasicAuth != nil:
		parts = append(parts, "basic auth "+x.BasicAuth.User)
	case x.Surface != nil:
		parts = append(parts, x.Surface.Kind+" "+x.Surface.KubeContext+"/"+x.Surface.Namespace, "kubeconfig "+kubeconfigWord(x.Surface.Kubeconfig))
	}

	return strings.Join(parts, " · ")
}

// NewWhoamiCmd answers the seat a tenant context opens, by exchanging
// once.
func NewWhoamiCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "whoami",
		Short: "Show the identity, tenant, and capabilities this context acts with",
		RunE: func(cmd *cobra.Command, _ []string) error {
			w, err := Client().Whoami(cmd.Context())
			if err != nil {
				return err
			}

			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(w)
			}

			caps, _ := w.Claims["caps"].([]any)
			fmt.Fprintf(cmd.OutOrStdout(), "context:   %s\ndirectory: %s\nidentity:  %v (%v)\ntenant:    %s  admin=%v\ncaps:      %s\nseats:     %s\n",
				orFlags(Conn.Context), Conn.Directory, w.Claims["sub"], w.Claims["kind"], w.Tenant, w.Claims["is_admin"],
				joinAny(caps), strings.Join(w.Memberships, ", "))
			return nil
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "JSON output")
	return cmd
}

func orFlags(s string) string {
	if s == "" {
		return "(flags)"
	}

	return s
}

func joinAny(vs []any) string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, fmt.Sprint(v))
	}

	sort.Strings(out)
	return strings.Join(out, ",")
}

// NewLoginCmd (tenant): obtain a seat and record it as a context.
//
//	login <enrollment-url>        new identity: keygen + enroll in one step
//	                              (an INVITATION url — token in_… — instead
//	                              has the directory CREATE the identity, so
//	                              no --username is needed)
//	login --identity <file>       an existing identity file
//	login --api-key               an api key (prompted)
//	login --id-token-command <c>  a command that prints an OIDC id_token;
//	                              it runs on every exchange (sign-in tools)
//	login --directory <url>       sign in at the identity provider the
//	                              directory advertises (signin.go)
//	login --password --username u a password, used ONCE: a keypair is
//	                              registered and the password discarded
func NewLoginCmd() *cobra.Command {
	var (
		identity  string
		idCommand string
		useKey    bool
		usePass   bool
		username  string
		tenant    string
		label     string
		caps      string
		name      string
		directory string
		plain     bool
		pf        passphraseFlags
		of        oidcFlags
	)

	cmd := &cobra.Command{
		Use:   "login [enrollment-url]",
		Short: "Obtain a tenant seat and record it as a context (no arguments: " + contexts.LegacyIdentityPath() + ")",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := contexts.Load()
			if err != nil {
				return err
			}

			if directory == "" {
				directory = Conn.Directory
			}

			named := directory // by --directory, before any default
			if directory == "" {
				directory = DefaultDirectory()
			}

			var capList []string
			if caps != "" {
				capList = strings.Split(caps, ",")
			}

			// An id token command is a credential of its own; it is checked
			// first, so it is never combined with another one by accident.
			if cmd.Flags().Changed("id-token-command") {
				return loginIDTokenCommand(cmd, &cfg, idCommand, directory, tenant, name, len(args) > 0 || identity != "" || useKey || usePass)
			}

			// No other credential: native sign-in when a directory was
			// named or a sign-in flag given; plain `login` keeps the legacy
			// single identity file when there is one, and signs in at the
			// default directory when there is not.
			if len(args) == 0 && identity == "" && !useKey && !usePass {
				_, legacyErr := os.Stat(contexts.LegacyIdentityPath())
				if cmd.Flags().Changed("directory") || of.set() || (legacyErr != nil && directory != "") {
					return loginOIDC(cmd, &cfg, directory, name, of)
				}

				if legacyErr == nil {
					identity = contexts.LegacyIdentityPath()
				}
			}

			if of.set() {
				return fmt.Errorf("--issuer, --client-id, --flow, --org and --no-browser belong to a sign-in at an identity provider; do not combine them with another credential")
			}

			switch {
			case len(args) == 1:
				if !strings.Contains(args[0], "://") {
					return fmt.Errorf("%q is not an enrollment URL — for an identity file use --identity %s", args[0], args[0])
				}

				// One argument, two token kinds: an INVITATION (`in_…`)
				// creates the identity here and now, so it needs no
				// --username; a member-bound `en_` token registers a key on
				// an identity someone already named. The prefix decides.
				dir, token, err := parseEnrollURL(args[0])
				if err != nil {
					return err
				}

				if err := sameAsNamed(named, dir); err != nil {
					return err
				}

				if err := refuseClearText(dir, plain); err != nil {
					return err
				}

				if strings.HasPrefix(token, invitationTokenPrefix) {
					return loginInvitation(cmd, &cfg, dir, token, username, label, capList, tenant, name, pf)
				}

				return loginEnroll(cmd, &cfg, dir, token, username, label, capList, tenant, name, pf)
			case identity != "":
				return loginIdentity(cmd, &cfg, identity, named, tenant, name)
			case directory == "" && (useKey || usePass):
				return ErrNoDirectory
			case useKey:
				return loginAPIKey(cmd, &cfg, directory, tenant, name)
			case usePass:
				return loginPassword(cmd, &cfg, directory, username, tenant, label, capList, name)
			}

			return fmt.Errorf("give --directory <url> to sign in, an enrollment URL, or one of --identity <file> | --api-key | --password | --id-token-command <cmd>")
		},
	}

	cmd.Flags().StringVar(&identity, "identity", "", "an existing identity file (login with no arguments uses "+contexts.LegacyIdentityPath()+")")
	cmd.Flags().BoolVar(&useKey, "api-key", false, "log in with an api key (prompted, never argv)")
	cmd.Flags().StringVar(&idCommand, "id-token-command", "", "log in with a command that prints an OpenID Connect id_token; it runs on every token exchange (e.g. \"parley --profile <p> auth id-token\")")
	cmd.Flags().BoolVar(&usePass, "password", false, "log in with a password once; a keypair is registered in its place")
	cmd.Flags().StringVar(&username, "username", "", "identity name (enrollment URL: the name to mint the key for; invitation URL: optional, must sit under the invitation's prefix; --password: whose password)")
	cmd.Flags().StringVar(&tenant, "tenant", "", "acting tenant (when the identity holds several seats)")
	cmd.Flags().StringVar(&label, "label", hostname(), "label for a registered key")
	cmd.Flags().StringVar(&caps, "caps", "", "capabilities for a registered key (default read,write)")
	cmd.Flags().StringVar(&name, "name", "", "context name (default <installation>/<username>)")
	cmd.Flags().StringVar(&directory, "directory", "", "directory URL; alone, it signs in at the identity provider the directory advertises (default: the identity file's, else "+DirectoryHint()+")")
	cmd.Flags().StringVar(&of.issuer, "issuer", "", "sign-in: the identity provider's issuer URL (default: the directory's)")
	cmd.Flags().StringVar(&of.clientID, "client-id", "", "sign-in: the public client id, never a secret (default: the directory's)")
	cmd.Flags().StringVar(&of.flow, "flow", "", "sign-in: device (a code typed in any browser; the default) or pkce_loopback (this machine's browser)")
	cmd.Flags().StringVar(&of.org, "org", "", "sign-in: the organization (tenant slug) to act in when the account holds several")
	cmd.Flags().BoolVar(&of.noBrowser, "no-browser", false, "sign-in: print the link instead of opening a browser (flow pkce_loopback)")
	cmd.Flags().BoolVar(&plain, allowHTTPFlag, false, allowHTTPHelp)
	cmd.Flags().StringVar(&pf.file, "passphrase-file", "", "read the enrollment passphrase from a file (scripts; or set "+enrollPassphraseEnv+"). On a TTY you are prompted when the URL needs one")
	return cmd
}

// loginEnroll: keygen + enroll from an enrollment URL, then a context.
func loginEnroll(cmd *cobra.Command, cfg *contexts.Config, directory, token, username, label string, caps []string, tenant, name string, pf passphraseFlags) error {
	Conn.Directory = directory
	if username == "" {
		return fmt.Errorf("--username is required: the identity the minted key will prove")
	}

	inst := contexts.Installation(directory)
	rel := contexts.IdentityPath(inst, username)
	path := contexts.Context{Identity: rel}.IdentityFile()
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s exists — `login --identity %s` to reuse it, or remove it first", path, path)
	}

	f, err := identityfile.Generate(username)
	if err != nil {
		return err
	}

	out, err := redeemWithPassphrase(cmd, client.Redemption{
		Token: token, PublicKey: f.PublicKey, Alg: f.Alg, Label: label, Caps: caps,
	}, pf)
	if err != nil {
		return err
	}

	rec, _ := out["authenticator"].(map[string]any)
	f.Directory = directory
	if err := identityfile.Write(path, f); err != nil {
		return fmt.Errorf("enrolled, but could not write %s: %w", path, err)
	}

	if name == "" {
		name = contexts.ContextName(inst, username)
	}

	cfg.Set(name, contexts.Context{Kind: contexts.KindTenant, Directory: directory, Tenant: tenant, Identity: rel, Ingress: Conn.Ingress, Domain: Conn.Domain})
	if err := cfg.Use(name); err != nil {
		return err
	}

	if err := cfg.Save(); err != nil {
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "enrolled %s · %s · caps %s\ncontext %s (current) → %s\nidentity %s\n", shown(rec["username"]), shown(rec["label"]), shown(rec["caps"]), name, directory, path)
	return nil
}

// invitationTokenPrefix marks a policy-bound enrollment token — the one
// whose redemption CREATES the identity (docs/cluster/ENROLLMENT.md §7).
const invitationTokenPrefix = "in_"

// enrollPassphraseEnv is how a script supplies the §1a second secret; a
// person on a TTY is prompted instead, and never has to put it in argv
// where it would land in shell history and `ps`.
const enrollPassphraseEnv = "STATEFS_ENROLL_PASSPHRASE"

// passphraseFlags are the two non-interactive ways to supply a passphrase.
// Deliberately no --passphrase <value>: argv is not a place for secrets.
type passphraseFlags struct{ file string }

// resolve answers the passphrase to send with a redemption, without
// prompting: the file first (it is explicit), then the environment.
func (p passphraseFlags) resolve() (string, error) {
	if p.file != "" {
		b, err := os.ReadFile(p.file)
		if err != nil {
			return "", fmt.Errorf("--passphrase-file: %w", err)
		}

		return strings.TrimSpace(string(b)), nil
	}

	return strings.TrimSpace(os.Getenv(enrollPassphraseEnv)), nil
}

// redeemWithPassphrase submits a redemption and, if the directory answers
// `passphrase_required`, asks once and retries. The first attempt costs
// nothing: a missing passphrase never spends the token, which is exactly
// why discovering the requirement this way is safe.
func redeemWithPassphrase(cmd *cobra.Command, req client.Redemption, pf passphraseFlags) (map[string]any, error) {
	phrase, err := pf.resolve()
	if err != nil {
		return nil, err
	}

	req.Passphrase = phrase
	out, err := Client().Redeem(cmd.Context(), req)
	if !errors.Is(err, client.ErrPassphraseRequired) {
		return out, err
	}

	if phrase != "" {
		return nil, err // we sent one and it was still refused
	}

	if req.Passphrase, err = askSecret("passphrase for the enrollment at " + Conn.Directory + ": "); err != nil {
		return nil, err
	}

	if req.Passphrase == "" {
		return nil, fmt.Errorf("this URL needs a passphrase (set %s or --passphrase-file for scripts)", enrollPassphraseEnv)
	}

	return Client().Redeem(cmd.Context(), req)
}

// loginInvitation redeems an invitation URL: keygen, prove possession of
// the fresh key, and take the identity the server names for us. No
// --username is required — the invitation's prefix and the key's
// fingerprint decide it — but one may be proposed under that prefix.
func loginInvitation(cmd *cobra.Command, cfg *contexts.Config, directory, token, username, label string, caps []string, tenant, name string, pf passphraseFlags) error {
	Conn.Directory = directory
	f, err := identityfile.Generate(username)
	if err != nil {
		return err
	}

	proof, err := f.InvitationProof(token)
	if err != nil {
		return err
	}

	out, err := redeemWithPassphrase(cmd, client.Redemption{
		Token: token, PublicKey: f.PublicKey, Alg: f.Alg, Label: label,
		Caps: caps, Username: username, Proof: proof,
	}, pf)
	if err != nil {
		return err
	}

	// The server named the principal; the identity file must carry that
	// name or the assertion exchange will not find its key.
	id, _ := out["identity"].(map[string]any)
	f.Username, _ = id["username"].(string)
	if f.Username == "" {
		return fmt.Errorf("redeemed, but the directory named no identity")
	}

	if shown(f.Username) != f.Username { // it names a file and a context
		return fmt.Errorf("redeemed, but %q is not the name of an identity", f.Username)
	}

	inst := contexts.Installation(directory)
	rel := contexts.IdentityPath(inst, f.Username)
	path := contexts.Context{Identity: rel}.IdentityFile()
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s exists — remove it first", path)
	}

	f.Directory = directory
	if err := identityfile.Write(path, f); err != nil {
		return fmt.Errorf("redeemed, but could not write %s: %w", path, err)
	}

	if name == "" {
		name = contexts.ContextName(inst, f.Username)
	}

	cfg.Set(name, contexts.Context{Kind: contexts.KindTenant, Directory: directory, Tenant: tenant, Identity: rel, Ingress: Conn.Ingress, Domain: Conn.Domain})
	if err := cfg.Use(name); err != nil {
		return err
	}

	if err := cfg.Save(); err != nil {
		return err
	}

	m, _ := out["membership"].(map[string]any)
	a, _ := out["authenticator"].(map[string]any)
	fmt.Fprintf(cmd.OutOrStdout(), "invited %s · %s · tenant %s · caps %s\ncontext %s (current) → %s\nidentity %s\n",
		f.Username, shown(id["kind"]), shown(m["tenant"]), shown(a["caps"]), name, directory, path)
	return nil
}

// loginIdentity registers an existing identity file as a context. The key
// is proved to the directory that its file records; a --directory with
// another address is refused, and not ignored.
func loginIdentity(cmd *cobra.Command, cfg *contexts.Config, path, directory, tenant, name string) error {
	f, err := identityfile.Read(path)
	if err != nil {
		return err
	}

	if f.Directory != "" && directory != "" && !sameAddress(f.Directory, directory) {
		return fmt.Errorf("%s is the key of %s, not of --directory %s: leave the flag out, or use a key of that directory; nothing was sent", path, client.Printable(f.Directory), client.Printable(directory))
	}

	if f.Directory != "" {
		directory = f.Directory
	}

	if directory == "" {
		directory = DefaultDirectory()
	}

	if directory == "" {
		return ErrNoDirectory
	}

	Conn.Directory = directory
	Conn.Credentials.KeyFile, Conn.Credentials.Tenant = path, tenant
	w, err := Client().Whoami(cmd.Context())
	if err != nil {
		return err
	}

	if name == "" {
		name = contexts.ContextName(contexts.Installation(directory), f.Username)
	}

	cfg.Set(name, contexts.Context{Kind: contexts.KindTenant, Directory: directory, Tenant: tenant, Identity: path, Ingress: Conn.Ingress, Domain: Conn.Domain})
	if err := cfg.Use(name); err != nil {
		return err
	}

	if err := cfg.Save(); err != nil {
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "context %s (current) → %s as %s in %s\n", name, directory, f.Username, shown(w.Tenant))
	return nil
}

// loginIDTokenCommand records a context whose credential is a command
// that prints an OpenID Connect id_token. The command is the credential:
// the client runs it on every token exchange (client.Credentials
// IDTokenCommand), so a sign-in tool that refreshes its own token keeps a
// long-running process signed in. Login runs it once, through whoami, to
// prove it works and to name the context after the account. No token is
// stored or printed.
func loginIDTokenCommand(cmd *cobra.Command, cfg *contexts.Config, command, directory, tenant, name string, otherCredential bool) error {
	command = strings.TrimSpace(command)
	if command == "" {
		return fmt.Errorf("--id-token-command is empty: give the command that prints an id_token")
	}

	if otherCredential {
		return fmt.Errorf("--id-token-command is one credential; do not combine it with an enrollment URL, --identity, --api-key or --password")
	}

	if directory == "" {
		return ErrNoDirectory
	}

	Conn.Directory = directory
	Conn.Credentials = client.Credentials{IDTokenCommand: command, Tenant: tenant}
	w, err := Client().Whoami(cmd.Context())
	if err != nil {
		return fmt.Errorf("the id token command did not open a seat at %s: %w", directory, err)
	}

	if name == "" {
		name = contexts.ContextName(contexts.Installation(directory), fmt.Sprint(w.Claims["sub"]))
	}

	cfg.Set(name, contexts.Context{Kind: contexts.KindTenant, Directory: directory, Tenant: tenant, IDTokenCommand: command, Ingress: Conn.Ingress, Domain: Conn.Domain})
	if err := cfg.Use(name); err != nil {
		return err
	}

	if err := cfg.Save(); err != nil {
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "context %s (current) → %s as %v in %s\nthe id token command runs on every exchange; no token is stored\n", name, directory, w.Claims["sub"], w.Tenant)
	return nil
}

// loginAPIKey stores a prompted api key as the context's credential.
func loginAPIKey(cmd *cobra.Command, cfg *contexts.Config, directory, tenant, name string) error {
	if directory == "" {
		return fmt.Errorf("--directory is required")
	}

	key, err := promptSecret("api key: ")
	if err != nil {
		return err
	}

	Conn.Directory = directory
	Conn.Credentials.APIKey, Conn.Credentials.Tenant = key, tenant
	w, err := Client().Whoami(cmd.Context())
	if err != nil {
		return err
	}

	if name == "" {
		name = contexts.ContextName(contexts.Installation(directory), fmt.Sprint(w.Claims["sub"]))
	}

	cfg.Set(name, contexts.Context{Kind: contexts.KindTenant, Directory: directory, Tenant: tenant, APIKey: key, Ingress: Conn.Ingress, Domain: Conn.Domain})
	if err := cfg.Use(name); err != nil {
		return err
	}

	if err := cfg.Save(); err != nil {
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "context %s (current) → %s as %v in %s (api key stored in %s, mode 0600)\n", name, directory, w.Claims["sub"], w.Tenant, contexts.Path())
	return nil
}

// loginPassword exchanges a password ONCE, registers a fresh keypair on
// the identity, and records the keypair — never the password.
func loginPassword(cmd *cobra.Command, cfg *contexts.Config, directory, username, tenant, label string, caps []string, name string) error {
	if directory == "" || username == "" {
		return fmt.Errorf("--directory and --username are required")
	}

	pass, err := promptSecret("password for " + username + ": ")
	if err != nil {
		return err
	}

	inst := contexts.Installation(directory)
	rel := contexts.IdentityPath(inst, username)
	path := contexts.Context{Identity: rel}.IdentityFile()
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s exists — `login --identity %s` to reuse it, or remove it first", path, path)
	}

	Conn.Directory = directory
	Conn.Credentials = client.Credentials{Username: username, Password: pass, Tenant: tenant}
	f, err := identityfile.Generate(username)
	if err != nil {
		return err
	}

	if _, err := Client().RegisterPublicKey(cmd.Context(), "", f.PublicKey, f.Alg, label, caps); err != nil {
		return err
	}

	f.Directory = directory
	if err := identityfile.Write(path, f); err != nil {
		return fmt.Errorf("key registered, but could not write %s: %w", path, err)
	}

	if name == "" {
		name = contexts.ContextName(inst, username)
	}

	cfg.Set(name, contexts.Context{Kind: contexts.KindTenant, Directory: directory, Tenant: tenant, Identity: rel, Ingress: Conn.Ingress, Domain: Conn.Domain})
	if err := cfg.Use(name); err != nil {
		return err
	}

	if err := cfg.Save(); err != nil {
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "registered key %q on %s; the password was not stored\ncontext %s (current) → %s\nidentity %s\n", label, username, name, directory, path)
	return nil
}

// NewLogoutCmd forgets a context and its local credential.
func NewLogoutCmd() *cobra.Command {
	var keepFile bool
	cmd := &cobra.Command{
		Use:   "logout [name]",
		Short: "Forget a context (default: the current one) and delete its identity file, or sign it out at its identity provider",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := contexts.Load()
			if err != nil {
				return err
			}

			name := cfg.Current
			if len(args) == 1 {
				name = args[0]
			}

			x, ok := cfg.Contexts[name]
			if !ok {
				return fmt.Errorf("no context %q", name)
			}

			if x.OIDC() {
				return logoutOIDC(cmd, &cfg, name, x)
			}

			if x.Identity != "" && !keepFile {
				if err := os.Remove(x.IdentityFile()); err != nil && !os.IsNotExist(err) {
					return err
				}
			}

			_ = cfg.Remove(name)
			if err := cfg.Save(); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "forgot %s (the server-side key stays until revoked in the console)\n", name)
			return nil
		},
	}

	cmd.Flags().BoolVar(&keepFile, "keep-identity", false, "keep the identity file on disk")
	return cmd
}

// promptHidden reads a secret from the terminal without echo, or from
// stdin when piped.
// askSecret asks a person for a secret; a test puts its own in its place.
var askSecret = promptSecret

func promptSecret(prompt string) (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, prompt)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}

		return strings.TrimSpace(string(b)), nil
	}

	line, err := stdin.ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("no value on stdin")
	}

	return strings.TrimSpace(line), nil
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "cli"
	}

	return "cli@" + h
}
