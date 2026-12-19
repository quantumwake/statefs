package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// The namespace trash (trash.go) against a real Postgres (compose, or
// TEST_PG_DSN). Each test names its own tenant, group and namespaces from
// one run suffix, and moves the store's clock instead of waiting.

type trashFixture struct {
	t      *testing.T
	s      *Store
	ctx    context.Context
	run    string
	group  string
	tenant Tenant
	owner  string
	now    time.Time
}

func newTrashFixture(t *testing.T) *trashFixture {
	t.Helper()
	s := pgStore(t)
	f := &trashFixture{t: t, s: s, ctx: context.Background(), run: fmt.Sprintf("%d", time.Now().UnixNano()), now: time.Now()}
	s.clock = func() time.Time { return f.now }
	f.group = "trash-g-" + f.run
	if err := s.Register(f.ctx, cluster.Node{ID: f.group, BaseURL: "http://" + f.group}); err != nil {
		t.Fatal(err)
	}

	tenant, err := s.CreateTenant(f.ctx, "trash-t-"+f.run, "Trash", nil)
	if err != nil {
		t.Fatal(err)
	}

	f.tenant = tenant
	ident, err := s.CreateIdentity(f.ctx, "trash-u-"+f.run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	m, err := s.AddMembership(f.ctx, ident.ID, tenant.ID, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	f.owner = m.ID
	return f
}

// ns pins a namespace in the fixture's group, owned by its member.
func (f *trashFixture) ns(name string) string {
	f.t.Helper()
	ns := "trash-" + name + "-" + f.run
	if _, err := f.s.Pin(f.ctx, ns, f.group); err != nil {
		f.t.Fatal(err)
	}

	owner := f.owner
	if ok, err := f.s.ClaimNamespace(f.ctx, ns, f.tenant.ID, &owner, nil); err != nil || !ok {
		f.t.Fatalf("claim %s: %v %v", ns, ok, err)
	}

	if err := f.s.SetScope(f.ctx, ns, map[string]any{"tenant": f.tenant.Slug, "run": f.run}, false); err != nil {
		f.t.Fatal(err)
	}

	return ns
}

func (f *trashFixture) settingsVersion() int64 {
	f.t.Helper()
	var v int64
	if err := f.s.db.QueryRowContext(f.ctx, `SELECT settings_version FROM statefs_cluster_node WHERE node_id = $1`, f.group).Scan(&v); err != nil {
		f.t.Fatal(err)
	}

	return v
}

func (f *trashFixture) meta(ns string) NamespaceMeta {
	f.t.Helper()
	meta, ok, err := f.s.NamespaceMetaOf(f.ctx, ns)
	if err != nil || !ok {
		f.t.Fatalf("meta %s: %v %v", ns, ok, err)
	}

	return meta
}

func TestTrashStoreLifecycle(t *testing.T) {
	f := newTrashFixture(t)
	ns := f.ns("life")
	v0 := f.settingsVersion()

	rec, err := f.s.TrashNamespace(f.ctx, ns, &f.owner)
	if err != nil {
		t.Fatal(err)
	}

	if !rec.PurgeAfter.Equal(rec.DeletedAt.Add(30*24*time.Hour)) || rec.DeletedByMembershipID == nil || *rec.DeletedByMembershipID != f.owner {
		t.Fatalf("trash record: %+v", rec)
	}

	if f.settingsVersion() != v0+1 {
		t.Fatalf("trash did not bump the group's settings_version (%d -> %d)", v0, f.settingsVersion())
	}

	meta := f.meta(ns)
	if !meta.Cordoned || meta.DeletedAt == nil || meta.PurgeAfter == nil {
		t.Fatalf("meta after trash: %+v", meta)
	}

	settings := f.settingsFor(ns)
	if !settings.Cordoned {
		t.Fatal("the settings pull does not carry the cordon")
	}

	// Again: the existing record, and no second bump.
	again, err := f.s.TrashNamespace(f.ctx, ns, nil)
	if !errors.Is(err, ErrNamespaceAlreadyDeleted) || !again.PurgeAfter.Equal(rec.PurgeAfter) {
		t.Fatalf("second trash: %v %+v", err, again)
	}

	// Hidden from every listing.
	f.assertHidden(ns, true)

	listed, err := f.s.ListTrash(f.ctx, f.tenant.ID, "")
	if err != nil || len(listed) != 1 || listed[0].Namespace != ns {
		t.Fatalf("ListTrash (admin) = %+v %v", listed, err)
	}

	mine, err := f.s.ListTrash(f.ctx, f.tenant.ID, f.owner)
	if err != nil || len(mine) != 1 {
		t.Fatalf("ListTrash (owner) = %+v %v", mine, err)
	}

	others, err := f.s.ListTrash(f.ctx, f.tenant.ID, "00000000-0000-0000-0000-000000000000")
	if err != nil || len(others) != 0 {
		t.Fatalf("ListTrash (another seat) = %+v %v", others, err)
	}

	if _, err := f.s.RestoreNamespace(f.ctx, ns); err != nil {
		t.Fatal(err)
	}

	meta = f.meta(ns)
	if meta.Cordoned || meta.DeletedAt != nil {
		t.Fatalf("meta after restore: %+v", meta)
	}

	if meta.OwnerMembershipID == nil || *meta.OwnerMembershipID != f.owner || meta.TenantID != f.tenant.ID {
		t.Fatalf("restore lost the owner or tenant: %+v", meta)
	}

	f.assertHidden(ns, false)
	if _, err := f.s.RestoreNamespace(f.ctx, ns); !errors.Is(err, ErrNamespaceNotDeleted) {
		t.Fatalf("restore of a live namespace: %v", err)
	}
}

func (f *trashFixture) settingsFor(ns string) cluster.NamespaceSettings {
	f.t.Helper()
	_, all, err := f.s.NamespaceSettingsByNode(f.ctx, f.group)
	if err != nil {
		f.t.Fatal(err)
	}

	for _, s := range all {
		if s.Namespace == ns {
			return s
		}
	}

	f.t.Fatalf("no settings for %s", ns)
	return cluster.NamespaceSettings{}
}

// assertHidden checks every listing the trash must leave.
func (f *trashFixture) assertHidden(ns string, hidden bool) {
	f.t.Helper()
	has := func(metas []NamespaceMeta) bool {
		for _, m := range metas {
			if m.Namespace == ns {
				return true
			}
		}

		return false
	}

	byScope, err := f.s.FindByScope(f.ctx, map[string]any{"run": f.run}, 100, "", "", f.tenant.ID)
	if err != nil {
		f.t.Fatal(err)
	}

	byName, err := f.s.FindByName(f.ctx, f.tenant.ID, "", "", "", 100, 0, "")
	if err != nil {
		f.t.Fatal(err)
	}

	tenantList, err := f.s.TenantNamespaces(f.ctx, f.tenant.ID, 100)
	if err != nil {
		f.t.Fatal(err)
	}

	rows, _, err := f.s.FindNamespaces(f.ctx, NamespaceListFilter{TenantID: f.tenant.ID})
	if err != nil {
		f.t.Fatal(err)
	}

	var operatorRows []NamespaceMeta
	for _, r := range rows {
		operatorRows = append(operatorRows, r.NamespaceMeta)
	}

	total, _, err := f.s.TenantNamespaceStats(f.ctx, f.tenant.ID)
	if err != nil {
		f.t.Fatal(err)
	}

	for name, got := range map[string]bool{
		"FindByScope": has(byScope), "FindByName": has(byName), "TenantNamespaces": has(tenantList),
		"FindNamespaces": has(operatorRows), "TenantNamespaceStats": total > 0,
	} {
		if got == hidden {
			f.t.Errorf("%s lists %s = %v, want hidden=%v", name, ns, got, hidden)
		}
	}
}

func TestTrashStoreRestoresThePriorCordon(t *testing.T) {
	f := newTrashFixture(t)
	ns := f.ns("frozen")
	if err := f.s.SetCordon(f.ctx, ns, true); err != nil {
		t.Fatal(err)
	}

	if _, err := f.s.TrashNamespace(f.ctx, ns, nil); err != nil {
		t.Fatal(err)
	}

	rec, err := f.s.RestoreNamespace(f.ctx, ns)
	if err != nil || !rec.CordonedBeforeDelete {
		t.Fatalf("restore: %+v %v", rec, err)
	}

	if !f.meta(ns).Cordoned {
		t.Fatal("restore thawed a namespace that was cordoned before its delete")
	}
}

func TestTrashStoreWindowAndPurgeClaim(t *testing.T) {
	f := newTrashFixture(t)
	ns := f.ns("old")
	if _, err := f.s.TrashNamespace(f.ctx, ns, nil); err != nil {
		t.Fatal(err)
	}

	if due := f.due(ns); due {
		t.Fatal("due inside the window")
	}

	if ok, err := f.s.ClaimPurge(f.ctx, ns, true); err != nil || ok {
		t.Fatalf("the sweep claimed inside the window: %v %v", ok, err)
	}

	// Past purge_after: restore refused, due, claimable once.
	f.now = f.now.Add(31 * 24 * time.Hour)
	if _, err := f.s.RestoreNamespace(f.ctx, ns); !errors.Is(err, ErrRestoreWindowClosed) {
		t.Fatalf("restore after the window: %v", err)
	}

	if !f.due(ns) {
		t.Fatal("not due after the window")
	}

	if ok, err := f.s.ClaimPurge(f.ctx, ns, true); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	if ok, _ := f.s.ClaimPurge(f.ctx, ns, true); ok {
		t.Fatal("a second runner claimed inside the lease")
	}

	if f.due(ns) {
		t.Fatal("due while the lease is held")
	}

	// A runner that died: the lease lapses and the purge is due again.
	f.now = f.now.Add(PurgeLease + time.Second)
	if !f.due(ns) {
		t.Fatal("not due after the lease lapsed")
	}

	// The real teardown's unpin removes every trace.
	if err := f.s.Unpin(f.ctx, ns); err != nil {
		t.Fatal(err)
	}

	if _, found, err := f.s.TrashedNamespace(f.ctx, ns); err != nil || found {
		t.Fatalf("trash record after unpin: %v %v", found, err)
	}
}

func TestTrashStorePurgeNowBlocksRestore(t *testing.T) {
	f := newTrashFixture(t)
	ns := f.ns("now")
	if _, err := f.s.TrashNamespace(f.ctx, ns, nil); err != nil {
		t.Fatal(err)
	}

	if ok, err := f.s.ClaimPurge(f.ctx, ns, false); err != nil || !ok {
		t.Fatalf("purge-now claim inside the window: %v %v", ok, err)
	}

	if _, err := f.s.RestoreNamespace(f.ctx, ns); !errors.Is(err, ErrRestoreWindowClosed) {
		t.Fatalf("restore after a purge started: %v", err)
	}

	// A started purge is due for the sweep even inside the window, once
	// its lease lapses (a purge now whose fan-out failed must finish).
	f.now = f.now.Add(PurgeLease + time.Second)
	if !f.due(ns) {
		t.Fatal("a started purge is not due after its lease lapsed")
	}
}

func (f *trashFixture) due(ns string) bool {
	f.t.Helper()
	due, err := f.s.DuePurges(f.ctx, 1000)
	if err != nil {
		f.t.Fatal(err)
	}

	for _, d := range due {
		if d == ns {
			return true
		}
	}

	return false
}

func TestTrashStoreRetention(t *testing.T) {
	f := newTrashFixture(t)
	for _, bad := range []int{0, -1, 366} {
		if _, err := f.s.SetNamespaceRetentionDays(f.ctx, f.tenant.Slug, bad); !errors.Is(err, ErrRetentionOutOfRange) {
			t.Fatalf("%d days: %v", bad, err)
		}
	}

	// The CHECK constraint holds the same range below the API.
	if _, err := f.s.db.ExecContext(f.ctx, `UPDATE statefs_tenant SET namespace_retention_days = 0 WHERE id = $1`, f.tenant.ID); err == nil {
		t.Fatal("the schema accepted 0 days")
	}

	if found, err := f.s.SetNamespaceRetentionDays(f.ctx, "no-such-tenant-"+f.run, 7); err != nil || found {
		t.Fatalf("unknown tenant: %v %v", found, err)
	}

	if found, err := f.s.SetNamespaceRetentionDays(f.ctx, f.tenant.Slug, 7); err != nil || !found {
		t.Fatalf("set 7: %v %v", found, err)
	}

	seven := f.ns("seven")
	first, err := f.s.TrashNamespace(f.ctx, seven, nil)
	if err != nil || !first.PurgeAfter.Equal(first.DeletedAt.Add(7*24*time.Hour)) {
		t.Fatalf("7-day trash: %+v %v", first, err)
	}

	if _, err := f.s.SetNamespaceRetentionDays(f.ctx, f.tenant.Slug, 365); err != nil {
		t.Fatal(err)
	}

	still, _, err := f.s.TrashedNamespace(f.ctx, seven)
	if err != nil || !still.PurgeAfter.Equal(first.PurgeAfter) {
		t.Fatalf("changing the retention moved an existing date: %v -> %v (%v)", first.PurgeAfter, still.PurgeAfter, err)
	}

	if days, err := f.s.NamespaceRetentionDays(f.ctx, f.tenant.ID); err != nil || days != 365 {
		t.Fatalf("read back %d %v", days, err)
	}
}

// TestTrashMigrationMarksNothing: the migration is idempotent and leaves
// every existing pin live — nothing is purged on upgrade.
func TestTrashMigrationMarksNothing(t *testing.T) {
	f := newTrashFixture(t)
	ns := f.ns("pre-existing")
	if err := f.s.Migrate(f.ctx); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}

	if f.meta(ns).DeletedAt != nil {
		t.Fatal("a migration marked a live namespace deleted")
	}

	var trashed int
	if err := f.s.db.QueryRowContext(f.ctx,
		`SELECT count(*) FROM statefs_cluster_namespace_pin WHERE deleted_at IS NOT NULL AND namespace LIKE '%' || $1`, f.run).Scan(&trashed); err != nil {
		t.Fatal(err)
	}

	if trashed != 0 {
		t.Fatalf("%d rows trashed by the migration", trashed)
	}
}

// seat adds a member to the fixture's tenant and answers its membership.
func (f *trashFixture) seat(name string) Membership {
	f.t.Helper()
	ident, err := f.s.CreateIdentity(f.ctx, "trash-"+name+"-"+f.run, "person", nil)
	if err != nil {
		f.t.Fatal(err)
	}

	m, err := f.s.AddMembership(f.ctx, ident.ID, f.tenant.ID, false, nil)
	if err != nil {
		f.t.Fatal(err)
	}

	return m
}

// sponsorOwner makes sponsor the sponsor of the fixture's owner, with the
// access of an invitation ("" = no invitation, which SponsorOf reads as
// `own`).
func (f *trashFixture) sponsorOwner(sponsor Membership, access string) {
	f.t.Helper()
	var invitedBy *string
	if access != "" {
		inv, err := f.s.CreateInvitation(f.ctx, "trash-inv-"+access+"-"+f.run, Invitation{
			TenantID: f.tenant.ID, Kind: "agent", Caps: []string{"read"}, NamePrefix: "trash", UsesLeft: 1,
			SponsorID: &sponsor.ID, SponsorAccess: access, ExpiresAt: time.Now().Add(time.Hour),
		})
		if err != nil {
			f.t.Fatal(err)
		}

		invitedBy = &inv.ID
	}

	if _, err := f.s.db.ExecContext(f.ctx, `UPDATE statefs_membership SET sponsor_id = $2 WHERE id = $1`, f.owner, sponsor.ID); err != nil {
		f.t.Fatal(err)
	}

	if _, err := f.s.db.ExecContext(f.ctx,
		`UPDATE statefs_identity SET invited_by = $2 WHERE id = (SELECT identity_id FROM statefs_membership WHERE id = $1)`, f.owner, invitedBy); err != nil {
		f.t.Fatal(err)
	}

	if got, gotAccess, err := f.s.SponsorOf(f.ctx, f.owner); err != nil || got != sponsor.ID || (access != "" && gotAccess != access) {
		f.t.Fatalf("SponsorOf = %q %q %v, want %q %q", got, gotAccess, err, sponsor.ID, access)
	}
}

// TestTrashListOwnSponsorOnly: the trash list follows the trashed record
// (api trashVisibleTo): the owner's `own` sponsor sees the namespace, its
// `read` sponsor does not.
func TestTrashListOwnSponsorOnly(t *testing.T) {
	f := newTrashFixture(t)
	ns := f.ns("sponsored")
	if _, err := f.s.TrashNamespace(f.ctx, ns, &f.owner); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		access string
		want   int
	}{{"", 1}, {"own", 1}, {"read", 0}} {
		sponsor := f.seat("sp-" + tc.access + "x")
		f.sponsorOwner(sponsor, tc.access)
		got, err := f.s.ListTrash(f.ctx, f.tenant.ID, sponsor.ID)
		if err != nil || len(got) != tc.want {
			t.Fatalf("ListTrash (sponsor with access %q) = %+v %v, want %d rows", tc.access, got, err, tc.want)
		}
	}
}
