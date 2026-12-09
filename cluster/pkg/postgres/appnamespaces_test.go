// appnamespaces_test.go — the store-level oracles for the RFC-0019
// amendment (application-managed namespaces): StampNamespaceCreator's
// no-overwrite guarantee and NamespacesCreatedBy's tenant+membership
// filter, q, and order — run against the REAL schema (the api-package
// fake only mirrors these rules). See pgStore: skips when no test
// Postgres is reachable.
package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestStampNamespaceCreatorNeverOverwrites is the amendment's own named
// property: the confinement key is stamped ONCE, at creation, and a later
// call — from any seat, including a different one — is a no-op, never a
// takeover.
func TestStampNamespaceCreatorNeverOverwrites(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	tenant, err := s.CreateTenant(ctx, "rfc19a-stamp-"+run, "stamp", nil)
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}

	clusterTenant, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("cluster tenant lookup: %v", err)
	}

	app1, err := s.CreateIdentity(ctx, "rfc19a-stamp-app1-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application 1: %v", err)
	}

	seat1, err := s.AddMembership(ctx, app1.ID, clusterTenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat application 1: %v", err)
	}

	app2, err := s.CreateIdentity(ctx, "rfc19a-stamp-app2-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application 2: %v", err)
	}

	seat2, err := s.AddMembership(ctx, app2.ID, clusterTenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat application 2: %v", err)
	}

	ns, _ := pinnedNamespace(t, s, "rfc19a-stamp-"+run)
	if err := s.SetNamespaceOwner(ctx, ns, tenant.ID, nil); err != nil {
		t.Fatalf("set namespace owner: %v", err)
	}

	// Before any stamp: pinned, but no creator.
	tid, createdBy, ok, err := s.NamespaceCreator(ctx, ns)
	if err != nil || !ok || tid != tenant.ID || createdBy != nil {
		t.Fatalf("NamespaceCreator before stamp = %q, %v, %v, %v, want %s, nil, true, nil", tid, createdBy, ok, err, tenant.ID)
	}

	stamped, err := s.StampNamespaceCreator(ctx, ns, seat1.ID)
	if err != nil || !stamped {
		t.Fatalf("stamp creator = %v, %v, want true, nil", stamped, err)
	}

	_, createdBy, ok, err = s.NamespaceCreator(ctx, ns)
	if err != nil || !ok || createdBy == nil || *createdBy != seat1.ID {
		t.Fatalf("NamespaceCreator after first stamp = %v, %v, %v, want %s, true, nil", createdBy, ok, err, seat1.ID)
	}

	// A second stamp — even from a different seat — is a no-op, not a
	// takeover: the confinement key must never move once written.
	stamped, err = s.StampNamespaceCreator(ctx, ns, seat2.ID)
	if err != nil || stamped {
		t.Fatalf("second stamp = %v, %v, want false (it stamped nothing), nil", stamped, err)
	}

	_, createdBy, _, err = s.NamespaceCreator(ctx, ns)
	if err != nil || createdBy == nil || *createdBy != seat1.ID {
		t.Fatalf("NamespaceCreator after second stamp = %v, %v, want unchanged %s", createdBy, err, seat1.ID)
	}

	// A namespace with no creator at all reports ok=true, createdBy=nil —
	// distinguishable from "not pinned" (ok=false).
	unstamped, _ := pinnedNamespace(t, s, "rfc19a-stamp-unstamped-"+run)
	_, createdBy, ok, err = s.NamespaceCreator(ctx, unstamped)
	if err != nil || !ok || createdBy != nil {
		t.Fatalf("NamespaceCreator of an operator-pinned namespace = %v, %v, %v, want nil, true, nil", createdBy, ok, err)
	}

	if _, _, ok, err := s.NamespaceCreator(ctx, "rfc19a-stamp-does-not-exist-"+run); err != nil || ok {
		t.Fatalf("NamespaceCreator of an unpinned namespace = %v, %v, want false, nil", ok, err)
	}
}

// TestNamespacesCreatedByFiltersTenantAndMembershipAndHonoursQAndOrder is
// the amendment's list oracle (GET /api/v1/tenant/namespaces' store
// half): the tenant AND the calling seat both narrow the result — a
// namespace this seat made in ANOTHER tenant, one another seat made in
// THIS tenant, and an operator-created namespace (no creator at all) must
// all stay excluded — and q / order compose with that narrowing rather
// than replacing it.
func TestNamespacesCreatedByFiltersTenantAndMembershipAndHonoursQAndOrder(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	tenantA, err := s.CreateTenant(ctx, "rfc19a-nb-a-"+run, "a", nil)
	if err != nil {
		t.Fatalf("create tenant A: %v", err)
	}

	tenantB, err := s.CreateTenant(ctx, "rfc19a-nb-b-"+run, "b", nil)
	if err != nil {
		t.Fatalf("create tenant B: %v", err)
	}

	clusterTenant, _, err := s.TenantBySlug(ctx, ClusterTenantSlug)
	if err != nil {
		t.Fatalf("cluster tenant lookup: %v", err)
	}

	app, err := s.CreateIdentity(ctx, "rfc19a-nb-app-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create application: %v", err)
	}

	seat, err := s.AddMembership(ctx, app.ID, clusterTenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat application: %v", err)
	}

	otherApp, err := s.CreateIdentity(ctx, "rfc19a-nb-other-"+run, "application", nil)
	if err != nil {
		t.Fatalf("create other application: %v", err)
	}

	otherSeat, err := s.AddMembership(ctx, otherApp.ID, clusterTenant.ID, false, nil)
	if err != nil {
		t.Fatalf("seat other application: %v", err)
	}

	node := "rfc19a-nb-node-" + run
	mineAlpha := "rfc19a-nb-mine-alpha-" + run
	mineBeta := "rfc19a-nb-mine-beta-" + run
	inOtherTenant := "rfc19a-nb-other-tenant-" + run // this seat's own, but tenant B — must be excluded
	byOtherApp := "rfc19a-nb-other-app-" + run       // tenant A, but the OTHER seat's own — must be excluded
	operatorMade := "rfc19a-nb-operator-" + run      // tenant A, no creator at all — must be excluded

	pinNamespaceForFind(t, s, ctx, node, mineAlpha, tenantA.ID, nil)
	pinNamespaceForFind(t, s, ctx, node, mineBeta, tenantA.ID, nil)
	pinNamespaceForFind(t, s, ctx, node, inOtherTenant, tenantB.ID, nil)
	pinNamespaceForFind(t, s, ctx, node, byOtherApp, tenantA.ID, nil)
	pinNamespaceForFind(t, s, ctx, node, operatorMade, tenantA.ID, nil)

	for ns, creator := range map[string]string{
		mineAlpha:     seat.ID,
		mineBeta:      seat.ID,
		inOtherTenant: seat.ID,
		byOtherApp:    otherSeat.ID,
	} {
		if _, err := s.StampNamespaceCreator(ctx, ns, creator); err != nil {
			t.Fatalf("stamp creator of %s: %v", ns, err)
		}
	}
	// operatorMade is deliberately left unstamped.

	if err := s.SetNamespaceDisplayName(ctx, mineAlpha, "Alpha Widgets"); err != nil {
		t.Fatalf("name alpha: %v", err)
	}

	if err := s.SetNamespaceDisplayName(ctx, mineBeta, "Beta Gadgets"); err != nil {
		t.Fatalf("name beta: %v", err)
	}

	mine, err := s.NamespacesCreatedBy(ctx, tenantA.ID, seat.ID, "", "", 0)
	if err != nil {
		t.Fatalf("namespaces created by: %v", err)
	}

	got := map[string]bool{}
	for _, m := range mine {
		got[m.Namespace] = true
	}

	if len(mine) != 2 || !got[mineAlpha] || !got[mineBeta] {
		t.Fatalf("NamespacesCreatedBy(tenantA, seat) = %v, want exactly [%s %s]", namesOf(mine), mineAlpha, mineBeta)
	}

	for _, m := range mine {
		if m.CreatedByMembershipID == nil || *m.CreatedByMembershipID != seat.ID {
			t.Fatalf("%s: created_by_membership_id = %v, want %s", m.Namespace, m.CreatedByMembershipID, seat.ID)
		}
	}

	// q narrows by a case-insensitive substring of the display name.
	byQ, err := s.NamespacesCreatedBy(ctx, tenantA.ID, seat.ID, "widgets", "", 0)
	if err != nil {
		t.Fatalf("namespaces created by (q=widgets): %v", err)
	}

	if len(byQ) != 1 || byQ[0].Namespace != mineAlpha {
		t.Fatalf("q=widgets = %v, want exactly [%s]", namesOf(byQ), mineAlpha)
	}

	// order=last_append: beta's rise is later than alpha's.
	earlyAt := time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC)
	lateAt := earlyAt.Add(time.Hour)
	if err := s.RecordAppends(ctx, node, cluster.RoleReplica, map[string]int64{mineAlpha: 1}, earlyAt); err != nil {
		t.Fatalf("record appends (alpha): %v", err)
	}

	if err := s.RecordAppends(ctx, node, cluster.RoleReplica, map[string]int64{mineBeta: 2}, lateAt); err != nil {
		t.Fatalf("record appends (beta): %v", err)
	}

	ordered, err := s.NamespacesCreatedBy(ctx, tenantA.ID, seat.ID, "", "last_append", 0)
	if err != nil {
		t.Fatalf("namespaces created by (order=last_append): %v", err)
	}

	if len(ordered) != 2 || ordered[0].Namespace != mineBeta || ordered[1].Namespace != mineAlpha {
		t.Fatalf("order=last_append = %v, want [%s %s]", namesOf(ordered), mineBeta, mineAlpha)
	}
}
