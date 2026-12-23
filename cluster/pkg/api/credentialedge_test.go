package api_test

import (
	"io"
	"net/http"
	"testing"
)

// SR-41 (security review 2026-09-25): an admin's power over another
// member's credential ends at the tenant's edge: it holds only while
// every live seat the identity has is in this tenant. The person and the
// operator are untouched; a key this tenant minted is still this tenant's
// to revoke.
func TestCredentialStopsAtTheTenantEdge(t *testing.T) {
	ts, _, _ := identityHarness(t)

	// evilco first, with victim as an ordinary member seated nowhere else,
	// so mallory's mint of a key for victim is legitimate at the time.
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"evilco","admin":{"username":"mallory","password":"pw"}}`)
	mallory, _ := exchange(t, ts, `{"username":"mallory","password":"pw"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", mallory, `{"username":"victim","password":"v0"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("victim in evilco: %d", resp.StatusCode)
	}
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", mallory, `{"username":"victim","kind":"api_key","label":"evil"}`)
	evilKey := mintedID(t, resp)
	if evilKey == "" {
		t.Fatal("mint in evilco answered no id")
	}

	// Then the operator gives victim a tenant of their own (an existing
	// identity joins as admin; its password stays "v0"). From here on
	// mallory's power over victim's credentials ends at evilco's edge.
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"victimco","admin":{"username":"victim"}}`)

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members/victim/password", mallory, `{"password":"owned"}`)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("admin reset of an identity seated elsewhere: %d %s, want 403", resp.StatusCode, b)
	}
	exchange(t, ts, `{"username":"victim","password":"owned","tenant":"victimco"}`, http.StatusUnauthorized)

	// "v0" was set in evilco, so it does not open victimco: victim gets a
	// key made there.
	exchange(t, ts, `{"username":"victim","password":"v0","tenant":"victimco"}`, http.StatusBadRequest)
	victim := keypairToken(t, ts, "", "victimco", "victim", []string{"read", "write", "own", "manage"})

	// The person sets their own, wherever they are seated, and it signs in
	// where it was set.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members/victim/password", victim, `{"password":"mine"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("self reset: %d", resp.StatusCode)
	}
	exchange(t, ts, `{"username":"victim","password":"mine","tenant":"victimco"}`, http.StatusOK)

	// An admin still resets a member seated nowhere else.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", mallory, `{"username":"bob","password":"b1"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("bob: %d", resp.StatusCode)
	}
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members/bob/password", mallory, `{"password":"b2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin reset of a member seated only here: %d", resp.StatusCode)
	}
	exchange(t, ts, `{"username":"bob","password":"b2"}`, http.StatusOK)

	// Keys: the one evilco minted for the victim is evilco's to revoke;
	// the one the victim minted in victimco is not.
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", victim, `{"kind":"api_key","label":"home"}`)
	homeKey := mintedID(t, resp)
	if homeKey == "" {
		t.Fatal("mint in victimco answered no id")
	}

	resp = call(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+homeKey+"?username=victim", mallory, ``)
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("revoking a key minted elsewhere: %d %s, want 403", resp.StatusCode, b)
	}

	resp = call(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+evilKey+"?username=victim", mallory, ``)
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoking the key this tenant minted: %d %s, want 200", resp.StatusCode, b)
	}
}

// mintedID reads the authenticator id out of a POST /tenant/authenticators
// answer ({authenticator:{id,...}, key}).
func mintedID(t *testing.T, resp *http.Response) string {
	t.Helper()
	var out map[string]any
	decode(t, resp, &out)
	a, _ := out["authenticator"].(map[string]any)
	id, _ := a["id"].(string)
	return id
}
