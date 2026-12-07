package localdevidp

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// TestSignupNamesReachTheIDToken: the sign-up page's optional first and
// last name are stored and ride the id_token as given_name, family_name
// and name; a user without them gets none of the three.
func TestSignupNamesReachTheIDToken(t *testing.T) {
	r := newFlowRig(t).withNative()
	r.idp.AllowSignup = true
	if _, body := r.get("/signup?" + authParams(nil).Encode()); !strings.Contains(body, `name="given_name"`) || !strings.Contains(body, `name="family_name"`) {
		t.Fatal("the sign-up page asks no first and last name")
	}

	form := authParams(nil)
	for k, v := range map[string]string{"username": "dn", "password": "pw-dn-1234", "email": "dn@example.test", "given_name": " Dana ", "family_name": "R"} {
		form.Set(k, v)
	}

	resp, err := r.http.PostForm(r.srv.URL+"/signup", form)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { resp.Body.Close() })
	claims := r.idTokenClaims(resp)
	if claims["given_name"] != "Dana" || claims["family_name"] != "R" || claims["name"] != "Dana R" || claims["preferred_username"] != "dn" {
		t.Fatalf("named sign-up's token: %v", claims)
	}

	plain := r.idTokenClaims(r.signup("plain", "pw-plain-123", "plain@example.test"))
	for _, k := range []string{"given_name", "family_name", "name"} {
		if _, ok := plain[k]; ok {
			t.Fatalf("an unnamed user's token carries %s: %v", k, plain)
		}
	}
}

// TestSignupRefusesBadName: a name with a control character, or longer
// than 64 characters, is refused (400) and nothing is stored.
func TestSignupRefusesBadName(t *testing.T) {
	r := newFlowRig(t).withNative()
	r.idp.AllowSignup = true
	for _, bad := range []string{"bad\nname", strings.Repeat("a", 65)} {
		form := authParams(nil)
		for k, v := range map[string]string{"username": "bad", "password": "pw-bad-1234", "email": "bad@example.test", "given_name": bad} {
			form.Set(k, v)
		}

		resp, err := r.http.PostForm(r.srv.URL+"/signup", form)
		if err != nil {
			t.Fatal(err)
		}

		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("name %q: %d", bad, resp.StatusCode)
		}
	}

	if _, err := r.idp.Users.Get(context.Background(), "bad"); err == nil {
		t.Fatal("a refused sign-up was stored")
	}
}

// TestStoreMigratesAnExistingFile: a users file from before the name
// columns opens, keeps its rows (read with empty names), and takes names
// from then on.
func TestStoreMigratesAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}

	for _, stmt := range []string{
		`CREATE TABLE users (username TEXT PRIMARY KEY, email TEXT NOT NULL UNIQUE, password_hash TEXT NOT NULL,
			subject TEXT NOT NULL DEFAULT '', firm TEXT NOT NULL DEFAULT '', scope TEXT NOT NULL DEFAULT '', groups TEXT,
			claims TEXT NOT NULL DEFAULT '{}', origin TEXT NOT NULL, created_at INTEGER NOT NULL)`,
		`INSERT INTO users (username, email, password_hash, origin, created_at) VALUES ('ana', 'ana@example.test', 'x', 'signup', 1)`,
	} {
		if _, err := old.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}

	_ = old.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	for range 2 { // twice: the migration is idempotent
		s, err := OpenStore(path)
		if err != nil {
			t.Fatalf("open the old file: %v", err)
		}

		u, err := s.Get(ctx, "ana")
		if err != nil || u.Email != "ana@example.test" || u.FullName() != "" {
			t.Fatalf("the old row: %+v %v", u, err)
		}

		_ = s.Close()
	}

	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}

	defer s.Close()
	s.cost = 4
	if err := s.Create(ctx, User{Username: "bo", Email: "bo@example.test", GivenName: "Bo", FamilyName: "Lee", Origin: OriginCLI}, "pw-bo-1234"); err != nil {
		t.Fatal(err)
	}

	if u, _ := s.Get(ctx, "bo"); u.FullName() != "Bo Lee" {
		t.Fatalf("a new row's names: %+v", u)
	}
}
