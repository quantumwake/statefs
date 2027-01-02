// appnamespaces.go — RFC-0019 amendment: application-managed namespaces.
//
// The ruling: an application (an identity of kind `application`, seated
// only in the reserved _cluster tenant, authenticated by a key whose caps
// are its four RFC-0019 scopes) may CREATE namespaces in tenants it
// created, and MANAGE what it created — relabel, re-scope, delete, and
// list. It gets NO read and NO write on the data itself: it holds no
// ticket and no grant on a namespace it made. Sharing what it created
// still goes through the ordinary /api/v1/tenant/grants route
// (handleGrants, identity.go) — see applicationActor's doc comment and
// the amendment's grants section for why that route needed no change.
//
// Every handler here runs the same three-step door:
//
//  1. identityEnabled + scopesEnabled (503 when either subsystem is off).
//  2. tenantActorCap(CapOwn) — for a cluster-seated bearer this resolves
//     through clusterSeatActor, which checks THIS route's scope
//     (clusterSeatRoutes) and applies D-A3 confinement (confinedTenant:
//     ?tenant= must be one this seat created, _cluster refused, unknown
//     404).
//  3. Refuse anyone whose OWN seat is not _cluster — the operator
//     included, even though it would otherwise arrive here via
//     operatorActor with a cluster credential and no membership to stamp
//     a creator with. The operator has its own full namespace plane
//     (/api/v1/cluster/namespaces); this plane exists so an application
//     never needs the operator's credential to run its own tenants.
//
// See applicationActor, which is exactly this sequence, and
// applicationOwnsNamespace, the PATCH/DELETE/list guard every mutating
// route below shares.
package api

import (
	"encoding/json"
	"net/http"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// applicationActor is the shared door every route in this file opens
// with: identity/scopes enabled, the ordinary tenant-actor resolution
// (which, for a cluster-seated bearer, is clusterSeatActor's scope check
// plus confinedTenant's D-A3 confinement), and then a further refusal of
// anyone whose own seat is not _cluster. CapOwn is passed to
// tenantActorCap only for symmetry with the rest of the tenant plane — a
// cluster-seated caller is gated by clusterScopeFor instead (see
// tenantActorCap), and an ordinary tenant bearer holding CapOwn would
// still be refused one line below, since it is never cluster-seated.
// Refusals already written; ok=false means the response is done.
func (s *Server) applicationActor(w http.ResponseWriter, r *http.Request) (actor, bool) {
	if !s.identityEnabled(w) || !s.scopesEnabled(w) {
		return actor{}, false
	}

	a, ok := s.tenantActorCap(w, r, auth.CapOwn, false)
	if !ok {
		return actor{}, false
	}

	// Deliberately shuts the operator out too: a cluster credential also
	// resolves through tenantActorCap (operatorActor), with no membership
	// id to stamp as a creator. The operator's own plane
	// (/api/v1/cluster/namespaces) is unaffected by this route existing.
	if !a.clusterSeated() {
		writeError(w, http.StatusForbidden, "this route is for applications; use /api/v1/cluster/namespaces")
		return actor{}, false
	}

	return a, true
}

// applicationOwnsNamespace is the PATCH/DELETE guard (RFC-0019
// amendment): the namespace must be pinned, in THIS actor's tenant, and
// created by THIS application's own seat — an operator-created namespace
// in the very same tenant this application created does not become the
// application's to manage just because the tenant does. The 404 wording
// for "wrong tenant" matches ownsNamespace's own ("namespace not in this
// tenant") so a namespace outside the tenant discloses nothing more here
// than it would there. Refusals already written.
func (s *Server) applicationOwnsNamespace(w http.ResponseWriter, r *http.Request, a actor, ns string) bool {
	tenantID, createdBy, found, err := s.identity.NamespaceCreator(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return false
	}

	if !found {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return false
	}

	if tenantID != a.tenant.ID {
		// The SAME wording as "not pinned" above: telling a caller that a
		// name exists but lives elsewhere is a fact it has no business
		// learning from this route (a review finding).
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return false
	}

	if createdBy == nil || *createdBy != a.MembershipID {
		writeError(w, http.StatusForbidden, "not a namespace this application created")
		return false
	}

	return true
}

// handleApplicationNamespaceCreate: POST /api/v1/tenant/namespaces?tenant=<slug>
// — mint a namespace inside a tenant this application created. Body
// {namespace?, display_name?, scope?, durability?, indexes?}: name
// defaults to a UUID exactly as the operator's create does; durability
// and indexes are accepted in the wire shape only to be refused with a
// clear 400 (the contract keeps both operator-only) — cheaper to explain
// than to silently drop. The application never becomes a seated OWNER of
// what it creates (RFC-0019: it holds no ticket, no grant on its own
// namespaces): owner_membership_id stays nil, and
// created_by_membership_id — the confinement key — is stamped instead.
func (s *Server) handleApplicationNamespaceCreate(w http.ResponseWriter, r *http.Request) {
	a, ok := s.applicationActor(w, r)
	if !ok {
		return
	}

	var req struct {
		Namespace   string                    `json:"namespace"`
		DisplayName string                    `json:"display_name"`
		Scope       map[string]any            `json:"scope"`
		Durability  string                    `json:"durability"`
		Indexes     []cluster.IndexDefinition `json:"indexes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {namespace?, display_name?, scope?, durability?, indexes?}")
		return
	}

	// Contract: durability and index declaration stay operator-only.
	// Refused outright rather than silently dropped — a caller that never
	// sees its durability floor or its declared indexes take effect, with
	// no error to explain why, is worse than one line telling it up front.
	if req.Durability != "" || len(req.Indexes) != 0 {
		writeError(w, http.StatusBadRequest, "durability and index declaration stay operator-only")
		return
	}

	if !scopeTenantMatches(req.Scope, a.tenant.Slug) {
		writeError(w, http.StatusBadRequest, "scope.tenant must be this tenant, or absent")
		return
	}

	namespace := req.Namespace
	if namespace == "" {
		namespace = newUUID()
	}

	if s.MaxNamespaceLen > 0 && len(namespace) > s.MaxNamespaceLen {
		writeError(w, http.StatusRequestURITooLong, "namespace too long")
		return
	}

	// An explicit name that already exists never re-owns it — the same
	// finding-12 rule reuseExistingNamespace enforces on the operator path,
	// read here through created_by rather than through tenant ownership.
	if handled := s.reuseExistingAppNamespace(w, r, a, namespace); handled {
		return
	}

	// SR-39: the wall on a name being born, after the reuse check (see
	// handleNamespaceCreate).
	if s.refuseBadNamespaceName(w, namespace) || s.refuseChosenID(w, namespace) {
		return
	}

	nodeID, err := s.router.Resolve(r.Context(), namespace)
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}

	// One statement CLAIMS the name: tenant, owner (nil — an application
	// never owns what it creates) and creator land together, and only
	// where all three are still empty (a review finding).
	// The guard above can only say the name was free a moment ago;
	// between that read and this write another caller — a tenant bearer
	// on the operator plane, or another application — can create it, and
	// separate blind stamps interleaved into a row that was nobody's: a
	// creator pointing at an application beside a tenant and owner
	// belonging to someone else. It also closes the crash window that
	// used to leave a pin claimed by this application with no tenant,
	// which nothing but the operator could then clear.
	claimed, err := s.identity.ClaimNamespace(r.Context(), namespace, a.tenant.ID, nil, &a.MembershipID)
	if err != nil {
		s.unpinAfterFailedCreate(r, namespace, nil)
		s.writeInternal(w, r, err)
		return
	}

	if !claimed {
		writeError(w, http.StatusForbidden, "this namespace is not available to this application")
		return
	}

	// From here the name is this application's. A failure below UNPINS
	// before answering, so a transient database error leaves nothing
	// half-made behind.
	if err := s.scopes.SetScope(r.Context(), namespace, scopeWithTenant(req.Scope, a.tenant.Slug), false); err != nil {
		s.unpinAfterFailedCreate(r, namespace, &a.MembershipID)
		s.writeInternal(w, r, err)
		return
	}

	// A display-name collision is the one failure that does NOT unwind:
	// the namespace is genuinely created and genuinely this
	// application's, and only the label did not land. A retry of the same
	// POST answers 200 with the existing record, which is the honest
	// answer; picking another name is the caller's move.
	if req.DisplayName != "" {
		if err := s.identity.SetNamespaceDisplayName(r.Context(), namespace, req.DisplayName); err != nil {
			s.writeStoreRefusalFor(w, r, "display_name", err)
			return
		}
	}

	out := s.routeAnswer(r.Context(), namespace, nodeID.ID)
	out["scope"] = req.Scope
	out["display_name"] = req.DisplayName
	out["created_by_membership_id"] = a.MembershipID

	s.logChange(r, "application namespace created", seatChanger(a), "namespace", namespace, "application", a.Username)
	writeJSON(w, http.StatusOK, out)
}

// scopeTenantMatches answers whether a scope a caller supplied is allowed
// to carry the `tenant` key it carries: absent is fine, this tenant's own
// slug is fine, anything else is refused (a review finding).
//
// The defect it closes: scope is a free-form search blob the writer
// controls, and parts of the system READ it as if it were an
// authorisation fact — bearerOwnsNamespace's scopeContainsClaims is the
// one that matters. An application may write any scope it likes on a
// namespace it creates, so it could stamp {"tenant":"someone-else"} and
// hand a namespace in its own tenant to a stranger's admin to relabel or
// DELETE. The pin's tenant column is now the wall on that side too, and
// this is the other half: the scope is not allowed to lie in the first
// place.
func scopeTenantMatches(scope map[string]any, slug string) bool {
	value, present := scope["tenant"]
	if !present {
		return true
	}

	named, ok := value.(string)
	return ok && named == slug
}

// scopeWithTenant returns the scope the server actually stores: the
// caller's keys plus `tenant`, stamped by the server rather than trusted
// from the body. Stamping it is what lets a granted member FIND the
// namespace by scope at all (the ?scope= search is the portal's discovery
// path), while scopeTenantMatches above guarantees it can only ever name
// this tenant. The caller's own map is never mutated.
func scopeWithTenant(scope map[string]any, slug string) map[string]any {
	stamped := make(map[string]any, len(scope)+1)
	for key, value := range scope {
		stamped[key] = value
	}

	stamped["tenant"] = slug
	return stamped
}

// unpinAfterFailedCreate drops the pin this request had just created when
// any of the writes that finish the creation fails, so a half-made
// namespace never outlives the request that failed to make it. Best
// effort: the caller is already answering 500, and a failed unpin must not
// replace that answer with a different one — it is logged instead, since
// an orphan pin is an operator's to clear.
func (s *Server) unpinAfterFailedCreate(r *http.Request, namespace string, claimedBy *string) {
	// Only a pin that is still UNCLAIMED, or one THIS request claimed, is
	// dropped (a review finding): unpinning by name alone
	// would delete the winner's pin when a claim errored after somebody
	// else had already taken the name. Deleting a live namespace is not a
	// risk worth carrying on an error path.
	//
	// claimedBy is the membership this request claimed with, or nil when
	// it never got that far.
	if s.identity != nil {
		tenantID, createdBy, found, err := s.identity.NamespaceCreator(r.Context(), namespace)
		if err != nil {
			s.log.Error("could not check a half-created namespace before unpinning", "namespace", namespace, "error", err)
			return
		}

		mine := claimedBy != nil && createdBy != nil && *createdBy == *claimedBy
		claimed := found && (tenantID != "" || createdBy != nil)
		if claimed && !mine {
			s.log.Warn("left a claimed namespace pinned rather than unpinning another caller's", "namespace", namespace)
			return
		}
	}

	if err := s.dir.Unpin(r.Context(), namespace); err != nil {
		s.log.Error("could not unpin a half-created namespace", "namespace", namespace, "error", err)
	}
}

// reuseExistingAppNamespace mirrors reuseExistingNamespace's round-three
// rule (finding 12) for the application door: a POST naming a namespace
// that ALREADY exists never re-owns it. This application's own prior
// create is idempotent — 200 with the record UNCHANGED — read via
// NamespaceCreator; anything else, including a namespace with no creator
// at all (operator-made), is refused with a message that adds nothing
// about what the other namespace is. handled=true means the response is
// already written.
func (s *Server) reuseExistingAppNamespace(w http.ResponseWriter, r *http.Request, a actor, namespace string) bool {
	tenantID, createdBy, exists, err := s.identity.NamespaceCreator(r.Context(), namespace)
	if err != nil {
		s.writeInternal(w, r, err)
		return true
	}

	if !exists {
		return false
	}

	// Creator AND tenant, not creator alone: an application holds several
	// tenants, and a name it created in ONE of them must not answer 200
	// under another — that answer would tell the caller its namespace
	// lives in the tenant it just named, which it does not, and a portal
	// acting on it would grant seats of the wrong tenant. Idempotence is
	// per tenant, exactly as the record is.
	if createdBy == nil || *createdBy != a.MembershipID || tenantID != a.tenant.ID {
		writeError(w, http.StatusForbidden, "this namespace is not available to this application")
		return true
	}

	// Its own namespace, but in the trash: the name stays taken until the
	// purge (trash.go).
	if s.refuseDeletedName(w, r, namespace) {
		return true
	}

	nodeID, err := s.router.Resolve(r.Context(), namespace)
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return true
	}

	out := s.routeAnswer(r.Context(), namespace, nodeID.ID)
	out["existing"] = true
	out["created_by_membership_id"] = a.MembershipID
	meta, found, err := s.scopes.NamespaceMetaOf(r.Context(), namespace)
	if err != nil {
		s.writeInternal(w, r, err)
		return true
	}

	if found {
		out["scope"] = meta.Scope
		out["display_name"] = meta.DisplayName
	}

	writeJSON(w, http.StatusOK, out)
	return true
}

// handleApplicationNamespacePatch: PATCH /api/v1/tenant/namespaces/{ns}?tenant=<slug>
// — relabel and/or re-scope a namespace this application created. Body
// {display_name?, scope?}, at least one required. scope MERGES (the
// enrich semantics — existing keys the caller does not name survive);
// display_name REPLACES. tenant_id, owner_membership_id and
// created_by_membership_id are never touched here: this route changes a
// label, never an identity.
func (s *Server) handleApplicationNamespacePatch(w http.ResponseWriter, r *http.Request) {
	a, ok := s.applicationActor(w, r)
	if !ok {
		return
	}

	var req struct {
		DisplayName *string        `json:"display_name"`
		Scope       map[string]any `json:"scope"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {display_name?, scope?}")
		return
	}

	if req.DisplayName == nil && len(req.Scope) == 0 {
		writeError(w, http.StatusBadRequest, "body must set display_name and/or scope")
		return
	}

	ns := r.PathValue("ns")
	if !s.applicationOwnsNamespace(w, r, a, ns) || s.refuseIfTrashed(w, r, ns) {
		return
	}

	if !scopeTenantMatches(req.Scope, a.tenant.Slug) {
		writeError(w, http.StatusBadRequest, "scope.tenant must be this tenant, or absent")
		return
	}

	if len(req.Scope) != 0 {
		if err := s.scopes.SetScope(r.Context(), ns, scopeWithTenant(req.Scope, a.tenant.Slug), true); err != nil {
			s.writeInternal(w, r, err)
			return
		}
	}

	if req.DisplayName != nil {
		if err := s.identity.SetNamespaceDisplayName(r.Context(), ns, *req.DisplayName); err != nil {
			s.writeStoreRefusalFor(w, r, "display_name", err)
			return
		}
	}

	meta, _, err := s.scopes.NamespaceMetaOf(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	s.logChange(r, "application namespace updated", seatChanger(a), "namespace", ns)
	writeJSON(w, http.StatusOK, meta)
}

// handleApplicationNamespaceDelete: DELETE /api/v1/tenant/namespaces/{ns}?tenant=<slug>
// — moves a namespace this application created to the trash (trash.go),
// otherwise EXACTLY the operator's own delete (moveToTrash, or with no
// trash store the immediate tearDownNamespace): the paths share those
// methods so they cannot drift. The application may restore it within
// the window (handleApplicationNamespaceRestore); purge now stays a
// tenant admin's.
func (s *Server) handleApplicationNamespaceDelete(w http.ResponseWriter, r *http.Request) {
	a, ok := s.applicationActor(w, r)
	if !ok {
		return
	}

	ns := r.PathValue("ns")
	if !s.applicationOwnsNamespace(w, r, a, ns) {
		return
	}

	if s.trash == nil {
		s.tearDownNamespace(w, r, ns)
		return
	}

	membership := a.MembershipID
	s.moveToTrash(w, r, ns, &membership)
}

// handleApplicationNamespaceList: GET /api/v1/tenant/namespaces?tenant=<slug>
// [&q=][&order=last_append] — every namespace THIS application created in
// the confined tenant; an operator-created namespace in the same tenant
// (created_by nil) never appears here, even though both share the tenant
// wall. order is validated by findOrderFromQuery, the same 400 the find
// route gives an unknown value. Capped the way the tenant namespace list
// already is (postgres.NamespacesCreatedBy's default) — no unbounded
// scan. Body is {"namespaces": [...]}, "[]" rather than null when empty.
func (s *Server) handleApplicationNamespaceList(w http.ResponseWriter, r *http.Request) {
	a, ok := s.applicationActor(w, r)
	if !ok {
		return
	}

	if wantsTrash(r) {
		s.applicationTrashList(w, r, a)
		return
	}

	order, ok := findOrderFromQuery(w, r)
	if !ok {
		return
	}

	q := r.URL.Query().Get("q")
	metas, err := s.identity.NamespacesCreatedBy(r.Context(), a.tenant.ID, a.MembershipID, q, order, 0)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if metas == nil {
		metas = []postgres.NamespaceMeta{}
	}

	writeJSON(w, http.StatusOK, map[string]any{"namespaces": metas})
}
