package postgres

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestClusterTenantNeverListedRoutedOrDeleted is I-6: _cluster is a real
// row (TenantBySlug answers it — callers decide what to do with it), but
// ListTenants never shows it and DeleteTenant refuses it outright.
func TestClusterTenantNeverListedRoutedOrDeleted(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()

	tenant, ok, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil || !ok {
		t.Fatalf("TenantBySlug(_cluster) = %v, %v, want a row", ok, err)
	}

	if tenant.Slug != ClusterTenantSlug {
		t.Fatalf("slug = %q", tenant.Slug)
	}

	all, err := s.ListTenants(ctx)
	if err != nil {
		t.Fatalf("list tenants: %v", err)
	}

	for _, tt := range all {
		if tt.Slug == ClusterTenantSlug {
			t.Fatalf("ListTenants leaked _cluster: %v", tt)
		}
	}

	if removed, err := s.DeleteTenant(ctx, ClusterTenantSlug); removed || !errors.Is(err, ErrClusterTenantProtected) {
		t.Fatalf("DeleteTenant(_cluster) = %v, %v, want refused with ErrClusterTenantProtected", removed, err)
	}

	// The rename keeps the same guard at the store (I-6), not only at the
	// handler: a guard that lives in one HTTP route is a guard the next
	// caller skips.
	if _, renamed, err := s.RenameTenant(ctx, ClusterTenantSlug, "not the cluster"); renamed || !errors.Is(err, ErrClusterTenantProtected) {
		t.Fatalf("RenameTenant(_cluster) = %v, %v, want refused with ErrClusterTenantProtected", renamed, err)
	}
}

// TestAssertionNonceRememberedOnce is D-A4: the same (sub, nonce) pair
// inserts once; a second attempt within the window answers fresh=false.
func TestAssertionNonceRememberedOnce(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	sub := "app-" + time.Now().Format("150405.000000")

	fresh, err := s.RememberAssertionNonce(ctx, sub, "n1", time.Now().Add(30*time.Second))
	if err != nil || !fresh {
		t.Fatalf("first remember: fresh=%v err=%v, want true, nil", fresh, err)
	}

	fresh, err = s.RememberAssertionNonce(ctx, sub, "n1", time.Now().Add(30*time.Second))
	if err != nil || fresh {
		t.Fatalf("replay: fresh=%v err=%v, want false, nil", fresh, err)
	}

	// A different nonce for the same subject is a fresh pair.
	fresh, err = s.RememberAssertionNonce(ctx, sub, "n2", time.Now().Add(30*time.Second))
	if err != nil || !fresh {
		t.Fatalf("second nonce: fresh=%v err=%v, want true, nil", fresh, err)
	}

	// The sweep removes rows whose window already passed; a fresh one
	// survives it.
	if _, err := s.RememberAssertionNonce(ctx, sub, "n3", time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("seed expired nonce: %v", err)
	}

	n, err := s.SweepAssertionNonces(ctx, time.Now())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}

	if n < 1 {
		t.Fatalf("sweep removed %d rows, want at least the expired one", n)
	}

	// n3 is gone, so it may be remembered again as fresh.
	fresh, err = s.RememberAssertionNonce(ctx, sub, "n3", time.Now().Add(30*time.Second))
	if err != nil || !fresh {
		t.Fatalf("post-sweep n3: fresh=%v err=%v, want true, nil", fresh, err)
	}
}

// TestTenantsCreatedByMembership is D-A3's store half: TenantsCreatedBy
// answers exactly the tenants stamped with a given seat, and no others.
func TestTenantsCreatedByMembership(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	appIdentity, err := s.CreateIdentity(ctx, "app-tcb-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application identity: %v", err)
	}

	cluster, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("cluster tenant lookup: %v", err)
	}

	seat, err := s.AddMembership(ctx, appIdentity.ID, cluster.ID, false, nil)
	if err != nil {
		t.Fatalf("seat application: %v", err)
	}

	made, err := s.CreateTenant(ctx, "tcb-mine-"+run, "mine", &seat.ID)
	if err != nil {
		t.Fatalf("create tenant with provenance: %v", err)
	}

	if made.CreatedByMembershipID == nil || *made.CreatedByMembershipID != seat.ID {
		t.Fatalf("created_by_membership_id = %v, want %s", made.CreatedByMembershipID, seat.ID)
	}

	// F7 (RFC-0019 review): CreateTenant is one statement now, so it no
	// longer joins to the creating application's username — that fill is
	// the HANDLER's job (cluster/pkg/api/identity.go's createTenant), from
	// the actor it already has. A lookup that still joins (TenantBySlug)
	// shows it correctly, because created_by_membership_id was already set
	// at INSERT.
	if made.Application != "" {
		t.Fatalf("application field = %q, want empty from CreateTenant itself (F7)", made.Application)
	}

	looked, ok, err := s.TenantBySlug(ctx, made.Slug)
	if err != nil || !ok {
		t.Fatalf("tenant lookup: %v, %v", ok, err)
	}

	if looked.Application != appIdentity.Username {
		t.Fatalf("application field via lookup = %q, want %q", looked.Application, appIdentity.Username)
	}

	if _, err := s.CreateTenant(ctx, "tcb-operator-"+run, "operator's", nil); err != nil {
		t.Fatalf("create operator tenant: %v", err)
	}

	mine, err := s.TenantsCreatedBy(ctx, seat.ID)
	if err != nil {
		t.Fatalf("tenants created by: %v", err)
	}

	if len(mine) != 1 || mine[0].Slug != made.Slug {
		t.Fatalf("TenantsCreatedBy = %v, want exactly [%s]", mine, made.Slug)
	}
}

// TestRetireMembershipEndsExchange is RFC-0019 §6.3, Q6: retiring a seat
// deletes its authenticators (PublicKeysOf answers none, so an exchange
// can never succeed again) and drops it from MembershipsOf, while the
// membership row itself — and anything it stamped as creator — survives.
func TestRetireMembershipEndsExchange(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	appIdentity, err := s.CreateIdentity(ctx, "app-retire-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application identity: %v", err)
	}

	cluster, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("cluster tenant lookup: %v", err)
	}

	if _, err := s.AddMembership(ctx, appIdentity.ID, cluster.ID, false, nil); err != nil {
		t.Fatalf("seat application: %v", err)
	}

	if _, err := s.AddAuthenticator(ctx, appIdentity.ID, "public_key", "ed25519", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "", "k1",
		[]string{"tenant.create"}, &cluster.ID, nil, nil); err != nil {
		t.Fatalf("add authenticator: %v", err)
	}

	before, err := s.MembershipsOf(ctx, appIdentity.ID)
	if err != nil || len(before) != 1 {
		t.Fatalf("MembershipsOf before retire = %v, %v, want exactly one live seat", before, err)
	}

	retired, err := s.RetireMembership(ctx, cluster.ID, appIdentity.Username)
	if err != nil || !retired {
		t.Fatalf("retire membership: %v, %v", retired, err)
	}

	// A second retire finds nothing left to retire.
	if retired, err := s.RetireMembership(ctx, cluster.ID, appIdentity.Username); err != nil || retired {
		t.Fatalf("second retire = %v, %v, want false, nil", retired, err)
	}

	_, keys, err := s.PublicKeysOf(ctx, appIdentity.Username)
	if err != nil {
		t.Fatalf("public keys of: %v", err)
	}

	if len(keys) != 0 {
		t.Fatalf("retired application still has %d live keys", len(keys))
	}

	after, err := s.MembershipsOf(ctx, appIdentity.ID)
	if err != nil {
		t.Fatalf("MembershipsOf after retire: %v", err)
	}

	if len(after) != 0 {
		t.Fatalf("MembershipsOf still offers the retired seat: %v", after)
	}
}

// TestFutureDatedAssertionCannotReplayAfterSweep is F4 (RFC-0019 review):
// verifyAssertion (cluster/pkg/api/identity.go) remembers a nonce until
// max(now, iat).Add(skew), not now.Add(skew) — auth.VerifyAssertion
// accepts any iat within skew of now, so a future-dated (still within
// skew) assertion stays independently verifiable until iat+skew. A sweep
// at now+31s (past the OLD, wrong now+30s bound) must not forget a nonce
// remembered under the corrected bound — otherwise a captured assertion
// could replay in the gap between the two.
func TestFutureDatedAssertionCannotReplayAfterSweep(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	sub := "future-" + time.Now().Format("150405.000000")

	now := time.Now()
	iat := now.Add(25 * time.Second) // within a 30s skew of now
	skew := 30 * time.Second

	nonceExpiry := nonceExpiryOf(now, iat, skew)
	fresh, err := s.RememberAssertionNonce(ctx, sub, "n1", nonceExpiry)
	if err != nil || !fresh {
		t.Fatalf("remember: fresh=%v err=%v, want true, nil", fresh, err)
	}

	// Sweep at now+31s: past the OLD (wrong) now+skew bound, but well
	// before the corrected iat+skew (~now+55s) — must not touch this row.
	if _, err := s.SweepAssertionNonces(ctx, now.Add(31*time.Second)); err != nil {
		t.Fatalf("sweep at now+31s: %v", err)
	}

	// The nonce is still remembered: a replay is refused.
	replay, err := s.RememberAssertionNonce(ctx, sub, "n1", nonceExpiry)
	if err != nil || replay {
		t.Fatalf("replay after a too-early sweep: fresh=%v err=%v, want false, nil", replay, err)
	}

	// Past its own true bound (iat+skew), the sweep finally clears it.
	n, err := s.SweepAssertionNonces(ctx, now.Add(56*time.Second))
	if err != nil {
		t.Fatalf("sweep past iat+skew: %v", err)
	}

	if n < 1 {
		t.Fatalf("sweep past iat+skew removed %d rows, want at least 1 (this test's own nonce)", n)
	}

	// Now it may be remembered again as fresh.
	fresh, err = s.RememberAssertionNonce(ctx, sub, "n1", nonceExpiry)
	if err != nil || !fresh {
		t.Fatalf("post-sweep remember: fresh=%v err=%v, want true, nil", fresh, err)
	}
}

// TestPurgeMembershipRequiresRetiredAndDropsTenantLink is F6's store half:
// PurgeMembership refuses a LIVE seat and, on a retired one, removes the
// row and (ON DELETE SET NULL) the tenant it made loses its provenance
// link.
func TestPurgeMembershipRequiresRetiredAndDropsTenantLink(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	appIdentity, err := s.CreateIdentity(ctx, "app-purge-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application identity: %v", err)
	}

	cluster, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("cluster tenant lookup: %v", err)
	}

	seat, err := s.AddMembership(ctx, appIdentity.ID, cluster.ID, false, nil)
	if err != nil {
		t.Fatalf("seat application: %v", err)
	}

	made, err := s.CreateTenant(ctx, "purge-mine-"+run, "mine", &seat.ID)
	if err != nil {
		t.Fatalf("create tenant with provenance: %v", err)
	}

	// A live seat refuses purge.
	if removed, err := s.PurgeMembership(ctx, cluster.ID, appIdentity.Username); err != nil || removed {
		t.Fatalf("purge of a live seat = %v, %v, want false, nil", removed, err)
	}

	if retired, err := s.RetireMembership(ctx, cluster.ID, appIdentity.Username); err != nil || !retired {
		t.Fatalf("retire membership: %v, %v", retired, err)
	}

	removed, err := s.PurgeMembership(ctx, cluster.ID, appIdentity.Username)
	if err != nil || !removed {
		t.Fatalf("purge of a retired seat = %v, %v, want true, nil", removed, err)
	}

	// A second purge finds nothing left.
	if removed, err := s.PurgeMembership(ctx, cluster.ID, appIdentity.Username); err != nil || removed {
		t.Fatalf("second purge = %v, %v, want false, nil", removed, err)
	}

	looked, ok, err := s.TenantBySlug(ctx, made.Slug)
	if err != nil || !ok {
		t.Fatalf("tenant lookup: %v, %v", ok, err)
	}

	if looked.CreatedByMembershipID != nil || looked.Application != "" {
		t.Fatalf("purge did not drop the tenant's provenance link: %+v", looked)
	}
}

// TestAuthenticatorMintedInTenantRoundTrips is F2's store half: the tenant
// an authenticator was minted in is stored and read back exactly, and NULL
// (the legacy shape) round-trips as a nil pointer, never an empty string.
func TestAuthenticatorMintedInTenantRoundTrips(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	person, err := s.CreateIdentity(ctx, "mint-tenant-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}

	tenant, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("tenant lookup: %v", err)
	}

	// The material only needs to be unique across runs (uq_authenticator_material
	// is keyed on (kind, material) with no scope to this test) — real key
	// bytes are not the point of this store-level test.
	minted, err := s.AddAuthenticator(ctx, person.ID, "public_key", "ed25519",
		"with-tenant-"+run, "", "with-tenant", []string{"read"}, &tenant.ID, nil, nil)
	if err != nil {
		t.Fatalf("add authenticator with tenant: %v", err)
	}

	if minted.MintedInTenantID == nil || *minted.MintedInTenantID != tenant.ID {
		t.Fatalf("minted_in_tenant_id = %v, want %s", minted.MintedInTenantID, tenant.ID)
	}

	legacy, err := s.AddAuthenticator(ctx, person.ID, "public_key", "ed25519",
		"no-tenant-"+run, "", "no-tenant", []string{"read"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("add authenticator without tenant: %v", err)
	}

	if legacy.MintedInTenantID != nil {
		t.Fatalf("minted_in_tenant_id = %v, want nil", legacy.MintedInTenantID)
	}

	_, keys, err := s.PublicKeysOf(ctx, person.Username)
	if err != nil {
		t.Fatalf("public keys of: %v", err)
	}

	var sawMinted, sawLegacy bool
	for _, k := range keys {
		if k.ID == minted.ID {
			sawMinted = k.MintedInTenantID != nil && *k.MintedInTenantID == tenant.ID
		}

		if k.ID == legacy.ID {
			sawLegacy = k.MintedInTenantID == nil
		}
	}

	if !sawMinted || !sawLegacy {
		t.Fatalf("PublicKeysOf did not answer the minted_in_tenant_id column: %+v", keys)
	}
}

// TestBackfillStampsApplicationKeys is R3's store half (RFC-0019 §14
// review): an application's authenticator or enrollment token minted
// before minted_in_tenant_id existed backfills to _cluster on the next
// migration (idempotent — the script is safe to apply again). A re-run also
// leaves an already-stamped row untouched (nothing here to assert beyond
// "still _cluster", since the backfill and a fresh application both land
// on the same value).
func TestBackfillStampsApplicationKeys(t *testing.T) {
	s := pgOwnStore(t) // it re-applies the schema: see pgOwnStore
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	appIdentity, err := s.CreateIdentity(ctx, "app-backfill-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application identity: %v", err)
	}

	unstamped, err := s.AddAuthenticator(ctx, appIdentity.ID, "public_key", "ed25519",
		"backfill-key-"+run, "", "k", []string{"tenant.create"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("add unstamped authenticator: %v", err)
	}

	if unstamped.MintedInTenantID != nil {
		t.Fatalf("setup: authenticator already stamped")
	}

	tokenHash := "backfill-token-" + run
	if err := s.CreateEnrollmentToken(ctx, tokenHash, appIdentity.ID, nil, nil, []string{"tenant.create"}, time.Now().Add(time.Hour), ""); err != nil {
		t.Fatalf("create unstamped enrollment token: %v", err)
	}

	// applySchema, not Migrate: what is under test here is a step INSIDE
	// the script (the backfill UPDATE), and Migrate deliberately does
	// nothing at all once the database already carries this schema — see
	// its own comment on why a no-op re-run is not free.
	if err := s.applySchema(ctx, schemaSHA()); err != nil {
		t.Fatalf("re-apply the schema: %v", err)
	}

	cluster, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("cluster tenant lookup: %v", err)
	}

	_, keys, err := s.PublicKeysOf(ctx, appIdentity.Username)
	if err != nil {
		t.Fatalf("public keys of: %v", err)
	}

	var found bool
	for _, k := range keys {
		if k.ID != unstamped.ID {
			continue
		}

		found = true
		if k.MintedInTenantID == nil || *k.MintedInTenantID != cluster.ID {
			t.Fatalf("backfilled authenticator minted_in_tenant_id = %v, want %s", k.MintedInTenantID, cluster.ID)
		}
	}

	if !found {
		t.Fatalf("backfilled authenticator not found among public keys")
	}

	_, _, mintedInTenantID, ok, err := s.ConsumeEnrollmentToken(ctx, tokenHash)
	if err != nil || !ok {
		t.Fatalf("consume backfilled enrollment token: %v, %v", ok, err)
	}

	if mintedInTenantID == nil || *mintedInTenantID != cluster.ID {
		t.Fatalf("backfilled enrollment token minted_in_tenant_id = %v, want %s (%s)",
			mintedInTenantID, cluster.ID, ClusterTenantSlug)
	}
}

// nonceExpiryOf is identity.go verifyAssertion's F4 formula, restated so
// both nonce tests measure the store against the SAME arithmetic the
// handler uses: max(now, iat) + skew, never now+skew and never iat+skew.
func nonceExpiryOf(now, iat time.Time, skew time.Duration) time.Time {
	if iat.After(now) {
		return iat.Add(skew)
	}

	return now.Add(skew)
}

// TestPastDatedAssertionIsRememberedForTheFullSkew is F4's other half
// (RFC-0019 review): the bound is max(now, iat)+skew, so a PAST-dated
// assertion (iat = now-25s, still inside a 30s skew) is remembered until
// now+30s — not iat+skew (now+5s), which is the mistake the max() is
// there to prevent in the other direction. A sweep at now+6s, past that
// wrong bound, must still not forget it: the assertion stays verifiable
// (|now-iat| <= skew) for another 24 seconds, and forgetting its nonce
// inside that window is exactly the replay F4 closes.
func TestPastDatedAssertionIsRememberedForTheFullSkew(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	sub := "past-" + time.Now().Format("150405.000000")

	now := time.Now()
	iat := now.Add(-25 * time.Second) // within a 30s skew of now
	skew := 30 * time.Second

	nonceExpiry := nonceExpiryOf(now, iat, skew)
	if want := now.Add(skew); !nonceExpiry.Equal(want) {
		t.Fatalf("past-dated nonce expiry = %v, want now+skew %v (never iat+skew)", nonceExpiry, want)
	}

	fresh, err := s.RememberAssertionNonce(ctx, sub, "n1", nonceExpiry)
	if err != nil || !fresh {
		t.Fatalf("remember: fresh=%v err=%v, want true, nil", fresh, err)
	}

	// Sweep at now+6s: past iat+skew (the wrong bound), well before
	// now+skew (the right one) — must not touch this row.
	if _, err := s.SweepAssertionNonces(ctx, now.Add(6*time.Second)); err != nil {
		t.Fatalf("sweep at now+6s: %v", err)
	}

	replay, err := s.RememberAssertionNonce(ctx, sub, "n1", nonceExpiry)
	if err != nil || replay {
		t.Fatalf("replay after a too-early sweep: fresh=%v err=%v, want false, nil", replay, err)
	}

	// Past now+skew the assertion itself is stale, so the sweep may clear it.
	if _, err := s.SweepAssertionNonces(ctx, now.Add(31*time.Second)); err != nil {
		t.Fatalf("sweep past now+skew: %v", err)
	}

	fresh, err = s.RememberAssertionNonce(ctx, sub, "n1", nonceExpiry)
	if err != nil || !fresh {
		t.Fatalf("post-sweep remember: fresh=%v err=%v, want true, nil", fresh, err)
	}
}

// TestMintedInTenantFamilyRoundTrips is R2's store half (RFC-0019 §14
// review): the two credential readers the exchange uses — PublicKeysOf
// and IdentityByAPIKeyHash — must answer the minted tenant's SLUG and its
// own CREATOR alongside the raw id, and must answer "" and nil for an
// unstamped row. The api-package tests reach this through a fake that
// mirrors the LEFT JOIN, so only this test proves the SQL itself; without
// it, a fake that agrees with a wrong join would look green.
//
// The creator read back must be a MEMBERSHIP id, the same column
// Membership.TenantCreatedByMembershipID carries, or the family
// comparison in credentialEntersSeat would be comparing two different
// kinds of id.
func TestMintedInTenantFamilyRoundTrips(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	cluster, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("cluster tenant lookup: %v", err)
	}

	app, err := s.CreateIdentity(ctx, "family-app-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application: %v", err)
	}

	seat, err := s.AddMembership(ctx, app.ID, cluster.ID, false, nil)
	if err != nil {
		t.Fatalf("seat application: %v", err)
	}

	byApp, err := s.CreateTenant(ctx, "family-by-app-"+run, "By App", &seat.ID)
	if err != nil {
		t.Fatalf("create application tenant: %v", err)
	}

	person, err := s.CreateIdentity(ctx, "family-person-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create person: %v", err)
	}

	// The membership the credential's own seat carries must report the
	// SAME creator the mint stamp resolves to — that identity is what the
	// family rule compares.
	member, err := s.AddMembership(ctx, person.ID, byApp.ID, false, nil)
	if err != nil {
		t.Fatalf("seat person: %v", err)
	}

	if member.TenantCreatedByMembershipID == nil || *member.TenantCreatedByMembershipID != seat.ID {
		t.Fatalf("membership tenant creator = %v, want the application's seat %s", member.TenantCreatedByMembershipID, seat.ID)
	}

	stamped, err := s.AddAuthenticator(ctx, person.ID, "public_key", "ed25519",
		"family-key-"+run, "", "family", []string{"read"}, &byApp.ID, nil, nil)
	if err != nil {
		t.Fatalf("add stamped public key: %v", err)
	}

	unstamped, err := s.AddAuthenticator(ctx, person.ID, "public_key", "ed25519",
		"family-legacy-"+run, "", "legacy", []string{"read"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("add unstamped public key: %v", err)
	}

	_, keys, err := s.PublicKeysOf(ctx, person.Username)
	if err != nil {
		t.Fatalf("public keys of: %v", err)
	}

	var sawStamped, sawUnstamped bool
	for _, k := range keys {
		if k.ID == stamped.ID {
			sawStamped = true
			if k.MintedInTenantSlug != byApp.Slug {
				t.Fatalf("stamped key slug = %q, want %q", k.MintedInTenantSlug, byApp.Slug)
			}

			if k.MintedInTenantCreatedByMembershipID == nil || *k.MintedInTenantCreatedByMembershipID != seat.ID {
				t.Fatalf("stamped key creator = %v, want %s", k.MintedInTenantCreatedByMembershipID, seat.ID)
			}
		}

		if k.ID == unstamped.ID {
			sawUnstamped = true
			if k.MintedInTenantSlug != "" || k.MintedInTenantCreatedByMembershipID != nil {
				t.Fatalf("unstamped key answered slug %q / creator %v, want empty and nil",
					k.MintedInTenantSlug, k.MintedInTenantCreatedByMembershipID)
			}
		}
	}

	if !sawStamped || !sawUnstamped {
		t.Fatalf("PublicKeysOf did not answer both keys: %+v", keys)
	}

	// The api-key reader runs its own copy of the same LEFT JOIN.
	keyHash := "family-api-key-" + run
	if _, err := s.AddAuthenticator(ctx, person.ID, "api_key", "", keyHash, "sk_fam", "family",
		[]string{"read"}, &byApp.ID, nil, nil); err != nil {
		t.Fatalf("add stamped api key: %v", err)
	}

	match, ok, err := s.IdentityByAPIKeyHash(ctx, keyHash)
	if err != nil || !ok {
		t.Fatalf("resolve api key: %v, %v", ok, err)
	}

	if match.MintedInTenantSlug != byApp.Slug {
		t.Fatalf("api key slug = %q, want %q", match.MintedInTenantSlug, byApp.Slug)
	}

	if match.MintedInTenantCreatedByMembershipID == nil || *match.MintedInTenantCreatedByMembershipID != seat.ID {
		t.Fatalf("api key creator = %v, want %s", match.MintedInTenantCreatedByMembershipID, seat.ID)
	}

	legacyHash := "family-legacy-api-key-" + run
	if _, err := s.AddAuthenticator(ctx, person.ID, "api_key", "", legacyHash, "sk_leg", "legacy",
		[]string{"read"}, nil, nil, nil); err != nil {
		t.Fatalf("add unstamped api key: %v", err)
	}

	legacyMatch, ok, err := s.IdentityByAPIKeyHash(ctx, legacyHash)
	if err != nil || !ok {
		t.Fatalf("resolve unstamped api key: %v, %v", ok, err)
	}

	if legacyMatch.MintedInTenantSlug != "" || legacyMatch.MintedInTenantCreatedByMembershipID != nil {
		t.Fatalf("unstamped api key answered slug %q / creator %v, want empty and nil",
			legacyMatch.MintedInTenantSlug, legacyMatch.MintedInTenantCreatedByMembershipID)
	}
}
