package api_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/assertion"
)

// An application's tenant takes only that application's credentials
// (identity.go, applicationTenantAcceptsCredential). The case: an
// application created a tenant for a user; the operator then gave a
// person in it a password (and could have minted an API key); that
// password signed in at /auth/token and walked past the application.
// These tests pin the refusal, and pin what still works.

// exchangeRefusal posts body to /auth/token and answers the status and
// the error code of the refusal ("" when none).
func exchangeRefusal(t *testing.T, ts *httptest.Server, body string) (int, string) {
	t.Helper()
	resp := call(t, ts, http.MethodPost, "/auth/token", "", body)

	var out struct {
		Code string `json:"code"`
	}
	decode(t, resp, &out)
	return resp.StatusCode, out.Code
}

// mintAPIKeyAsOperator mints an api_key for username in tenant through
// the operator token: the "set up from outside the application" path.
func mintAPIKeyAsOperator(t *testing.T, ts *httptest.Server, tenant, username string) string {
	t.Helper()
	resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant="+tenant,
		fmt.Sprintf(`{"username":%q,"kind":"api_key","label":"op","caps":["read"]}`, username))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("operator mints api key for %s in %s: %d %s", username, tenant, resp.StatusCode, bodyOf(t, resp))
	}

	var minted struct {
		Key string `json:"key"`
	}
	decode(t, resp, &minted)
	if minted.Key == "" {
		t.Fatalf("operator mint answered no key")
	}

	return minted.Key
}

// appTenantWithOutsideCredentials stages the owner's case: an
// application creates tenant slug with a passwordless admin, and the
// operator then seats a person there WITH a password and mints that
// person an API key. Answers the application's acting token.
func appTenantWithOutsideCredentials(t *testing.T, ts *httptest.Server, app, slug, admin, person string) string {
	t.Helper()
	priv, _ := seatApplication(t, ts, app, []string{"tenant.create", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, app, priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		fmt.Sprintf(`{"slug":%q,"display_name":"App tenant","admin":{"username":%q,"password":""}}`, slug, admin)); resp.StatusCode != http.StatusOK {
		t.Fatalf("application creates %s: %d %s", slug, resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant="+slug,
		fmt.Sprintf(`{"username":%q,"password":"pw-from-outside"}`, person)); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator seats %s with a password in %s: %d %s", person, slug, resp.StatusCode, bodyOf(t, resp))
	}

	return tok
}

// TestApplicationTenantRefusesPassword: a password that exists in an
// application's tenant is refused at exchange, 403 application_tenant,
// whether the tenant is named or is the identity's only seat.
func TestApplicationTenantRefusesPassword(t *testing.T) {
	ts, _, _ := identityHarness(t)
	appTenantWithOutsideCredentials(t, ts, "app-pw", "app-pw-t", "app-pw-admin", "outsider-pw")

	for _, body := range []string{
		`{"username":"outsider-pw","password":"pw-from-outside"}`,
		`{"username":"outsider-pw","password":"pw-from-outside","tenant":"app-pw-t"}`,
	} {
		status, code := exchangeRefusal(t, ts, body)
		if status != http.StatusForbidden || code != "application_tenant" {
			t.Fatalf("password exchange %s = %d %q, want 403 application_tenant", body, status, code)
		}
	}

	// A WRONG password still answers the ordinary 401: the 403 is only
	// ever earned by a credential that verified.
	if status, _ := exchangeRefusal(t, ts, `{"username":"outsider-pw","password":"wrong"}`); status != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d, want 401", status)
	}
}

// TestApplicationTenantRefusesAPIKey: an API key minted from outside the
// application into its tenant is refused at exchange the same way.
func TestApplicationTenantRefusesAPIKey(t *testing.T) {
	ts, _, _ := identityHarness(t)
	appTenantWithOutsideCredentials(t, ts, "app-key", "app-key-t", "app-key-admin", "outsider-key")
	key := mintAPIKeyAsOperator(t, ts, "app-key-t", "outsider-key")

	status, code := exchangeRefusal(t, ts, fmt.Sprintf(`{"api_key":%q,"tenant":"app-key-t"}`, key))
	if status != http.StatusForbidden || code != "application_tenant" {
		t.Fatalf("api key exchange = %d %q, want 403 application_tenant", status, code)
	}
}

// TestApplicationTenantKeepsPKI: the keypair identity the application
// issues (enrollment token → public key) still exchanges into the same
// tenant, as does the application's own signed assertion into _cluster.
func TestApplicationTenantKeepsPKI(t *testing.T) {
	ts, _, _ := identityHarness(t)
	appTok := appTenantWithOutsideCredentials(t, ts, "app-pki", "app-pki-t", "app-pki-admin", "outsider-pki")

	minted := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=app-pki-t", appTok,
		`{"username":"app-pki-admin","caps":["read","write"]}`)
	if minted.StatusCode != http.StatusOK {
		t.Fatalf("application mints an enrollment token: %d %s", minted.StatusCode, bodyOf(t, minted))
	}

	var enrollment struct {
		Token string `json:"token"`
	}
	decode(t, minted, &enrollment)

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	if resp := call(t, ts, http.MethodPost, "/auth/enroll", "",
		fmt.Sprintf(`{"token":%q,"public_key":%q}`, enrollment.Token, base64.StdEncoding.EncodeToString(pub))); resp.StatusCode != http.StatusOK {
		t.Fatalf("enroll: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	signed := assertion.Sign(priv, "app-pki-admin", time.Now())
	if _, out := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":"app-pki-t"}`, signed), http.StatusOK); out["tenant"] != "app-pki-t" {
		t.Fatalf("pki exchange tenant = %v, want app-pki-t", out["tenant"])
	}
}

// TestOperatorTenantKeepsPasswordAndKey: a tenant with no application
// creator keeps passwords and API keys exactly as before.
func TestOperatorTenantKeepsPasswordAndKey(t *testing.T) {
	ts, _, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"ops-creds","display_name":"Ops","admin":{"username":"ops-creds-admin","password":"o"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator creates tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	exchange(t, ts, `{"username":"ops-creds-admin","password":"o"}`, http.StatusOK)

	key := mintAPIKeyAsOperator(t, ts, "ops-creds", "ops-creds-admin")
	exchange(t, ts, fmt.Sprintf(`{"api_key":%q,"tenant":"ops-creds"}`, key), http.StatusOK)
}

// TestPasswordSetInAnApplicationTenantEntersNoOther: one person seated in
// an application's tenant AND an operator tenant. A password set in the
// first is refused there and does not enter the second; one set in the
// second does.
func TestPasswordSetInAnApplicationTenantEntersNoOther(t *testing.T) {
	ts, _, _ := identityHarness(t)
	appTenantWithOutsideCredentials(t, ts, "app-two", "app-two-t", "app-two-admin", "two-seats")
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"ops-two","display_name":"Ops","admin":{"username":"ops-two-admin","password":"o"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator creates tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=ops-two", `{"username":"two-seats","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat two-seats in ops-two: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if status, code := exchangeRefusal(t, ts, `{"username":"two-seats","password":"pw-from-outside","tenant":"app-two-t"}`); status != http.StatusForbidden || code != "application_tenant" {
		t.Fatalf("password into the application's tenant = %d %q, want 403 application_tenant", status, code)
	}

	exchange(t, ts, `{"username":"two-seats","password":"pw-from-outside","tenant":"ops-two"}`, http.StatusBadRequest)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members/two-seats/password?tenant=ops-two", `{"password":"set-in-ops-two"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator sets the password in ops-two: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	exchange(t, ts, `{"username":"two-seats","password":"set-in-ops-two"}`, http.StatusOK)
}

// keypairToken registers a fresh ed25519 key on username in tenant —
// through bearer, or through the operator token when bearer is "" — and
// answers the acting token its signed assertion exchanges for: the
// credential an application's tenant accepts. caps nil leaves the
// route's default.
func keypairToken(t *testing.T, ts *httptest.Server, bearer, tenant, username string, caps []string) string {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	body := fmt.Sprintf(`{"username":%q,"kind":"public_key","public_key":%q}`, username, base64.StdEncoding.EncodeToString(pub))
	if caps != nil {
		body = fmt.Sprintf(`{"username":%q,"kind":"public_key","public_key":%q,"caps":[%s]}`,
			username, base64.StdEncoding.EncodeToString(pub), quoteAll(caps))
	}

	resp := registerKey(t, ts, bearer, "/api/v1/tenant/authenticators?tenant="+tenant, body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register key for %s in %s: %d %s", username, tenant, resp.StatusCode, bodyOf(t, resp))
	}

	signed := assertion.Sign(priv, username, time.Now())
	tok, _ := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q}`, signed, tenant), http.StatusOK)
	return tok
}

// registerKey posts body to path as bearer, or as the operator when
// bearer is "".
func registerKey(t *testing.T, ts *httptest.Server, bearer, path, body string) *http.Response {
	t.Helper()
	if bearer == "" {
		return opCall(t, ts, http.MethodPost, path, body)
	}

	return call(t, ts, http.MethodPost, path, bearer, body)
}
