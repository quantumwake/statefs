package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The admin page is off by default, and each half-configuration of it is
// refused at start-up instead of serving something unprotected.
func TestDevAdminRefusals(t *testing.T) {
	t.Setenv(adminPasswordEnv, "")
	dir := t.TempDir()
	good := filepath.Join(dir, "admin.pw")
	if err := os.WriteFile(good, []byte("a-long-admin-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	short := filepath.Join(dir, "short.pw")
	if err := os.WriteFile(short, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	refused := map[string][]string{
		"-dev-admin without a password":           {"-dev-admin"},
		"-dev-admin with a missing password file": {"-dev-admin", "-admin-password-file", filepath.Join(dir, "none")},
		"-dev-admin with a short password":        {"-dev-admin", "-admin-password-file", short},
		"-admin-password-file without -dev-admin": {"-admin-password-file", good},
		"-admin-tokens without -dev-admin":        {"-admin-tokens"},
		"-admin-user without -dev-admin":          {"-admin-user", "root"},
	}
	for name, args := range refused {
		var stderr bytes.Buffer
		c, err := parseFlags(args, &stderr)
		if err != nil {
			t.Fatalf("%s: parse: %v", name, err)
		}

		if _, err := newIdP(c); err == nil {
			t.Fatalf("%s: started", name)
		}
	}

	var stderr bytes.Buffer
	c, _ := parseFlags(nil, &stderr)
	idp, err := newIdP(c)
	if err != nil || idp.Admin != nil {
		t.Fatalf("default: admin %v, %v", idp.Admin, err)
	}

	c, _ = parseFlags([]string{"-dev-admin", "-admin-password-file", good, "-admin-tokens"}, &stderr)
	idp, err = newIdP(c)
	if err != nil || idp.Admin == nil || idp.Admin.Password != "a-long-admin-password" || !idp.Admin.AllowTokens {
		t.Fatalf("-dev-admin with a file: %+v %v", idp.Admin, err)
	}

	t.Setenv(adminPasswordEnv, "an-env-admin-password")
	c, _ = parseFlags([]string{"-dev-admin"}, &stderr)
	idp, err = newIdP(c)
	if err != nil || idp.Admin.Password != "an-env-admin-password" || idp.Admin.AllowTokens {
		t.Fatalf("-dev-admin with the env: %+v %v", idp.Admin, err)
	}
}

// A binary built with -tags adminui embeds the page (index.html at its
// root); one built without has none. Either way it says loudly that the
// admin page is on.
func TestAdminPageIsEmbeddedAndWarned(t *testing.T) {
	if assets := adminAssets(); assets != nil {
		if _, err := fs.Stat(assets, "index.html"); err != nil {
			t.Fatalf("the embedded page has no index.html: %v", err)
		}
	}

	t.Setenv(adminPasswordEnv, "an-env-admin-password")
	var stderr bytes.Buffer
	c, _ := parseFlags([]string{"-dev-admin", "-admin-tokens"}, &stderr)
	idp, err := newIdP(c)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	warnAdmin(&out, idp)
	if !strings.Contains(out.String(), "WARNING: the admin page is ON") || !strings.Contains(out.String(), "-admin-tokens") ||
		strings.Contains(out.String(), "an-env-admin-password") {
		t.Fatalf("start-up warning: %q", out.String())
	}

	idp.Admin = nil
	out.Reset()
	warnAdmin(&out, idp)
	if out.Len() != 0 {
		t.Fatalf("a warning without the admin page: %q", out.String())
	}
}
