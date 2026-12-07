// enrolltokenrevoke_test.go pins POST /api/v1/tenant/enroll-tokens/revoke:
// the holder of an enrollment URL takes it back; a
// revoked token cannot be redeemed; the answer is 204 whatever the token's
// state, so a rollback can call it twice and nobody can use the route to
// learn whether a token was redeemed; another tenant's admin cannot revoke
// it, and their call is the same 204.
package api_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"testing"
)

func TestEnrollTokenRevoke(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","admin":{"username":"alice","password":"s3cret"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","admin":{"username":"mallory","password":"pw"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"s3cret"}`, http.StatusOK)
	mallory, _ := exchange(t, ts, `{"username":"mallory","password":"pw"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"pipeline","kind":"service"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat pipeline: %d", resp.StatusCode)
	}
	mint := func() string {
		t.Helper()
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", alice, `{"username":"pipeline","caps":["read"]}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mint: %d", resp.StatusCode)
		}
		var en struct {
			Token string `json:"token"`
		}
		decode(t, resp, &en)
		return en.Token
	}
	redeem := func(token string) int {
		t.Helper()
		pub, _, _ := ed25519.GenerateKey(nil)
		resp := call(t, ts, http.MethodPost, "/auth/enroll", "", `{"token":"`+token+`","public_key":"`+base64.StdEncoding.EncodeToString(pub)+`","label":"host"}`)
		resp.Body.Close()
		return resp.StatusCode
	}
	revoke := func(bearer, token string) int {
		t.Helper()
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens/revoke", bearer, `{"token":"`+token+`"}`)
		resp.Body.Close()
		return resp.StatusCode
	}

	// Revoked, then unredeemable; revoking again is the same 204.
	tok := mint()
	if code := revoke(alice, tok); code != http.StatusNoContent {
		t.Fatalf("revoke: %d, want 204", code)
	}
	if code := redeem(tok); code != http.StatusUnauthorized {
		t.Fatalf("a revoked token redeemed: %d, want 401", code)
	}
	if code := revoke(alice, tok); code != http.StatusNoContent {
		t.Fatalf("revoke again: %d, want the same 204", code)
	}

	// Unknown, and already-used: the same 204 — the route checks nothing.
	if code := revoke(alice, "en_nothing-like-this"); code != http.StatusNoContent {
		t.Fatalf("revoke unknown: %d, want 204", code)
	}
	used := mint()
	if code := redeem(used); code != http.StatusOK {
		t.Fatalf("redeem: %d", code)
	}
	if code := revoke(alice, used); code != http.StatusNoContent {
		t.Fatalf("revoke a used token: %d, want 204", code)
	}

	// Another tenant's admin cannot take it back — the same 204, and the
	// token still redeems.
	theirs := mint()
	if code := revoke(mallory, theirs); code != http.StatusNoContent {
		t.Fatalf("another tenant's revoke: %d, want 204 (and no effect)", code)
	}
	if code := redeem(theirs); code != http.StatusOK {
		t.Fatalf("a token another tenant tried to revoke must still redeem: %d", code)
	}

	// The token goes in the body; a bare call is a 400, and no bearer a 401.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens/revoke", alice, `{}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("no token: %d, want 400", resp.StatusCode)
	}
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens/revoke", "", `{"token":"x"}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no bearer: %d, want 401", resp.StatusCode)
	}
}

// The caller that needs this route is an application (a cluster seat with
// enroll.mint, e.g. an application's control plane) acting in a tenant it created:
// it mints for a workspace, the connect fails, it revokes. The route must
// therefore be in the cluster-seat scope table under enroll.mint, or the
// application is refused outright.
func TestEnrollTokenRevoke_ByAnApplicationInItsOwnTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "control-plane", []string{"tenant.create", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "control-plane", priv, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok, `{"slug":"wsp","admin":{"username":"wsp-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=wsp", tok, `{"username":"ws-1","kind":"agent"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat the workspace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=wsp", tok, `{"username":"ws-1","caps":["read","write"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	var en struct {
		Token string `json:"token"`
	}
	decode(t, resp, &en)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens/revoke?tenant=wsp", tok, `{"token":"`+en.Token+`"}`); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("an application revoking in its own tenant: %d %s, want 204", resp.StatusCode, bodyOf(t, resp))
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	if resp := call(t, ts, http.MethodPost, "/auth/enroll", "", `{"token":"`+en.Token+`","public_key":"`+base64.StdEncoding.EncodeToString(pub)+`","label":"ws"}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the revoked token redeemed: %d, want 401", resp.StatusCode)
	}
}
