// keygen: mint a client identity file (RFC-0011 §12.4). The PRIVATE key
// is born here and never leaves this machine; print the public half for
// registration in the console (or hand it to `statefs enroll`).
package verbs

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/pkg/contexts"
	"github.com/quantumwake/statefs/pkg/identityfile"
)

func NewKeygenCmd() *cobra.Command {
	var (
		username string
		out      string
		force    bool
	)

	cmd := &cobra.Command{
		Use:   "keygen",
		Short: "Generate a client identity file (private key stays local; register the printed public key)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if username == "" {
				return fmt.Errorf("--username is required (the identity this key will prove)")
			}

			if out == "" {
				out = contexts.LegacyIdentityPath()
			}

			if _, err := os.Stat(out); err == nil && !force {
				return fmt.Errorf("%s exists — pass --force to overwrite (this REVOKES nothing server-side)", out)
			}

			f, err := identityfile.Generate(username)
			if err != nil {
				return err
			}

			if err := identityfile.Write(out, f); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "identity file: %s (0600)\nusername:      %s\nalg:           %s\npublic key:    %s\n\nregister the public key on your identity (console → keys), or with an enrollment URL: statefs enroll '<url>'\n",
				out, f.Username, f.Alg, f.PublicKey)
			return nil
		},
	}

	cmd.Flags().StringVar(&username, "username", "", "identity the key proves")
	cmd.Flags().StringVar(&out, "out", "", "identity file path (default "+contexts.LegacyIdentityPath()+")")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing file")
	return cmd
}
