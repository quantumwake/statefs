package api_test

import (
	"io"
	"net/http"
	"testing"
)

// SR-41 residual, first half: an
// admin in evilco seats "victim" (an identity that also holds a seat in
// victimco) and mints an api_key for it IN evilco. The mint itself is now
// refused: a key is the identity's, so an admin mints for another member
// only while that member is seated nowhere else. The enrollment-token
// door is the same door.
func TestSR41AnAdminMintsNothingForAMemberSeatedElsewhere(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"victimco","admin":{"username":"victim","password":"victim-secret"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"evilco","admin":{"username":"mallory","password":"pw"}}`)
	mallory, _ := exchange(t, ts, `{"username":"mallory","password":"pw"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", mallory, `{"username":"victim"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat: %d", resp.StatusCode)
	}

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", mallory, `{"username":"victim","kind":"api_key","label":"evil"}`)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("mint for a member seated elsewhere: %d %s, want 403", resp.StatusCode, b)
	}

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", mallory, `{"username":"victim"}`)
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("enrollment token for a member seated elsewhere: %d %s, want 403", resp.StatusCode, b)
	}
}
