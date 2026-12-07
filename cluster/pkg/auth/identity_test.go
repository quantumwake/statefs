package auth

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/assertion"
)

// TestClaimsRoundTrip: the acting identity projects into claims and
// back; scoping claims are exactly the tenant wall.
func TestClaimsRoundTrip(t *testing.T) {
	id := Identity{IdentityID: "i1", Username: "alice", Kind: "person", TenantID: "t1", TenantSlug: "acme", MembershipID: "m1", IsAdmin: true, Caps: AllCaps}
	claims := id.Claims()

	back, ok := IdentityFromClaims(claims)
	if !ok || !reflect.DeepEqual(back, id) {
		t.Fatalf("round trip lost data: %+v", back)
	}

	if !back.Can(CapManage) || (Identity{Caps: []string{CapRead}}).Can(CapWrite) {
		t.Fatal("capability check wrong")
	}

	if scope := ScopeOf(claims); len(scope) != 1 || scope["tenant"] != "acme" {
		t.Fatalf("scoping claims must be exactly the tenant wall, got %v", scope)
	}

	if _, ok := IdentityFromClaims(Claims{"sub": "ops", "role": "operator"}); ok {
		t.Fatal("break-glass claims must not resolve to an acting identity")
	}
}

// TestActorClaimsRoundTrip is RFC-0019 amendment §17's own oracle (D-A12):
// an identity minted by act_as carries act/act_membership through
// Claims/IdentityFromClaims AND through a real minter (JWT.Mint +
// JWT.Validate) — the audit story depends on the claim surviving the
// wire, not merely the in-process struct. An ORDINARY identity (Actor
// unset) must emit neither key at all: Claims omits them rather than
// writing empty strings, so an ordinary token's claim set is exactly what
// it was before this amendment.
func TestActorClaimsRoundTrip(t *testing.T) {
	acting := Identity{IdentityID: "i2", Username: "alice", Kind: "person", TenantID: "t1", TenantSlug: "acme",
		MembershipID: "m1", Caps: DefaultCaps, Actor: "app-1", ActorMembership: "cm-1"}

	claims := acting.Claims()
	if claims["act"] != "app-1" || claims["act_membership"] != "cm-1" {
		t.Fatalf("Claims did not carry the actor: %v", claims)
	}

	back, ok := IdentityFromClaims(claims)
	if !ok || !reflect.DeepEqual(back, acting) {
		t.Fatalf("round trip lost the actor: %+v", back)
	}

	minter := NewJWT([]byte("test-secret"), nil)
	claims["jti"] = "jti-1"
	token, err := minter.Mint(claims, time.Minute)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	validated, err := minter.Validate(context.Background(), token)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}

	fromWire, ok := IdentityFromClaims(validated)
	if !ok || fromWire.Actor != "app-1" || fromWire.ActorMembership != "cm-1" {
		t.Fatalf("actor claims did not survive the minter round trip: %+v", fromWire)
	}

	// An ordinary identity (no act_as) must not even carry the keys.
	ordinary := Identity{IdentityID: "i3", Username: "bob", Kind: "person", TenantID: "t1", TenantSlug: "acme", MembershipID: "m2"}
	ordinaryClaims := ordinary.Claims()
	if _, ok := ordinaryClaims["act"]; ok {
		t.Fatalf("an ordinary identity's claims must omit act entirely: %v", ordinaryClaims)
	}

	if _, ok := ordinaryClaims["act_membership"]; ok {
		t.Fatalf("an ordinary identity's claims must omit act_membership entirely: %v", ordinaryClaims)
	}
}

// TestScopeOfLegacy: claims without a nested scope scope by every
// non-bookkeeping key — sub/role are facts about the caller.
func TestScopeOfLegacy(t *testing.T) {
	scope := ScopeOf(Claims{"sub": "ops", "role": "operator", "firm": "acme"})
	if len(scope) != 1 || scope["firm"] != "acme" {
		t.Fatalf("legacy scope projection wrong: %v", scope)
	}
}

// TestAssertion: a fresh, correctly-audienced, correctly-signed
// assertion verifies against its registered key; everything else refuses.
func TestAssertion(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	now := time.Now()

	raw := assertion.Sign(priv, "alice", now)
	a, body, sig, err := assertion.Parse(raw)
	if err != nil || a.Sub != "alice" {
		t.Fatalf("parse: %v %+v", err, a)
	}

	if err := VerifyAssertion(a, body, sig, "ed25519", pubB64, now, 30*time.Second); err != nil {
		t.Fatalf("valid assertion refused: %v", err)
	}

	otherPub, _, _ := ed25519.GenerateKey(nil)
	if err := VerifyAssertion(a, body, sig, "ed25519", base64.StdEncoding.EncodeToString(otherPub), now, 30*time.Second); err == nil {
		t.Fatal("wrong key accepted")
	}

	if err := VerifyAssertion(a, body, sig, "ml-dsa-44", pubB64, now, 30*time.Second); err == nil {
		t.Fatal("unknown algorithm accepted")
	}

	if err := VerifyAssertion(a, body, sig, "ed25519", pubB64, now.Add(2*time.Minute), 30*time.Second); err == nil {
		t.Fatal("stale assertion accepted")
	}

	bad := a
	bad.Aud = "elsewhere"
	if err := VerifyAssertion(bad, body, sig, "ed25519", pubB64, now, 30*time.Second); err == nil {
		t.Fatal("wrong audience accepted")
	}

	for _, m := range []string{"", "x", "a.b"} {
		if _, _, _, err := assertion.Parse(m); err == nil {
			t.Fatalf("malformed %q parsed", m)
		}
	}

	// An assertion with no nonce is refused however well it is signed
	// (RFC-0019 D-A4): the replay guard remembers (sub, nonce), so an
	// empty one would bind every exchange of that subject to one per skew
	// window and refuse its own honest retries.
	empty := assertion.Assertion{Sub: "alice", Aud: assertion.Audience, IAT: now.Unix()}
	emptyBody, emptySig := signAssertion(priv, empty)
	if err := VerifyAssertion(empty, emptyBody, emptySig, "ed25519", pubB64, now, 30*time.Second); err == nil {
		t.Fatal("an assertion with an empty nonce was accepted")
	}
}

// signAssertion signs an arbitrary assertion body — the wire shape of
// pkg/assertion.Sign, which always sets a nonce, so a test that needs one
// without has to build it by hand.
func signAssertion(priv ed25519.PrivateKey, a assertion.Assertion) (body, sig []byte) {
	body, _ = json.Marshal(a)
	return body, ed25519.Sign(priv, body)
}

// TestClusterSeatScopes: the RFC-0019 scope vocabulary is understood only
// on a _cluster seat — manage there implies every scope, manage on a
// tenant seat implies none of them.
func TestClusterSeatScopes(t *testing.T) {
	seat := Identity{TenantSlug: ClusterTenantSlug, Caps: []string{CapManage}}
	for _, scope := range ClusterScopes {
		if !seat.Can(scope) {
			t.Fatalf("manage on a cluster seat does not imply %s", scope)
		}
	}

	admin := Identity{TenantSlug: "acme", Caps: []string{CapManage}}
	for _, scope := range ClusterScopes {
		if admin.Can(scope) {
			t.Fatalf("manage on a TENANT seat implied the cluster scope %s", scope)
		}
	}

	scoped := Identity{TenantSlug: ClusterTenantSlug, Caps: []string{ScopeTenantRead}}
	if !scoped.Can(ScopeTenantRead) || scoped.Can(ScopeTenantCreate) || scoped.Can(CapWrite) {
		t.Fatalf("a scoped cluster seat reaches past its own scope: %+v", scoped)
	}
}
