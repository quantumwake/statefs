// admin.go wires the admin page (pkg/localdevidp/admin.go) into the
// binary: the -dev-admin switch, the admin password and the start-up
// warning. The page itself is built by Vite from adminui/ and embedded by
// assets_adminui.go, under the build tag adminui.
//
// The rules, each refused at start-up rather than ignored:
//
//   - -dev-admin needs a password: -admin-password-file (the chart mounts
//     its generated Secret there) or STATEFS_LOCALDEV_IDP_ADMIN_PASSWORD;
//   - -admin-password-file, -admin-tokens and a changed -admin-user need
//     -dev-admin, so a half-configured admin page never looks configured.
//
// Build output is never tracked (.gitignore), so a plain `go build` has
// no page to embed: it serves the admin API and a short page that says
// how to build the page (`make devidp`, or by hand: npm run build in
// adminui/, then go build -tags adminui). The Docker image always builds
// it (deploy/docker/Dockerfile.localdev-idp).
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// adminPasswordEnv carries the admin password when -admin-password-file
// names no file.
const adminPasswordEnv = "STATEFS_LOCALDEV_IDP_ADMIN_PASSWORD"

// minAdminPassword is the shortest admin password accepted.
const minAdminPassword = 12

// adminConfig answers the admin page the flags ask for, or nil for none.
func adminConfig(c config) (*localdevidp.Admin, error) {
	if !c.devAdmin {
		return nil, refuseAdminFlags(c)
	}

	password, err := adminPassword(c.adminPasswordFile)
	if err != nil {
		return nil, err
	}

	return &localdevidp.Admin{Username: c.adminUser, Password: password, AllowTokens: c.adminTokens, Assets: adminAssets()}, nil
}

// refuseAdminFlags refuses an admin flag given without -dev-admin.
func refuseAdminFlags(c config) error {
	if c.adminPasswordFile != "" || c.adminTokens || c.adminUser != localdevidp.DefaultAdminUsername {
		return errors.New("-admin-password-file, -admin-tokens and -admin-user need -dev-admin")
	}

	return nil
}

// adminPassword reads the password from file (its first line), or from
// adminPasswordEnv when file is "".
func adminPassword(file string) (string, error) {
	password := os.Getenv(adminPasswordEnv)
	if file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("-admin-password-file: %w", err)
		}

		password, _, _ = strings.Cut(string(raw), "\n")
		password = strings.TrimRight(password, "\r")
	}

	if password == "" {
		return "", errors.New("-dev-admin needs an admin password: -admin-password-file <file> or " + adminPasswordEnv)
	}

	if len(password) < minAdminPassword {
		return "", fmt.Errorf("the admin password is shorter than %d characters", minAdminPassword)
	}

	return password, nil
}

// warnAdmin says at start-up that the admin page is on, and what it is.
func warnAdmin(w io.Writer, idp *localdevidp.IdP) {
	if idp.Admin == nil {
		return
	}

	fmt.Fprintln(w, "WARNING: the admin page is ON at "+idp.Issuer+"/admin (-dev-admin). LOCAL DEVELOPMENT ONLY:")
	fmt.Fprintln(w, "WARNING: whoever has the admin password can add users and change any user's claims.")
	if idp.Admin.AllowTokens {
		fmt.Fprintln(w, "WARNING: -admin-tokens is on: the admin page signs a test id_token for any user.")
	}
}
