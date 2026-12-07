package api_test

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// Sign-up closed and invite-only on the REAL store (TEST_PG_DSN; skips
// without it). Closed refuses every NEW account; invite creates a
// new account only by redeeming a valid person invitation, checked
// before anything is created, the account and its seat in one go.

// accountsOnly makes the rig's issuer one of accounts only: no tenant
// rule, no tenants (the usual shape: seat {claim: sub} and nothing
// else).
func accountsOnly(c *auth.OIDCIssuer) { c.Tenant, c.Tenants = nil, nil }

// withQuota sets tenant_quota on top of shape (nil: the rig's mapped
// issuer).
func withQuota(quota int, shape func(*auth.OIDCIssuer)) func(*auth.OIDCIssuer) {
	return func(c *auth.OIDCIssuer) {
		c.TenantQuota = quota
		if shape != nil {
			shape(c)
		}
	}
}

// flipTrust swaps the rig's trust file to signup with tweak applied (the
// trust file plus a restart). A file the directory
// refuses fails the test: that is the check that the shape may be
// written at all.
func (r *accountRig) flipTrust(t *testing.T, signup string, tweak func(*auth.OIDCIssuer)) {
	t.Helper()
	cfg := rigTrust(r.iss)
	cfg.Signup, cfg.Tenants = signup, []string{"mapped-" + r.run}
	if tweak != nil {
		tweak(&cfg)
	}

	v, err := auth.NewOIDC([]auth.OIDCIssuer{cfg}, auth.WithOIDCLogger(discard()))
	if err != nil {
		t.Fatalf("the directory refused the trust file (signup %s): %v", signup, err)
	}

	r.srv.WithOIDC(v)
}

// accountExists answers whether who has an account.
func (r *accountRig) accountExists(t *testing.T, who string) bool {
	t.Helper()
	material := auth.BindingMaterial(map[string]string{"iss": r.iss, "account": who + "-" + r.run})
	_, ok, err := r.store.AccountByMaterial(context.Background(), material)
	if err != nil {
		t.Fatal(err)
	}

	return ok
}

// expireInvitation moves an invitation's expiry into the past.
func expireInvitation(t *testing.T, id string) {
	t.Helper()
	db, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	if _, err := db.Exec(`UPDATE statefs_person_invitation SET expires_at = now() - interval '1 minute' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
}

// TestSignupClosedAccountsOnlyIssuer is the defect: an issuer of accounts
// only (no tenant rule, no tenants) can be closed, the directory starts
// with it, and closing keeps every existing account working (its seats,
// redeeming, creating within the quota) while a new person gets 403
// signup_closed on every account route, the uniform 401 at the
// exchange, and no account.
func TestSignupClosedAccountsOnlyIssuer(t *testing.T) {
	r := newAccountRigWith(t, auth.SignupOpen, accountsOnly)
	ana, bob := r.person(t, "ana"), r.person(t, "bob")
	acme := "acme-" + r.run
	r.createTenant(t, ana, acme)
	_, before := r.acting(t, ana, acme)
	r.mustDo(t, http.MethodPost, "/api/v1/account", bob, "", http.StatusOK) // bob exists, holds no seat

	r.flipTrust(t, auth.SignupClosed, accountsOnly)

	anaActing, after := r.acting(t, ana, acme)
	if claimsOf(t, before)["identity"] != claimsOf(t, after)["identity"] || claimsOf(t, after)["is_admin"] != true {
		t.Fatalf("after closing: %v / %v", claimsOf(t, before), claimsOf(t, after))
	}

	view := r.mustDo(t, http.MethodPost, "/api/v1/account", ana, "", http.StatusOK)
	if view["exists"] != true || view["signup"] != "closed" || view["can_create"] != true {
		t.Fatalf("ana's account under closed: %v", view)
	}

	tok, _ := r.invite(t, anaActing, `{}`)
	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+tok+`"}`, http.StatusOK)
	r.acting(t, bob, acme)
	r.createTenant(t, ana, "a2-"+r.run)

	zed := r.person(t, "zed")
	if view := r.mustDo(t, http.MethodGet, "/api/v1/account", zed, "", http.StatusOK); view["exists"] != false || view["signup"] != "closed" || view["can_create"] != false {
		t.Fatalf("a new person's view under closed: %v", view)
	}

	spare, _ := r.invite(t, anaActing, `{}`)
	for _, rt := range []struct{ path, body string }{
		{"/api/v1/account", ""},
		{"/api/v1/account/tenants", `{"display_name":"z"}`},
		{"/api/v1/account/invitations/redeem", `{"token":"` + spare + `"}`},
	} {
		if got, out := r.do(t, http.MethodPost, rt.path, zed, rt.body); got != http.StatusForbidden || code(out) != "signup_closed" || out["signup"] != "closed" {
			t.Fatalf("POST %s for a new person under closed: %d %v", rt.path, got, out)
		}
	}

	mustRefuseUniformly(t, r.ts, idTokenBody(zed))
	if r.accountExists(t, "zed") {
		t.Fatal("a new person got an account under closed sign-up")
	}
}

// TestSignupInvite runs the invite-only oracles on both issuer shapes:
// accounts only (the usual shape) and mapped (a tenant rule beside
// the account key).
func TestSignupInvite(t *testing.T) {
	for _, shape := range []struct {
		name  string
		tweak func(*auth.OIDCIssuer)
	}{{"accounts only", accountsOnly}, {"mapped", nil}} {
		t.Run(shape.name, func(t *testing.T) { testSignupInvite(t, withQuota(2, shape.tweak)) })
	}
}

func testSignupInvite(t *testing.T, trust func(*auth.OIDCIssuer)) {
	r := newAccountRigWith(t, auth.SignupOpen, trust)
	ana := r.person(t, "ana")
	acme := "acme-" + r.run
	r.createTenant(t, ana, acme)
	anaActing, _ := r.acting(t, ana, acme)
	good, _ := r.invite(t, anaActing, `{}`)
	expired, expiredID := r.invite(t, anaActing, `{}`)
	revoked, revokedID := r.invite(t, anaActing, `{}`)
	forEve, _ := r.invite(t, anaActing, `{"email":"`+r.email("eve")+`"}`)
	forYan, _ := r.invite(t, anaActing, `{"email":"`+r.email("yan")+`"}`)
	r.mustDo(t, http.MethodDelete, "/api/v1/tenant/person-invitations/"+revokedID, anaActing, "", http.StatusNoContent)
	expireInvitation(t, expiredID)

	r.flipTrust(t, auth.SignupInvite, trust)

	// A new person: GET reads (and says invite), never creates.
	zed := r.person(t, "zed")
	if view := r.mustDo(t, http.MethodGet, "/api/v1/account", zed, "", http.StatusOK); view["exists"] != false || view["signup"] != "invite" || view["can_create"] != false {
		t.Fatalf("a new person's view under invite: %v", view)
	}

	// Every route but redeem refuses a NEW account, naming the policy.
	for _, rt := range []struct{ path, body string }{
		{"/api/v1/account", ""},
		{"/api/v1/account/tenants", `{"display_name":"z"}`},
	} {
		if got, out := r.do(t, http.MethodPost, rt.path, zed, rt.body); got != http.StatusForbidden || code(out) != "signup_closed" || out["signup"] != "invite" {
			t.Fatalf("POST %s for a new person under invite: %d %v", rt.path, got, out)
		}
	}

	if _, out := exchange(t, r.ts, idTokenBody(zed), http.StatusForbidden); code(out) != "signup_closed" || out["signup"] != "invite" || out["token"] != nil {
		t.Fatalf("the exchange for a new person under invite: %v", out)
	}

	// A refused invitation creates nothing.
	for _, c := range []struct {
		name, token string
		status      int
		code        string
	}{
		{"unknown", "pi_nope", http.StatusNotFound, "invitation_not_found"},
		{"expired", expired, http.StatusNotFound, "invitation_not_found"},
		{"revoked", revoked, http.StatusNotFound, "invitation_not_found"},
		{"another's email", forEve, http.StatusForbidden, "invitation_email_mismatch"},
	} {
		got, out := r.do(t, http.MethodPost, "/api/v1/account/invitations/redeem", zed, `{"token":"`+c.token+`"}`)
		if got != c.status || code(out) != c.code {
			t.Fatalf("%s invitation: %d %v, want %d %s", c.name, got, out, c.status, c.code)
		}

		if r.accountExists(t, "zed") {
			t.Fatalf("a refused (%s) invitation created an account", c.name)
		}
	}

	// A valid one: the account and the seat, in one go.
	out := r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", zed, `{"token":"`+good+`"}`, http.StatusOK)
	if seat, _ := out["tenant"].(map[string]any); seat["slug"] != acme || seat["is_admin"] != false {
		t.Fatalf("redeemed: %v", out)
	}

	if !r.accountExists(t, "zed") {
		t.Fatal("a redeemed invitation left no account")
	}

	if _, zc := r.acting(t, zed, acme); claimsOf(t, zc)["is_admin"] != false {
		t.Fatalf("zed in acme: %v", claimsOf(t, zc))
	}

	view := r.mustDo(t, http.MethodPost, "/api/v1/account", zed, "", http.StatusOK)
	if view["exists"] != true || view["signup"] != "invite" || view["can_create"] != true {
		t.Fatalf("zed's account after redeeming: %v", view)
	}

	// An existing account creates organizations within the quota (2).
	r.createTenant(t, zed, "z1-"+r.run)
	r.createTenant(t, zed, "z2-"+r.run)
	if got, out := r.do(t, http.MethodPost, "/api/v1/account/tenants", zed, `{"display_name":"z3"}`); got != http.StatusForbidden || code(out) != "tenant_quota_exceeded" {
		t.Fatalf("zed's third organization: %d %v", got, out)
	}

	// An email-bound invitation, redeemed by its own verified address.
	yan := r.person(t, "yan")
	r.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", yan, `{"token":"`+forYan+`"}`, http.StatusOK)
	r.acting(t, yan, acme)

	// The single-use invitation zed spent creates nobody else.
	vic := r.person(t, "vic")
	if got, out := r.do(t, http.MethodPost, "/api/v1/account/invitations/redeem", vic, `{"token":"`+good+`"}`); got != http.StatusNotFound || code(out) != "invitation_not_found" {
		t.Fatalf("a spent invitation: %d %v", got, out)
	}

	if r.accountExists(t, "vic") {
		t.Fatal("a spent invitation created an account")
	}

	// The existing account works as before, and creates within its quota.
	if _, ac := r.acting(t, ana, acme); claimsOf(t, ac)["is_admin"] != true {
		t.Fatalf("ana in acme under invite: %v", claimsOf(t, ac))
	}

	r.createTenant(t, ana, "a2-"+r.run)
	if got, out := r.do(t, http.MethodPost, "/api/v1/account/tenants", ana, `{"display_name":"a3"}`); got != http.StatusForbidden || code(out) != "tenant_quota_exceeded" {
		t.Fatalf("ana's third organization: %d %v", got, out)
	}

	// Cross-tenant: zed (member of acme, admin of z1) reaches nothing of
	// ana's second organization.
	mustRefuseUniformly(t, r.ts, idTokenBodyIn(zed, "a2-"+r.run))
}
