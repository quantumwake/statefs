package api_test

import (
	"fmt"
	"net/http"
	"testing"
)

// A password signs in with every capability. A narrowed credential must not
// set one: a key with caps read,own could otherwise set its seat's password
// and then sign in with read, write, own and manage.
func TestNarrowKeyCannotSetAPassword(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"pwcaps","admin":{"username":"boss","password":"b"}}`)
	boss, _ := exchange(t, ts, `{"username":"boss","password":"b"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", boss, `{"username":"pat","password":"p0"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat pat: %d", resp.StatusCode)
	}
	pat, _ := exchange(t, ts, `{"username":"pat","password":"p0"}`, http.StatusOK)

	// pat is a member: read,own is narrowed. boss is an admin: read,write,own
	// is narrowed too (no manage).
	for _, tc := range []struct{ who, tok, caps string }{{"pat", pat, `["read","own"]`}, {"boss", boss, `["read","write","own"]`}} {
		caps := tc.caps
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", tc.tok, `{"kind":"api_key","label":"narrow","caps":`+caps+`}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mint %s key: %d %s", caps, resp.StatusCode, bodyOf(t, resp))
		}
		var minted struct {
			Key string `json:"key"`
		}
		decode(t, resp, &minted)
		narrow, _ := exchange(t, ts, fmt.Sprintf(`{"api_key":%q}`, minted.Key), http.StatusOK)

		resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members/"+tc.who+"/password", narrow, `{"password":"stolen"}`)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("a %s key of %s set its seat's password: %d %s, want 403", caps, tc.who, resp.StatusCode, bodyOf(t, resp))
		}
		resp.Body.Close()
		exchange(t, ts, `{"username":"`+tc.who+`","password":"stolen"}`, http.StatusUnauthorized)
	}

	// The person with a full credential still sets their own; an admin still resets a member's.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members/pat/password", pat, `{"password":"p1"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("self reset with a password token: %d", resp.StatusCode)
	}
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members/pat/password", boss, `{"password":"p2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin reset: %d", resp.StatusCode)
	}
	exchange(t, ts, `{"username":"pat","password":"p2"}`, http.StatusOK)
}
