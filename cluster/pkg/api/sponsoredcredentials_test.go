package api_test

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/pkg/assertion"
)

// RFC-0034 over the REAL store (TEST_PG_DSN; skips without it): an
// account's seat in a self-service organization, signed in through the
// identity provider, mints an api key or registers a public key for its
// own seat, and (as an admin) for an agent it sponsors. Every such
// credential stops when the minting seat's provider sign-ins stop.

// The real store carries every method the sponsored-credential door needs;
// without them WithIdentity would leave the door shut.
var _ api.SponsorStore = (*postgres.Store)(nil)

// ownKey registers a new public key for the session's own seat and
// answers it with the authenticator record.
func (s *sponsorRig) ownKey(t *testing.T, session string) (invitedKey, map[string]any) {
	t.Helper()
	k := newInvitedKey(t)
	out := s.mustDo(t, http.MethodPost, "/api/v1/tenant/authenticators", session,
		`{"kind":"public_key","public_key":"`+k.b64+`","label":"laptop"}`, http.StatusOK)
	rec, _ := out["authenticator"].(map[string]any)
	return k, rec
}

// exchangeKey signs an assertion for username with k at /auth/token,
// optionally naming a tenant.
func (s *sponsorRig) exchangeKey(t *testing.T, username string, k invitedKey, tenant string) (int, map[string]any) {
	t.Helper()
	body := fmt.Sprintf(`{"assertion":%q}`, assertion.Sign(ed25519.PrivateKey(k.priv), username, time.Now()))
	if tenant != "" {
		body = fmt.Sprintf(`{"assertion":%q,"tenant":%q}`, assertion.Sign(ed25519.PrivateKey(k.priv), username, time.Now()), tenant)
	}

	return s.do(t, http.MethodPost, "/auth/token", "", body)
}

// keySession is exchangeKey that must succeed and must carry the
// sponsored-session claims.
func (s *sponsorRig) keySession(t *testing.T, username string, k invitedKey) (string, map[string]any) {
	t.Helper()
	got, out := s.exchangeKey(t, username, k, s.slug)
	if got != http.StatusOK {
		t.Fatalf("key exchange for %s: %d %v", username, got, out)
	}

	tok, _ := out["token"].(string)
	return tok, claimsOf(t, out)
}

// TestSponsoredOwnPublicKey is the production case: an admin signed in
// through the identity provider registers her own public key. It works,
// it names her seat as its sponsor, and the session it opens mints
// nothing: no credential of any kind, for anybody.
func TestSponsoredOwnPublicKey(t *testing.T) {
	s := newSponsorRig(t, nil)
	k, rec := s.ownKey(t, s.anaTok)
	if rec["sponsor_id"] != s.anaMembership || rec["identity_id"] != s.anaIdentityRaw {
		t.Fatalf("ana's key must be hers, sponsored by her own seat: %v", rec)
	}

	session, c := s.keySession(t, s.anaUser, k)
	if c["via"] != auth.ViaSponsored || c["sponsor_seat"] != s.anaMembership || c["tenant"] != s.slug {
		t.Fatalf("a sponsored key's session: %v", c)
	}

	if capsOf(c) != "own,read,write" {
		t.Fatalf("a sponsored key holds read, write and own at most: %v", c)
	}

	s.posts(t, session)

	// The session from the key mints nothing durable: not for her, not
	// for an agent, not by any route.
	bot := s.mustDo(t, http.MethodPost, "/api/v1/tenant/members", s.anaTok, `{"username":"bot","kind":"agent"}`, http.StatusOK)["username"].(string)
	for name, rt := range map[string]struct{ path, body string }{
		"own api key":            {"/api/v1/tenant/authenticators", `{"kind":"api_key","label":"x"}`},
		"own public key":         {"/api/v1/tenant/authenticators", `{"kind":"public_key","public_key":"` + newInvitedKey(t).b64 + `","label":"x"}`},
		"agent api key":          {"/api/v1/tenant/authenticators", `{"username":"` + bot + `","kind":"api_key","label":"x"}`},
		"own password":           {"/api/v1/tenant/members/" + s.anaUser + "/password", `{"password":"pw"}`},
		"enrollment token":       {"/api/v1/tenant/enroll-tokens", `{"username":"` + bot + `"}`},
		"agent invitation":       {"/api/v1/tenant/invitations", `{"kind":"agent"}`},
		"member with a password": {"/api/v1/tenant/members", `{"username":"pw-member","password":"pw"}`},
	} {
		got, out := s.do(t, http.MethodPost, rt.path, session, rt.body)
		if got != http.StatusForbidden {
			t.Errorf("the key's session minted %s: %d %v", name, got, out)
		}
	}

	// manage is never bound to a sponsored credential.
	got, out := s.do(t, http.MethodPost, "/api/v1/tenant/authenticators", s.anaTok, `{"kind":"api_key","label":"x","caps":["read","manage"]}`)
	if got != http.StatusForbidden || code(out) != "identity_provider_session" {
		t.Fatalf("a sponsored key with manage: %d %v", got, out)
	}

	// Holding a sponsored key leaves ana provider-bound: the operator
	// still mints her no durable credential.
	resp := opCall(t, s.ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant="+s.slug,
		`{"username":"`+s.anaUser+`","kind":"api_key","label":"x"}`)
	refusedWith(t, "operator's api key for a provider-bound person", "identity_provider_only", resp)
}

// TestSponsoredCredentialStopsWhenVouchingEnds simulates the provider
// ending its vouching three ways (sign-ins stop; the binding is disabled;
// the seat is removed) and checks that ana's own key and her agent's api
// key stop each time: at the exchange, and at the ticket route for a
// token already minted.
func TestSponsoredCredentialStopsWhenVouchingEnds(t *testing.T) {
	s := newSponsorRig(t, func(c *auth.OIDCIssuer) { c.SponsorMaxIdle = "48h" })
	k, _ := s.ownKey(t, s.anaTok)
	bot := s.mustDo(t, http.MethodPost, "/api/v1/tenant/members", s.anaTok, `{"username":"bot","kind":"agent"}`, http.StatusOK)["username"].(string)
	out := s.mustDo(t, http.MethodPost, "/api/v1/tenant/authenticators", s.anaTok, `{"username":"`+bot+`","kind":"api_key","label":"ci"}`, http.StatusOK)
	botKey, _ := out["key"].(string)
	botExchange := func() (int, map[string]any) {
		return s.do(t, http.MethodPost, "/auth/token", "", `{"api_key":"`+botKey+`"}`)
	}

	anaSession, _ := s.keySession(t, s.anaUser, k)
	ns := s.posts(t, anaSession)
	working := func(when string) {
		t.Helper()
		if got, out := s.exchangeKey(t, s.anaUser, k, s.slug); got != http.StatusOK {
			t.Fatalf("%s: ana's key: %d %v", when, got, out)
		}

		if got, out := botExchange(); got != http.StatusOK {
			t.Fatalf("%s: the agent's key: %d %v", when, got, out)
		}

		s.mustDo(t, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=write", anaSession, "", http.StatusOK)
		s.routes(t, when, ns, anaSession, true)
	}
	inactive := func(when string) {
		t.Helper()
		if got, out := s.exchangeKey(t, s.anaUser, k, s.slug); got != http.StatusForbidden || code(out) != "sponsor_inactive" {
			t.Fatalf("%s: ana's key: %d %v", when, got, out)
		}

		if got, out := botExchange(); got != http.StatusForbidden || code(out) != "sponsor_inactive" {
			t.Fatalf("%s: the agent's key: %d %v", when, got, out)
		}

		if got, out := s.do(t, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=write", anaSession, ""); got != http.StatusForbidden || code(out) != "sponsor_inactive" {
			t.Fatalf("%s: a live token's ticket: %d %v", when, got, out)
		}

		s.routes(t, when, ns, anaSession, false)
	}

	working("freshly minted")

	// 1. The provider stops vouching: ana no longer signs in.
	s.idle(t, 47*time.Hour)
	working("inside the 48h window")
	s.idle(t, 49*time.Hour)
	inactive("past the window")
	s.acting(t, s.anaID, s.slug)
	working("after ana signs in again")

	// 2. Her provider binding is disabled (a removal, which the next
	// valid id_token undoes).
	if _, err := s.db.Exec(`UPDATE statefs_authenticator SET disabled_at = now() WHERE identity_id = $1 AND kind = 'jwt_claims'`, s.anaIdentityRaw); err != nil {
		t.Fatal(err)
	}

	inactive("binding disabled")
	if _, err := s.db.Exec(`UPDATE statefs_authenticator SET disabled_at = NULL WHERE identity_id = $1 AND kind = 'jwt_claims'`, s.anaIdentityRaw); err != nil {
		t.Fatal(err)
	}

	working("binding enabled again")

	// 3. Her seat is removed by another admin: both keys are dead for
	// good, not merely idle.
	cal := s.person(t, "cal")
	calInv, _ := s.invite(t, s.anaTok, `{"admin":true}`)
	s.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", cal, `{"token":"`+calInv+`"}`, http.StatusOK)
	calTok, calOut := s.acting(t, cal, s.slug)
	// A seat that owns a namespace is not removed; cal takes it over first.
	if _, err := s.db.Exec(`UPDATE statefs_cluster_namespace_pin SET owner_membership_id = $1 WHERE namespace = $2`,
		claimsOf(t, calOut)["membership"], ns); err != nil {
		t.Fatal(err)
	}

	s.mustDo(t, http.MethodDelete, "/api/v1/tenant/members/"+s.anaUser, calTok, "", http.StatusOK)
	if got, out := s.exchangeKey(t, s.anaUser, k, s.slug); got == http.StatusOK {
		t.Fatalf("a removed seat's key exchanged: %v", out)
	}

	if got, out := botExchange(); got == http.StatusOK {
		t.Fatalf("a removed sponsor's agent key exchanged: %v", out)
	}

	if got, out := s.do(t, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=write", anaSession, ""); got == http.StatusOK {
		t.Fatalf("a removed seat's live token got a ticket: %v", out)
	}

	s.routes(t, "a removed seat's live token", ns, anaSession, false)
}

// TestSponsoredCredentialPermissions: a non-admin mints only for its own
// seat; an admin mints only for a seat it may sponsor; passwords and
// person credentials stay refused.
func TestSponsoredCredentialPermissions(t *testing.T) {
	s := newSponsorRig(t, nil)
	seat := func(session, body string) string {
		t.Helper()
		name, _ := s.mustDo(t, http.MethodPost, "/api/v1/tenant/members", session, body, http.StatusOK)["username"].(string)
		return name
	}

	bob := s.person(t, "bob")
	invTok, _ := s.invite(t, s.anaTok, `{}`)
	s.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+invTok+`"}`, http.StatusOK)
	bobTok, bobOut := s.acting(t, bob, s.slug)
	bobUser, _ := claimsOf(t, bobOut)["sub"].(string)

	cal := s.person(t, "cal")
	calInv, _ := s.invite(t, s.anaTok, `{"admin":true}`)
	s.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", cal, `{"token":"`+calInv+`"}`, http.StatusOK)
	calTok, _ := s.acting(t, cal, s.slug)

	anaBot := seat(s.anaTok, `{"username":"anabot","kind":"agent"}`)
	calBot := seat(calTok, `{"username":"calbot","kind":"agent"}`)
	s.mustDo(t, http.MethodPost, "/api/v1/tenant/authenticators", calTok, `{"username":"`+calBot+`","kind":"api_key","label":"x"}`, http.StatusOK)
	adminBot := seat(s.anaTok, `{"username":"boss","kind":"agent","is_admin":true}`)

	// bob, not an admin: his own key, nothing else.
	k, rec := s.ownKey(t, bobTok)
	if rec["sponsor_id"] != claimsOf(t, bobOut)["membership"] {
		t.Fatalf("bob's key must be sponsored by bob's seat: %v", rec)
	}

	s.keySession(t, bobUser, k)
	pub := func() string { return newInvitedKey(t).b64 }
	for name, rt := range map[string]struct{ session, body string }{
		"bob, for ana's agent":        {bobTok, `{"username":"` + anaBot + `","kind":"api_key","label":"x"}`},
		"bob, for ana":                {bobTok, `{"username":"` + s.anaUser + `","kind":"public_key","public_key":"` + pub() + `","label":"x"}`},
		"ana, for bob (a person)":     {s.anaTok, `{"username":"` + bobUser + `","kind":"public_key","public_key":"` + pub() + `","label":"x"}`},
		"ana, for cal's agent":        {s.anaTok, `{"username":"` + calBot + `","kind":"api_key","label":"x"}`},
		"ana, for an admin agent":     {s.anaTok, `{"username":"` + adminBot + `","kind":"api_key","label":"x"}`},
		"ana, manage for her agent":   {s.anaTok, `{"username":"` + anaBot + `","kind":"api_key","label":"x","caps":["manage"]}`},
		"ana, a password for bob":     {s.anaTok, `{"password":"pw"}`},
		"ana, a password for herself": {s.anaTok, `{"password":"pw"}`},
	} {
		path := "/api/v1/tenant/authenticators"
		switch name {
		case "ana, a password for bob":
			path = "/api/v1/tenant/members/" + bobUser + "/password"
		case "ana, a password for herself":
			path = "/api/v1/tenant/members/" + s.anaUser + "/password"
		}

		if got, out := s.do(t, http.MethodPost, path, rt.session, rt.body); got != http.StatusForbidden {
			t.Errorf("%s: %d %v, want 403", name, got, out)
		}
	}

	// ana's agent key works, and sponsors the agent's seat.
	s.mustDo(t, http.MethodPost, "/api/v1/tenant/authenticators", s.anaTok, `{"username":"`+anaBot+`","kind":"api_key","label":"x"}`, http.StatusOK)
	members := s.mustDo(t, http.MethodGet, "/api/v1/tenant/members", s.anaTok, "", http.StatusOK)["members"].([]any)
	for _, raw := range members {
		m, _ := raw.(map[string]any)
		if m["username"] == anaBot && (m["sponsor_id"] != s.anaMembership || m["sponsor_signin"] != true) {
			t.Fatalf("the agent's seat must be sponsored by ana with the sign-in rule: %v", m)
		}
	}

	// A sponsored key never acts for anyone else.
	body := fmt.Sprintf(`{"assertion":%q,"act_as":%q}`, assertion.Sign(ed25519.PrivateKey(k.priv), bobUser, time.Now()), s.anaUser)
	if got, out := s.do(t, http.MethodPost, "/auth/token", "", body); got != http.StatusBadRequest {
		t.Fatalf("act_as with a sponsored key: %d %v", got, out)
	}
}

// TestSponsoredCredentialStopsAtTheTenantEdge: ana's key, minted in her
// first organization, exchanges into no other organization she belongs
// to; another organization's admin mints nothing for ana or her agent.
func TestSponsoredCredentialStopsAtTheTenantEdge(t *testing.T) {
	s := newSponsorRig(t, nil)
	k, _ := s.ownKey(t, s.anaTok)
	bot := s.mustDo(t, http.MethodPost, "/api/v1/tenant/members", s.anaTok, `{"username":"bot","kind":"agent"}`, http.StatusOK)["username"].(string)

	// ana also creates a second organization: the same identity, seated
	// in both.
	second := "org2-" + s.run
	s.createTenant(t, s.anaID, second)
	if got, out := s.exchangeKey(t, s.anaUser, k, second); got != http.StatusUnauthorized {
		t.Fatalf("ana's key exchanged into her other organization: %d %v", got, out)
	}

	s.keySession(t, s.anaUser, k)

	// A key she mints in the second organization works only there.
	secondTok, _ := s.acting(t, s.anaID, second)
	k2, _ := s.ownKey(t, secondTok)
	if got, out := s.exchangeKey(t, s.anaUser, k2, s.slug); got != http.StatusUnauthorized {
		t.Fatalf("a key from the second organization exchanged into the first: %d %v", got, out)
	}

	if got, out := s.exchangeKey(t, s.anaUser, k2, second); got != http.StatusOK {
		t.Fatalf("a key in its own organization: %d %v", got, out)
	}

	// eve, the admin of another organization, reaches nothing of ana's.
	eve := s.person(t, "eve")
	evil := "evil-" + s.run
	s.createTenant(t, eve, evil)
	eveTok, _ := s.acting(t, eve, evil)
	for name, body := range map[string]string{
		"ana's own key":   `{"username":"` + s.anaUser + `","kind":"public_key","public_key":"` + newInvitedKey(t).b64 + `","label":"x"}`,
		"ana's agent key": `{"username":"` + bot + `","kind":"api_key","label":"x"}`,
	} {
		for _, path := range []string{"/api/v1/tenant/authenticators", "/api/v1/tenant/authenticators?tenant=" + s.slug} {
			if got, out := s.do(t, http.MethodPost, path, eveTok, body); got == http.StatusOK {
				t.Fatalf("eve minted %s (%s): %v", name, path, out)
			}
		}
	}
}

// expiresIn reads an authenticator record's expiry as a duration from now
// (0 when it has none).
func expiresIn(t *testing.T, rec map[string]any) time.Duration {
	t.Helper()
	raw, _ := rec["expires_at"].(string)
	if raw == "" {
		return 0
	}

	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatalf("expires_at %q: %v", raw, err)
	}

	return time.Until(at)
}

// near: d is within a minute of want.
func near(d, want time.Duration) bool {
	return d > want-time.Minute && d <= want+time.Minute
}

// TestSponsoredCredentialHardExpiry (owner ruling on RFC-0034 Q2): every
// sponsored credential expires. No expires_days gets the cap (90 days for
// an api key, 365 for a public key, by default); a longer one is refused
// with the cap named; the caps follow the issuer's file. Keys minted any
// other way keep today's rules.
func TestSponsoredCredentialHardExpiry(t *testing.T) {
	s := newSponsorRig(t, nil)
	day := 24 * time.Hour
	mint := func(session, body string) (int, map[string]any) {
		t.Helper()
		return s.do(t, http.MethodPost, "/api/v1/tenant/authenticators", session, body)
	}
	record := func(out map[string]any) map[string]any {
		rec, _ := out["authenticator"].(map[string]any)
		return rec
	}

	_, out := mint(s.anaTok, `{"kind":"api_key","label":"x"}`)
	if got := expiresIn(t, record(out)); !near(got, 90*day) {
		t.Fatalf("an api key with no expiry: expires in %v, want 90 days", got)
	}

	_, out = mint(s.anaTok, `{"kind":"public_key","public_key":"`+newInvitedKey(t).b64+`","label":"x"}`)
	if got := expiresIn(t, record(out)); !near(got, 365*day) {
		t.Fatalf("a public key with no expiry: expires in %v, want 365 days", got)
	}

	_, out = mint(s.anaTok, `{"kind":"api_key","label":"x","expires_days":30}`)
	if got := expiresIn(t, record(out)); !near(got, 30*day) {
		t.Fatalf("an api key asked for 30 days: expires in %v", got)
	}

	for name, rt := range map[string]struct{ body, cap string }{
		"api key, 91 days":     {`{"kind":"api_key","label":"x","expires_days":91}`, "90 days"},
		"public key, 366 days": {`{"kind":"public_key","public_key":"` + newInvitedKey(t).b64 + `","label":"x","expires_days":366}`, "365 days"},
		"negative":             {`{"kind":"api_key","label":"x","expires_days":-1}`, "0"},
	} {
		got, out := mint(s.anaTok, rt.body)
		msg, _ := out["error"].(string)
		if got != http.StatusBadRequest || code(out) != "sponsored_expiry_too_long" || !strings.Contains(msg, rt.cap) {
			t.Errorf("%s: %d %v, want 400 sponsored_expiry_too_long naming %q", name, got, out, rt.cap)
		}
	}

	// The operator's key for an agent keeps today's rules: no expiry
	// unless asked, and no cap.
	bot := s.mustDo(t, http.MethodPost, "/api/v1/tenant/members", s.anaTok, `{"username":"opbot","kind":"agent"}`, http.StatusOK)["username"].(string)
	for body, want := range map[string]time.Duration{
		`{"username":"` + bot + `","kind":"api_key","label":"op"}`:                      0,
		`{"username":"` + bot + `","kind":"api_key","label":"op2","expires_days":1000}`: 1000 * day,
	} {
		resp := opCall(t, s.ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant="+s.slug, body)
		var got map[string]any
		decode(t, resp, &got)
		rec, _ := got["authenticator"].(map[string]any)
		if resp.StatusCode != http.StatusOK || rec["sponsor_id"] != nil || (want == 0 && rec["expires_at"] != nil) || (want != 0 && !near(expiresIn(t, rec), want)) {
			t.Fatalf("operator key %s: %d %v", body, resp.StatusCode, got)
		}
	}

	// The caps follow the issuer's file.
	short := newSponsorRig(t, func(c *auth.OIDCIssuer) { c.SponsoredAPIKeyMaxAge = "240h" })
	_, out = short.do(t, http.MethodPost, "/api/v1/tenant/authenticators", short.anaTok, `{"kind":"api_key","label":"x"}`)
	if got := expiresIn(t, record(out)); !near(got, 10*day) {
		t.Fatalf("a 240h cap: expires in %v, want 10 days", got)
	}

	got, out := short.do(t, http.MethodPost, "/api/v1/tenant/authenticators", short.anaTok, `{"kind":"api_key","label":"x","expires_days":11}`)
	if msg, _ := out["error"].(string); got != http.StatusBadRequest || !strings.Contains(msg, "10 days") {
		t.Fatalf("past a 240h cap: %d %v", got, out)
	}
}

// TestSponsoredCredentialExpiredIsRefused: an expired sponsored key does
// not exchange, a token it minted before it expired gets no ticket, a
// revoked one's token gets none either, and no acting token outlives the
// key.
func TestSponsoredCredentialExpiredIsRefused(t *testing.T) {
	s := newSponsorRig(t, nil)
	k, rec := s.ownKey(t, s.anaTok)
	keyID, _ := rec["id"].(string)
	out := s.mustDo(t, http.MethodPost, "/api/v1/tenant/authenticators", s.anaTok, `{"kind":"api_key","label":"ci"}`, http.StatusOK)
	apiKey, _ := out["key"].(string)
	apiID, _ := out["authenticator"].(map[string]any)["id"].(string)
	expire := func(id, at string) {
		t.Helper()
		if _, err := s.db.Exec(`UPDATE statefs_authenticator SET expires_at = `+at+` WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}

	session, _ := s.keySession(t, s.anaUser, k)
	ns := s.posts(t, session)
	apiSession, _ := s.exchangeKeyAPI(t, apiKey, http.StatusOK)

	// No acting token outlives the key.
	expire(keyID, "now() + interval '5 minutes'")
	short, _ := s.keySession(t, s.anaUser, k)
	if left := time.Until(time.Unix(jwtExp(t, short), 0)); left > 5*time.Minute+5*time.Second {
		t.Fatalf("an acting token outlives its key: %v left", left)
	}

	// Past the expiry: no exchange, and a live token gets no ticket.
	expire(keyID, "now() - interval '1 second'")
	expire(apiID, "now() - interval '1 second'")
	if got, out := s.exchangeKey(t, s.anaUser, k, s.slug); got != http.StatusUnauthorized {
		t.Fatalf("an expired public key exchanged: %d %v", got, out)
	}

	s.exchangeKeyAPI(t, apiKey, http.StatusUnauthorized)
	for name, tok := range map[string]string{"public key": session, "api key": apiSession} {
		if got, out := s.do(t, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=read", tok, ""); got != http.StatusForbidden || code(out) != "credential_ended" {
			t.Fatalf("%s expired: ticket %d %v", name, got, out)
		}

		s.routes(t, name+" expired", ns, tok, false)
	}

	// A revoked key's live token gets no ticket either.
	k2, rec2 := s.ownKey(t, s.anaTok)
	session2, _ := s.keySession(t, s.anaUser, k2)
	s.mustDo(t, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=read", session2, "", http.StatusOK)
	s.routes(t, "a second key", ns, session2, true)
	s.mustDo(t, http.MethodDelete, "/api/v1/tenant/authenticators/"+rec2["id"].(string), s.anaTok, "", http.StatusOK)
	if got, out := s.do(t, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=read", session2, ""); got != http.StatusForbidden || code(out) != "credential_ended" {
		t.Fatalf("revoked: ticket %d %v", got, out)
	}

	s.routes(t, "revoked", ns, session2, false)
}

// exchangeKeyAPI exchanges an api key and checks the status.
func (s *sponsorRig) exchangeKeyAPI(t *testing.T, key string, want int) (string, map[string]any) {
	t.Helper()
	out := s.mustDo(t, http.MethodPost, "/auth/token", "", `{"api_key":"`+key+`"}`, want)
	tok, _ := out["token"].(string)
	return tok, out
}
