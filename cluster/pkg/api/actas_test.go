// actas_test.go — the HTTP-level oracles for RFC-0019 amendment §17
// (D-A12): the act_as grant lives on the seat (§1/§2, PATCH
// /api/v1/tenant/members/{name}), the /auth/token exchange it gates
// (§3), and the ticket that carries the acting application's name
// through to the data plane (§4). Every test here drives the REAL mux
// (httptest.NewServer over api.Server.Handler()) — a handler called
// directly has an empty r.Pattern and proves nothing about the route
// table (clusterScopeFor fails CLOSED on that).
package api_test

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/assertion"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// ── §2: the grant route (operator-only, _cluster-only, application-only) ──

// TestSetMemberActAsGrantRoundTrip: the operator flips the grant on and
// off, the store row agrees immediately, and the applications listing
// (GET /api/v1/tenant/members?tenant=_cluster) carries act_as per row —
// the field the console toggle binds to.
func TestSetMemberActAsGrantRoundTrip(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	_, appMembershipID := seatApplication(t, ts, "actas-grant-app", []string{"member.create"})

	resp := opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/actas-grant-app?tenant=_cluster", `{"act_as":true}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("operator grants act_as: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Username string `json:"username"`
		ActAs    bool   `json:"act_as"`
	}
	decode(t, resp, &out)
	if out.Username != "actas-grant-app" || !out.ActAs {
		t.Fatalf("grant response: %+v", out)
	}

	if m := ids.memberships[appMembershipID]; !m.ActAs {
		t.Fatalf("store row not updated: %+v", m)
	}

	listed := opCall(t, ts, http.MethodGet, "/api/v1/tenant/members?tenant=_cluster", "")
	var members struct {
		Members []struct {
			Username string `json:"username"`
			ActAs    bool   `json:"act_as"`
		} `json:"members"`
	}
	decode(t, listed, &members)
	found := false
	for _, mm := range members.Members {
		if mm.Username != "actas-grant-app" {
			continue
		}
		found = true
		if !mm.ActAs {
			t.Fatalf("the members listing did not carry act_as=true: %+v", mm)
		}
	}
	if !found {
		t.Fatal("application missing from its own tenant's members listing")
	}

	resp = opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/actas-grant-app?tenant=_cluster", `{"act_as":false}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("operator revokes act_as: %d", resp.StatusCode)
	}

	if m := ids.memberships[appMembershipID]; m.ActAs {
		t.Fatal("revoke did not clear the store row")
	}
}

// TestSetMemberActAsOperatorOnly: a tenant admin — self-service power
// over its own tenant's is_admin flag — is refused the act_as grant on
// anyone. "An application granting itself delegation is the whole thing
// the design forbids."
func TestSetMemberActAsOperatorOnly(t *testing.T) {
	ts, _, _ := identityHarness(t)
	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"actas-tadmin-t","display_name":"T","admin":{"username":"actas-tadmin","password":"pw"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create tenant: %d", resp.StatusCode)
	}

	admin, _ := exchange(t, ts, `{"username":"actas-tadmin","password":"pw"}`, http.StatusOK)
	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"actas-tadmin-bob","password":"x"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin seats bob: %d", resp.StatusCode)
	}

	resp = call(t, ts, http.MethodPatch, "/api/v1/tenant/members/actas-tadmin-bob", admin, `{"act_as":true}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("tenant admin granting act_as: %d, want 403", resp.StatusCode)
	}
}

// TestSetMemberActAsApplicationCannotCallRoute: clusterSeatRoutes carries
// no PATCH row for /api/v1/tenant/members/{name} at all, so an
// application's own bearer is refused before setMemberAdmin (and its
// act_as branch) is ever reached — the door fails CLOSED.
func TestSetMemberActAsApplicationCannotCallRoute(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "actas-noroute-app", []string{"member.create", "tenant.create"})
	_, tok, _ := exchangeApplication(t, ts, "actas-noroute-app", priv, http.StatusOK)

	resp := call(t, ts, http.MethodPatch, "/api/v1/tenant/members/actas-noroute-app?tenant=_cluster", tok, `{"act_as":true}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("application calling the grant route: %d, want 403", resp.StatusCode)
	}
}

// TestSetMemberActAsClusterTenantOnly: ?tenant= must resolve to _cluster.
func TestSetMemberActAsClusterTenantOnly(t *testing.T) {
	ts, _, _ := identityHarness(t)
	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"actas-ct-t","display_name":"T","admin":{"username":"actas-ct-admin","password":"pw"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create tenant: %d", resp.StatusCode)
	}

	resp = opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/actas-ct-admin?tenant=actas-ct-t", `{"act_as":true}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("act_as on a non-cluster tenant: %d, want 400", resp.StatusCode)
	}
}

// TestSetMemberActAsApplicationKindOnly: the named seat's kind must be
// application — a cluster SERVICE seat (RFC-0015 §3) is refused.
func TestSetMemberActAsApplicationKindOnly(t *testing.T) {
	ts, _, _ := identityHarness(t)
	seatClusterService(t, ts, "actas-svc", []string{"manage"})

	resp := opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/actas-svc?tenant=_cluster", `{"act_as":true}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("act_as on a non-application cluster seat: %d, want 400", resp.StatusCode)
	}
}

// TestSetMemberActAsBothFieldsRefused: one decision per call.
func TestSetMemberActAsBothFieldsRefused(t *testing.T) {
	ts, _, _ := identityHarness(t)
	seatApplication(t, ts, "actas-both-app", []string{"member.create"})

	resp := opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/actas-both-app?tenant=_cluster", `{"act_as":true,"is_admin":false}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("naming both is_admin and act_as: %d, want 400", resp.StatusCode)
	}
}

// ── §3: the exchange ────────────────────────────────────────────────────

// actAsFixture seats an application, grants it act_as, has it create its
// own tenant (whose first admin is named <name>-admin), and seats a
// non-admin target (<name>-target) in that tenant. Returns the
// application's private key, the tenant slug, and the target username —
// everything a test needs to sign a fresh assertion and attempt an
// exchange.
func actAsFixture(t *testing.T, ts *httptest.Server, name string, extraCaps ...string) (priv ed25519.PrivateKey, tenant, target string) {
	t.Helper()
	priv, _ = seatApplication(t, ts, name, append([]string{"tenant.create", "member.create"}, extraCaps...))

	if resp := opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/"+name+"?tenant=_cluster", `{"act_as":true}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant act_as to %s: %d %s", name, resp.StatusCode, bodyOf(t, resp))
	}

	_, tok, _ := exchangeApplication(t, ts, name, priv, http.StatusOK)
	tenant = name + "-t"
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		fmt.Sprintf(`{"slug":%q,"display_name":"T","admin":{"username":%q,"password":""}}`, tenant, name+"-admin")); resp.StatusCode != http.StatusOK {
		t.Fatalf("%s creates its own tenant: %d %s", name, resp.StatusCode, bodyOf(t, resp))
	}

	target = name + "-target"
	if resp := call(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/tenant/members?tenant=%s", tenant), tok,
		fmt.Sprintf(`{"username":%q,"kind":"person","password":""}`, target)); resp.StatusCode != http.StatusOK {
		t.Fatalf("%s seats its target: %d %s", name, resp.StatusCode, bodyOf(t, resp))
	}

	return priv, tenant, target
}

// TestExchangeActAsRefusedWithoutGrant: the default really is off, and
// the grant (check 3) is judged before the target tenant or identity
// (checks 4-6) are ever looked at — the target and tenant here are junk
// on purpose.
func TestExchangeActAsRefusedWithoutGrant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "actas-nogrant-app", []string{"tenant.create", "member.create"})

	signed := assertion.Sign(priv, "actas-nogrant-app", time.Now())
	resp := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":"whatever-does-not-exist","act_as":"whoever-does-not-exist"}`, signed))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("act_as without the grant: %d, want 403", resp.StatusCode)
	}

	if body := bodyOf(t, resp); !strings.Contains(body, "act.as") {
		t.Fatalf("refusal did not name the grant: %s", body)
	}
}

// TestExchangeActAsRefusesNonAssertionCredential: an api key and a
// password are both refused (400) — the check fires on the credential
// KIND, before any application-specific lookup, so any valid credential
// of either kind (not necessarily an application's) proves it.
func TestExchangeActAsRefusesNonAssertionCredential(t *testing.T) {
	ts, _, _ := identityHarness(t)
	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"actas-cred-t","display_name":"T","admin":{"username":"actas-cred-admin","password":"pw"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create tenant: %d", resp.StatusCode)
	}

	admin, _ := exchange(t, ts, `{"username":"actas-cred-admin","password":"pw"}`, http.StatusOK)
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", admin, `{"username":"actas-cred-admin","kind":"api_key","label":"k"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("issue api key: %d", resp.StatusCode)
	}

	var issued struct {
		Key string `json:"key"`
	}
	decode(t, resp, &issued)

	resp = call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"api_key":%q,"tenant":"actas-cred-t","act_as":"whoever"}`, issued.Key))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("act_as with an api key: %d, want 400", resp.StatusCode)
	}

	resp = call(t, ts, http.MethodPost, "/auth/token", "",
		`{"username":"actas-cred-admin","password":"pw","tenant":"actas-cred-t","act_as":"whoever"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("act_as with a password: %d, want 400", resp.StatusCode)
	}
}

// TestExchangeActAsRefusesIdentityItDidNotCreate: D-A6 rule 1 — the
// operator seats an identity directly into the application's own tenant;
// its created_by is nil, never this application's membership id.
func TestExchangeActAsRefusesIdentityItDidNotCreate(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, tenant, _ := actAsFixture(t, ts, "actas-foreign-app")

	resp := opCall(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/tenant/members?tenant=%s", tenant),
		`{"username":"actas-foreign-target","kind":"agent"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("operator seats a foreign target: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	signed := assertion.Sign(priv, "actas-foreign-app", time.Now())
	resp = call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":"actas-foreign-target"}`, signed, tenant))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("act_as on an identity this application did not create: %d, want 403", resp.StatusCode)
	}
}

// TestExchangeActAsRefusesUnknownUsernameLikeForeign: an unknown username
// must refuse with the SAME status and wording as a real identity this
// application did not create — telling them apart would tell a caller
// with no rights to either which usernames exist.
func TestExchangeActAsRefusesUnknownUsernameLikeForeign(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, tenant, _ := actAsFixture(t, ts, "actas-unknown-app")

	signed := assertion.Sign(priv, "actas-unknown-app", time.Now())
	resp := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":"no-such-identity-anywhere"}`, signed, tenant))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("act_as on an unknown username: %d, want 403 (identical to the foreign-identity refusal)", resp.StatusCode)
	}

	unknownBody := bodyOf(t, resp)

	resp2 := opCall(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/tenant/members?tenant=%s", tenant),
		`{"username":"actas-unknown-foreign","kind":"agent"}`)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("operator seats a foreign target: %d", resp2.StatusCode)
	}

	signed2 := assertion.Sign(priv, "actas-unknown-app", time.Now())
	resp2 = call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":"actas-unknown-foreign"}`, signed2, tenant))
	foreignBody := bodyOf(t, resp2)

	if resp2.StatusCode != http.StatusForbidden || unknownBody != foreignBody {
		t.Fatalf("unknown-username refusal (%d %s) must read exactly like the foreign-identity one (%d %s)",
			resp.StatusCode, unknownBody, resp2.StatusCode, foreignBody)
	}
}

// TestExchangeActAsRefusesIdentitySeatedOutsideItsTenants: D-A6 rule 2 —
// a second, operator-created tenant seats the SAME identity: a live seat
// outside every tenant this application created.
func TestExchangeActAsRefusesIdentitySeatedOutsideItsTenants(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "actas-shared-app")

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"actas-shared-other","display_name":"O","admin":{"username":"actas-shared-other-admin","password":"pw"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create other tenant: %d", resp.StatusCode)
	}

	resp = opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=actas-shared-other",
		fmt.Sprintf(`{"username":%q,"kind":"person","password":""}`, target))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seat target elsewhere: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	signed := assertion.Sign(priv, "actas-shared-app", time.Now())
	resp = call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("act_as on an identity seated outside this application's tenants: %d, want 403", resp.StatusCode)
	}
}

// TestExchangeActAsRefusesTenantItDidNotCreate: D-A3 via
// confinedTenantSlug, reused from the token path.
func TestExchangeActAsRefusesTenantItDidNotCreate(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _, _ := actAsFixture(t, ts, "actas-ftenant-app")

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"actas-ftenant-other","display_name":"O","admin":{"username":"actas-ftenant-admin","password":"pw"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create other tenant: %d", resp.StatusCode)
	}

	signed := assertion.Sign(priv, "actas-ftenant-app", time.Now())
	resp = call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":"actas-ftenant-other","act_as":"actas-ftenant-admin"}`, signed))
	signedUnknown := assertion.Sign(priv, "actas-ftenant-app", time.Now())
	unknown := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":"no-such-tenant","act_as":"actas-ftenant-admin"}`, signedUnknown))
	if resp.StatusCode != http.StatusNotFound || unknown.StatusCode != http.StatusNotFound || bodyOf(t, resp) != bodyOf(t, unknown) {
		t.Fatalf("act_as into a tenant this application did not create = %d %s, unknown tenant = %d %s",
			resp.StatusCode, bodyOf(t, resp), unknown.StatusCode, bodyOf(t, unknown))
	}
}

// TestExchangeActAsRefusesClusterTenant: _cluster is refused as a target
// tenant outright.
func TestExchangeActAsRefusesClusterTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _, _ := actAsFixture(t, ts, "actas-ctenant-app")

	signed := assertion.Sign(priv, "actas-ctenant-app", time.Now())
	resp := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":"_cluster","act_as":"actas-ctenant-app"}`, signed))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("act_as into _cluster: %d, want 403", resp.StatusCode)
	}
}

// TestExchangeActAsRefusesRetiredSeat: the target must hold a LIVE
// membership in the tenant — a retired seat is refused. Ordinary members
// have no HTTP route that retires rather than removes outright (that
// two-step exists only for applications, F6), so the test reaches into
// the fake store directly, exactly as TestApplicationRemovesItsOwnAgent
// (applicationroutes_test.go) does to find a membership id.
func TestExchangeActAsRefusesRetiredSeat(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "actas-retired-app")

	tenantRow := ids.tenants[tenant]
	var membershipID string
	for id, m := range ids.memberships {
		if m.TenantID == tenantRow.ID && m.Username == target {
			membershipID = id
		}
	}

	if membershipID == "" {
		t.Fatal("could not find the target's own membership")
	}

	m := ids.memberships[membershipID]
	now := time.Now()
	m.RetiredAt = &now
	ids.memberships[membershipID] = m

	signed := assertion.Sign(priv, "actas-retired-app", time.Now())
	resp := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("act_as on a retired seat: %d, want 404", resp.StatusCode)
	}
}

// TestExchangeActAsMintsTargetClaims: sub/kind/tenant are the TARGET's
// own, act names the application, act_membership is its own _cluster
// seat, and is_admin is false by default.
func TestExchangeActAsMintsTargetClaims(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "actas-claims-app")

	signed := assertion.Sign(priv, "actas-claims-app", time.Now())
	_, out := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target), http.StatusOK)
	claims, _ := out["claims"].(map[string]any)

	if claims["sub"] != target {
		t.Fatalf("sub = %v, want %s", claims["sub"], target)
	}

	if claims["kind"] != "person" {
		t.Fatalf("kind = %v, want person (the target's own)", claims["kind"])
	}

	if claims["tenant"] != tenant {
		t.Fatalf("tenant = %v, want %s", claims["tenant"], tenant)
	}

	if claims["act"] != "actas-claims-app" {
		t.Fatalf("act = %v, want the acting application's own username", claims["act"])
	}

	actMembership, _ := claims["act_membership"].(string)
	if actMembership == "" {
		t.Fatalf("act_membership missing: %v", claims)
	}

	if claims["is_admin"] != false {
		t.Fatalf("is_admin = %v, want false by default", claims["is_admin"])
	}

	if out["tenant"] != tenant {
		t.Fatalf("envelope tenant = %v, want %s", out["tenant"], tenant)
	}
}

// TestExchangeActAsNarrowsCaps: an optional caps ask narrows the target's
// own caps, never widens past what a valid ask can name.
func TestExchangeActAsNarrowsCaps(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "actas-caps-app")

	signed := assertion.Sign(priv, "actas-caps-app", time.Now())
	_, out := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q,"caps":["read"]}`, signed, tenant, target), http.StatusOK)
	claims, _ := out["claims"].(map[string]any)
	capsAny, _ := claims["caps"].([]any)
	if len(capsAny) != 1 || capsAny[0] != "read" {
		t.Fatalf("caps not narrowed to [read]: %v", claims["caps"])
	}

	signed2 := assertion.Sign(priv, "actas-caps-app", time.Now())
	resp := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q,"caps":["not-a-real-cap"]}`, signed2, tenant, target))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("an invalid caps ask: %d, want 400", resp.StatusCode)
	}
}

// TestExchangeActAsAdminOnlyWhenTargetIsAdmin: asking admin:true on a
// seat that does not hold it is REFUSED rather than quietly narrowed —
// the caller here is a program, and one that believes it holds admin and
// does not will find out halfway through whatever it came to do. On the
// tenant's actual admin seat the ask is honoured, and unasked even that
// seat's token carries is_admin=false.
func TestExchangeActAsAdminOnlyWhenTargetIsAdmin(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "actas-adm-app")
	admin := "actas-adm-app-admin"

	signed := assertion.Sign(priv, "actas-adm-app", time.Now())
	resp := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q,"admin":true}`, signed, tenant, target))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("admin:true on a non-admin target = %d, want 403", resp.StatusCode)
	}

	signed2 := assertion.Sign(priv, "actas-adm-app", time.Now())
	_, out2 := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q,"admin":true}`, signed2, tenant, admin), http.StatusOK)
	claims2, _ := out2["claims"].(map[string]any)
	if claims2["is_admin"] != true {
		t.Fatalf("admin:true on the tenant's admin seat: is_admin = %v, want true", claims2["is_admin"])
	}

	signed3 := assertion.Sign(priv, "actas-adm-app", time.Now())
	_, out3 := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed3, tenant, admin), http.StatusOK)
	claims3, _ := out3["claims"].(map[string]any)
	if claims3["is_admin"] != false {
		t.Fatalf("admin unasked on an admin target: is_admin = %v, want false", claims3["is_admin"])
	}
}

// TestExchangeActAsNoChaining: a token minted by act_as is a JWT, never
// an assertion (assertion.Sign's two-part base64.base64 shape), so
// presenting it as one fails to even parse and is refused before
// act_as-specific logic runs at all — it can never mint a second one.
func TestExchangeActAsNoChaining(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "actas-chain-app")

	signed := assertion.Sign(priv, "actas-chain-app", time.Now())
	actingToken, _ := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target), http.StatusOK)

	resp := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, actingToken, tenant, target))
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("a token minted by act_as minted ANOTHER act_as token: %s", bodyOf(t, resp))
	}
}

// ── §4: tickets carry both names ────────────────────────────────────────

// TestTicketFromActAsTokenCarriesActClaims: a ticket minted with the
// acting token carries act/act_membership, verifiable offline exactly as
// a member would (ticket.Verify with the published signing key) — the
// property the whole delegation story rests on.
func TestTicketFromActAsTokenCarriesActClaims(t *testing.T) {
	ts, _, signer := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "actas-ticket-app")

	ns := "actas-ticket-ns"
	if resp := opCall(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/cluster/namespaces?tenant=%s", tenant),
		fmt.Sprintf(`{"namespace":%q}`, ns)); resp.StatusCode != http.StatusOK {
		t.Fatalf("pin namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	signed := assertion.Sign(priv, "actas-ticket-app", time.Now())
	actingToken, out := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target), http.StatusOK)
	claims, _ := out["claims"].(map[string]any)
	actMembership, _ := claims["act_membership"].(string)
	if actMembership == "" {
		t.Fatal("exchange did not carry act_membership")
	}

	resp := call(t, ts, http.MethodGet, fmt.Sprintf("/auth/ticket?ns=%s&verbs=read,write", ns), actingToken, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint ticket: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var minted struct {
		Ticket string `json:"ticket"`
	}
	decode(t, resp, &minted)

	pub, err := signer.PublicKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	payload, err := ticket.Verify(pub, minted.Ticket, time.Now(), 30*time.Second)
	if err != nil {
		t.Fatalf("verify ticket: %v", err)
	}

	if payload.Sub != target {
		t.Fatalf("ticket sub = %q, want %q", payload.Sub, target)
	}

	if payload.Act != "actas-ticket-app" {
		t.Fatalf("ticket act = %q, want the acting application's username", payload.Act)
	}

	if payload.ActMembership != actMembership {
		t.Fatalf("ticket act_membership = %q, want %q", payload.ActMembership, actMembership)
	}
}

// TestExchangeActAsTenantCheckFiresBeforeTheTarget names the application's
// own target in a tenant this application did not create. That answer is
// the same 404 as a tenant that does not exist. Dropping the created-by
// check lets the membership lookup answer "not seated in that tenant",
// and this comparison fails.
func TestExchangeActAsTenantCheckFiresBeforeTheTarget(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _, target := actAsFixture(t, ts, "actas-order-app")

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"actas-order-operator-t","display_name":"O","admin":{"username":"actas-order-operator-admin","password":"o"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	signed := assertion.Sign(priv, "actas-order-app", time.Now())
	resp := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":"actas-order-operator-t","act_as":%q}`, signed, target))
	signedUnknown := assertion.Sign(priv, "actas-order-app", time.Now())
	unknown := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":"no-such-tenant","act_as":%q}`, signedUnknown, target))
	if resp.StatusCode != http.StatusNotFound || unknown.StatusCode != http.StatusNotFound || bodyOf(t, resp) != bodyOf(t, unknown) {
		t.Fatalf("a tenant this application did not create = %d %s, unknown tenant = %d %s", resp.StatusCode, bodyOf(t, resp), unknown.StatusCode, bodyOf(t, unknown))
	}
}

// TestExchangeActAsRefusesANonApplicationClusterSeat: the review's
// finding 5 — step 2's kind clause had no test, because every route that
// writes act_as refuses a non-application seat, so the only way to reach
// it is a row written directly. That is exactly the defence the clause
// is: a seat that somehow carries the flag without being an application
// still may not act as anyone. Driven through the fake, which is the only
// place such a row can be made.
func TestExchangeActAsRefusesANonApplicationClusterSeat(t *testing.T) {
	ts, ids, _ := identityHarness(t)

	// An RFC-0015 operator seat in _cluster: a service, not an application.
	// The flag is written straight onto its row, which no route allows —
	// that is the point: the clause defends against a row nothing should
	// have produced.
	priv := seatClusterService(t, ts, "actas-notanapp", []string{"manage"})
	for id, seat := range ids.memberships {
		if seat.Username == "actas-notanapp" {
			seat.ActAs = true
			ids.memberships[id] = seat
		}
	}

	signed := assertion.Sign(priv, "actas-notanapp", time.Now())
	resp := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":"whatever","act_as":"whoever"}`, signed))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a non-application _cluster seat carrying act_as = %d, want 403", resp.StatusCode)
	}

	if body := bodyOf(t, resp); !strings.Contains(body, "only an application") {
		t.Fatalf("refusal came from the wrong check: %s", body)
	}
}

// TestExchangeActAsSessionNamesBothSides: I-A12.5 at the handler, not
// only in the store — the session row a tenant admin reads must name the
// acting application, which is only true if the exchange actually passes
// the name down. A mutation passing nil there used to survive every test.
func TestExchangeActAsSessionNamesBothSides(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "actas-session-app")

	signed := assertion.Sign(priv, "actas-session-app", time.Now())
	exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target), http.StatusOK)

	resp := opCall(t, ts, http.MethodGet, "/api/v1/tenant/sessions?tenant="+tenant, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sessions: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Sessions []struct {
			Username    string `json:"username"`
			ActUsername string `json:"act,omitempty"`
		} `json:"sessions"`
	}
	decode(t, resp, &out)

	var found bool
	for _, session := range out.Sessions {
		if session.Username == target {
			found = true
			if session.ActUsername != "actas-session-app" {
				t.Fatalf("session for %s names act = %q, want the acting application", target, session.ActUsername)
			}
		}
	}

	if !found {
		t.Fatalf("no session row for the acted-as identity: %+v", out.Sessions)
	}
}

// TestExchangeActAsUnaskedAdminCarriesNoManage: an
// admin target's seat ceiling is AllCaps, so dropping is_admin alone left
// an unasked exchange holding `manage` beside a comment promising "no
// admin rights by default". Nothing reads manage without IsAdmin today,
// which is exactly why it had to be fixed now rather than after the first
// route that does.
func TestExchangeActAsUnaskedAdminCarriesNoManage(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, tenant, _ := actAsFixture(t, ts, "actas-mgr-app")
	admin := "actas-mgr-app-admin"

	signed := assertion.Sign(priv, "actas-mgr-app", time.Now())
	_, out := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, admin), http.StatusOK)
	claims, _ := out["claims"].(map[string]any)
	capsAny, _ := claims["caps"].([]any)
	for _, c := range capsAny {
		if c == "manage" {
			t.Fatalf("an unasked act_as on an admin seat carries manage: %v", claims["caps"])
		}
	}

	if claims["is_admin"] != false {
		t.Fatalf("is_admin = %v unasked, want false", claims["is_admin"])
	}

	// Asking for manage cannot get it either, since the ceiling itself no
	// longer holds it.
	signed2 := assertion.Sign(priv, "actas-mgr-app", time.Now())
	resp := call(t, ts, http.MethodPost, "/auth/token", "",
		fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q,"caps":["manage"]}`, signed2, tenant, admin))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("caps:[manage] unasked = %d %s, want 400", resp.StatusCode, bodyOf(t, resp))
	}

	// With admin:true the seat's own ceiling is back, manage included —
	// that is what asking for the admin power means.
	signed3 := assertion.Sign(priv, "actas-mgr-app", time.Now())
	_, out3 := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q,"admin":true}`, signed3, tenant, admin), http.StatusOK)
	claims3, _ := out3["claims"].(map[string]any)
	caps3, _ := claims3["caps"].([]any)
	var sawManage bool
	for _, c := range caps3 {
		if c == "manage" {
			sawManage = true
		}
	}

	if !sawManage || claims3["is_admin"] != true {
		t.Fatalf("admin:true on an admin seat = caps %v is_admin %v, want manage and true", claims3["caps"], claims3["is_admin"])
	}
}

// TestSetMemberPatchRefusesAnEmptyBody: while
// is_admin was a plain bool an empty PATCH body could only mean
// "is_admin: false", so a request that named nothing quietly removed an
// admin seat. Both fields are pointers now, so "absent" is answerable.
func TestSetMemberPatchRefusesAnEmptyBody(t *testing.T) {
	ts, _, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"patchnit-t","display_name":"P","admin":{"username":"patchnit-admin","password":"p"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/patchnit-admin?tenant=patchnit-t", `{}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("an empty PATCH body = %d %s, want 400", resp.StatusCode, bodyOf(t, resp))
	}

	// And the seat kept its admin flag rather than being quietly demoted.
	resp := opCall(t, ts, http.MethodGet, "/api/v1/tenant/members?tenant=patchnit-t", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("members: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Members []struct {
			Username string `json:"username"`
			IsAdmin  bool   `json:"is_admin"`
		} `json:"members"`
	}
	decode(t, resp, &out)
	for _, m := range out.Members {
		if m.Username == "patchnit-admin" && !m.IsAdmin {
			t.Fatal("an empty PATCH body demoted the tenant's admin")
		}
	}
}
