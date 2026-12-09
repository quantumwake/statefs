package oidcauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Exit codes of RunIDToken. The statefs client treats every non-zero code
// as a failure and reports the first KiB of stderr; ExitSignInRequired
// lets a wrapper tell "sign in again" apart from a broken provider.
const (
	ExitOK             = 0
	ExitFailure        = 1
	ExitSignInRequired = 3
)

// IDTokenTimeout bounds one RunIDToken, inside the statefs client's own
// 30 s bound on the command, so a stuck refresh fails with a message of
// ours rather than a kill. A refresh POST starts only with
// minRefreshBudget of it left and then runs at most refreshPOSTTimeout,
// so even a refresh that outlives the deadline ends by about 25 s.
const IDTokenTimeout = 25 * time.Second

// RunIDToken is `statefs auth id-token` (and `parley auth id-token`): the
// body of the IDTokenCommand the
// statefs client runs through /bin/sh -c on every token exchange. It
// writes exactly one token and a newline to stdout and exits ExitOK, or
// writes nothing to stdout, one line to stderr, and exits non-zero. It
// never prompts (the client closes stdin) and starts no background
// process. loginHint is the command that signs in again, for the message
// (for example "statefs login --context kind").
func RunIDToken(ctx context.Context, c *Client, stdout, stderr io.Writer, loginHint string) int {
	ctx, cancel := context.WithTimeout(ctx, IDTokenTimeout)
	defer cancel()

	token, err := c.IDToken(ctx)
	if errors.Is(err, ErrSignInRequired) {
		fmt.Fprintf(stderr, "%v; run: %s\n", err, loginHint)
		return ExitSignInRequired
	}

	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitFailure
	}

	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		fmt.Fprintln(stderr, "oidcauth: the stored id_token is not a single token; sign in again")
		return ExitFailure
	}

	if _, err := io.WriteString(stdout, token+"\n"); err != nil {
		fmt.Fprintln(stderr, "oidcauth: writing the token:", err)
		return ExitFailure
	}

	return ExitOK
}

// RunLogin is a login verb: run the flow and say who is signed in.
func RunLogin(ctx context.Context, c *Client, stdout io.Writer) error {
	id, err := c.Login(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "Signed in to %s as %s (id_token valid until %s).\n", id.Issuer, id.Subject, id.Expiry.Local().Format(time.RFC3339))
	return nil
}

// RunLogout is a logout verb: forget the sign-in, revoking it at the
// provider when it can.
func RunLogout(ctx context.Context, c *Client, stdout io.Writer) error {
	revokeErr, err := c.Logout(ctx)
	if err != nil {
		return err
	}

	if revokeErr != nil {
		fmt.Fprintf(stdout, "Signed out locally; the provider did not confirm revocation (%v).\n", revokeErr)
		return nil
	}

	fmt.Fprintln(stdout, "Signed out.")
	return nil
}

// IDTokenCommand is the shell command the statefs client should run for
// one context: self (the tool's own executable path) with args, each part
// single-quoted for /bin/sh. app is the tool's name on PATH. For example:
//
//	IDTokenCommand("statefs", self, "auth", "id-token", "--context", name)
//	IDTokenCommand("parley", self, "auth", "id-token", "--profile", name)
//
// The path is recorded when a process starts, and a long-lived one (a
// wait, an MCP server) can outlive it: an upgrade replaces the binary, a
// `go run` binary is deleted on exit. When self is no longer an executable
// file the command runs app from PATH instead, so a running process keeps
// refreshing rather than failing with exit 127.
func IDTokenCommand(app, self string, args ...string) string {
	quoted := ""
	for _, a := range args {
		quoted += " " + shellQuote(a)
	}

	if self == "" {
		return "exec " + shellQuote(app) + quoted
	}

	q := shellQuote(self)
	return "if [ -x " + q + " ]; then exec " + q + quoted + "; fi; exec " + shellQuote(app) + quoted
}

// shellQuote single-quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
