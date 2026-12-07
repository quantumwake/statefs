package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// POST /auth/oidc/code (oidccode.go): the directory redeems the console's
// authorization code at the provider's token endpoint and exchanges the
// id_token exactly as /auth/token does. The provider here is the
// local-development IdP's discovery and JWKS (real ES256 id_tokens) with
// a fake token endpoint (codeProvider) that holds the codes it issued.

const (
	codeClient   = "statefs" // the rig's registered audience
	codeRedirect = "https://home.example.test/sso/callback"
	codeVerifier = "verifier-0123456789-0123456789-0123456789-0123456789"
	codeNonce    = "nonce-abc"
)

// issuedCode is what the fake provider bound a code to.
type issuedCode struct {
	subject  localdevidp.Subject
	claims   map[string]any // merged over the subject's (aud, say)
	verifier string
	redirect string
	client   string
	nonce    string
}

// codeProvider is the fake token endpoint: it redeems each code once,
// checks what a real provider checks, and answers the standard token
// response with an access and refresh token the directory must drop.
type codeProvider struct {
	mu     sync.Mutex
	r      *idTokenRig
	codes  map[string]issuedCode
	calls  int
	forms  []map[string]string
	status int // non-zero: answer this status and body instead
	body   string
}

func newCodeProvider(r *idTokenRig) *codeProvider {
	p := &codeProvider{r: r, codes: map[string]issuedCode{}}
	r.tokenHook = p.serve
	return p
}

// issue makes a code for subject, bound to the standard client, redirect,
// verifier and nonce.
func (p *codeProvider) issue(s localdevidp.Subject) string {
	return p.issueWith(issuedCode{subject: s})
}

func (p *codeProvider) issueWith(c issuedCode) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c.verifier == "" {
		c.verifier, c.redirect, c.client, c.nonce = codeVerifier, codeRedirect, codeClient, codeNonce
	}

	code := fmt.Sprintf("code-%d", len(p.codes)+1)
	p.codes[code] = c
	return code
}

func (p *codeProvider) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	form := map[string]string{}
	for k := range r.PostForm {
		form[k] = r.PostForm.Get(k)
	}

	p.forms = append(p.forms, form)
	w.Header().Set("Content-Type", "application/json")
	if p.status != 0 {
		w.WriteHeader(p.status)
		_, _ = io.WriteString(w, p.body)
		return
	}

	c, ok := p.codes[form["code"]]
	delete(p.codes, form["code"])
	if !ok || form["grant_type"] != "authorization_code" || form["code_verifier"] != c.verifier ||
		form["redirect_uri"] != c.redirect || form["client_id"] != c.client || form["client_secret"] != "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"PROVIDER-SECRET-DETAIL"}`)
		return
	}

	claims := p.r.idp.SubjectClaims(c.subject)
	claims["nonce"] = c.nonce
	for k, v := range c.claims {
		claims[k] = v
	}

	tok, err := p.r.idp.Token(localdevidp.Spec{Claims: claims})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]any{"id_token": tok, "access_token": "AT-MUST-NOT-LEAK",
		"refresh_token": "RT-MUST-NOT-LEAK", "token_type": "Bearer", "expires_in": 300})
}

func (p *codeProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// codeBody is the console's request for code, with over applied.
func codeBody(r *idTokenRig, code string, over map[string]string) string {
	b := map[string]string{"issuer": r.iss, "client_id": codeClient, "code": code,
		"code_verifier": codeVerifier, "redirect_uri": codeRedirect, "nonce": codeNonce}
	for k, v := range over {
		if v == "" {
			delete(b, k)
			continue
		}

		b[k] = v
	}

	raw, _ := json.Marshal(b)
	return string(raw)
}

// postCode calls POST /auth/oidc/code and answers the status, the decoded
// body and the raw body.
func postCode(t *testing.T, r *idTokenRig, body string) (int, map[string]any, string) {
	t.Helper()
	resp := call(t, r.ts, http.MethodPost, "/auth/oidc/code", "", body)
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, string(raw)
}

func answerKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	sort.Strings(out)
	return out
}

// The success path: the provider saw exactly the standard form and no
// secret; the answer is /auth/token's shape plus the id_token; the
// provider's access and refresh tokens are nowhere in it; the acting
// token works; and the code is single-use.
func TestOIDCCodeRedeemsAndAnswersTheExchange(t *testing.T) {
	r := newIDTokenRig(t)
	p := newCodeProvider(r)
	code := p.issue(localdevidp.Subject{User: "carol", Firm: "demo"})

	status, out, raw := postCode(t, r, codeBody(r, code, nil))
	if status != http.StatusOK || out["tenant"] != "demo" || claimsOf(t, out)["sub"] != "demo.carol" {
		t.Fatalf("code exchange: %d %s", status, raw)
	}

	if strings.Contains(raw, "AT-MUST-NOT-LEAK") || strings.Contains(raw, "RT-MUST-NOT-LEAK") {
		t.Fatalf("the provider's access or refresh token reached the caller: %s", raw)
	}

	form := p.forms[0]
	want := map[string]string{"grant_type": "authorization_code", "code": code, "code_verifier": codeVerifier,
		"redirect_uri": codeRedirect, "client_id": codeClient}
	if fmt.Sprint(form) != fmt.Sprint(want) {
		t.Fatalf("the provider got %v, want exactly %v", form, want)
	}

	// The same shape /auth/token answers for that id_token, plus id_token.
	idToken, _ := out["id_token"].(string)
	_, direct := exchange(t, r.ts, idTokenBody(idToken), http.StatusOK)
	direct["id_token"] = idToken
	if fmt.Sprint(answerKeys(out)) != fmt.Sprint(answerKeys(direct)) || claimsOf(t, direct)["identity"] != claimsOf(t, out)["identity"] {
		t.Fatalf("shape differs from /auth/token:\n code  %v\n token %v", answerKeys(out), answerKeys(direct))
	}

	acting, _ := out["token"].(string)
	if resp := call(t, r.ts, http.MethodGet, "/api/v1/tenant/authenticators", acting, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("the acting token does not work: %d", resp.StatusCode)
	}

	// Single use: the provider refuses the second redemption.
	if status, out, _ := postCode(t, r, codeBody(r, code, nil)); status != http.StatusUnauthorized || out["code"] != "oidc_code_rejected" {
		t.Fatalf("replayed code: %d %v", status, out)
	}
}

// Refusals before the provider is ever called.
func TestOIDCCodeRefusesBeforeCallingTheProvider(t *testing.T) {
	r := newIDTokenRigWith(t, func(c *auth.OIDCIssuer) { c.RedirectURIs = []string{codeRedirect} })
	p := newCodeProvider(r)
	code := p.issue(localdevidp.Subject{User: "carol", Firm: "demo"})

	for _, c := range []struct {
		name   string
		over   map[string]string
		status int
		code   string
	}{
		{"unknown issuer", map[string]string{"issuer": "https://elsewhere.example.test"}, http.StatusUnauthorized, "issuer_not_trusted"},
		{"no issuer", map[string]string{"issuer": ""}, http.StatusBadRequest, "invalid_request"},
		{"client_id not an audience", map[string]string{"client_id": "someone-else"}, http.StatusBadRequest, "client_not_registered"},
		{"redirect not allowed", map[string]string{"redirect_uri": "https://evil.example.test/sso/callback"}, http.StatusBadRequest, "redirect_uri_not_allowed"},
		{"short verifier", map[string]string{"code_verifier": "short"}, http.StatusBadRequest, "invalid_request"},
		{"no code", map[string]string{"code": ""}, http.StatusBadRequest, "invalid_request"},
		{"redirect not a URL", map[string]string{"redirect_uri": "javascript:alert(1)"}, http.StatusBadRequest, "invalid_request"},
	} {
		status, out, _ := postCode(t, r, codeBody(r, code, c.over))
		if status != c.status || out["code"] != c.code || out["token"] != nil || out["id_token"] != nil {
			t.Fatalf("%s: %d %v, want %d %s", c.name, status, out, c.status, c.code)
		}
	}

	if n := p.callCount(); n != 0 {
		t.Fatalf("the provider was called %d times for refused requests", n)
	}

	// The listed redirect_uri goes through.
	if status, out, _ := postCode(t, r, codeBody(r, code, nil)); status != http.StatusOK {
		t.Fatalf("the allowed redirect_uri: %d %v", status, out)
	}
}

// The provider's answers: a 4xx is 401 oidc_code_rejected with only its
// OAuth error code; a 5xx, or a 200 without an id_token, is 502.
func TestOIDCCodeProviderAnswers(t *testing.T) {
	r := newIDTokenRig(t)
	p := newCodeProvider(r)

	// A wrong verifier: the provider answers invalid_grant.
	code := p.issue(localdevidp.Subject{User: "carol", Firm: "demo"})
	other := "other-verifier-0123456789-0123456789-0123456789"
	status, out, raw := postCode(t, r, codeBody(r, code, map[string]string{"code_verifier": other}))
	if status != http.StatusUnauthorized || out["code"] != "oidc_code_rejected" || out["provider_error"] != "invalid_grant" {
		t.Fatalf("invalid_grant: %d %s", status, raw)
	}

	if strings.Contains(raw, "PROVIDER-SECRET-DETAIL") {
		t.Fatalf("the provider's body reached the caller: %s", raw)
	}

	for _, c := range []struct {
		name   string
		status int
		body   string
		want   int
		code   string
	}{
		{"provider 500", http.StatusInternalServerError, `{"error":"server_error"}`, http.StatusBadGateway, "oidc_provider_unavailable"},
		{"provider 503 no JSON", http.StatusServiceUnavailable, `<html>down</html>`, http.StatusBadGateway, "oidc_provider_unavailable"},
		{"200 without id_token", http.StatusOK, `{"access_token":"AT-MUST-NOT-LEAK"}`, http.StatusBadGateway, "oidc_provider_unavailable"},
		{"400 with a sentence for a code", http.StatusBadRequest, `{"error":"<b>no</b> way"}`, http.StatusUnauthorized, "oidc_code_rejected"},
	} {
		p.status, p.body = c.status, c.body
		status, out, raw := postCode(t, r, codeBody(r, "any", nil))
		if status != c.want || out["code"] != c.code || strings.Contains(raw, "AT-MUST-NOT-LEAK") || strings.Contains(raw, "<b>") {
			t.Fatalf("%s: %d %s, want %d %s", c.name, status, raw, c.want, c.code)
		}
	}
}

// The redeemed id_token is verified exactly as a presented one: a wrong
// aud, another nonce, or a token naming another issuer is the uniform 401.
func TestOIDCCodeVerifiesTheIDToken(t *testing.T) {
	r := newIDTokenRig(t)
	p := newCodeProvider(r)
	carol := localdevidp.Subject{User: "carol", Firm: "demo"}

	for _, c := range []struct {
		name string
		code string
	}{
		{"wrong aud", p.issueWith(issuedCode{subject: carol, claims: map[string]any{"aud": "someone-else"},
			verifier: codeVerifier, redirect: codeRedirect, client: codeClient, nonce: codeNonce})},
		{"another nonce", p.issueWith(issuedCode{subject: carol,
			verifier: codeVerifier, redirect: codeRedirect, client: codeClient, nonce: "not-this-sign-in"})},
		{"expired", p.issueWith(issuedCode{subject: carol, claims: map[string]any{"exp": 1000},
			verifier: codeVerifier, redirect: codeRedirect, client: codeClient, nonce: codeNonce})},
	} {
		status, out, _ := postCode(t, r, codeBody(r, c.code, nil))
		if status != http.StatusUnauthorized || out["error"] != "invalid credentials" || out["id_token"] != nil || out["token"] != nil {
			t.Fatalf("%s: %d %v", c.name, status, out)
		}
	}

	if got := r.usernamesWithPrefix("demo."); len(got) != 0 {
		t.Fatalf("a refused id_token seated %v", got)
	}

	// No nonce in the request: PKCE alone binds the code (a client that
	// sent no nonce); the token's is then not compared.
	code := p.issue(carol)
	if status, out, _ := postCode(t, r, codeBody(r, code, map[string]string{"nonce": ""})); status != http.StatusOK {
		t.Fatalf("no nonce: %d %v", status, out)
	}
}

// token_endpoint in the trust file overrides discovery.
func TestOIDCCodeTokenEndpointOverride(t *testing.T) {
	var hits int
	var mu sync.Mutex
	var p *codeProvider
	override := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		p.serve(w, req)
	}))
	t.Cleanup(override.Close)

	r := newIDTokenRigWith(t, func(c *auth.OIDCIssuer) { c.TokenEndpoint = override.URL + "/oauth2/token" })
	p = newCodeProvider(r)
	r.tokenHook = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) } // the discovered one must not be used
	code := p.issue(localdevidp.Subject{User: "carol", Firm: "demo"})
	if status, out, _ := postCode(t, r, codeBody(r, code, nil)); status != http.StatusOK || hits != 1 {
		t.Fatalf("override: %d %v, hits %d", status, out, hits)
	}
}

// Parity with /auth/token on the exchange's own rules: the same id_token
// earns the same status and error from both routes, and the code route
// adds the id_token to every answer under 500 (the console's account
// plane needs it to continue: choose a tenant, no seat, sign-up).
func TestOIDCCodeExchangeRulesMatchTokenRoute(t *testing.T) {
	r := scopedRig(t)
	p := newCodeProvider(r)
	cases := []struct {
		name    string
		subject localdevidp.Subject
		tenant  string
		status  int
	}{
		{"several tenants, none chosen", localdevidp.Subject{User: "x", Scope: "openid statefs:demo:u-1:active statefs:other:u-1:active"}, "", http.StatusBadRequest},
		{"one chosen", localdevidp.Subject{User: "x", Scope: "openid statefs:demo:u-2:active statefs:other:u-2:active"}, "other", http.StatusOK},
		{"hard bound", localdevidp.Subject{User: "x", Scope: "openid statefs:demo:u-3:active"}, "other", http.StatusUnauthorized},
		{"unknown tenant", localdevidp.Subject{User: "x", Scope: "openid statefs:ghost:u-4:active"}, "", http.StatusUnauthorized},
	}

	for _, c := range cases {
		code := p.issue(c.subject)
		status, out, raw := postCode(t, r, codeBody(r, code, map[string]string{"tenant": c.tenant}))
		idToken, _ := out["id_token"].(string)
		if status != c.status || idToken == "" {
			t.Fatalf("%s: code route %d %s, want %d with the id_token", c.name, status, raw, c.status)
		}

		body := idTokenBody(idToken)
		if c.tenant != "" {
			body = idTokenBodyIn(idToken, c.tenant)
		}

		_, direct := exchange(t, r.ts, body, c.status)
		delete(out, "id_token")
		if out["error"] != direct["error"] || fmt.Sprint(out["memberships"]) != fmt.Sprint(direct["memberships"]) || out["tenant"] != direct["tenant"] {
			t.Fatalf("%s: code route %v, token route %v", c.name, out, direct)
		}
	}
}

// The application-tenant rule is the exchange's own: an id_token mapped
// into a tenant an application created answers the same from both routes.
func TestOIDCCodeApplicationTenantMatchesTokenRoute(t *testing.T) {
	r := newIDTokenRigWith(t, func(c *auth.OIDCIssuer) { c.Tenants = append(c.Tenants, "app-sso-t") })
	appTenantWithOutsideCredentials(t, r.ts, "app-sso", "app-sso-t", "app-sso-admin", "outsider-sso")
	p := newCodeProvider(r)

	status, out, raw := postCode(t, r, codeBody(r, p.issue(localdevidp.Subject{User: "dina", Firm: "app-sso-t"}), nil))
	idToken, _ := out["id_token"].(string)
	if idToken == "" {
		t.Fatalf("no id_token: %d %s", status, raw)
	}

	_, direct := exchange(t, r.ts, idTokenBody(idToken), status)
	if out["tenant"] != direct["tenant"] || out["code"] != direct["code"] {
		t.Fatalf("code route %d %v, token route %v", status, out, direct)
	}
}

// Sign-up policy (RFC-0031, the real store; skips without TEST_PG_DSN):
// open answers no_seat, invite answers signup_closed for a new person,
// closed refuses a new person uniformly — each exactly as /auth/token,
// each with the id_token so the console reaches the account screen.
func TestOIDCCodeSignupPolicies(t *testing.T) {
	for _, c := range []struct {
		signup string
		status int
		code   string
	}{
		{auth.SignupOpen, http.StatusForbidden, "no_seat"},
		{auth.SignupInvite, http.StatusForbidden, "signup_closed"},
		{auth.SignupClosed, http.StatusUnauthorized, ""},
	} {
		t.Run(c.signup, func(t *testing.T) {
			r := newAccountRig(t, c.signup)
			p := newCodeProvider(r.idTokenRig)
			who := localdevidp.Subject{User: "new-" + r.run, Claims: map[string]string{"email": r.email("new"), "email_verified": "true"}}
			status, out, raw := postCode(t, r.idTokenRig, codeBody(r.idTokenRig, p.issue(who), nil))
			idToken, _ := out["id_token"].(string)
			if status != c.status || code(out) != c.code || out["token"] != nil || idToken == "" {
				t.Fatalf("code route: %d %s, want %d %q with the id_token", status, raw, c.status, c.code)
			}

			_, direct := exchange(t, r.ts, idTokenBody(idToken), c.status)
			if code(direct) != c.code {
				t.Fatalf("token route: %v", direct)
			}

			if c.signup != auth.SignupOpen {
				return
			}

			// Open: the console then creates the account and an
			// organization with the id_token, and the next sign-in's code
			// lands straight in it.
			acme := "acme-" + r.run
			r.mustDo(t, http.MethodPost, "/api/v1/account", idToken, "", http.StatusOK)
			r.createTenant(t, idToken, acme)
			status, out, raw = postCode(t, r.idTokenRig, codeBody(r.idTokenRig, p.issue(who), nil))
			if status != http.StatusOK || out["tenant"] != acme || claimsOf(t, out)["is_admin"] != true {
				t.Fatalf("second sign-in: %d %s", status, raw)
			}
		})
	}
}
