// trash.go — the namespace trash: soft delete
// with a per-tenant retention window.
//
// The design: a deleted namespace is kept for a retention window
// (configurable per tenant, default 30 days) so a delete can be reverted;
// while deleted it takes no writes and carries an expiration date.
// Archived and deleted are different things: an archived namespace is
// still wanted.
//
// The lifecycle:
//
//	live --DELETE--> deleted --restore--> live
//	                    |
//	                    +--purge_after passes (sweep) or purge now--> purged (gone)
//
// While DELETED a namespace is:
//   - cordoned through the ordinary cordon (pin column + settings bump +
//     member fan-out), so every member refuses writes with 423;
//   - absent from every listing (scope search, name search, the operator
//     console's listing, the tenant graph, an application's own list),
//     except the trash listing (?deleted=true);
//   - readable by its owner (and the owner's `own` sponsor), the tenant's admins
//     and the operator — record, route and read-only tickets — and by
//     nobody else: grantees and other members get the same 404 as for a
//     name that does not exist (trashVisibleTo);
//   - still holding its name: a create with that name is refused (409
//     namespace_deleted with the purge date, to callers inside the tenant);
//   - refusing every lifecycle change except restore and purge now
//     (refuseIfTrashed: scope, cordon, durability, indexes, grants).
//
// Purge is the pre-trash teardown, unchanged (runTeardown: member fan-out,
// pending deletes, quarantine, unpin, grants). No record outlives it: the
// directory log line and the event feed say it happened, and the name
// quarantine (RFC-0029 I-6) keeps the name unusable for its window.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// TrashStore is the trash's store surface. The Postgres Store satisfies
// it; nil = no trash (the in-memory directory), and DELETE tears a
// namespace down at once, as it did before the trash existed.
type TrashStore interface {
	TrashNamespace(ctx context.Context, namespace string, deletedBy *string) (postgres.TrashRecord, error)
	TrashedNamespace(ctx context.Context, namespace string) (postgres.TrashRecord, bool, error)
	RestoreNamespace(ctx context.Context, namespace string) (postgres.TrashRecord, error)
	ListTrash(ctx context.Context, tenantID, viewer string) ([]postgres.TrashRecord, error)
	TrashCreatedBy(ctx context.Context, tenantID, membershipID string) ([]postgres.TrashRecord, error)
	DuePurges(ctx context.Context, limit int) ([]string, error)
	ClaimPurge(ctx context.Context, namespace string, due bool) (bool, error)
	NamespaceRetentionDays(ctx context.Context, tenantID string) (int, error)
	SetNamespaceRetentionDays(ctx context.Context, slug string, days int) (bool, error)
}

// WithTrash enables the namespace trash (soft delete + retention).
func (s *Server) WithTrash(store TrashStore) *Server {
	s.trash = store
	return s
}

// notInTrash is the one 404 every trash route gives for a name the caller
// may not see in the trash — absent, live, another tenant's, or a deleted
// namespace the caller neither owns nor administers. One wording, so the
// answer never tells those apart.
const notInTrash = "namespace not in the trash"

// trashEnabled answers 503 when the deployment has no trash store.
func (s *Server) trashEnabled(w http.ResponseWriter) bool {
	if s.trash == nil {
		writeError(w, http.StatusServiceUnavailable, "namespace trash not enabled")
		return false
	}

	return true
}

// deletingMembership answers the seat a delete is recorded against: the
// bearer's membership, or nil for the operator's credential.
func (s *Server) deletingMembership(r *http.Request) *string {
	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok || id.MembershipID == "" {
		return nil
	}

	m := id.MembershipID
	return &m
}

// daysLeft is the whole days until purgeAfter, rounded up, never negative.
func daysLeft(purgeAfter, now time.Time) int {
	left := purgeAfter.Sub(now)
	if left <= 0 {
		return 0
	}

	return int(math.Ceil(left.Hours() / 24))
}

// trashAnswer is the wire shape of one trashed namespace.
func trashAnswer(rec postgres.TrashRecord, now time.Time) map[string]any {
	return map[string]any{
		"namespace":                rec.Namespace,
		"display_name":             rec.DisplayName,
		"deleted_at":               rec.DeletedAt,
		"deleted_by":               rec.DeletedByMembershipID,
		"purge_after":              rec.PurgeAfter,
		"days_left":                daysLeft(rec.PurgeAfter, now),
		"owner_membership_id":      rec.OwnerMembershipID,
		"created_by_membership_id": rec.CreatedByMembershipID,
		"purge_started":            rec.PurgeStarted,
	}
}

// moveToTrash stamps the namespace deleted and cordons it (one store
// statement, which also bumps the group's settings so members pull the
// cordon), then pushes the cordon to the live members. The answer is 200
// {namespace, deleted_at, purge_after, ...}: a client learns the date it
// has until the purge. Deleting what is already in the trash is
// idempotent: the same 200 with the ORIGINAL dates and already=true.
func (s *Server) moveToTrash(w http.ResponseWriter, r *http.Request, ns string, deletedBy *string) {
	if s.refuseIfTransferring(w, r, ns) {
		return
	}

	rec, err := s.trash.TrashNamespace(r.Context(), ns, deletedBy)
	if errors.Is(err, postgres.ErrNamespaceAlreadyDeleted) {
		out := trashAnswer(rec, time.Now())
		out["already"] = true
		writeJSON(w, http.StatusOK, out)
		return
	}

	if errors.Is(err, postgres.ErrNamespaceNotPinned) {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	members := s.fanoutCordon(r.Context(), ns, true)
	s.RecordEvent("warn", rec.NodeID, "namespace-delete",
		"namespace "+ns+" moved to the trash; purge after "+rec.PurgeAfter.Format(time.RFC3339))
	s.logChange(r, "namespace moved to trash", s.namespaceOfChanger(r, ns), "namespace", ns, "node_id", rec.NodeID,
		"deleted_by", derefString(deletedBy), "purge_after", rec.PurgeAfter, "members", members)

	out := trashAnswer(rec, time.Now())
	out["members"] = members
	writeJSON(w, http.StatusOK, out)
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}

	return *p
}

// trashVisibleTo answers whether the caller may see a namespace that is in
// the trash at all: the operator's credential, or inside the namespace's
// tenant an admin seat, the owner, or the owner's sponsor. Everyone else
// — grantees and every other member — sees nothing (admins and owners
// can still read a deleted namespace). An application is handled on its own routes
// (applicationOwnsNamespace) and sees nothing here.
func (s *Server) trashVisibleTo(r *http.Request, nsTenant string, owner *string) bool {
	if s.identity == nil {
		return true
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok {
		return true // the operator's own credential; the route's wall already ran
	}

	if id.TenantSlug == postgres.ClusterTenantSlug {
		return false
	}

	if nsTenant != "" && nsTenant != id.TenantID {
		return false
	}

	if id.IsAdmin {
		return true
	}

	if owner != nil && *owner == id.MembershipID {
		return true
	}

	return owner != nil && s.sponsorOwns(r, actor{Identity: id}, owner)
}

// namespaceTrashed answers whether ns is in the trash (false with no
// trash store).
func (s *Server) namespaceTrashed(ctx context.Context, ns string) (bool, error) {
	if s.trash == nil {
		return false, nil
	}

	_, found, err := s.trash.TrashedNamespace(ctx, ns)
	return found, err
}

// trashHides answers whether ns is in the trash AND this caller may not
// see it — the read routes' (record, route, ticket) one question. A store
// error hides (fails closed) and is logged.
func (s *Server) trashHides(r *http.Request, ns string) bool {
	if s.trash == nil {
		return false
	}

	rec, found, err := s.trash.TrashedNamespace(r.Context(), ns)
	if err != nil {
		s.log.Error("trash lookup failed", "namespace", ns, "error", err)
		return true
	}

	return found && !s.trashVisibleTo(r, rec.TenantID, rec.OwnerMembershipID)
}

// refuseIfTrashed answers 409 namespace_deleted for a lifecycle change on
// a namespace in the trash (scope, cordon, durability, indexes, grants):
// only restore and purge now act on it. Uncordon matters most — it would
// otherwise reopen writes on a deleted namespace. true = refused.
func (s *Server) refuseIfTrashed(w http.ResponseWriter, r *http.Request, ns string) bool {
	if s.trash == nil {
		return false
	}

	rec, found, err := s.trash.TrashedNamespace(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return true
	}

	if !found {
		return false
	}

	writeJSON(w, http.StatusConflict, map[string]any{
		"error": "namespace is deleted; restore it first", "code": "namespace_deleted",
		"namespace": ns, "purge_after": rec.PurgeAfter,
	})
	return true
}

// refuseDeletedName is the create path's answer for a name that sits in
// the trash: 409 namespace_deleted with the purge date. Only for a caller
// inside the namespace's tenant (or the operator); anyone else gets the
// create path's ordinary "not available" refusal, which says nothing about
// the name's state. true = answered.
func (s *Server) refuseDeletedName(w http.ResponseWriter, r *http.Request, ns string) bool {
	if s.trash == nil {
		return false
	}

	rec, found, err := s.trash.TrashedNamespace(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return true
	}

	if !found {
		return false
	}

	writeJSON(w, http.StatusConflict, map[string]any{
		"error": "this name belongs to a deleted namespace; restore it, or wait for the purge", "code": "namespace_deleted",
		"namespace": ns, "purge_after": rec.PurgeAfter,
	})
	return true
}

// trashedForCaller loads a trashed namespace for the restore and purge
// routes and applies the visibility wall: anything the caller may not see
// in the trash is the one uniform 404 (notInTrash). ok=false means the
// answer is written.
func (s *Server) trashedForCaller(w http.ResponseWriter, r *http.Request, ns string) (postgres.TrashRecord, bool) {
	rec, found, err := s.trash.TrashedNamespace(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return rec, false
	}

	if !found || !s.trashVisibleTo(r, rec.TenantID, rec.OwnerMembershipID) {
		writeError(w, http.StatusNotFound, notInTrash)
		return rec, false
	}

	return rec, true
}

// handleNamespaceRestore: POST /api/v1/cluster/namespaces/{ns}/restore —
// takes a namespace out of the trash, within its window. Guard: the same
// rule as delete (mayDeleteNamespace — the owner with own, an admin with
// manage, the owner's sponsor, the operator), behind the trash wall
// (trashedForCaller). The cordon goes back to what it was before the
// delete; owner, labels, scope and grants were never touched. After
// purge_after, or once a purge has started: 410 namespace_purge_due.
func (s *Server) handleNamespaceRestore(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.namespaceWritePlane(w, r)
	if !ok || !s.scopesEnabled(w) || !s.trashEnabled(w) {
		return
	}

	if s.answerSeat(w, r) {
		return
	}

	ns := r.PathValue("ns")
	if _, ok := s.trashedForCaller(w, r, ns); !ok {
		return
	}

	// A caller who can see the name and may not restore it gets the same
	// 404 as a name that is not in the trash.
	if !s.mayDeleteNamespace(w, r, ns, claims, true) {
		return
	}

	s.restoreFromTrash(w, r, ns)
}

// restoreFromTrash runs the restore once the route's guard has passed —
// shared by the operator/tenant route and the application's own.
func (s *Server) restoreFromTrash(w http.ResponseWriter, r *http.Request, ns string) {
	if s.refuseIfTransferring(w, r, ns) {
		return
	}

	rec, err := s.trash.RestoreNamespace(r.Context(), ns)
	if errors.Is(err, postgres.ErrRestoreWindowClosed) {
		writeJSON(w, http.StatusGone, map[string]any{
			"error": "the retention window has closed; this namespace is being purged", "code": "namespace_purge_due", "namespace": ns,
		})
		return
	}

	if errors.Is(err, postgres.ErrNamespaceNotDeleted) || errors.Is(err, postgres.ErrNamespaceNotPinned) {
		writeError(w, http.StatusNotFound, notInTrash)
		return
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	members := s.fanoutCordon(r.Context(), ns, rec.CordonedBeforeDelete)
	s.RecordEvent("warn", "", "namespace-restore", "namespace "+ns+" restored from the trash")
	s.logChange(r, "namespace restored from trash", s.namespaceOfChanger(r, ns), "namespace", ns,
		"deleted_by", derefString(s.deletingMembership(r)), "cordoned", rec.CordonedBeforeDelete, "members", members)
	writeJSON(w, http.StatusOK, map[string]any{"namespace": ns, "restored": true, "cordoned": rec.CordonedBeforeDelete, "members": members})
}

// mayPurgeNamespace is purge now's rule: the operator, or an admin seat
// holding manage. Never the owner alone — purge cannot be undone, and the
// owner's undo-able delete already covers "I want it gone". The handler
// reads the seat first (handleNamespacePurge), so is_admin here is the
// live seat. Refusals are already written.
func (s *Server) mayPurgeNamespace(w http.ResponseWriter, r *http.Request, claims map[string]any) bool {
	if claims == nil {
		return true
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if ok && id.IsAdmin && id.Can(auth.CapManage) {
		return true
	}

	writeError(w, http.StatusForbidden, "purge needs a tenant admin holding manage")
	return false
}

// handleNamespacePurge: POST /api/v1/cluster/namespaces/{ns}/purge — an
// admin's "purge now" of a namespace ALREADY in the trash, body
// {confirm: "<display name or namespace id>"}. It claims the purge (from
// here a restore is refused) and runs the full teardown. Logged.
func (s *Server) handleNamespacePurge(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.namespaceWritePlane(w, r)
	if !ok || !s.scopesEnabled(w) || !s.trashEnabled(w) {
		return
	}

	if s.answerSeat(w, r) {
		return
	}

	ns := r.PathValue("ns")
	rec, ok := s.trashedForCaller(w, r, ns)
	if !ok || !s.mayPurgeNamespace(w, r, claims) {
		return
	}

	var req struct {
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "confirm_required", `body must be {"confirm": "<display name or namespace id>"}`)
		return
	}

	if !purgeConfirmed(rec, req.Confirm) {
		writeErrorCode(w, http.StatusBadRequest, "confirm_mismatch", "confirm must equal the namespace's display name or its id")
		return
	}

	claimed, err := s.trash.ClaimPurge(r.Context(), ns, false)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !claimed {
		writeErrorCode(w, http.StatusConflict, "purge_in_progress", "a purge of this namespace is already running")
		return
	}

	by := derefString(s.deletingMembership(r))
	s.log.Warn("namespace purge now", "namespace", ns, "by", by, "deleted_at", rec.DeletedAt, "purge_after", rec.PurgeAfter)
	out := s.runTeardown(r.Context(), ns)
	if out.err != nil {
		s.writeInternal(w, r, out.err)
		return
	}

	if out.status/100 == 2 {
		s.logChange(r, "namespace purged", s.namespaceOfChanger(r, ns), "namespace", ns)
	}

	writeJSON(w, out.status, out.body)
}

// purgeConfirmed answers whether confirm names this namespace: its id, or
// its display name when it has one.
func purgeConfirmed(rec postgres.TrashRecord, confirm string) bool {
	if confirm == "" {
		return false
	}

	return confirm == rec.Namespace || (rec.DisplayName != "" && confirm == rec.DisplayName)
}

// listTrash answers GET /api/v1/cluster/namespaces?deleted=true: the
// caller's tenant's namespaces in the trash, soonest purge first, each
// with deleted_at, deleted_by, purge_after and days_left. An admin seat
// (and the operator, naming ?tenant=) sees the tenant's whole trash; any
// other seat sees what it owns, or what a seat it sponsors with `own`
// owns. Never another tenant's. The list shows exactly the namespaces
// whose trashed record the caller may read (trashVisibleTo): a `read`
// sponsor gets 404 on that record, so the list does not show it either.
func (s *Server) listTrash(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) || !s.trashEnabled(w) {
		return
	}

	a, ok := s.tenantActorCap(w, r, auth.CapRead, false)
	if !ok {
		return
	}

	if a.clusterSeated() {
		writeError(w, http.StatusForbidden, "this route is for tenants; applications use /api/v1/tenant/namespaces?deleted=true")
		return
	}

	recs, err := s.trash.ListTrash(r.Context(), a.tenant.ID, viewerFor(a))
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	s.writeTrashList(w, r, a.tenant.ID, s.trashVisibleOnly(r, recs))
}

// trashVisibleOnly keeps the records the caller may see in the trash, by
// the same rule as the trashed record itself (trashVisibleTo). The store
// already narrows the page the same way; this keeps one rule in one
// place, so the list and the record cannot drift apart again.
func (s *Server) trashVisibleOnly(r *http.Request, recs []postgres.TrashRecord) []postgres.TrashRecord {
	out := make([]postgres.TrashRecord, 0, len(recs))
	for _, rec := range recs {
		if s.trashVisibleTo(r, rec.TenantID, rec.OwnerMembershipID) {
			out = append(out, rec)
		}
	}

	return out
}

// writeTrashList renders a trash listing with the tenant's retention.
func (s *Server) writeTrashList(w http.ResponseWriter, r *http.Request, tenantID string, recs []postgres.TrashRecord) {
	retention, err := s.trash.NamespaceRetentionDays(r.Context(), tenantID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	now := time.Now()
	out := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		out = append(out, trashAnswer(rec, now))
	}

	writeJSON(w, http.StatusOK, map[string]any{"count": len(out), "namespaces": out, "retention_days": retention})
}

// PurgeDueNamespaces is the sweep's half of the trash: every trashed
// namespace whose purge_after has passed (or whose purge already started
// and must finish) is claimed and torn down. Safe with several directory
// replicas: the caller runs it only on the sweeper-lock holder, and each
// namespace is claimed under a lease first, so a purge now on another
// replica and this sweep never both run one teardown. Idempotent: a
// teardown that fails part way keeps the pin and the claim, and is retried
// once the lease lapses. Answers how many namespaces were purged.
func (s *Server) PurgeDueNamespaces(ctx context.Context) (int, error) {
	if s.trash == nil {
		return 0, nil
	}

	due, err := s.trash.DuePurges(ctx, 100)
	if err != nil {
		return 0, err
	}

	purged := 0
	for _, ns := range due {
		if s.purgeOneDue(ctx, ns) {
			purged++
		}
	}

	return purged, nil
}

// purgeOneDue claims and purges one due namespace; true = it is gone.
func (s *Server) purgeOneDue(ctx context.Context, ns string) bool {
	claimed, err := s.trash.ClaimPurge(ctx, ns, true)
	if err != nil {
		s.log.Warn("trash purge claim failed", "namespace", ns, "error", err)
		return false
	}

	if !claimed {
		return false // another runner holds it, or it was restored meanwhile
	}

	out := s.runTeardown(ctx, ns)
	if out.err != nil {
		s.log.Warn("trash purge failed; retried after the lease", "namespace", ns, "error", out.err)
		return false
	}

	if out.status != http.StatusOK {
		s.log.Warn("trash purge incomplete; retried after the lease", "namespace", ns, "status", out.status, "answer", out.body)
		return false
	}

	s.log.Warn("namespace purged", "namespace", ns, "reason", "retention window passed", "answer", out.body)
	return true
}

// handleTenantSettingsPut: PUT /api/v1/cluster/tenants/{slug}/settings
// {namespace_retention_days} — the OPERATOR's setting (the cluster token,
// or a _cluster seat holding manage; never an application, never a tenant
// admin). Only namespaces deleted from now on take the new window.
func (s *Server) handleTenantSettingsPut(w http.ResponseWriter, r *http.Request) {
	id, isOperator, ok := s.authorizeClusterScope(w, r, auth.CapManage)
	if !ok || !s.trashEnabled(w) {
		return
	}

	var req struct {
		NamespaceRetentionDays *int `json:"namespace_retention_days"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil || req.NamespaceRetentionDays == nil {
		writeError(w, http.StatusBadRequest, "body must be {namespace_retention_days}")
		return
	}

	slug := r.PathValue("slug")
	found, err := s.trash.SetNamespaceRetentionDays(r.Context(), slug, *req.NamespaceRetentionDays)
	if errors.Is(err, postgres.ErrRetentionOutOfRange) {
		writeErrorCode(w, http.StatusBadRequest, "retention_out_of_range", err.Error())
		return
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !found {
		writeError(w, http.StatusNotFound, "unknown tenant")
		return
	}

	s.logChange(r, "tenant namespace retention set", clusterChanger(id, isOperator, slug), "days", *req.NamespaceRetentionDays)
	writeJSON(w, http.StatusOK, map[string]any{"tenant": slug, "namespace_retention_days": *req.NamespaceRetentionDays})
}

// handleTenantSettingsGet: GET /api/v1/tenant/settings — the tenant's own
// settings, read-only, for its admin seats (and the operator naming
// ?tenant=): today the namespace retention window.
func (s *Server) handleTenantSettingsGet(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) || !s.trashEnabled(w) {
		return
	}

	a, ok := s.tenantActorCap(w, r, auth.CapRead, true)
	if !ok {
		return
	}

	days, err := s.trash.NamespaceRetentionDays(r.Context(), a.tenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"tenant": a.tenant.Slug, "namespace_retention_days": days})
}

// handleApplicationNamespaceRestore: POST /api/v1/tenant/namespaces/{ns}/restore?tenant=<slug>
// — an application restores a namespace IT created and deleted, inside
// the window. Same confinement as its delete (applicationOwnsNamespace);
// purge now stays a tenant admin's (and the operator's).
func (s *Server) handleApplicationNamespaceRestore(w http.ResponseWriter, r *http.Request) {
	a, ok := s.applicationActor(w, r)
	if !ok || !s.trashEnabled(w) {
		return
	}

	ns := r.PathValue("ns")
	if !s.applicationOwnsNamespace(w, r, a, ns) {
		return
	}

	_, found, err := s.trash.TrashedNamespace(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !found {
		writeError(w, http.StatusNotFound, notInTrash)
		return
	}

	s.restoreFromTrash(w, r, ns)
}

// applicationTrashList answers GET /api/v1/tenant/namespaces?deleted=true
// for an application: the trashed namespaces it created in the tenant.
func (s *Server) applicationTrashList(w http.ResponseWriter, r *http.Request, a actor) {
	if !s.trashEnabled(w) {
		return
	}

	recs, err := s.trash.TrashCreatedBy(r.Context(), a.tenant.ID, a.MembershipID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	s.writeTrashList(w, r, a.tenant.ID, recs)
}

// wantsTrash answers whether a listing asked for the trash (?deleted=true).
func wantsTrash(r *http.Request) bool {
	v, err := strconv.ParseBool(r.URL.Query().Get("deleted"))
	return err == nil && v
}
