package localdevidp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

const testAdminPassword = "admin-pw-0123456789"

// adminRig is a flowRig whose provider also serves the admin page, with
// a seed of one user ("check") written into the store.
type adminRig struct {
	*flowRig
}

func newAdminRig(t *testing.T, admin *Admin) *adminRig {
	t.Helper()
	rig := newFlowRig(t)
	rig.srv.Close()
	rig.idp.Admin = admin
	rig.idp.Seed = map[string]SeedUser{"check": {User: "check", Password: "check-pw-0123", Scope: "openid statefs:demo:check:active",
		Claims: map[string]string{"email": "check@localdev.test"}}}
	if err := SeedStore(context.Background(), rig.idp.Users, rig.idp.Seed, ""); err != nil {
		t.Fatal(err)
	}

	rig.srv = httptest.NewServer(rig.idp.Handler())
	t.Cleanup(rig.srv.Close)
	return &adminRig{rig}
}

// call sends one admin request with the admin's credentials and the
// change header; it answers the status and the body.
func (r *adminRig) call(method, path string, body any) (int, []byte) {
	r.t.Helper()
	return r.callAs(method, path, body, DefaultAdminUsername, testAdminPassword, true)
}

func (r *adminRig) callAs(method, path string, body any, user, password string, header bool) (int, []byte) {
	r.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			r.t.Fatal(err)
		}

		rd = bytes.NewReader(raw)
	}

	req, err := http.NewRequest(method, r.srv.URL+path, rd)
	if err != nil {
		r.t.Fatal(err)
	}

	if user != "" || password != "" {
		req.SetBasicAuth(user, password)
	}

	if header {
		req.Header.Set(AdminHeader, "1")
	}

	resp, err := r.http.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}

	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (r *adminRig) users() map[string]adminUser {
	r.t.Helper()
	status, body := r.call("GET", "/admin/api/users", nil)
	if status != http.StatusOK {
		r.t.Fatalf("list users: %d %s", status, body)
	}

	var out struct{ Users []adminUser }
	if err := json.Unmarshal(body, &out); err != nil {
		r.t.Fatal(err)
	}

	byName := map[string]adminUser{}
	for _, u := range out.Users {
		byName[u.Username] = u
	}

	return byName
}

// signIn runs the browser sign-in for username and answers the status of
// the token response and its id_token's claims.
func (r *adminRig) signIn(username, password string) (int, map[string]any) {
	r.t.Helper()
	resp := r.login(authParams(nil), username, password)
	if resp.StatusCode != http.StatusFound {
		return resp.StatusCode, nil
	}

	loc, err := resp.Location()
	if err != nil {
		r.t.Fatal(err)
	}

	status, body, _ := r.redeem(grantForm(loc.Query().Get("code"), nil), "")
	if status != http.StatusOK {
		return status, nil
	}

	return status, decodeClaims(body["id_token"].(string))
}

func defaultAdmin() *Admin { return &Admin{Password: testAdminPassword} }

// Without -dev-admin (IdP.Admin nil) every /admin path is 404, even with
// the right credentials.
func TestAdminOffIsNotFound(t *testing.T) {
	rig := newAdminRig(t, nil)
	for _, path := range []string{"/admin", "/admin/", "/admin/api/users", "/admin/api/export"} {
		if status, _ := rig.call("GET", path, nil); status != http.StatusNotFound {
			t.Fatalf("GET %s without the admin page: %d", path, status)
		}
	}

	if status, _ := rig.call("POST", "/admin/api/reset", nil); status != http.StatusNotFound {
		t.Fatalf("POST reset without the admin page: %d", status)
	}
}

// Every admin path, the page included, needs the admin's credentials.
func TestAdminNeedsCredentials(t *testing.T) {
	rig := newAdminRig(t, defaultAdmin())
	cases := []struct {
		name, user, password string
		want                 int
	}{
		{"none", "", "", http.StatusUnauthorized},
		{"wrong password", DefaultAdminUsername, "wrong-password-123", http.StatusUnauthorized},
		{"wrong user", "root", testAdminPassword, http.StatusUnauthorized},
		{"a user's password", "check", "check-pw-0123", http.StatusUnauthorized},
		{"right", DefaultAdminUsername, testAdminPassword, http.StatusOK},
	}
	for _, c := range cases {
		for _, path := range []string{"/admin/", "/admin/api/users", "/admin/api/info", "/admin/api/activity", "/admin/api/export"} {
			status, _ := rig.callAs("GET", path, nil, c.user, c.password, false)
			if status != c.want {
				t.Fatalf("%s: GET %s = %d, want %d", c.name, path, status, c.want)
			}
		}
	}

	// A method no route takes still asks for the password first: the
	// mux's own 405 never answers someone without it.
	for _, c := range []struct{ method, path string }{{"POST", "/admin/api/info"}, {"POST", "/admin/"}, {"PUT", "/admin/api/users"},
		{"DELETE", "/admin/api/export"}, {"OPTIONS", "/admin/api/users"}, {"PATCH", "/admin/api/users/alice"}, {"POST", "/admin"}} {
		if status, _ := rig.callAs(c.method, c.path, nil, "", "", true); status != http.StatusUnauthorized {
			t.Fatalf("%s %s without credentials: %d", c.method, c.path, status)
		}

		if status, _ := rig.call(c.method, c.path, nil); status != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s with credentials: %d", c.method, c.path, status)
		}
	}

	req, _ := http.NewRequest("GET", rig.srv.URL+"/admin/api/users", nil)
	resp, err := rig.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic ") {
		t.Fatalf("401 without a Basic challenge: %q", resp.Header.Get("WWW-Authenticate"))
	}

	// No configured password admits nobody, not even an empty one.
	open := newAdminRig(t, &Admin{})
	if status, _ := open.callAs("GET", "/admin/api/users", nil, DefaultAdminUsername, "", false); status != http.StatusUnauthorized {
		t.Fatalf("an empty admin password let someone in: %d", status)
	}
}

// A change without the header is refused (a cross-site form cannot send
// it), and changes nothing.
func TestAdminChangeNeedsTheHeader(t *testing.T) {
	rig := newAdminRig(t, defaultAdmin())
	in := adminUserInput{Username: "ana", Email: "ana@example.test", Password: "ana-pw-0123"}
	if status, _ := rig.callAs("POST", "/admin/api/users", in, DefaultAdminUsername, testAdminPassword, false); status != http.StatusForbidden {
		t.Fatalf("POST without the header: %d", status)
	}

	if status, _ := rig.callAs("POST", "/admin/api/reset", nil, DefaultAdminUsername, testAdminPassword, false); status != http.StatusForbidden {
		t.Fatalf("reset without the header: %d", status)
	}

	if _, ok := rig.users()["ana"]; ok {
		t.Fatal("a change without the header was applied")
	}
}

func TestAdminCreateEditDelete(t *testing.T) {
	rig := newAdminRig(t, defaultAdmin())
	in := adminUserInput{Username: " Ana ", Email: "Ana@Example.test", Password: "ana-pw-0123", GivenName: "Ana", FamilyName: "Lima",
		Scope: "openid  statefs:demo:ana:active", Groups: []string{"statefs-read", " "}, Claims: map[string]string{"team": "core"}}
	status, body := rig.call("POST", "/admin/api/users", in)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, body)
	}

	var created adminUser
	if err := json.Unmarshal(body, &created); err != nil || created.Username != "ana" {
		t.Fatalf("create answered %s for a username given as \" Ana \"", body)
	}

	ana := rig.users()["ana"]
	if ana.Email != "ana@example.test" || ana.Origin != OriginAdmin || ana.Sub != StableSubject("ana") ||
		ana.EffectiveScope != "openid statefs:demo:ana:active" || len(ana.Groups) != 1 || ana.Claims["team"] != "core" || ana.InSeed {
		t.Fatalf("created user: %+v", ana)
	}

	check := rig.users()["check"]
	if !check.InSeed || check.Origin != OriginSeed || check.Claims["email"] != "" {
		t.Fatalf("seed user: %+v", check)
	}

	refusals := []struct {
		in   adminUserInput
		want int
	}{
		{adminUserInput{Username: "ana", Email: "other@example.test", Password: "ana-pw-0123"}, http.StatusConflict},
		{adminUserInput{Username: "ana2", Email: "ana@example.test", Password: "ana-pw-0123"}, http.StatusConflict},
		{adminUserInput{Username: "bad name", Email: "b@example.test", Password: "ana-pw-0123"}, http.StatusBadRequest},
		{adminUserInput{Username: "bea", Email: "not-an-email", Password: "ana-pw-0123"}, http.StatusBadRequest},
		{adminUserInput{Username: "bea", Email: "bea@example.test", Password: "short"}, http.StatusBadRequest},
		{adminUserInput{Username: "bea", Email: "bea@example.test", Password: "bea-pw-0123", Claims: map[string]string{"iss": "x"}}, http.StatusBadRequest},
		{adminUserInput{Username: "bea", Email: "bea@example.test", Password: "bea-pw-0123", Claims: map[string]string{"email_verified": "false"}}, http.StatusBadRequest},
	}
	for _, c := range refusals {
		if status, body := rig.call("POST", "/admin/api/users", c.in); status != c.want {
			t.Fatalf("create %+v: %d %s, want %d", c.in, status, body, c.want)
		}
	}

	// The new user signs in, and the id_token carries what the page set.
	status, claims := rig.signIn("ana", "ana-pw-0123")
	if status != http.StatusOK || claims["sub"] != StableSubject("ana") || claims["scope"] != "openid statefs:demo:ana:active" ||
		claims["team"] != "core" || claims["name"] != "Ana Lima" || claims["email"] != "ana@example.test" {
		t.Fatalf("sign-in as the new user: %d %v", status, claims)
	}

	// Edit: a new email and password; groups gone; the username in the body is ignored.
	edit := adminUserInput{Username: "someone-else", Email: "ana@new.test", Password: "ana-new-pw-0123", Subject: "ana-sub"}
	if status, body := rig.call("PUT", "/admin/api/users/ana", edit); status != http.StatusOK {
		t.Fatalf("edit: %d %s", status, body)
	}

	ana = rig.users()["ana"]
	if ana.Email != "ana@new.test" || ana.Groups != nil || ana.Sub != "ana-sub" || ana.Origin != OriginAdmin || ana.Scope != "" {
		t.Fatalf("edited user: %+v", ana)
	}

	if _, ok := rig.users()["someone-else"]; ok {
		t.Fatal("an edit renamed the user")
	}

	if status, _ := rig.signIn("ana", "ana-pw-0123"); status != http.StatusUnauthorized {
		t.Fatalf("the old password still signs in: %d", status)
	}

	if status, claims := rig.signIn("ana", "ana-new-pw-0123"); status != http.StatusOK || claims["sub"] != "ana-sub" {
		t.Fatalf("the new password: %d %v", status, claims)
	}

	// An edit with no password keeps the one it has.
	if status, body := rig.call("PUT", "/admin/api/users/ANA", adminUserInput{Email: "ana@new.test", Firm: "acme"}); status != http.StatusOK {
		t.Fatalf("edit without a password: %d %s", status, body)
	}

	if status, claims := rig.signIn("ana", "ana-new-pw-0123"); status != http.StatusOK || claims["firm"] != "acme" {
		t.Fatalf("after an edit without a password: %d %v", status, claims)
	}

	if status, _ := rig.call("PUT", "/admin/api/users/nobody", adminUserInput{Email: "n@example.test"}); status != http.StatusNotFound {
		t.Fatalf("edit of no user: %d", status)
	}

	if status, _ := rig.call("DELETE", "/admin/api/users/ana", nil); status != http.StatusNoContent {
		t.Fatalf("delete: %d", status)
	}

	if status, _ := rig.call("DELETE", "/admin/api/users/ana", nil); status != http.StatusNotFound {
		t.Fatalf("delete again: %d", status)
	}

	if status, _ := rig.signIn("ana", "ana-new-pw-0123"); status != http.StatusUnauthorized {
		t.Fatalf("a removed user signs in: %d", status)
	}
}

var jwtShape = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)

// The activity log shows decoded claims and refusals, never a token.
func TestAdminActivityHoldsClaimsNotTokens(t *testing.T) {
	rig := newAdminRig(t, defaultAdmin())
	resp := rig.login(authParams(nil), "alice", testPassword)
	loc, _ := resp.Location()
	status, body, _ := rig.redeem(grantForm(loc.Query().Get("code"), nil), "")
	if status != http.StatusOK {
		t.Fatalf("sign-in: %d %v", status, body)
	}

	issued := body["id_token"].(string)
	rig.login(authParams(nil), "alice", "wrong-password")
	status, raw := rig.call("GET", "/admin/api/activity", nil)
	if status != http.StatusOK {
		t.Fatalf("activity: %d", status)
	}

	if bytes.Contains(raw, []byte(issued)) || jwtShape.Match(raw) {
		t.Fatalf("the activity log carries a token: %s", raw)
	}

	var out struct{ Entries []Activity }
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}

	if len(out.Entries) != 2 {
		t.Fatalf("entries: %+v", out.Entries)
	}

	refused, token := out.Entries[0], out.Entries[1]
	if refused.Kind != ActivityRefused || refused.Username != "alice" || refused.Claims != nil {
		t.Fatalf("refusal entry: %+v", refused)
	}

	if token.Kind != ActivityToken || token.Grant != "authorization_code" || token.Client != testClient ||
		token.Claims["sub"] != StableSubject("alice") || token.Claims["iss"] != rig.idp.Issuer {
		t.Fatalf("token entry: %+v", token)
	}

	if status, _ := rig.call("DELETE", "/admin/api/activity", nil); status != http.StatusNoContent {
		t.Fatalf("clear: %d", status)
	}

	if len(rig.idp.Activity()) != 0 {
		t.Fatal("the log was not cleared")
	}
}

func TestActivityLogIsBounded(t *testing.T) {
	var l activityLog
	for i := 0; i < MaxActivity+10; i++ {
		l.add(Activity{Username: "u", Grant: string(rune('a' + i%26))})
	}

	if got := len(l.newestFirst()); got != MaxActivity {
		t.Fatalf("kept %d entries", got)
	}
}

// The test token route is 404 unless AllowTokens; on, it signs the claims
// a sign-in would carry and logs it.
func TestAdminTestTokenIsGated(t *testing.T) {
	off := newAdminRig(t, defaultAdmin())
	if status, _ := off.call("POST", "/admin/api/users/alice/token", nil); status != http.StatusNotFound {
		t.Fatalf("test token without AllowTokens: %d", status)
	}

	rig := newAdminRig(t, &Admin{Password: testAdminPassword, AllowTokens: true})
	if status, _ := rig.call("POST", "/admin/api/users/nobody/token", nil); status != http.StatusNotFound {
		t.Fatalf("test token for no user: %d", status)
	}

	status, raw := rig.call("POST", "/admin/api/users/alice/token", nil)
	if status != http.StatusOK {
		t.Fatalf("test token: %d %s", status, raw)
	}

	var out struct {
		IDToken string         `json:"id_token"`
		Claims  map[string]any `json:"claims"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}

	claims := decodeClaims(out.IDToken)
	if claims["sub"] != StableSubject("alice") || claims["aud"] != "statefs" || claims["email"] != "alice@example.test" ||
		claims[LocalDevelopmentClaim] != true {
		t.Fatalf("test token claims: %v", claims)
	}

	status, raw = rig.call("POST", "/admin/api/users/alice/token?format=raw", nil)
	if status != http.StatusOK || strings.Count(string(raw), ".") != 2 || decodeClaims(strings.TrimSpace(string(raw)))["sub"] != StableSubject("alice") {
		t.Fatalf("raw test token: %d %q", status, raw)
	}

	log := rig.idp.Activity()
	if len(log) != 2 || log[0].Grant != "admin" || log[0].Username != "alice" {
		t.Fatalf("activity after a test token: %+v", log)
	}
}

// The export is the seed format with bcrypt hashes; pasted back as a
// seed, its users sign in with the passwords they had.
func TestAdminExportRoundTrips(t *testing.T) {
	rig := newAdminRig(t, defaultAdmin())
	in := adminUserInput{Username: "ana", Email: "ana@example.test", Password: "ana-pw-0123", GivenName: "Ana",
		Groups: []string{"g1"}, Claims: map[string]string{"team": "core"}}
	if status, body := rig.call("POST", "/admin/api/users", in); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, body)
	}

	req, _ := http.NewRequest("GET", rig.srv.URL+"/admin/api/export", nil)
	req.SetBasicAuth(DefaultAdminUsername, testAdminPassword)
	resp, err := rig.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Disposition"), "seed.json") {
		t.Fatalf("export: %d %q", resp.StatusCode, resp.Header.Get("Content-Disposition"))
	}

	for _, secret := range []string{"ana-pw-0123", "check-pw-0123", testPassword, `"password"`} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("the export carries %q", secret)
		}
	}

	path := filepath.Join(t.TempDir(), "seed.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	seed, err := LoadSeed(path)
	if err != nil {
		t.Fatalf("the export is not a seed file: %v", err)
	}

	if len(seed) != 4 || seed["ana"].PasswordHash == "" || seed["ana"].Claims["email"] != "ana@example.test" || seed["ana"].GivenName != "Ana" {
		t.Fatalf("exported seed: %+v", seed)
	}

	fresh := newTestStore(t)
	if err := SeedStore(context.Background(), fresh, seed, ""); err != nil {
		t.Fatalf("seeding from the export: %v", err)
	}

	for name, password := range map[string]string{"ana": "ana-pw-0123", "check": "check-pw-0123", "alice": testPassword} {
		u, err := fresh.Authenticate(context.Background(), name, password)
		if err != nil {
			t.Fatalf("%s does not sign in from the exported seed: %v", name, err)
		}

		if name == "ana" && (u.Email != "ana@example.test" || u.GivenName != "Ana" || len(u.Groups) != 1 || u.Claims["team"] != "core") {
			t.Fatalf("ana from the exported seed: %+v", u)
		}
	}
}

// A seed user names a password or a bcrypt hash: neither, both, or a hash
// bcrypt cannot read is refused.
func TestSeedPasswordHashRules(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for name, su := range map[string]SeedUser{
		"neither": {},
		"both":    {Password: "pw-0123456", PasswordHash: "$2a$04$abc"},
		"garbage": {PasswordHash: "not-a-hash"},
	} {
		if err := SeedStore(ctx, s, map[string]SeedUser{name: su}, ""); err == nil {
			t.Fatalf("seed user %q was accepted", name)
		}
	}
}

func TestAdminReset(t *testing.T) {
	rig := newAdminRig(t, defaultAdmin())
	if status, _ := rig.call("POST", "/admin/api/users", adminUserInput{Username: "ana", Email: "ana@example.test", Password: "ana-pw-0123"}); status != http.StatusCreated {
		t.Fatal("create")
	}

	if status, _ := rig.call("PUT", "/admin/api/users/check", adminUserInput{Email: "changed@example.test", Password: "changed-pw-0123"}); status != http.StatusOK {
		t.Fatal("edit the seed user")
	}

	status, body := rig.call("POST", "/admin/api/reset", nil)
	if status != http.StatusOK {
		t.Fatalf("reset: %d %s", status, body)
	}

	users := rig.users()
	if len(users) != 1 || users["check"].Email != "check@localdev.test" {
		t.Fatalf("after reset: %+v", users)
	}

	if status, _ := rig.signIn("check", "check-pw-0123"); status != http.StatusOK {
		t.Fatalf("the seed password after reset: %d", status)
	}
}

// The page: its files, index.html for any other path, the CSP; the API
// prefix is never the page.
func TestAdminServesThePage(t *testing.T) {
	assets := fstest.MapFS{
		"index.html":    {Data: []byte("<!doctype html><title>admin</title>")},
		"assets/app.js": {Data: []byte("console.log(1)")},
	}
	rig := newAdminRig(t, &Admin{Password: testAdminPassword, Assets: assets})
	for path, want := range map[string]string{"/admin/": "<title>admin", "/admin/users/ana": "<title>admin", "/admin/assets/app.js": "console.log"} {
		req, _ := http.NewRequest("GET", rig.srv.URL+path, nil)
		req.SetBasicAuth(DefaultAdminUsername, testAdminPassword)
		resp, err := rig.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), want) {
			t.Fatalf("GET %s: %d %s", path, resp.StatusCode, raw)
		}

		if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'") {
			t.Fatalf("GET %s without the CSP", path)
		}
	}

	if status, _ := rig.call("GET", "/admin/api/nothing", nil); status != http.StatusNotFound {
		t.Fatalf("an unknown API path: %d", status)
	}

	req, _ := http.NewRequest("GET", rig.srv.URL+"/admin", nil)
	req.SetBasicAuth(DefaultAdminUsername, testAdminPassword)
	resp, err := rig.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/admin/" {
		t.Fatalf("GET /admin: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestAdminInfo(t *testing.T) {
	rig := newAdminRig(t, &Admin{Password: testAdminPassword, AllowTokens: true})
	status, raw := rig.call("GET", "/admin/api/info", nil)
	if status != http.StatusOK {
		t.Fatalf("info: %d", status)
	}

	var info map[string]any
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatal(err)
	}

	if info["issuer"] != rig.idp.Issuer || info["allow_tokens"] != true || info["in_memory"] != false ||
		!strings.HasSuffix(info["store"].(string), "users.db") || len(info["clients"].([]any)) != 1 {
		t.Fatalf("info: %v", info)
	}

}
