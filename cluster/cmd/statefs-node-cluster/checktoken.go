package main

// checktoken.go is the operator's dry run of the id_token trust file:
//
//	statefs-node-cluster check-token -config /etc/statefs/oidc/config.json - < token.jwt
//
// "-" reads the token from stdin, the form to use: a token given as the
// argument instead works, but shows in ps and lands in shell history, and
// an id_token is a bearer credential until its exp.
//
// It validates the token against that file's issuers exactly as POST
// /auth/token would (fetching the issuer's JWKS) and prints the issuer,
// the tenants left after mapping and the allowlist, the seat and caps in
// each; or the first rule that failed and why. It writes nothing and needs
// no database, so it answers "what would the directory make of this
// token" without seating anybody. Exit status: 0 accepted, 1 refused,
// 2 a usage or configuration error.

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

const checkTokenCommand = "check-token"

func runCheckToken(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(checkTokenCommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "the AUTH_OIDC_CONFIG file to check against (required)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: statefs-node-cluster check-token -config <file> - < token.jwt")
		fmt.Fprintln(stderr, "Validates the id_token read from stdin (fetching the issuer's JWKS) and prints what the directory would map it to.")
		fmt.Fprintln(stderr, "The token may also be given in place of '-', but then it shows in ps and in shell history:")
		fmt.Fprintln(stderr, "an id_token is a bearer credential until its exp.")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *path == "" || fs.NArg() != 1 {
		fs.Usage()
		return 2
	}

	token, err := readToken(fs.Arg(0), stdin)
	if err != nil {
		fmt.Fprintln(stderr, "check-token:", err)
		return 2
	}

	verifier, err := auth.NewOIDCFromFile(*path, auth.WithOIDCLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		fmt.Fprintln(stderr, "check-token: config:", err)
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	id, err := verifier.Check(ctx, token)
	printCheck(stdout, id, err)
	if err != nil {
		return 1
	}

	return 0
}

// readToken takes the token from stdin for "-", or from the argument.
func readToken(arg string, stdin io.Reader) (string, error) {
	if arg != "-" {
		return strings.TrimSpace(arg), nil
	}

	raw, err := io.ReadAll(io.LimitReader(stdin, auth.OIDCMaxTokenLen+2))
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(raw)), nil
}

func printCheck(w io.Writer, id auth.OIDCIdentity, err error) {
	if err != nil {
		fmt.Fprintln(w, "refused")
		if id.Issuer != "" {
			fmt.Fprintf(w, "issuer:  %s\n", id.Issuer)
		}

		fmt.Fprintf(w, "reason:  %s\n", err)
		return
	}

	fmt.Fprintln(w, "accepted")
	fmt.Fprintf(w, "issuer:  %s\n", id.Issuer)
	fmt.Fprintf(w, "expires: %s (%s left)\n", id.Expiry.UTC().Format(time.RFC3339), time.Until(id.Expiry).Truncate(time.Second))
	for _, s := range id.Seats {
		source := "from the caps rule"
		if !s.CapsFromRule {
			source = "default"
		}

		fmt.Fprintf(w, "tenant:  %s  seat: %s  caps: %s (%s)\n", s.Tenant, s.Seat, strings.Join(s.Caps, ","), source)
	}

	for _, k := range sortedExtra(id.Extra) {
		fmt.Fprintf(w, "extra:   %s=%s\n", k, id.Extra[k])
	}
}

func sortedExtra(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	sort.Strings(out)
	return out
}
