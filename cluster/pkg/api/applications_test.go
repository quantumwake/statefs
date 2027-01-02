package api_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/pkg/assertion"
)

// seatApplication seats an application in _cluster (operator path),
// registers ONE public key on it with the given scopes, and answers the
// private key plus the seat's membership id (for confinement checks).
func seatApplication(t *testing.T, ts *httptest.Server, name string, scopes []string) (ed25519.PrivateKey, string) {
	t.Helper()

	resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster",
		fmt.Sprintf(`{"username":%q,"kind":"application"}`, name))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seat application %s: %d", name, resp.StatusCode)
	}

	var seated struct {
		Member struct {
			ID string `json:"id"`
		} `json:"member"`
	}
	decode(t, resp, &seated)

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	resp = opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=_cluster",
		fmt.Sprintf(`{"username":%q,"kind":"public_key","public_key":%q,"caps":[%s]}`,
			name, base64.StdEncoding.EncodeToString(pub), quoteAll(scopes)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register application key for %s: %d %s", name, resp.StatusCode, bodyOf(t, resp))
	}

	return priv, seated.Member.ID
}

// seatClusterService seats a SERVICE identity in _cluster (the RFC-0015
// §3 operator seat an operator provisions for automation, not an
// application) and registers one public key on it carrying the
// tenant-plane words asked for — the only way a cluster seat comes to
// hold manage, since an application's keys carry scopes only.
func seatClusterService(t *testing.T, ts *httptest.Server, name string, caps []string) ed25519.PrivateKey {
	t.Helper()

	resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster",
		fmt.Sprintf(`{"username":%q,"kind":"service"}`, name))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seat cluster service %s: %d", name, resp.StatusCode)
	}

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	resp = opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=_cluster",
		fmt.Sprintf(`{"username":%q,"kind":"public_key","public_key":%q,"caps":[%s]}`,
			name, base64.StdEncoding.EncodeToString(pub), quoteAll(caps)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register cluster service key for %s: %d %s", name, resp.StatusCode, bodyOf(t, resp))
	}

	return priv
}

// exchangeApplication signs a fresh assertion for name and exchanges it
// with tenant: "_cluster", answering the raw assertion (for replay
// tests), the acting token, and the JWT claims (the "claims" sub-object
// of the exchange response, not the response envelope itself).
func exchangeApplication(t *testing.T, ts *httptest.Server, name string, priv ed25519.PrivateKey, want int) (string, string, map[string]any) {
	t.Helper()
	signed := assertion.Sign(priv, name, time.Now())
	tok, out := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":"_cluster"}`, signed), want)
	claims, _ := out["claims"].(map[string]any)
	return signed, tok, claims
}

func bodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	var v map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&v)
	b, _ := json.Marshal(v)
	return string(b)
}

// TestApplicationKindIsKeysOnlyAndNeverAdmin: the kind exists, is
// keys-only, never admin, and never seated outside _cluster.
func TestApplicationKindIsKeysOnlyAndNeverAdmin(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster",
		`{"username":"admin-app","kind":"application","is_admin":true}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("application with is_admin: %d, want 400", resp.StatusCode)
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster",
		`{"username":"pw-app","kind":"application","password":"x"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("application with a password: %d, want 400", resp.StatusCode)
	}

	// A tenant admin cannot seat an application in ITS tenant: the actor's
	// tenant is fixed to its own seat regardless of ?tenant=.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"stray-app","kind":"application"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("application seated outside _cluster: %d, want 400", resp.StatusCode)
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster",
		`{"username":"good-app","kind":"application"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("proper application seat: %d, want 200", resp.StatusCode)
	}
}

// TestClusterSeatOnlyByOperator: neither a tenant admin's acting token
// nor an invitation can ever produce a _cluster seat.
func TestClusterSeatOnlyByOperator(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"sneaky","kind":"application"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("tenant admin seated an application: %d, want 400", resp.StatusCode)
	}

	// Invitations mint service/agent only — never application, so they can
	// never manufacture a _cluster seat either.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", alice, `{"kind":"application","caps":["read"]}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invitation minted kind=application: %d, want 400", resp.StatusCode)
	}
}

// TestScopesMintOnlyOnClusterSeat: the four scope names are accepted at
// mint only when the target seat is _cluster.
func TestScopesMintOnlyOnClusterSeat(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"bob","password":"b"}`)

	// A scope minted on an ordinary tenant seat is refused.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", alice,
		`{"username":"bob","kind":"api_key","label":"x","caps":["tenant.create"]}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("scope minted on a tenant seat: %d, want 400", resp.StatusCode)
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=acme",
		`{"username":"bob","caps":["enroll.mint"]}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("scope minted via enroll-token on a tenant seat: %d, want 400", resp.StatusCode)
	}

	// The same names on _cluster are fine.
	opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster", `{"username":"scoped-app","kind":"application"}`)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=_cluster",
		`{"username":"scoped-app","caps":["tenant.create","tenant.read","member.create","enroll.mint"]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("scopes minted on _cluster: %d, want 200", resp.StatusCode)
	}
}

// TestApplicationExchangeYieldsOperatorToken: an enrolled application key
// exchanges (tenant: _cluster) for a token whose claims are exactly the
// RFC-0019 §6.2 shape.
func TestApplicationExchangeYieldsOperatorToken(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "opapp", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})

	_, _, claims := exchangeApplication(t, ts, "opapp", priv, http.StatusOK)
	if claims["tenant"] != "_cluster" || claims["kind"] != "application" || claims["is_admin"] != false {
		t.Fatalf("claims = %v", claims)
	}

	caps, _ := claims["caps"].([]any)
	if len(caps) != 4 {
		t.Fatalf("caps = %v, want the four scopes", caps)
	}
}

// TestTenantAssertionRefusedAtCluster and its reverse: a tenant seat's
// assertion cannot land on _cluster, and an application's cannot land on
// a tenant — because neither membership exists, pickMembership finds
// nothing, and the exchange asks the caller to choose instead of ever
// minting the wrong plane's token.
func TestTenantAssertionRefusedAtCluster(t *testing.T) {
	ts, ids, signer := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)

	pub, priv, _ := ed25519.GenerateKey(nil)
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", alice,
		fmt.Sprintf(`{"username":"alice","kind":"public_key","public_key":%q}`, base64.StdEncoding.EncodeToString(pub)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register alice's key: %d", resp.StatusCode)
	}

	_ = ids
	_ = signer
	signed := assertion.Sign(priv, "alice", time.Now())
	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"assertion":%q,"tenant":"_cluster"}`, signed)); resp.StatusCode == http.StatusOK {
		t.Fatalf("a tenant identity's assertion yielded an operator token")
	}

	// Reverse: an application's assertion never lands on a tenant.
	appPriv, _ := seatApplication(t, ts, "wrongplane", []string{"tenant.read"})
	appSigned := assertion.Sign(appPriv, "wrongplane", time.Now())
	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"assertion":%q,"tenant":"acme"}`, appSigned)); resp.StatusCode == http.StatusOK {
		t.Fatalf("an application's assertion yielded a tenant token")
	}
}

// TestAssertionNonceReplayRefused: a captured, still-fresh assertion
// replays exactly once — for an application AND for an ordinary tenant
// identity (D-A4 applies to every subject).
func TestAssertionNonceReplayRefused(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "replayapp", []string{"tenant.read"})

	signed, _, _ := exchangeApplication(t, ts, "replayapp", priv, http.StatusOK)
	// Presenting the identical assertion again must be refused, even
	// though it has not aged out of the skew window.
	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"assertion":%q,"tenant":"_cluster"}`, signed)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed application assertion: %d, want 401", resp.StatusCode)
	}

	// The same rule for a tenant identity.
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"replay","display_name":"r","admin":{"username":"carol","password":"c"}}`)
	carol, _ := exchange(t, ts, `{"username":"carol","password":"c"}`, http.StatusOK)
	pub, cpriv, _ := ed25519.GenerateKey(nil)
	call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", carol,
		fmt.Sprintf(`{"username":"carol","kind":"public_key","public_key":%q}`, base64.StdEncoding.EncodeToString(pub)))
	csigned := assertion.Sign(cpriv, "carol", time.Now())
	exchange(t, ts, fmt.Sprintf(`{"assertion":%q}`, csigned), http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"assertion":%q}`, csigned)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed tenant assertion: %d, want 401", resp.StatusCode)
	}
}

// TestApplicationRefusedOnNodeEviction: an application's scopes never
// reach the infrastructure half of the cluster plane (I-1).
func TestApplicationRefusedOnNodeEviction(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "evictor", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "evictor", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodDelete, "/api/v1/cluster/nodes/g", tok, ""); resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("application evicted a node: %d, want 401/403", resp.StatusCode)
	}
}

// TestRevokedKeyRefused: once an application's seat is retired, its key
// can never exchange again.
func TestRevokedKeyRefused(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "revokeme", []string{"tenant.read"})
	exchangeApplication(t, ts, "revokeme", priv, http.StatusOK)

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/revokeme?tenant=_cluster", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke application: %d", resp.StatusCode)
	}

	signed := assertion.Sign(priv, "revokeme", time.Now())
	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"assertion":%q,"tenant":"_cluster"}`, signed)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked application key still exchanges: %d, want 401", resp.StatusCode)
	}
}

// TestApplicationTokenCreatesTenantWithLink: an application's operator
// token creates a tenant that records its seat, and the listing shows
// which application made it.
func TestApplicationTokenCreatesTenantWithLink(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "signupapp", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "signupapp", priv, http.StatusOK)

	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"acme-by-app","display_name":"Acme","admin":{"username":"acme-admin","password":""}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("application created tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	listed := call(t, ts, http.MethodGet, "/api/v1/cluster/tenants", tok, "")
	var out struct {
		Tenants []struct {
			Slug        string `json:"slug"`
			Application string `json:"application"`
		} `json:"tenants"`
	}
	decode(t, listed, &out)
	if len(out.Tenants) != 1 || out.Tenants[0].Slug != "acme-by-app" || out.Tenants[0].Application != "signupapp" {
		t.Fatalf("listing = %+v", out.Tenants)
	}
}

// TestApplicationConfinedToOwnTenants: without manage, an application
// reaches only the tenants it created — never another's, never the
// operator's.
func TestApplicationConfinedToOwnTenants(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "confined", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "confined", priv, http.StatusOK)

	call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"mine","display_name":"Mine","admin":{"username":"mine-admin","password":""}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"operators","display_name":"Op","admin":{"username":"op-admin","password":"x"}}`)

	foreign := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=operators", tok, `{"username":"intruder","password":""}`)
	missing := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=no-such-tenant", tok, `{"username":"intruder","password":""}`)
	if foreign.StatusCode != http.StatusNotFound || missing.StatusCode != http.StatusNotFound || bodyOf(t, foreign) != bodyOf(t, missing) {
		t.Fatalf("a tenant this application did not create: %d %s, unknown tenant: %d %s", foreign.StatusCode, bodyOf(t, foreign), missing.StatusCode, bodyOf(t, missing))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=mine", tok, `{"username":"member1","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application seated a member in its own tenant: %d, want 200", resp.StatusCode)
	}

	listed := call(t, ts, http.MethodGet, "/api/v1/cluster/tenants", tok, "")
	var out struct {
		Tenants []struct {
			Slug string `json:"slug"`
		} `json:"tenants"`
	}
	decode(t, listed, &out)
	if len(out.Tenants) != 1 || out.Tenants[0].Slug != "mine" {
		t.Fatalf("confined listing = %+v, want exactly [mine]", out.Tenants)
	}
}

// TestManageScopeReachesAnyTenant: a cluster seat minted manage is
// unbounded on the tenant plane, exactly like the operator (an
// operator's own deliberate widening, not a hole an application walks
// into by default).
func TestManageScopeReachesAnyTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"foreign","display_name":"F","admin":{"username":"f-admin","password":"x"}}`)

	// manage lives on an operator's cluster seat (RFC-0015 §3), never on
	// an application's key (I-1): a service seated in _cluster models it.
	priv := seatClusterService(t, ts, "manager", []string{"manage"})
	_, tok, claims := exchangeApplication(t, ts, "manager", priv, http.StatusOK)
	if claims["is_admin"] != false {
		t.Fatalf("manage-holding cluster seat became admin: %v", claims)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=foreign", tok, `{"username":"reached","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("manage scope could not reach a foreign tenant: %d", resp.StatusCode)
	}
}

// TestApplicationCreatesPasswordlessPerson: D-A5 — a person a cluster
// seat creates needs no password, both as a tenant's first admin and as
// an ordinary member seated afterward.
func TestApplicationCreatesPasswordlessPerson(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "signup2", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "signup2", priv, http.StatusOK)

	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"passwordless","display_name":"P","admin":{"username":"p-admin","password":""}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("passwordless admin: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=passwordless", tok,
		`{"username":"p-member","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("passwordless member: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// The operator's own tenant creation still needs a password: D-A5
	// only lifts the rule for a cluster seat.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"op-tenant","display_name":"O","admin":{"username":"o-admin","password":""}}`); resp.StatusCode == http.StatusOK {
		t.Fatalf("operator created a passwordless admin: %d, want refused", resp.StatusCode)
	}
}

// TestRevokeApplicationKeepsTenantLink: revoking an application ends its
// key, but the tenants it made keep their provenance link (Q6).
func TestRevokeApplicationKeepsTenantLink(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "linked", []string{"tenant.create", "tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "linked", priv, http.StatusOK)

	call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"kept","display_name":"K","admin":{"username":"k-admin","password":""}}`)

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/linked?tenant=_cluster", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}

	listed := opCall(t, ts, http.MethodGet, "/api/v1/cluster/tenants", "")
	var out struct {
		Tenants []struct {
			Slug        string `json:"slug"`
			Application string `json:"application"`
		} `json:"tenants"`
	}
	decode(t, listed, &out)

	found := false
	for _, tt := range out.Tenants {
		if tt.Slug == "kept" {
			found = true
			if tt.Application != "linked" {
				t.Fatalf("tenant lost its application link: %+v", tt)
			}
		}
	}

	if !found {
		t.Fatalf("revoking the application removed its tenant: %+v", out.Tenants)
	}
}

// callWithClusterHeader sends a request carrying BOTH a bearer and a
// cluster-token header — the confusion an attacker builds by hand, which
// no client library ever sends.
func callWithClusterHeader(t *testing.T, ts *httptest.Server, method, path, bearer, clusterToken, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("X-Cluster-Token", clusterToken)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// TestClusterTokenHeaderNeverPromotesABearer: a request that presents a
// cluster-token header AND a bearer is resolved on the header — and an
// INVALID header is a refusal, never a fall-through to the bearer as the
// operator. Without this, a cluster seat holding manage (or write) became
// the unbounded operator, _cluster included, by attaching any junk
// header beside its own token (I-4).
func TestClusterTokenHeaderNeverPromotesABearer(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)

	priv := seatClusterService(t, ts, "escalator", []string{"manage"})
	_, tok, _ := exchangeApplication(t, ts, "escalator", priv, http.StatusOK)

	// The seat it must never reach: _cluster, where applications are made
	// and revoked.
	if resp := callWithClusterHeader(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster", tok, "junk",
		`{"username":"minted-by-app","kind":"application"}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("junk cluster header + manage bearer seated an application: %d, want 401", resp.StatusCode)
	}

	if resp := callWithClusterHeader(t, ts, http.MethodDelete, "/api/v1/tenant/members/escalator?tenant=_cluster", tok, "junk", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("junk cluster header + manage bearer revoked a seat: %d, want 401", resp.StatusCode)
	}

	// The same request with the REAL header is the operator, unchanged.
	if resp := callWithClusterHeader(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster", tok, "op-token",
		`{"username":"minted-by-operator","kind":"application"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("cluster token + bearer together: %d, want the operator path to answer 200", resp.StatusCode)
	}
}

// TestApplicationRouteCeilingIsClosed: a cluster seat reaches ONLY the
// tenant-plane routes RFC-0019 §6.3 and §15.4 (D-A8) name, even inside a
// tenant it created and even holding every scope. Anything else — admin
// flags, passwords, the identity graph, sessions, and the namespace
// routes §6.3 reserves for write or manage — is 403.
//
// RFC-0019 §15.11 (extended): the seven D-A8 rows — remove its own agent,
// list/register/revoke its keys, list/grant/revoke a namespace — now pass
// too, and are exercised in the order a real integration would use them:
// register a key and a grant onto the member it just seated, read both
// back, then revoke the grant and the key, and finally remove the agent
// itself (which must stay reachable last, since it takes the member away).
func TestApplicationRouteCeilingIsClosed(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "ceiling", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "ceiling", priv, http.StatusOK)

	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"ceil","display_name":"C","admin":{"username":"ceil-admin","password":""}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	allowed := []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/tenant/members?tenant=ceil", ""},
		{http.MethodPost, "/api/v1/tenant/members?tenant=ceil", `{"username":"ceil-member","password":""}`},
		{http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=ceil", `{"username":"ceil-member"}`},
		{http.MethodPost, "/api/v1/tenant/invitations?tenant=ceil", `{"kind":"agent","caps":["read"]}`},
		{http.MethodGet, "/api/v1/tenant/invitations?tenant=ceil", ""},
	}
	for _, c := range allowed {
		if resp := call(t, ts, c.method, c.path, tok, c.body); resp.StatusCode != http.StatusOK {
			t.Errorf("%s %s in its OWN tenant → %d, want 200 (%s)", c.method, c.path, resp.StatusCode, bodyOf(t, resp))
		}
	}

	// A namespace owned by "ceil" (unowned within it — the operator, not a
	// member, made it) so the grant rows below have something to name.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=ceil", `{"namespace":"ceil-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace in ceil: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	// D-A8's seven rows, in the order an integration actually uses them.
	regResp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=ceil", tok,
		fmt.Sprintf(`{"username":"ceil-member","kind":"public_key","public_key":%q,"label":"agent key"}`,
			base64.StdEncoding.EncodeToString(pub)))
	if regResp.StatusCode != http.StatusOK {
		t.Fatalf("register agent key: %d %s", regResp.StatusCode, bodyOf(t, regResp))
	}

	var registered struct {
		Authenticator struct {
			ID string `json:"id"`
		} `json:"authenticator"`
	}
	decode(t, regResp, &registered)

	moreOK := []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/tenant/authenticators?tenant=ceil&username=ceil-member", ""},
		{http.MethodPost, "/api/v1/tenant/grants?tenant=ceil", `{"username":"ceil-member","namespace":"ceil-ns","access":"read"}`},
		{http.MethodGet, "/api/v1/tenant/grants?tenant=ceil", ""},
		{http.MethodDelete, "/api/v1/tenant/grants?tenant=ceil&username=ceil-member&namespace=ceil-ns", ""},
		{http.MethodDelete, "/api/v1/tenant/authenticators/" + registered.Authenticator.ID + "?tenant=ceil&username=ceil-member", ""},
		{http.MethodDelete, "/api/v1/tenant/members/ceil-member?tenant=ceil", ""},
	}
	for _, c := range moreOK {
		if resp := call(t, ts, c.method, c.path, tok, c.body); resp.StatusCode != http.StatusOK {
			t.Errorf("%s %s in its OWN tenant → %d, want 200 (%s)", c.method, c.path, resp.StatusCode, bodyOf(t, resp))
		}
	}

	refused := []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/cluster/namespaces?q=x&tenant=ceil", ""},
		{http.MethodGet, "/api/v1/tenant/graph?tenant=ceil", ""},
		{http.MethodGet, "/api/v1/tenant/sessions?tenant=ceil", ""},
		{http.MethodPatch, "/api/v1/tenant/members/ceil-admin?tenant=ceil", `{"is_admin":true}`},
		{http.MethodPost, "/api/v1/tenant/members/ceil-admin/password?tenant=ceil", `{"password":"x"}`},
		{http.MethodDelete, "/api/v1/cluster/tenants/ceil", ""},
	}
	for _, c := range refused {
		if resp := call(t, ts, c.method, c.path, tok, c.body); resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s in its OWN tenant → %d, want 401/403", c.method, c.path, resp.StatusCode)
		}
	}
}

// TestApplicationNeverGrantedAdminSeat: is_admin is refused for an
// application at seating AND afterwards — the PATCH that would otherwise
// hand one the admin flag its next token carries (I-1).
func TestApplicationNeverGrantedAdminSeat(t *testing.T) {
	ts, _, _ := identityHarness(t)
	seatApplication(t, ts, "neveradmin", []string{"tenant.read"})

	if resp := opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/neveradmin?tenant=_cluster",
		`{"is_admin":true}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("operator made an application an admin: %d, want 400", resp.StatusCode)
	}

	// Clearing the flag stays legal — the rule is about holding it.
	if resp := opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/neveradmin?tenant=_cluster",
		`{"is_admin":false}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("is_admin:false on an application: %d, want 200", resp.StatusCode)
	}
}

// TestAssertionWithoutNonceRefused: a signed assertion that carries no
// nonce is refused at the exchange (RFC-0019 D-A4). It is well formed and
// correctly signed — the missing nonce alone is the refusal, because the
// replay guard is keyed on (sub, nonce) and an empty one would make a
// subject's second honest exchange indistinguishable from a replay.
func TestAssertionWithoutNonceRefused(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "nononce", []string{"tenant.read"})

	body, _ := json.Marshal(assertion.Assertion{Sub: "nononce", Aud: assertion.Audience, IAT: time.Now().Unix()})
	sig := ed25519.Sign(priv, body)
	raw := base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(sig)

	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"assertion":%q,"tenant":"_cluster"}`, raw)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("nonce-less assertion: %d, want 401", resp.StatusCode)
	}
}

// TestPersonSeatedInClusterTenant pins RFC-0015 §3 as the RFC-0019 review
// (F2) corrected it: an operator may seat a PERSON in _cluster, and that
// person's password exchange still yields a cluster-seat token, but a
// NON-ADMIN seat now answers caps [read] only ("read: see everything" —
// never write, own, or manage, which would reach the node plane via
// authorizeCluster or open a tenant-plane door via manage's own-implying
// rule) while an ADMIN seat keeps the password's full power. Neither ever
// reaches the tenant plane: no RFC-0019 scope, no matter is_admin.
func TestPersonSeatedInClusterTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster",
		`{"username":"opperson","kind":"person","password":"pw"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat a person operator: %d", resp.StatusCode)
	}

	tok, out := exchange(t, ts, `{"username":"opperson","password":"pw"}`, http.StatusOK)
	claims, _ := out["claims"].(map[string]any)
	if claims["tenant"] != "_cluster" || claims["is_admin"] != false {
		t.Fatalf("person operator claims = %v", claims)
	}

	caps, _ := claims["caps"].([]any)
	if len(caps) != 1 || caps[0] != "read" {
		t.Fatalf("non-admin _cluster password seat caps = %v, want exactly [read] (F2)", caps)
	}

	// The node plane: shut for a non-admin seat (F2) — read alone never
	// satisfies authorizeCluster's write-or-manage door.
	if resp := call(t, ts, http.MethodDelete, "/api/v1/cluster/nodes/g", tok, ""); resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin _cluster password seat reached the node plane: %d, want 401/403", resp.StatusCode)
	}

	// The application plane: shut, because the seat holds no scope.
	if resp := call(t, ts, http.MethodGet, "/api/v1/cluster/tenants", tok, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("person operator listed tenants without tenant.read: %d, want 403", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=acme", tok, `{"username":"x","password":"x"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("person operator seated a member without member.create: %d, want 403", resp.StatusCode)
	}

	// An ADMIN seat in _cluster keeps the password's full power (F2's
	// carve-out is for non-admins only): the node plane opens for it.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster",
		`{"username":"opadmin","kind":"person","password":"pw","is_admin":true}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat an admin operator: %d", resp.StatusCode)
	}

	adminTok, adminOut := exchange(t, ts, `{"username":"opadmin","password":"pw"}`, http.StatusOK)
	adminClaims, _ := adminOut["claims"].(map[string]any)
	adminCaps, _ := adminClaims["caps"].([]any)
	if len(adminCaps) != 4 {
		t.Fatalf("admin _cluster password seat caps = %v, want the full four", adminCaps)
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/cluster/nodes/does-not-exist", adminTok, ""); resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		t.Fatalf("admin _cluster password seat refused on the node plane: %d", resp.StatusCode)
	}
}

// TestApplicationKeyCarriesScopesOnly guards RFC-0019 I-1 at the two mint
// sites: an application's key never carries the tenant-plane words, so it
// can never satisfy authorizeCluster's write/manage door or lift
// confinement. Empty caps mean every scope; api keys are refused outright,
// because an application key IS a public key (§6.2).
func TestApplicationKeyCarriesScopesOnly(t *testing.T) {
	ts, _, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster", `{"username":"scoped","kind":"application"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat: %d", resp.StatusCode)
	}

	// Empty caps on an enrollment token bind every scope, never read,write,own.
	resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=_cluster", `{"username":"scoped"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint with empty caps: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var minted struct {
		Caps []string `json:"caps"`
	}
	decode(t, resp, &minted)
	if strings.Join(minted.Caps, ",") != "tenant.create,tenant.read,member.create,enroll.mint" {
		t.Fatalf("empty caps minted %v, want every scope", minted.Caps)
	}

	// A tenant-plane word is refused on an application's enrollment token.
	resp = opCall(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=_cluster", `{"username":"scoped","caps":["write"]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("write on an application enrollment token: %d, want 400", resp.StatusCode)
	}

	// And on a pasted public key.
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	resp = opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=_cluster",
		fmt.Sprintf(`{"username":"scoped","kind":"public_key","public_key":%q,"caps":["manage"]}`, base64.StdEncoding.EncodeToString(pub)))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("manage on an application key: %d, want 400", resp.StatusCode)
	}

	// An api key is not an application key.
	resp = opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=_cluster", `{"username":"scoped","kind":"api_key","label":"x"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("api key on an application: %d, want 400", resp.StatusCode)
	}
}

// TestRevokedApplicationCanBePurged guards the ?purge=true rule (F6): the
// first DELETE retires the seat (the tenant link survives, Q6); a second
// DELETE with ?purge=true removes the row, so a smoke that revokes on
// every run leaves nothing behind in _cluster.
func TestRevokedApplicationCanBePurged(t *testing.T) {
	ts, _, _ := identityHarness(t)
	seatApplication(t, ts, "purgeable", []string{"tenant.read"})

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/purgeable?tenant=_cluster", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}

	resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/purgeable?tenant=_cluster&purge=true", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("purge: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var purged struct {
		Removed string `json:"removed"`
	}
	decode(t, resp, &purged)
	if purged.Removed != "purgeable" {
		t.Fatalf("purge answered %+v, want removed=purgeable", purged)
	}

	roster := opCall(t, ts, http.MethodGet, "/api/v1/tenant/members?tenant=_cluster", "")
	var members struct {
		Members []struct {
			Username string `json:"username"`
		} `json:"members"`
	}
	decode(t, roster, &members)
	for _, m := range members.Members {
		if m.Username == "purgeable" {
			t.Fatalf("purged application still seated: %+v", members.Members)
		}
	}
}

// TestRevokeIsIdempotentAndPurgeIsExplicit is F6 end to end (RFC-0019
// review): revoking twice changes nothing (200, already_revoked, no
// state change); purging a LIVE seat is refused (409, revoke first);
// purging a retired one removes the row (200, removed).
func TestRevokeIsIdempotentAndPurgeIsExplicit(t *testing.T) {
	ts, _, _ := identityHarness(t)
	seatApplication(t, ts, "idempotent", []string{"tenant.read"})

	// Purging a LIVE seat is refused outright.
	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/idempotent?tenant=_cluster&purge=true", ""); resp.StatusCode != http.StatusConflict {
		t.Fatalf("purge of a live seat: %d, want 409", resp.StatusCode)
	}

	first := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/idempotent?tenant=_cluster", "")
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first revoke: %d", first.StatusCode)
	}

	var firstOut struct {
		Revoked        string `json:"revoked"`
		AlreadyRevoked bool   `json:"already_revoked"`
	}
	decode(t, first, &firstOut)
	if firstOut.Revoked != "idempotent" || firstOut.AlreadyRevoked {
		t.Fatalf("first revoke answered %+v, want revoked=idempotent, already_revoked=false", firstOut)
	}

	// A second, identical plain DELETE changes nothing — 200, not 404 —
	// and says so.
	second := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/idempotent?tenant=_cluster", "")
	if second.StatusCode != http.StatusOK {
		t.Fatalf("second revoke: %d, want 200 (idempotent)", second.StatusCode)
	}

	var secondOut struct {
		Revoked        string `json:"revoked"`
		AlreadyRevoked bool   `json:"already_revoked"`
	}
	decode(t, second, &secondOut)
	if secondOut.Revoked != "idempotent" || !secondOut.AlreadyRevoked {
		t.Fatalf("second revoke answered %+v, want revoked=idempotent, already_revoked=true", secondOut)
	}

	// Now the explicit purge removes the row.
	purge := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/idempotent?tenant=_cluster&purge=true", "")
	if purge.StatusCode != http.StatusOK {
		t.Fatalf("purge: %d %s", purge.StatusCode, bodyOf(t, purge))
	}

	var purgeOut struct {
		Removed string `json:"removed"`
	}
	decode(t, purge, &purgeOut)
	if purgeOut.Removed != "idempotent" {
		t.Fatalf("purge answered %+v, want removed=idempotent", purgeOut)
	}

	// R5 (RFC-0019 §14 review): ?purge accepts any strconv.ParseBool
	// value, so "1" purges exactly like "true".
	seatApplication(t, ts, "idempotent2", []string{"tenant.read"})
	opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/idempotent2?tenant=_cluster", "")
	purgeOne := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/idempotent2?tenant=_cluster&purge=1", "")
	if purgeOne.StatusCode != http.StatusOK {
		t.Fatalf("purge=1: %d %s", purgeOne.StatusCode, bodyOf(t, purgeOne))
	}

	var purgeOneOut struct {
		Removed string `json:"removed"`
	}
	decode(t, purgeOne, &purgeOneOut)
	if purgeOneOut.Removed != "idempotent2" {
		t.Fatalf("purge=1 answered %+v, want removed=idempotent2", purgeOneOut)
	}

	// An unparseable purge value is a caller mistake — 400, never silently
	// treated as false (which would have quietly done an ordinary revoke).
	seatApplication(t, ts, "idempotent3", []string{"tenant.read"})
	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/idempotent3?tenant=_cluster&purge=yes", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("purge=yes: %d, want 400", resp.StatusCode)
	}
}

// TestApplicationCannotTouchIdentitiesItDidNotCreate is F1 (RFC-0019
// review): a cluster-seated application may only ever name — as a seat,
// an enrollment target, or an authenticator target — an identity IT
// created. Seating an existing person (the operator's, or another
// application's) as admin of its own tenant, then minting that person a
// credential there, is the full escalation the release review found: it
// is refused at step 1 (seating), and defensively at the mint too, even
// if seating had somehow succeeded. A person the application created
// itself is unaffected.
func TestApplicationCannotTouchIdentitiesItDidNotCreate(t *testing.T) {
	ts, _, _ := identityHarness(t)

	// alice: an identity the OPERATOR created (acme's first admin).
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"ta","display_name":"TA","admin":{"username":"alice","password":"a"}}`)

	// App A: its own identity, "a2-admin", created by App A.
	privA, _ := seatApplication(t, ts, "appa-noncreator", []string{"tenant.create"})
	_, tokA, _ := exchangeApplication(t, ts, "appa-noncreator", privA, http.StatusOK)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("setup %s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	must(call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tokA,
		`{"slug":"ta2","display_name":"TA2","admin":{"username":"a2-admin","password":""}}`), "appA creates ta2")

	// App B: its own tenant tb, where the escalation is attempted.
	privB, _ := seatApplication(t, ts, "appb-noncreator", []string{"tenant.create", "member.create", "enroll.mint"})
	_, tokB, _ := exchangeApplication(t, ts, "appb-noncreator", privB, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tokB,
		`{"slug":"tb","display_name":"TB","admin":{"username":"tb-admin","password":""}}`), "appB creates tb")

	// Step 1: App B may not seat alice (the operator's identity) as admin
	// of ITS OWN tenant tb.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=tb", tokB,
		`{"username":"alice","is_admin":true,"password":""}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("appB seated alice (operator's identity) as admin of tb: %d, want 403", resp.StatusCode)
	}

	// Nor App A's identity.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=tb", tokB,
		`{"username":"a2-admin","is_admin":true,"password":""}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("appB seated a2-admin (appA's identity) as admin of tb: %d, want 403", resp.StatusCode)
	}

	// Defensively: minting onto alice is refused too, whether or not
	// seating her ever succeeded.
	enrollAlice := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=tb", tokB,
		`{"username":"alice","caps":["manage"]}`)
	enrollAbsent := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=tb", tokB,
		`{"username":"no-such-person","caps":["manage"]}`)
	if enrollAlice.StatusCode != http.StatusNotFound || enrollAbsent.StatusCode != http.StatusNotFound || bodyOf(t, enrollAlice) != bodyOf(t, enrollAbsent) {
		t.Fatalf("enrollment onto an identity this application did not create: %d %s, absent: %d %s", enrollAlice.StatusCode, bodyOf(t, enrollAlice), enrollAbsent.StatusCode, bodyOf(t, enrollAbsent))
	}

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	authAlice := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=tb", tokB,
		fmt.Sprintf(`{"username":"alice","kind":"public_key","public_key":%q}`, base64.StdEncoding.EncodeToString(pub)))
	authAbsent := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=tb", tokB,
		fmt.Sprintf(`{"username":"no-such-person","kind":"public_key","public_key":%q}`, base64.StdEncoding.EncodeToString(pub)))
	if authAlice.StatusCode != http.StatusNotFound || authAbsent.StatusCode != http.StatusNotFound || bodyOf(t, authAlice) != bodyOf(t, authAbsent) {
		t.Fatalf("authenticator onto an identity this application did not create: %d %s, absent: %d %s", authAlice.StatusCode, bodyOf(t, authAlice), authAbsent.StatusCode, bodyOf(t, authAbsent))
	}

	// A person App B created itself is fine.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=tb", tokB,
		`{"username":"tb-member","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("appB seated its own person: %d, want 200", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=tb", tokB,
		`{"username":"tb-member","caps":["read"]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("appB minted onto its own person: %d, want 200 %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestKeyMintedInATenantNeverEntersCluster is F2 (RFC-0019 review), the
// release review's exact chain: bob is a non-admin seat in _cluster and
// admin of acme; he mints a `manage` api key via acme (minted_in_tenant_id
// = acme), and that key must never exchange with tenant: _cluster.
func TestKeyMintedInATenantNeverEntersCluster(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"bob","password":"b"}}`)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster",
		`{"username":"bob","kind":"person","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat bob in _cluster too: %d", resp.StatusCode)
	}

	bobAcme, _ := exchange(t, ts, `{"username":"bob","password":"b","tenant":"acme"}`, http.StatusOK)

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", bobAcme, `{"kind":"api_key","label":"x","caps":["manage"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint manage api key via acme: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var minted struct {
		Key string `json:"key"`
	}
	decode(t, resp, &minted)

	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"api_key":%q,"tenant":"_cluster"}`, minted.Key)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("acme-minted key exchanged into _cluster: %d, want 400", resp.StatusCode)
	}
}

// TestLegacyKeyWithoutMintTenantNeverEntersCluster is F2's other half: a
// key whose minted_in_tenant_id is NULL (a pre-column row) is refused
// entry into _cluster exactly like a key minted somewhere else — NULL is
// never treated as "minted in _cluster".
func TestLegacyKeyWithoutMintTenantNeverEntersCluster(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "legacyapp", []string{"tenant.read"})

	// Simulate a pre-F2 row: the column reads back NULL.
	for id, a := range ids.auths {
		if a.Username == "legacyapp" && a.Kind == "public_key" {
			a.MintedInTenantID = nil
			ids.auths[id] = a
		}
	}

	signed := assertion.Sign(priv, "legacyapp", time.Now())
	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"assertion":%q,"tenant":"_cluster"}`, signed)); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("legacy (NULL minted-in-tenant) key exchanged into _cluster: %d, want 403", resp.StatusCode)
	}
}

// TestSelfMintedKeyActsOnlyInItsTenant: a key a person made for itself in
// t1 acts in t1 and not in the person's seat in t2. Who made it does not
// widen it (credentialhome.go).
func TestSelfMintedKeyActsOnlyInItsTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"t1","display_name":"T1","admin":{"username":"carol","password":"c"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"t2","display_name":"T2","admin":{"username":"other","password":"o"}}`)
	carolT1, _ := exchange(t, ts, `{"username":"carol","password":"c"}`, http.StatusOK)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=t2", `{"username":"carol","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat carol in t2: %d", resp.StatusCode)
	}

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", carolT1, `{"kind":"api_key","label":"x","caps":["read"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint key in t1: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var minted struct {
		Key string `json:"key"`
	}
	decode(t, resp, &minted)

	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"api_key":%q,"tenant":"t2"}`, minted.Key)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("t1-minted key into the t2 seat: %d, want 400", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"api_key":%q,"tenant":"t1"}`, minted.Key)); resp.StatusCode != http.StatusOK {
		t.Fatalf("t1-minted key into t1: %d, want 200", resp.StatusCode)
	}
}

// TestWriteOnlyClusterSeatCannotDeleteTenant is F3 (RFC-0019 review):
// deleting a tenant needs manage specifically — a cluster seat holding
// only write (RFC-0015 §3's own floor, which satisfies authorizeCluster's
// node-plane door) is refused; one holding manage may.
func TestWriteOnlyClusterSeatCannotDeleteTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"doomed","display_name":"D","admin":{"username":"d-admin","password":"d"}}`)

	priv := seatClusterService(t, ts, "writeonly-deleter", []string{"write"})
	_, tok, _ := exchangeApplication(t, ts, "writeonly-deleter", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodDelete, "/api/v1/cluster/tenants/doomed", tok, ""); resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("write-only cluster seat deleted a tenant: %d, want 401/403", resp.StatusCode)
	}

	privMg := seatClusterService(t, ts, "manager-deleter", []string{"manage"})
	_, tokMg, _ := exchangeApplication(t, ts, "manager-deleter", privMg, http.StatusOK)
	if resp := call(t, ts, http.MethodDelete, "/api/v1/cluster/tenants/doomed", tokMg, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("manage-holding cluster seat could not delete a tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestNoMintOntoARetiredApplication is F5 (RFC-0019 review): minting an
// enrollment token or an authenticator onto a RETIRED seat answers 404
// "not a live member" — an application already revoked must not be handed
// a fresh credential merely because its identity row still exists.
func TestNoMintOntoARetiredApplication(t *testing.T) {
	ts, _, _ := identityHarness(t)
	seatApplication(t, ts, "retired-target", []string{"tenant.read"})
	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/retired-target?tenant=_cluster", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=_cluster",
		`{"username":"retired-target","caps":["tenant.read"]}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("mint enrollment token onto a retired seat: %d, want 404", resp.StatusCode)
	}

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=_cluster",
		fmt.Sprintf(`{"username":"retired-target","kind":"public_key","public_key":%q}`, base64.StdEncoding.EncodeToString(pub))); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("mint authenticator onto a retired seat: %d, want 404", resp.StatusCode)
	}
}

// TestClusterSeatCannotCreateOrReadNamespacesAsATenant is F8 (RFC-0019
// review): the reserved _cluster tenant holds application/service seats,
// never namespace data. A cluster seat minted the LITERAL tenant-plane
// words (never true for an application; possible for a future RFC-0015
// operator seated with a service identity) must still be refused wherever
// namespaces or tickets would otherwise treat _cluster as a tenant.
func TestClusterSeatCannotCreateOrReadNamespacesAsATenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv := seatClusterService(t, ts, "clusterop-ns", []string{"read", "write", "manage"})
	_, tok, _ := exchangeApplication(t, ts, "clusterop-ns", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", tok, `{"namespace":"should-not-exist"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cluster seat created a namespace as a tenant: %d, want 403", resp.StatusCode)
	}

	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces", tok, "")
	if resp.StatusCode != http.StatusForbidden {
		var found struct {
			Count int `json:"count"`
		}
		decode(t, resp, &found)
		if found.Count != 0 {
			t.Fatalf("cluster seat found namespaces as a tenant: %d count=%d, want 403 or empty", resp.StatusCode, found.Count)
		}
	}

	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=should-not-exist&verbs=read", tok, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cluster seat minted a ticket as a tenant: %d, want 403", resp.StatusCode)
	}
}

// TestAnonymousTenantsRouteAnswers401 is F10 (RFC-0019 review): an
// anonymous caller gets 401 on /api/v1/cluster/tenants exactly as on
// every sibling identity route — even when the identity subsystem is not
// configured at all, which must never be revealed (503) to a caller that
// was never authenticated in the first place.
func TestAnonymousTenantsRouteAnswers401(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	// These rigs predate the chosen-id rule and name namespaces by
	// hand; the rule itself is pinned by namespacename_test.go.
	srv.ChosenIDs = api.ChosenIDsAny
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp, err := ts.Client().Get(ts.URL + "/api/v1/cluster/tenants")
	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous GET /api/v1/cluster/tenants (identity disabled) = %d, want 401", resp.StatusCode)
	}
}

// TestApplicationCannotMintOntoAnIdentitySeatedElsewhere is F1's SECOND
// rule (RFC-0019 review): creating an identity is not perpetual
// ownership of it. App A creates a person and may mint onto her freely
// while she is seated only in App A's own tenants; the moment an
// OPERATOR seats that same person into a tenant App A did not create,
// App A loses the right to mint onto her — because a credential attaches
// to the IDENTITY, not the seat, so a manage key minted "in App A's
// tenant" would exchange straight into the operator's tenant too.
func TestApplicationCannotMintOntoAnIdentitySeatedElsewhere(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "creator-app", []string{"tenant.create", "member.create", "enroll.mint"})
	_, tok, _ := exchangeApplication(t, ts, "creator-app", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"creator-own","display_name":"Own","admin":{"username":"shared-person","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application creates its own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// The control: while shared-person sits only in creator-own, minting
	// onto her is exactly what an application is for.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=creator-own", tok,
		`{"username":"shared-person","caps":["read"]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application minted onto its own, solely-its-own person: %d %s, want 200", resp.StatusCode, bodyOf(t, resp))
	}

	// The operator now seats that same identity in a tenant of its own.
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"operators","display_name":"Ops","admin":{"username":"op-admin","password":"o"}}`)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=operators",
		`{"username":"shared-person","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator seats shared-person in its own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// Every naming route the application can reach is now shut for her.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=creator-own", tok,
		`{"username":"shared-person","caps":["manage"]}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("application minted manage onto an identity the operator had seated elsewhere: %d, want 403", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/invitations?tenant=creator-own", tok,
		`{"kind":"agent","sponsor":"shared-person"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("application sponsored an invitation on an identity seated elsewhere: %d, want 403", resp.StatusCode)
	}

	// Seating her into a SECOND tenant of the application's own is shut
	// too, for the same reason: it is the same identity, still shared.
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"creator-two","display_name":"Two","admin":{"username":"shared-person","password":""}}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("application re-seated a shared identity as admin of a new tenant: %d, want 403", resp.StatusCode)
	}

	// The operator, who owns both tenants, is never narrowed by this rule.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=operators",
		`{"username":"shared-person","caps":["manage"]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("the operator was refused by F1's application rule: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestClusterMintedKeyNeverEntersATenantSeat is F2's SYMMETRIC half
// (RFC-0019 review): a credential minted through ?tenant=_cluster is a
// cluster credential and nothing else. bob is seated in both _cluster
// and acme; the key the operator mints for him on the cluster plane
// exchanges into _cluster (what it is for) and is refused on acme, so an
// operator's cluster keys never quietly become tenant keys.
func TestClusterMintedKeyNeverEntersATenantSeat(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"bob","password":"b"}}`)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=_cluster",
		`{"username":"bob","kind":"person","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat bob in _cluster too: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=_cluster",
		`{"username":"bob","kind":"api_key","label":"cluster-key","caps":["read"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint an api key via _cluster: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var minted struct {
		Key string `json:"key"`
	}
	decode(t, resp, &minted)

	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"api_key":%q,"tenant":"_cluster"}`, minted.Key)); resp.StatusCode != http.StatusOK {
		t.Fatalf("a _cluster-minted key could not enter its own cluster seat: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"api_key":%q,"tenant":"acme"}`, minted.Key)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a _cluster-minted key entered a tenant seat: %d, want 400", resp.StatusCode)
	}

	// bob's own password is untouched: the binding is on minted
	// credentials, never on the person's own way in.
	exchange(t, ts, `{"username":"bob","password":"b","tenant":"acme"}`, http.StatusOK)
}

// TestPurgeFlagIsRefusedOnAnOrdinarySeat is F6's remaining edge (RFC-0019
// review): only an application's DELETE has the two steps ?purge=true
// distinguishes, so the flag on any other seat is a caller believing
// something untrue about it — 400, never a silent ordinary removal.
func TestPurgeFlagIsRefusedOnAnOrdinarySeat(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=acme", `{"username":"zed","password":"z"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat zed: %d", resp.StatusCode)
	}

	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/zed?tenant=acme&purge=true", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("?purge=true on a person's seat: %d, want 400", resp.StatusCode)
	}

	// And it changed nothing: the plain DELETE still finds zed seated.
	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/zed?tenant=acme", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("the refused purge removed the seat anyway: %d", resp.StatusCode)
	}
}

// TestManageClusterSeatMayNameExistingIdentities is R1 (RFC-0019 §14
// review): D-A6's naming rule ("an application may only name identities
// it created") applies to a cluster seat only when it does NOT hold
// manage. A manage-holding cluster seat (the RFC-0015 operator seat
// confinedTenant already admits everywhere) may name an existing,
// operator-created identity as a new seat, an enrollment-token target,
// and an invitation sponsor — exactly as the true operator could. An
// application with every scope is still refused on the same identity.
func TestManageClusterSeatMayNameExistingIdentities(t *testing.T) {
	ts, _, _ := identityHarness(t)

	// alice: an identity the OPERATOR created.
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme-r1","display_name":"Acme","admin":{"username":"alice-r1","password":"a"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"foreign-r1","display_name":"F","admin":{"username":"f-admin-r1","password":"f"}}`)

	priv := seatClusterService(t, ts, "manager-r1", []string{"manage"})
	_, tok, _ := exchangeApplication(t, ts, "manager-r1", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=foreign-r1", tok,
		`{"username":"alice-r1","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("manage-holding cluster seat seated an existing identity: %d, want 200", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=foreign-r1", tok,
		`{"username":"alice-r1","caps":["read"]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("manage-holding cluster seat minted onto an existing identity: %d, want 200", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/invitations?tenant=foreign-r1", tok,
		`{"kind":"agent","sponsor":"alice-r1"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("manage-holding cluster seat named an existing identity as sponsor: %d, want 200", resp.StatusCode)
	}

	// An application with every scope is still refused on the same identity.
	privApp, _ := seatApplication(t, ts, "app-cannot-name-r1", []string{"tenant.create", "tenant.read", "member.create", "enroll.mint"})
	_, tokApp, _ := exchangeApplication(t, ts, "app-cannot-name-r1", privApp, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tokApp,
		`{"slug":"app-cannot-name-r1-t","display_name":"T","admin":{"username":"app-cannot-name-r1-t-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application creates its own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=app-cannot-name-r1-t", tokApp,
		`{"username":"alice-r1","password":""}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("application seated an identity it did not create: %d, want 403", resp.StatusCode)
	}
}

// TestApplicationMintedKeyNeverEntersAnOperatorTenant is R2 (RFC-0019 §14
// review): a credential minted in a tenant an application created acts in
// that tenant, not in an operator's. App B creates tb,
// mints its own passwordless admin "shared-p" a manage enrollment token
// there (allowed: shared-p is seated only in tb, a tenant App B made);
// shared-p redeems it with its own keypair. The operator then seats
// shared-p into ITS OWN tenant. The key still exchanges into tb (where
// it was minted) but never into the operator's tenant — even though shared-p now holds a live seat there.
func TestApplicationMintedKeyNeverEntersAnOperatorTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)

	privB, _ := seatApplication(t, ts, "appb-r2", []string{"tenant.create", "enroll.mint"})
	_, tokB, _ := exchangeApplication(t, ts, "appb-r2", privB, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tokB,
		`{"slug":"tb-r2","display_name":"TB","admin":{"username":"shared-p-r2","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("appB creates tb with shared-p as admin: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	minted := call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens?tenant=tb-r2", tokB,
		`{"username":"shared-p-r2","caps":["manage"]}`)
	if minted.StatusCode != http.StatusOK {
		t.Fatalf("appB mints a manage enrollment token on its own admin: %d %s", minted.StatusCode, bodyOf(t, minted))
	}

	var mintedOut struct {
		Token string `json:"token"`
	}
	decode(t, minted, &mintedOut)

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	enrolled := call(t, ts, http.MethodPost, "/auth/enroll", "",
		fmt.Sprintf(`{"token":%q,"public_key":%q}`, mintedOut.Token, base64.StdEncoding.EncodeToString(pub)))
	if enrolled.StatusCode != http.StatusOK {
		t.Fatalf("shared-p enrolls its own key: %d %s", enrolled.StatusCode, bodyOf(t, enrolled))
	}

	// The operator now seats shared-p into ITS OWN tenant.
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"ops-r2","display_name":"Ops","admin":{"username":"ops-r2-admin","password":"o"}}`)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=ops-r2",
		`{"username":"shared-p-r2","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator seats shared-p in ops: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	blocked := assertion.Sign(priv, "shared-p-r2", time.Now())
	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"assertion":%q,"tenant":"ops-r2"}`, blocked)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("tb-minted key exchanged into an operator tenant: %d, want 400", resp.StatusCode)
	}

	allowed := assertion.Sign(priv, "shared-p-r2", time.Now())
	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"assertion":%q,"tenant":"tb-r2"}`, allowed)); resp.StatusCode != http.StatusOK {
		t.Fatalf("tb-minted key could not enter the tenant it was minted in: %d, want 200", resp.StatusCode)
	}
}

// TestOperatorTenantKeyDoesNotEnterASecondOperatorTenant: two tenants the
// operator made are two organizations. A key minted in one does not act in
// the other, and the answer is the one a tenant with no seat gets.
func TestOperatorTenantKeyDoesNotEnterASecondOperatorTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme-r2","display_name":"Acme","admin":{"username":"carol-r2","password":"c"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"beta-r2","display_name":"Beta","admin":{"username":"other-r2","password":"o"}}`)
	carolAcme, _ := exchange(t, ts, `{"username":"carol-r2","password":"c"}`, http.StatusOK)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=beta-r2", `{"username":"carol-r2","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat carol in beta: %d", resp.StatusCode)
	}

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", carolAcme, `{"kind":"api_key","label":"x","caps":["read"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint key in acme: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var minted struct {
		Key string `json:"key"`
	}
	decode(t, resp, &minted)

	if resp := call(t, ts, http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"api_key":%q,"tenant":"beta-r2"}`, minted.Key)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("acme-minted key into beta (both operator-created): %d, want 400", resp.StatusCode)
	}
}

// TestEnsureIdentityRefusalsAreCallerFaults is R4 (RFC-0019 §14 review):
// ensureIdentity's two caller-fault refusals — a name that already exists
// with a different kind, and a new person with no password — answer 409
// and 400 respectively, never the 500 a bare errors.New used to fall
// through conflictStatus to. Both happen inside createTenant's
// ensureIdentity call, so the tenant unwind (DeleteTenant) must still run
// on each.
func TestEnsureIdentityRefusalsAreCallerFaults(t *testing.T) {
	ts, _, _ := identityHarness(t)

	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"seed-r4","display_name":"Seed","admin":{"username":"seed-admin-r4","password":"s"}}`)
	seedAdmin, _ := exchange(t, ts, `{"username":"seed-admin-r4","password":"s"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", seedAdmin, `{"username":"svc-mismatch-r4","kind":"service"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat service identity: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// createTenant's admin is always kind person: naming svc-mismatch-r4 (a
	// service) is a kind conflict — 409, and the tenant is unwound.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"kind-mismatch-r4","display_name":"K","admin":{"username":"svc-mismatch-r4","password":"x"}}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("kind-mismatch admin: %d, want 409", resp.StatusCode)
	}

	listed := opCall(t, ts, http.MethodGet, "/api/v1/cluster/tenants", "")
	var out struct {
		Tenants []struct {
			Slug string `json:"slug"`
		} `json:"tenants"`
	}
	decode(t, listed, &out)
	for _, tt := range out.Tenants {
		if tt.Slug == "kind-mismatch-r4" {
			t.Fatalf("kind-mismatch refusal left the tenant behind: %+v", out.Tenants)
		}
	}

	// A brand-new person admin with an empty password (the operator's own
	// creation, never passwordOptional) is a missing-password refusal —
	// 400, and the tenant is unwound the same way.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"no-password-r4","display_name":"N","admin":{"username":"no-password-admin-r4","password":""}}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing-password admin: %d, want 400", resp.StatusCode)
	}

	listed = opCall(t, ts, http.MethodGet, "/api/v1/cluster/tenants", "")
	decode(t, listed, &out)
	for _, tt := range out.Tenants {
		if tt.Slug == "no-password-r4" {
			t.Fatalf("missing-password refusal left the tenant behind: %+v", out.Tenants)
		}
	}
}

// TestClusterDoorsAgreeOnWhatIsAbsentAndWhatIsShort is R7 (RFC-0019 §14
// review): the two cluster doors — authorizeCluster's write-or-manage
// floor and authorizeClusterScope's named capability — now answer the
// same two codes for the same two situations. 401 means "no credential
// this door recognizes" (absent, unparseable, or a bearer seated outside
// _cluster); 403 means "your cluster credential checks out, it just does
// not reach this far". Before R7, authorizeCluster collapsed both onto
// 401, which told a valid operator seat its own token was invalid.
func TestClusterDoorsAgreeOnWhatIsAbsentAndWhatIsShort(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme-r7","display_name":"Acme","admin":{"username":"alice-r7","password":"a"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"doomed-r7","display_name":"D","admin":{"username":"d-admin-r7","password":"d"}}`)

	// A VALID cluster seat that simply holds too little: read is neither
	// write nor manage, and it is neither tenant.read nor manage either.
	priv := seatClusterService(t, ts, "readonly-r7", []string{"read"})
	_, short, _ := exchangeApplication(t, ts, "readonly-r7", priv, http.StatusOK)

	shortDoors := []struct {
		door   string
		method string
		path   string
	}{
		{"authorizeCluster (write or manage)", http.MethodDelete, "/api/v1/cluster/nodes/does-not-exist"},
		{"authorizeClusterScope (tenant.read)", http.MethodGet, "/api/v1/cluster/tenants"},
		{"authorizeClusterScope (manage)", http.MethodDelete, "/api/v1/cluster/tenants/doomed-r7"},
	}
	for _, d := range shortDoors {
		if resp := call(t, ts, d.method, d.path, short, ""); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s answered %d for a valid but underprivileged cluster seat, want 403", d.door, resp.StatusCode)
		}
	}

	// Absent, and a bearer seated OUTSIDE _cluster: 401 at every door.
	alice, _ := exchange(t, ts, `{"username":"alice-r7","password":"a"}`, http.StatusOK)
	for _, d := range shortDoors {
		if resp := call(t, ts, d.method, d.path, "", ""); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s answered %d with no credential at all, want 401", d.door, resp.StatusCode)
		}

		if resp := call(t, ts, d.method, d.path, alice, ""); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s answered %d for a tenant bearer, want 401", d.door, resp.StatusCode)
		}
	}

	// And the seat that DOES reach still passes both doors.
	privMg := seatClusterService(t, ts, "manager-r7", []string{"manage"})
	_, full, _ := exchangeApplication(t, ts, "manager-r7", privMg, http.StatusOK)
	if resp := call(t, ts, http.MethodDelete, "/api/v1/cluster/tenants/doomed-r7", full, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("manage-holding cluster seat refused at the manage door: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}
