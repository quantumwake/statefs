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
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/identityfile"
)

func NewEnrollCmd() *cobra.Command {
	var (
		token    string
		identity string
		label    string
		caps     string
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

			directory := Conn.Directory
			if strings.Contains(token, "://") {
				var err error
				if directory, token, err = parseEnrollURL(token); err != nil {
					return err
				}

				Conn.Directory = directory
			}

			if identity == "" {
				identity = identityfile.DefaultPath()
			}

			f, err := identityfile.Read(identity)
			if err != nil {
				return fmt.Errorf("identity file: %w (run `statefs keygen --username <you>` first)", err)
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

			// Remember the installation so the SDKs and this CLI default to it.
			f.Directory = directory
			if err := identityfile.Write(identity, f); err != nil {
				return fmt.Errorf("enrolled, but could not record the directory in %s: %w", identity, err)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "enrolled: %s · %s · %s · caps %v\ninstallation: %s (recorded in %s)\nthe token is now burnt; exchange with STATEFS_KEY_FILE=%s\n",
				rec["username"], rec["kind"], rec["label"], rec["caps"], directory, identity, identity)
			return nil
		},
	}

	cmd.Flags().StringVar(&token, "enroll-token", EnvOr("STATEFS_ENROLL_TOKEN", ""), "single-use enrollment token (en_…) or URL")
	cmd.Flags().StringVar(&identity, "identity", "", "identity file (default ~/.statefs/identity)")
	cmd.Flags().StringVar(&label, "label", "", "label for the registered key (e.g. the host name)")
	cmd.Flags().StringVar(&caps, "caps", "", "comma-separated capabilities (default read,write; add manage to allow deletes/admin)")
	cmd.Flags().StringVar(&pf.file, "passphrase-file", "", "read the enrollment passphrase from a file (scripts; or set "+enrollPassphraseEnv+"). On a TTY you are prompted when the URL needs one")
	return cmd
}

// parseEnrollURL splits https://directory.example.com/enroll#en_… into
// the installation's directory base and the token (fragment first, a
// ?token= query second for hand-written URLs).
func parseEnrollURL(raw string) (directory, token string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("enrollment URL %q: not a URL", raw)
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
