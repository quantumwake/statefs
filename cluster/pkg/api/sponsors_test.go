package api_test

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/pkg/assertion"
	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// RFC-0031 phase 2 over the REAL store (TEST_PG_DSN; skips without it),
// the owner's 2026-11-30 rulings: an account's admin in a self-service
// tenant enrolls agents through PKI only, each sponsored by that admin and
// working only while the admin keeps signing in; when the admin goes, the
// agents go.

// sponsorRig is an account rig with one self-service organization whose
// admin, ana, holds an id_token acting token.
type sponsorRig struct {
	*accountRig
	db             *sql.DB
	slug           string
	anaID, anaTok  string
	anaUser        string
	anaMembership  string
	anaIdentityRaw string
}

func newSponsorRig(t *testing.T, tweak func(*auth.OIDCIssuer)) *sponsorRig {
	t.Helper()
	r := newAccountRigWith(t, auth.SignupOpen, tweak)
	db, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })
	s := &sponsorRig{accountRig: r, db: db, slug: "org-" + r.run}
	s.anaID = r.person(t, "ana")
	r.createTenant(t, s.anaID, s.slug)
	var out map[string]any
	s.anaTok, out = r.acting(t, s.anaID, s.slug)
	c := claimsOf(t, out)
	if c["via"] != auth.ViaIDToken || c["account"] != true || c["is_admin"] != true {
		t.Fatalf("ana's session: %v", c)
	}

	s.anaUser, _ = c["sub"].(string)
	s.anaMembership, _ = c["membership"].(string)
	s.anaIdentityRaw, _ = c["identity"].(string)
	return s
}

// agent is an enrolled agent: its name, key and acting token.
type agent struct {
	username string
	key      invitedKey
}

// inviteAgent mints an agent invitation from session and answers the
// token (status must be 200).
func (s *sponsorRig) inviteAgent(t *testing.T, session, body string) string {
	t.Helper()
	out := s.mustDo(t, http.MethodPost, "/api/v1/tenant/invitations", session, body, http.StatusOK)
	inv, _ := out["invitation"].(map[string]any)
	if inv["sponsor_signin"] != true || inv["sponsor"] != s.anaUser {
		t.Fatalf("a sponsored invitation must carry its minter and the sign-in rule: %v", inv)
	}

	tok, _ := out["token"].(string)
	return tok
}

// redeem enrolls a new key through an invitation.
func (s *sponsorRig) redeem(t *testing.T, token string) agent {
	t.Helper()
	k := newInvitedKey(t)
	out := s.mustDo(t, http.MethodPost, "/auth/enroll", "", redeemBody(token, k, "agent", k.proof(token), ""), http.StatusOK)
	id, _ := out["identity"].(map[string]any)
	m, _ := out["membership"].(map[string]any)
	if m["sponsor_id"] != s.anaMembership || m["sponsor_signin"] != true {
		t.Fatalf("the redeemed seat must be sponsored by ana with the sign-in rule: %v", m)
	}

	name, _ := id["username"].(string)
	return agent{username: name, key: k}
}

// exchangeAgent signs the agent's assertion at /auth/token.
func (s *sponsorRig) exchangeAgent(t *testing.T, a agent) (int, map[string]any) {
	t.Helper()
	body := fmt.Sprintf(`{"assertion":%q}`, assertion.Sign(ed25519.PrivateKey(a.key.priv), a.username, time.Now()))
	return s.do(t, http.MethodPost, "/auth/token", "", body)
}

// agentActing is exchangeAgent that must succeed.
func (s *sponsorRig) agentActing(t *testing.T, a agent) string {
	t.Helper()
	got, out := s.exchangeAgent(t, a)
	if got != http.StatusOK || claimsOf(t, out)["sponsor_signin"] != true {
		t.Fatalf("agent exchange: %d %v", got, out)
	}

	tok, _ := out["token"].(string)
	return tok
}

// posts pins a namespace the agent owns (this rig's pins live in memory,
// so the row the ticket route reads is written directly) and takes a
// write ticket for it as the agent: what an agent posting data presents.
func (s *sponsorRig) posts(t *testing.T, acting string) string {
	t.Helper()
	claims, ok := auth.IdentityFromClaims(s.claimsOfToken(t, acting))
	if !ok {
		t.Fatal("the agent's acting token carries no seat")
	}

	ns := fmt.Sprintf("agent-ns-%s-%d", s.run, time.Now().UnixNano())
	if _, err := s.db.Exec(`INSERT INTO statefs_cluster_node (node_id, base_url, last_heartbeat) VALUES ('sponsor-test', 'http://x:1', now())
		ON CONFLICT (node_id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.Exec(`INSERT INTO statefs_cluster_namespace_pin (namespace, node_id, tenant_id, owner_membership_id) VALUES ($1, 'sponsor-test', $2, $3)`,
		ns, claims.TenantID, claims.MembershipID); err != nil {
		t.Fatal(err)
	}

	// The directory's own pin, in memory here, is what the route reads.
	resp := opCall(t, s.ts, http.MethodPost, "/api/v1/cluster/resolve/"+ns, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resolve %s: %d", ns, resp.StatusCode)
	}

	s.mustDo(t, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=write", acting, "", http.StatusOK)
	s.routes(t, "a live session", ns, acting, true)
	return ns
}

// routes checks the route answer for a session: 200, or byte for byte the
// answer of a name that is not pinned. It must agree with the ticket route,
// so each ticket check of a stopped session has one.
func (s *sponsorRig) routes(t *testing.T, when, ns, session string, want bool) {
	t.Helper()
	got := routeAnswerOf(t, s.ts, ns, session)
	if want {
		if got.status != http.StatusOK {
			t.Fatalf("%s: route %d %s, want 200", when, got.status, got.body)
		}

		return
	}

	if none := routeAnswerOf(t, s.ts, "nowhere-"+s.run, session); !reflect.DeepEqual(got, none) {
		t.Fatalf("%s: route %+v, want the answer of an unpinned name %+v", when, got, none)
	}
}

// claimsOfToken reads an acting token's claims (the rig signed it; the
// test only needs the seat it names).
func (s *sponsorRig) claimsOfToken(t *testing.T, tok string) auth.Claims {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", tok)
	}

	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}

	var c auth.Claims
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}

	return c
}

// idle sets ana's last sign-in ago.
func (s *sponsorRig) idle(t *testing.T, ago time.Duration) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE statefs_identity SET last_signin_at = now() - $1::interval WHERE id = $2`,
		fmt.Sprintf("%d seconds", int(ago.Seconds())), s.anaIdentityRaw); err != nil {
		t.Fatal(err)
	}
}

// TestSponsoredAgentThroughInvitation: ana's id_token session mints an
// agent invitation; an agent enrolls with its own key, exchanges, and
// writes; what the mint may bind and name is narrowed.
func TestSponsoredAgentThroughInvitation(t *testing.T) {
	s := newSponsorRig(t, nil)
	tok := s.inviteAgent(t, s.anaTok, `{"kind":"agent","name_prefix":"bot","uses":3}`)
	a := s.redeem(t, tok)
	s.posts(t, s.agentActing(t, a))

	// No prefix asked: an account's long username falls back to the kind.
	if b := s.redeem(t, s.inviteAgent(t, s.anaTok, `{"kind":"agent"}`)); !strings.HasPrefix(b.username, "agent-") {
		t.Fatalf("default-prefixed agent %q", b.username)
	}

	// A host may not pick its own name under a sponsored invitation.
	k := newInvitedKey(t)
	got, _ := s.do(t, http.MethodPost, "/auth/enroll", "", redeemBody(tok, k, "x", k.proof(tok), `"username":"bot-chosen"`))
	if got != http.StatusBadRequest {
		t.Fatalf("a chosen name under a sponsored invitation: %d", got)
	}

	// Never manage, never another sponsor.
	for name, body := range map[string]string{
		"manage":          `{"kind":"agent","caps":["read","manage"]}`,
		"another sponsor": `{"kind":"agent","name_prefix":"bot","sponsor":"` + a.username + `"}`,
	} {
		got, out := s.do(t, http.MethodPost, "/api/v1/tenant/invitations", s.anaTok, body)
		if got != http.StatusForbidden || code(out) != "identity_provider_session" {
			t.Fatalf("%s: %d %v", name, got, out)
		}
	}
}

// TestSponsoredAgentThroughEnrollmentToken: ana seats an agent and mints
// its enrollment token; the key it enrolls is sponsored. A person, an
// admin seat, an agent another made, and manage are refused.
func TestSponsoredAgentThroughEnrollmentToken(t *testing.T) {
	s := newSponsorRig(t, nil)
	seat := func(body string) string {
		t.Helper()
		out := s.mustDo(t, http.MethodPost, "/api/v1/tenant/members", s.anaTok, body, http.StatusOK)
		name, _ := out["username"].(string)
		return name
	}

	bot := seat(`{"username":"bot","kind":"agent"}`)
	out := s.mustDo(t, http.MethodPost, "/api/v1/tenant/enroll-tokens", s.anaTok, `{"username":"`+bot+`"}`, http.StatusOK)
	enrollTok, _ := out["token"].(string)
	k := newInvitedKey(t)
	s.mustDo(t, http.MethodPost, "/auth/enroll", "", fmt.Sprintf(`{"token":%q,"public_key":%q,"label":"bot"}`, enrollTok, k.b64), http.StatusOK)
	a := agent{username: bot, key: k}
	s.posts(t, s.agentActing(t, a))

	// A second token for the same seat (a key rotation by its sponsor).
	s.mustDo(t, http.MethodPost, "/api/v1/tenant/enroll-tokens", s.anaTok, `{"username":"`+bot+`"}`, http.StatusOK)

	adminBot := seat(`{"username":"boss","kind":"agent","is_admin":true}`)
	ctx := context.Background()
	// legacy: an agent ana did not enroll, holding a key minted elsewhere.
	legacy := seat(`{"username":"legacy","kind":"service"}`)
	legacyID, _, _ := s.store.IdentityByUsername(ctx, legacy)
	if _, err := s.store.AddAuthenticator(ctx, legacyID.ID, "public_key", "ed25519", newInvitedKey(t).b64, "", "old", []string{"read"}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	bob := s.person(t, "bob")
	invTok, _ := s.invite(t, s.anaTok, `{}`)
	s.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+invTok+`"}`, http.StatusOK)
	_, bobOut := s.acting(t, bob, s.slug)
	bobUser, _ := claimsOf(t, bobOut)["sub"].(string)

	for name, body := range map[string]string{
		"a person":                     `{"username":"` + bobUser + `"}`,
		"an admin seat":                `{"username":"` + adminBot + `"}`,
		"an agent with other keys":     `{"username":"` + legacy + `"}`,
		"manage":                       `{"username":"` + bot + `","caps":["manage"]}`,
		"its own account seat (ana's)": `{"username":"` + s.anaUser + `"}`,
	} {
		got, out := s.do(t, http.MethodPost, "/api/v1/tenant/enroll-tokens", s.anaTok, body)
		if got != http.StatusForbidden {
			t.Fatalf("%s: %d %v", name, got, out)
		}
	}
}

// TestSponsoredAgentPermissionMatrix is the permission matrix for the
// durable-credential routes after RFC-0031 phase 2 (the fake-store matrix,
// permissions_matrix_test.go, has no identity provider). Every actor below
// holds an admin seat with manage unless noted:
//
//	anaOrg   ana's id_token session, account path, her self-service org
//	zedMap   zed's id_token session, a provider MAPPING into an operator tenant
//	anaCorp  ana's id_token session, account path, admin of an OPERATOR tenant
//	bobOrg   bob's id_token session in ana's org, NOT an admin
//	boss     a password admin of the operator tenant (the control)
//
// Only anaOrg gains anything: agent invitations and agent enrollment
// tokens (RFC-0031 phase 2), and sponsored api keys and public keys for
// her own seat and her agent (RFC-0034). bobOrg gains sponsored keys for
// his own seat only. Every other cell an id_token session reaches stays
// refused: zedMap and anaCorp are not self-service account seats, and
// passwords stay closed to everybody but boss.
func TestSponsoredAgentPermissionMatrix(t *testing.T) {
	s := newSponsorRig(t, func(c *auth.OIDCIssuer) { c.Caps = &auth.OIDCRule{Claim: "groups", Prefix: "statefs-"} })
	ctx := context.Background()
	seat := func(session, body string) string {
		t.Helper()
		name, _ := s.mustDo(t, http.MethodPost, "/api/v1/tenant/members", session, body, http.StatusOK)["username"].(string)
		return name
	}

	// zedMap: the provider maps zed into mapped-<run> with manage; the
	// operator makes the seat an admin.
	mapped := "mapped-" + s.run
	if _, err := s.store.CreateTenant(ctx, mapped, "mapped", nil); err != nil {
		t.Fatal(err)
	}

	zedToken := func() string {
		return s.mintSubject(t, localdevidp.Subject{User: "zed-" + s.run, Firm: mapped,
			Groups: []string{"statefs-read", "statefs-write", "statefs-own", "statefs-manage"}}, 0)
	}
	_, zedOut := exchange(t, s.ts, idTokenBodyIn(zedToken(), mapped), http.StatusOK)
	zedUser, _ := claimsOf(t, zedOut)["sub"].(string)
	if resp := opCall(t, s.ts, http.MethodPatch, "/api/v1/tenant/members/"+zedUser+"?tenant="+mapped, `{"is_admin":true}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator makes zed an admin: %d", resp.StatusCode)
	}

	zedMap, zedOut := exchange(t, s.ts, idTokenBodyIn(zedToken(), mapped), http.StatusOK)
	if c := claimsOf(t, zedOut); c["is_admin"] != true || capsOf(c) != "manage,own,read,write" || c["account"] == true {
		t.Fatalf("zed's mapped admin session: %v", c)
	}

	if resp := opCall(t, s.ts, http.MethodPost, "/api/v1/tenant/members?tenant="+mapped, `{"username":"mp-`+s.run+`","password":"pw"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator seats a person in mapped: %d", resp.StatusCode)
	}

	// boss and anaCorp: an operator tenant whose password admin invites
	// ana's account as an admin.
	corp, err := s.store.CreateTenant(ctx, "corp-"+s.run, "corp", nil)
	if err != nil {
		t.Fatal(err)
	}

	hash, _ := auth.HashPassword("boss-pw")
	boss, _ := s.store.CreateIdentity(ctx, "boss-"+s.run, "person", nil)
	_ = s.store.SetPassword(ctx, boss.ID, hash, corp.ID, nil)
	_, _ = s.store.AddMembership(ctx, boss.ID, corp.ID, true, nil)
	bossTok, _ := exchange(t, s.ts, `{"username":"boss-`+s.run+`","password":"boss-pw"}`, http.StatusOK)
	adminInv, _ := s.invite(t, bossTok, `{"admin":true}`)
	s.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", s.anaID, `{"token":"`+adminInv+`"}`, http.StatusOK)
	anaCorp, out := s.acting(t, s.anaID, corp.Slug)
	if c := claimsOf(t, out); c["is_admin"] != true || c["account"] != true {
		t.Fatalf("ana in corp: %v", c)
	}

	// bobOrg: a member of ana's org, not an admin.
	bob := s.person(t, "bob")
	invTok, _ := s.invite(t, s.anaTok, `{}`)
	s.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", bob, `{"token":"`+invTok+`"}`, http.StatusOK)
	bobOrg, bobOut := s.acting(t, bob, s.slug)
	bobUser, _ := claimsOf(t, bobOut)["sub"].(string)

	type actor struct{ name, session, agent, person string }
	actors := []actor{
		{"anaOrg", s.anaTok, seat(s.anaTok, `{"username":"osvc","kind":"agent"}`), bobUser},
		{"zedMap", zedMap, seat(zedMap, `{"username":"zsvc-`+s.run+`","kind":"agent"}`), "mp-" + s.run},
		{"anaCorp", anaCorp, seat(bossTok, `{"username":"csvc-`+s.run+`","kind":"agent"}`), "boss-" + s.run},
		{"bobOrg", bobOrg, seat(s.anaTok, `{"username":"bsvc","kind":"agent"}`), s.anaUser},
		{"boss", bossTok, seat(bossTok, `{"username":"bossvc-`+s.run+`","kind":"agent"}`), seat(bossTok, `{"username":"cp-`+s.run+`","password":"pw"}`)},
	}

	pub := func() string { return newInvitedKey(t).b64 }
	fixed := func(path string) func(actor) string { return func(actor) string { return path } }
	routes := []struct {
		name string
		path func(a actor) string
		body func(a actor) string
		pass []string
	}{
		{"agent invitation", fixed("/api/v1/tenant/invitations"), func(actor) string { return `{"kind":"agent","name_prefix":"bot"}` },
			[]string{"anaOrg", "boss"}},
		{"seat with sponsor me", fixed("/api/v1/tenant/members"), func(a actor) string {
			return `{"username":"sp-` + strings.ToLower(a.name) + `-` + s.run + `","kind":"agent","sponsor":"me"}`
		}, []string{"anaOrg", "zedMap", "anaCorp", "boss"}},
		{"agent enrollment token", fixed("/api/v1/tenant/enroll-tokens"), func(a actor) string { return `{"username":"` + a.agent + `"}` },
			[]string{"anaOrg", "boss"}},
		{"own api key", fixed("/api/v1/tenant/authenticators"), func(actor) string { return `{"kind":"api_key","label":"x"}` },
			[]string{"anaOrg", "bobOrg", "boss"}},
		{"own public key", fixed("/api/v1/tenant/authenticators"), func(actor) string {
			return `{"kind":"public_key","public_key":"` + pub() + `","label":"x"}`
		}, []string{"anaOrg", "bobOrg", "boss"}},
		{"agent api key", fixed("/api/v1/tenant/authenticators"), func(a actor) string {
			return `{"username":"` + a.agent + `","kind":"api_key","label":"x"}`
		}, []string{"anaOrg", "boss"}},
		{"agent public key", fixed("/api/v1/tenant/authenticators"), func(a actor) string {
			return `{"username":"` + a.agent + `","kind":"public_key","public_key":"` + pub() + `","label":"x"}`
		}, []string{"anaOrg", "boss"}},
		{"member password", func(a actor) string { return "/api/v1/tenant/members/" + a.person + "/password" },
			func(actor) string { return `{"password":"pw-new"}` }, []string{"boss"}},
		{"member with a password", fixed("/api/v1/tenant/members"), func(a actor) string {
			return `{"username":"nb-` + strings.ToLower(a.name) + `-` + s.run + `","password":"pw"}`
		}, []string{"boss"}},
	}

	// Refusals first, so no passing cell changes a later refusal's target.
	for _, pass := range []bool{false, true} {
		for _, rt := range routes {
			for _, a := range actors {
				if hasName(rt.pass, a.name) != pass {
					continue
				}

				got, out := s.do(t, http.MethodPost, rt.path(a), a.session, rt.body(a))
				if pass && got != http.StatusOK {
					t.Errorf("%s / %s: %d %v, want 200", a.name, rt.name, got, out)
				}

				// An admin's id_token session is refused BY the
				// identity-provider rule, not by something incidental; a
				// non-admin may meet either wall first.
				wrongCode := a.name != "bobOrg" && code(out) != "identity_provider_session"
				if !pass && (got != http.StatusForbidden || wrongCode) {
					t.Errorf("%s / %s: %d %v, want 403 identity_provider_session", a.name, rt.name, got, out)
				}
			}
		}
	}
}

// TestErrSponsorRefusedIs403: a seat that itself has a sponsor is refused
// by the store. Each route that can meet that refusal answers 403.
func TestErrSponsorRefusedIs403(t *testing.T) {
	s := newSponsorRig(t, nil)
	pat := s.person(t, "pat")
	inv, _ := s.invite(t, s.anaTok, `{"admin":true}`)
	s.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", pat, `{"token":"`+inv+`"}`, http.StatusOK)
	_, out := s.acting(t, pat, s.slug)
	patSeat, _ := claimsOf(t, out)["membership"].(string)
	if patSeat == "" {
		t.Fatal("pat has no seat")
	}

	bot, _ := s.mustDo(t, http.MethodPost, "/api/v1/tenant/members", s.anaTok, `{"username":"bot","kind":"agent"}`, http.StatusOK)["username"].(string)
	if _, err := s.db.Exec(`UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, patSeat, s.anaMembership); err != nil {
		t.Fatal(err)
	}

	routes := []struct{ name, path, body string }{
		{"member", "/api/v1/tenant/members", `{"username":"next","kind":"agent","sponsor":"me"}`},
		{"invitation", "/api/v1/tenant/invitations", `{"kind":"agent","name_prefix":"bot"}`},
		{"enrollment token", "/api/v1/tenant/enroll-tokens", `{"username":"` + bot + `"}`},
		{"key", "/api/v1/tenant/authenticators", `{"kind":"api_key","label":"x"}`},
	}
	for _, rt := range routes {
		got, body := s.do(t, http.MethodPost, rt.path, s.anaTok, rt.body)
		if got != http.StatusForbidden {
			t.Errorf("%s: %d %v, want 403", rt.name, got, body)
		}
	}
}

func hasName(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}

	return false
}

// TestSponsorIdleStopsTheAgentUntilTheSponsorSignsIn: past the window the
// agent's exchange and its live token's tickets answer 403
// sponsor_inactive; ana's next sign-in (an account call, then an
// exchange) brings it back with no re-enrolment.
func TestSponsorIdleStopsTheAgentUntilTheSponsorSignsIn(t *testing.T) {
	s := newSponsorRig(t, func(c *auth.OIDCIssuer) { c.SponsorMaxIdle = "48h" })
	a := s.redeem(t, s.inviteAgent(t, s.anaTok, `{"kind":"agent","name_prefix":"bot"}`))
	acting := s.agentActing(t, a)
	ns := s.posts(t, acting)

	inactive := func(when string) {
		t.Helper()
		got, out := s.exchangeAgent(t, a)
		if got != http.StatusForbidden || code(out) != "sponsor_inactive" {
			t.Fatalf("%s: exchange %d %v", when, got, out)
		}

		got, out = s.do(t, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=write", acting, "")
		if got != http.StatusForbidden || code(out) != "sponsor_inactive" {
			t.Fatalf("%s: ticket %d %v", when, got, out)
		}

		s.routes(t, when, ns, acting, false)
	}
	working := func(when string) {
		t.Helper()
		if got, out := s.exchangeAgent(t, a); got != http.StatusOK {
			t.Fatalf("%s: exchange %d %v", when, got, out)
		}

		s.mustDo(t, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=write", acting, "", http.StatusOK)
		s.routes(t, when, ns, acting, true)
	}

	s.idle(t, 47*time.Hour)
	working("inside the 48h window")

	s.idle(t, 49*time.Hour)
	inactive("past the window")

	s.mustDo(t, http.MethodGet, "/api/v1/account", s.anaID, "", http.StatusOK)
	working("after an account call")

	s.idle(t, 72*time.Hour)
	inactive("idle again")
	s.acting(t, s.anaID, s.slug)
	working("after an exchange")

	// A sponsor who never signed in since the column existed is idle.
	if _, err := s.db.Exec(`UPDATE statefs_identity SET last_signin_at = NULL WHERE id = $1`, s.anaIdentityRaw); err != nil {
		t.Fatal(err)
	}

	inactive("no recorded sign-in")
}

// TestSponsorGoesAgentsGo: when ana leaves (another admin remains), her
// agent is retired: its keys no longer exchange, its live token gets no
// ticket, and her unredeemed invitation and enrollment token are dead.
// The same through an admin removing her seat.
func TestSponsorGoesAgentsGo(t *testing.T) {
	for _, path := range []string{"leave", "removed by an admin"} {
		t.Run(path, func(t *testing.T) {
			s := newSponsorRig(t, nil)
			inv := s.inviteAgent(t, s.anaTok, `{"kind":"agent","name_prefix":"bot","uses":5}`)
			a := s.redeem(t, inv)
			acting := s.agentActing(t, a)
			ns := s.posts(t, acting)
			pending := s.mustDo(t, http.MethodPost, "/api/v1/tenant/members", s.anaTok, `{"username":"later","kind":"agent"}`, http.StatusOK)["username"].(string)
			enrollTok, _ := s.mustDo(t, http.MethodPost, "/api/v1/tenant/enroll-tokens", s.anaTok, `{"username":"`+pending+`"}`, http.StatusOK)["token"].(string)

			// A second admin, cal, so ana may leave.
			cal := s.person(t, "cal")
			calInv, _ := s.invite(t, s.anaTok, `{"admin":true}`)
			s.mustDo(t, http.MethodPost, "/api/v1/account/invitations/redeem", cal, `{"token":"`+calInv+`"}`, http.StatusOK)
			calTok, _ := s.acting(t, cal, s.slug)

			if path == "leave" {
				s.mustDo(t, http.MethodDelete, "/api/v1/account/tenants/"+s.slug, s.anaID, "", http.StatusNoContent)
			} else {
				s.mustDo(t, http.MethodDelete, "/api/v1/tenant/members/"+s.anaUser, calTok, "", http.StatusOK)
			}

			if got, out := s.exchangeAgent(t, a); got != http.StatusUnauthorized {
				t.Fatalf("the departed sponsor's agent exchanged: %d %v", got, out)
			}

			if got, out := s.do(t, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=write", acting, ""); got != http.StatusForbidden || code(out) != "seat_retired" {
				t.Fatalf("the departed sponsor's agent got a ticket: %d %v", got, out)
			}

			s.routes(t, "the departed sponsor's agent", ns, acting, false)

			k := newInvitedKey(t)
			if got, _ := s.do(t, http.MethodPost, "/auth/enroll", "", redeemBody(inv, k, "x", k.proof(inv), "")); got != http.StatusUnauthorized {
				t.Fatalf("the departed sponsor's invitation redeemed: %d", got)
			}

			if got, _ := s.do(t, http.MethodPost, "/auth/enroll", "", fmt.Sprintf(`{"token":%q,"public_key":%q,"label":"x"}`, enrollTok, k.b64)); got != http.StatusUnauthorized {
				t.Fatalf("the departed sponsor's enrollment token redeemed: %d", got)
			}

			members := s.mustDo(t, http.MethodGet, "/api/v1/tenant/members", calTok, "", http.StatusOK)["members"].([]any)
			for _, raw := range members {
				m, _ := raw.(map[string]any)
				if m["username"] == a.username && m["retired_at"] == nil {
					t.Fatalf("the agent's seat is not retired: %v", m)
				}
			}
		})
	}
}

// TestSponsoredAgentCrossTenant: another organization's admin can neither
// enroll ana's agent, name ana as a sponsor, nor reach ana's agent, and
// ana's agent exchanges into nothing but ana's organization.
func TestSponsoredAgentCrossTenant(t *testing.T) {
	s := newSponsorRig(t, nil)
	a := s.redeem(t, s.inviteAgent(t, s.anaTok, `{"kind":"agent","name_prefix":"bot"}`))
	eve := s.person(t, "eve")
	evil := "evil-" + s.run
	s.createTenant(t, eve, evil)
	eveTok, _ := s.acting(t, eve, evil)

	for name, rt := range map[string]struct{ path, body string }{
		"enroll ana's agent":    {"/api/v1/tenant/enroll-tokens", `{"username":"` + a.username + `"}`},
		"sponsor by ana":        {"/api/v1/tenant/invitations", `{"kind":"agent","name_prefix":"bot","sponsor":"` + s.anaUser + `"}`},
		"enroll into ana's org": {"/api/v1/tenant/enroll-tokens?tenant=" + s.slug, `{"username":"` + a.username + `"}`},
		"remove ana's agent":    {"/api/v1/tenant/members/" + a.username, ""},
	} {
		method := http.MethodPost
		if name == "remove ana's agent" {
			method = http.MethodDelete
		}

		got, out := s.do(t, method, rt.path, eveTok, rt.body)
		if got != http.StatusNotFound && got != http.StatusForbidden && got != http.StatusBadRequest {
			t.Fatalf("eve, %s: %d %v", name, got, out)
		}
	}

	// ?tenant= on an acting token names nothing: eve's mint lands in her
	// own organization, sponsored by her own seat.
	_, eveOut := s.acting(t, eve, evil)
	out := s.mustDo(t, http.MethodPost, "/api/v1/tenant/invitations?tenant="+s.slug, eveTok, `{"kind":"agent","name_prefix":"bot"}`, http.StatusOK)
	if inv, _ := out["invitation"].(map[string]any); inv["tenant_id"] != claimsOf(t, eveOut)["tenant_id"] || inv["sponsor"] == s.anaUser {
		t.Fatalf("eve's mint naming ana's organization: %v", inv)
	}

	body := fmt.Sprintf(`{"assertion":%q,"tenant":%q}`, assertion.Sign(ed25519.PrivateKey(a.key.priv), a.username, time.Now()), evil)
	if got, _ := s.do(t, http.MethodPost, "/auth/token", "", body); got == http.StatusOK {
		t.Fatal("ana's agent exchanged into eve's organization")
	}

	// And ana's agent still works: nothing eve did touched it.
	s.agentActing(t, a)
}
