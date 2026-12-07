package auth

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The trust file's sign-up policy (RFC-0031): what an issuer may declare,
// and what a token under each policy maps to.

func TestSignupConfigValidation(t *testing.T) {
	seat := &OIDCRule{Claim: "sub"}
	tenant := &OIDCRule{Claim: "org"}
	scopes := &OIDCRule{Claim: "scope", Pattern: "statefs:{tenant}:{seat}:active"}
	cases := []struct {
		name string
		cfg  OIDCIssuer
		want string // "" = accepted; else a fragment of the refusal
	}{
		// Mapped, closed: as it always was.
		{"closed is the default", OIDCIssuer{Tenants: []string{"acme"}, Tenant: tenant, Seat: seat}, ""},
		{"closed names itself", OIDCIssuer{Signup: "closed", Tenants: []string{"acme"}, Tenant: tenant, Seat: seat}, ""},
		{"unknown policy", OIDCIssuer{Signup: "maybe", Tenants: []string{"acme"}, Tenant: tenant, Seat: seat}, "must be closed, open or invite"},
		{"closed mapped keeps its allowlist", OIDCIssuer{Signup: "closed", Tenant: tenant, Seat: seat}, "tenants is required"},
		{"closed mapped with a non-sub seat", OIDCIssuer{Tenants: []string{"acme"}, Tenant: tenant, Seat: &OIDCRule{Claim: "email"}}, ""},
		{"closed tenant rule without a seat", OIDCIssuer{Tenants: []string{"acme"}, Tenant: tenant}, "a tenant rule and a seat rule are required"},
		{"closed with scopes and a plain sub seat (keys accounts)", OIDCIssuer{Scopes: scopes, Seat: seat, Tenants: []string{"acme"}}, ""},
		{"closed with scopes only", OIDCIssuer{Scopes: scopes, Tenants: []string{"acme"}}, ""},
		{"closed with scopes and another seat", OIDCIssuer{Scopes: scopes, Seat: &OIDCRule{Claim: "email"}, Tenants: []string{"acme"}}, "scopes replaces"},

		// Accounts only (no tenant rule, no scopes rule), every policy:
		// the common shape, which closed could not express before.
		{"closed, accounts only", OIDCIssuer{Signup: "closed", Seat: seat}, ""},
		{"default (closed), accounts only", OIDCIssuer{Seat: seat}, ""},
		{"closed, accounts only, with a quota", OIDCIssuer{Signup: "closed", Seat: seat, TenantQuota: 5}, ""},
		{"invite, accounts only", OIDCIssuer{Signup: "invite", Seat: seat}, ""},
		{"invite, accounts only, with a quota", OIDCIssuer{Signup: "invite", Seat: seat, TenantQuota: 2}, ""},
		{"open, accounts only", OIDCIssuer{Signup: "open", Seat: seat}, ""},
		{"closed, accounts only, seat must be sub", OIDCIssuer{Signup: "closed", Seat: &OIDCRule{Claim: "email"}}, "issues accounts only"},
		{"closed, accounts only, sub with a prefix", OIDCIssuer{Seat: &OIDCRule{Claim: "sub", Prefix: "u:"}}, "issues accounts only"},
		{"closed, accounts only, no seat at all", OIDCIssuer{Signup: "closed"}, "issues accounts only"},
		{"closed, tenants but no rule to produce them", OIDCIssuer{Tenants: []string{"acme"}, Seat: seat}, "needs a tenant rule"},
		{"invite, tenants but no rule to produce them", OIDCIssuer{Signup: "invite", Tenants: []string{"acme"}, Seat: seat}, "needs a tenant rule"},

		// The account's key under open and invite.
		{"open needs a seat rule", OIDCIssuer{Signup: "open", Scopes: scopes, Tenants: []string{"acme"}}, "signup: open needs exactly seat"},
		{"invite needs a seat rule", OIDCIssuer{Signup: "invite", Scopes: scopes, Tenants: []string{"acme"}}, "signup: invite needs exactly seat"},
		{"open seat must be sub", OIDCIssuer{Signup: "open", Seat: &OIDCRule{Claim: "email"}}, "needs exactly seat"},
		{"invite seat must be sub", OIDCIssuer{Signup: "invite", Seat: &OIDCRule{Claim: "email"}}, "needs exactly seat"},
		{"open seat takes no map", OIDCIssuer{Signup: "open", Seat: &OIDCRule{Claim: "sub", Map: map[string]string{"a": "b"}}}, "needs exactly seat"},
		{"open seat takes no prefix", OIDCIssuer{Signup: "open", Seat: &OIDCRule{Claim: "sub", Prefix: "x:"}}, "needs exactly seat"},
		{"open seat takes no pattern", OIDCIssuer{Signup: "open", Seat: &OIDCRule{Claim: "sub", Pattern: "u:{seat}"}}, "needs exactly seat"},
		{"open with scopes and a seat", OIDCIssuer{Signup: "open", Scopes: scopes, Seat: seat, Tenants: []string{"acme"}}, ""},
		{"invite with scopes and a seat", OIDCIssuer{Signup: "invite", Scopes: scopes, Seat: seat, Tenants: []string{"acme"}}, ""},
		{"open with a mapping", OIDCIssuer{Signup: "open", Tenants: []string{"acme"}, Tenant: tenant, Seat: seat}, ""},
		{"invite with a mapping", OIDCIssuer{Signup: "invite", Tenants: []string{"acme"}, Tenant: tenant, Seat: seat}, ""},

		// tenant_quota: wherever accounts are keyed; never where none are.
		{"quota under closed, mapped, sub seat", OIDCIssuer{TenantQuota: 5, Tenants: []string{"acme"}, Tenant: tenant, Seat: seat}, ""},
		{"quota under closed, no account key", OIDCIssuer{TenantQuota: 5, Tenants: []string{"acme"}, Tenant: tenant, Seat: &OIDCRule{Claim: "email"}}, "applies only to an issuer that keys accounts"},
		{"quota under closed, scopes only", OIDCIssuer{TenantQuota: 5, Scopes: scopes, Tenants: []string{"acme"}}, "applies only to an issuer that keys accounts"},
		{"open quota too large", OIDCIssuer{Signup: "open", Seat: seat, TenantQuota: 5000}, "tenant_quota must be"},
		{"open negative quota", OIDCIssuer{Signup: "open", Seat: seat, TenantQuota: -1}, "tenant_quota must be"},
		{"closed quota too large", OIDCIssuer{Signup: "closed", Seat: seat, TenantQuota: 5000}, "tenant_quota must be"},
		{"invite negative quota", OIDCIssuer{Signup: "invite", Seat: seat, TenantQuota: -1}, "tenant_quota must be"},
		{"account is a reserved extra", OIDCIssuer{Signup: "open", Seat: seat, Extra: []string{"account"}}, "reserved"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.cfg.Issuer, c.cfg.Audience = "https://i.example", "statefs"
			_, err := buildOIDCIssuer(c.cfg)
			if c.want == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}

			if c.want == "" {
				return
			}

			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want a refusal containing %q", err, c.want)
			}
		})
	}
}

func TestSignupOpenMapsAccountsAndSeats(t *testing.T) {
	build := func(cfg OIDCIssuer) *oidcIssuer {
		t.Helper()
		cfg.Issuer, cfg.Audience = "https://i.example", "statefs"
		iss, err := buildOIDCIssuer(cfg)
		if err != nil {
			t.Fatalf("config: %v", err)
		}

		return iss
	}

	open := build(OIDCIssuer{Signup: "open", Tenants: []string{"acme"}, Tenant: &OIDCRule{Claim: "org"}, Seat: &OIDCRule{Claim: "sub"}})
	if open.quota != DefaultTenantQuota {
		t.Fatalf("quota %d, want the default %d", open.quota, DefaultTenantQuota)
	}

	// No org claim at all: an account, no mapped seat, no refusal.
	seats, account, err := open.mapClaims(map[string]any{"sub": "u1"})
	if err != nil || len(seats) != 0 || account != "u1" {
		t.Fatalf("no org: seats %v account %q err %v", seats, account, err)
	}

	// An org off the allowlist: still an account, never a seat there.
	seats, account, err = open.mapClaims(map[string]any{"sub": "u1", "org": "evil"})
	if err != nil || len(seats) != 0 || account != "u1" {
		t.Fatalf("foreign org: seats %v account %q err %v", seats, account, err)
	}

	// A mapped org: the seat as under closed, and the account beside it.
	seats, account, err = open.mapClaims(map[string]any{"sub": "u1", "org": "acme"})
	if err != nil || len(seats) != 1 || seats[0].Tenant != "acme" || account != "u1" {
		t.Fatalf("mapped org: seats %v account %q err %v", seats, account, err)
	}

	// A malformed claim refuses under open too.
	if _, _, err := open.mapClaims(map[string]any{"sub": "u1", "org": 7}); err == nil {
		t.Fatal("a numeric org claim was accepted")
	}

	// No seat claim: no account key, refused.
	if _, _, err := open.mapClaims(map[string]any{"org": "acme"}); err == nil {
		t.Fatal("a token with no seat claim was accepted under open")
	}

	// Closed: a token the mapping seats nowhere is refused, exactly as before.
	closed := build(OIDCIssuer{Tenants: []string{"acme"}, Tenant: &OIDCRule{Claim: "org"}, Seat: &OIDCRule{Claim: "sub"}})
	if _, _, err := closed.mapClaims(map[string]any{"sub": "u1"}); err == nil {
		t.Fatal("closed sign-up accepted a token with no tenant")
	}

	// Scopes beside a seat rule: scopes still carries every mapped seat.
	scoped := build(OIDCIssuer{Signup: "open", Tenants: []string{"demo"},
		Scopes: &OIDCRule{Claim: "scope", Pattern: "statefs:{tenant}:{seat}:active"}, Seat: &OIDCRule{Claim: "sub"}})
	seats, account, err = scoped.mapClaims(map[string]any{"sub": "s-1", "scope": "openid statefs:demo:alice:active"})
	if err != nil || len(seats) != 1 || seats[0].Seat != "alice" || account != "s-1" {
		t.Fatalf("scopes + seat: seats %v account %q err %v", seats, account, err)
	}

	seats, _, err = scoped.mapClaims(map[string]any{"sub": "s-1", "scope": "openid"})
	if err != nil || len(seats) != 0 {
		t.Fatalf("scopes with no item under open: seats %v err %v", seats, err)
	}
}

func TestAccountMaterialIsNeverAMappedCandidate(t *testing.T) {
	id := OIDCIdentity{Issuer: "https://i.example", Signup: SignupOpen, Account: "u1", Extra: map[string]string{}}
	account := id.AccountMaterial()
	if account == "" || !strings.Contains(account, `"account":"u1"`) || strings.Contains(account, `"tenant"`) {
		t.Fatalf("account material %q", account)
	}

	for _, b := range id.Bindings(OIDCSeat{Tenant: "acme", Seat: "u1"}) {
		if b.Material == account {
			t.Fatalf("the account material is a mapped-seat candidate: %s", b.Material)
		}
	}

	keyless := OIDCIdentity{Issuer: "https://i.example"}
	if keyless.AccountMaterial() != "" {
		t.Fatal("a token with no account key produced an account material")
	}
}

func TestEmailClaims(t *testing.T) {
	cases := []struct {
		payload  map[string]any
		email    string
		verified bool
	}{
		{map[string]any{"email": "Ana@Acme.com", "email_verified": true}, "ana@acme.com", true},
		{map[string]any{"email": "ana@acme.com", "email_verified": "true"}, "ana@acme.com", true},
		{map[string]any{"email": "ana@acme.com", "email_verified": false}, "ana@acme.com", false},
		{map[string]any{"email": "ana@acme.com"}, "ana@acme.com", false},
		{map[string]any{"email": "not-an-email", "email_verified": true}, "", false},
		{map[string]any{"email_verified": true}, "", false},
		{map[string]any{"email": 7, "email_verified": true}, "", false},
	}
	for _, c := range cases {
		email, verified := emailClaims(c.payload)
		if email != c.email || verified != c.verified {
			t.Fatalf("%v: got (%q, %v), want (%q, %v)", c.payload, email, verified, c.email, c.verified)
		}
	}
}

// TestDisplayClaims: each name claim is a printable string of at most
// 128 characters, trimmed, else ""; FullName is "given family", else
// name. VerifiedEmail is the email only when email_verified.
func TestDisplayClaims(t *testing.T) {
	long := strings.Repeat("a", 129)
	cases := []struct {
		payload map[string]any
		claim   string
		want    string
	}{
		{map[string]any{"given_name": "  Dana "}, "given_name", "Dana"},
		{map[string]any{"name": "bad\nname"}, "name", ""},
		{map[string]any{"family_name": long}, "family_name", ""},
		{map[string]any{"preferred_username": 7}, "preferred_username", ""},
		{map[string]any{}, "name", ""},
	}
	for _, c := range cases {
		if got := displayClaim(c.payload, c.claim); got != c.want {
			t.Fatalf("%v %s: got %q, want %q", c.payload, c.claim, got, c.want)
		}
	}

	full := []struct {
		id   OIDCIdentity
		want string
	}{
		{OIDCIdentity{GivenName: "Dana", FamilyName: "R", Name: "D R"}, "Dana R"},
		{OIDCIdentity{FamilyName: "R"}, "R"},
		{OIDCIdentity{Name: "Dana R", PreferredUsername: "dana2"}, "Dana R"},
		{OIDCIdentity{PreferredUsername: "dana2"}, ""},
	}
	for _, c := range full {
		if got := c.id.FullName(); got != c.want {
			t.Fatalf("%+v: FullName %q, want %q", c.id, got, c.want)
		}
	}

	if got := (OIDCIdentity{Email: "a@b.c"}).VerifiedEmail(); got != "" {
		t.Fatalf("unverified email answered %q", got)
	}

	if got := (OIDCIdentity{Email: "a@b.c", EmailVerified: true}).VerifiedEmail(); got != "a@b.c" {
		t.Fatalf("verified email answered %q", got)
	}
}

// TestVerifyAccountUnderClosedSignup: under
// closed sign-up a plain sub seat rule still keys accounts, so an
// unmapped token verifies for the ACCOUNT routes and the exchange
// (VerifyAccount) while Verify keeps refusing it; an issuer with another
// seat rule keys nothing; a bad signature is refused by both.
func TestVerifyAccountUnderClosedSignup(t *testing.T) {
	r := newOIDCRig(t, nil) // closed, seat {claim: sub}
	unmapped := r.mustMint("ana", "", nil)
	r.mustRefuse(unmapped, "tenant rule")

	id, err := r.oidc.VerifyAccount(context.Background(), unmapped)
	if err != nil || id.Account != "ana" || len(id.Seats) != 0 || id.Signup != SignupClosed || id.AccountMaterial() == "" {
		t.Fatalf("closed, unmapped: %+v %v", id, err)
	}

	mapped, err := r.oidc.VerifyAccount(context.Background(), r.mustMint("ana", "acme", nil))
	if err != nil || len(mapped.Seats) != 1 || mapped.Account != "ana" {
		t.Fatalf("closed, mapped: %+v %v", mapped, err)
	}

	tampered, _ := r.idp.Tamper(unmapped, "mallory")
	if _, err := r.oidc.VerifyAccount(context.Background(), tampered); err == nil {
		t.Fatal("a tampered token verified for an account")
	}

	r.rebuild(func(c *OIDCIssuer) { c.Seat = &OIDCRule{Claim: "email"} })
	if _, err := r.oidc.VerifyAccount(context.Background(), r.mustMint("ana", "", map[string]string{"email": "a@x.test"})); err == nil {
		t.Fatal("an issuer keyed on email verified an unmapped token for an account")
	}
}

// mustMint mints a good token for user in firm ("" = no firm claim).
func (r *oidcRig) mustMint(user, firm string, extra map[string]string) string {
	r.t.Helper()
	tok, err := r.idp.MintUser(user, firm, extra, 0)
	if err != nil {
		r.t.Fatal(err)
	}

	return tok
}

// TestSignupQuotaWhereAccountsAreKeyed: the quota is recorded for every
// issuer that keys accounts, under every policy, and is 0 for one that
// keys none.
func TestSignupQuotaWhereAccountsAreKeyed(t *testing.T) {
	seat := &OIDCRule{Claim: "sub"}
	cases := []struct {
		name string
		cfg  OIDCIssuer
		want int
	}{
		{"closed accounts only, default", OIDCIssuer{Signup: "closed", Seat: seat}, DefaultTenantQuota},
		{"closed accounts only, set", OIDCIssuer{Signup: "closed", Seat: seat, TenantQuota: 7}, 7},
		{"invite accounts only, set", OIDCIssuer{Signup: "invite", Seat: seat, TenantQuota: 2}, 2},
		{"open accounts only, default", OIDCIssuer{Signup: "open", Seat: seat}, DefaultTenantQuota},
		{"closed mapped, sub seat", OIDCIssuer{Tenants: []string{"acme"}, Tenant: &OIDCRule{Claim: "org"}, Seat: seat}, DefaultTenantQuota},
		{"closed mapped, email seat (no accounts)", OIDCIssuer{Tenants: []string{"acme"}, Tenant: &OIDCRule{Claim: "org"}, Seat: &OIDCRule{Claim: "email"}}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.cfg.Issuer, c.cfg.Audience = "https://i.example", "statefs"
			iss, err := buildOIDCIssuer(c.cfg)
			if err != nil {
				t.Fatalf("refused: %v", err)
			}

			if iss.quota != c.want {
				t.Fatalf("quota %d, want %d", iss.quota, c.want)
			}
		})
	}
}

// TestAccountsOnlyIssuerMapsAccountsUnderEveryPolicy: an issuer with no
// tenant and no scopes rule maps every token to its account and no
// mapped seat, closed, invite or open; a token with no sub is refused.
func TestAccountsOnlyIssuerMapsAccountsUnderEveryPolicy(t *testing.T) {
	for _, policy := range []string{"", SignupClosed, SignupInvite, SignupOpen} {
		t.Run("signup "+policy, func(t *testing.T) {
			iss, err := buildOIDCIssuer(OIDCIssuer{Issuer: "https://i.example", Audience: "statefs", Signup: policy, Seat: &OIDCRule{Claim: "sub"}})
			if err != nil {
				t.Fatalf("config: %v", err)
			}

			seats, account, err := iss.mapClaims(map[string]any{"sub": "u1", "org": "acme", "scope": "statefs:acme:u1:active"})
			if err != nil || len(seats) != 0 || account != "u1" {
				t.Fatalf("seats %v account %q err %v", seats, account, err)
			}

			if _, _, err := iss.mapClaims(map[string]any{"email": "a@x.test"}); err == nil {
				t.Fatal("a token with no sub mapped to an account")
			}

			if !iss.keysAccounts() {
				t.Fatal("an accounts-only issuer keys no accounts")
			}
		})
	}
}

// TestInviteIssuerMapsLikeOpen: under invite the mapping still seats
// mapped tenants and a token the mapping seats nowhere is an account,
// exactly as under open; only the directory decides who is created.
func TestInviteIssuerMapsLikeOpen(t *testing.T) {
	iss, err := buildOIDCIssuer(OIDCIssuer{Issuer: "https://i.example", Audience: "statefs", Signup: SignupInvite,
		Tenants: []string{"acme"}, Tenant: &OIDCRule{Claim: "org"}, Seat: &OIDCRule{Claim: "sub"}})
	if err != nil {
		t.Fatalf("config: %v", err)
	}

	seats, account, err := iss.mapClaims(map[string]any{"sub": "u1"})
	if err != nil || len(seats) != 0 || account != "u1" {
		t.Fatalf("unmapped: seats %v account %q err %v", seats, account, err)
	}

	seats, account, err = iss.mapClaims(map[string]any{"sub": "u1", "org": "acme"})
	if err != nil || len(seats) != 1 || seats[0].Tenant != "acme" || account != "u1" {
		t.Fatalf("mapped: seats %v account %q err %v", seats, account, err)
	}

	id := iss.identity(map[string]any{"sub": "u1"}, nil, "u1", time.Now())
	if id.Signup != SignupInvite || id.TenantQuota != DefaultTenantQuota {
		t.Fatalf("identity: signup %q quota %d", id.Signup, id.TenantQuota)
	}
}

// TestAccountsIssuerFileUnderEveryPolicy: a trust file whose one issuer
// keys accounts and maps nothing (seat {claim: sub}, no tenant rule, no
// tenants) starts the directory under open, invite and closed, with or
// without tenant_quota. Before the fix, closed refused it ("tenants is
// required", "tenant_quota applies only to signup: open").
func TestAccountsIssuerFileUnderEveryPolicy(t *testing.T) {
	for _, policy := range []string{"open", "invite", "closed"} {
		for _, quota := range []string{"", `"tenant_quota": 3,`} {
			raw := []byte(`{"issuers": [{"issuer": "https://login.example.com", "audience": "statefs",
				"signup": "` + policy + `", ` + quota + ` "seat": {"claim": "sub"}}]}`)
			cfgs, err := ParseOIDCConfig(raw)
			if err != nil {
				t.Fatalf("%s %q: parse: %v", policy, quota, err)
			}

			if _, err := NewOIDC(cfgs); err != nil {
				t.Fatalf("%s %q: the directory would not start: %v", policy, quota, err)
			}
		}
	}
}
