package main

// Phase 4 of the identity home (docs/design/identity-home.md): native
// `statefs login --directory <url>`. The identity provider is
// pkg/localdevidp (the mock that runs on the kind rig, with the device
// grant and refresh) in process, behind a thin wrapper that adds a
// revocation endpoint. The directory is a fake that reads the id_token's
// claims and answers the provider list, the account routes and the token
// exchange. Every test runs in a temporary HOME (isolate): none reads or
// writes the real ~/.statefs or ~/.parley, and none reaches a real
// provider or directory. The passwords are test values made here.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cli/internal/verbs"
	"github.com/quantumwake/statefs/pkg/contexts"
	"github.com/quantumwake/statefs/pkg/localdevidp"
	"github.com/quantumwake/statefs/pkg/oidcauth"
)

// testClientID is the native client the fake directory advertises.
const testClientID = "cli"

// testPassword is the password of every test user (made up here).
const testPassword = "test-password-not-a-secret"

// testIdP is pkg/localdevidp in process, with a revocation endpoint added
// to its discovery document (the mock has none). Revocations records the
// refresh tokens revoked.
type testIdP struct {
	idp *localdevidp.IdP
	srv *httptest.Server

	mu          sync.Mutex
	revocations []string
}

func startIdP(t *testing.T) *testIdP {
	t.Helper()
	ti := &testIdP{}
	var inner http.Handler
	ti.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/.well-known/openid-configuration":
			ti.discovery(w, r, inner)
		case r.Method == http.MethodPost && r.URL.Path == "/revoke":
			_ = r.ParseForm()
			ti.mu.Lock()
			ti.revocations = append(ti.revocations, r.PostForm.Get("token"))
			ti.mu.Unlock()
		default:
			inner.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(ti.srv.Close)

	p, err := localdevidp.New(ti.srv.URL, "statefs", nil)
	if err != nil {
		t.Fatal(err)
	}

	c, err := localdevidp.ParseClient(testClientID + "=native")
	if err != nil {
		t.Fatal(err)
	}

	if err := p.RegisterClient(c); err != nil {
		t.Fatal(err)
	}

	store, err := localdevidp.OpenStore(filepath.Join(t.TempDir(), "users.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { store.Close() })
	for _, u := range []string{"alice", "bob", "carol", "dave"} {
		user := localdevidp.User{Username: u, Email: u + "@example.test", Subject: "sub-" + u, Origin: localdevidp.OriginCLI}
		if err := store.Create(context.Background(), user, testPassword); err != nil {
			t.Fatal(err)
		}
	}

	p.Users = store
	ti.idp, inner = p, p.Handler()
	return ti
}

// discovery is the mock's document plus revocation_endpoint.
func (ti *testIdP) discovery(w http.ResponseWriter, r *http.Request, inner http.Handler) {
	rec := httptest.NewRecorder()
	inner.ServeHTTP(rec, r)
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	doc["revocation_endpoint"] = ti.srv.URL + "/revoke"
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

func (ti *testIdP) revoked() []string {
	ti.mu.Lock()
	defer ti.mu.Unlock()
	return append([]string(nil), ti.revocations...)
}

// grants counts the provider's issued tokens by grant.
func (ti *testIdP) grants(grant string) int {
	n := 0
	for _, a := range ti.idp.Activity() {
		if a.Kind == localdevidp.ActivityToken && a.Grant == grant {
			n++
		}
	}

	return n
}

// browserAs is an opener that plays the person's browser on the code
// flow: it posts the sign-in form as user, then follows the redirect to
// the tool's loopback listener.
func (ti *testIdP) browserAs(t *testing.T, user string) oidcauth.Option {
	return oidcauth.WithOpener(func(authURL string) error {
		u, err := url.Parse(authURL)
		if err != nil {
			return err
		}

		form := u.Query()
		form.Set("username", user)
		form.Set("password", testPassword)
		noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		go func() {
			resp, err := noFollow.PostForm(ti.srv.URL+"/authorize", form)
			if err != nil {
				t.Errorf("authorize: %v", err)
				return
			}

			resp.Body.Close()
			back, err := http.Get(resp.Header.Get("Location"))
			if err != nil {
				t.Errorf("callback: %v", err)
				return
			}

			back.Body.Close()
		}()

		return nil
	})
}

// deviceAs approves each device code as user on the provider's /device
// page, the way a person types the code in a browser.
func (ti *testIdP) deviceAs(t *testing.T, user string) oidcauth.Option {
	return oidcauth.WithSignInPrompt(func(p oidcauth.SignInPrompt) {
		go func() {
			resp, err := http.PostForm(ti.srv.URL+"/device", url.Values{
				"user_code": {p.UserCode}, "username": {user}, "password": {testPassword}, "action": {"approve"},
			})
			if err != nil {
				t.Errorf("device approval: %v", err)
				return
			}

			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("device approval: %d", resp.StatusCode)
			}
		}()
	})
}

// accountsDirectory is a fake directory with RFC-0031 accounts. It reads
// the id_token's claims (the real directory checks the signature too) and
// seats each subject in the organizations orgs names.
type accountsDirectory struct {
	t         *testing.T
	issuer    string
	providers string // the GET /auth/providers body; "" = 404
	accounts  bool   // false: the account routes answer 404

	mu       sync.Mutex
	orgs     map[string][]string // sub -> slugs
	idTokens []string            // every id_token presented, in order
}

func startDirectory(t *testing.T, ti *testIdP) (*accountsDirectory, *httptest.Server) {
	t.Helper()
	d := &accountsDirectory{t: t, issuer: ti.srv.URL, accounts: true, orgs: map[string][]string{}}
	d.providers = `{"providers":[{"issuer":"` + ti.srv.URL + `","client_id":"` + testClientID + `","label":"Sign in","scope":"openid profile email offline_access"}]}`
	srv := httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(srv.Close)
	return d, srv
}

func (d *accountsDirectory) seat(sub string, slugs ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.orgs[sub] = slugs
}

func (d *accountsDirectory) presented() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.idTokens...)
}

// subOf checks token the way the directory would (issuer, audience,
// expiry; the signature is the real directory's job) and answers its
// subject.
func (d *accountsDirectory) subOf(token string) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", false
	}

	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}

	var cl struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		Aud any    `json:"aud"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(raw, &cl) != nil || cl.Iss != d.issuer || time.Unix(cl.Exp, 0).Before(time.Now()) {
		return "", false
	}

	if !strings.Contains(string(mustJSON(cl.Aud)), `"`+testClientID+`"`) {
		return "", false
	}

	d.mu.Lock()
	d.idTokens = append(d.idTokens, token)
	d.mu.Unlock()
	return cl.Sub, true
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (d *accountsDirectory) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/auth/providers":
		if d.providers == "" {
			http.NotFound(w, r)
			return
		}

		_, _ = w.Write([]byte(d.providers))
	case r.URL.Path == "/auth/token":
		d.exchange(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1/account"):
		d.account(w, r)
	default:
		http.NotFound(w, r)
	}
}

func writeJSONTo(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (d *accountsDirectory) exchange(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	sub, ok := d.subOf(body["id_token"])
	if !ok {
		writeJSONTo(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
		return
	}

	d.mu.Lock()
	seats := d.orgs[sub]
	d.mu.Unlock()
	tenant := body["tenant"]
	switch {
	case tenant == "" && len(seats) == 1:
		tenant = seats[0]
	case tenant == "" && len(seats) > 1:
		writeJSONTo(w, http.StatusBadRequest, map[string]any{"error": "choose a tenant", "memberships": seats})
		return
	case !slices.Contains(seats, tenant):
		writeJSONTo(w, http.StatusForbidden, map[string]string{"error": "no seat", "code": "no_seat"})
		return
	}

	writeJSONTo(w, http.StatusOK, map[string]any{
		"token": "acting-" + sub, "expires_in": 300, "tenant": tenant, "memberships": seats,
		"claims": map[string]any{"sub": "acct-" + strings.TrimPrefix(sub, "sub-"), "kind": "account", "caps": []string{"read", "write"}, "is_admin": false},
	})
}

func (d *accountsDirectory) account(w http.ResponseWriter, r *http.Request) {
	if !d.accounts {
		http.NotFound(w, r)
		return
	}

	sub, ok := d.subOf(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if !ok {
		writeJSONTo(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
		return
	}

	switch r.URL.Path {
	case "/api/v1/account/tenants":
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		d.mu.Lock()
		d.orgs[sub] = append(d.orgs[sub], in["slug"])
		d.mu.Unlock()
		writeJSONTo(w, http.StatusOK, map[string]any{"tenant": map[string]any{"slug": in["slug"], "display_name": in["display_name"], "is_admin": true}})
		return
	case "/api/v1/account/invitations/redeem":
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["token"] != "inv_good" {
			writeJSONTo(w, http.StatusNotFound, map[string]string{"error": "no such invitation", "code": "invitation_not_found"})
			return
		}

		d.mu.Lock()
		d.orgs[sub] = append(d.orgs[sub], "invited")
		d.mu.Unlock()
		writeJSONTo(w, http.StatusOK, map[string]any{"tenant": map[string]any{"slug": "invited"}})
		return
	}

	d.mu.Lock()
	tenants := []map[string]any{}
	for _, s := range d.orgs[sub] {
		tenants = append(tenants, map[string]any{"slug": s, "is_admin": s == "acme"})
	}
	d.mu.Unlock()
	writeJSONTo(w, http.StatusOK, map[string]any{
		"exists": true, "username": strings.TrimPrefix(sub, "sub-"), "email": strings.TrimPrefix(sub, "sub-") + "@example.test",
		"signup": "open", "tenants": tenants, "can_create": true,
	})
}

// withSignIn adds opts to every sign-in client for one test.
func withSignIn(t *testing.T, opts ...oidcauth.Option) {
	t.Helper()
	was := verbs.SignInOptions
	verbs.SignInOptions = opts
	t.Cleanup(func() { verbs.SignInOptions = was })
}

// loadContext reads one context back from the file.
func loadContext(t *testing.T, name string) contexts.Context {
	t.Helper()
	cfg, err := contexts.Load()
	if err != nil {
		t.Fatal(err)
	}

	x, ok := cfg.Contexts[name]
	if !ok {
		t.Fatalf("no context %q (have %v)", name, cfg.Names())
	}

	return x
}

// noTokenIn fails when any token the provider issued appears in s.
func noTokenIn(t *testing.T, ti *testIdP, where, s string) {
	t.Helper()
	for _, tok := range ti.storedTokens(t) {
		if tok != "" && strings.Contains(s, tok) {
			t.Fatalf("%s holds a token", where)
		}
	}
}

// storedTokens are the id and refresh tokens in every token store under
// the statefs home.
func (ti *testIdP) storedTokens(t *testing.T) []string {
	t.Helper()
	var out []string
	matches, _ := filepath.Glob(filepath.Join(contexts.Home(), "contexts", "*", "tokens", "oidc.json"))
	for _, m := range matches {
		var st struct {
			IDToken      string `json:"id_token"`
			RefreshToken string `json:"refresh_token"`
		}
		raw, err := os.ReadFile(m)
		if err != nil {
			t.Fatal(err)
		}

		_ = json.Unmarshal(raw, &st)
		out = append(out, st.IDToken, st.RefreshToken)
	}

	return out
}

// The device grant end to end: the directory names the provider, the
// person approves a code, the only organization is chosen, and the
// context acts there. The sign-in is in a 0600 store; config.json holds
// the public values and the id token command, never a token.
func TestNativeLoginDevice(t *testing.T) {
	isolate(t)
	ti := startIdP(t)
	d, srv := startDirectory(t, ti)
	d.seat("sub-alice", "acme")
	withSignIn(t, ti.deviceAs(t, "alice"))

	out, err := run(t, "login", "--directory", srv.URL)
	if err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}

	name := contexts.ContextName(contexts.Installation(srv.URL), "acct-alice")
	if !strings.Contains(out, "context "+name+" (current)") || !strings.Contains(out, "in acme") {
		t.Fatalf("login said:\n%s", out)
	}

	x := loadContext(t, name)
	if !x.OIDC() || x.Auth.Issuer != ti.srv.URL || x.Auth.ClientID != testClientID || x.Auth.Flow != "device" || x.Tenant != "acme" {
		t.Fatalf("context: %+v auth %+v", x, x.Auth)
	}

	if !strings.Contains(x.IDTokenCommand, "auth' 'id-token' '--context' '"+name+"'") {
		t.Fatalf("id_token_command %q", x.IDTokenCommand)
	}

	store := filepath.Join(contexts.ContextDir(name), "tokens", "oidc.json")
	info, err := os.Stat(store)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token store: %v %v", info, err)
	}

	if ti.grants(localdevidp.DeviceGrantType) != 1 {
		t.Fatalf("device grants: %d", ti.grants(localdevidp.DeviceGrantType))
	}

	raw, _ := os.ReadFile(contexts.Path())
	noTokenIn(t, ti, "config.json", string(raw))
	noTokenIn(t, ti, "login output", out)
	if leftovers, _ := filepath.Glob(filepath.Join(contexts.Home(), "contexts", ".signin-*")); len(leftovers) != 0 {
		t.Fatalf("the staging directory was left: %v", leftovers)
	}

	out, err = run(t, "whoami")
	if err != nil || !strings.Contains(out, "acct-alice (account)") || !strings.Contains(out, "tenant:    acme") {
		t.Fatalf("whoami: %v\n%s", err, out)
	}

	noTokenIn(t, ti, "whoami output", out)
}

// The code flow with PKCE: the browser signs in, the loopback listener
// takes the code, and --org names one of several organizations.
func TestNativeLoginPKCEWithOrg(t *testing.T) {
	isolate(t)
	ti := startIdP(t)
	d, srv := startDirectory(t, ti)
	d.seat("sub-bob", "acme", "globex")
	withSignIn(t, ti.browserAs(t, "bob"))

	out, err := run(t, "login", "--directory", srv.URL, "--flow", "pkce_loopback", "--org", "globex", "--name", "work")
	if err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}

	x := loadContext(t, "work")
	if x.Tenant != "globex" || x.Auth.Flow != "pkce_loopback" || ti.grants("authorization_code") != 1 {
		t.Fatalf("context %+v, code grants %d", x, ti.grants("authorization_code"))
	}

	out, err = run(t, "org", "list")
	if err != nil || !strings.Contains(out, "  acme  admin") || !strings.Contains(out, "* globex  member") {
		t.Fatalf("org list: %v\n%s", err, out)
	}

	out, err = run(t, "org", "use", "acme")
	if err != nil || loadContext(t, "work").Tenant != "acme" || !strings.Contains(out, "(was globex)") {
		t.Fatalf("org use: %v\n%s", err, out)
	}

	if _, err := run(t, "org", "use", "initech"); err == nil || loadContext(t, "work").Tenant != "acme" {
		t.Fatalf("org use of an organization the account is not in: %v", err)
	}
}

// Several organizations and no --org, with nobody at a terminal: login
// stops, names them, keeps no context and leaves no sign-in behind (the
// refresh token is revoked).
func TestNativeLoginSeveralOrgsNoTerminal(t *testing.T) {
	isolate(t)
	ti := startIdP(t)
	d, srv := startDirectory(t, ti)
	d.seat("sub-bob", "acme", "globex")
	withSignIn(t, ti.browserAs(t, "bob"))

	_, err := run(t, "login", "--directory", srv.URL, "--flow", "pkce_loopback")
	if err == nil || !strings.Contains(err.Error(), "acme, globex") || !strings.Contains(err.Error(), "--org") {
		t.Fatalf("err %v", err)
	}

	cfg, _ := contexts.Load()
	if len(cfg.Contexts) != 0 {
		t.Fatalf("a context was kept: %v", cfg.Names())
	}

	if leftovers, _ := filepath.Glob(filepath.Join(contexts.Home(), "contexts", "*")); len(leftovers) != 0 {
		t.Fatalf("sign-in state was left: %v", leftovers)
	}

	if len(ti.revoked()) != 1 {
		t.Fatalf("revocations: %d", len(ti.revoked()))
	}
}

// An account in no organization: the context is kept with no tenant and
// the person is told how to get one; org create and org join then work.
func TestNativeLoginNoOrgThenCreateAndJoin(t *testing.T) {
	isolate(t)
	ti := startIdP(t)
	_, srv := startDirectory(t, ti)
	withSignIn(t, ti.browserAs(t, "carol"))

	out, err := run(t, "login", "--directory", srv.URL, "--flow", "pkce_loopback", "--name", "carol")
	if err != nil || !strings.Contains(out, "in no organization yet") || !strings.Contains(out, "statefs org create") {
		t.Fatalf("login: %v\n%s", err, out)
	}

	if x := loadContext(t, "carol"); x.Tenant != "" || !x.OIDC() {
		t.Fatalf("context %+v", x)
	}

	out, err = run(t, "org", "create", "Carol Co", "--slug", "carolco")
	if err != nil || loadContext(t, "carol").Tenant != "carolco" || !strings.Contains(out, "you are its admin") {
		t.Fatalf("org create: %v\n%s", err, out)
	}

	if _, err := run(t, "org", "join", "https://home.example.test/join#inv_bad"); err == nil || !strings.Contains(err.Error(), "no such invitation") {
		t.Fatalf("org join with a bad code: %v", err)
	}

	out, err = run(t, "org", "join", "https://home.example.test/join#inv_good")
	if err != nil || loadContext(t, "carol").Tenant != "invited" {
		t.Fatalf("org join: %v\n%s", err, out)
	}
}

// A directory without accounts: the exchange decides, and its "choose a
// tenant" answer is the list --org chooses from.
func TestNativeLoginWithoutAccounts(t *testing.T) {
	isolate(t)
	ti := startIdP(t)
	d, srv := startDirectory(t, ti)
	d.accounts = false
	d.seat("sub-bob", "acme", "globex")
	withSignIn(t, ti.browserAs(t, "bob"))

	if _, err := run(t, "login", "--directory", srv.URL, "--flow", "pkce_loopback"); err == nil || !strings.Contains(err.Error(), "acme, globex") {
		t.Fatalf("several seats, no --org: %v", err)
	}

	out, err := run(t, "login", "--directory", srv.URL, "--flow", "pkce_loopback", "--org", "acme", "--name", "b")
	if err != nil || loadContext(t, "b").Tenant != "acme" {
		t.Fatalf("login --org: %v\n%s", err, out)
	}

	out, err = run(t, "org", "list")
	if err != nil || !strings.Contains(out, "* acme  through the identity provider") || !strings.Contains(out, "  globex") {
		t.Fatalf("org list: %v\n%s", err, out)
	}
}

// After the id_token expires, the next exchange refreshes it with the
// stored refresh token, with nobody at the keyboard.
func TestNativeRefreshAfterExpiry(t *testing.T) {
	isolate(t)
	ti := startIdP(t)
	d, srv := startDirectory(t, ti)
	d.seat("sub-alice", "acme")
	withSignIn(t, ti.browserAs(t, "alice"))
	if out, err := run(t, "login", "--directory", srv.URL, "--flow", "pkce_loopback", "--name", "a"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}

	before := len(d.presented())
	expireStoredToken(t, "a")
	withSignIn(t, oidcauth.WithOpener(func(string) error { t.Error("a refresh opened a browser"); return nil }))
	out, err := run(t, "whoami")
	if err != nil || !strings.Contains(out, "acct-alice") {
		t.Fatalf("whoami after expiry: %v\n%s", err, out)
	}

	seen := d.presented()
	if ti.grants("refresh_token") != 1 || len(seen) != before+1 || seen[len(seen)-1] == seen[len(seen)-2] {
		t.Fatalf("refreshes %d, exchanges %d -> %d", ti.grants("refresh_token"), before, len(seen))
	}
}

// expireStoredToken moves the stored id_token's expiry into the past, as
// if the hour had passed.
func expireStoredToken(t *testing.T, name string) {
	t.Helper()
	path := filepath.Join(contexts.ContextDir(name), "tokens", "oidc.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var st map[string]any
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}

	st["exp"] = time.Now().Add(-time.Minute).Unix()
	raw, _ = json.Marshal(st)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// runSplit is run with stdout and stderr apart.
func runSplit(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	resetConn()
	root := newRoot()
	var out, errOut bytes.Buffer
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetIn(strings.NewReader("")) // stdin closed
	err = root.Execute()
	return out.String(), errOut.String(), err
}

// `statefs auth id-token` is the id token command's contract: one token
// and a newline on stdout; with no sign-in, nothing on stdout, one line on
// stderr and exit 3. It never prompts.
func TestAuthIDTokenContract(t *testing.T) {
	isolate(t)
	ti := startIdP(t)
	d, srv := startDirectory(t, ti)
	d.seat("sub-alice", "acme")
	withSignIn(t, ti.browserAs(t, "alice"))
	if out, err := run(t, "login", "--directory", srv.URL, "--flow", "pkce_loopback", "--name", "a"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}

	withSignIn(t, oidcauth.WithOpener(func(string) error { t.Error("id-token opened a browser"); return nil }))
	stdout, stderr, err := runSplit(t, "auth", "id-token", "--context", "a")
	if err != nil || stderr != "" || strings.Count(stdout, "\n") != 1 || len(strings.TrimSpace(stdout)) < 20 {
		t.Fatalf("signed in: err %v, stderr %q, %d lines", err, stderr, strings.Count(stdout, "\n"))
	}

	if _, ok := d.subOf(strings.TrimSpace(stdout)); !ok {
		t.Fatal("the printed token is not the provider's id_token")
	}

	status, _, err := runSplit(t, "auth", "status")
	if err != nil || !strings.Contains(status, "signed in:  yes, subject sub-alice") || strings.Contains(status, strings.TrimSpace(stdout)) {
		t.Fatalf("status: %v\n%s", err, status)
	}

	// The sign-in is gone (revoked, or the store deleted): exit 3.
	if err := os.Remove(filepath.Join(contexts.ContextDir("a"), "tokens", "oidc.json")); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err = runSplit(t, "auth", "id-token")
	var exit *verbs.ExitError
	if !errors.As(err, &exit) || exit.Code != oidcauth.ExitSignInRequired || stdout != "" || strings.Count(stderr, "\n") != 1 || !strings.Contains(stderr, "statefs login --directory") {
		t.Fatalf("not signed in: err %v, stdout %q, stderr %q", err, stdout, stderr)
	}

	// A context that does not sign in at a provider: exit 1, one line.
	cfg, _ := contexts.Load()
	cfg.Set("key", contexts.Context{Kind: contexts.KindTenant, Directory: srv.URL, APIKey: "sk_test"})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err = runSplit(t, "auth", "id-token", "--context", "key")
	if !errors.As(err, &exit) || exit.Code != oidcauth.ExitFailure || stdout != "" || strings.Count(stderr, "\n") != 1 {
		t.Fatalf("api key context: err %v, stdout %q, stderr %q", err, stdout, stderr)
	}
}

// logout revokes the refresh token at the provider, deletes the token
// store and the context's directory, and forgets the context.
func TestNativeLogoutRevokes(t *testing.T) {
	isolate(t)
	ti := startIdP(t)
	d, srv := startDirectory(t, ti)
	d.seat("sub-alice", "acme")
	withSignIn(t, ti.browserAs(t, "alice"))
	if out, err := run(t, "login", "--directory", srv.URL, "--flow", "pkce_loopback", "--name", "a"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}

	refresh := ti.storedTokens(t)[1]
	out, err := run(t, "logout", "a")
	if err != nil || !strings.Contains(out, "signed out of "+ti.srv.URL) {
		t.Fatalf("logout: %v\n%s", err, out)
	}

	if got := ti.revoked(); len(got) != 1 || got[0] != refresh {
		t.Fatalf("revoked %d tokens, the stored refresh token among them: %v", len(got), len(got) == 1 && got[0] == refresh)
	}

	if _, err := os.Stat(contexts.ContextDir("a")); !os.IsNotExist(err) {
		t.Fatalf("the context's directory is still there: %v", err)
	}

	if cfg, _ := contexts.Load(); len(cfg.Contexts) != 0 {
		t.Fatalf("context kept: %v", cfg.Names())
	}
}

// Discovery: the provider comes from the directory, and a directory that
// lists none, or predates the route, says what to pass instead. --issuer
// and --client-id together skip the list.
func TestNativeLoginDiscovery(t *testing.T) {
	isolate(t)
	ti := startIdP(t)
	d, srv := startDirectory(t, ti)
	d.seat("sub-alice", "acme")
	withSignIn(t, ti.browserAs(t, "alice"))

	d.providers = `{"providers":[]}`
	if _, err := run(t, "login", "--directory", srv.URL); err == nil || !strings.Contains(err.Error(), "lists no sign-in provider") {
		t.Fatalf("no provider: %v", err)
	}

	d.providers = ""
	if _, err := run(t, "login", "--directory", srv.URL); err == nil || !strings.Contains(err.Error(), "pass --issuer and --client-id") {
		t.Fatalf("no route: %v", err)
	}

	out, err := run(t, "login", "--directory", srv.URL, "--issuer", ti.srv.URL, "--client-id", testClientID, "--flow", "pkce_loopback", "--name", "a")
	if err != nil || loadContext(t, "a").Auth.ClientID != testClientID {
		t.Fatalf("explicit issuer and client: %v\n%s", err, out)
	}

	d.providers = `{"providers":[{"issuer":"https://one.example","client_id":"x"},{"issuer":"https://two.example","client_id":"y"}]}`
	if _, err := run(t, "login", "--directory", srv.URL); err == nil || !strings.Contains(err.Error(), "several sign-in providers") {
		t.Fatalf("several providers: %v", err)
	}
}

// Sign-in flags never combine with another credential.
func TestNativeLoginFlagsRefuseOtherCredentials(t *testing.T) {
	isolate(t)
	if _, err := run(t, "login", "--identity", "/nonexistent", "--org", "acme"); err == nil || !strings.Contains(err.Error(), "do not combine") {
		t.Fatalf("got %v", err)
	}
}
