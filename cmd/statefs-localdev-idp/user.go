// user.go is the `statefs-localdev-idp user` subcommand: add, list and
// remove registered users in the same SQLite file the server reads (-db),
// so a provider running with sign-up off still has people to sign in. It
// may run while the server does; SQLite's file lock serializes the two.
//
// A password is never a flag (flags land in shell history and process
// listings): add prompts for it twice on a terminal, or reads the first
// line of stdin otherwise. list prints no hash: the store never reads one
// out.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/quantumwake/statefs/pkg/localdevidp"
	"golang.org/x/term"
)

const userUsage = `usage:
  statefs-localdev-idp user add    [-db file] -email <address> [-given-name n] [-family-name n] [-scope s] [-firm f] [-group g]... [-subject s] <username>
  statefs-localdev-idp user list   [-db file]
  statefs-localdev-idp user remove [-db file] <username>

add reads the password from the terminal (asked twice), or from the first
line of stdin when stdin is not a terminal; never from a flag.`

func runUser(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(userUsage)
	}

	switch args[0] {
	case "add":
		return userAdd(args[1:], stdin, stdout, stderr)
	case "list":
		return userList(args[1:], stdout, stderr)
	case "remove":
		return userRemove(args[1:], stdout, stderr)
	}

	return fmt.Errorf("unknown user command %q\n%s", args[0], userUsage)
}

// userFlags is a subcommand's flag set with -db.
func userFlags(name string, stderr io.Writer) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("statefs-localdev-idp user "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	db := fs.String("db", DefaultDB, "SQLite file of the registered users (the server's -db)")
	return fs, db
}

func userAdd(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs, db := userFlags("add", stderr)
	email := fs.String("email", "", "the user's email (required; unique)")
	scope := fs.String("scope", "", "the scope claim (default: \"openid\" plus the server's -login-scope)")
	firm := fs.String("firm", "", "the firm claim")
	subject := fs.String("subject", "", "the user claim (default: a stable function of the username)")
	given := fs.String("given-name", "", "the user's first name (optional; the id_token's given_name)")
	family := fs.String("family-name", "", "the user's last name (optional; the id_token's family_name)")
	var groups listFlags
	fs.Var(&groups, "group", "a groups claim entry (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if fs.NArg() != 1 {
		return errors.New("user add needs exactly one username\n" + userUsage)
	}

	password, err := readPassword(stdin, stderr)
	if err != nil {
		return err
	}

	store, err := localdevidp.OpenStore(*db)
	if err != nil {
		return err
	}

	defer store.Close()
	u := localdevidp.User{Username: fs.Arg(0), Email: *email, Scope: *scope, Firm: *firm, Subject: *subject,
		GivenName: *given, FamilyName: *family, Groups: groupsOrNil(groups), Origin: localdevidp.OriginCLI}
	if err := store.Create(context.Background(), u, password); err != nil {
		return err
	}

	fmt.Fprintf(stdout, "added %s\n", strings.ToLower(fs.Arg(0)))
	return nil
}

func groupsOrNil(g listFlags) []string {
	if len(g) == 0 {
		return nil
	}

	return []string(g)
}

// readPassword asks twice on a terminal; otherwise it takes stdin's first
// line (without its line ending).
func readPassword(stdin io.Reader, stderr io.Writer) (string, error) {
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return promptPassword(int(f.Fd()), stderr)
	}

	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read the password from stdin: %w", err)
	}

	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		return "", errors.New("no password on stdin")
	}

	return password, nil
}

func promptPassword(fd int, stderr io.Writer) (string, error) {
	fmt.Fprint(stderr, "password: ")
	first, err := term.ReadPassword(fd)
	fmt.Fprintln(stderr)
	if err != nil {
		return "", err
	}

	fmt.Fprint(stderr, "again: ")
	second, err := term.ReadPassword(fd)
	fmt.Fprintln(stderr)
	if err != nil {
		return "", err
	}

	if string(first) != string(second) {
		return "", errors.New("the two passwords differ")
	}

	return string(first), nil
}

func userList(args []string, stdout, stderr io.Writer) error {
	fs, db := userFlags("list", stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}

	store, err := localdevidp.OpenStore(*db)
	if err != nil {
		return err
	}

	defer store.Close()
	users, err := store.List(context.Background())
	if err != nil {
		return err
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "USERNAME\tNAME\tEMAIL\tORIGIN\tCREATED\tSCOPE")
	for _, u := range users {
		name := u.FullName()
		if name == "" {
			name = "-"
		}

		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", u.Username, name, u.Email, u.Origin, u.CreatedAt.Format("2006-01-02T15:04:05Z"), u.Scope)
	}

	return tw.Flush()
}

func userRemove(args []string, stdout, stderr io.Writer) error {
	fs, db := userFlags("remove", stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}

	if fs.NArg() != 1 {
		return errors.New("user remove needs exactly one username\n" + userUsage)
	}

	store, err := localdevidp.OpenStore(*db)
	if err != nil {
		return err
	}

	defer store.Close()
	if err := store.Remove(context.Background(), fs.Arg(0)); err != nil {
		return err
	}

	fmt.Fprintf(stdout, "removed %s\n", strings.ToLower(fs.Arg(0)))
	return nil
}
