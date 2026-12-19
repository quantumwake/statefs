package api_test

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// fakeTrash is the in-memory TrashStore (api.TrashStore) the identity
// harness wires: the trash columns the real store keeps on the pin row,
// kept here beside fakeScopes (cordon) and fakeIdentity (ownership), which
// both consult it to hide trashed namespaces from their listings — the
// fake's version of the store's `deleted_at IS NULL` clauses.
//
// offset is the injectable clock (the real store's s.clock): tests move
// it past purge_after to exercise the sweep without waiting. Atomic,
// because the server's handler goroutines read it.
type fakeTrash struct {
	mu        sync.Mutex
	scopes    *fakeScopes
	ids       *fakeIdentity
	dir       cluster.Directory
	offset    atomic.Int64 // nanoseconds added to the wall clock
	deleted   map[string]postgres.TrashRecord
	claimed   map[string]time.Time
	retention map[string]int // tenant id -> days
	// trashErr makes TrashedNamespace fail.
	trashErr error
	// ignoreViewer makes ListTrash answer the tenant's whole trash for any
	// viewer: a store that does not narrow. A test sets it to prove that
	// the API's own filter (trashVisibleOnly) holds the wall alone.
	ignoreViewer bool
}

func newFakeTrash(scopes *fakeScopes, ids *fakeIdentity, dir cluster.Directory) *fakeTrash {
	return &fakeTrash{
		scopes: scopes, ids: ids, dir: dir,
		deleted: map[string]postgres.TrashRecord{}, claimed: map[string]time.Time{}, retention: map[string]int{},
	}
}

// now is the fake's clock: the wall clock plus the test's offset.
func (f *fakeTrash) now() time.Time { return time.Now().Add(time.Duration(f.offset.Load())) }

// advance moves the fake's clock forward by d.
func (f *fakeTrash) advance(d time.Duration) { f.offset.Add(int64(d)) }

// isDeleted is nil-safe so fakes built without a trash keep working.
func (f *fakeTrash) isDeleted(ns string) bool {
	if f == nil {
		return false
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.deleted[ns]
	return ok
}

// pinned mirrors "the pin row exists": a purge's Unpin removes it, and
// with it the trash record.
func (f *fakeTrash) pinned(ns string) (string, bool) {
	nodeID, ok, _ := f.dir.Lookup(context.Background(), ns)
	return nodeID, ok
}

func (f *fakeTrash) retentionOf(tenantID string) int {
	if days, ok := f.retention[tenantID]; ok {
		return days
	}

	return postgres.DefaultNamespaceRetentionDays
}

func (f *fakeTrash) TrashNamespace(_ context.Context, ns string, deletedBy *string) (postgres.TrashRecord, error) {
	nodeID, ok := f.pinned(ns)
	if !ok {
		return postgres.TrashRecord{}, postgres.ErrNamespaceNotPinned
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if rec, already := f.deleted[ns]; already {
		return rec, postgres.ErrNamespaceAlreadyDeleted
	}

	owner := f.ids.owners[ns]
	now := f.now().UTC()
	rec := postgres.TrashRecord{
		Namespace: ns, NodeID: nodeID, DisplayName: f.ids.names[ns], TenantID: owner[0],
		DeletedAt: now, DeletedByMembershipID: deletedBy,
		PurgeAfter:           now.Add(time.Duration(f.retentionOf(owner[0])) * 24 * time.Hour),
		CordonedBeforeDelete: f.scopes.cordoned[ns],
	}
	if owner[1] != "" {
		o := owner[1]
		rec.OwnerMembershipID = &o
	}

	if cb, ok := f.ids.createdBy[ns]; ok {
		rec.CreatedByMembershipID = &cb
	}

	f.deleted[ns] = rec
	f.scopes.cordoned[ns] = true
	f.scopes.settingsVersion++
	return rec, nil
}

func (f *fakeTrash) TrashedNamespace(_ context.Context, ns string) (postgres.TrashRecord, bool, error) {
	if f.trashErr != nil {
		return postgres.TrashRecord{}, false, f.trashErr
	}

	if _, ok := f.pinned(ns); !ok {
		f.mu.Lock()
		delete(f.deleted, ns)
		f.mu.Unlock()
		return postgres.TrashRecord{}, false, nil
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.deleted[ns]
	if ok {
		_, rec.PurgeStarted = f.claimed[ns]
	}

	return rec, ok, nil
}

func (f *fakeTrash) RestoreNamespace(_ context.Context, ns string) (postgres.TrashRecord, error) {
	if _, ok := f.pinned(ns); !ok {
		return postgres.TrashRecord{}, postgres.ErrNamespaceNotPinned
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.deleted[ns]
	if !ok {
		return postgres.TrashRecord{}, postgres.ErrNamespaceNotDeleted
	}

	if _, started := f.claimed[ns]; started || !rec.PurgeAfter.After(f.now()) {
		return postgres.TrashRecord{}, postgres.ErrRestoreWindowClosed
	}

	delete(f.deleted, ns)
	f.scopes.cordoned[ns] = rec.CordonedBeforeDelete
	f.scopes.settingsVersion++
	return postgres.TrashRecord{Namespace: ns, CordonedBeforeDelete: rec.CordonedBeforeDelete}, nil
}

func (f *fakeTrash) sorted(keep func(postgres.TrashRecord) bool) []postgres.TrashRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []postgres.TrashRecord{}
	for _, rec := range f.deleted {
		if keep(rec) {
			out = append(out, rec)
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Namespace < out[j].Namespace })
	return out
}

func (f *fakeTrash) ListTrash(_ context.Context, tenantID, viewer string) ([]postgres.TrashRecord, error) {
	return f.sorted(func(rec postgres.TrashRecord) bool {
		if rec.TenantID != tenantID || tenantID == "" {
			return false
		}

		if viewer == "" || f.ignoreViewer {
			return true
		}

		if rec.OwnerMembershipID == nil {
			return false
		}

		if *rec.OwnerMembershipID == viewer {
			return true
		}

		// An `own` sponsor only, as the store reads SponsorOf's access: a
		// `read` sponsor does not see the trashed record, so not the list.
		sponsor, access, _ := f.ids.SponsorOf(context.Background(), *rec.OwnerMembershipID)
		return sponsor == viewer && access == "own"
	}), nil
}

func (f *fakeTrash) TrashCreatedBy(_ context.Context, tenantID, membershipID string) ([]postgres.TrashRecord, error) {
	return f.sorted(func(rec postgres.TrashRecord) bool {
		return rec.TenantID == tenantID && rec.CreatedByMembershipID != nil && *rec.CreatedByMembershipID == membershipID
	}), nil
}

func (f *fakeTrash) DuePurges(_ context.Context, _ int) ([]string, error) {
	now := f.now()
	recs := f.sorted(func(rec postgres.TrashRecord) bool {
		_, started := f.claimed[rec.Namespace]
		return !rec.PurgeAfter.After(now) || started
	})

	out := make([]string, 0, len(recs))
	for _, rec := range recs {
		out = append(out, rec.Namespace)
	}

	return out, nil
}

func (f *fakeTrash) ClaimPurge(_ context.Context, ns string, due bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.deleted[ns]
	if !ok {
		return false, nil
	}

	now := f.now()
	at, started := f.claimed[ns]
	if started && now.Sub(at) < postgres.PurgeLease {
		return false, nil
	}

	if due && rec.PurgeAfter.After(now) && !started {
		return false, nil
	}

	f.claimed[ns] = now
	return true, nil
}

func (f *fakeTrash) NamespaceRetentionDays(_ context.Context, tenantID string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.retentionOf(tenantID), nil
}

func (f *fakeTrash) SetNamespaceRetentionDays(_ context.Context, slug string, days int) (bool, error) {
	if days < postgres.MinNamespaceRetentionDays || days > postgres.MaxNamespaceRetentionDays {
		return false, postgres.ErrRetentionOutOfRange
	}

	t, ok := f.ids.tenants[slug]
	if !ok {
		return false, nil
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.retention[t.ID] = days
	return true, nil
}
