package localdevidp

import (
	"context"
	"html"
	"io"
	"net/http"
	"strings"
	"testing"
)

// fieldErr is the sign-up page's error under the username field ("" when
// none), unescaped.
func fieldErr(t *testing.T, body string) string {
	t.Helper()
	_, after, ok := strings.Cut(body, `<div class="ferr" id="username-error" role="alert">`)
	if !ok {
		return ""
	}

	text, _, _ := strings.Cut(after, "</div>")
	return html.UnescapeString(text)
}

func bodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

func TestUsernameFromEmail(t *testing.T) {
	long := strings.Repeat("a", 80)
	cases := map[string]string{
		"test@test.com":         "test",
		"Ana.Li+x@example.test": "ana.li-x",
		"-._dan@example.test":   "dan",
		"+++@example.test":      "user",
		"ünï@example.test":      "n-",
		long + "@example.test":  long[:maxUsernameLen],
		"  Ed_W@Example.Test  ": "ed_w",
	}
	for in, want := range cases {
		got := usernameFromEmail(in)
		if got != want || !usernameRe.MatchString(got) {
			t.Fatalf("usernameFromEmail(%q) = %q, want %q", in, got, want)
		}
	}

	if got := withSuffix(long[:maxUsernameLen], 12); len(got) != maxUsernameLen || !strings.HasSuffix(got, "-12") || !usernameRe.MatchString(got) {
		t.Fatalf("withSuffix past the limit: %q", got)
	}

	for _, s := range []string{"ana", "a@b@c.test", "@example.test", "ana@"} {
		if emailShaped(s) {
			t.Fatalf("emailShaped(%q)", s)
		}
	}
}

// An email in the username box with the email box empty: the email is
// the account's email, the username is its local part, and a taken name
// gets -2, -3.
func TestSignupEmailInUsernameBox(t *testing.T) {
	r := newFlowRig(t)
	r.idp.AllowSignup = true
	claims := r.idTokenClaims(r.signup("Test@Test.com", "pw-test-1234", ""))
	if claims["preferred_username"] != "test" || claims["email"] != "test@test.com" || claims["sub"] != StableSubject("test") {
		t.Fatalf("claims: %v", claims)
	}

	for i, want := range []string{"test-2", "test-3"} {
		email := []string{"test@other.example", "test@third.example"}[i]
		if c := r.idTokenClaims(r.signup(email, "pw-test-1234", "")); c["preferred_username"] != want || c["email"] != email {
			t.Fatalf("collision %d: %v", i, c)
		}
	}

	// A taken email is still refused, at the top of the page.
	resp := r.signup("test@test.com", "pw-test-1234", "")
	if resp.StatusCode != http.StatusConflict || !strings.Contains(errText(t, resp), "email") {
		t.Fatalf("a taken email: %d", resp.StatusCode)
	}
}

// Both boxes filled and an '@' in the username: the username is the
// local part, the typed email stays.
func TestSignupEmailInUsernameBoxKeepsTypedEmail(t *testing.T) {
	r := newFlowRig(t)
	r.idp.AllowSignup = true
	c := r.idTokenClaims(r.signup("Ana.Li+x@example.test", "pw-ana-1234", "Work@Example.test"))
	if c["preferred_username"] != "ana.li-x" || c["email"] != "work@example.test" {
		t.Fatalf("claims: %v", c)
	}

	u, err := r.idp.Users.Get(context.Background(), "ana.li-x")
	if err != nil || u.Email != "work@example.test" {
		t.Fatalf("stored: %+v %v", u, err)
	}
}

// A refused username shows its error under the username field, keeps
// what was typed, and the page shows the rule before any submit.
func TestSignupUsernameFieldError(t *testing.T) {
	r := newFlowRig(t)
	r.idp.AllowSignup = true
	_, page := r.get("/signup")
	if !strings.Contains(page, `id="username-hint"`) || !strings.Contains(html.UnescapeString(page), "start with a letter or digit") {
		t.Fatal("the sign-up page shows no username hint")
	}

	if strings.Contains(page, `autocomplete="email" required`) {
		t.Fatal("the email box is required, so an email in the username box alone cannot be sent")
	}

	resp := r.signup("Bad Name!", "pw-long-enough", "bad@example.test")
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusBadRequest || fieldErr(t, body) != UsernameRule {
		t.Fatalf("a bad username: %d %q", resp.StatusCode, fieldErr(t, body))
	}

	if !strings.Contains(body, `value="Bad Name!"`) || !strings.Contains(body, `value="bad@example.test"`) || !strings.Contains(body, `aria-invalid="true"`) {
		t.Fatal("the page did not keep what was typed")
	}

	if strings.Contains(body, `<div class="err">`) {
		t.Fatal("a username error also shows at the top")
	}

	resp = r.signup("alice", "pw-long-enough", "new@example.test")
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusConflict || fieldErr(t, body) != ErrUsernameTaken.Error() {
		t.Fatalf("a taken username: %d %q", resp.StatusCode, fieldErr(t, body))
	}
}

// Sign-in with an email: the browser page and the device page find the
// user by email; an unknown email is refused as an unknown username is.
func TestSignInWithEmail(t *testing.T) {
	r := newFlowRig(t).withNative()
	if c := r.idTokenClaims(r.login(authParams(nil), "ALICE@example.test", testPassword)); c["preferred_username"] != "alice" || c["sub"] != StableSubject("alice") {
		t.Fatalf("sign-in by email: %v", c)
	}

	unknown := r.login(authParams(nil), "nobody@example.test", testPassword)
	wrong := r.login(authParams(nil), "alice@example.test", "wrong-password")
	if unknown.StatusCode != http.StatusUnauthorized || wrong.StatusCode != http.StatusUnauthorized || errText(t, unknown) != errText(t, wrong) {
		t.Fatalf("unknown email %d, wrong password %d", unknown.StatusCode, wrong.StatusCode)
	}

	if resp := r.login(authParams(nil), "not a name", testPassword); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("neither a username nor an email: %d", resp.StatusCode)
	}

	uc := r.startDevice("openid")["user_code"].(string)
	if status, body := r.devicePage(uc, "bob@example.test", testPassword, "approve"); status != http.StatusOK || !strings.Contains(body, "signed in as bob") {
		t.Fatalf("device page by email: %d %s", status, body)
	}

	// A signed-up user signs in with the email it typed in the username box.
	r.idp.AllowSignup = true
	r.idTokenClaims(r.signup("test@test.com", "pw-test-1234", ""))
	if c := r.idTokenClaims(r.login(authParams(nil), "test@test.com", "pw-test-1234")); c["preferred_username"] != "test" {
		t.Fatalf("sign-in after an email sign-up: %v", c)
	}
}
