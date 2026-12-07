package oidcauth

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeIdP is an OpenID provider for tests, written against the RFCs the
// real mock (statefs pkg/localdevidp) is growing toward: discovery, the
// code flow with PKCE S256 and any-port loopback redirects (RFC 8252
// §7.3), the device grant (RFC 8628), rotating refresh tokens with reuse
// detection, and revocation (RFC 7009). It is a public-client provider:
// a request carrying a client secret or an Authorization header fails
// the test.
type fakeIdP struct {
	t        *testing.T
	srv      *httptest.Server
	clientID string
	subject  string
	idTTL    time.Duration

	mu    sync.Mutex
	now   func() time.Time
	codes map[string]authCode

	// refresh tokens: token -> family; a spent token stays in spent so a
	// second use is recognized and revokes the family.
	live    map[string]string
	spent   map[string]string
	revoked map[string]bool // families

	// knobs
	callbackState string        // replaces the state the redirect carries
	tokenNonce    string        // replaces the nonce the id_token carries
	denyAuthorize bool          // the person clicks "deny"
	issueRefresh  bool          // hand out refresh tokens (default true)
	refreshDelay  time.Duration // widens race windows in concurrency tests
	device        []string      // scripted poll answers; "" = approve, "http_503" = a 503, "drop" = connection closed
	deviceExpires int64
	tokenRedirect bool   // /token answers 307 to /token-elsewhere
	onRefresh     func() // runs when a refresh request arrives, before any check

	// counters
	refreshes   atomic.Int64
	reuses      atomic.Int64
	devicePolls atomic.Int64
	revocations atomic.Int64
	requests    atomic.Int64
	discoveries atomic.Int64
	elsewhere   atomic.Int64 // POSTs that followed the /token redirect
	issued      []string     // every token handed out, to prove none leaks
}

type authCode struct {
	clientID, redirectURI, challenge, nonce string
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	f := &fakeIdP{
		t: t, clientID: "parley-cli", subject: "user-7f3a", idTTL: time.Hour,
		now: time.Now, codes: map[string]authCode{}, live: map[string]string{}, spent: map[string]string{},
		revoked: map[string]bool{}, issueRefresh: true, deviceExpires: 600,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", f.discovery)
	mux.HandleFunc("GET /authorize", f.authorize)
	mux.HandleFunc("POST /token", f.token)
	mux.HandleFunc("POST /device_authorization", f.deviceAuthorization)
	mux.HandleFunc("POST /revoke", f.revoke)
	mux.HandleFunc("POST /token-elsewhere", func(w http.ResponseWriter, r *http.Request) {
		f.elsewhere.Add(1)
		oauthError(w, "invalid_request")
	})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIdP) issuer() string { return f.srv.URL }

func (f *fakeIdP) config(flow Flow) Config {
	return Config{Issuer: f.issuer(), ClientID: f.clientID, Scopes: []string{"openid", "offline_access"}, Flow: flow}
}

func (f *fakeIdP) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now()
}

func (f *fakeIdP) discovery(w http.ResponseWriter, _ *http.Request) {
	f.discoveries.Add(1)
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                f.issuer(),
		"authorization_endpoint":                f.issuer() + "/authorize",
		"token_endpoint":                        f.issuer() + "/token",
		"device_authorization_endpoint":         f.issuer() + "/device_authorization",
		"revocation_endpoint":                   f.issuer() + "/revoke",
		"jwks_uri":                              f.issuer() + "/jwks.json",
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token", deviceGrantType},
	})
}

// authorize plays the provider's sign-in page and the person's click: it
// checks the request and redirects straight to the loopback callback.
func (f *fakeIdP) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirect, err := url.Parse(q.Get("redirect_uri"))
	ok := err == nil && redirect.Scheme == "http" && redirect.Hostname() == "127.0.0.1" && redirect.Path == "/callback"
	if !ok || q.Get("client_id") != f.clientID || q.Get("response_type") != "code" ||
		q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 ||
		q.Get("state") == "" || q.Get("nonce") == "" || !strings.HasPrefix(q.Get("scope"), "openid") {
		http.Error(w, "bad authorize request", http.StatusBadRequest) // never redirect a bad request
		return
	}

	state := q.Get("state")
	if f.callbackState != "" {
		state = f.callbackState
	}

	back := redirect.Query()
	back.Set("state", state)
	if f.denyAuthorize {
		back.Set("error", "access_denied")
		back.Set("error_description", "the person declined")
	} else {
		code := f.random()
		f.mu.Lock()
		f.codes[code] = authCode{clientID: f.clientID, redirectURI: q.Get("redirect_uri"), challenge: q.Get("code_challenge"), nonce: q.Get("nonce")}
		f.mu.Unlock()
		back.Set("code", code)
	}

	redirect.RawQuery = back.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

func (f *fakeIdP) token(w http.ResponseWriter, r *http.Request) {
	if f.tokenRedirect {
		http.Redirect(w, r, "/token-elsewhere", http.StatusTemporaryRedirect)
		return
	}

	if !f.publicClient(w, r) {
		return
	}

	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		f.codeGrant(w, r)
	case "refresh_token":
		f.refreshGrant(w, r)
	case deviceGrantType:
		f.deviceGrant(w, r)
	default:
		oauthError(w, "unsupported_grant_type")
	}
}

// publicClient parses the form and fails the test on any client secret.
func (f *fakeIdP) publicClient(w http.ResponseWriter, r *http.Request) bool {
	if err := r.ParseForm(); err != nil {
		oauthError(w, "invalid_request")
		return false
	}

	if r.Header.Get("Authorization") != "" || r.PostForm.Has("client_secret") || r.PostForm.Has("client_assertion") {
		f.t.Errorf("fake IdP: a public client sent a secret to %s", r.URL.Path)
		oauthError(w, "invalid_client")
		return false
	}

	if r.PostForm.Get("client_id") != f.clientID {
		oauthError(w, "invalid_client")
		return false
	}

	return true
}

func (f *fakeIdP) codeGrant(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	code, ok := f.codes[r.PostForm.Get("code")]
	delete(f.codes, r.PostForm.Get("code"))
	f.mu.Unlock()

	if !ok || code.redirectURI != r.PostForm.Get("redirect_uri") || s256(r.PostForm.Get("code_verifier")) != code.challenge {
		oauthError(w, "invalid_grant")
		return
	}

	nonce := code.nonce
	if f.tokenNonce != "" {
		nonce = f.tokenNonce
	}

	f.issueTokens(w, nonce, "")
}

// refreshGrant rotates: the presented token is spent and a new one in the
// same family comes back. Presenting a spent token is reuse: the whole
// family is revoked (OAuth 2.0 Security BCP §4.14).
func (f *fakeIdP) refreshGrant(w http.ResponseWriter, r *http.Request) {
	if f.onRefresh != nil {
		f.onRefresh()
	}

	rt := r.PostForm.Get("refresh_token")
	f.mu.Lock()
	family, live := f.live[rt]
	spentFamily, spent := f.spent[rt]
	switch {
	case spent:
		f.revoked[spentFamily] = true
		f.mu.Unlock()
		f.reuses.Add(1)
		oauthError(w, "invalid_grant")
		return
	case !live || f.revoked[family]:
		f.mu.Unlock()
		oauthError(w, "invalid_grant")
		return
	}

	delete(f.live, rt)
	f.spent[rt] = family
	delay := f.refreshDelay
	f.mu.Unlock()

	f.refreshes.Add(1)
	time.Sleep(delay)
	f.issueTokens(w, "", family)
}

func (f *fakeIdP) deviceAuthorization(w http.ResponseWriter, r *http.Request) {
	if !f.publicClient(w, r) {
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"device_code":               "dev-" + f.random(),
		"user_code":                 "WDJB-MJHT",
		"verification_uri":          f.issuer() + "/device",
		"verification_uri_complete": f.issuer() + "/device?user_code=WDJB-MJHT",
		"expires_in":                f.deviceExpires,
		"interval":                  5,
	})
}

func (f *fakeIdP) deviceGrant(w http.ResponseWriter, r *http.Request) {
	f.devicePolls.Add(1)
	if !strings.HasPrefix(r.PostForm.Get("device_code"), "dev-") {
		oauthError(w, "invalid_grant")
		return
	}

	f.mu.Lock()
	next := ""
	if len(f.device) > 0 {
		next, f.device = f.device[0], f.device[1:]
	}
	f.mu.Unlock()

	switch next {
	case "":
		f.issueTokens(w, "", "")
	case "http_503":
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
	case "drop":
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	default:
		oauthError(w, next)
	}
}

func (f *fakeIdP) revoke(w http.ResponseWriter, r *http.Request) {
	if !f.publicClient(w, r) {
		return
	}

	f.revocations.Add(1)
	f.mu.Lock()
	if family, ok := f.live[r.PostForm.Get("token")]; ok {
		f.revoked[family] = true
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusOK) // RFC 7009: empty 200
}

// issueTokens answers an id_token (and a refresh token in family, a new
// family when "").
func (f *fakeIdP) issueTokens(w http.ResponseWriter, nonce, family string) {
	id := f.idToken(map[string]any{"nonce": nonce})
	body := map[string]any{"id_token": id, "access_token": "at-" + f.random(), "token_type": "Bearer", "expires_in": int(f.idTTL.Seconds())}
	f.mu.Lock()
	f.issued = append(f.issued, id)
	if f.issueRefresh {
		if family == "" {
			family = f.random()
		}

		rt := "rt-" + f.random()
		f.live[rt] = family
		f.issued = append(f.issued, rt)
		body["refresh_token"] = rt
	}
	f.mu.Unlock()

	writeJSON(w, http.StatusOK, body)
}

// idToken makes an id_token with the standard claims, over-ridden by over
// (a nil or "" value removes the claim). The signature is a placeholder:
// this client never verifies it, the directory does.
func (f *fakeIdP) idToken(over map[string]any) string {
	now := f.clock()
	c := map[string]any{"iss": f.issuer(), "sub": f.subject, "aud": f.clientID, "iat": now.Unix(), "exp": now.Add(f.idTTL).Unix(), "jti": f.random()}
	for k, v := range over {
		if v == nil || v == "" {
			delete(c, k)
			continue
		}

		c[k] = v
	}

	return jwt(c)
}

func jwt(claims map[string]any) string {
	h, _ := json.Marshal(map[string]any{"alg": "ES256", "typ": "JWT", "kid": "fake"})
	p, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding.EncodeToString
	return enc(h) + "." + enc(p) + "." + enc([]byte("not-a-signature"))
}

func (f *fakeIdP) random() string {
	b := make([]byte, 12)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// tokensIssued answers a copy of every token handed out.
func (f *fakeIdP) tokensIssued() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.issued...)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code, "error_description": "fake: " + code})
}

// followBrowser is an Opener that plays the browser: GET the authorize
// URL, follow the redirect to the loopback callback, record the page.
func followBrowser(t *testing.T, landed *atomic.Int32) Opener {
	return func(u string) error {
		go func() {
			resp, err := http.Get(u)
			if err != nil {
				t.Logf("browser: %v", err)
				return
			}
			resp.Body.Close()
			if landed != nil && resp.Request.URL.Path == callbackPath {
				landed.Add(1)
			}
		}()
		return nil
	}
}

// freePort answers a loopback port nothing is listening on (just now).
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// assertNoTokens fails when any issued token appears in text.
func assertNoTokens(t *testing.T, f *fakeIdP, where, text string) {
	t.Helper()
	for _, tok := range f.tokensIssued() {
		if strings.Contains(text, tok) {
			t.Fatalf("%s contains a token: %s", where, fmt.Sprintf("%.12s...", tok))
		}
	}
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }
