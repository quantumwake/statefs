// org.go is `statefs org`: the organizations of an oidc context's
// account (RFC-0031 accounts, client/account.go).
//
// In plain words: a sign-in is a person's account; the account acts
// inside one organization (a tenant) at a time, and the context's tenant
// field remembers which.
//
//	statefs org list                    the account's organizations, * = in use
//	statefs org use <slug>              act in another of them
//	statefs org create <name> [--slug]  a new organization, with you as its admin
//	statefs org join <link or code>     redeem an invitation a person sent you
//	statefs org invite [--email] [--admin] [--uses N]
//	                                    (an admin) invite a person into this organization
//
// A context with an enrolled key, an api key or an id token command has
// no account here: every org verb refuses it and changes nothing.
package verbs

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/contexts"
)

// NewOrgCmd is `statefs org list|use|create|join|invite`.
func NewOrgCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "org", Short: "The organizations of a signed-in account (contexts made by `login --directory`)"}
	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List the account's organizations; * marks the one in use", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return orgList(cmd) },
	})
	cmd.AddCommand(&cobra.Command{
		Use: "use <slug>", Short: "Act in another of the account's organizations", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return orgUse(cmd, strings.TrimSpace(args[0])) },
	})

	var slug string
	create := &cobra.Command{
		Use: "create <name>", Short: "Create an organization, with you as its admin, and use it", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCreate(cmd, strings.TrimSpace(args[0]), strings.TrimSpace(slug))
		},
	}
	create.Flags().StringVar(&slug, "slug", "", "the organization's slug (3-63 of a-z, 0-9, '-'); default: made from the name")
	cmd.AddCommand(create)

	cmd.AddCommand(&cobra.Command{
		Use: "join <invitation link or code>", Short: "Redeem an invitation and use that organization", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return orgJoin(cmd, args[0]) },
	})

	var (
		email string
		admin bool
		uses  int
	)
	invite := &cobra.Command{
		Use: "invite", Short: "(an admin) Invite a person into the organization in use; the code is shown once", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return orgInvite(cmd, strings.TrimSpace(email), admin, uses)
		},
	}
	invite.Flags().StringVar(&email, "email", "", "only the person whose verified email this is may redeem it (default: anyone with the code)")
	invite.Flags().BoolVar(&admin, "admin", false, "the person joins as an admin")
	invite.Flags().IntVar(&uses, "uses", 0, "how many people may redeem it (default 1)")
	cmd.AddCommand(invite)

	return cmd
}

// orgContext is the resolved context, refused unless it is an oidc one.
func orgContext() (string, contexts.Context, error) {
	name, x, err := contexts.Resolve(Conn.Context, contexts.KindTenant)
	if err != nil {
		return "", contexts.Context{}, err
	}

	if !x.OIDC() {
		return "", contexts.Context{}, fmt.Errorf("context %s has no account: organizations belong to contexts made by `%s login --directory <url>`", name, appName)
	}

	return name, x, nil
}

func orgList(cmd *cobra.Command) error {
	_, x, err := orgContext()
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	acct, err := Client().ReadAccount(cmd.Context())
	if accountless(err) {
		return orgListWithoutAccounts(cmd, x.Tenant)
	}

	if err != nil {
		return err
	}

	orgs := acct.Orgs()
	if len(orgs) == 0 {
		fmt.Fprint(out, noOrgNote(acct))
		return nil
	}

	for _, o := range orgs {
		fmt.Fprintf(out, "%s %s\n", mark(o.Slug == x.Tenant), orgLabel(o))
	}

	return nil
}

// orgListWithoutAccounts lists the seats a directory without accounts
// gives the sign-in, from the exchange.
func orgListWithoutAccounts(cmd *cobra.Command, current string) error {
	Conn.Credentials.Tenant = ""
	w, err := Client().Whoami(cmd.Context())
	tenants := client.ChooseTenants(err)
	if err == nil {
		tenants = []string{w.Tenant}
	}

	if len(tenants) == 0 {
		return err
	}

	for _, t := range tenants {
		fmt.Fprintf(cmd.OutOrStdout(), "%s %s  through the identity provider\n", mark(t == current), t)
	}

	return nil
}

func mark(b bool) string {
	if b {
		return "*"
	}

	return " "
}

func orgUse(cmd *cobra.Command, slug string) error {
	name, _, err := orgContext()
	if err != nil {
		return err
	}

	acct, err := Client().ReadAccount(cmd.Context())
	if err != nil && !accountless(err) {
		return err
	}

	if err == nil {
		if _, _, err := client.PickOrg(client.Slugs(acct.Orgs()), slug, ""); err != nil {
			return err
		}
	}

	return useOrg(cmd, name, slug)
}

func orgCreate(cmd *cobra.Command, displayName, slug string) error {
	name, _, err := orgContext()
	if err != nil {
		return err
	}

	if displayName == "" {
		return errors.New(`usage: statefs org create "<name>" [--slug <slug>]`)
	}

	org, err := Client().CreateOrg(cmd.Context(), displayName, slug)
	if err != nil {
		return orgRefusal("create", err)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "created organization %s (%s); you are its admin\n", org.Slug, org.DisplayName)
	return useOrg(cmd, name, org.Slug)
}

func orgJoin(cmd *cobra.Command, text string) error {
	name, _, err := orgContext()
	if err != nil {
		return err
	}

	code, err := client.ParseInvitation(text)
	if err != nil {
		return err
	}

	org, err := Client().RedeemInvitation(cmd.Context(), code)
	if err != nil {
		return orgRefusal("join", err)
	}

	role := "member"
	if org.IsAdmin {
		role = "admin"
	}

	fmt.Fprintf(cmd.OutOrStdout(), "joined organization %s as %s\n", org.Slug, role)
	return useOrg(cmd, name, org.Slug)
}

func orgInvite(cmd *cobra.Command, email string, admin bool, uses int) error {
	_, x, err := orgContext()
	if err != nil {
		return err
	}

	if x.Tenant == "" {
		return fmt.Errorf("this context uses no organization yet; `%s org use <slug>` first", appName)
	}

	inv, err := Client().InvitePerson(cmd.Context(), email, admin, uses)
	if err != nil {
		return orgRefusal("invite", err)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "invitation to %s (expires %s, uses %d); shown once:\n", x.Tenant, inv.ExpiresAt, inv.UsesLeft)
	if console := consoleURL(x.Directory); console != "" {
		fmt.Fprintf(out, "  link: %s/join#%s\n", console, inv.Code)
	}

	fmt.Fprintf(out, "  code: %s\n", inv.Code)
	fmt.Fprintf(out, "They run: %s org join <link or code>  (or open the link and sign in)\n", appName)
	return nil
}

// useOrg proves slug with one exchange, then makes it the context's
// tenant. A slug the directory refuses never reaches the file.
func useOrg(cmd *cobra.Command, name, slug string) error {
	s, err := proveSeat(cmd.Context(), slug)
	if err != nil {
		return err
	}

	cfg, err := contexts.Load()
	if err != nil {
		return err
	}

	x, ok := cfg.Contexts[name]
	if !ok {
		return fmt.Errorf("no context %q", name)
	}

	was := x.Tenant
	x.Tenant = s.tenant
	cfg.Contexts[name] = x
	if err := cfg.Save(); err != nil {
		return err
	}

	printActing(cmd.OutOrStdout(), name, was, s)
	return nil
}

func printActing(w io.Writer, name, was string, s seat) {
	if was != "" && was != s.tenant {
		fmt.Fprintf(w, "organization: %s, remembered in context %s (was %s)\n", s.tenant, name, was)
	}

	fmt.Fprintf(w, "acting as %s in %s (caps %s)\n", s.sub, s.tenant, strings.Join(s.caps, ","))
}

// orgRefusal turns a directory refusal into what to do about it.
func orgRefusal(verb string, err error) error {
	switch client.DirectoryCode(err) {
	case "slug_taken":
		return errors.New("org create: that slug is taken; choose another with --slug")
	case "tenant_quota_exceeded":
		return errors.New("org create: this account has created as many organizations as it may")
	case "signup_closed":
		if client.DirectorySignup(err) == "invite" {
			return fmt.Errorf("org %s: sign-up on this directory is by invitation: run `%s org join <invitation link or code>`", verb, appName)
		}

		return fmt.Errorf("org %s: sign-up on this directory is closed: ask an admin for an account", verb)
	case "invitation_not_found":
		return errors.New("org join: no such invitation (it may be used up, expired or revoked; ask for a new one)")
	case "invitation_email_mismatch":
		return errors.New("org join: this invitation is for another verified email address")
	case "already_member":
		return fmt.Errorf("org join: this account already has a seat in that organization; see `%s org list`", appName)
	case "application_tenant":
		return errors.New("org invite: this organization takes no person invitations")
	}

	if errors.Is(err, client.ErrNoAccounts) {
		return fmt.Errorf("org %s: %w; organizations there are made by its operator", verb, err)
	}

	return fmt.Errorf("org %s: %w", verb, err)
}
