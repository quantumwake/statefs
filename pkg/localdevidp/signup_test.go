package localdevidp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// signup posts the sign-up page, carrying the rig's authorization request.
func (r *flowRig) signup(username, password, email string) *http.Response {
	r.t.Helper()
	form := authParams(nil)
	form.Set("username", username)
	form.Set("password", password)
	form.Set("email", email)
	resp, err := r.http.PostForm(r.srv.URL+"/signup", form)
	if err != nil {
		r.t.Fatal(err)
	}

	r.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (r *flowRig) get(path string) (int, string) {
	r.t.Helper()
	resp, err := r.http.Get(r.srv.URL + path)
	if err != nil {
		r.t.Fatal(err)
	}

	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (r *flowRig) idTokenClaims(resp *http.Response) map[string]any {
	r.t.Helper()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		r.t.Fatalf("sign-in answered %d, want a redirect: %s", resp.StatusCode, body)
	}

	loc, _ := url.Parse(resp.Header.Get("Location"))
	status, out, _ := r.redeem(grantForm(loc.Query().Get("code"), nil), "")
	if status != http.StatusOK {
		r.t.Fatalf("redeem: %d %v", status, out)
	}

	return payloadOf(r.t, out["id_token"].(string))
}

// errText is the page's error line.
func errText(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, _ := io.ReadAll(resp.Body)
	_, after, ok := strings.Cut(string(body), `<div class="err">`)
	if !ok {
		return ""
	}

	text, _, _ := strings.Cut(after, "</div>")
	return text
}

// With sign-up off (the default) /signup is 404 and neither sign-in page
// offers it.
func TestSignupOffByDefault(t *testing.T) {
	r := newFlowRig(t).withNative()
	if r.idp.AllowSignup {
		t.Fatal("sign-up is on by default")
	}

	if status, _ := r.get("/signup?" + authParams(nil).Encode()); status != http.StatusNotFound {
		t.Fatalf("GET /signup: %d", status)
	}

	if resp := r.signup("ana", "pw-ana-123", "ana@example.test"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /signup: %d", resp.StatusCode)
	}

	for _, path := range []string{"/authorize?" + authParams(nil).Encode(), "/device"} {
		if _, body := r.get(path); strings.Contains(body, "/signup") {
			t.Fatalf("%s offers sign-up while it is off", path)
		}
	}

	// The old sign-in form's action=signup creates nobody.
	form := authParams(nil)
	form.Set("username", "ana")
	form.Set("password", "pw-ana-123")
	form.Set("action", "signup")
	resp, err := r.http.PostForm(r.srv.URL+"/authorize", form)
	if err != nil {
		t.Fatal(err)
	}

	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("action=signup on /authorize: %d", resp.StatusCode)
	}
}

// TestSignupSignsInAtOnceAsAStranger: with sign-up on, the page is linked
// from the sign-in pages; a sign-up is signed in by the same request; its
// id_token carries sub, the email, email_verified true, and no tenant
// scope.
func TestSignupSignsInAtOnceAsAStranger(t *testing.T) {
	r := newFlowRig(t).withNative()
	r.idp.AllowSignup = true
	for _, path := range []string{"/authorize?" + authParams(nil).Encode(), "/device"} {
		if _, body := r.get(path); !strings.Contains(body, `href="/signup`) {
			t.Fatalf("%s does not offer sign-up", path)
		}
	}

	if status, body := r.get("/signup?" + authParams(nil).Encode()); status != http.StatusOK || !strings.Contains(body, `name="email"`) {
		t.Fatalf("GET /signup: %d", status)
	}

	claims := r.idTokenClaims(r.signup("Ana", "pw-ana-123", "Ana@Example.test"))
	want := map[string]any{"sub": StableSubject("ana"), "email": "ana@example.test", "email_verified": true, "scope": "openid",
		LocalDevelopmentClaim: true}
	for k, v := range want {
		if claims[k] != v {
			t.Fatalf("%s = %v, want %v (%v)", k, claims[k], v, claims)
		}
	}

	// Signed up, then signed in again with the password; the wrong one is refused.
	if resp := r.login(authParams(nil), "ana", "wrong-password"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", resp.StatusCode)
	}

	if c := r.idTokenClaims(r.login(authParams(nil), "ana", "pw-ana-123")); c["sub"] != StableSubject("ana") || c["email"] != "ana@example.test" {
		t.Fatalf("sign-in after sign-up: %v", c)
	}

	// A standalone sign-up (from the device page) creates the account only.
	form := url.Values{"username": {"cy"}, "password": {"pw-cy-1234"}, "email": {"cy@example.test"}}
	resp, err := r.http.PostForm(r.srv.URL+"/signup", form)
	if err != nil {
		t.Fatal(err)
	}

	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || !strings.Contains(string(body), "Account created") {
		t.Fatalf("standalone sign-up: %d %s", resp.StatusCode, body)
	}

	if _, err := r.idp.Users.Get(context.Background(), "cy"); err != nil {
		t.Fatalf("standalone sign-up stored nothing: %v", err)
	}
}

func TestSignupRefusals(t *testing.T) {
	r := newFlowRig(t)
	r.idp.AllowSignup = true
	cases := []struct {
		name, user, pw, email string
		status                int
	}{
		{"a taken username", "alice", "pw-long-enough", "new@example.test", http.StatusConflict},
		{"a taken email, any case", "newbie", "pw-long-enough", "ALICE@example.test", http.StatusConflict},
		{"no password", "dan", "", "dan@example.test", http.StatusBadRequest},
		{"a short password", "dan", "short", "dan@example.test", http.StatusBadRequest},
		{"a password past bcrypt's 72 bytes", "dan", strings.Repeat("x", 73), "dan@example.test", http.StatusBadRequest},
		{"no email", "dan", "pw-long-enough", "", http.StatusBadRequest},
		{"two at signs", "erin", "pw-long-enough", "a@b@c.test", http.StatusBadRequest},
		{"no domain", "fay", "pw-long-enough", "fay@", http.StatusBadRequest},
		{"a domain with no dot", "fay", "pw-long-enough", "fay@localhost", http.StatusBadRequest},
		{"a bad username", "-bad", "pw-long-enough", "bad@example.test", http.StatusBadRequest},
	}
	for _, c := range cases {
		if resp := r.signup(c.user, c.pw, c.email); resp.StatusCode != c.status {
			t.Fatalf("%s: %d, want %d", c.name, resp.StatusCode, c.status)
		}
	}

	if n, _ := r.idp.Users.Count(context.Background()); n != 2 {
		t.Fatalf("a refused sign-up stored a user: %d users", n)
	}

	// An unregistered client is refused on the page, never redirected to.
	form := authParams(map[string]string{"redirect_uri": "http://evil.example/cb"})
	form.Set("username", "gil")
	form.Set("password", "pw-long-enough")
	form.Set("email", "gil@example.test")
	resp, err := r.http.PostForm(r.srv.URL+"/signup", form)
	if err != nil {
		t.Fatal(err)
	}

	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
		t.Fatalf("an unregistered redirect: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// An unknown username and a wrong password get the same refusal, on the
// browser sign-in and on the device page.
func TestUnknownUserAndWrongPasswordRefusedAlike(t *testing.T) {
	r := newFlowRig(t).withNative()
	unknown := r.login(authParams(nil), "nobody", testPassword)
	wrong := r.login(authParams(nil), "alice", "wrong-password")
	if unknown.StatusCode != http.StatusUnauthorized || wrong.StatusCode != unknown.StatusCode {
		t.Fatalf("statuses: unknown %d, wrong %d", unknown.StatusCode, wrong.StatusCode)
	}

	if a, b := errText(t, unknown), errText(t, wrong); a == "" || a != b {
		t.Fatalf("messages differ: %q vs %q", a, b)
	}

	uc := r.startDevice("openid")["user_code"].(string)
	s1, b1 := r.devicePage(uc, "nobody", testPassword, "approve")
	s2, b2 := r.devicePage(uc, "alice", "wrong-password", "approve")
	if s1 != http.StatusUnauthorized || s2 != s1 || !strings.Contains(b1, ErrBadCredentials.Error()) || !strings.Contains(b2, ErrBadCredentials.Error()) {
		t.Fatalf("device page: %d %d", s1, s2)
	}
}

// A removed user's code and refresh token answer invalid_grant: the
// token response reads the row again.
func TestRemovedUserCannotRedeem(t *testing.T) {
	r := newFlowRig(t).withNative()
	code, _ := r.code("bob")
	rt := r.deviceSignIn("bob", "openid offline_access")["refresh_token"].(string)
	if err := r.idp.Users.Remove(context.Background(), "bob"); err != nil {
		t.Fatal(err)
	}

	if status, out, _ := r.redeem(grantForm(code, nil), ""); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("code after removal: %d %v", status, out)
	}

	if status, out := r.refresh(rt, nil); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("refresh after removal: %d %v", status, out)
	}

	if resp := r.login(authParams(nil), "bob", testPassword); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("sign-in after removal: %d", resp.StatusCode)
	}
}

// No store, nobody signs in.
func TestNoStoreSignsNobodyIn(t *testing.T) {
	r := newFlowRig(t)
	r.idp.Users = nil
	if resp := r.login(authParams(nil), "alice", testPassword); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("sign-in with no store: %d", resp.StatusCode)
	}
}

// With mint off (the default) the mint form is 404, name= included; the
// grants still answer.
func TestMintFormOffByDefault(t *testing.T) {
	r := newFlowRig(t)
	if r.idp.AllowMint {
		t.Fatal("mint is on by default")
	}

	r.idp.Seed = map[string]SeedUser{"alice": {User: "alice"}}
	for _, form := range []url.Values{{"user": {"mallory"}, "scope": {"statefs:demo:mallory:active"}}, {"name": {"alice"}}, {}} {
		if status, out, _ := r.redeem(form, ""); status != http.StatusNotFound || out["id_token"] != nil {
			t.Fatalf("%v: %d %v", form, status, out)
		}
	}

	code, _ := r.code("alice")
	if status, _, _ := r.redeem(grantForm(code, nil), ""); status != http.StatusOK {
		t.Fatalf("the code grant with mint off: %d", status)
	}
}

// The store: persistence across reopen, unique names and emails, no
// hash out, idempotent seeding, a refused seed without a password, and a
// file others may read refused.
func TestStore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "users.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}

	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("store mode %04o", info.Mode().Perm())
	}

	addUser(t, s, User{Username: "Ana", Email: "Ana@Example.test", Groups: []string{"g1"}, Claims: map[string]string{"agentid": "a1"}}, "pw-ana-123")
	if err := s.Create(ctx, User{Username: "ana", Email: "x@example.test", Origin: OriginCLI}, "pw-ana-123"); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("taken username: %v", err)
	}

	if err := s.Create(ctx, User{Username: "ann", Email: "ANA@example.test", Origin: OriginCLI}, "pw-ana-123"); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("taken email: %v", err)
	}

	if _, err := s.Authenticate(ctx, "ana", "wrong-password"); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("wrong password: %v", err)
	}

	if _, err := s.Authenticate(ctx, "nobody", "pw-ana-123"); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("unknown user: %v", err)
	}

	seed := map[string]SeedUser{"check": {User: "check", Password: "pw-check-1", Scope: "openid statefs:demo:check:active"}}
	for i := 0; i < 2; i++ {
		if err := SeedStore(ctx, s, seed, ""); err != nil {
			t.Fatalf("seed run %d: %v", i, err)
		}
	}

	if err := SeedStore(ctx, s, map[string]SeedUser{"nopw": {User: "nopw"}}, ""); err == nil {
		t.Fatal("a seed user with no password was stored")
	}

	s.Close()
	s, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}

	defer s.Close()
	u, err := s.Authenticate(ctx, "ANA", "pw-ana-123")
	if err != nil || u.Email != "ana@example.test" || len(u.Groups) != 1 || u.Claims["agentid"] != "a1" {
		t.Fatalf("after reopen: %+v %v", u, err)
	}

	users, err := s.List(ctx)
	if err != nil || len(users) != 2 || users[1].Username != "check" || users[1].Origin != OriginSeed || users[1].Scope != "openid statefs:demo:check:active" {
		t.Fatalf("list: %+v %v", users, err)
	}

	if users[1].Groups != nil {
		t.Fatalf("a seed user with no groups came back with %v", users[1].Groups)
	}

	if err := s.Remove(ctx, "check"); err != nil {
		t.Fatal(err)
	}

	if err := s.Remove(ctx, "check"); !errors.Is(err, ErrNoUser) {
		t.Fatalf("second remove: %v", err)
	}

	loose := filepath.Join(t.TempDir(), "loose.db")
	if err := os.WriteFile(loose, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenStore(loose); err == nil {
		t.Fatal("a world-readable store was opened")
	}
}

// The -login-scope template applies to a user with no scope of its own.
func TestLoginScopeTemplate(t *testing.T) {
	r := newFlowRig(t)
	r.idp.LoginScope = "statefs:demo:{user}:active"
	if c := r.idTokenClaims(r.login(authParams(nil), "alice", testPassword)); c["scope"] != "openid statefs:demo:alice:active" {
		t.Fatalf("scope: %v", c["scope"])
	}
}
