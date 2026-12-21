package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/pkg/localdevidp"
)

// ── the fake store's half of the id_token exchange ──────────────────────

func (f *fakeIdentity) JWTBindingsByMaterial(_ context.Context, materials []string) ([]postgres.JWTBinding, error) {
	want := map[string]bool{}
	for _, m := range materials {
		want[m] = true
	}

	var out []postgres.JWTBinding
	for _, a := range f.auths {
		if a.Kind != auth.KindJWTClaims || !want[a.material] {
			continue
		}

		if a.ExpiresAt != nil && time.Now().After(*a.ExpiresAt) {
			continue
		}

		i, _ := f.identityByID(a.IdentityID)
		out = append(out, postgres.JWTBinding{Material: a.material, Disabled: a.DisabledAt != nil, KeyMatch: postgres.KeyMatch{
			Identity: i, Caps: a.Caps, AuthenticatorID: a.ID, MintedInTenantID: a.MintedInTenantID}})
	}

	return out, nil
}

// CreateJWTSeat mirrors the store: the material conflict is checked
// first (the unique index), the first free username is taken (none =
// ErrNoFreeUsername), and the three rows land together.
func (f *fakeIdentity) CreateJWTSeat(ctx context.Context, tenantID string, usernames []string, material, label string, caps []string) error {
	for _, a := range f.auths {
		if a.Kind == auth.KindJWTClaims && a.material == material {
			return postgres.ErrConflict
		}
	}

	name := ""
	for _, n := range usernames {
		if _, taken := f.identities[n]; !taken {
			name = n
			break
		}
	}

	if name == "" {
		return postgres.ErrNoFreeUsername
	}

	id, err := f.CreateIdentity(ctx, name, "person", nil)
	if err != nil {
		return err
	}

	if _, err := f.AddAuthenticator(ctx, id.ID, auth.KindJWTClaims, "", material, "", label, caps, &tenantID, nil, nil); err != nil {
		return err
	}

	_, err = f.AddMembership(ctx, id.ID, tenantID, false, nil)
	return err
}

func (f *fakeIdentity) ActivateJWTSeat(_ context.Context, authenticatorID, identityID, tenantID string) (bool, error) {
	if a, ok := f.auths[authenticatorID]; ok && a.IdentityID == identityID {
		a.DisabledAt = nil
		f.auths[authenticatorID] = a
	}

	for id, m := range f.memberships {
		if m.IdentityID == identityID && m.TenantID == tenantID {
			m.RetiredAt = nil
			f.memberships[id] = m
			return true, nil
		}
	}

	return false, nil
}

func (f *fakeIdentity) DisableJWTMembership(_ context.Context, tenantID, username string, _ ...bool) (bool, error) {
	for id, m := range f.memberships {
		if m.TenantID != tenantID || m.Username != username {
			continue
		}

		now := time.Now()
		if m.RetiredAt == nil {
			m.RetiredAt = &now
		}

		f.memberships[id] = m
		for aid, a := range f.auths {
			if a.IdentityID != m.IdentityID || a.MintedInTenantID == nil || *a.MintedInTenantID != tenantID {
				continue
			}

			if a.Kind == "password" {
				continue
			}

			if a.Kind != auth.KindJWTClaims {
				delete(f.auths, aid)
				continue
			}

			if a.DisabledAt == nil {
				a.DisabledAt = &now
			}

			f.auths[aid] = a
		}

		for hash, e := range f.enroll {
			if e.identityID == m.IdentityID && !e.used && e.mintedInTenantID != nil && *e.mintedInTenantID == tenantID {
				delete(f.enroll, hash)
			}
		}

		return true, nil
	}

	return false, nil
}

// racingSeats is the store a concurrent first login meets: the moment
// this exchange tries to seat the caller, another exchange has just done
// it, so this one's insert conflicts.
type racingSeats struct {
	*fakeIdentity
	raced int
}

func (r *racingSeats) CreateJWTSeat(ctx context.Context, tenantID string, usernames []string, material, label string, caps []string) error {
	r.raced++
	if err := r.fakeIdentity.CreateJWTSeat(ctx, tenantID, usernames, material, label, caps); err != nil {
		return err
	}

	return r.fakeIdentity.CreateJWTSeat(ctx, tenantID, usernames, material, label, caps)
}

// ── the rig ─────────────────────────────────────────────────────────────

// idTokenRig is the identity harness plus the local-development IdP over
// httptest and a validator trusting it — the same pieces a kind cluster
// runs, in process.
type idTokenRig struct {
	ts  *httptest.Server
	ids *fakeIdentity
	srv *api.Server
	idp *localdevidp.IdP
	iss string

	// tokenHook, when set, answers the provider's POST /token in place of
	// the local-development IdP (the code exchange's fake token endpoint,
	// oidccode_test.go).
	tokenHook http.HandlerFunc
}

// rigTrust is the rig's default issuer: tenant from "firm", seat from
// "sub", on an allowlist of demo, other and ghost (which no test creates).
func rigTrust(issuer string) auth.OIDCIssuer {
	return auth.OIDCIssuer{Issuer: issuer, Audience: "statefs", AllowInsecureHTTP: true,
		Tenants: []string{"demo", "other", "ghost"},
		Tenant:  &auth.OIDCRule{Claim: "firm"}, Seat: &auth.OIDCRule{Claim: "sub"}, Extra: []string{"agentid"}}
}

func newIDTokenRig(t *testing.T) *idTokenRig { return newIDTokenRigWith(t, nil) }

func newIDTokenRigWith(t *testing.T, tweak func(*auth.OIDCIssuer)) *idTokenRig {
	t.Helper()
	ts, ids, _, srv := identityHarnessWithConsole(t, "")
	var idp *localdevidp.IdP
	rig := &idTokenRig{}
	idpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rig.tokenHook != nil && r.Method == http.MethodPost && r.URL.Path == "/token" {
			rig.tokenHook(w, r)
			return
		}

		idp.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(idpSrv.Close)
	idp, err := localdevidp.New(idpSrv.URL, "statefs", nil)
	if err != nil {
		t.Fatal(err)
	}

	cfg := rigTrust(idpSrv.URL)
	if tweak != nil {
		tweak(&cfg)
	}

	verifier, err := auth.NewOIDC([]auth.OIDCIssuer{cfg}, auth.WithOIDCLogger(discard()))
	if err != nil {
		t.Fatal(err)
	}

	srv.WithOIDC(verifier)
	for _, slug := range []string{"demo", "other"} {
		if _, err := ids.CreateTenant(context.Background(), slug, slug, nil); err != nil {
			t.Fatal(err)
		}
	}

	rig.ts, rig.ids, rig.srv, rig.idp, rig.iss = ts, ids, srv, idp, idpSrv.URL
	return rig
}

func (r *idTokenRig) mint(t *testing.T, user, firm string, extra map[string]string) string {
	t.Helper()
	tok, err := r.idp.MintUser(user, firm, extra, 0)
	if err != nil {
		t.Fatal(err)
	}

	return tok
}

func (r *idTokenRig) mintSubject(t *testing.T, s localdevidp.Subject, ttl time.Duration) string {
	t.Helper()
	tok, err := r.idp.MintSubject(s, ttl)
	if err != nil {
		t.Fatal(err)
	}

	return tok
}

func idTokenBody(tok string) string {
	b, _ := json.Marshal(map[string]string{"id_token": tok})
	return string(b)
}

func idTokenBodyIn(tok, tenant string) string {
	b, _ := json.Marshal(map[string]string{"id_token": tok, "tenant": tenant})
	return string(b)
}

// bindAs gives a new identity (seated in demo) a jwt_claims binding over
// claims, with caps.
func (r *idTokenRig) bindAs(t *testing.T, username string, claims map[string]string, caps []string) {
	t.Helper()
	ctx := context.Background()
	demo := r.ids.tenants["demo"]
	id, err := r.ids.CreateIdentity(ctx, username, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.ids.AddMembership(ctx, id.ID, demo.ID, false, nil); err != nil {
		t.Fatal(err)
	}

	claims["iss"] = r.iss
	if _, err := r.ids.AddAuthenticator(ctx, id.ID, auth.KindJWTClaims, "", auth.BindingMaterial(claims), "", "test", caps, &demo.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
}

// admin seats a password admin in tenant and answers its acting token.
func (r *idTokenRig) admin(t *testing.T, tenant string) string {
	t.Helper()
	ctx := context.Background()
	name := "boss-" + tenant
	id, err := r.ids.CreateIdentity(ctx, name, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	hash, _ := auth.HashPassword("pw")
	if err := r.ids.SetPassword(ctx, id.ID, hash, r.ids.tenants[tenant].ID, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := r.ids.AddMembership(ctx, id.ID, r.ids.tenants[tenant].ID, true, nil); err != nil {
		t.Fatal(err)
	}

	tok, _ := exchange(t, r.ts, `{"username":"`+name+`","password":"pw"}`, http.StatusOK)
	return tok
}

func (r *idTokenRig) usernamesWithPrefix(prefix string) []string {
	var out []string
	for name := range r.ids.identities {
		if strings.HasPrefix(name, prefix) {
			out = append(out, name)
		}
	}

	sort.Strings(out)
	return out
}

func (r *idTokenRig) jwtBindings() []fakeAuth {
	var out []fakeAuth
	for _, a := range r.ids.auths {
		if a.Kind == auth.KindJWTClaims {
			out = append(out, a)
		}
	}

	return out
}

func claimsOf(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	c, ok := out["claims"].(map[string]any)
	if !ok {
		t.Fatalf("no claims in %v", out)
	}

	return c
}

func capsOf(c map[string]any) string {
	raw, _ := c["caps"].([]any)
	parts := make([]string, 0, len(raw))
	for _, v := range raw {
		s, _ := v.(string)
		parts = append(parts, s)
	}

	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// mustRefuseUniformly asserts the uniform 401 body, which says nothing
// about which rule refused.
func mustRefuseUniformly(t *testing.T, ts *httptest.Server, body string) {
	t.Helper()
	_, out := exchange(t, ts, body, http.StatusUnauthorized)
	if len(out) != 1 || out["error"] != "invalid credentials" {
		t.Fatalf("refusal body = %v, want exactly {error: invalid credentials}", out)
	}
}

// jwtExp reads a compact JWT's exp without verifying it.
func jwtExp(t *testing.T, tok string) int64 {
	t.Helper()
	parts := strings.Split(tok, ".")
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}

	var p struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}

	return p.Exp
}

// ── the exchange ────────────────────────────────────────────────────────

func TestIDTokenSeatsOnFirstSightOnceAndReuses(t *testing.T) {
	r := newIDTokenRig(t)
	tok := r.mint(t, "alice", "demo", nil)

	_, first := exchange(t, r.ts, idTokenBody(tok), http.StatusOK)
	c := claimsOf(t, first)
	if c["sub"] != "demo.alice" || c["tenant"] != "demo" || c["is_admin"] != false || c["kind"] != "person" {
		t.Fatalf("claims = %v", c)
	}

	if got := capsOf(c); got != "own,read,write" {
		t.Fatalf("caps = %s, want own,read,write", got)
	}

	// The second exchange (a fresh token, same caller) reuses the seat.
	_, second := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	if claimsOf(t, second)["identity"] != c["identity"] {
		t.Fatalf("second exchange landed on another identity: %v vs %v", claimsOf(t, second)["identity"], c["identity"])
	}

	if names := r.usernamesWithPrefix("demo.alice"); len(names) != 1 {
		t.Fatalf("identities = %v, want exactly one", names)
	}

	// One binding, the default material, minted in demo, no ceiling of its
	// own; the session log records the new kind.
	bindings := r.jwtBindings()
	want := auth.BindingMaterial(map[string]string{"iss": r.iss, "seat": "alice", "tenant": "demo"})
	if len(bindings) != 1 || bindings[0].material != want || *bindings[0].MintedInTenantID != r.ids.tenants["demo"].ID ||
		strings.Join(bindings[0].Caps, ",") != "read,write,own,manage" {
		t.Fatalf("bindings = %+v, want one with %s", bindings, want)
	}

	last := r.ids.sessions[len(r.ids.sessions)-1]
	if last.Kind != api.KindJWTClaims || last.AuthenticatorID == nil || *last.AuthenticatorID != bindings[0].ID {
		t.Fatalf("session = %+v", last)
	}
}

// A tenant the issuer may name but that does not exist here is refused,
// with the uniform body, and creates nothing (tenants are never created).
func TestIDTokenUnknownTenantRefusesAndCreatesNothing(t *testing.T) {
	r := newIDTokenRig(t)
	before := len(r.ids.identities)
	mustRefuseUniformly(t, r.ts, idTokenBody(r.mint(t, "alice", "ghost", nil)))
	mustRefuseUniformly(t, r.ts, idTokenBody(r.mint(t, "alice", "nosuch", nil))) // not even on the allowlist
	if len(r.ids.identities) != before || len(r.ids.tenants) != 3 {
		t.Fatalf("an unknown tenant created state: %d identities, %d tenants", len(r.ids.identities), len(r.ids.tenants))
	}
}

func TestIDTokenNeverSeatsTheClusterTenant(t *testing.T) {
	r := newIDTokenRig(t)
	before := len(r.ids.identities)
	mustRefuseUniformly(t, r.ts, idTokenBody(r.mint(t, "alice", postgres.ClusterTenantSlug, nil)))
	mustRefuseUniformly(t, r.ts, idTokenBodyIn(r.mint(t, "alice", "demo", nil), postgres.ClusterTenantSlug))
	if len(r.ids.identities) != before {
		t.Fatal("an id_token naming _cluster was seated")
	}
}

func TestIDTokenMostSpecificBindingWins(t *testing.T) {
	r := newIDTokenRig(t)
	// alice's agent a1 is bound to its own identity with read only.
	r.bindAs(t, "alice-agent-a1", map[string]string{"seat": "alice", "tenant": "demo", "agentid": "a1"}, []string{auth.CapRead})

	_, out := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", map[string]string{"agentid": "a1"})), http.StatusOK)
	if c := claimsOf(t, out); c["sub"] != "alice-agent-a1" || capsOf(c) != "read" {
		t.Fatalf("agent token: %v", c)
	}

	// Without the agent claim the four-claim binding does not apply:
	// alice herself is seated on first sight.
	_, out = exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	if c := claimsOf(t, out); c["sub"] != "demo.alice" {
		t.Fatalf("plain token: %v", c)
	}

	// And once both exist, the agent token still picks the four-claim one.
	_, out = exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", map[string]string{"agentid": "a1"})), http.StatusOK)
	if c := claimsOf(t, out); c["sub"] != "alice-agent-a1" {
		t.Fatalf("agent token after alice's seat: %v", c)
	}

	// Another agent id is not a1's binding.
	_, out = exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", map[string]string{"agentid": "a2"})), http.StatusOK)
	if c := claimsOf(t, out); c["sub"] != "demo.alice" {
		t.Fatalf("agent a2: %v", c)
	}
}

func TestIDTokenTieRefuses(t *testing.T) {
	r := newIDTokenRig(t)
	r.bindAs(t, "by-seat", map[string]string{"seat": "alice", "agentid": "a1"}, auth.DefaultCaps)
	r.bindAs(t, "by-tenant", map[string]string{"tenant": "demo", "agentid": "a1"}, auth.DefaultCaps)
	before := len(r.ids.identities)

	mustRefuseUniformly(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", map[string]string{"agentid": "a1"})))
	if len(r.ids.identities) != before {
		t.Fatal("a tie seated somebody")
	}
}

func TestIDTokenConcurrentFirstSightSeatsOnce(t *testing.T) {
	r := newIDTokenRig(t)
	racing := &racingSeats{fakeIdentity: r.ids}
	r.srv.WithIdentity(racing, nil, 0) // the same server; only the store changes

	_, out := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	if racing.raced != 1 {
		t.Fatalf("seat attempts = %d", racing.raced)
	}

	if names := r.usernamesWithPrefix("demo.alice"); len(names) != 1 || claimsOf(t, out)["sub"] != "demo.alice" {
		t.Fatalf("identities = %v, claims = %v", names, claimsOf(t, out))
	}
}

func TestIDTokenRefusalsAreUniform(t *testing.T) {
	r := newIDTokenRig(t)
	expired, _ := r.idp.MintExpired("alice", "demo")
	wrongAud, _ := r.idp.MintWrongAudience("alice", "demo")
	wrongIss, _ := r.idp.MintWrongIssuer("alice", "demo")
	unknownKid, _ := r.idp.MintUnknownKid("alice", "demo")
	none, _ := r.idp.MintAlgNone("alice", "demo")
	hs, _ := r.idp.MintHS256("alice", "demo", []byte("secret"))
	tampered, _ := r.idp.Tamper(r.mint(t, "alice", "demo", nil), "mallory")
	for _, tok := range []string{expired, wrongAud, wrongIss, unknownKid, none, hs, tampered, "not-a-jwt"} {
		mustRefuseUniformly(t, r.ts, idTokenBody(tok))
	}

	if names := r.usernamesWithPrefix("demo."); len(names) != 0 {
		t.Fatalf("a refused token seated %v", names)
	}
}

func TestIDTokenWithoutTrustedIssuersRefuses(t *testing.T) {
	r := newIDTokenRig(t)
	r.srv.WithOIDC(nil)
	mustRefuseUniformly(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)))
}

// Finding 7: the body cap fits the validator's 16 KiB token cap, so an
// oversized-but-legal token reaches the validator (and its uniform 401)
// rather than a 400 from the decoder.
func TestIDTokenBodyCapFitsTheTokenCap(t *testing.T) {
	r := newIDTokenRig(t)
	big := r.mint(t, "alice", "demo", map[string]string{"agentid": strings.Repeat("x", 9<<10)})
	if len(big) <= 8<<10 || len(big) > auth.OIDCMaxTokenLen {
		t.Fatalf("token length %d is not between the old cap and the token cap", len(big))
	}

	_, out := exchange(t, r.ts, idTokenBody(big), http.StatusOK) // agentid is dropped (too long), alice is seated
	if claimsOf(t, out)["sub"] != "demo.alice" {
		t.Fatalf("%v", out)
	}
}

// ── several tenants and the hard bound ──────────────────────────────────

func scopedRig(t *testing.T) *idTokenRig {
	return newIDTokenRigWith(t, func(c *auth.OIDCIssuer) {
		c.Tenant, c.Seat = nil, nil
		c.Scopes = &auth.OIDCRule{Claim: "scope", Pattern: "statefs:{tenant}:{seat}:active"}
		c.Caps = &auth.OIDCRule{Claim: "scope", Pattern: "statefs:{tenant}:cap:{cap}"}
	})
}

func TestIDTokenSeveralTenantsOneSeatEach(t *testing.T) {
	r := scopedRig(t)
	tok := r.mintSubject(t, localdevidp.Subject{User: "ignored", Scope: "openid statefs:demo:u-1:active statefs:other:u-1:active statefs:other:cap:read"}, 0)

	_, out := exchange(t, r.ts, idTokenBody(tok), http.StatusBadRequest)
	got, _ := out["memberships"].([]any)
	if out["error"] != "choose a tenant" || len(got) != 2 || got[0] != "demo" || got[1] != "other" {
		t.Fatalf("no choice: %v", out)
	}

	if len(r.usernamesWithPrefix("demo.")) != 0 {
		t.Fatal("asking to choose seated somebody")
	}

	_, inDemo := exchange(t, r.ts, idTokenBodyIn(tok, "demo"), http.StatusOK)
	_, inOther := exchange(t, r.ts, idTokenBodyIn(tok, "other"), http.StatusOK)
	d, o := claimsOf(t, inDemo), claimsOf(t, inOther)
	if d["sub"] != "demo.u-1" || o["sub"] != "other.u-1" || d["identity"] == o["identity"] {
		t.Fatalf("one seat per tenant: %v / %v", d, o)
	}

	if capsOf(d) != "own,read,write" || capsOf(o) != "read" {
		t.Fatalf("caps stay in their own tenant: demo %s, other %s", capsOf(d), capsOf(o))
	}
}

// A token whose scope lacks the ":active" item for a tenant has no seat
// there: that is how the provider turns a seat off.
func TestIDTokenInactiveScopeHasNoSeat(t *testing.T) {
	r := scopedRig(t)
	on := r.mintSubject(t, localdevidp.Subject{User: "x", Scope: "statefs:demo:u-1:active"}, 0)
	_, out := exchange(t, r.ts, idTokenBody(on), http.StatusOK)
	identity := claimsOf(t, out)["identity"]

	off := r.mintSubject(t, localdevidp.Subject{User: "x", Scope: "statefs:demo:u-1:suspended"}, 0)
	mustRefuseUniformly(t, r.ts, idTokenBody(off))

	// Issued again, the same identity comes back.
	_, out = exchange(t, r.ts, idTokenBody(on), http.StatusOK)
	if claimsOf(t, out)["identity"] != identity {
		t.Fatalf("re-activated onto another identity: %v", claimsOf(t, out))
	}
}

// The hard bound: a token acts only in a tenant its own
// mapping produced, even where its identity happens to be seated too.
func TestIDTokenHardBound(t *testing.T) {
	r := newIDTokenRig(t)
	_, out := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	identityID, _ := claimsOf(t, out)["identity"].(string)
	if _, err := r.ids.AddMembership(context.Background(), identityID, r.ids.tenants["other"].ID, false, nil); err != nil {
		t.Fatal(err)
	}

	// Without a choice the token's own tenant is the only one it may pick.
	_, out = exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	if claimsOf(t, out)["tenant"] != "demo" {
		t.Fatalf("default seat: %v", claimsOf(t, out))
	}

	// Asking for the other seat its identity holds is the uniform refusal.
	mustRefuseUniformly(t, r.ts, idTokenBodyIn(r.mint(t, "alice", "demo", nil), "other"))

	// An operator binding that pins no tenant cannot carry a token across
	// either: bob's binding names only the seat, his identity sits in demo
	// AND other, and a token for demo stays in demo.
	r.bindAs(t, "bob-everywhere", map[string]string{"seat": "bob"}, auth.DefaultCaps)
	bob := r.ids.identities["bob-everywhere"]
	if _, err := r.ids.AddMembership(context.Background(), bob.ID, r.ids.tenants["other"].ID, false, nil); err != nil {
		t.Fatal(err)
	}

	mustRefuseUniformly(t, r.ts, idTokenBodyIn(r.mint(t, "bob", "demo", nil), "other"))
	_, out = exchange(t, r.ts, idTokenBody(r.mint(t, "bob", "demo", nil)), http.StatusOK)
	if c := claimsOf(t, out); c["sub"] != "bob-everywhere" || c["tenant"] != "demo" {
		t.Fatalf("bob: %v", c)
	}
}

// TestIDTokenBindingActsOnlyWhereItWasMade: a binding made in one tenant
// takes no token into another, even where the token's mapping names the
// other tenant and the identity has a seat there.
func TestIDTokenBindingActsOnlyWhereItWasMade(t *testing.T) {
	r := newIDTokenRig(t)
	r.bindAs(t, "bob-bound", map[string]string{"seat": "bob"}, auth.DefaultCaps)
	bob := r.ids.identities["bob-bound"]
	if _, err := r.ids.AddMembership(context.Background(), bob.ID, r.ids.tenants["other"].ID, false, nil); err != nil {
		t.Fatal(err)
	}

	_, out := exchange(t, r.ts, idTokenBody(r.mint(t, "bob", "demo", nil)), http.StatusOK)
	if c := claimsOf(t, out); c["sub"] != "bob-bound" || c["tenant"] != "demo" {
		t.Fatalf("where the binding was made: %v", c)
	}

	mustRefuseUniformly(t, r.ts, idTokenBody(r.mint(t, "bob", "other", nil)))
}

// ── removal is a disable ─────────────────────────────────

func TestIDTokenRemovedMemberComesBackAsTheSameIdentity(t *testing.T) {
	r := newIDTokenRig(t)
	boss := r.admin(t, "demo")
	_, out := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	first := claimsOf(t, out)
	r.ids.grants[first["membership"].(string)+"|ns-a"] = "write"

	resp := call(t, r.ts, http.MethodDelete, "/api/v1/tenant/members/demo.alice", boss, "")
	var removed map[string]any
	decode(t, resp, &removed)
	if resp.StatusCode != http.StatusOK || removed["disabled"] != true {
		t.Fatalf("remove: %d %v", resp.StatusCode, removed)
	}

	m := r.ids.memberships[first["membership"].(string)]
	if m.RetiredAt == nil || len(r.jwtBindings()) != 1 || r.jwtBindings()[0].DisabledAt == nil {
		t.Fatalf("not a disable: membership %+v, bindings %+v", m, r.jwtBindings())
	}

	// The next valid token re-activates the same identity AND membership,
	// grants intact; no demo.alice-2, no hashed sibling.
	_, out = exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	again := claimsOf(t, out)
	if again["identity"] != first["identity"] || again["membership"] != first["membership"] || again["sub"] != "demo.alice" {
		t.Fatalf("came back as %v, was %v", again, first)
	}

	if names := r.usernamesWithPrefix("demo.alice"); len(names) != 1 || r.ids.grants[first["membership"].(string)+"|ns-a"] != "write" {
		t.Fatalf("identities %v, grant %q", names, r.ids.grants[first["membership"].(string)+"|ns-a"])
	}

	if m := r.ids.memberships[first["membership"].(string)]; m.RetiredAt != nil || r.jwtBindings()[0].DisabledAt != nil {
		t.Fatalf("not re-activated: %+v %+v", m, r.jwtBindings()[0])
	}
}

func TestIDTokenDeletedBindingComesBackAsTheSameIdentity(t *testing.T) {
	r := newIDTokenRig(t)
	acting, out := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	first := claimsOf(t, out)
	b := r.jwtBindings()[0]

	resp := call(t, r.ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+b.ID, acting, "")
	if resp.StatusCode != http.StatusOK || len(r.jwtBindings()) != 1 || r.jwtBindings()[0].DisabledAt == nil {
		t.Fatalf("delete: %d, bindings %+v", resp.StatusCode, r.jwtBindings())
	}

	_, out = exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	if again := claimsOf(t, out); again["identity"] != first["identity"] || again["sub"] != "demo.alice" {
		t.Fatalf("came back as %v, was %v", again, first)
	}

	if len(r.jwtBindings()) != 1 || r.jwtBindings()[0].DisabledAt != nil {
		t.Fatalf("bindings %+v", r.jwtBindings())
	}
}

// ── caps ───────────────────────────────────────────────────────────────

func TestIDTokenManageOnlyFromAnExplicitCapsRule(t *testing.T) {
	// No caps rule: a groups claim saying manage changes nothing.
	r := newIDTokenRig(t)
	tok := r.mintSubject(t, localdevidp.Subject{User: "alice", Firm: "demo", Groups: []string{"statefs-manage"}}, 0)
	_, out := exchange(t, r.ts, idTokenBody(tok), http.StatusOK)
	if got := capsOf(claimsOf(t, out)); got != "own,read,write" {
		t.Fatalf("default caps = %s", got)
	}

	// With the rule, manage comes through (and only what the rule produced).
	r = newIDTokenRigWith(t, func(c *auth.OIDCIssuer) {
		c.Caps = &auth.OIDCRule{Claim: "groups", Prefix: "statefs-", Default: []string{"read"}}
	})
	tok = r.mintSubject(t, localdevidp.Subject{User: "alice", Firm: "demo", Groups: []string{"statefs-manage", "statefs-read", "eng"}}, 0)
	_, out = exchange(t, r.ts, idTokenBody(tok), http.StatusOK)
	if got := capsOf(claimsOf(t, out)); got != "manage,read" {
		t.Fatalf("ruled caps = %s", got)
	}

	// The rule's default applies when the claim yields nothing usable.
	tok = r.mintSubject(t, localdevidp.Subject{User: "bob", Firm: "demo", Groups: []string{"eng"}}, 0)
	_, out = exchange(t, r.ts, idTokenBody(tok), http.StatusOK)
	if got := capsOf(claimsOf(t, out)); got != "read" {
		t.Fatalf("default of the rule = %s", got)
	}

	// An operator binding narrows: the token's manage is not the binding's.
	r.bindAs(t, "carol-ro", map[string]string{"seat": "carol", "tenant": "demo"}, []string{auth.CapRead})
	tok = r.mintSubject(t, localdevidp.Subject{User: "carol", Firm: "demo", Groups: []string{"statefs-manage", "statefs-read"}}, 0)
	_, out = exchange(t, r.ts, idTokenBody(tok), http.StatusOK)
	if c := claimsOf(t, out); c["sub"] != "carol-ro" || capsOf(c) != "read" {
		t.Fatalf("narrowed: %v", c)
	}

	// Nothing shared at all is a refusal, not a capless token.
	tok = r.mintSubject(t, localdevidp.Subject{User: "carol", Firm: "demo", Groups: []string{"statefs-write"}}, 0)
	mustRefuseUniformly(t, r.ts, idTokenBody(tok))
}

// ── no durable keys ────────────────

func refusedWith(t *testing.T, name, code string, resp *http.Response) {
	t.Helper()
	var out map[string]any
	decode(t, resp, &out)
	if resp.StatusCode != http.StatusForbidden || out["code"] != code {
		t.Fatalf("%s: %d %v, want 403 %s", name, resp.StatusCode, out, code)
	}
}

// The target check: nobody, not even a password admin, hands a seat its
// identity provider decides a durable credential.
func TestIDTokenSeatHoldsNoDurableCredential(t *testing.T) {
	r := newIDTokenRig(t)
	exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	boss := r.admin(t, "demo")
	before := len(r.ids.auths)

	refusedWith(t, "admin's api key for her", "identity_provider_only",
		call(t, r.ts, http.MethodPost, "/api/v1/tenant/authenticators", boss, `{"username":"demo.alice","kind":"api_key","label":"x"}`))
	refusedWith(t, "admin's public key for her", "identity_provider_only",
		call(t, r.ts, http.MethodPost, "/api/v1/tenant/authenticators", boss,
			`{"username":"demo.alice","kind":"public_key","public_key":"`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`","label":"x"}`))
	refusedWith(t, "admin's password for her", "identity_provider_only",
		call(t, r.ts, http.MethodPost, "/api/v1/tenant/members/demo.alice/password", boss, `{"password":"pw"}`))
	refusedWith(t, "enrollment token for her", "identity_provider_only",
		call(t, r.ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", boss, `{"username":"demo.alice"}`))
	if len(r.ids.auths) != before || len(r.ids.enroll) != 0 {
		t.Fatalf("a durable credential was stored: %d -> %d authenticators, %d enrollment tokens", before, len(r.ids.auths), len(r.ids.enroll))
	}

	// The rule is about the identity, not the route: the password admin
	// still mints a key for itself.
	if resp := call(t, r.ts, http.MethodPost, "/api/v1/tenant/authenticators", boss, `{"kind":"api_key","label":"mine"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("an ordinary identity's key: %d", resp.StatusCode)
	}
}

// The session check: an acting token minted from an id_token mints no
// durable credential for ANYBODY, even as a tenant admin with manage —
// a service key or a new member's password would keep the tenant's
// namespaces reachable after the provider stops issuing. A password
// session of the same admin still can.
func TestIDTokenSessionMintsNoDurableCredentialForAnybody(t *testing.T) {
	r := newIDTokenRigWith(t, func(c *auth.OIDCIssuer) { c.Caps = &auth.OIDCRule{Claim: "groups", Prefix: "statefs-"} })
	adminGroups := []string{"statefs-read", "statefs-write", "statefs-own", "statefs-manage"}
	mintAdmin := func() string {
		return r.mintSubject(t, localdevidp.Subject{User: "alice", Firm: "demo", Groups: adminGroups}, 0)
	}

	_, out := exchange(t, r.ts, idTokenBody(mintAdmin()), http.StatusOK)
	m := r.ids.memberships[claimsOf(t, out)["membership"].(string)]
	m.IsAdmin = true // an operator made the provider's seat a tenant admin
	r.ids.memberships[m.ID] = m
	acting, out := exchange(t, r.ts, idTokenBody(mintAdmin()), http.StatusOK)
	if c := claimsOf(t, out); c["is_admin"] != true || capsOf(c) != "manage,own,read,write" || c["via"] != auth.ViaIDToken {
		t.Fatalf("admin session claims: %v", c)
	}

	// It may still seat a member that carries no credential (a service);
	// pat, a person, needs a password, so a password admin seats her.
	// A MAPPED seat in an operator tenant keeps ordinary seating (a later
	// review narrowed the <tenant>.<name> rule to self-service
	// tenants and account sessions): the name is the one asked for.
	resp := call(t, r.ts, http.MethodPost, "/api/v1/tenant/members", acting, `{"username":"svc","kind":"service"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seat a service: %d", resp.StatusCode)
	}

	var seated struct {
		Username string `json:"username"`
		Prefixed bool   `json:"prefixed"`
	}
	decode(t, resp, &seated)
	if seated.Username != "svc" || seated.Prefixed {
		t.Fatalf("a mapped admin's seating was renamed: %+v", seated)
	}

	if resp := call(t, r.ts, http.MethodPost, "/api/v1/tenant/members", r.admin(t, "demo"), `{"username":"pat","password":"pat-pw"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat pat: %d", resp.StatusCode)
	}

	before, enrolls, invites := len(r.ids.auths), len(r.ids.enroll), len(r.ids.invites)
	pub := base64.StdEncoding.EncodeToString(make([]byte, 32))
	routes := []struct{ name, method, path, body string }{
		{"own api key", http.MethodPost, "/api/v1/tenant/authenticators", `{"kind":"api_key","label":"x"}`},
		{"service api key", http.MethodPost, "/api/v1/tenant/authenticators", `{"username":"svc","kind":"api_key","label":"x"}`},
		{"service public key", http.MethodPost, "/api/v1/tenant/authenticators", `{"username":"svc","kind":"public_key","public_key":"` + pub + `","label":"x"}`},
		{"own password", http.MethodPost, "/api/v1/tenant/members/demo.alice/password", `{"password":"pw"}`},
		{"member password", http.MethodPost, "/api/v1/tenant/members/pat/password", `{"password":"pw"}`},
		{"enrollment token", http.MethodPost, "/api/v1/tenant/enroll-tokens", `{"username":"svc"}`},
		{"invitation", http.MethodPost, "/api/v1/tenant/invitations", `{"kind":"agent"}`},
		{"member with a password", http.MethodPost, "/api/v1/tenant/members", `{"username":"newbie","password":"pw"}`},
	}
	for _, rt := range routes {
		refusedWith(t, rt.name, "identity_provider_session", call(t, r.ts, rt.method, rt.path, acting, rt.body))
	}

	if len(r.ids.auths) != before || len(r.ids.enroll) != enrolls || len(r.ids.invites) != invites {
		t.Fatal("an id_token session stored a durable credential")
	}

	if _, made := r.ids.identities["newbie"]; made {
		t.Fatal("the refused member was created anyway")
	}

	// The same admin, signed in with a password instead, mints them all.
	hash, _ := auth.HashPassword("alice-pw")
	if err := r.ids.SetPassword(context.Background(), m.IdentityID, hash, m.TenantID, nil); err != nil {
		t.Fatal(err)
	}

	pw, out := exchange(t, r.ts, `{"username":"demo.alice","password":"alice-pw"}`, http.StatusOK)
	if claimsOf(t, out)["via"] != nil {
		t.Fatalf("a password session carries via: %v", claimsOf(t, out))
	}

	for _, rt := range routes {
		if rt.name == "own password" { // a password session resets its own through the same route
			continue
		}

		if resp := call(t, r.ts, rt.method, rt.path, pw, rt.body); resp.StatusCode != http.StatusOK {
			t.Fatalf("password session, %s: %d", rt.name, resp.StatusCode)
		}
	}
}

// ── "if the IdP doesn't issue a token, the seat cannot continue" ───────

func TestIDTokenActingTokenNeverOutlivesTheIDToken(t *testing.T) {
	r := newIDTokenRig(t)
	idToken := r.mintSubject(t, localdevidp.Subject{User: "alice", Firm: "demo"}, 2*time.Minute)
	acting, out := exchange(t, r.ts, idTokenBody(idToken), http.StatusOK)
	expiresIn, _ := out["expires_in"].(float64)
	if expiresIn < 118 || expiresIn > 120 {
		t.Fatalf("expires_in = %v, want about 120 (not ActingTokenTTL)", expiresIn)
	}

	if jwtExp(t, acting) > jwtExp(t, idToken) {
		t.Fatalf("acting exp %d is past the id_token's %d", jwtExp(t, acting), jwtExp(t, idToken))
	}

	// A long-lived id_token still yields ActingTokenTTL, never more.
	_, out = exchange(t, r.ts, idTokenBody(r.mintSubject(t, localdevidp.Subject{User: "alice", Firm: "demo"}, 24*time.Hour)), http.StatusOK)
	if out["expires_in"] != float64(api.ActingTokenTTL/time.Second) {
		t.Fatalf("expires_in = %v", out["expires_in"])
	}

	// A data-plane ticket minted with the short acting token ends with it,
	// not ticketTTL (5 min) later.
	r.ids.owners["ns-ttl"] = [2]string{r.ids.tenants["demo"].ID, ""}
	resp := call(t, r.ts, http.MethodGet, "/auth/ticket?ns=ns-ttl", acting, "")
	var tk struct {
		Exp int64 `json:"exp"`
	}
	decode(t, resp, &tk)
	if resp.StatusCode != http.StatusOK || tk.Exp == 0 || tk.Exp > jwtExp(t, acting) {
		t.Fatalf("ticket: %d exp %d, acting exp %d", resp.StatusCode, tk.Exp, jwtExp(t, acting))
	}
}

// There is no renewal without a fresh id_token: an acting token is no
// authenticator at /auth/token, and an id_token never acts for another.
func TestIDTokenNoRenewalWithoutAnIDToken(t *testing.T) {
	r := newIDTokenRig(t)
	acting, _ := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)

	resp := call(t, r.ts, http.MethodPost, "/auth/token", acting, `{}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a bearer alone renewed: %d", resp.StatusCode)
	}

	resp = call(t, r.ts, http.MethodPost, "/auth/token", acting, `{"tenant":"demo"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a bearer and a tenant renewed: %d", resp.StatusCode)
	}

	// The acting token presented AS an id_token: not from a trusted issuer.
	mustRefuseUniformly(t, r.ts, idTokenBody(acting))
	for _, body := range []string{`{"api_key":"` + acting + `"}`, `{"assertion":"` + acting + `"}`} {
		if resp := call(t, r.ts, http.MethodPost, "/auth/token", "", body); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: %d", body, resp.StatusCode)
		}
	}

	b, _ := json.Marshal(map[string]string{"id_token": r.mint(t, "alice", "demo", nil), "act_as": "someone"})
	_, out := exchange(t, r.ts, string(b), http.StatusBadRequest)
	if out["error"] != "act_as requires the application's own signed assertion" {
		t.Fatalf("act_as: %v", out)
	}
}

// ── usernames (finding 6) ──────────────────────────────────────────────

// A plain name taken by an identity that is not this binding's moves the
// seat to the hashed name; both squatted, a random name still seats the
// caller (second review item 5); the store running out of names refuses
// uniformly (no 500, no -2).
func TestIDTokenUsernameCollisionAndExhaustion(t *testing.T) {
	r := newIDTokenRig(t)
	if _, err := r.ids.CreateIdentity(context.Background(), "demo.alice", "person", nil); err != nil {
		t.Fatal(err)
	}

	_, out := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	sub, _ := claimsOf(t, out)["sub"].(string)
	material := auth.BindingMaterial(map[string]string{"iss": r.iss, "seat": "alice", "tenant": "demo"})
	if derived := api.JWTSeatUsernames("demo", "alice", material); sub != derived[1] {
		t.Fatalf("hashed name = %q, want %q", sub, derived[1])
	}

	// Both predictable names for bob squatted: seated under a random one.
	material = auth.BindingMaterial(map[string]string{"iss": r.iss, "seat": "bob", "tenant": "demo"})
	derived := api.JWTSeatUsernames("demo", "bob", material)
	for _, name := range derived {
		if _, err := r.ids.CreateIdentity(context.Background(), name, "person", nil); err != nil {
			t.Fatal(err)
		}
	}

	_, out = exchange(t, r.ts, idTokenBody(r.mint(t, "bob", "demo", nil)), http.StatusOK)
	sub, _ = claimsOf(t, out)["sub"].(string)
	if !strings.HasPrefix(sub, "demo.bob-") || len(sub) != len("demo.bob-")+12 || sub == derived[0] || sub == derived[1] {
		t.Fatalf("random name = %q (derived %v)", sub, derived)
	}

	// And a second exchange for bob reuses that seat, by its binding.
	_, again := exchange(t, r.ts, idTokenBody(r.mint(t, "bob", "demo", nil)), http.StatusOK)
	if claimsOf(t, again)["sub"] != sub {
		t.Fatalf("bob came back as %v", claimsOf(t, again)["sub"])
	}

	// Out of names entirely is the uniform refusal, with nothing created.
	r.srv.WithIdentity(noFreeNames{r.ids}, nil, 0)
	before := len(r.ids.identities)
	mustRefuseUniformly(t, r.ts, idTokenBody(r.mint(t, "carol", "demo", nil)))
	if len(r.ids.identities) != before {
		t.Fatal("exhaustion created state")
	}
}

// noFreeNames is a store on which every username is taken.
type noFreeNames struct{ *fakeIdentity }

func (noFreeNames) CreateJWTSeat(context.Context, string, []string, string, string, []string) error {
	return postgres.ErrNoFreeUsername
}

// Second review item 3: a token past its exp but inside the validator's
// leeway seats nobody and re-activates nothing.
func TestIDTokenInsideTheLeewayTouchesNothing(t *testing.T) {
	r := newIDTokenRig(t)
	stale := func(user string) string {
		tok, err := r.idp.Token(localdevidp.Spec{Claims: r.idp.SubjectClaims(localdevidp.Subject{User: user, Firm: "demo"}), TTL: -10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}

		return tok
	}

	before := len(r.ids.identities)
	mustRefuseUniformly(t, r.ts, idTokenBody(stale("newcomer")))
	if len(r.ids.identities) != before || len(r.jwtBindings()) != 0 {
		t.Fatal("a token inside the leeway seated somebody")
	}

	// A disabled seat stays disabled.
	boss := r.admin(t, "demo")
	_, out := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", "demo", nil)), http.StatusOK)
	membership := claimsOf(t, out)["membership"].(string)
	if resp := call(t, r.ts, http.MethodDelete, "/api/v1/tenant/members/demo.alice", boss, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("remove: %d", resp.StatusCode)
	}

	mustRefuseUniformly(t, r.ts, idTokenBody(stale("alice")))
	if r.jwtBindings()[0].DisabledAt == nil || r.ids.memberships[membership].RetiredAt == nil {
		t.Fatal("a token inside the leeway re-activated the seat")
	}
}

// End to end: the local-development IdP's discovery, JWKS and POST
// /token (over HTTP, as a developer would call it) through the real
// validator into /auth/token, and the acting token it answers then works
// on the tenant plane as an ordinary, non-admin member.
func TestIDTokenEndToEndThroughTheLocalDevIdP(t *testing.T) {
	r := newIDTokenRigWith(t, func(c *auth.OIDCIssuer) {
		c.Tenant = &auth.OIDCRule{Claim: "scope", Prefix: "statefs:tenant:"}
	})
	r.idp.AllowMint = true // this test drives the mint form, off unless asked for
	resp, err := http.PostForm(r.iss+"/token", url.Values{"user": {"carol"}, "scope": {"openid statefs:tenant:demo"}})
	if err != nil {
		t.Fatal(err)
	}

	var minted struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&minted); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("idp /token: %d %v", resp.StatusCode, err)
	}

	resp.Body.Close()
	acting, out := exchange(t, r.ts, idTokenBody(minted.IDToken), http.StatusOK)
	if acting == "" || out["tenant"] != "demo" || claimsOf(t, out)["sub"] != "demo.carol" {
		t.Fatalf("exchange: %v", out)
	}

	list := call(t, r.ts, http.MethodGet, "/api/v1/tenant/authenticators", acting, "")
	var got struct {
		Authenticators []postgres.Authenticator `json:"authenticators"`
	}
	decode(t, list, &got)
	if list.StatusCode != http.StatusOK || len(got.Authenticators) != 1 || got.Authenticators[0].Kind != api.KindJWTClaims {
		t.Fatalf("own authenticators: %d %+v", list.StatusCode, got)
	}

	if resp := call(t, r.ts, http.MethodPost, "/api/v1/tenant/members", acting, `{"username":"eve","password":"x"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a seat on first sight is not an admin: %d", resp.StatusCode)
	}
}

// The exchange over the real store: seat on first sight, reuse, the
// session log's kind, a tie between two operator-made bindings, and the
// disable/re-activate round trip. Needs TEST_PG_DSN (skips without it).
func TestIDTokenExchangeAgainstPostgres(t *testing.T) {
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
	firm := "idt-" + run
	r := newIDTokenRigWith(t, func(c *auth.OIDCIssuer) { c.Tenants = []string{firm} })
	r.srv.WithIdentity(store, nil, 0)
	tenant, err := store.CreateTenant(ctx, firm, firm, nil)
	if err != nil {
		t.Fatal(err)
	}

	_, first := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", firm, nil)), http.StatusOK)
	_, second := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", firm, nil)), http.StatusOK)
	c1, c2 := claimsOf(t, first), claimsOf(t, second)
	if c1["sub"] != firm+".alice" || c1["identity"] != c2["identity"] || capsOf(c1) != "own,read,write" || c1["is_admin"] != false {
		t.Fatalf("first %v / second %v", c1, c2)
	}

	sessions, err := store.LiveSessions(ctx, tenant.ID, "", 10, 0)
	if err != nil || len(sessions) != 2 || sessions[0].Kind != api.KindJWTClaims {
		t.Fatalf("sessions = %+v, %v", sessions, err)
	}

	// Removal is a disable; the next token re-activates the same seat.
	if ok, err := store.DisableJWTMembership(ctx, tenant.ID, firm+".alice"); err != nil || !ok {
		t.Fatalf("disable: %v %v", ok, err)
	}

	if ms, _ := store.MembershipsOf(ctx, c1["identity"].(string)); len(ms) != 0 {
		t.Fatalf("still live after the disable: %+v", ms)
	}

	_, third := exchange(t, r.ts, idTokenBody(r.mint(t, "alice", firm, nil)), http.StatusOK)
	if c3 := claimsOf(t, third); c3["identity"] != c1["identity"] || c3["membership"] != c1["membership"] {
		t.Fatalf("re-activated as %v, was %v", c3, c1)
	}

	// Two operator-made bindings that each pin three claims tie for bob.
	for _, claims := range []map[string]string{{"seat": "bob", "agentid": "b1"}, {"tenant": firm, "agentid": "b1"}} {
		claims["iss"] = r.iss
		id, err := store.CreateIdentity(ctx, "idt-"+run+"-"+claims["seat"]+claims["tenant"], "agent", nil)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := store.AddMembership(ctx, id.ID, tenant.ID, false, nil); err != nil {
			t.Fatal(err)
		}

		if _, err := store.AddAuthenticator(ctx, id.ID, auth.KindJWTClaims, "", auth.BindingMaterial(claims), "", "op", auth.DefaultCaps, &tenant.ID, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	mustRefuseUniformly(t, r.ts, idTokenBody(r.mint(t, "bob", firm, map[string]string{"agentid": "b1"})))
}
