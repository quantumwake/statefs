package api_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// RFC-0031 phase 1 over the REAL store (TEST_PG_DSN; skips without it):
// accounts, self-service tenants, person invitations, and the exchange's
// account path. The security oracles here are the owner's 2026-11-30
// requirements: every route authenticates first, nothing crosses a
// tenant or another person's account, and every refusal a stranger could
// learn from is uniform.

type accountRig struct {
	*idTokenRig
	store *postgres.Store
	run   string
}

func newAccountRig(t *testing.T, signup string) *accountRig {
	t.Helper()
	return newAccountRigWith(t, signup, nil)
}

// newAccountRigWith is newAccountRig with a further tweak of the issuer.
func newAccountRigWith(t *testing.T, signup string, tweak func(*auth.OIDCIssuer)) *accountRig {
	t.Helper()
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TEST_PG_DSN not set")
	}

	ctx := context.Background()
	store, err := postgres.New(ctx, dsn, postgres.Options{})
	if err != nil || store.Ping(ctx) != nil {
		t.Fatal("TEST_PG_DSN is set, but the database does not answer") // a skip here let the package pass untested
	}

	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	r := newIDTokenRigWith(t, func(c *auth.OIDCIssuer) {
		c.Signup = signup
		c.Tenants = []string{"mapped-" + run}
		if tweak != nil {
			tweak(c)
		}
	})
	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}

	r.srv.WithIdentity(store, signer, 0)
	return &accountRig{idTokenRig: r, store: store, run: run}
}

// person mints an id_token for a person with a verified email.
func (r *accountRig) person(t *testing.T, who string) string {
	t.Helper()
	return r.mintSubject(t, localdevidp.Subject{User: who + "-" + r.run,
		Claims: map[string]string{"email": who + "-" + r.run + "@example.test", "email_verified": "true"}}, 0)
}

func (r *accountRig) email(who string) string { return who + "-" + r.run + "@example.test" }

// do calls the rig with a bearer and answers the status and JSON body.
func (r *accountRig) do(t *testing.T, method, path, bearer, body string) (int, map[string]any) {
	t.Helper()
	return doJSON(t, r.ts, method, path, bearer, body)
}

func doJSON(t *testing.T, ts *httptest.Server, method, path, bearer, body string) (int, map[string]any) {
	t.Helper()
	resp := call(t, ts, method, path, bearer, body)
	out := map[string]any{}
	if resp.StatusCode != http.StatusNoContent {
		decode(t, resp, &out)
	}

	return resp.StatusCode, out
}

func (r *accountRig) mustDo(t *testing.T, method, path, bearer, body string, want int) map[string]any {
	t.Helper()
	got, out := r.do(t, method, path, bearer, body)
	if got != want {
		t.Fatalf("%s %s: %d %v, want %d", method, path, got, out, want)
	}

	return out
}

// createTenant creates a self-service tenant as the token's account.
func (r *accountRig) createTenant(t *testing.T, idToken, slug string) {
	t.Helper()
	r.mustDo(t, http.MethodPost, "/api/v1/account/tenants", idToken, `{"display_name":"T","slug":"`+slug+`"}`, http.StatusCreated)
}

// acting exchanges an id_token for an acting token in tenant.
func (r *accountRig) acting(t *testing.T, idToken, tenant string) (string, map[string]any) {
	t.Helper()
	return exchange(t, r.ts, idTokenBodyIn(idToken, tenant), http.StatusOK)
}

func (r *accountRig) invite(t *testing.T, acting, body string) (string, string) {
	t.Helper()
	out := r.mustDo(t, http.MethodPost, "/api/v1/tenant/person-invitations", acting, body, http.StatusCreated)
	inv, _ := out["invitation"].(map[string]any)
	tok, _ := out["token"].(string)
	id, _ := inv["id"].(string)
	if !strings.HasPrefix(tok, "pi_") || id == "" {
		t.Fatalf("mint answered %v", out)
	}

	return tok, id
}

func code(out map[string]any) string { c, _ := out["code"].(string); return c }

// TestOpenIssuerUnmappedTokenIsAccount: a token the mapping seats nowhere
// is no acting token (403 no_seat), and reading the account stores
// nothing; POST creates it once, idempotently.
func TestOpenIssuerUnmappedTokenIsAccount(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ana := r.person(t, "ana")

	_, out := exchange(t, r.ts, idTokenBody(ana), http.StatusForbidden)
	if code(out) != "no_seat" || out["token"] != nil {
		t.Fatalf("unseated exchange answered %v", out)
	}

	view := r.mustDo(t, http.MethodGet, "/api/v1/account", ana, "", http.StatusOK)
	if view["exists"] != false || view["signup"] != "open" || view["can_create"] != true || view["email_verified"] != true {
		t.Fatalf("GET before POST: %v", view)
	}

	material := auth.BindingMaterial(map[string]string{"iss": r.iss, "account": "ana-" + r.run})
	if _, ok, _ := r.store.AccountByMaterial(context.Background(), material); ok {
		t.Fatal("GET created an account")
	}

	first := r.mustDo(t, http.MethodPost, "/api/v1/account", ana, "", http.StatusOK)
	second := r.mustDo(t, http.MethodPost, "/api/v1/account", ana, "", http.StatusOK)
	if first["exists"] != true || first["username"] == "" || first["username"] != second["username"] {
		t.Fatalf("POST twice: %v / %v", first, second)
	}

	// Still no seat: still no acting token.
	if _, out := exchange(t, r.ts, idTokenBody(ana), http.StatusForbidden); code(out) != "no_seat" {
		t.Fatalf("an account with no seat answered %v", out)
	}
}

// TestAccountNeverGetsTicket: an id_token is never an acting token on any
// other route, and an account without a seat never gets one to use.
func TestAccountNeverGetsTicket(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ana := r.person(t, "ana")
	r.mustDo(t, http.MethodPost, "/api/v1/account", ana, "", http.StatusOK)

	for _, path := range []string{"/auth/ticket?namespace=anything", "/api/v1/tenant/members", "/api/v1/tenant/person-invitations", "/api/v1/cluster/namespaces?q=x"} {
		if got, _ := r.do(t, http.MethodGet, path, ana, ""); got != http.StatusUnauthorized {
			t.Fatalf("GET %s with an id_token as bearer: %d, want 401", path, got)
		}
	}
}

// TestAccountOneIdentityAcrossTenants: two tenants an account created are
// two seats of ONE identity, admin in each, with manage from the seat.
func TestAccountOneIdentityAcrossTenants(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ana := r.person(t, "ana")
	r.createTenant(t, ana, "a1-"+r.run)
	r.createTenant(t, ana, "a2-"+r.run)

	// Two seats, no tenant named: choose.
	_, out := exchange(t, r.ts, idTokenBody(ana), http.StatusBadRequest)
	if out["error"] != "choose a tenant" {
		t.Fatalf("two seats, no choice: %v", out)
	}

	_, one := r.acting(t, ana, "a1-"+r.run)
	_, two := r.acting(t, ana, "a2-"+r.run)
	c1, c2 := claimsOf(t, one), claimsOf(t, two)
	if c1["identity"] != c2["identity"] || c1["is_admin"] != true || capsOf(c1) != "manage,own,read,write" {
		t.Fatalf("seats: %v / %v", c1, c2)
	}

	view := r.mustDo(t, http.MethodGet, "/api/v1/account", ana, "", http.StatusOK)
	if ts, _ := view["tenants"].([]any); len(ts) != 2 {
		t.Fatalf("account tenants: %v", view)
	}
}

// TestAccountTenantQuotaRace: eight racing creates for one account land
// exactly the quota (3); the fourth sequential create is refused.
func TestAccountTenantQuotaRace(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ana := r.person(t, "ana")
	r.mustDo(t, http.MethodPost, "/api/v1/account", ana, "", http.StatusOK)

	const racers = 8
	codes := make([]int, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp := call(t, r.ts, http.MethodPost, "/api/v1/account/tenants", ana, fmt.Sprintf(`{"display_name":"Race %d"}`, i))
			codes[i] = resp.StatusCode
		}(i)
	}

	wg.Wait()
	created, refused := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusForbidden:
			refused++
		default:
			t.Fatalf("racer answered %d", c)
		}
	}

	if created != auth.DefaultTenantQuota || refused != racers-auth.DefaultTenantQuota {
		t.Fatalf("created %d refused %d", created, refused)
	}

	got, out := r.do(t, http.MethodPost, "/api/v1/account/tenants", ana, `{"display_name":"One more"}`)
	if got != http.StatusForbidden || code(out) != "tenant_quota_exceeded" {
		t.Fatalf("over quota: %d %v", got, out)
	}
}

// TestPersonInvitationEmailBound: an invitation bound to an email seats
// only a token proving that VERIFIED email; a refusal consumes no use.
func TestPersonInvitationEmailBound(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ana := r.person(t, "ana")
	acme := "acme-" + r.run
	r.createTenant(t, ana, acme)
	anaActing, _ := r.acting(t, ana, acme)
	tok, _ := r.invite(t, anaActing, `{"email":"`+r.email("bob")+`"}`)

	eve := r.person(t, "eve")
	got, out := r.do(t, http.MethodPost, "/api/v1/account/invitations/redeem", eve, `{"token":"`+tok+`"}`)
	if got != http.StatusForbidden || code(out) != "invitation_email_mismatch" {
		t.Fatalf("another email: %d %v", got, out)
	}

	unverified := r.mintSubject(t, localdevidp.Subject{User: "bob-" + r.run, Claims: map[string]string{"email": r.email("bob")}}, 0)
	got, out = r.do(t, http.MethodPost, "/api/v1/account/invitations/redeem", unverified, `{"token":"`+tok+`"}`)
	if got != http.StatusForbidden || code(out) != "invitation_email_mismatch" {
		t.Fatalf("unverified email: %d %v", got, out)
	}

	bob := r.person(t, "bob")
	out = r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+tok+`"}`, http.StatusOK)
	seat, _ := out["tenant"].(map[string]any)
	if seat["slug"] != acme || seat["is_admin"] != false {
		t.Fatalf("redeem: %v", out)
	}

	_, member := r.acting(t, bob, acme)
	if c := claimsOf(t, member); c["is_admin"] != false || capsOf(c) != "own,read,write" {
		t.Fatalf("invited seat acts with %v", c)
	}
}

// TestPersonInvitationCountedRedeem: uses=2, three accounts: two seats,
// the third the uniform 404 — the same 404 as an unknown or revoked one.
func TestPersonInvitationCountedRedeem(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ana := r.person(t, "ana")
	acme := "acme-" + r.run
	r.createTenant(t, ana, acme)
	anaActing, _ := r.acting(t, ana, acme)
	tok, _ := r.invite(t, anaActing, `{"uses":2}`)

	for _, who := range []string{"p1", "p2"} {
		r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", r.person(t, who), `{"token":"`+tok+`"}`, http.StatusOK)
	}

	usedUp := r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", r.person(t, "p3"), `{"token":"`+tok+`"}`, http.StatusNotFound)
	unknown := r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", r.person(t, "p3"), `{"token":"pi_nope"}`, http.StatusNotFound)
	revokedTok, revokedID := r.invite(t, anaActing, `{}`)
	r.mustDo(t, http.MethodDelete, "/api/v1/tenant/person-invitations/"+revokedID, anaActing, "", http.StatusNoContent)
	revoked := r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", r.person(t, "p3"), `{"token":"`+revokedTok+`"}`, http.StatusNotFound)
	if fmt.Sprint(usedUp) != fmt.Sprint(unknown) || fmt.Sprint(unknown) != fmt.Sprint(revoked) {
		t.Fatalf("not uniform: %v / %v / %v", usedUp, unknown, revoked)
	}
}

// TestAccountRoutesCrossTenantIsolation: an admin of one tenant can
// neither list, revoke nor read another tenant's invitations; a member is
// no admin; leaving acts on the caller's own seat only; an application's
// tenant takes no person invitation.
func TestAccountRoutesCrossTenantIsolation(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ana, cat, bob := r.person(t, "ana"), r.person(t, "cat"), r.person(t, "bob")
	acme, globex := "acme-"+r.run, "globex-"+r.run
	r.createTenant(t, ana, acme)
	r.createTenant(t, cat, globex)
	anaActing, _ := r.acting(t, ana, acme)
	catActing, _ := r.acting(t, cat, globex)
	tok, acmeInv := r.invite(t, anaActing, `{}`)
	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+tok+`"}`, http.StatusOK)
	bobActing, _ := r.acting(t, bob, acme)

	// Cat (admin of globex) sees only globex's, and cannot revoke acme's.
	list := r.mustDo(t, http.MethodGet, "/api/v1/tenant/person-invitations", catActing, "", http.StatusOK)
	if items, _ := list["invitations"].([]any); len(items) != 0 {
		t.Fatalf("globex lists %v", list)
	}

	if got, out := r.do(t, http.MethodDelete, "/api/v1/tenant/person-invitations/"+acmeInv, catActing, ""); got != http.StatusNotFound || code(out) != "invitation_not_found" {
		t.Fatalf("cross-tenant revoke: %d %v", got, out)
	}

	if got, _ := r.do(t, http.MethodDelete, "/api/v1/tenant/person-invitations/not-a-uuid", catActing, ""); got != http.StatusNotFound {
		t.Fatalf("malformed id: %d", got)
	}

	// ?tenant= never widens a seat's tenant.
	if items, _ := r.mustDo(t, http.MethodGet, "/api/v1/tenant/person-invitations?tenant="+acme, catActing, "", http.StatusOK)["invitations"].([]any); len(items) != 0 {
		t.Fatalf("?tenant= let globex's admin list acme's: %v", items)
	}

	// Bob is a member of acme, not an admin: refused on every admin route.
	for _, m := range []string{http.MethodGet, http.MethodPost} {
		if got, _ := r.do(t, m, "/api/v1/tenant/person-invitations", bobActing, `{}`); got != http.StatusForbidden {
			t.Fatalf("%s by a member: %d", m, got)
		}
	}

	if got, _ := r.do(t, http.MethodDelete, "/api/v1/tenant/person-invitations/"+acmeInv, bobActing, ""); got != http.StatusForbidden {
		t.Fatalf("revoke by a member: %d", got)
	}

	// No credential at all, and an id_token instead of an acting token.
	if got, _ := r.do(t, http.MethodGet, "/api/v1/tenant/person-invitations", "", ""); got != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", got)
	}

	// Account routes refuse anything but a verified id_token: an acting
	// token, garbage, nothing.
	for _, bearer := range []string{anaActing, "garbage", ""} {
		if got, out := r.do(t, http.MethodGet, "/api/v1/account", bearer, ""); got != http.StatusUnauthorized || code(out) != "invalid_credentials" {
			t.Fatalf("GET /account with %q: %d %v", bearer[:min(len(bearer), 8)], got, out)
		}
	}

	// Bob's account lists only Bob's own seat.
	view := r.mustDo(t, http.MethodGet, "/api/v1/account", bob, "", http.StatusOK)
	if items, _ := view["tenants"].([]any); len(items) != 1 {
		t.Fatalf("bob's account lists %v", view)
	}

	// Leaving: a tenant you are not in and one that does not exist answer
	// the same 404; the last admin cannot leave; a member can.
	notIn := r.mustDo(t, http.MethodDelete, "/api/v1/account/tenants/"+globex, bob, "", http.StatusNotFound)
	missing := r.mustDo(t, http.MethodDelete, "/api/v1/account/tenants/nope-"+r.run, bob, "", http.StatusNotFound)
	if fmt.Sprint(notIn) != fmt.Sprint(missing) {
		t.Fatalf("leave refusals differ: %v / %v", notIn, missing)
	}

	if got, out := r.do(t, http.MethodDelete, "/api/v1/account/tenants/"+acme, ana, ""); got != http.StatusConflict || code(out) != "last_admin" {
		t.Fatalf("last admin leaves: %d %v", got, out)
	}

	r.mustDo(t, http.MethodDelete, "/api/v1/account/tenants/"+acme, bob, "", http.StatusNoContent)
	// Seatless again: the same no_seat whichever tenant is named, so the
	// answer says nothing about acme.
	_, named := exchange(t, r.ts, idTokenBodyIn(bob, acme), http.StatusForbidden)
	_, unnamed := exchange(t, r.ts, idTokenBody(bob), http.StatusForbidden)
	_, foreign := exchange(t, r.ts, idTokenBodyIn(bob, globex), http.StatusForbidden)
	if code(named) != "no_seat" || fmt.Sprint(named) != fmt.Sprint(unnamed) || fmt.Sprint(named) != fmt.Sprint(foreign) {
		t.Fatalf("bob after leaving: %v / %v / %v", named, unnamed, foreign)
	}

	// Cat cannot act in acme through the exchange either.
	mustRefuseUniformly(t, r.ts, idTokenBodyIn(cat, acme))

	// An application's tenant takes no person invitation, even from its admin.
	ctx := context.Background()
	host, _ := r.store.CreateTenant(ctx, "host-"+r.run, "host", nil)
	app, _ := r.store.CreateIdentity(ctx, "app-"+r.run, "person", nil)
	appSeat, _ := r.store.AddMembership(ctx, app.ID, host.ID, false, nil)
	appTenant, err := r.store.CreateTenant(ctx, "apptenant-"+r.run, "app tenant", &appSeat.ID)
	if err != nil {
		t.Fatal(err)
	}

	admin, _ := r.store.CreateIdentity(ctx, "apptenant-admin-"+r.run, "person", nil)
	hash, _ := auth.HashPassword("pw")
	_ = r.store.SetPassword(ctx, admin.ID, hash, appTenant.ID, nil)
	_, _ = r.store.AddMembership(ctx, admin.ID, appTenant.ID, true, nil)

	// The admin's password never signs in there: an application's tenant
	// takes only the application's credentials (identity.go,
	// applicationTenantAcceptsCredential).
	if _, out := exchange(t, r.ts, `{"username":"apptenant-admin-`+r.run+`","password":"pw","tenant":"apptenant-`+r.run+`"}`, http.StatusForbidden); code(out) != "application_tenant" {
		t.Fatalf("a password signed in to an application tenant: %v", out)
	}

	// A keypair, the credential the tenant does take, still mints no
	// person invitation.
	adminActing := keypairToken(t, r.ts, "", "apptenant-"+r.run, "apptenant-admin-"+r.run,
		[]string{auth.CapRead, auth.CapWrite, auth.CapOwn, auth.CapManage})
	if got, out := r.do(t, http.MethodPost, "/api/v1/tenant/person-invitations", adminActing, `{}`); got != http.StatusForbidden || code(out) != "application_tenant" {
		t.Fatalf("an application tenant minted a person invitation: %d %v", got, out)
	}
}

// flipSignup swaps the rig's trust file to signup (the trust file plus a
// restart).
func (r *accountRig) flipSignup(t *testing.T, signup string) {
	t.Helper()
	cfg := rigTrust(r.iss)
	cfg.Signup, cfg.Tenants = signup, []string{"mapped-" + r.run}
	v, err := auth.NewOIDC([]auth.OIDCIssuer{cfg}, auth.WithOIDCLogger(discard()))
	if err != nil {
		t.Fatal(err)
	}

	r.srv.WithOIDC(v)
}

// TestSignupClosedKeepsExistingAccounts:
// closing sign-up stops NEW accounts, never existing accounts. After the
// flip, an existing account still signs in to its seats, its
// self-service tenant's admin still invites, an existing seatless
// account still redeems, a member still leaves, and an existing account
// still creates tenants up to the quota.
func TestSignupClosedKeepsExistingAccounts(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	ana, bob, cat := r.person(t, "ana"), r.person(t, "bob"), r.person(t, "cat")
	acme := "acme-" + r.run
	r.createTenant(t, ana, acme)
	_, before := r.acting(t, ana, acme)
	r.mustDo(t, http.MethodPost, "/api/v1/account", bob, "", http.StatusOK) // bob exists, holds no seat
	anaActingOpen, _ := r.acting(t, ana, acme)
	catTok, _ := r.invite(t, anaActingOpen, `{}`)
	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", cat, `{"token":"`+catTok+`"}`, http.StatusOK)

	r.flipSignup(t, auth.SignupClosed)

	// The same identity, the same admin seat.
	anaActing, after := r.acting(t, ana, acme)
	if claimsOf(t, before)["identity"] != claimsOf(t, after)["identity"] || claimsOf(t, after)["is_admin"] != true {
		t.Fatalf("after closing: %v / %v", claimsOf(t, before), claimsOf(t, after))
	}

	view := r.mustDo(t, http.MethodPost, "/api/v1/account", ana, "", http.StatusOK)
	quota, _ := view["quota"].(map[string]any)
	if view["exists"] != true || view["signup"] != "closed" || view["can_create"] != true || quota["used"] != 1.0 || quota["limit"] != 3.0 {
		t.Fatalf("ana's account under closed: %v", view)
	}

	// The admin still invites; the existing seatless account redeems.
	tok, _ := r.invite(t, anaActing, `{}`)
	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+tok+`"}`, http.StatusOK)
	r.acting(t, bob, acme)

	// A member still leaves.
	r.mustDo(t, http.MethodDelete, "/api/v1/account/tenants/"+acme, cat, "", http.StatusNoContent)

	// An existing account creates tenants up to the quota (3: acme + 2).
	r.createTenant(t, ana, "a2-"+r.run)
	r.createTenant(t, ana, "a3-"+r.run)
	if got, out := r.do(t, http.MethodPost, "/api/v1/account/tenants", ana, `{"display_name":"x"}`); got != http.StatusForbidden || code(out) != "tenant_quota_exceeded" {
		t.Fatalf("a tenant past the quota under closed: %d %v", got, out)
	}

	// Re-opening changes nothing for them either.
	r.flipSignup(t, auth.SignupOpen)
	if _, again := r.acting(t, ana, acme); claimsOf(t, again)["identity"] != claimsOf(t, before)["identity"] {
		t.Fatal("re-opening brought a different identity back")
	}
}

// TestSignupClosedBrandNewPersonGetsNoAccount: under closed sign-up a
// person the provider signs in for the first time gets no account, no
// binding, no seat and no acting token, whatever route they try.
func TestSignupClosedBrandNewPersonGetsNoAccount(t *testing.T) {
	r := newAccountRig(t, auth.SignupClosed)
	zed := r.person(t, "zed")
	material := auth.BindingMaterial(map[string]string{"iss": r.iss, "account": "zed-" + r.run})

	view := r.mustDo(t, http.MethodGet, "/api/v1/account", zed, "", http.StatusOK)
	if view["exists"] != false || view["signup"] != "closed" || view["can_create"] != false {
		t.Fatalf("GET under closed: %v", view)
	}

	for _, rt := range []struct{ path, body string }{
		{"/api/v1/account", ""},
		{"/api/v1/account/tenants", `{"display_name":"z"}`},
		{"/api/v1/account/invitations/redeem", `{"token":"pi_anything"}`},
	} {
		if got, out := r.do(t, http.MethodPost, rt.path, zed, rt.body); got != http.StatusForbidden || code(out) != "signup_closed" || out["signup"] != "closed" {
			t.Fatalf("POST %s under closed: %d %v", rt.path, got, out)
		}
	}

	mustRefuseUniformly(t, r.ts, idTokenBody(zed))
	if _, exists, _ := r.store.AccountByMaterial(context.Background(), material); exists {
		t.Fatal("a brand-new person got an account under closed sign-up")
	}
}

// TestClosedIssuerAccountRoutesRefuse: a closed issuer's token reads an
// account that does not exist and can write nothing.
func TestClosedIssuerAccountRoutesRefuse(t *testing.T) {
	r := newAccountRig(t, auth.SignupClosed)
	tok := r.mint(t, "zed-"+r.run, "mapped-"+r.run, nil)
	view := r.mustDo(t, http.MethodGet, "/api/v1/account", tok, "", http.StatusOK)
	if view["signup"] != "closed" || view["exists"] != false || view["can_create"] != false {
		t.Fatalf("closed view: %v", view)
	}

	for _, path := range []string{"/api/v1/account", "/api/v1/account/tenants", "/api/v1/account/invitations/redeem"} {
		if got, out := r.do(t, http.MethodPost, path, tok, `{"display_name":"x","token":"pi_x"}`); got != http.StatusForbidden || code(out) != "signup_closed" {
			t.Fatalf("POST %s under closed: %d %v", path, got, out)
		}
	}
}

var _ = api.KindJWTClaims

// TestAccountChangeLines pins the caller on the three account lines and
// on a person invitation's mint and revoke, and the store's answer when
// an admin flag or act_as is already the value asked for.
func TestAccountChangeLines(t *testing.T) {
	r := newAccountRig(t, auth.SignupOpen)
	logs := &logBuffer{}
	r.srv.SetLogger(slog.New(slog.NewJSONHandler(logs, nil)))

	ana := r.person(t, "ana")
	bob := r.person(t, "bob")
	acme := "acme-" + r.run
	r.createTenant(t, ana, acme)
	anaName := accountName(t, r, ana)
	wantFields(t, logs.one(t, "account created a tenant"), bearerLine(anaName, acme))

	ctx := context.Background()
	tenant, found, err := r.store.TenantBySlug(ctx, acme)
	if err != nil || !found {
		t.Fatalf("tenant %s: found %v err %v", acme, found, err)
	}

	ok, err := r.store.SetMembershipAdmin(ctx, tenant.ID, anaName, true)
	if err != nil || ok {
		t.Fatalf("setting admin on an admin: ok %v err %v, want false", ok, err)
	}

	ok, err = r.store.SetMembershipActAs(ctx, tenant.ID, anaName, true)
	if err != nil || !ok {
		t.Fatalf("act_as on: ok %v err %v, want true", ok, err)
	}

	ok, err = r.store.SetMembershipActAs(ctx, tenant.ID, anaName, true)
	if err != nil || ok {
		t.Fatalf("act_as the same value again: ok %v err %v, want false", ok, err)
	}

	member, err := r.store.CreateIdentity(ctx, "member-"+r.run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.store.AddMembership(ctx, member.ID, tenant.ID, false, nil); err != nil {
		t.Fatal(err)
	}

	ok, err = r.store.SetMembershipAdmin(ctx, tenant.ID, member.Username, false)
	if err != nil || ok {
		t.Fatalf("clearing admin on a member: ok %v err %v, want false", ok, err)
	}

	ok, err = r.store.SetMembershipAdmin(ctx, tenant.ID, anaName, false)
	if ok || !errors.Is(err, postgres.ErrLastAdmin) {
		t.Fatalf("demoting the last admin: ok %v err %v, want ErrLastAdmin", ok, err)
	}

	anaActing, _ := r.acting(t, ana, acme)
	seat := map[string]string{
		"caller_kind": "seat", "by": anaName, "tenant": acme,
		"credential_kind": "jwt_claims", "by_seat": "*", "jti": "*",
	}
	tok, _ := r.invite(t, anaActing, `{"admin":true}`)
	wantFields(t, logs.one(t, "person invitation minted"), seat)

	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+tok+`"}`, http.StatusOK)
	bobName := accountName(t, r, bob)
	wantFields(t, logs.one(t, "account redeemed a person invitation"), bearerLine(bobName, acme))

	_, spare := r.invite(t, anaActing, `{}`)
	r.mustDo(t, http.MethodDelete, "/api/v1/tenant/person-invitations/"+spare, anaActing, "", http.StatusNoContent)
	wantFields(t, logs.one(t, "person invitation revoked"), seat)

	r.mustDo(t, http.MethodDelete, "/api/v1/account/tenants/"+acme, ana, "", http.StatusNoContent)
	wantFields(t, logs.one(t, "account left a tenant"), bearerLine(anaName, acme))

	if strings.Contains(logs.text(), tok) || strings.Contains(logs.text(), ana) || strings.Contains(logs.text(), bob) {
		t.Fatal("a token is in the change log")
	}
}

func accountName(t *testing.T, r *accountRig, idToken string) string {
	t.Helper()
	view := r.mustDo(t, http.MethodGet, "/api/v1/account", idToken, "", http.StatusOK)
	name, _ := view["username"].(string)
	if name == "" {
		t.Fatalf("account has no username: %v", view)
	}

	return name
}

func bearerLine(username, tenant string) map[string]string {
	return map[string]string{
		"caller_kind": "bearer", "by": username, "tenant": tenant,
		"credential_kind": "unknown", "username": username,
	}
}
