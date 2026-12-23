// applicationroutes_test.go — the store-level oracles RFC-0019 §15.11
// names for D-A8 (RemoveMembership's sweep) and D-A10 (FindByName's
// viewer narrowing), run against the REAL schema (the api-package fake
// only mirrors these rules). See pgStore: skips when no test Postgres is
// reachable.
package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestRemoveMembershipSweepsCredentialsMintedThere is RFC-0019 §15.4's
// supporting change 2 (D-A8), I-9: removing a seat takes the membership,
// its grants (cascade, unchanged), and every authenticator and unused
// enrollment token minted THROUGH that tenant for that identity — never
// a credential minted elsewhere, never the identity row, never its other
// seats.
func TestRemoveMembershipSweepsCredentialsMintedThere(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	home, err := s.CreateTenant(ctx, "raa8-home-"+run, "home", nil)
	if err != nil {
		t.Fatalf("create home tenant: %v", err)
	}

	away, err := s.CreateTenant(ctx, "raa8-away-"+run, "away", nil)
	if err != nil {
		t.Fatalf("create away tenant: %v", err)
	}

	agent, err := s.CreateIdentity(ctx, "raa8-agent-"+run, "agent", nil)
	if err != nil {
		t.Fatalf("create agent identity: %v", err)
	}

	homeSeat, err := s.AddMembership(ctx, agent.ID, home.ID, false, nil)
	if err != nil {
		t.Fatalf("seat in home: %v", err)
	}

	if _, err := s.AddMembership(ctx, agent.ID, away.ID, false, nil); err != nil {
		t.Fatalf("seat in away: %v", err)
	}

	homeAuth, err := s.AddAuthenticator(ctx, agent.ID, "public_key", "ed25519",
		"raa8-home-key-"+run, "", "home key", []string{"read"}, &home.ID, nil, nil)
	if err != nil {
		t.Fatalf("mint home-minted authenticator: %v", err)
	}

	awayAuth, err := s.AddAuthenticator(ctx, agent.ID, "public_key", "ed25519",
		"raa8-away-key-"+run, "", "away key", []string{"read"}, &away.ID, nil, nil)
	if err != nil {
		t.Fatalf("mint away-minted authenticator: %v", err)
	}

	legacyAuth, err := s.AddAuthenticator(ctx, agent.ID, "public_key", "ed25519",
		"raa8-legacy-key-"+run, "", "legacy key", []string{"read"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("mint unstamped authenticator: %v", err)
	}

	homeTokenHash := "raa8-home-token-" + run
	if err := s.CreateEnrollmentToken(ctx, homeTokenHash, agent.ID, &home.ID, nil,
		[]string{"read"}, time.Now().Add(time.Hour), ""); err != nil {
		t.Fatalf("mint home-minted enrollment token: %v", err)
	}

	awayTokenHash := "raa8-away-token-" + run
	if err := s.CreateEnrollmentToken(ctx, awayTokenHash, agent.ID, &away.ID, nil,
		[]string{"read"}, time.Now().Add(time.Hour), ""); err != nil {
		t.Fatalf("mint away-minted enrollment token: %v", err)
	}

	pinNamespaceForFind(t, s, ctx, "raa8-node-"+run, "raa8-ns-"+run, home.ID, nil)
	if err := s.UpsertGrant(ctx, homeSeat.ID, "raa8-ns-"+run, "read", nil); err != nil {
		t.Fatalf("grant in home: %v", err)
	}

	removed, err := s.RemoveMembership(ctx, home.ID, agent.Username)
	if err != nil || !removed {
		t.Fatalf("remove membership: %v, %v", removed, err)
	}

	// The grant cascades away with the membership row (unchanged
	// behavior — statefs_grant.membership_id is ON DELETE CASCADE).
	if grants, err := s.ListGrants(ctx, home.ID); err != nil || len(grants) != 0 {
		t.Fatalf("grants in home after removal = %v, %v, want none", grants, err)
	}

	_, keys, err := s.PublicKeysOf(ctx, agent.Username)
	if err != nil {
		t.Fatalf("public keys of: %v", err)
	}

	var sawHome, sawAway, sawLegacy bool
	for _, k := range keys {
		switch k.ID {
		case homeAuth.ID:
			sawHome = true
		case awayAuth.ID:
			sawAway = true
		case legacyAuth.ID:
			sawLegacy = true
		}
	}

	if sawHome {
		t.Fatal("the authenticator minted in home survived removing the home seat")
	}

	if !sawAway {
		t.Fatal("the authenticator minted in away was swept by removing the home seat")
	}

	// Made when both seats were held, so nothing proves its home. It
	// signed in nowhere, and the remaining seat must not become its home.
	if sawLegacy {
		t.Fatal("an unstamped authenticator with no provable home survived the removal")
	}

	if _, _, _, ok, err := s.ConsumeEnrollmentToken(ctx, homeTokenHash); err != nil || ok {
		t.Fatalf("home-minted enrollment token consume = ok=%v err=%v, want ok=false (swept)", ok, err)
	}

	if _, _, _, ok, err := s.ConsumeEnrollmentToken(ctx, awayTokenHash); err != nil || !ok {
		t.Fatalf("away-minted enrollment token consume = ok=%v err=%v, want ok=true (survives)", ok, err)
	}

	seats, err := s.MembershipsOf(ctx, agent.ID)
	if err != nil {
		t.Fatalf("memberships of: %v", err)
	}

	if len(seats) != 1 || seats[0].TenantID != away.ID {
		t.Fatalf("memberships after removal = %+v, want exactly the away seat", seats)
	}

	// A second removal finds nothing left in home.
	if removed, err := s.RemoveMembership(ctx, home.ID, agent.Username); err != nil || removed {
		t.Fatalf("second removal = %v, %v, want false, nil", removed, err)
	}
}

// pinNamespaceForFind registers a node (Register upserts, so calling it
// again for a namespace already sharing nodeID is harmless) and pins one
// namespace to it, owned by tenantID and ownerMembershipID (nil =
// unowned) — the minimum a FindByName row needs; q is left to match
// everything (empty), so no display name is required either.
func pinNamespaceForFind(t *testing.T, s *Store, ctx context.Context, nodeID, namespace, tenantID string, ownerMembershipID *string) {
	t.Helper()

	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://" + nodeID}); err != nil {
		t.Fatalf("register node %s: %v", nodeID, err)
	}

	if _, err := s.Pin(ctx, namespace, nodeID); err != nil {
		t.Fatalf("pin %s: %v", namespace, err)
	}

	if err := s.SetNamespaceOwner(ctx, namespace, tenantID, ownerMembershipID); err != nil {
		t.Fatalf("set owner of %s: %v", namespace, err)
	}
}

// TestFindByNameViewerNarrowing is D-A10's store half (RFC-0019 §15.6,
// §15.10): with a non-empty viewer, FindByName answers only what
// handleTicket would grant a ticket for — owned, unowned, granted, or
// sponsored — and the narrowing composes with q/owner and with paging,
// never as a second read intersected in Go.
func TestFindByNameViewerNarrowing(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	tenant, err := s.CreateTenant(ctx, "raa10-"+run, "raa10", nil)
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}

	viewerIdentity, err := s.CreateIdentity(ctx, "raa10-viewer-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create viewer identity: %v", err)
	}

	viewer, err := s.AddMembership(ctx, viewerIdentity.ID, tenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat viewer: %v", err)
	}

	strangerIdentity, err := s.CreateIdentity(ctx, "raa10-stranger-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create stranger identity: %v", err)
	}

	stranger, err := s.AddMembership(ctx, strangerIdentity.ID, tenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat stranger: %v", err)
	}

	sponsoredIdentity, err := s.CreateIdentity(ctx, "raa10-sponsored-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create sponsored identity: %v", err)
	}

	// AddMembership takes no sponsor argument (it is stamped by invitation
	// redemption in the API layer); set it directly here since this test
	// only needs the STORE'S read side of the sponsor rule.
	sponsored, err := s.AddMembership(ctx, sponsoredIdentity.ID, tenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat sponsored: %v", err)
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_membership SET sponsor_id = $1 WHERE id = $2`, viewer.ID, sponsored.ID); err != nil {
		t.Fatalf("stamp sponsor_id: %v", err)
	}

	owned := "raa10-owned-" + run
	unowned := "raa10-unowned-" + run
	granted := "raa10-granted-" + run
	sponsoredNS := "raa10-sponsored-ns-" + run
	strangersOwn := "raa10-strangers-" + run

	pinNamespaceForFind(t, s, ctx, "raa10-node-"+run, owned, tenant.ID, &viewer.ID)
	pinNamespaceForFind(t, s, ctx, "raa10-node-"+run, unowned, tenant.ID, nil)
	pinNamespaceForFind(t, s, ctx, "raa10-node-"+run, granted, tenant.ID, &stranger.ID)
	pinNamespaceForFind(t, s, ctx, "raa10-node-"+run, sponsoredNS, tenant.ID, &sponsored.ID)
	pinNamespaceForFind(t, s, ctx, "raa10-node-"+run, strangersOwn, tenant.ID, &stranger.ID)

	if err := s.UpsertGrant(ctx, viewer.ID, granted, "read", nil); err != nil {
		t.Fatalf("grant viewer access to %s: %v", granted, err)
	}

	visible, err := s.FindByName(ctx, tenant.ID, "", "", viewer.ID, 100, 0, "")
	if err != nil {
		t.Fatalf("find by name (viewer narrowed): %v", err)
	}

	got := map[string]bool{}
	for _, m := range visible {
		got[m.Namespace] = true
	}

	for _, want := range []string{owned, unowned, granted, sponsoredNS} {
		if !got[want] {
			t.Errorf("viewer-narrowed find missed %q, want visible", want)
		}
	}

	if got[strangersOwn] {
		t.Errorf("viewer-narrowed find leaked %q, a namespace owned by an unrelated seat with no grant or sponsorship", strangersOwn)
	}

	// The operator/admin path — an empty viewer — sees the whole tenant,
	// unnarrowed, including the stranger's own namespace.
	whole, err := s.FindByName(ctx, tenant.ID, "", "", "", 100, 0, "")
	if err != nil {
		t.Fatalf("find by name (unnarrowed): %v", err)
	}

	wholeSet := map[string]bool{}
	for _, m := range whole {
		wholeSet[m.Namespace] = true
	}

	if !wholeSet[strangersOwn] {
		t.Fatalf("unnarrowed find (viewer=\"\") missed %q, want the whole tenant wall", strangersOwn)
	}

	// ?owner= stays a filter INSIDE the viewer wall: the stranger owns
	// both "granted" (which the viewer also holds a grant on) and
	// "strangersOwn" (which the viewer holds nothing on at all).
	// ?owner=stranger from the viewer must answer exactly the
	// INTERSECTION — "granted" alone — never "strangersOwn" too, which
	// would be the filter widening what the wall already narrowed.
	ownerFiltered, err := s.FindByName(ctx, tenant.ID, "", stranger.ID, viewer.ID, 100, 0, "")
	if err != nil {
		t.Fatalf("find by name (owner filter inside the wall): %v", err)
	}

	if len(ownerFiltered) != 1 || ownerFiltered[0].Namespace != granted {
		t.Fatalf("?owner=stranger as the viewer answered %v, want exactly [%s] (the intersection, not the stranger's whole set)", ownerFiltered, granted)
	}
}

// TestFindByNameFiltersBeforePaging is D-A10's paging half (RFC-0019
// §15.6/§15.10): LIMIT/OFFSET apply to the NARROWED set, never to the
// tenant's whole set with invisible rows dropped afterward — a short
// page, a meaningless count, or an offset that discloses the tenant's
// real size are each the rejected alternative (§15.7, S3 rejected B).
func TestFindByNameFiltersBeforePaging(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	tenant, err := s.CreateTenant(ctx, "raa10p-"+run, "raa10p", nil)
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}

	viewerIdentity, err := s.CreateIdentity(ctx, "raa10p-viewer-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create viewer identity: %v", err)
	}

	viewer, err := s.AddMembership(ctx, viewerIdentity.ID, tenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat viewer: %v", err)
	}

	strangerIdentity, err := s.CreateIdentity(ctx, "raa10p-stranger-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create stranger identity: %v", err)
	}

	stranger, err := s.AddMembership(ctx, strangerIdentity.ID, tenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat stranger: %v", err)
	}

	node := "raa10p-node-" + run
	// Three visible (owned by the viewer) and seven invisible (owned by
	// the stranger, no grant, no sponsorship) — a tenant of ten of which
	// only three are the viewer's to see.
	var visibleNames []string
	for i := 0; i < 3; i++ {
		ns := "raa10p-visible-" + run + "-" + string(rune('a'+i))
		pinNamespaceForFind(t, s, ctx, node, ns, tenant.ID, &viewer.ID)
		visibleNames = append(visibleNames, ns)
		time.Sleep(time.Millisecond) // pinned_at ordering must be stable
	}

	for i := 0; i < 7; i++ {
		ns := "raa10p-hidden-" + run + "-" + string(rune('a'+i))
		pinNamespaceForFind(t, s, ctx, node, ns, tenant.ID, &stranger.ID)
		time.Sleep(time.Millisecond)
	}

	firstPage, err := s.FindByName(ctx, tenant.ID, "", "", viewer.ID, 2, 0, "")
	if err != nil {
		t.Fatalf("first page: %v", err)
	}

	if len(firstPage) != 2 {
		t.Fatalf("first page (limit=2) = %d rows, want exactly 2 — a short page means paging ran before the wall", len(firstPage))
	}

	secondPage, err := s.FindByName(ctx, tenant.ID, "", "", viewer.ID, 2, 2, "")
	if err != nil {
		t.Fatalf("second page: %v", err)
	}

	if len(secondPage) != 1 {
		t.Fatalf("second page (offset=2, limit=2) = %d rows, want exactly 1 (the narrowed set holds 3)", len(secondPage))
	}

	seen := map[string]bool{}
	for _, m := range append(append([]NamespaceMeta{}, firstPage...), secondPage...) {
		if seen[m.Namespace] {
			t.Fatalf("namespace %q appeared on more than one page", m.Namespace)
		}

		seen[m.Namespace] = true

		found := false
		for _, want := range visibleNames {
			found = found || want == m.Namespace
		}

		if !found {
			t.Fatalf("page contained %q, which is not one of the viewer's own namespaces", m.Namespace)
		}
	}

	if len(seen) != 3 {
		t.Fatalf("both pages together named %d distinct namespaces, want all 3 visible ones", len(seen))
	}
}

// TestBumpSettingsEpochAlwaysAdvances is D-A9's persistence half
// (RFC-0019 §15.5/§15.10, amended 2026-09-13): every call advances the
// epoch by exactly one, and SettingsEpoch reads back the same value
// without changing it — the property the API layer relies on to keep
// handleGroupSettings and the heartbeat ack reporting identically.
func TestBumpSettingsEpochAlwaysAdvances(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()

	before, err := s.SettingsEpoch(ctx)
	if err != nil {
		t.Fatalf("settings epoch (before): %v", err)
	}

	first, err := s.BumpSettingsEpoch(ctx)
	if err != nil || first != before+1 {
		t.Fatalf("first bump = %d, %v, want %d, nil", first, err, before+1)
	}

	second, err := s.BumpSettingsEpoch(ctx)
	if err != nil || second != first+1 {
		t.Fatalf("second bump = %d, %v, want %d, nil", second, err, first+1)
	}

	if read, err := s.SettingsEpoch(ctx); err != nil || read != second {
		t.Fatalf("settings epoch (after) = %d, %v, want %d, nil", read, err, second)
	}
}

// TestApplicationCORSOriginsRoundTripAndValidateKind is D-A9's own-list
// store half (RFC-0019 §15.5, amended): an application's list round
// trips exactly, SetApplicationCORSOrigins refuses (ok=false) a target
// that is not kind 'application', and ApplicationCORSOriginsOf reports
// which of "no such identity" and "not an application" applies.
func TestApplicationCORSOriginsRoundTripAndValidateKind(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	app, err := s.CreateIdentity(ctx, "raa9-app-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application identity: %v", err)
	}

	person, err := s.CreateIdentity(ctx, "raa9-person-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create person identity: %v", err)
	}

	origins, isApp, found, err := s.ApplicationCORSOriginsOf(ctx, app.ID)
	if err != nil || !found || !isApp || len(origins) != 0 {
		t.Fatalf("fresh application origins = %v, isApp=%v, found=%v, %v", origins, isApp, found, err)
	}

	want := []string{"https://app.example.com", "http://localhost:3000"}
	if ok, err := s.SetApplicationCORSOrigins(ctx, app.ID, want); err != nil || !ok {
		t.Fatalf("set application origins: ok=%v, %v", ok, err)
	}

	got, isApp, found, err := s.ApplicationCORSOriginsOf(ctx, app.ID)
	if err != nil || !found || !isApp || len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("application origins after set = %v, isApp=%v, found=%v, %v, want %v", got, isApp, found, err, want)
	}

	if ok, err := s.SetApplicationCORSOrigins(ctx, person.ID, want); err != nil || ok {
		t.Fatalf("set origins on a non-application identity: ok=%v, %v, want false, nil", ok, err)
	}

	if _, isApp, found, err := s.ApplicationCORSOriginsOf(ctx, person.ID); err != nil || !found || isApp {
		t.Fatalf("origins of a person identity: isApp=%v, found=%v, %v, want false, true, nil", isApp, found, err)
	}

	if _, _, found, err := s.ApplicationCORSOriginsOf(ctx, "00000000-0000-0000-0000-000000000000"); err != nil || found {
		t.Fatalf("origins of an unknown identity: found=%v, %v, want false, nil", found, err)
	}
}

// TestApplicationOriginsUnionAndByTenant is D-A9's settings-pull shape
// (RFC-0019 §15.5/§15.10, amended): the union carries every LIVE
// application's origins (deduplicated is the API layer's job, not the
// store's — this store method may repeat an origin two applications
// both registered), byTenant maps each tenant's slug to the origins of
// the application that CREATED it, and a REVOKED application's rows drop
// out of both.
func TestApplicationOriginsUnionAndByTenant(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	clusterTenant, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("cluster tenant lookup: %v", err)
	}

	app, err := s.CreateIdentity(ctx, "raa9-union-app-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application identity: %v", err)
	}

	seat, err := s.AddMembership(ctx, app.ID, clusterTenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat application: %v", err)
	}

	if ok, err := s.SetApplicationCORSOrigins(ctx, app.ID, []string{"https://raa9-union.example"}); err != nil || !ok {
		t.Fatalf("set application origins: ok=%v, %v", ok, err)
	}

	made, err := s.CreateTenant(ctx, "raa9-union-t-"+run, "union", &seat.ID)
	if err != nil {
		t.Fatalf("create tenant with provenance: %v", err)
	}

	union, byTenant, err := s.ApplicationOrigins(ctx)
	if err != nil {
		t.Fatalf("application origins: %v", err)
	}

	if !containsString(union, "https://raa9-union.example") {
		t.Fatalf("union = %v, want it to contain the live application's origin", union)
	}

	if got := byTenant[made.Slug]; len(got) != 1 || got[0] != "https://raa9-union.example" {
		t.Fatalf("byTenant[%s] = %v, want [https://raa9-union.example]", made.Slug, got)
	}

	if _, err := s.RetireMembership(ctx, clusterTenant.ID, app.Username); err != nil {
		t.Fatalf("retire application: %v", err)
	}

	union, byTenant, err = s.ApplicationOrigins(ctx)
	if err != nil {
		t.Fatalf("application origins after revoke: %v", err)
	}

	if containsString(union, "https://raa9-union.example") {
		t.Fatalf("union after revoke = %v, want the revoked application's origin gone", union)
	}

	if _, present := byTenant[made.Slug]; present {
		t.Fatalf("byTenant after revoke still names %s", made.Slug)
	}
}

// TestRevokeBumpsTheSettingsEpoch is D-A9's convergence half on the path
// nobody calls explicitly: revoking (and purging) an application whose
// origin list is non-empty drops its origins from what every member
// enforces, and nothing else about a revoke moves any group's own
// settings_version — so without a bump here the revoked portal's origin
// would keep working on every member until some unrelated setting
// happened to change. An application with NO origins moves nothing.
func TestRevokeBumpsTheSettingsEpoch(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	clusterTenant, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("cluster tenant lookup: %v", err)
	}

	seatApp := func(name string, origins []string) Identity {
		t.Helper()
		app, err := s.CreateIdentity(ctx, name, "application", nil)
		if err != nil {
			t.Fatalf("create application identity: %v", err)
		}

		if _, err := s.AddMembership(ctx, app.ID, clusterTenant.ID, false, nil); err != nil {
			t.Fatalf("seat application: %v", err)
		}

		if len(origins) > 0 {
			if ok, err := s.SetApplicationCORSOrigins(ctx, app.ID, origins); err != nil || !ok {
				t.Fatalf("set application origins: ok=%v, %v", ok, err)
			}
		}

		return app
	}

	quiet := seatApp("raa9-epoch-quiet-"+run, nil)
	before, err := s.SettingsEpoch(ctx)
	if err != nil {
		t.Fatalf("settings epoch: %v", err)
	}

	if _, err := s.RetireMembership(ctx, clusterTenant.ID, quiet.Username); err != nil {
		t.Fatalf("retire the origin-less application: %v", err)
	}

	if after, err := s.SettingsEpoch(ctx); err != nil || after != before {
		t.Fatalf("epoch after revoking an application with no origins = %d (was %d), %v; want unchanged", after, before, err)
	}

	loud := seatApp("raa9-epoch-loud-"+run, []string{"https://raa9-epoch.example"})
	before, err = s.SettingsEpoch(ctx)
	if err != nil {
		t.Fatalf("settings epoch: %v", err)
	}

	if _, err := s.RetireMembership(ctx, clusterTenant.ID, loud.Username); err != nil {
		t.Fatalf("retire the application with origins: %v", err)
	}

	afterRevoke, err := s.SettingsEpoch(ctx)
	if err != nil {
		t.Fatalf("settings epoch after revoke: %v", err)
	}

	if afterRevoke != before+1 {
		t.Fatalf("epoch after revoking an application with origins = %d, want %d", afterRevoke, before+1)
	}

	if _, err := s.PurgeMembership(ctx, clusterTenant.ID, loud.Username); err != nil {
		t.Fatalf("purge: %v", err)
	}

	if afterPurge, err := s.SettingsEpoch(ctx); err != nil || afterPurge != afterRevoke+1 {
		t.Fatalf("epoch after purge = %d, want %d, %v", afterPurge, afterRevoke+1, err)
	}
}

// TestApplicationOriginsNarrowsATenantOfAnApplicationWithNoOrigins is the
// tighter check's fail-safe: a tenant created by an application that has
// registered NO origin still gets its own (empty) entry in byTenant.
// Leaving it out would mean "fall back to the union", and the union
// carries every OTHER application's origins — so a portal belonging to a
// different application would reach this tenant's data.
func TestApplicationOriginsNarrowsATenantOfAnApplicationWithNoOrigins(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	clusterTenant, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("cluster tenant lookup: %v", err)
	}

	silent, err := s.CreateIdentity(ctx, "raa9-silent-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application identity: %v", err)
	}

	seat, err := s.AddMembership(ctx, silent.ID, clusterTenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat application: %v", err)
	}

	made, err := s.CreateTenant(ctx, "raa9-silent-t-"+run, "silent", &seat.ID)
	if err != nil {
		t.Fatalf("create tenant with provenance: %v", err)
	}

	_, byTenant, err := s.ApplicationOrigins(ctx)
	if err != nil {
		t.Fatalf("application origins: %v", err)
	}

	got, present := byTenant[made.Slug]
	if !present {
		t.Fatalf("byTenant has no entry for %s; absence means the union applies, which is every other application's origins", made.Slug)
	}

	if len(got) != 0 {
		t.Fatalf("byTenant[%s] = %v, want empty (this application registered nothing)", made.Slug, got)
	}
}

func containsString(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}

	return false
}
