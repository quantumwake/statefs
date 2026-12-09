// authorize.go is the provider's browser sign-in: the OpenID Connect
// authorization-code flow with PKCE, so a console can send a person here
// and get an id_token back exactly as it would from a real provider. The
// console is a GENERIC OIDC public client; this file is the only
// local-development part. A real provider replaces it by configuration
// when it is any OpenID Connect provider that supports public clients with PKCE (no client secret); none is
// named here as verified.
//
// The flow, as a real provider runs it:
//
//  1. GET /authorize?response_type=code&client_id=&redirect_uri=&state=
//     &nonce=&code_challenge=&code_challenge_method=S256&scope=openid
//     renders the MOCK sign-in page. client_id must be registered and
//     redirect_uri must be one of its exact URIs (a native client's
//     loopback URIs match on any port, native.go); otherwise the page says
//     so and nothing is redirected anywhere (an open redirector is how a
//     code leaks). PKCE S256 is required: a public client has no secret,
//     so the verifier is what proves the code's redeemer started the flow.
//  2. POST /authorize (the page's form) takes a username (or the user's
//     email, signInName) and password and
//     signs in only a REGISTERED user (store.go) whose password matches;
//     an unknown username and a wrong password get the same refusal. It
//     issues a random, single-use code (CodeTTL) bound to the client, the
//     redirect_uri, the challenge, the nonce and the username, and 302s to
//     redirect_uri?code=&state=. With -allow-signup the page also links to
//     the sign-up page (signup.go), which signs a new user in the same way.
//  3. POST /token grant_type=authorization_code&code=&redirect_uri=
//     &client_id=&code_verifier= redeems the code once (it is deleted on
//     first sight, whatever the outcome) and answers {"id_token": ...},
//     with a refresh_token when the scope asked for offline_access
//     (refresh.go).
//     The browser calls it directly, so the code grant, and discovery,
//     answer CORS for the registered clients' origins only.
//
// What the id_token says (loginClaims, from the user's row, read again at
// every token response, so a removed user's code or refresh token is
// refused): aud is the client_id (the directory's issuer "audience" must
// be the console's client_id), sub is the row's subject or a stable
// function of the username (the same name always comes back as the same
// person), email is the row's with email_verified true, nonce is the one
// the console sent, and scope is the row's own scope, or "openid" plus
// LoginScope with the username in place of {user}. LoginScope is empty by
// default, so an ordinary user carries no tenant scope and a directory
// "scopes" rule seats it nowhere; a seed row that carries
// "statefs:demo:<user>:active" is seated by such a rule. The provider
// never grants the scopes a client asks for: a scopes rule is safe only
// with a provider that decides them itself.
package localdevidp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// CodeTTL is how long an authorization code may wait to be redeemed.
const CodeTTL = 60 * time.Second

// DefaultLoginScope is what a sign-in's id_token adds to "openid" for a
// user whose row names no scope of its own ({user} is the username):
// nothing, so an ordinary user carries no tenant scope.
const DefaultLoginScope = ""

// usernameRe is what the mock sign-in accepts, after lowercasing: a name
// that is safe inside a space-separated, ':'-delimited scope item and as
// a seat name.
var usernameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// verifierRe is RFC 7636's code_verifier: 43 to 128 unreserved characters.
var verifierRe = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

// Client is one registered OIDC client: a browser client of the
// authorization-code flow, or a NATIVE public client (native.go) that
// also gets loopback redirects on any port and the device grant.
type Client struct {
	ID           string
	RedirectURIs []string // exact matches only; no wildcards (a native client's loopback URIs match on any port)
	Origins      []string // CORS origins; empty = the redirect URIs' origins (a native client has none)
	Native       bool     // a native public client: RFC 8252 loopback redirects, the RFC 8628 device grant, no CORS
}

// ParseClient reads the -client flag form:
//
//	<client_id>=<redirect_uri>[,<redirect_uri>...]   a browser client, exact URIs
//	<client_id>=native[,<loopback_uri>...]            a native client (default URIs: NativeDefaultRedirectURIs)
//
// A browser client's redirect URIs must be absolute http(s) URLs with no
// fragment and no wildcard; a native client's must be loopback IP
// literals (checkNativeRedirectURI).
func ParseClient(v string) (Client, error) {
	id, uris, ok := strings.Cut(v, "=")
	if !ok || id == "" || uris == "" {
		return Client{}, errors.New("want <client_id>=<redirect_uri>[,<redirect_uri>...] or <client_id>=native[,<loopback_uri>...]")
	}

	c := Client{ID: id}
	for _, u := range strings.Split(uris, ",") {
		if u == "native" {
			c.Native = true
			continue
		}

		c.RedirectURIs = append(c.RedirectURIs, u)
	}

	if err := c.checkRedirectURIs(); err != nil {
		return Client{}, err
	}

	return c, nil
}

// checkRedirectURIs holds each registered URI to its client's kind.
func (c Client) checkRedirectURIs() error {
	check := checkRedirectURI
	if c.Native {
		check = checkNativeRedirectURI
	}

	for _, u := range c.RedirectURIs {
		if err := check(u); err != nil {
			return err
		}
	}

	return nil
}

func checkRedirectURI(raw string) error {
	if strings.Contains(raw, "*") {
		return fmt.Errorf("redirect_uri %q: no wildcards", raw)
	}

	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("redirect_uri %q: want an absolute http(s) URL", raw)
	}

	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("redirect_uri %q: no fragment", raw)
	}

	return nil
}

// origin answers scheme://host of a URL ("" when it does not parse).
func origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}

	return u.Scheme + "://" + u.Host
}

func (c Client) allowsRedirect(uri string) bool {
	for _, u := range c.RedirectURIs {
		if u == uri || (c.Native && loopbackMatches(u, uri)) {
			return true
		}
	}

	return false
}

// origins answers the client's CORS origins: none for a native client,
// which is no browser page.
func (c Client) origins() []string {
	if c.Native {
		return nil
	}

	if len(c.Origins) > 0 {
		return c.Origins
	}

	out := make([]string, 0, len(c.RedirectURIs))
	for _, u := range c.RedirectURIs {
		out = append(out, origin(u))
	}

	return out
}

// RegisterClient adds (or replaces) a client. A native client with no
// redirect URIs gets NativeDefaultRedirectURIs.
func (p *IdP) RegisterClient(c Client) error {
	if c.Native && len(c.RedirectURIs) == 0 {
		c.RedirectURIs = append([]string(nil), NativeDefaultRedirectURIs...)
	}

	if c.ID == "" || len(c.RedirectURIs) == 0 {
		return errors.New("localdevidp: a client needs an id and at least one redirect_uri")
	}

	if err := c.checkRedirectURIs(); err != nil {
		return fmt.Errorf("localdevidp: client %s: %w", c.ID, err)
	}

	p.flow.mu.Lock()
	defer p.flow.mu.Unlock()
	if p.flow.clients == nil {
		p.flow.clients = map[string]Client{}
	}

	p.flow.clients[c.ID] = c
	return nil
}

func (p *IdP) client(id string) (Client, bool) {
	p.flow.mu.Lock()
	defer p.flow.mu.Unlock()
	c, ok := p.flow.clients[id]
	return c, ok
}

// allowedOrigin answers whether origin is one of a registered client's.
func (p *IdP) allowedOrigin(o string) bool {
	if o == "" {
		return false
	}

	p.flow.mu.Lock()
	defer p.flow.mu.Unlock()
	for _, c := range p.flow.clients {
		for _, allowed := range c.origins() {
			if allowed == o {
				return true
			}
		}
	}

	return false
}

// codeFlow is the sign-ins' state: the registered clients, the
// outstanding codes, the device authorizations (device.go) and the
// refresh tokens (refresh.go). All of it lives in memory, so one replica
// only, and a restart signs everyone out. Each store is capped at
// MaxOutstanding (refresh.go).
type codeFlow struct {
	mu      sync.Mutex
	clients map[string]Client
	codes   map[string]authCode
	device  deviceStore
	refresh map[string]*refreshFamily // by family id
}

// authCode is what one code was issued for.
type authCode struct {
	clientID    string
	redirectURI string
	challenge   string
	nonce       string
	scope       string // the OAuth scope asked for: offline_access earns a refresh token
	username    string
	expires     time.Time
	authTime    time.Time
}

// login is what a token response is for, whichever grant got there: the
// code grant, the device grant, or a refresh of either.
type login struct {
	grant    string // how it got here: authorization_code, the device grant, refresh_token (the activity log)
	clientID string
	username string
	scope    string    // the OAuth scope the client asked for
	nonce    string    // the code grant's, only when its request carried one; never on a refresh
	authTime time.Time // when the person signed in; a refresh keeps it
}

// authRequest is one /authorize request's parameters.
type authRequest struct {
	ResponseType string
	ClientID     string
	RedirectURI  string
	State        string
	Nonce        string
	Challenge    string
	Method       string
	Scope        string
}

func readAuthRequest(v url.Values) authRequest {
	return authRequest{
		ResponseType: v.Get("response_type"), ClientID: v.Get("client_id"), RedirectURI: v.Get("redirect_uri"),
		State: v.Get("state"), Nonce: v.Get("nonce"), Challenge: v.Get("code_challenge"),
		Method: v.Get("code_challenge_method"), Scope: v.Get("scope"),
	}
}

// errNoRedirect is a request whose client or redirect_uri is not
// registered: it is answered on the page, never by a redirect.
type errNoRedirect struct{ msg string }

func (e errNoRedirect) Error() string { return e.msg }

// check validates a request. An errNoRedirect cannot be sent back to the
// client; any other error is sent to the (registered) redirect_uri.
func (p *IdP) check(a authRequest) error {
	c, ok := p.client(a.ClientID)
	if !ok {
		return errNoRedirect{"unknown client_id"}
	}

	if !c.allowsRedirect(a.RedirectURI) {
		return errNoRedirect{"redirect_uri is not registered for this client"}
	}

	if a.ResponseType != "code" {
		return errors.New("response_type must be code")
	}

	if a.Method != "S256" || a.Challenge == "" {
		return errors.New("PKCE is required: code_challenge with code_challenge_method=S256")
	}

	if !hasScope(a.Scope, "openid") {
		return errors.New("scope must include openid")
	}

	return nil
}

func hasScope(scope, want string) bool {
	for _, s := range strings.Fields(scope) {
		if s == want {
			return true
		}
	}

	return false
}

// redirectError sends an OAuth error to the client's redirect_uri.
func redirectError(w http.ResponseWriter, r *http.Request, a authRequest, desc string) {
	u, _ := url.Parse(a.RedirectURI)
	q := u.Query()
	q.Set("error", "invalid_request")
	q.Set("error_description", desc)
	if a.State != "" {
		q.Set("state", a.State)
	}

	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (p *IdP) handleAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	a := readAuthRequest(r.URL.Query())
	if err := p.check(a); err != nil {
		p.refuseOrRedirect(w, r, a, err)
		return
	}

	p.renderLogin(w, http.StatusOK, a, "", "")
}

func (p *IdP) handleAuthorizePost(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		p.renderPage(w, http.StatusBadRequest, pageData{Error: "bad form"})
		return
	}

	a := readAuthRequest(r.PostForm)
	if err := p.check(a); err != nil {
		p.refuseOrRedirect(w, r, a, err)
		return
	}

	typed := strings.ToLower(strings.TrimSpace(r.PostForm.Get("username")))
	username, ok := p.signInName(r.Context(), typed)
	if !ok {
		p.renderLogin(w, http.StatusBadRequest, a, r.PostForm.Get("username"), errBadSignInName.Error())
		return
	}

	if !p.passwordOK(r.Context(), username, r.PostForm.Get("password")) {
		p.recordRefusal("authorization_code", a.ClientID, username)
		p.renderLogin(w, http.StatusUnauthorized, a, typed, ErrBadCredentials.Error())
		return
	}

	p.redirectWithCode(w, r, a, username)
}

// redirectWithCode issues a code for username and sends the browser back
// to the client with it.
func (p *IdP) redirectWithCode(w http.ResponseWriter, r *http.Request, a authRequest, username string) {
	code, err := p.issueCode(a, username)
	if errors.Is(err, errStoreFull) {
		p.renderPage(w, http.StatusServiceUnavailable, pageData{Error: err.Error()})
		return
	}

	if err != nil {
		p.renderPage(w, http.StatusInternalServerError, pageData{Error: "could not issue a code"})
		return
	}

	u, _ := url.Parse(a.RedirectURI)
	q := u.Query()
	q.Set("code", code)
	if a.State != "" {
		q.Set("state", a.State)
	}

	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (p *IdP) refuseOrRedirect(w http.ResponseWriter, r *http.Request, a authRequest, err error) {
	var nr errNoRedirect
	if errors.As(err, &nr) {
		p.renderPage(w, http.StatusBadRequest, pageData{Error: nr.msg})
		return
	}

	redirectError(w, r, a, err.Error())
}

// errBadSignInName refuses a sign-in name that is neither a username nor
// an email.
var errBadSignInName = errors.New("type your username, or the email of your account; " + UsernameRule)

// signInName answers the username a sign-in form names. typed (lower
// case, trimmed) is a username, or the email of a registered user, which
// names that user: emails are unique. ok is false when typed is neither.
// An email no user has comes back as itself; it matches no username
// (usernameRe holds no '@'), so the password check refuses it as it
// refuses an unknown username, with the same answer and the same work.
func (p *IdP) signInName(ctx context.Context, typed string) (string, bool) {
	if usernameRe.MatchString(typed) {
		return typed, true
	}

	if !validEmail(typed) {
		return "", false
	}

	if p.Users == nil {
		return typed, true
	}

	u, err := p.Users.GetByEmail(ctx, typed)
	if err != nil {
		return typed, true
	}

	return u.Username, true
}

// passwordOK answers whether username is a registered user (store.go)
// and password is theirs. No store, an unknown name, a wrong password and
// a store fault are all false: every sign-in path refuses them alike.
func (p *IdP) passwordOK(ctx context.Context, username, password string) bool {
	if p.Users == nil {
		return false
	}

	_, err := p.Users.Authenticate(ctx, username, password)
	return err == nil
}

func (p *IdP) issueCode(a authRequest, username string) (string, error) {
	code, err := randomToken()
	if err != nil {
		return "", err
	}

	now := p.now()
	p.flow.mu.Lock()
	defer p.flow.mu.Unlock()
	if p.flow.codes == nil {
		p.flow.codes = map[string]authCode{}
	}

	for k, c := range p.flow.codes {
		if now.After(c.expires) {
			delete(p.flow.codes, k)
		}
	}

	if len(p.flow.codes) >= MaxOutstanding {
		return "", errStoreFull
	}

	p.flow.codes[code] = authCode{clientID: a.ClientID, redirectURI: a.RedirectURI, challenge: a.Challenge,
		nonce: a.Nonce, scope: a.Scope, username: username, expires: now.Add(CodeTTL), authTime: now}
	return code, nil
}

// takeCode removes and answers a code: a code is redeemable once, and a
// failed attempt spends it too.
func (p *IdP) takeCode(code string) (authCode, bool) {
	p.flow.mu.Lock()
	defer p.flow.mu.Unlock()
	c, ok := p.flow.codes[code]
	delete(p.flow.codes, code)
	return c, ok
}

// oauthError answers the token endpoint's JSON error shape.
func (p *IdP) oauthError(w http.ResponseWriter, status int, code, desc string) {
	p.respond(w, status, map[string]any{"error": code, "error_description": desc})
}

// handleCodeGrant is POST /token with grant_type=authorization_code.
func (p *IdP) handleCodeGrant(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	c, ok := p.takeCode(f.Get("code"))
	if !ok {
		p.oauthError(w, http.StatusBadRequest, "invalid_grant", "unknown or already used code")
		return
	}

	if p.now().After(c.expires) {
		p.oauthError(w, http.StatusBadRequest, "invalid_grant", "code expired")
		return
	}

	if f.Get("client_id") != c.clientID {
		p.oauthError(w, http.StatusBadRequest, "invalid_grant", "code was issued to another client")
		return
	}

	if f.Get("redirect_uri") != c.redirectURI {
		p.oauthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the authorization request")
		return
	}

	verifier := f.Get("code_verifier")
	if !verifierRe.MatchString(verifier) || !challengeMatches(verifier, c.challenge) {
		p.oauthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match code_challenge")
		return
	}

	p.answerLogin(r.Context(), w, login{grant: "authorization_code", clientID: c.clientID, username: c.username, scope: c.scope, nonce: c.nonce, authTime: c.authTime}, "")
}

// answerLogin answers a token response for l: an id_token (LoginTTL), an
// opaque access_token that nothing accepts (OAuth requires the field and
// client libraries refuse a response without it; statefs takes the
// id_token), and, when l asked for offline_access, a refresh token —
// a new family, or the next one of family on a rotation. The user's row
// is read here, so a user removed since signing in gets invalid_grant.
func (p *IdP) answerLogin(ctx context.Context, w http.ResponseWriter, l login, refresh string) {
	u, err := p.loginUser(ctx, l.username)
	if errors.Is(err, ErrNoUser) {
		p.oauthError(w, http.StatusBadRequest, "invalid_grant", "the user no longer exists; sign in again")
		return
	}

	if err != nil {
		p.oauthError(w, http.StatusInternalServerError, "server_error", "user store")
		return
	}

	ttl := p.loginTTL()
	token, err := p.Token(Spec{Claims: p.loginClaims(l, u), TTL: ttl})
	if err != nil {
		p.oauthError(w, http.StatusInternalServerError, "server_error", "mint failed")
		return
	}

	access, err := randomToken()
	if err != nil {
		p.oauthError(w, http.StatusInternalServerError, "server_error", "mint failed")
		return
	}

	body := map[string]any{"id_token": token, "access_token": "mock-" + access, "token_type": "Bearer",
		"expires_in": int(ttl.Seconds()), "note": Banner}
	if refresh == "" && hasScope(l.scope, OfflineAccess) {
		refresh, err = p.newRefreshFamily(l)
		if errors.Is(err, errStoreFull) {
			p.oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", err.Error())
			return
		}

		if err != nil {
			p.oauthError(w, http.StatusInternalServerError, "server_error", "mint failed")
			return
		}
	}

	if refresh != "" {
		body["refresh_token"] = refresh
	}

	p.recordToken(l.grant, l.clientID, l.username, token, refresh != "")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	p.respond(w, http.StatusOK, body)
}

// loginUser reads the signed-in user's row.
func (p *IdP) loginUser(ctx context.Context, username string) (User, error) {
	if p.Users == nil {
		return User{}, ErrNoUser
	}

	return p.Users.Get(ctx, username)
}

// loginTTL is a sign-in's id_token lifetime (LoginTTL, or DefaultTTL).
func (p *IdP) loginTTL() time.Duration {
	if p.LoginTTL > 0 {
		return p.LoginTTL
	}

	return DefaultTTL
}

// randomToken answers 32 random bytes, base64url.
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(b), nil
}

func challengeMatches(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// StableSubject is the sub a browser sign-in names username by: the same
// name always answers the same subject, on every provider start.
func StableSubject(username string) string {
	sum := sha256.Sum256([]byte("statefs-localdev-idp\x00" + username))
	return "localdev-" + hex.EncodeToString(sum[:16])
}

// LoginScopeFor answers the scope a sign-in for username carries when its
// row names none: "openid", plus LoginScope with {user} replaced.
func (p *IdP) LoginScopeFor(username string) string {
	tmpl := strings.TrimSpace(p.LoginScope)
	if tmpl == "" {
		return "openid"
	}

	return "openid " + strings.ReplaceAll(tmpl, "{user}", username)
}

// loginClaims are a sign-in's id_token claims, from the user's row: its
// subject (or StableSubject), firm, scope (or LoginScopeFor), groups,
// claims, and its email with email_verified true — the directory's
// email-bound invitations match on it — plus given_name, family_name and
// name when the row has them. aud is the client_id; a client
// other than the provider's own Audience gets both, [client_id,
// Audience], with azp naming the client (OIDC Core §2), so a directory
// that trusts this issuer under Audience accepts a CLI's token too.
func (p *IdP) loginClaims(l login, u User) map[string]any {
	s := Subject{User: firstNonEmpty(u.Subject, StableSubject(l.username)), Firm: u.Firm, Scope: u.Scope,
		Groups: u.Groups, Claims: u.Claims}
	if s.Scope == "" {
		s.Scope = p.LoginScopeFor(l.username)
	}

	claims := p.SubjectClaims(s)
	claims["aud"] = l.clientID
	if l.clientID != p.Audience && p.Audience != "" {
		claims["aud"] = []string{l.clientID, p.Audience}
		claims["azp"] = l.clientID
	}

	claims["preferred_username"] = l.username
	claims["email"] = u.Email
	claims["email_verified"] = true
	if u.GivenName != "" {
		claims["given_name"] = u.GivenName
	}

	if u.FamilyName != "" {
		claims["family_name"] = u.FamilyName
	}

	if name := u.FullName(); name != "" {
		claims["name"] = name
	}
	claims["auth_time"] = l.authTime.Unix()
	if l.nonce != "" {
		claims["nonce"] = l.nonce
	}

	return claims
}

// cors answers CORS for a registered client's origin (and only for one).
func (p *IdP) cors(w http.ResponseWriter, r *http.Request) {
	o := r.Header.Get("Origin")
	w.Header().Add("Vary", "Origin")
	if !p.allowedOrigin(o) {
		return
	}

	w.Header().Set("Access-Control-Allow-Origin", o)
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.Header().Set("Access-Control-Max-Age", "600")
}

func (p *IdP) handlePreflight(w http.ResponseWriter, r *http.Request) {
	p.cors(w, r)
	w.WriteHeader(http.StatusNoContent)
}
