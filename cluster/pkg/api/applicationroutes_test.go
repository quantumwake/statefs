// applicationroutes_test.go — the HTTP-level oracles RFC-0019 §15.11
// names for D-A8 (the seven new clusterSeatRoutes rows) and D-A9/D-A10's
// shared shape check (tenantAdminPower), driven at the real mux (the
// pattern-keyed door makes routing part of the contract — see
// clusterScopeFor). TestApplicationRouteCeilingIsClosed
// (applications_test.go) already exercises the seven rows end to end in
// sequence; the tests here pin each rule on its own, including the
// refusals TestApplicationRouteCeilingIsClosed does not reach.
package api_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net/http"
	"testing"
)

// TestClusterSeatRouteTableIsKeyedByPattern is I-7's own oracle: a DELETE
// on the CONCRETE path /api/v1/tenant/members/agent-7 must resolve the
// row registered as the PATTERN "DELETE /api/v1/tenant/members/{name}".
// A door keyed on r.URL.Path (the pre-D-A8 shape) could never match a
// route carrying a path variable at all — this is exactly the defect
// §15.1 names.
func TestClusterSeatRouteTableIsKeyedByPattern(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa-pattern", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "raa-pattern", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"raa-pattern-t","display_name":"P","admin":{"username":"pattern-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-pattern-t", tok,
		`{"username":"agent-7","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat agent-7: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/members/agent-7?tenant=raa-pattern-t", tok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("remove agent-7 by its concrete path: %d, want 200 (r.Pattern must key the table, not r.URL.Path)", resp.StatusCode)
	}
}

// TestApplicationRemovesItsOwnAgent is §15.11's named oracle: 200
// {"removed"}; the identity row survives; its grants in this tenant are
// gone (cascade, unchanged); the credential minted in this tenant for
// this identity is gone (D-A8's RemoveMembership sweep). (A credential
// minted in ANOTHER tenant surviving the same sweep is pinned at the
// store level — TestRemoveMembershipSweepsCredentialsMintedThere,
// cluster/pkg/postgres — since exercising a second tenant here would
// itself violate D-A6's "every live seat in a tenant THIS application
// created" rule the moment the operator seated the same identity
// elsewhere.)
func TestApplicationRemovesItsOwnAgent(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa-remove", []string{"tenant.create", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "raa-remove", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"raa-remove-t","display_name":"R","admin":{"username":"remove-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-remove-t", tok,
		`{"username":"remove-agent","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat remove-agent: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	tenant := ids.tenants["raa-remove-t"]
	var membershipID string
	for id, m := range ids.memberships {
		if m.TenantID == tenant.ID && m.Username == "remove-agent" {
			membershipID = id
		}
	}

	if membershipID == "" {
		t.Fatal("could not find remove-agent's own membership before removal")
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=raa-remove-t", `{"namespace":"raa-remove-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=raa-remove-t", tok,
		`{"username":"remove-agent","namespace":"raa-remove-ns","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant remove-agent: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=raa-remove-t", tok,
		fmt.Sprintf(`{"username":"remove-agent","kind":"public_key","public_key":%q}`, base64.StdEncoding.EncodeToString(pub))); resp.StatusCode != http.StatusOK {
		t.Fatalf("register agent key: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	agent, ok, err := ids.IdentityByUsername(context.Background(), "remove-agent")
	if err != nil || !ok {
		t.Fatalf("identity lookup before removal: %v, %v", ok, err)
	}

	resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/members/remove-agent?tenant=raa-remove-t", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("remove remove-agent: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Removed string `json:"removed"`
	}
	decode(t, resp, &out)
	if out.Removed != "remove-agent" {
		t.Fatalf("removed = %q, want remove-agent", out.Removed)
	}

	if _, ok, err := ids.IdentityByUsername(context.Background(), "remove-agent"); err != nil || !ok {
		t.Fatal("the identity did not survive removal")
	}

	if _, stillMember := ids.memberships[membershipID]; stillMember {
		t.Fatal("the membership row survived removal")
	}

	if _, stillGranted := ids.grants[membershipID+"|raa-remove-ns"]; stillGranted {
		t.Fatal("the grant survived removal")
	}

	for _, a := range ids.auths {
		if a.IdentityID == agent.ID {
			t.Fatalf("an authenticator minted in this tenant survived removal: %+v", a.Authenticator)
		}
	}
}

// TestApplicationRefusedRemovingAPersonItMerelySeated is §15.11's named
// oracle for D-A6's rule 1: an identity the operator seated directly —
// created_by nil, never this application — answers as a name that does
// not exist.
func TestApplicationRefusedRemovingAPersonItMerelySeated(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa-merely", []string{"tenant.create", "member.create", "tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "raa-merely", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"raa-merely-t","display_name":"M","admin":{"username":"merely-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-merely-t",
		`{"username":"merely-seated","password":"x"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator seats merely-seated: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	seatedCode, seatedBody := answerOf(t, ts, http.MethodDelete, "/api/v1/tenant/members/merely-seated?tenant=raa-merely-t", tok, "")
	absentCode, absentBody := answerOf(t, ts, http.MethodDelete, "/api/v1/tenant/members/no-such-person?tenant=raa-merely-t", tok, "")
	sameAnswer(t, http.MethodDelete, "/api/v1/tenant/members/{name}", absentBody, seatedBody, absentCode, seatedCode)

	// The same answer reaches the key and grant routes through the same
	// door (memberOf/selfOrAdmin), not a second copy of the rule.
	keysCode, keysBody := answerOf(t, ts, http.MethodGet, "/api/v1/tenant/authenticators?tenant=raa-merely-t&username=merely-seated", tok, "")
	keysAbsentCode, keysAbsentBody := answerOf(t, ts, http.MethodGet, "/api/v1/tenant/authenticators?tenant=raa-merely-t&username=no-such-person", tok, "")
	sameAnswer(t, http.MethodGet, "/api/v1/tenant/authenticators", keysAbsentBody, keysBody, keysAbsentCode, keysCode)

	grantCode, grantBody := answerOf(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=raa-merely-t", tok,
		`{"username":"merely-seated","namespace":"does-not-matter","access":"read"}`)
	grantAbsentCode, grantAbsentBody := answerOf(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=raa-merely-t", tok,
		`{"username":"no-such-person","namespace":"does-not-matter","access":"read"}`)
	sameAnswer(t, http.MethodPost, "/api/v1/tenant/grants", grantAbsentBody, grantBody, grantAbsentCode, grantCode)
}

// TestApplicationRefusedRemovingAnUnseatedIdentity is §15.11's named
// oracle: an identity that exists (and this application DID create it)
// but holds no live seat in the tenant named answers the same 404
// "unknown identity" as a username that names no identity. D-A6 is
// not reached either way.
func TestApplicationRefusedRemovingAnUnseatedIdentity(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa-unseated", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "raa-unseated", priv, http.StatusOK)

	for _, slug := range []string{"raa-unseated-t1", "raa-unseated-t2"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
			fmt.Sprintf(`{"slug":%q,"display_name":"U","admin":{"username":%q,"password":""}}`, slug, slug+"-admin")); resp.StatusCode != http.StatusOK {
			t.Fatalf("create %s: %d %s", slug, resp.StatusCode, bodyOf(t, resp))
		}
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-unseated-t1", tok,
		`{"username":"only-in-t1","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat only-in-t1: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	unseated := call(t, ts, http.MethodDelete, "/api/v1/tenant/members/only-in-t1?tenant=raa-unseated-t2", tok, "")
	missing := call(t, ts, http.MethodDelete, "/api/v1/tenant/members/does-not-exist-at-all?tenant=raa-unseated-t2", tok, "")
	unseatedBody, missingBody := bodyOf(t, unseated), bodyOf(t, missing)
	if unseated.StatusCode != http.StatusNotFound || missing.StatusCode != http.StatusNotFound || unseatedBody != missingBody {
		t.Fatalf("unseated %d %s, missing %d %s, want one 404", unseated.StatusCode, unseatedBody, missing.StatusCode, missingBody)
	}
}

// TestApplicationListsAndRevokesItsAgentKey is §15.11's named oracle: the
// GET answers the existing shape, the DELETE by {id} answers 200, and
// both refuse a foreign identity (an operator-seated person, never
// created by this application).
func TestApplicationListsAndRevokesItsAgentKey(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa-keys", []string{"tenant.create", "member.create", "enroll.mint", "tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "raa-keys", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"raa-keys-t","display_name":"K","admin":{"username":"keys-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-keys-t", tok,
		`{"username":"keys-agent","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat keys-agent: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	regResp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=raa-keys-t", tok,
		fmt.Sprintf(`{"username":"keys-agent","kind":"public_key","public_key":%q,"label":"agent key"}`, base64.StdEncoding.EncodeToString(pub)))
	if regResp.StatusCode != http.StatusOK {
		t.Fatalf("register agent key: %d %s", regResp.StatusCode, bodyOf(t, regResp))
	}

	var registered struct {
		Authenticator struct {
			ID string `json:"id"`
		} `json:"authenticator"`
	}
	decode(t, regResp, &registered)

	listResp := call(t, ts, http.MethodGet, "/api/v1/tenant/authenticators?tenant=raa-keys-t&username=keys-agent", tok, "")
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list keys: %d %s", listResp.StatusCode, bodyOf(t, listResp))
	}

	var listed struct {
		Authenticators []struct {
			ID string `json:"id"`
		} `json:"authenticators"`
	}
	decode(t, listResp, &listed)
	if len(listed.Authenticators) != 1 || listed.Authenticators[0].ID != registered.Authenticator.ID {
		t.Fatalf("listed = %v, want exactly [%s]", listed.Authenticators, registered.Authenticator.ID)
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-keys-t",
		`{"username":"foreign-in-keys","password":"x"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator seats foreign-in-keys: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	listCode, listBody := answerOf(t, ts, http.MethodGet, "/api/v1/tenant/authenticators?tenant=raa-keys-t&username=foreign-in-keys", tok, "")
	listAbsentCode, listAbsentBody := answerOf(t, ts, http.MethodGet, "/api/v1/tenant/authenticators?tenant=raa-keys-t&username=no-such-person", tok, "")
	sameAnswer(t, http.MethodGet, "/api/v1/tenant/authenticators", listAbsentBody, listBody, listAbsentCode, listCode)

	revokeCode, revokeBody := answerOf(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+registered.Authenticator.ID+"?tenant=raa-keys-t&username=foreign-in-keys", tok, "")
	revokeAbsentCode, revokeAbsentBody := answerOf(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+registered.Authenticator.ID+"?tenant=raa-keys-t&username=no-such-person", tok, "")
	sameAnswer(t, http.MethodDelete, "/api/v1/tenant/authenticators/{id}", revokeAbsentBody, revokeBody, revokeAbsentCode, revokeCode)

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+registered.Authenticator.ID+"?tenant=raa-keys-t&username=keys-agent", tok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke its own agent's key: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestApplicationRegistersAgentKey is §15.11's named oracle plus the
// §15.12 rulings: 200 with minted_in_tenant_id stamped to this tenant;
// caps narrow within the TENANT vocabulary (read/write/own) — a scope
// name is 400, never silently dropped or accepted; empty caps default to
// the ordinary read,write,own (Q9 — no special default here); the same
// public key twice is 409; and Q8 — a POST of kind api_key is accepted
// beside public_key.
func TestApplicationRegistersAgentKey(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa-register", []string{"tenant.create", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "raa-register", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"raa-register-t","display_name":"R","admin":{"username":"register-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-register-t", tok,
		`{"username":"register-agent","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat register-agent: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	pubB64 := base64.StdEncoding.EncodeToString(pub)
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=raa-register-t", tok,
		fmt.Sprintf(`{"username":"register-agent","kind":"public_key","public_key":%q}`, pubB64))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var registered struct {
		Authenticator struct {
			MintedInTenantID *string  `json:"minted_in_tenant_id"`
			Caps             []string `json:"caps"`
		} `json:"authenticator"`
	}
	decode(t, resp, &registered)

	if registered.Authenticator.MintedInTenantID == nil || *registered.Authenticator.MintedInTenantID == "" {
		t.Fatal("minted_in_tenant_id is empty, want this tenant's id")
	}

	if len(registered.Authenticator.Caps) == 0 {
		t.Fatal("Q9: empty caps must default to something (read,write,own), got none")
	}

	for _, c := range registered.Authenticator.Caps {
		if c == "tenant.read" || c == "tenant.create" || c == "member.create" || c == "enroll.mint" {
			t.Fatalf("a cluster scope name reached a tenant-seat key: %v", registered.Authenticator.Caps)
		}
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=raa-register-t", tok,
		`{"username":"register-agent","kind":"public_key","public_key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","caps":["tenant.read"]}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a scope name in caps: %d, want 400", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=raa-register-t", tok,
		fmt.Sprintf(`{"username":"register-agent","kind":"public_key","public_key":%q}`, pubB64)); resp.StatusCode != http.StatusConflict {
		t.Fatalf("the same public key twice: %d, want 409", resp.StatusCode)
	}

	// Q8: api_key accepted beside public_key.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=raa-register-t", tok,
		`{"username":"register-agent","kind":"api_key","label":"agent api key"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("Q8: api_key registration refused: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestApplicationGrantsAndRevokesAccess is §15.11's named oracle: POST
// and DELETE succeed for a namespace this tenant owns; a namespace in
// another tenant is 404; an invalid access value is 400; and a grantee
// the application did not create answers as a name that does not exist.
func TestApplicationGrantsAndRevokesAccess(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa-grants", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "raa-grants", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"raa-grants-t","display_name":"G","admin":{"username":"grants-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-grants-t", tok,
		`{"username":"grants-agent","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat grants-agent: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=raa-grants-t", `{"namespace":"raa-grants-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"raa-grants-t2","display_name":"G2","admin":{"username":"grants-admin2","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create second tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=raa-grants-t2", `{"namespace":"raa-grants-ns2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace in second tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=raa-grants-t", tok,
		`{"username":"grants-agent","namespace":"raa-grants-ns","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=raa-grants-t", tok,
		`{"username":"grants-agent","namespace":"raa-grants-ns2","access":"read"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("grant a namespace owned by another tenant: %d, want 404", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=raa-grants-t", tok,
		`{"username":"grants-agent","namespace":"raa-grants-ns","access":"delete-everything"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid access value: %d, want 400", resp.StatusCode)
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-grants-t",
		`{"username":"foreign-in-grants","password":"x"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator seats foreign-in-grants: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	foreignCode, foreignBody := answerOf(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=raa-grants-t", tok,
		`{"username":"foreign-in-grants","namespace":"raa-grants-ns","access":"read"}`)
	absentCode, absentBody := answerOf(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=raa-grants-t", tok,
		`{"username":"no-such-person","namespace":"raa-grants-ns","access":"read"}`)
	sameAnswer(t, http.MethodPost, "/api/v1/tenant/grants", absentBody, foreignBody, absentCode, foreignCode)

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/grants?tenant=raa-grants-t&username=grants-agent&namespace=raa-grants-ns", tok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestApplicationGrantListIsTheTenantsGrants is §15.11's named oracle:
// the GET answers the TENANT'S grants (tenantAdminPower's admin
// branch), never grantsOnMine — which would answer nothing at all, since
// the application itself owns no namespace in the tenant it created.
func TestApplicationGrantListIsTheTenantsGrants(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "raa-grantlist", []string{"tenant.create", "member.create", "tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "raa-grantlist", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"raa-grantlist-t","display_name":"L","admin":{"username":"gl-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-grantlist-t", tok,
		`{"username":"gl-agent","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat gl-agent: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=raa-grantlist-t", `{"namespace":"gl-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=raa-grantlist-t", tok,
		`{"username":"gl-agent","namespace":"gl-ns","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp := call(t, ts, http.MethodGet, "/api/v1/tenant/grants?tenant=raa-grantlist-t", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list grants: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Grants []struct {
			Username  string `json:"username"`
			Namespace string `json:"namespace"`
		} `json:"grants"`
	}
	decode(t, resp, &out)
	if len(out.Grants) != 1 || out.Grants[0].Username != "gl-agent" || out.Grants[0].Namespace != "gl-ns" {
		t.Fatalf("grant list = %v, want exactly gl-agent/gl-ns", out.Grants)
	}
}

// TestTenantAdminPowerIsOnePredicate is §15.11's named oracle: an
// ordinary non-admin seat is refused managing another member; an
// ordinary admin's power is unchanged; a confined application (D-A8's
// new term) IS this power inside a tenant it created; and a
// manage-holding cluster seat (§14's unconfined shape) stays unconfined
// — the new || a.clusterSeated() term must never NARROW what manage
// already granted.
func TestTenantAdminPowerIsOnePredicate(t *testing.T) {
	ts, _, _ := identityHarness(t)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"raa-tap","display_name":"T","admin":{"username":"tap-admin","password":"a"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	adminTok, _ := exchange(t, ts, `{"username":"tap-admin","password":"a"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", adminTok, `{"username":"tap-member","password":"m"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat tap-member: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	memberTok, _ := exchange(t, ts, `{"username":"tap-member","password":"m"}`, http.StatusOK)

	if resp := call(t, ts, http.MethodPatch, "/api/v1/tenant/members/tap-admin", memberTok, `{"is_admin":false}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("ordinary non-admin member manages another seat: %d, want 403", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPatch, "/api/v1/tenant/members/tap-member", adminTok, `{"is_admin":false}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin manages a member: %d, want 200", resp.StatusCode)
	}

	priv, _ := seatApplication(t, ts, "raa-tap-app", []string{"tenant.create", "member.create"})
	_, appTok, _ := exchangeApplication(t, ts, "raa-tap-app", priv, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", appTok,
		`{"slug":"raa-tap-app-t","display_name":"A","admin":{"username":"tap-app-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application creates its own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=raa-tap-app-t", appTok,
		`{"username":"tap-app-agent","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat tap-app-agent: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/members/tap-app-agent?tenant=raa-tap-app-t", appTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("confined application is not this tenant's admin power: %d, want 200", resp.StatusCode)
	}

	// PATCH …/members/{name} is deliberately absent from clusterSeatRoutes
	// (§15.10 — "MUST stay absent") for every cluster seat, manage-holding
	// or not: the closed table gates by SCOPE first, before confinedTenant
	// or tenantAdminPower are ever reached, so "unconfined" here means
	// only "confinedTenant's ownership check is bypassed", never "the
	// route ceiling itself is lifted". The meaningful place to see
	// tenantAdminPower admit this seat to a tenant it did NOT create is
	// one of the seven D-A8 routes that DOES reach selfOrAdmin — listing
	// a member's keys — which `manage` also reaches via Can's own
	// implying rule (auth.Identity.Can: manage implies every cluster
	// scope on a cluster seat).
	mgPriv := seatClusterService(t, ts, "raa-tap-mg", []string{"manage"})
	_, mgTok, _ := exchangeApplication(t, ts, "raa-tap-mg", mgPriv, http.StatusOK)

	if resp := call(t, ts, http.MethodGet, "/api/v1/tenant/authenticators?tenant=raa-tap&username=tap-member", mgTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("manage-holding cluster seat lists a member's keys in a tenant it did not create: %d, want 200", resp.StatusCode)
	}
}

// TestEachApplicationRouteDemandsItsOwnScope is the per-row half of
// §15.11's permissions-matrix item, and the one property
// TestApplicationRouteCeilingIsClosed cannot show because it holds every
// scope at once: each of the seven D-A8 rows passes the door ONLY with
// the scope clusterSeatRoutes names for it, and is 403 "lacks the …
// capability" with either of the other two. Rows and scopes are read out
// of the table's own spelling here on purpose — a row silently retyped
// (a pattern that no longer matches the mux, or a scope swapped) shows up
// as a failure rather than as a route that quietly stopped working.
func TestEachApplicationRouteDemandsItsOwnScope(t *testing.T) {
	rows := []struct{ scope, method, path, body string }{
		{"member.create", http.MethodDelete, "/api/v1/tenant/members/ghost?tenant=%s", ""},
		{"tenant.read", http.MethodGet, "/api/v1/tenant/authenticators?tenant=%s&username=ghost", ""},
		{"enroll.mint", http.MethodPost, "/api/v1/tenant/authenticators?tenant=%s", `{"username":"ghost","kind":"public_key","public_key":"x"}`},
		{"enroll.mint", http.MethodDelete, "/api/v1/tenant/authenticators/some-id?tenant=%s&username=ghost", ""},
		{"tenant.read", http.MethodGet, "/api/v1/tenant/grants?tenant=%s", ""},
		{"member.create", http.MethodPost, "/api/v1/tenant/grants?tenant=%s", `{"username":"ghost","namespace":"n","access":"read"}`},
		{"member.create", http.MethodDelete, "/api/v1/tenant/grants?tenant=%s&username=ghost&namespace=n", ""},
	}

	// One application per scope, each with tenant.create so it owns a
	// tenant of its own to name — confinedTenant refuses any other.
	scopes := []string{"member.create", "tenant.read", "enroll.mint"}
	tokens := map[string]string{}
	tenants := map[string]string{}
	ts, _, _ := identityHarness(t)
	for i, scope := range scopes {
		name := fmt.Sprintf("raa-scope-%d", i)
		slug := name + "-t"
		priv, _ := seatApplication(t, ts, name, []string{"tenant.create", scope})
		_, tok, _ := exchangeApplication(t, ts, name, priv, http.StatusOK)
		if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
			fmt.Sprintf(`{"slug":%q,"display_name":"S","admin":{"username":%q,"password":""}}`, slug, name+"-admin")); resp.StatusCode != http.StatusOK {
			t.Fatalf("%s creates its own tenant: %d %s", name, resp.StatusCode, bodyOf(t, resp))
		}

		tokens[scope] = tok
		tenants[scope] = slug
	}

	for _, row := range rows {
		for _, held := range scopes {
			path := fmt.Sprintf(row.path, tenants[held])
			resp := call(t, ts, row.method, path, tokens[held], row.body)
			if held == row.scope {
				// The target is deliberately an identity nobody created,
				// so the answer past the door is a 404/400 about THAT —
				// never a 403, which would mean the door refused.
				if resp.StatusCode == http.StatusForbidden {
					t.Errorf("%s %s holding %s → 403, want the door to pass it (%s)",
						row.method, row.path, held, bodyOf(t, resp))
				}

				continue
			}

			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s holding only %s → %d, want 403 (the row needs %s)",
					row.method, row.path, held, resp.StatusCode, row.scope)
			}
		}
	}
}
