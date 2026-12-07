package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// Finding 9: -mint -ttl is bounded like POST /token.
func TestMintOnceBoundsTheTTL(t *testing.T) {
	idp, _ := localdevidp.New("http://127.0.0.1:5556", "statefs", nil)
	subject := localdevidp.Subject{User: "alice", Scope: "openid statefs:tenant:demo"}
	for _, ttl := range []time.Duration{0, -time.Minute, localdevidp.MaxTTL + time.Second} {
		if err := mintOnce(idp, "k.pem", "", subject, ttl); err == nil || !strings.Contains(err.Error(), "-ttl") {
			t.Fatalf("ttl %v: %v", ttl, err)
		}
	}
}

func TestListenDefaultsToLoopbackAndTakesTheEnv(t *testing.T) {
	t.Setenv(listenEnv, "")
	if got := envOr(listenEnv, "127.0.0.1:5556"); got != "127.0.0.1:5556" {
		t.Fatalf("default %q", got)
	}

	t.Setenv(listenEnv, "0.0.0.0:5556")
	if got := envOr(listenEnv, "127.0.0.1:5556"); got != "0.0.0.0:5556" {
		t.Fatalf("env %q", got)
	}
}

// Sign-up and the mint form are off unless asked for; -db has a default.
func TestFlagDefaults(t *testing.T) {
	var stderr bytes.Buffer
	c, err := parseFlags(nil, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if c.allowSignup || c.allowMint || c.db != DefaultDB || c.loginScope != "" {
		t.Fatalf("defaults: signup %v mint %v db %q login-scope %q", c.allowSignup, c.allowMint, c.db, c.loginScope)
	}

	c, err = parseFlags([]string{"-allow-signup", "-allow-mint", "-db", "/data/users.db"}, &stderr)
	if err != nil || !c.allowSignup || !c.allowMint || c.db != "/data/users.db" {
		t.Fatalf("set: %+v %v", c, err)
	}

	idp, err := newIdP(c)
	if err != nil || !idp.AllowSignup || !idp.AllowMint {
		t.Fatalf("newIdP: %v", err)
	}

	if _, err := parseFlags([]string{"stray"}, &stderr); err == nil {
		t.Fatal("a stray argument was accepted")
	}
}

// The serve path writes the seed file into -db, and a seed user with no
// password stops the start.
func TestServeSeedsTheStore(t *testing.T) {
	dir := t.TempDir()
	seed := filepath.Join(dir, "seed.json")
	if err := os.WriteFile(seed, []byte(`{"check":{"user":"check","password":"pw-check-1","scope":"openid statefs:demo:check:active"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := parseFlags([]string{"-seed", seed, "-db", filepath.Join(dir, "users.db")}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	idp, err := newIdP(c)
	if err != nil {
		t.Fatal(err)
	}

	if err := openUsers(idp, c); err != nil {
		t.Fatal(err)
	}

	defer idp.Users.Close()
	if u, err := idp.Users.Authenticate(context.Background(), "check", "pw-check-1"); err != nil || u.Scope != "openid statefs:demo:check:active" {
		t.Fatalf("seeded: %+v %v", u, err)
	}

	if err := os.WriteFile(seed, []byte(`{"nopw":{"user":"nopw"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	c.db = filepath.Join(dir, "other.db")
	idp, _ = newIdP(c)
	if err := openUsers(idp, c); err == nil || !strings.Contains(err.Error(), "no password") {
		t.Fatalf("a seed user with no password: %v", err)
	}
}

// user add reads the password from stdin (never a flag), list shows no
// hash, remove removes.
func TestUserSubcommand(t *testing.T) {
	db := filepath.Join(t.TempDir(), "users.db")
	var out, errOut bytes.Buffer
	if err := run([]string{"user", "add", "-db", db, "-email", "Ana@Example.test", "-scope", "openid statefs:demo:ana:active", "Ana"},
		strings.NewReader("pw-ana-1234\n"), &out, &errOut); err != nil {
		t.Fatal(err)
	}

	if err := run([]string{"user", "add", "-db", db, "-email", "x@example.test", "ana"}, strings.NewReader("pw-other-1\n"), &out, &errOut); err == nil {
		t.Fatal("a taken username was added")
	}

	if err := run([]string{"user", "add", "-db", db, "-email", "bo@example.test", "bo"}, strings.NewReader(""), &out, &errOut); err == nil {
		t.Fatal("an empty stdin added a user")
	}

	if err := run([]string{"user", "add", "-db", db, "-email", "bo@example.test", "bo"}, strings.NewReader("short\n"), &out, &errOut); err == nil {
		t.Fatal("a short password was accepted")
	}

	store, err := localdevidp.OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.Authenticate(context.Background(), "ana", "pw-ana-1234"); err != nil {
		t.Fatalf("the added user cannot sign in: %v", err)
	}

	store.Close()
	out.Reset()
	if err := run([]string{"user", "list", "-db", db}, nil, &out, &errOut); err != nil {
		t.Fatal(err)
	}

	listed := out.String()
	if !strings.Contains(listed, "ana") || !strings.Contains(listed, "ana@example.test") || !strings.Contains(listed, "cli") ||
		strings.Contains(listed, "$2a$") || strings.Contains(listed, "pw-ana") {
		t.Fatalf("list:\n%s", listed)
	}

	if err := run([]string{"user", "remove", "-db", db, "ana"}, nil, &out, &errOut); err != nil {
		t.Fatal(err)
	}

	if err := run([]string{"user", "remove", "-db", db, "ana"}, nil, &out, &errOut); err == nil {
		t.Fatal("removing an absent user succeeded")
	}

	if err := run([]string{"user", "frobnicate"}, nil, &out, &errOut); err == nil {
		t.Fatal("an unknown user command succeeded")
	}
}
