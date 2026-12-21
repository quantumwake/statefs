package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// TestJWTSeatCreatesOnceUnderConcurrency pins the seat on first sight in
// the store: sixteen concurrent seats for one caller leave exactly one
// identity, one binding and one non-admin membership; every loser answers
// ErrConflict and leaves nothing behind (its identity row rolls back with
// it). Runs against the compose Postgres (or TEST_PG_DSN).
func TestJWTSeatCreatesOnceUnderConcurrency(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())

	tenant, err := s.CreateTenant(ctx, "jwt-"+run, "jwt", nil)
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}

	material := auth.BindingMaterial(map[string]string{"iss": "https://idp.test/" + run, "seat": "alice", "tenant": tenant.Slug})
	base := tenant.Slug + ".alice"

	const racers = 16
	errs := make([]error, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = s.CreateJWTSeat(ctx, tenant.ID, []string{base, base + "-0123456789ab"}, material, "oidc test", auth.DefaultCaps)
		}(i)
	}

	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
			continue
		}

		if !errors.Is(err, ErrConflict) {
			t.Fatalf("a losing seat answered %v, want ErrConflict", err)
		}
	}

	if won != 1 {
		t.Fatalf("%d seats won, want exactly 1", won)
	}

	bindings, err := s.JWTBindingsByMaterial(ctx, []string{material, "not-a-binding"})
	if err != nil || len(bindings) != 1 {
		t.Fatalf("bindings = %+v, %v", bindings, err)
	}

	b := bindings[0]
	if b.Identity.Kind != "person" || !strings.HasPrefix(b.Identity.Username, base) || b.MintedInTenantID == nil || *b.MintedInTenantID != tenant.ID ||
		strings.Join(b.Caps, ",") != "read,write,own" {
		t.Fatalf("binding = %+v", b)
	}

	var identities int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM statefs_identity WHERE username LIKE $1`, base+"%").Scan(&identities); err != nil || identities != 1 {
		t.Fatalf("identities = %d (%v), want 1: a loser left its row behind", identities, err)
	}

	ms, err := s.MembershipsOf(ctx, b.Identity.ID)
	if err != nil || len(ms) != 1 || ms[0].TenantID != tenant.ID || ms[0].IsAdmin {
		t.Fatalf("memberships = %+v, %v", ms, err)
	}
}

// A taken username is never adopted: the next candidate is used, and
// every candidate taken is ErrNoFreeUsername with nothing created.
func TestJWTSeatNeverAdoptsAnExistingUsername(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())

	tenant, err := s.CreateTenant(ctx, "jwtu-"+run, "jwtu", nil)
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}

	plain, hashed := tenant.Slug+".alice", tenant.Slug+".alice-0123456789ab"
	squatter, err := s.CreateIdentity(ctx, plain, "person", nil)
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}

	material := auth.BindingMaterial(map[string]string{"iss": "https://idp.test/" + run, "seat": "alice", "tenant": tenant.Slug})
	if err := s.CreateJWTSeat(ctx, tenant.ID, []string{plain, hashed}, material, "oidc test", auth.DefaultCaps); err != nil {
		t.Fatalf("seat: %v", err)
	}

	bindings, err := s.JWTBindingsByMaterial(ctx, []string{material})
	if err != nil || len(bindings) != 1 || bindings[0].Identity.ID == squatter.ID || bindings[0].Identity.Username != hashed {
		t.Fatalf("bindings = %+v, %v", bindings, err)
	}

	other := auth.BindingMaterial(map[string]string{"iss": "https://idp.test/" + run, "seat": "bob", "tenant": tenant.Slug})
	err = s.CreateJWTSeat(ctx, tenant.ID, []string{plain, hashed}, other, "oidc test", auth.DefaultCaps)
	if !errors.Is(err, ErrNoFreeUsername) {
		t.Fatalf("every name taken: %v, want ErrNoFreeUsername", err)
	}

	if got, _ := s.JWTBindingsByMaterial(ctx, []string{other}); len(got) != 0 {
		t.Fatalf("exhaustion left a binding: %+v", got)
	}
}

// Removal is a disable: DisableJWTMembership retires the
// seat and stamps the binding, deletes other credentials minted there,
// keeps grants; DeleteAuthenticator on a binding only stamps it; and
// ActivateJWTSeat brings the same membership back.
func TestJWTSeatDisableAndActivate(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())

	tenant, err := s.CreateTenant(ctx, "jwtd-"+run, "jwtd", nil)
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}

	username := tenant.Slug + ".alice"
	material := auth.BindingMaterial(map[string]string{"iss": "https://idp.test/" + run, "seat": "alice", "tenant": tenant.Slug})
	if err := s.CreateJWTSeat(ctx, tenant.ID, []string{username}, material, "oidc test", auth.AllCaps); err != nil {
		t.Fatalf("seat: %v", err)
	}

	b := mustOneBinding(t, s, material)
	m, ok, err := s.MembershipOf(ctx, b.Identity.ID, tenant.ID)
	if err != nil || !ok {
		t.Fatalf("membership: %v %v", ok, err)
	}

	pinNamespaceForFind(t, s, ctx, "jwtd-node-"+run, "jwtd-ns-"+run, tenant.ID, nil)
	if err := s.UpsertGrant(ctx, m.ID, "jwtd-ns-"+run, "write", nil); err != nil {
		t.Fatalf("grant: %v", err)
	}

	// A stray api key minted through the tenant must not survive the removal.
	if _, err := s.AddAuthenticator(ctx, b.Identity.ID, "api_key", "", "hash-"+run, "sk_x", "stray", auth.DefaultCaps, &tenant.ID, nil, nil); err != nil {
		t.Fatalf("api key: %v", err)
	}

	if ok, err := s.DisableJWTMembership(ctx, tenant.ID, username); err != nil || !ok {
		t.Fatalf("disable: %v %v", ok, err)
	}

	if ok, err := s.DisableJWTMembership(ctx, tenant.ID, username); err != nil || !ok {
		t.Fatalf("disable is idempotent: %v %v", ok, err)
	}

	if live, _ := s.MembershipsOf(ctx, b.Identity.ID); len(live) != 0 {
		t.Fatalf("still live: %+v", live)
	}

	if b = mustOneBinding(t, s, material); !b.Disabled {
		t.Fatal("binding not stamped disabled")
	}

	creds, _ := s.ListAuthenticators(ctx, b.Identity.ID)
	if len(creds) != 1 || creds[0].Kind != auth.KindJWTClaims || creds[0].DisabledAt == nil {
		t.Fatalf("authenticators after disable = %+v", creds)
	}

	if access, _ := s.GrantFor(ctx, m.ID, "jwtd-ns-"+run); access != "write" {
		t.Fatalf("grant lost: %q", access)
	}

	seated, err := s.ActivateJWTSeat(ctx, b.AuthenticatorID, b.Identity.ID, tenant.ID)
	if err != nil || !seated {
		t.Fatalf("activate: %v %v", seated, err)
	}

	live, _ := s.MembershipsOf(ctx, b.Identity.ID)
	if len(live) != 1 || live[0].ID != m.ID || mustOneBinding(t, s, material).Disabled {
		t.Fatalf("not the same live seat: %+v", live)
	}

	// Deleting the binding only stamps it; the row (and identity) stay.
	if ok, err := s.DeleteAuthenticator(ctx, b.Identity.ID, b.AuthenticatorID); err != nil || !ok {
		t.Fatalf("delete binding: %v %v", ok, err)
	}

	if !mustOneBinding(t, s, material).Disabled {
		t.Fatal("a deleted binding must be kept, disabled")
	}

	// A binding whose identity has no seat in a tenant answers seated=false.
	otherTenant, _ := s.CreateTenant(ctx, "jwtd2-"+run, "jwtd2", nil)
	if seated, err := s.ActivateJWTSeat(ctx, b.AuthenticatorID, b.Identity.ID, otherTenant.ID); err != nil || seated {
		t.Fatalf("no seat there: %v %v", seated, err)
	}
}

func mustOneBinding(t *testing.T, s *Store, material string) JWTBinding {
	t.Helper()
	got, err := s.JWTBindingsByMaterial(context.Background(), []string{material})
	if err != nil || len(got) != 1 {
		t.Fatalf("bindings = %+v, %v", got, err)
	}

	return got[0]
}
