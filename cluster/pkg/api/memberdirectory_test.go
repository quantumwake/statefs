package api_test

import (
	"net/http"
	"strings"
	"testing"
)

// TestMemberListingStaysInTenant: a member of
// tenant A lists A's members — the directory view, no ids or provenance —
// and never tenant B's, whatever ?tenant= it names; an admin of A keeps
// the full rows.
func TestMemberListingStaysInTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	for _, body := range []string{
		`{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`,
		`{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"m"}}`,
	} {
		if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", body); resp.StatusCode/100 != 2 {
			t.Fatalf("tenant %s: %d", body, resp.StatusCode)
		}
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"carol","password":"c"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat carol: %d", resp.StatusCode)
	}

	carol, _ := exchange(t, ts, `{"username":"carol","password":"c"}`, http.StatusOK)
	mallory, _ := exchange(t, ts, `{"username":"mallory","password":"m"}`, http.StatusOK)

	for _, path := range []string{"/api/v1/tenant/members", "/api/v1/tenant/members?tenant=other"} {
		resp := call(t, ts, http.MethodGet, path, carol, "")
		body := bodyOf(t, resp)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"alice"`) || !strings.Contains(body, `"carol"`) {
			t.Fatalf("carol's %s: %d %s", path, resp.StatusCode, body)
		}

		if strings.Contains(body, "mallory") {
			t.Fatalf("carol, a member of acme, listed other's members: %s", body)
		}

		for _, field := range []string{`"id"`, `"identity_id"`, `"tenant_id"`, `"created_by"`, `"act_as"`} {
			if strings.Contains(body, field) {
				t.Fatalf("a member's listing carries %s: %s", field, body)
			}
		}
	}

	resp := call(t, ts, http.MethodGet, "/api/v1/tenant/members?tenant=acme", mallory, "")
	if body := bodyOf(t, resp); strings.Contains(body, "alice") || strings.Contains(body, "carol") {
		t.Fatalf("mallory, admin of other, listed acme's members: %s", body)
	}

	if body := bodyOf(t, call(t, ts, http.MethodGet, "/api/v1/tenant/members", alice, "")); !strings.Contains(body, `"identity_id"`) {
		t.Fatalf("acme's admin lost the full rows: %s", body)
	}
}
