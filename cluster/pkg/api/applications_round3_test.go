// applications_round3_test.go — the third review round of the
// applications-hardening change, plus finding 11 (a request that landed
// in the same round): one test per finding that changes
// behavior, named to read as the claim it pins. Findings 8 (documentation)
// and 10 (seatedOnlyInTenantsOf reads the seat's own
// TenantCreatedByMembershipID instead of a second query) add no test of
// their own — 10's behavior is unchanged and already pinned by
// TestApplicationCannotMintOntoAnIdentitySeatedElsewhere. See RFC-0019
// §14 for the vocabulary (application, application key, cluster seat,
// _cluster, creator family, D-A6, D-A7).
package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// retireSeatDirectly stamps retired_at on one seat straight in the fake
// store, standing in for whatever sweep would have done it for real (an
// ephemeral session's idle window lapsing, RetireExpiredIdentities) —
// the round three findings about retired seats do not care HOW a seat
// came to be retired, only that write routes refuse one once it is.
func retireSeatDirectly(ids *fakeIdentity, tenantSlug, username string) {
	for id, m := range ids.memberships {
		if m.TenantSlug != tenantSlug || m.Username != username {
			continue
		}

		now := time.Now()
		m.RetiredAt = &now
		ids.memberships[id] = m
		return
	}
}

// Finding 1: purging an application must not drop the D-A7 fence by
// moving the tenants it created into the operator family — refused while
// any tenant still links to the seat.
func TestPurgeRefusedWhileATenantStillLinks(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "linked-app-r3", []string{"tenant.create", "tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "linked-app-r3", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"linked-tenant-r3","display_name":"LT","admin":{"username":"lt-admin-r3","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application creates a tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/linked-app-r3?tenant=_cluster", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}

	resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/linked-app-r3?tenant=_cluster&purge=true", "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("purge while a tenant still links: %d, want 409 %s", resp.StatusCode, bodyOf(t, resp))
	}

	var refusal struct {
		Code string `json:"code"`
	}
	decode(t, resp, &refusal)
	if refusal.Code != "tenants_still_linked" {
		t.Fatalf("purge refusal code = %q, want tenants_still_linked", refusal.Code)
	}

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/cluster/tenants/linked-tenant-r3", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("delete the linked tenant: %d", resp.StatusCode)
	}

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/linked-app-r3?tenant=_cluster&purge=true", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("purge once unlinked: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// Finding 2: a credential minted in a tenant must not outlive that
// tenant's deletion — it dies with it (CASCADE), never falls back to the
// legacy (NULL-stamped) reading that would let it keep exchanging.
//
// The identity is seated in a SECOND tenant on purpose: with a live seat
// left, 401 can only mean that the key itself is gone.
func TestTenantDeleteRevokesKeysMintedInIt(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"doomed-r3","display_name":"D","admin":{"username":"doomed-admin-r3","password":"pw"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"survivor-r3","display_name":"S","admin":{"username":"survivor-admin-r3","password":"pw"}}`)
	admin, _ := exchange(t, ts, `{"username":"doomed-admin-r3","password":"pw"}`, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"doomed-svc-r3","kind":"service"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat service in the doomed tenant: %d", resp.StatusCode)
	}

	// SR-41: the key is minted while the service is seated only here (an
	// admin mints for a member seated nowhere else); the second seat comes
	// after. The key never acts there.
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", admin, `{"username":"doomed-svc-r3","kind":"api_key","label":"k"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("issue key through the doomed tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=survivor-r3", `{"username":"doomed-svc-r3","kind":"service"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat the same service in the surviving tenant: %d", resp.StatusCode)
	}

	var issued struct {
		Key string `json:"key"`
	}
	decode(t, resp, &issued)

	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"api_key":%q,"tenant":"doomed-r3"}`, issued.Key)); resp.StatusCode != http.StatusOK {
		t.Fatalf("the key signs in where it was made: %d, want 200 %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/cluster/tenants/doomed-r3", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("delete the doomed tenant: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"api_key":%q,"tenant":"survivor-r3"}`, issued.Key)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("key minted in a deleted tenant still exchanged: %d, want 401", resp.StatusCode)
	}
}

// TestApplicationMakesAKeyInEachOfItsTenants: an agent the application
// seated in two of its own tenants needs a key from each. The application
// may make both, each acts in its own tenant, and the moment the agent has a
// seat in a tenant of somebody else the application may make no more.
func TestApplicationMakesAKeyInEachOfItsTenants(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "two-app", []string{"tenant.create", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "two-app", priv, http.StatusOK)
	keys := map[string]invitedKey{}
	mint := func(tenant string) int {
		t.Helper()
		k := newInvitedKey(t)
		keys[tenant] = k
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant="+tenant, tok,
			fmt.Sprintf(`{"username":"two-agent","kind":"public_key","public_key":%q}`, k.b64))
		return resp.StatusCode
	}

	for _, tenant := range []string{"two-one", "two-two"} {
		wantStatus(t, call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
			fmt.Sprintf(`{"slug":%q,"admin":{"username":"two-admin","password":""}}`, tenant)), http.StatusOK, "create "+tenant)
		wantStatus(t, call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant="+tenant, tok,
			`{"username":"two-agent","kind":"agent"}`), http.StatusOK, "seat in "+tenant)
		if got := mint(tenant); got != http.StatusOK {
			t.Fatalf("mint in %s: %d, want 200", tenant, got)
		}
	}

	for tenant, other := range map[string]string{"two-one": "two-two", "two-two": "two-one"} {
		present := keys[tenant].of("two-agent")
		exchange(t, ts, present(tenant), http.StatusOK)
		exchange(t, ts, present(other), http.StatusBadRequest)
	}

	wantStatus(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"two-foreign","admin":{"username":"two-boss","password":"b"}}`), http.StatusOK, "a tenant of the operator")
	wantStatus(t, opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=two-foreign", `{"username":"two-agent","kind":"agent"}`), http.StatusOK, "a seat there")
	if got := mint("two-two"); got != http.StatusForbidden {
		t.Fatalf("mint for an agent with a seat in the operator's tenant: %d, want 403", got)
	}
}

// Finding 3: revoking must not leave an unused enrollment token alive —
// one minted before revocation must not still redeem after.
func TestRevokeDeletesUnusedEnrollmentTokens(t *testing.T) {
	ts, _, _ := identityHarness(t)
	seatApplication(t, ts, "token-cleanup-r3", []string{"tenant.read"})

	resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=_cluster", `{"username":"token-cleanup-r3"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint enrollment token: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var minted struct {
		Token string `json:"token"`
	}
	decode(t, resp, &minted)

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/token-cleanup-r3?tenant=_cluster", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}

	k := newInvitedKey(t)
	resp = call(t, ts, http.MethodPost, "/auth/enroll", "", fmt.Sprintf(`{"token":%q,"public_key":%q,"label":"late"}`, minted.Token, k.b64))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked application's enrollment token still redeemed: %d, want 401 %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// Finding 4: an identity an invitation creates must be namable by the
// application that minted the invitation — created_by copies the
// invitation's own, not NULL.
func TestInvitationRedeemedIdentityIsNamableByItsInvitingApplication(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "inviter-app-r3", []string{"tenant.create", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "inviter-app-r3", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"inv-tenant-r3","display_name":"Inv","admin":{"username":"inv-admin-r3","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application creates its own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	invResp := call(t, ts, http.MethodPost, "/api/v1/tenant/invitations?tenant=inv-tenant-r3", tok,
		`{"kind":"agent","caps":["read","write"],"name_prefix":"ag-r3","uses":1}`)
	if invResp.StatusCode != http.StatusOK {
		t.Fatalf("application mints an invitation: %d %s", invResp.StatusCode, bodyOf(t, invResp))
	}

	var minted struct {
		Token string `json:"token"`
	}
	decode(t, invResp, &minted)

	k := newInvitedKey(t)
	redeemResp := call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(minted.Token, k, "session", k.proof(minted.Token), ""))
	if redeemResp.StatusCode != http.StatusOK {
		t.Fatalf("redeem invitation: %d %s", redeemResp.StatusCode, bodyOf(t, redeemResp))
	}

	var redeemed struct {
		Authenticator struct {
			Username string `json:"username"`
		} `json:"authenticator"`
	}
	decode(t, redeemResp, &redeemed)

	// Before the fix, created_by was NULL and D-A6 (applicationMayNameIdentity)
	// would refuse this as a foreign identity even though this very
	// application's invitation created it.
	mintResp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=inv-tenant-r3", tok,
		fmt.Sprintf(`{"username":%q}`, redeemed.Authenticator.Username))
	if mintResp.StatusCode != http.StatusOK {
		t.Fatalf("application mints onto its own invited agent: %d %s", mintResp.StatusCode, bodyOf(t, mintResp))
	}
}

// Finding 5: the operator's own ?tenant=_cluster on namespace create must
// be refused exactly like a bearer's own claims naming _cluster are (F8)
// — the reserved tenant never owns namespace data — and refused BEFORE
// the namespace is pinned, so a rejected call leaves nothing behind. The
// first fix put the check in stampOwnership, which runs only after
// handleNamespaceCreate has already resolved a node and written the
// scope; the refusal moved to namespaceWritePlane, the one door every
// namespace write passes before it writes anything.
func TestOperatorCannotStampNamespaceAsOwnedByCluster(t *testing.T) {
	ts, ids, _ := identityHarness(t)

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=_cluster",
		`{"namespace":"cluster-owned-ns-r3","scope":{"tag":"r3-orphan"}}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("?tenant=_cluster on namespace create: %d, want 403 %s", resp.StatusCode, bodyOf(t, resp))
	}

	if _, _, found, _ := ids.NamespaceOwner(context.Background(), "cluster-owned-ns-r3"); found {
		t.Fatalf("the refused namespace was stamped with an owner anyway")
	}

	// The scope is the write handleNamespaceCreate does BEFORE it reaches
	// stampOwnership, and a namespace with a scope has a record: a refusal
	// down in stampOwnership answers 403 and leaves that record standing.
	if resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/cluster-owned-ns-r3", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the refused namespace has a record anyway: %d, want 404 %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// Finding 6: a retired seat must refuse a fresh grant and an is_admin
// flip, not just a fresh authenticator/enrollment token/password.
func TestRetiredSeatRefusesNewGrantsAndAdminFlips(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"retire-write-r3","display_name":"RW","admin":{"username":"rw-admin-r3","password":"a"}}`)
	admin, _ := exchange(t, ts, `{"username":"rw-admin-r3","password":"a"}`, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"rw-member-r3","password":"p"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat member: %d", resp.StatusCode)
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=retire-write-r3", `{"namespace":"rw-ns-r3"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	retireSeatDirectly(ids, "retire-write-r3", "rw-member-r3")

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants", admin,
		`{"username":"rw-member-r3","namespace":"rw-ns-r3","access":"read"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("grant onto a retired seat: %d, want 404 %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPatch, "/api/v1/tenant/members/rw-member-r3", admin, `{"is_admin":true}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("admin flip on a retired seat: %d, want 404 %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// Finding 7: a confined application naming an identity with the wrong
// kind must see D-A6's 403 before the 409 kind conflict — the 409 would
// leak that the username exists and what kind it is to an application
// that has no business learning either.
func TestKindMismatchNeverLeaksBeforeTheDA6Refusal(t *testing.T) {
	ts, _, _ := identityHarness(t)

	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"op-tenant-r3","display_name":"Op","admin":{"username":"op-admin-r3","password":"a"}}`)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=op-tenant-r3", `{"username":"op-service-r3","kind":"service"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator seats a service identity: %d", resp.StatusCode)
	}

	priv, _ := seatApplication(t, ts, "confined-kind-r3", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "confined-kind-r3", priv, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"confined-kind-tenant-r3","display_name":"CK","admin":{"username":"ck-admin-r3","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application creates its own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=confined-kind-tenant-r3", tok,
		`{"username":"op-service-r3","kind":"person"}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("kind mismatch on a foreign identity answered %d, want 403 (D-A6 first)", resp.StatusCode)
	}
}

// Finding 9: ?purge present but empty is a caller mistake (400), never
// silently treated as absent (false) — which would have quietly done an
// ordinary revoke.
func TestPurgeQueryPresentButEmptyIsARefusal(t *testing.T) {
	ts, _, _ := identityHarness(t)
	seatApplication(t, ts, "empty-purge-r3", []string{"tenant.read"})

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/empty-purge-r3?tenant=_cluster", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/empty-purge-r3?tenant=_cluster&purge=", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("?purge= (present, empty): %d, want 400 %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// Finding 11: an application-team ask — POST
// /api/v1/tenant/members with create_only:true refuses (409,
// identity_exists) rather than reuse a same-named identity, so an
// application that mints every one of its agents' usernames itself
// cannot seat one organization's machine into another's tenant on a
// collision. Without the flag, the existing reuse behavior holds.
func TestMembersCreateOnlyRefusesOnUsernameCollision(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"create-only-a-r3","display_name":"A","admin":{"username":"co-admin-a-r3","password":"a"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"create-only-b-r3","display_name":"B","admin":{"username":"co-admin-b-r3","password":"b"}}`)
	adminA, _ := exchange(t, ts, `{"username":"co-admin-a-r3","password":"a"}`, http.StatusOK)
	adminB, _ := exchange(t, ts, `{"username":"co-admin-b-r3","password":"b"}`, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", adminA, `{"username":"bot-1-r3","kind":"service"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat bot-1-r3 in A: %d", resp.StatusCode)
	}

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", adminB, `{"username":"bot-1-r3","kind":"service","create_only":true}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("create_only collision: %d, want 409 %s", resp.StatusCode, bodyOf(t, resp))
	}

	var refusal struct {
		Code string `json:"code"`
	}
	decode(t, resp, &refusal)
	if refusal.Code != "identity_exists" {
		t.Fatalf("collision code = %q, want identity_exists", refusal.Code)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", adminB, `{"username":"bot-1-r3","kind":"service"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("ordinary reuse across tenants without create_only: %d, want 200 %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// twoTenantNamespace is finding 12's fixture: two operator-created
// tenants, each with an admin bearer, and one namespace created by the
// FIRST tenant's admin carrying a scope of its own. It answers the two
// bearer tokens.
func twoTenantNamespace(t *testing.T, ts *httptest.Server, namespace string) (ownerToken, strangerToken string) {
	t.Helper()
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"ns-owner-r3","display_name":"Owner","admin":{"username":"ns-owner-admin-r3","password":"o"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"ns-stranger-r3","display_name":"Stranger","admin":{"username":"ns-stranger-admin-r3","password":"s"}}`)
	ownerToken, _ = exchange(t, ts, `{"username":"ns-owner-admin-r3","password":"o"}`, http.StatusOK)
	strangerToken, _ = exchange(t, ts, `{"username":"ns-stranger-admin-r3","password":"s"}`, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", ownerToken,
		fmt.Sprintf(`{"namespace":%q,"display_name":"Owned","scope":{"project":"owned-r3"}}`, namespace)); resp.StatusCode != http.StatusOK {
		t.Fatalf("the owning tenant creates its namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	return ownerToken, strangerToken
}

// Finding 12: re-creating an EXISTING namespace never takes it over. A
// bearer in another tenant naming it is refused, and the namespace's
// scope and owner are exactly what they were — before the fix,
// handleNamespaceCreate's SetScope(merge=false) plus stampOwnership's
// bare UPDATE handed the name, its tenant and its owner to whoever named
// it last, and the rightful tenant's own reads then failed the scope wall
// on data it had written.
func TestNamespaceCreateNeverTakesOverAnotherTenantsNamespace(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	ownerToken, strangerToken := twoTenantNamespace(t, ts, "takeover-target-r3")

	beforeTenant, beforeOwner, _, _ := ids.NamespaceOwner(context.Background(), "takeover-target-r3")

	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", strangerToken,
		`{"namespace":"takeover-target-r3","display_name":"Mine now","scope":{"project":"stolen-r3"}}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a stranger re-created another tenant's namespace: %d, want 403 %s", resp.StatusCode, bodyOf(t, resp))
	}

	afterTenant, afterOwner, _, _ := ids.NamespaceOwner(context.Background(), "takeover-target-r3")
	if afterTenant != beforeTenant || !samePointerString(beforeOwner, afterOwner) {
		t.Fatalf("ownership moved on a refused create: tenant %q→%q", beforeTenant, afterTenant)
	}

	resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/takeover-target-r3", ownerToken, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the owner can still read its own namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var record struct {
		Scope map[string]any `json:"scope"`
	}
	decode(t, resp, &record)
	if record.Scope["project"] != "owned-r3" {
		t.Fatalf("scope was overwritten by the refused create: %v", record.Scope)
	}

	// The display name lives on the identity store's side of the pin row,
	// which the fake keeps in its own map rather than on NamespaceMeta.
	if ids.names["takeover-target-r3"] != "Owned" {
		t.Fatalf("display name was overwritten by the refused create: %q", ids.names["takeover-target-r3"])
	}
}

// Finding 12, the idempotent half: the owning tenant re-creating its own
// namespace is answered 200 with the record UNCHANGED — clients create
// idempotently, and a create is not a way to re-scope.
func TestNamespaceCreateByItsOwnerIsAnUnchangedNoOp(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	ownerToken, _ := twoTenantNamespace(t, ts, "idempotent-target-r3")
	beforeTenant, beforeOwner, _, _ := ids.NamespaceOwner(context.Background(), "idempotent-target-r3")

	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", ownerToken,
		`{"namespace":"idempotent-target-r3","display_name":"Renamed","scope":{"project":"rescoped-r3"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the owner re-creates its own namespace: %d, want 200 %s", resp.StatusCode, bodyOf(t, resp))
	}

	var answer struct {
		Existing bool           `json:"existing"`
		Scope    map[string]any `json:"scope"`
	}
	decode(t, resp, &answer)
	if !answer.Existing {
		t.Fatalf("the answer did not say the namespace already existed: %+v", answer)
	}

	if answer.Scope["project"] != "owned-r3" {
		t.Fatalf("re-creating rewrote the scope: %v", answer.Scope)
	}

	if ids.names["idempotent-target-r3"] != "Owned" {
		t.Fatalf("re-creating rewrote the display name: %q", ids.names["idempotent-target-r3"])
	}

	afterTenant, afterOwner, _, _ := ids.NamespaceOwner(context.Background(), "idempotent-target-r3")
	if afterTenant != beforeTenant || !samePointerString(beforeOwner, afterOwner) {
		t.Fatalf("ownership moved on an idempotent create: tenant %q→%q", beforeTenant, afterTenant)
	}
}

// Finding 12, the operator half: the operator re-creating an owned
// namespace is idempotent too, and never restamps it onto ?tenant= —
// re-homing a namespace is the meta route's job, not creation's.
func TestOperatorCreateNeverRestampsAnOwnedNamespace(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	twoTenantNamespace(t, ts, "operator-restamp-r3")
	beforeTenant, beforeOwner, _, _ := ids.NamespaceOwner(context.Background(), "operator-restamp-r3")

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=ns-stranger-r3",
		`{"namespace":"operator-restamp-r3","scope":{"project":"operator-r3"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the operator re-creates an owned namespace: %d, want 200 %s", resp.StatusCode, bodyOf(t, resp))
	}

	afterTenant, afterOwner, _, _ := ids.NamespaceOwner(context.Background(), "operator-restamp-r3")
	if afterTenant != beforeTenant || !samePointerString(beforeOwner, afterOwner) {
		t.Fatalf("the operator's create restamped the namespace: tenant %q→%q", beforeTenant, afterTenant)
	}
}

// samePointerString compares two optional membership ids by value.
func samePointerString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}

	return *a == *b
}
