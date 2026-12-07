// signup.go is the MOCK provider's sign-up page, for RFC-0031's accounts
// in local development. It exists only when the provider runs with
// -allow-signup (AllowSignup); otherwise GET and POST /signup answer 404
// and neither sign-in page offers it.
//
// The page takes a username, an email, an optional first and last name
// and a password (MinPasswordLen to MaxPasswordLen bytes) and writes a user row (store.go, origin
// "signup"). Reached from the sign-in page it carries that page's
// authorization request, and a successful sign-up is signed in at once:
// the provider issues the code and redirects, as a real provider with
// open sign-up does. Reached on its own (from the device page, or typed)
// it only creates the account and says so.
//
// An email in the username box: a person often types their email where
// the page asks for a username. When the username box holds an email
// (usernameFromEmail), the page takes the username from the email's local
// part, made safe for usernameRe ("Ana.Li+x@example.test" becomes
// "ana.li-x"), with "-2", "-3", ... appended while the name is taken. When
// the email box is empty, the typed email is also the account's email;
// when it is filled, the page keeps it. A username that is still refused
// shows its error under the username field, with what was typed.
//
// What a signed-up user is: its id_token names it by
// StableSubject(username), carries the email it typed with
// email_verified true, and scope "openid" plus the provider's LoginScope
// (none by default) — no statefs:<tenant>:… scope, so the directory seats
// it nowhere and it arrives as an account with no seat, as a stranger
// signing up at a real provider would. A taken username or email is
// refused. At most MaxSignups users may exist before the page refuses.
package localdevidp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// DefaultEmailDomain is the domain of the email a seed user gets when its
// seed names none.
const DefaultEmailDomain = "localdev.test"

var (
	errNoStore     = errors.New("the provider has no user store")
	errSignupsFull = errors.New("the mock provider holds too many users; remove some (statefs-localdev-idp user remove)")
)

// signupForm is what the sign-up page posts (the password apart).
type signupForm struct {
	username, email, givenName, familyName string
}

// maxUsernameLen is the longest name usernameRe accepts.
const maxUsernameLen = 63

// maxDerivedTries bounds the "-2", "-3", ... suffixes a username taken
// from an email tries before the page says the name is taken.
const maxDerivedTries = 100

// signUp records a new user from the sign-up page and answers the
// username it stored: the typed one, or the one taken from an email in
// the username box.
func (p *IdP) signUp(ctx context.Context, f signupForm, password string) (string, error) {
	if p.Users == nil {
		return "", errNoStore
	}

	n, err := p.Users.Count(ctx)
	if err != nil {
		return "", err
	}

	if n >= MaxSignups {
		return "", errSignupsFull
	}

	f, derived := f.withEmailUsername()
	if derived {
		if f.username, err = p.freeUsername(ctx, f.username); err != nil {
			return "", err
		}
	}

	err = p.Users.Create(ctx, User{Username: f.username, Email: f.email, GivenName: f.givenName, FamilyName: f.familyName,
		Origin: OriginSignup}, password)
	return f.username, err
}

// withEmailUsername answers the form with an email in the username box
// turned into a username, and whether it did so. An empty email box takes
// the typed email.
func (f signupForm) withEmailUsername() (signupForm, bool) {
	if !emailShaped(f.username) {
		return f, false
	}

	if f.email == "" {
		f.email = f.username
	}

	f.username = usernameFromEmail(f.username)
	return f, true
}

// emailShaped answers whether s looks like an email: exactly one '@',
// with something on both sides. A username never holds '@'.
func emailShaped(s string) bool {
	local, domain, ok := strings.Cut(s, "@")
	return ok && local != "" && domain != "" && !strings.Contains(domain, "@")
}

// usernameFromEmail makes a username from an email's local part: lower
// case, each character usernameRe does not allow replaced by '-', leading
// '.', '_' and '-' removed, at most maxUsernameLen long. A local part with
// nothing left is "user".
func usernameFromEmail(email string) string {
	local, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	name := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			return r
		}

		return '-'
	}, local)
	name = strings.TrimLeft(name, "._-")
	if len(name) > maxUsernameLen {
		name = name[:maxUsernameLen]
	}

	if name == "" {
		return "user"
	}

	return name
}

// withSuffix answers base with "-n" appended, base cut so the whole stays
// within maxUsernameLen.
func withSuffix(base string, n int) string {
	suffix := fmt.Sprintf("-%d", n)
	if len(base)+len(suffix) > maxUsernameLen {
		base = base[:maxUsernameLen-len(suffix)]
	}

	return base + suffix
}

// freeUsername answers base when no user has it, else the first free
// base-2, base-3, ... A race with another sign-up for the same name ends
// in the store's ErrUsernameTaken, as for a typed name.
func (p *IdP) freeUsername(ctx context.Context, base string) (string, error) {
	for n := 1; n <= maxDerivedTries; n++ {
		name := base
		if n > 1 {
			name = withSuffix(base, n)
		}

		_, err := p.Users.Get(ctx, name)
		if errors.Is(err, ErrNoUser) {
			return name, nil
		}

		if err != nil {
			return "", err
		}
	}

	return "", ErrUsernameTaken
}

// handleSignupGet renders the sign-up page: with an authorization
// request it signs in afterwards, without one it only creates the account.
func (p *IdP) handleSignupGet(w http.ResponseWriter, r *http.Request) {
	if !p.AllowSignup {
		http.NotFound(w, r)
		return
	}

	a := readAuthRequest(r.URL.Query())
	if err := p.checkSignupRequest(a); err != nil {
		p.refuseOrRedirect(w, r, a, err)
		return
	}

	p.renderSignup(w, http.StatusOK, a, pageData{}, "")
}

func (p *IdP) handleSignupPost(w http.ResponseWriter, r *http.Request) {
	if !p.AllowSignup {
		http.NotFound(w, r)
		return
	}

	if err := r.ParseForm(); err != nil {
		p.renderPage(w, http.StatusBadRequest, pageData{Error: "bad form"})
		return
	}

	a := readAuthRequest(r.PostForm)
	if err := p.checkSignupRequest(a); err != nil {
		p.refuseOrRedirect(w, r, a, err)
		return
	}

	f := signupForm{
		username:   strings.ToLower(strings.TrimSpace(r.PostForm.Get("username"))),
		email:      strings.ToLower(strings.TrimSpace(r.PostForm.Get("email"))),
		givenName:  strings.TrimSpace(r.PostForm.Get("given_name")),
		familyName: strings.TrimSpace(r.PostForm.Get("family_name")),
	}
	username, err := p.signUp(r.Context(), f, r.PostForm.Get("password"))
	if err != nil {
		typed := pageData{Username: r.PostForm.Get("username"), Email: r.PostForm.Get("email"),
			GivenName: r.PostForm.Get("given_name"), FamilyName: r.PostForm.Get("family_name")}
		msg := signupMessage(err)
		if usernameErr(err) {
			typed.UsernameError, msg = msg, ""
		}

		p.renderSignup(w, signupStatus(err), a, typed, msg)
		return
	}

	if a.ClientID == "" {
		p.renderSignupDone(w, username)
		return
	}

	p.redirectWithCode(w, r, a, username)
}

// checkSignupRequest: no client_id is a standalone sign-up; otherwise the
// request must pass the sign-in page's checks.
func (p *IdP) checkSignupRequest(a authRequest) error {
	if a.ClientID == "" && a.RedirectURI == "" {
		return nil
	}

	return p.check(a)
}

// usernameErr answers whether err is about the username: the page shows
// it under the username field, not at the top.
func usernameErr(err error) bool {
	return errors.Is(err, ErrBadUsername) || errors.Is(err, ErrUsernameTaken)
}

func signupStatus(err error) int {
	switch {
	case errors.Is(err, ErrUsernameTaken), errors.Is(err, ErrEmailTaken):
		return http.StatusConflict
	case errors.Is(err, errSignupsFull), errors.Is(err, errNoStore):
		return http.StatusServiceUnavailable
	case errors.Is(err, ErrBadUsername), errors.Is(err, ErrBadEmail), errors.Is(err, ErrBadName), errors.Is(err, ErrPasswordPolicy):
		return http.StatusBadRequest
	}

	return http.StatusInternalServerError
}

// signupMessage is what the page says; a store fault says nothing more.
func signupMessage(err error) string {
	if signupStatus(err) == http.StatusInternalServerError {
		return "could not create the account"
	}

	return err.Error()
}
