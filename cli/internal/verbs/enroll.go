// enroll: register this machine's public key on an identity with a
// single-use enrollment token (RFC-0011 §12.3, docs/cluster/ENROLLMENT.md).
// Pairs with keygen: the private key stays in the identity file; only the
// public half travels, and the token — not a bearer — is the proof.
//
// The console hands out an ENROLLMENT URL naming the installation and the
// token (https://directory.example.com/enroll#en_…); one string is all a
// host needs. A bare token still works with --directory.
package verbs

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/net/idna"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/contexts"
	"github.com/quantumwake/statefs/pkg/identityfile"
)

func NewEnrollCmd() *cobra.Command {
	var (
		token    string
		identity string
		label    string
		caps     string
		plain    bool
		pf       passphraseFlags
	)

	cmd := &cobra.Command{
		Use:   "enroll [enrollment-url | token]",
		Short: "Register the identity file's public key with a single-use enrollment URL or token",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				token = args[0]
			}

			if token == "" {
				return fmt.Errorf("an enrollment URL or token is required (an admin mints it: console → member → enrollment token)")
			}

			directory, token, err := enrollDirectory(token, plain)
			if err != nil {
				return err
			}

			if identity == "" {
				identity = contexts.LegacyIdentityPath()
			}

			f, err := identityfile.Read(identity)
			if err != nil {
				return fmt.Errorf("identity file: %w (run `statefs keygen --username <you>` first)", err)
			}

			if f.Directory != "" && !sameAddress(f.Directory, directory) {
				return fmt.Errorf("%s is the key of %s, and this enrollment is for %s: use `statefs login '<enrollment-url>' --username <name>`, which makes a separate key. With a bare token, make a second key file: `statefs keygen --out <file>`, then `statefs enroll --identity <file>`. Nothing was sent", identity, client.Printable(f.Directory), directory)
			}

			var capList []string
			if caps != "" {
				capList = strings.Split(caps, ",")
			}

			out, err := redeemWithPassphrase(cmd, client.Redemption{
				Token: token, PublicKey: f.PublicKey, Alg: f.Alg, Label: label, Caps: capList,
			}, pf)
			if err != nil {
				return err
			}

			rec, _ := out["authenticator"].(map[string]any)

			note, err := recordDirectory(identity, f, directory)
			if err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "enrolled: %s · %s · %s · caps %s\ninstallation: %s (%s)\nthe token is now burnt; exchange with STATEFS_KEY_FILE=%s\n",
				shown(rec["username"]), shown(rec["kind"]), shown(rec["label"]), shown(rec["caps"]), directory, note, identity)
			return nil
		},
	}

	cmd.Flags().StringVar(&token, "enroll-token", EnvOr("STATEFS_ENROLL_TOKEN", ""), "single-use enrollment token (en_…) or URL")
	cmd.Flags().StringVar(&identity, "identity", "", "identity file (default "+contexts.LegacyIdentityPath()+")")
	cmd.Flags().StringVar(&label, "label", "", "label for the registered key (e.g. the host name)")
	cmd.Flags().StringVar(&caps, "caps", "", "comma-separated capabilities (default read,write; add manage to allow deletes/admin)")
	cmd.Flags().BoolVar(&plain, allowHTTPFlag, false, allowHTTPHelp)
	cmd.Flags().StringVar(&pf.file, "passphrase-file", "", "read the enrollment passphrase from a file (scripts; or set "+enrollPassphraseEnv+"). On a TTY you are prompted when the URL needs one")
	return cmd
}

// recordDirectory writes the directory that a key enrolled with into its
// file, and answers a note for the person. A command with no context uses
// it when neither the shell nor the build names a directory.
//
// Nothing is recorded when this machine names another directory for the
// key: the default, a context that uses the key file, or STATEFS_DIRECTORY
// of the client libraries, or when it cannot tell. A key with no recorded
// directory stays with it.
func recordDirectory(path string, f identityfile.File, directory string) (string, error) {
	if why := otherDirectory(path, directory); why != "" {
		return fmt.Sprintf("not recorded: %s; if no other directory uses this key, set DIRECTORY_URL=%s to use it", why, directory), nil
	}

	f.Directory = directory
	if err := identityfile.Write(path, f); err != nil {
		return "", fmt.Errorf("enrolled, but could not record the directory in %s: %w", path, err)
	}

	return "recorded in " + path, nil
}

// otherDirectory answers why this machine may use the key file at path with
// a directory other than directory, or "".
func otherDirectory(path, directory string) string {
	other := func(d string) bool { return d != "" && !sameAddress(d, directory) }
	if d := DefaultDirectory(); other(d) {
		return "the default directory of this machine is " + client.Printable(d)
	}

	if d := os.Getenv("STATEFS_DIRECTORY"); other(d) {
		return "STATEFS_DIRECTORY is " + client.Printable(d)
	}

	cfg, err := contexts.Load()
	if err != nil {
		return fmt.Sprintf("the contexts cannot be read (%v), so another directory may use this key", err)
	}

	for _, name := range cfg.Names() {
		x := cfg.Contexts[name]
		if samePath(x.IdentityFile(), path) && other(x.Directory) {
			return fmt.Sprintf("the context %s uses this key with %s", client.Printable(name), client.Printable(x.Directory))
		}
	}

	return ""
}

// samePath reports whether two paths name one file, also through a link.
func samePath(a, b string) bool {
	x, y := realPath(a), realPath(b)
	return x != "" && x == y
}

// realPath is a path with no link and no relative part, "" for none.
func realPath(p string) string {
	if p == "" {
		return ""
	}

	abs, err := filepath.Abs(p) // first: a link may be in the folders above p
	if err != nil {
		return ""
	}

	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}

	return abs
}

// shown is a value of a directory's answer, safe for a terminal.
func shown(v any) string { return client.Printable(fmt.Sprint(v)) }

// enrollDirectory points Conn at the directory that made raw (an
// enrollment URL or a bare token) and answers its address and the token.
//
// A URL names its directory: --directory may repeat it, and any other
// address is refused before the token is sent. A bare token goes to
// --directory, then to the context's directory, then to the default.
//
// Only the ADDRESS of a context is used, never its credential: the token
// is the proof, and the new key cannot sign in yet.
func enrollDirectory(raw string, plain bool) (directory, token string, err error) {
	named := Conn.Directory // --directory; enroll runs without a context
	directory, token = named, raw
	if strings.Contains(raw, "://") {
		if directory, token, err = parseEnrollURL(raw); err != nil {
			return "", "", err
		}
	}

	if err := sameAsNamed(named, directory); err != nil {
		return "", "", err
	}

	x, err := enrollContext()
	if err != nil {
		return "", "", err
	}

	if Conn.Ingress == "" && Conn.Domain == "" {
		Conn.Ingress, Conn.Domain = x.Ingress, x.Domain
	}

	for _, next := range []string{x.Directory, DefaultDirectory()} {
		if directory == "" {
			directory = next
		}
	}

	if directory == "" {
		return "", "", ErrNoDirectory
	}

	if err := refuseClearText(directory, plain); err != nil {
		return "", "", err
	}

	Conn.Directory = directory
	return directory, token, nil
}

// sameAsNamed refuses a --directory that is not the directory of the
// enrollment URL.
func sameAsNamed(named, directory string) error {
	if named == "" || sameAddress(named, directory) {
		return nil
	}

	if address(named) == "" {
		return fmt.Errorf("--directory %q is not an address: write it with its scheme, as https://directory.example.com; nothing was sent", named)
	}

	return fmt.Errorf("--directory %s is not the directory of this enrollment URL (%s): leave the flag out, or ask for a URL of that directory; nothing was sent", client.Printable(named), directory)
}

const (
	allowHTTPFlag = "allow-http"
	allowHTTPHelp = "enroll over http:// (a private network that you trust: the token and the passphrase travel in clear text)"
)

// refuseClearText refuses to enroll over http://. This machine is no
// network, and a person may allow one that they trust.
func refuseClearText(directory string, allowed bool) error {
	u, err := url.Parse(directory)
	if err != nil || u.Host == "" {
		return fmt.Errorf("directory %q is not an address: write it with its scheme, as https://directory.example.com; nothing was sent", directory)
	}

	if u.Scheme == "https" || allowed || dialsThisMachine(u.Hostname()) {
		return nil
	}

	return fmt.Errorf("%s is not https: the enrollment token would travel in clear text. On a private network that you trust, add --%s; nothing was sent", directory, allowHTTPFlag)
}

// dialsThisMachine reports whether a connection to host stays here. An
// ingress address stands in for each host of its domain
// (client.NewIngressHTTPClient), so it is the one that counts.
func dialsThisMachine(host string) bool {
	if Conn.Ingress == "" || !strings.HasSuffix(host, Conn.Domain) {
		return isLocalHost(host)
	}

	if h, _, err := net.SplitHostPort(Conn.Ingress); err == nil {
		return isLocalHost(h)
	}

	return isLocalHost(Conn.Ingress)
}

// enrollContext answers the context whose address a bare token may use.
// Having none is normal on a new machine; a context that was asked for by
// name must exist.
func enrollContext() (contexts.Context, error) {
	_, x, err := contexts.Resolve(Conn.Context, contexts.KindTenant)
	if err != nil && (Conn.Context != "" || os.Getenv(contexts.EnvContext) != "") {
		return contexts.Context{}, err
	}

	return x, nil
}

// sameAddress reports whether two URLs name one scheme and host. The port
// a scheme implies may be written or left out.
func sameAddress(a, b string) bool {
	x, y := address(a), address(b)
	return x != "" && x == y
}

// address is a URL's scheme://host:port in lower case and ASCII, "" when
// it has no host.
func address(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}

	host, err := asciiHost(u.Hostname())
	if err != nil {
		return ""
	}

	scheme, port := strings.ToLower(u.Scheme), u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[scheme]
	}

	return scheme + "://" + strings.ToLower(host) + ":" + port
}

// asciiHost is a host name as DNS has it. Two names that look the same can
// be two hosts; in this form (xn--…) a person sees the difference.
func asciiHost(host string) (string, error) {
	if strings.IndexFunc(host, func(r rune) bool { return r >= utf8.RuneSelf }) < 0 {
		return host, nil
	}

	return idna.Lookup.ToASCII(host)
}

// parseEnrollURL splits https://directory.example.com/enroll#en_… into
// the installation's directory base and the token (fragment first, a
// ?token= query second for hand-written URLs). The host is in ASCII.
func parseEnrollURL(raw string) (directory, token string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("enrollment URL %q: not a URL", raw)
	}

	if u.Scheme != "https" && u.Scheme != "http" {
		return "", "", fmt.Errorf("enrollment URL %q: it must start with https://", raw)
	}

	host, err := asciiHost(u.Hostname())
	if err != nil {
		return "", "", fmt.Errorf("enrollment URL %q: %q is not a host name: %w", raw, u.Hostname(), err)
	}

	if host != u.Hostname() {
		if u.Port() != "" {
			host = net.JoinHostPort(host, u.Port())
		}

		u.Host = host
	}

	token = u.Fragment
	if token == "" {
		token = u.Query().Get("token")
	}

	if token == "" {
		return "", "", fmt.Errorf("enrollment URL %q carries no token (expected …/enroll#en_…)", raw)
	}

	return u.Scheme + "://" + u.Host, token, nil
}
