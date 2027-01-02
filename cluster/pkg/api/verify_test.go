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

// verifyResp mirrors handleVerify's answer shape.
type verifyResp struct {
	Valid           bool   `json:"valid"`
	AuthenticatorID string `json:"authenticator_id"`
	Alg             string `json:"alg"`
}

// seatVerifyApp seats an application in _cluster with the given scopes,
// exchanges it, and has it create its OWN tenant with a passwordless
// admin (D-A5) — the setup every verify-route test starts from.
func seatVerifyApp(t *testing.T, ts *httptest.Server, appName, tenantSlug string, scopes []string) string {
	t.Helper()
	priv, _ := seatApplication(t, ts, appName, scopes)
	_, tok, _ := exchangeApplication(t, ts, appName, priv, http.StatusOK)

	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		fmt.Sprintf(`{"slug":%q,"display_name":"V","admin":{"username":%q,"password":""}}`, tenantSlug, tenantSlug+"-admin"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s creates %s: %d %s", appName, tenantSlug, resp.StatusCode, bodyOf(t, resp))
	}

	return tok
}

// seatAgentWithKey seats an agent identity in tenantSlug (through appTok,
// a confined application's bearer) and registers one ed25519 public key
// on it, answering the private half and the authenticator's id.
func seatAgentWithKey(t *testing.T, ts *httptest.Server, tenantSlug, appTok, agentName string) (ed25519.PrivateKey, string) {
	t.Helper()
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant="+tenantSlug, appTok,
		fmt.Sprintf(`{"username":%q,"kind":"agent"}`, agentName))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seat agent %s: %d %s", agentName, resp.StatusCode, bodyOf(t, resp))
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant="+tenantSlug, appTok,
		fmt.Sprintf(`{"username":%q,"kind":"public_key","public_key":%q}`, agentName, base64.StdEncoding.EncodeToString(pub)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register agent key %s: %d %s", agentName, resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Authenticator struct {
			ID string `json:"id"`
		} `json:"authenticator"`
	}
	decode(t, resp, &out)
	return priv, out.Authenticator.ID
}

// verifyBody builds the verify route's request body, encoding message
// and signature with the given base64 encoding — RawURLEncoding (an
// assertion's own halves) or StdEncoding (the directory's other
// convention) — both of which decodeBase64Either must accept.
func verifyBody(enc *base64.Encoding, username string, message, signature []byte) string {
	return fmt.Sprintf(`{"username":%q,"message":%q,"signature":%q}`,
		username, enc.EncodeToString(message), enc.EncodeToString(signature))
}

// wellFormedSignature is a signature of the right SHAPE and nothing else:
// 64 zero bytes. A refusal test uses it so what the route answers is the
// authorization refusal under test, never the 400 a malformed-length
// signature earns before authorization of the named identity is reached.
func wellFormedSignature() []byte { return make([]byte, ed25519.SignatureSize) }

// TestVerify_LiveKey_Valid: an application verifies a message signed by
// an agent it created, in a tenant it created — the ordinary case — and
// gets back the authenticator that matched. Run once per accepted base64
// encoding (RawURL, the assertion convention; Std, the directory's other
// one), since decodeBase64Either must take either.
func TestVerify_LiveKey_Valid(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp1", "vtenant1", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, authID := seatAgentWithKey(t, ts, "vtenant1", tok, "agent1")

	message := []byte("hello from an application")
	signature := ed25519.Sign(priv, message)

	for _, tc := range []struct {
		name string
		enc  *base64.Encoding
	}{
		{"raw-url", base64.RawURLEncoding},
		{"std", base64.StdEncoding},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant1", tok,
				verifyBody(tc.enc, "agent1", message, signature))
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("verify: %d %s", resp.StatusCode, bodyOf(t, resp))
			}

			var out verifyResp
			decode(t, resp, &out)
			if !out.Valid || out.AuthenticatorID != authID || out.Alg != "ed25519" {
				t.Fatalf("verify = %+v, want valid with authenticator_id %s", out, authID)
			}
		})
	}
}

// TestVerify_FlippedSignatureByte_Invalid: a wrong signature answers 200
// {valid:false}, never an error — indistinguishable from any other
// reason the signature does not hold.
func TestVerify_FlippedSignatureByte_Invalid(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp2", "vtenant2", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, _ := seatAgentWithKey(t, ts, "vtenant2", tok, "agent2")

	message := []byte("hello again")
	signature := ed25519.Sign(priv, message)
	signature[0] ^= 0xFF

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant2", tok,
		verifyBody(base64.StdEncoding, "agent2", message, signature))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verify: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out verifyResp
	decode(t, resp, &out)
	if out.Valid {
		t.Fatalf("flipped signature verified: %+v", out)
	}
}

// TestVerify_RevokedKey_Invalid: once the agent's key is deleted
// (revoked), the same message+signature that used to verify now answers
// {valid:false} — indistinguishable, on purpose, from a wrong signature.
func TestVerify_RevokedKey_Invalid(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp3", "vtenant3", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, authID := seatAgentWithKey(t, ts, "vtenant3", tok, "agent3")

	message := []byte("revoke me")
	signature := ed25519.Sign(priv, message)

	resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+authID+"?tenant=vtenant3&username=agent3", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant3", tok,
		verifyBody(base64.StdEncoding, "agent3", message, signature))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verify after revoke: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out verifyResp
	decode(t, resp, &out)
	if out.Valid {
		t.Fatalf("revoked key still verified: %+v", out)
	}
}

// TestVerify_ExpiredKey_Invalid: an expired key answers {valid:false}
// exactly like a revoked one — PublicKeysOf's own expires_at test is the
// one place this is decided (verifyAssertion reads the same field).
// auth.KeyExpiry only mints a day or more out, so the test reaches
// straight into the fake's row to backdate it — the harness has no
// route that can mint an already-expired key, by design.
func TestVerify_ExpiredKey_Invalid(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp4", "vtenant4", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, authID := seatAgentWithKey(t, ts, "vtenant4", tok, "agent4")

	entry := ids.auths[authID]
	past := time.Now().Add(-time.Hour)
	entry.ExpiresAt = &past
	ids.auths[authID] = entry

	message := []byte("expired now")
	signature := ed25519.Sign(priv, message)

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant4", tok,
		verifyBody(base64.StdEncoding, "agent4", message, signature))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verify with expired key: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out verifyResp
	decode(t, resp, &out)
	if out.Valid {
		t.Fatalf("expired key still verified: %+v", out)
	}
}

// TestVerify_ForeignApplication_Refused: a second application naming the
// first application's agent under its own tenant gets the same text as a
// name that does not exist. Naming that agent under the first
// application's tenant gets the same text as a tenant that does not exist.
func TestVerify_ForeignApplication_Refused(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok1 := seatVerifyApp(t, ts, "vapp5a", "vtenant5a", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	_, _ = seatAgentWithKey(t, ts, "vtenant5a", tok1, "agent5")
	tok2 := seatVerifyApp(t, ts, "vapp5b", "vtenant5b", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})

	message := []byte("cross app")
	signature := wellFormedSignature()

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant5b", tok2,
		verifyBody(base64.StdEncoding, "agent5", message, signature))
	absent := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant5b", tok2,
		verifyBody(base64.StdEncoding, "no-such-person", message, signature))
	if resp.StatusCode != http.StatusNotFound || absent.StatusCode != http.StatusNotFound || bodyOf(t, resp) != bodyOf(t, absent) {
		t.Fatalf("an identity this application did not create = %d %s, absent = %d %s",
			resp.StatusCode, bodyOf(t, resp), absent.StatusCode, bodyOf(t, absent))
	}

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant5a", tok2,
		verifyBody(base64.StdEncoding, "agent5", message, signature))
	unknownTenant := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=no-such-tenant", tok2,
		verifyBody(base64.StdEncoding, "agent5", message, signature))
	if resp.StatusCode != http.StatusNotFound || unknownTenant.StatusCode != http.StatusNotFound || bodyOf(t, resp) != bodyOf(t, unknownTenant) {
		t.Fatalf("a tenant this application did not create = %d %s, unknown tenant = %d %s",
			resp.StatusCode, bodyOf(t, resp), unknownTenant.StatusCode, bodyOf(t, unknownTenant))
	}
}

// TestVerify_OrdinaryMember_Refused: a plain member of the tenant — even
// one whose key carries every tenant-plane capability — is refused
// because it does not hold the tenant's ADMIN seat; only the operator, a
// tenant admin holding manage, or a confined application may call this
// route.
func TestVerify_OrdinaryMember_Refused(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp6", "vtenant6", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	_, _ = seatAgentWithKey(t, ts, "vtenant6", tok, "agent6")

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=vtenant6", tok, `{"username":"member6","password":""}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seat member6: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// An application's tenant takes the keypair the application issues,
	// never a password (applicationTenantAcceptsCredential).
	memberTok := keypairToken(t, ts, tok, "vtenant6", "member6", []string{"read", "write", "own"})

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify", memberTok,
		verifyBody(base64.StdEncoding, "agent6", []byte("x"), wellFormedSignature()))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("ordinary member called verify: %d, want 403", resp.StatusCode)
	}
}

// TestVerify_TenantAdminAndOperator_Valid: the two remaining "who may
// call" branches — a tenant admin holding manage, and the operator
// naming ?tenant= — both reach a live key and get {valid:true}.
func TestVerify_TenantAdminAndOperator_Valid(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp7", "vtenant7", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, authID := seatAgentWithKey(t, ts, "vtenant7", tok, "agent7")

	// A tenant admin seated by the operator directly. An application's
	// tenant refuses its password (applicationTenantAcceptsCredential),
	// so it signs in with a keypair the operator registers, carrying
	// manage.
	resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=vtenant7", `{"username":"tadmin7","password":"pw","is_admin":true}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seat tenant admin: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	adminTok := keypairToken(t, ts, "", "vtenant7", "tadmin7", []string{"read", "write", "own", "manage"})

	message := []byte("admin and operator")
	signature := ed25519.Sign(priv, message)

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify", adminTok,
		verifyBody(base64.StdEncoding, "agent7", message, signature))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin verify: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var adminOut verifyResp
	decode(t, resp, &adminOut)
	if !adminOut.Valid || adminOut.AuthenticatorID != authID {
		t.Fatalf("admin verify = %+v", adminOut)
	}

	resp = opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant7",
		verifyBody(base64.StdEncoding, "agent7", message, signature))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("operator verify: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var opOut verifyResp
	decode(t, resp, &opOut)
	if !opOut.Valid || opOut.AuthenticatorID != authID {
		t.Fatalf("operator verify = %+v", opOut)
	}
}

// TestVerify_BadInput_Refused: bad base64, empty fields, and an
// oversized message are all 400s, decided before anything touches the
// store.
func TestVerify_BadInput_Refused(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp8", "vtenant8", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	_, _ = seatAgentWithKey(t, ts, "vtenant8", tok, "agent8")

	cases := []struct {
		name, body string
	}{
		{"empty username", `{"username":"","message":"aGVsbG8=","signature":"aGVsbG8="}`},
		{"empty message", `{"username":"agent8","message":"","signature":"aGVsbG8="}`},
		{"empty signature", `{"username":"agent8","message":"aGVsbG8=","signature":""}`},
		{"bad base64 message", `{"username":"agent8","message":"!!!not-base64!!!","signature":"aGVsbG8="}`},
		{"bad base64 signature", `{"username":"agent8","message":"aGVsbG8=","signature":"!!!not-base64!!!"}`},
		// A signature of any length but 64 is malformed input, not a wrong
		// signature: 400, decided before the named identity is looked at.
		{"short signature", fmt.Sprintf(`{"username":"agent8","message":"aGVsbG8=","signature":%q}`,
			base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize-1)))},
		{"long signature", fmt.Sprintf(`{"username":"agent8","message":"aGVsbG8=","signature":%q}`,
			base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize+1)))},
		{"oversized message", fmt.Sprintf(`{"username":"agent8","message":%q,"signature":"aGVsbG8="}`,
			base64.StdEncoding.EncodeToString(make([]byte, 5000)))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant8", tok, tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("%s: %d, want 400: %s", tc.name, resp.StatusCode, bodyOf(t, resp))
			}
		})
	}
}

// TestVerify_ClusterSeatWithoutScope_Refused: the route is in
// clusterSeatRoutes gated by tenant.read (proved positively by every
// other application-actor test above succeeding) — a cluster seat that
// does NOT hold that scope is refused just like it would be for any
// other route absent from the table.
func TestVerify_ClusterSeatWithoutScope_Refused(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "vapp9", []string{"member.create"})
	_, tok, _ := exchangeApplication(t, ts, "vapp9", priv, http.StatusOK)

	// vapp9 holds no tenant.create, so it cannot make its own tenant;
	// name an existing one (acme-like) to isolate the scope refusal from
	// the "you don't own this tenant" refusal — both answer 403, but this
	// keeps the test's intent legible.
	must := func(resp *http.Response, what string) {
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("setup %s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"vtenant9","display_name":"V","admin":{"username":"vtenant9-admin","password":"pw"}}`), "create vtenant9")

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant9", tok,
		verifyBody(base64.StdEncoding, "vtenant9-admin", []byte("x"), wellFormedSignature()))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cluster seat without tenant.read called verify: %d, want 403", resp.StatusCode)
	}
}

// TestVerify_KeyMintedInAnotherTenant_Invalid pins the route's
// liveness to the EXCHANGE's (credentialActsIn): agent11's key
// is minted in a tenant vapp11 created, and the same identity is then
// seated by the operator in an operator-created tenant. /auth/token
// refuses that key into the operator tenant's seat (another
// tenant), so verify must answer valid:false there — and valid:true in
// the tenant the key was minted in, where the exchange also succeeds.
// Two doors, one answer about the same key.
func TestVerify_KeyMintedInAnotherTenant_Invalid(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp11", "vtenant11", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, _ := seatAgentWithKey(t, ts, "vtenant11", tok, "agent11")

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"vtenant11-op","display_name":"V","admin":{"username":"vtenant11-op-admin","password":"pw"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create the operator's tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp = opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=vtenant11-op", `{"username":"agent11","kind":"agent"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seat agent11 in the operator's tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// The exchange door, on the very same key: refused into the operator
	// tenant, accepted into the tenant it was minted in.
	exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":"vtenant11-op"}`,
		assertion.Sign(priv, "agent11", time.Now())), http.StatusBadRequest)
	exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":"vtenant11"}`,
		assertion.Sign(priv, "agent11", time.Now())), http.StatusOK)

	message := []byte("which tenant is this key from")
	signature := ed25519.Sign(priv, message)
	body := verifyBody(base64.StdEncoding, "agent11", message, signature)

	resp = opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant11-op", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verify in the operator's tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out verifyResp
	decode(t, resp, &out)
	if out.Valid {
		t.Fatalf("a key /auth/token refuses into this tenant verified here: %+v", out)
	}

	resp = opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant11", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verify in the minting tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	decode(t, resp, &out)
	if !out.Valid {
		t.Fatalf("the key is live in the tenant it was minted in: %+v", out)
	}
}

// TestVerify_InvalidAnswersAreIdentical: every cause of valid:false — a
// wrong signature, an identity with no public keys at all — answers the
// same status and the same bytes, so the answer is never an oracle for
// which of them it was.
func TestVerify_InvalidAnswersAreIdentical(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp12", "vtenant12", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, _ := seatAgentWithKey(t, ts, "vtenant12", tok, "agent12")

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=vtenant12", tok, `{"username":"keyless12","kind":"agent"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seat keyless12: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	message := []byte("same answer either way")
	wrong := ed25519.Sign(priv, []byte("a different message"))

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant12", tok,
		verifyBody(base64.StdEncoding, "agent12", message, wrong))
	wrongStatus, wrongBody := resp.StatusCode, rawBody(t, resp)

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant12", tok,
		verifyBody(base64.StdEncoding, "keyless12", message, ed25519.Sign(priv, message)))
	keylessStatus, keylessBody := resp.StatusCode, rawBody(t, resp)

	if wrongStatus != http.StatusOK || keylessStatus != wrongStatus {
		t.Fatalf("statuses differ: wrong signature %d, no keys %d", wrongStatus, keylessStatus)
	}

	if wrongBody != keylessBody {
		t.Fatalf("bodies differ: wrong signature %q, no keys %q", wrongBody, keylessBody)
	}
}

// TestVerify_OtherAlgKeyIsSkipped: only ed25519 is verified. A key
// carrying another alg is skipped, never verified as ed25519 — the
// harness has no route that registers one (validPublicKey refuses every
// alg but ed25519), so the test relabels the stored row directly.
func TestVerify_OtherAlgKeyIsSkipped(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp13", "vtenant13", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, authID := seatAgentWithKey(t, ts, "vtenant13", tok, "agent13")

	entry := ids.auths[authID]
	entry.Alg = "ed448"
	ids.auths[authID] = entry

	message := []byte("wrong alg")
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant13", tok,
		verifyBody(base64.StdEncoding, "agent13", message, ed25519.Sign(priv, message)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verify: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out verifyResp
	decode(t, resp, &out)
	if out.Valid {
		t.Fatalf("a key of another alg was verified as ed25519: %+v", out)
	}
}

// TestVerify_NeverTouchesLastUsedAt: last_used_at means "exchanged at
// statefs", and a verify is not an exchange. A successful verify leaves
// the column alone; the assertion exchange of the SAME key stamps it, so
// the test cannot pass by the fake simply never stamping anything.
func TestVerify_NeverTouchesLastUsedAt(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp14", "vtenant14", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, authID := seatAgentWithKey(t, ts, "vtenant14", tok, "agent14")

	message := []byte("no touching")
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant14", tok,
		verifyBody(base64.StdEncoding, "agent14", message, ed25519.Sign(priv, message)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verify: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out verifyResp
	decode(t, resp, &out)
	if !out.Valid {
		t.Fatalf("verify = %+v, want valid", out)
	}

	if used := ids.auths[authID].LastUsedAt; used != nil {
		t.Fatalf("verify stamped last_used_at: %v", used)
	}

	exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":"vtenant14"}`,
		assertion.Sign(priv, "agent14", time.Now())), http.StatusOK)
	if ids.auths[authID].LastUsedAt == nil {
		t.Fatal("the exchange did not stamp last_used_at — the test above proves nothing")
	}
}

// TestVerify_OperatorWithoutTenant_Refused: the operator branch names the
// tenant it is acting on or gets 400 — it has no seat of its own to fall
// back to, and this route must not guess one.
func TestVerify_OperatorWithoutTenant_Refused(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp15", "vtenant15", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, _ := seatAgentWithKey(t, ts, "vtenant15", tok, "agent15")

	message := []byte("which tenant")
	resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify",
		verifyBody(base64.StdEncoding, "agent15", message, ed25519.Sign(priv, message)))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("operator verify without ?tenant=: %d, want 400", resp.StatusCode)
	}
}

// TestVerify_ClusterSeatWithManage_Reaches: a cluster seat holding manage
// is the RFC-0015 OPERATOR seat, not an application — manage lifts D-A3's
// confinement everywhere (confinedTenantSlug) and implies every RFC-0019
// scope on a cluster seat (auth.Identity.Can), so it verifies in a tenant
// it never created. Deliberate, and pinned here so a later narrowing of
// either rule shows up as a failing test rather than a silent change of
// who may call this route.
func TestVerify_ClusterSeatWithManage_Reaches(t *testing.T) {
	ts, _, _ := identityHarness(t)
	tok := seatVerifyApp(t, ts, "vapp16", "vtenant16", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	priv, authID := seatAgentWithKey(t, ts, "vtenant16", tok, "agent16")

	operatorSeat := seatClusterService(t, ts, "v-operator-seat", []string{"manage"})
	_, operatorToken, _ := exchangeApplication(t, ts, "v-operator-seat", operatorSeat, http.StatusOK)

	message := []byte("the operator seat asks")
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators/verify?tenant=vtenant16", operatorToken,
		verifyBody(base64.StdEncoding, "agent16", message, ed25519.Sign(priv, message)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cluster seat holding manage: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out verifyResp
	decode(t, resp, &out)
	if !out.Valid || out.AuthenticatorID != authID {
		t.Fatalf("verify = %+v, want valid with authenticator_id %s", out, authID)
	}
}
