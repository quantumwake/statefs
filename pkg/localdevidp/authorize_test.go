package localdevidp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	testClient   = "statefs"
	testRedirect = "http://home.statefs.localhost:8492/sso/callback"
	testOrigin   = "http://home.statefs.localhost:8492"
	testVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk-0123456789"
	testPassword = "pw-test-0123" // every rig user's (alice, bob)
)

// newTestStore opens a store in a temp dir with bcrypt's cheapest cost.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "users.db"))
	if err != nil {
		t.Fatal(err)
	}

	s.cost = bcrypt.MinCost
	t.Cleanup(func() { s.Close() })
	return s
}

// addUser registers username (email <username>@example.test).
func addUser(t *testing.T, s *Store, u User, password string) {
	t.Helper()
	if u.Email == "" {
		u.Email = u.Username + "@example.test"
	}

	if u.Origin == "" {
		u.Origin = OriginCLI
	}

	if err := s.Create(context.Background(), u, password); err != nil {
		t.Fatal(err)
	}
}

func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// flowRig is a provider with one registered client and two registered
// users (alice, bob; password testPassword), served in-process, and an
// HTTP client that never follows redirects.
type flowRig struct {
	t    *testing.T
	idp  *IdP
	srv  *httptest.Server
	http *http.Client
	now  time.Time
}

func newFlowRig(t *testing.T) *flowRig {
	t.Helper()
	p, err := New("http://idp.statefs.localhost:8492", "statefs", nil)
	if err != nil {
		t.Fatal(err)
	}

	c, err := ParseClient(testClient + "=" + testRedirect)
	if err != nil {
		t.Fatal(err)
	}

	if err := p.RegisterClient(c); err != nil {
		t.Fatal(err)
	}

	p.Users = newTestStore(t)
	addUser(t, p.Users, User{Username: "alice"}, testPassword)
	addUser(t, p.Users, User{Username: "bob"}, testPassword)
	rig := &flowRig{t: t, idp: p, now: time.Now()}
	p.SetClock(func() time.Time { return rig.now })
	rig.srv = httptest.NewServer(p.Handler())
	t.Cleanup(rig.srv.Close)
	rig.http = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return rig
}

func authParams(over map[string]string) url.Values {
	v := url.Values{
		"response_type": {"code"}, "client_id": {testClient}, "redirect_uri": {testRedirect},
		"state": {"st-123"}, "nonce": {"n-456"}, "code_challenge": {challengeOf(testVerifier)},
		"code_challenge_method": {"S256"}, "scope": {"openid"},
	}
	for k, val := range over {
		if val == "" {
			v.Del(k)
			continue
		}

		v.Set(k, val)
	}

	return v
}

// login posts the mock form and answers the response (a redirect, unless
// something was refused).
func (r *flowRig) login(params url.Values, username, password string) *http.Response {
	r.t.Helper()
	form := url.Values{}
	for k, v := range params {
		form[k] = v
	}

	form.Set("username", username)
	form.Set("password", password)
	resp, err := r.http.PostForm(r.srv.URL+"/authorize", form)
	if err != nil {
		r.t.Fatal(err)
	}

	r.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// code signs in and answers the code (and the state) the redirect carries.
func (r *flowRig) code(username string) (string, url.Values) {
	r.t.Helper()
	resp := r.login(authParams(nil), username, testPassword)
	if resp.StatusCode != http.StatusFound {
		r.t.Fatalf("login: %d", resp.StatusCode)
	}

	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		r.t.Fatal(err)
	}

	if !strings.HasPrefix(loc.String(), testRedirect+"?") {
		r.t.Fatalf("redirected to %s", loc)
	}

	return loc.Query().Get("code"), loc.Query()
}

func (r *flowRig) redeem(form url.Values, origin string) (int, map[string]any, http.Header) {
	r.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}

	resp, err := r.http.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}

	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		r.t.Fatal(err)
	}

	return resp.StatusCode, out, resp.Header
}

func grantForm(code string, over map[string]string) url.Values {
	f := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {testRedirect},
		"client_id": {testClient}, "code_verifier": {testVerifier}}
	for k, v := range over {
		f.Set(k, v)
	}

	return f
}

// The whole flow: page, code, redemption with PKCE; the id_token names
// the client as aud, carries the nonce, a stable sub, the stored email and
// no tenant scope, and the token endpoint answers CORS for the client's origin.
func TestCodeFlowHappyPath(t *testing.T) {
	r := newFlowRig(t)
	resp, err := r.http.Get(r.srv.URL + "/authorize?" + authParams(nil).Encode())
	if err != nil {
		t.Fatal(err)
	}

	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "MOCK sign-in") {
		t.Fatalf("page: %d %s", resp.StatusCode, body)
	}

	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' "+testOrigin) {
		t.Fatalf("csp: %s", csp)
	}

	code, q := r.code("Alice")
	if q.Get("state") != "st-123" {
		t.Fatalf("state not echoed: %v", q)
	}

	status, out, h := r.redeem(grantForm(code, nil), testOrigin)
	if status != http.StatusOK {
		t.Fatalf("redeem: %d %v", status, out)
	}

	if h.Get("Access-Control-Allow-Origin") != testOrigin {
		t.Fatalf("no CORS for the client's origin: %v", h)
	}

	claims := payloadOf(t, out["id_token"].(string))
	want := map[string]any{"aud": testClient, "nonce": "n-456", "iss": "http://idp.statefs.localhost:8492",
		"sub": StableSubject("alice"), "scope": "openid", "preferred_username": "alice",
		"email": "alice@example.test", "email_verified": true, LocalDevelopmentClaim: true}
	for k, v := range want {
		if claims[k] != v {
			t.Fatalf("%s = %v, want %v (%v)", k, claims[k], v, claims)
		}
	}

	// The same username is the same subject; another is another.
	again, _ := r.code("alice")
	_, out2, _ := r.redeem(grantForm(again, nil), "")
	if payloadOf(t, out2["id_token"].(string))["sub"] != claims["sub"] {
		t.Fatal("the same username came back as a different subject")
	}

	if StableSubject("bob") == StableSubject("alice") {
		t.Fatal("two usernames share a subject")
	}
}

func TestCodeFlowPKCEMismatch(t *testing.T) {
	r := newFlowRig(t)
	code, _ := r.code("alice")
	other := strings.Repeat("x", 43)
	status, out, _ := r.redeem(grantForm(code, map[string]string{"code_verifier": other}), "")
	if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("a wrong verifier redeemed: %d %v", status, out)
	}

	// A missing verifier too (and the failed attempt spent the code).
	code2, _ := r.code("alice")
	if status, _, _ := r.redeem(grantForm(code2, map[string]string{"code_verifier": ""}), ""); status != http.StatusBadRequest {
		t.Fatalf("no verifier redeemed: %d", status)
	}

	if status, _, _ := r.redeem(grantForm(code, nil), ""); status != http.StatusBadRequest {
		t.Fatalf("a code survived a failed redemption: %d", status)
	}
}

func TestCodeFlowPKCERequired(t *testing.T) {
	r := newFlowRig(t)
	for _, over := range []map[string]string{{"code_challenge": ""}, {"code_challenge_method": "plain"}, {"code_challenge_method": ""}} {
		resp := r.login(authParams(over), "alice", testPassword)
		loc, _ := url.Parse(resp.Header.Get("Location"))
		if resp.StatusCode != http.StatusFound || loc.Query().Get("error") != "invalid_request" || loc.Query().Get("code") != "" {
			t.Fatalf("%v: %d %s", over, resp.StatusCode, loc)
		}
	}
}

func TestCodeFlowCodeReuse(t *testing.T) {
	r := newFlowRig(t)
	code, _ := r.code("alice")
	if status, _, _ := r.redeem(grantForm(code, nil), ""); status != http.StatusOK {
		t.Fatalf("first redemption: %d", status)
	}

	if status, out, _ := r.redeem(grantForm(code, nil), ""); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("a code redeemed twice: %d %v", status, out)
	}
}

func TestCodeFlowExpiry(t *testing.T) {
	r := newFlowRig(t)
	code, _ := r.code("alice")
	r.now = r.now.Add(CodeTTL + time.Second)
	if status, out, _ := r.redeem(grantForm(code, nil), ""); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("an expired code redeemed: %d %v", status, out)
	}
}

// An unregistered redirect_uri or client is refused ON THE PAGE: nothing
// is redirected, so the provider is no open redirector.
func TestCodeFlowBadRedirectAndClient(t *testing.T) {
	r := newFlowRig(t)
	cases := []map[string]string{
		{"redirect_uri": "http://evil.example/cb"},
		{"redirect_uri": testRedirect + "/extra"},
		{"redirect_uri": testRedirect + "?x=1"},
		{"client_id": "someone-else"},
		{"client_id": ""},
	}
	for _, over := range cases {
		resp, err := r.http.Get(r.srv.URL + "/authorize?" + authParams(over).Encode())
		if err != nil {
			t.Fatal(err)
		}

		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
			t.Fatalf("GET %v: %d %s", over, resp.StatusCode, resp.Header.Get("Location"))
		}

		post := r.login(authParams(over), "alice", testPassword)
		if post.StatusCode != http.StatusBadRequest || post.Header.Get("Location") != "" {
			t.Fatalf("POST %v: %d %s", over, post.StatusCode, post.Header.Get("Location"))
		}
	}

	// At the token endpoint: a code is bound to its client and redirect_uri.
	for _, over := range []map[string]string{{"client_id": "someone-else"}, {"redirect_uri": "http://evil.example/cb"}} {
		code, _ := r.code("alice")
		if status, out, _ := r.redeem(grantForm(code, over), ""); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("%v redeemed: %d %v", over, status, out)
		}
	}

	if _, err := ParseClient("c=http://home.example/*"); err == nil {
		t.Fatal("a wildcard redirect_uri was registered")
	}

	if _, err := ParseClient("c=/relative"); err == nil {
		t.Fatal("a relative redirect_uri was registered")
	}
}

func TestCodeFlowStateEcho(t *testing.T) {
	r := newFlowRig(t)
	resp := r.login(authParams(map[string]string{"state": "a b&c=<d>"}), "alice", testPassword)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if loc.Query().Get("state") != "a b&c=<d>" || loc.Query().Get("code") == "" {
		t.Fatalf("state not echoed intact: %s", loc)
	}

	// An error redirect carries it too.
	resp = r.login(authParams(map[string]string{"response_type": "token"}), "alice", testPassword)
	loc, _ = url.Parse(resp.Header.Get("Location"))
	if loc.Query().Get("state") != "st-123" || loc.Query().Get("error") != "invalid_request" {
		t.Fatalf("error redirect: %s", loc)
	}
}

// Whatever the request carries is escaped on the page.
func TestCodeFlowPageEscapesInput(t *testing.T) {
	r := newFlowRig(t)
	evil := `"><script>alert(1)</script>`
	resp, err := r.http.Get(r.srv.URL + "/authorize?" + authParams(map[string]string{"state": evil, "nonce": evil}).Encode())
	if err != nil {
		t.Fatal(err)
	}

	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), "<script>") || !strings.Contains(string(body), "&lt;script&gt;") {
		t.Fatalf("unescaped: %s", body)
	}

	post := r.login(authParams(nil), evil, "")
	page, _ := io.ReadAll(post.Body)
	if post.StatusCode != http.StatusBadRequest || strings.Contains(string(page), "<script>") {
		t.Fatalf("a bad username: %d %s", post.StatusCode, page)
	}
}

// CORS is answered for registered origins only, and the mint form never
// answers it (a page could otherwise mint for anyone).
func TestCodeFlowCORS(t *testing.T) {
	r := newFlowRig(t)
	code, _ := r.code("alice")
	if _, _, h := r.redeem(grantForm(code, nil), "http://evil.example"); h.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("CORS for an unregistered origin: %v", h)
	}

	r.idp.AllowMint = true
	if _, _, h := r.redeem(url.Values{"user": {"alice"}}, testOrigin); h.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("the mint form answered CORS: %v", h)
	}

	req, _ := http.NewRequest(http.MethodGet, r.srv.URL+"/.well-known/openid-configuration", nil)
	req.Header.Set("Origin", testOrigin)
	resp, err := r.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	var doc map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&doc)
	resp.Body.Close()
	if resp.Header.Get("Access-Control-Allow-Origin") != testOrigin || doc["authorization_endpoint"] != "http://idp.statefs.localhost:8492/authorize" {
		t.Fatalf("discovery: %v %v", resp.Header, doc)
	}
}

// A seed user is written into the store: it must give its password,
// keeps its own subject and scope (a seat for a drill), and the mint form
// still works when it is on.
func TestCodeFlowSeededPassword(t *testing.T) {
	r := newFlowRig(t)
	seed := map[string]SeedUser{"carol": {User: "carol", Password: "s3cret-carol", Scope: "openid statefs:demo:carol:active statefs:demo:cap:read"}}
	if err := SeedStore(context.Background(), r.idp.Users, seed, ""); err != nil {
		t.Fatal(err)
	}

	if resp := r.login(authParams(nil), "carol", "wrong-password"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", resp.StatusCode)
	}

	resp := r.login(authParams(nil), "carol", "s3cret-carol")
	loc, _ := url.Parse(resp.Header.Get("Location"))
	_, out, _ := r.redeem(grantForm(loc.Query().Get("code"), nil), "")
	claims := payloadOf(t, out["id_token"].(string))
	if claims["sub"] != "carol" || claims["scope"] != "openid statefs:demo:carol:active statefs:demo:cap:read" ||
		claims["email"] != "carol@"+DefaultEmailDomain || claims["email_verified"] != true {
		t.Fatalf("seeded claims: %v", claims)
	}

	r.idp.AllowMint = true
	if status, out, _ := r.redeem(url.Values{"user": {"dave"}}, ""); status != http.StatusOK || out["id_token"] == nil {
		t.Fatalf("mint form: %d %v", status, out)
	}

	if status, out, _ := r.redeem(url.Values{"grant_type": {"password"}}, ""); status != http.StatusBadRequest || out["error"] != "unsupported_grant_type" {
		t.Fatalf("other grant: %d %v", status, out)
	}
}

// Seed keys are lowercased on load, so a password seeded under "Alice"
// is asked of the browser sign-in's (lowercased) "alice"; keys that
// differ only in case are refused.
func TestSeedKeysAreLowercased(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "seed.json")
	if err := os.WriteFile(path, []byte(`{"Zoe":{"user":"zoe","password":"s3cret-zoe"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	seed, err := LoadSeed(path)
	if err != nil {
		t.Fatal(err)
	}

	r := newFlowRig(t)
	if err := SeedStore(context.Background(), r.idp.Users, seed, ""); err != nil {
		t.Fatal(err)
	}

	if resp := r.login(authParams(nil), "Zoe", "wrong-password"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a password seeded under Zoe was not enforced: %d", resp.StatusCode)
	}

	if resp := r.login(authParams(nil), "zoe", "s3cret-zoe"); resp.StatusCode != http.StatusFound {
		t.Fatalf("the seeded password was refused: %d", resp.StatusCode)
	}

	dup := filepath.Join(dir, "dup.json")
	if err := os.WriteFile(dup, []byte(`{"Bob":{"user":"bob"},"bob":{"user":"bob2"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadSeed(dup); err == nil {
		t.Fatal("seed keys differing only in case were accepted")
	}
}
