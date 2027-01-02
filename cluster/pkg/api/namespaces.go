// namespaces.go — namespace IDENTITY endpoints: creation with a
// UUID-default name and a SCOPE blob (claim-like keys and values — user
// id, firm, tenant — the linkage applications search by), scope search
// (JSONB containment), enrichment, and deletion (unpin + data removal
// fanned out to every group member).
package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/pkg/clustercred"
)

// ScopeStore is the namespace-identity surface the API serves. The
// Postgres Store satisfies it; nil = identity endpoints disabled (503).
type ScopeStore interface {
	SetScope(ctx context.Context, namespace string, scope map[string]any, merge bool) error
	NamespaceMetaOf(ctx context.Context, namespace string) (postgres.NamespaceMeta, bool, error)
	// FindByScope's order is delta 14 / RFC-0018 §11: "" (the default) or
	// "last_append" — see findOrderFromQuery, which validates it before
	// either FindByScope or FindByName is ever called.
	FindByScope(ctx context.Context, scope map[string]any, limit int, order, viewer, tenantID string) ([]postgres.NamespaceMeta, error)
	NamespaceMetaByNode(ctx context.Context, nodeID string) ([]postgres.NamespaceMeta, error)
	SetCordon(ctx context.Context, namespace string, cordoned bool) error
	SetDurability(ctx context.Context, namespace, mode string) error
	SetIndexes(ctx context.Context, namespace string, defs []cluster.IndexDefinition) error
	// SetAllowedKinds replaces the rules for row kinds (RFC-0035); nil
	// removes them. tenantID is the tenant of the caller, "" for the
	// operator; a namespace outside it is ErrNamespaceNotPinned.
	SetAllowedKinds(ctx context.Context, namespace, tenantID string, rules *cluster.AllowedKinds) error
	NamespaceSettingsByNode(ctx context.Context, nodeID string) (int64, []cluster.NamespaceSettings, error)
	// FindNamespaces is the operator console's combined namespace/group
	// viewer: tenant, group (node_id), a
	// name/scope search and a total count, all in ONE filter so paging
	// and the total agree — see Server.findNamespacesOperator, the one
	// caller, and postgres.Store.FindNamespaces's doc comment.
	FindNamespaces(ctx context.Context, f postgres.NamespaceListFilter) ([]postgres.NamespaceListingRow, int, error)
}

// ScopeAuthorizer is the P12 SEAM: derive the caller's permitted scope
// from a request (signed claims — JWT scopes, mTLS identity). When set,
// namespace listing/search/export-ish reads INTERSECT the caller's
// permitted scope with the requested one, so a caller scoped to
// {"firm":"x"} can never see or export outside it. nil (today) = the
// token gates alone; the plumbing point exists so P12 lands without
// touching handlers' shape.
type ScopeAuthorizer interface {
	// PermittedScope answers the caller's scope constraint and whether the
	// request is allowed at all.
	PermittedScope(r *http.Request) (map[string]any, bool)
}

// WithScopeAuthorizer installs the P12 authorizer (see ScopeAuthorizer).
func (s *Server) WithScopeAuthorizer(a ScopeAuthorizer) *Server {
	s.scopeAuth = a
	return s
}

// callerScope folds the P12 authorizer (when installed) into a requested
// scope: the caller's permitted keys are ADDED to the search constraint
// (containment intersects), and a denied request answers false.
func (s *Server) callerScope(r *http.Request, requested map[string]any) (map[string]any, bool) {
	if s.scopeAuth == nil {
		return requested, true
	}

	permitted, ok := s.scopeAuth.PermittedScope(r)
	if !ok {
		return nil, false
	}

	merged := map[string]any{}
	for k, v := range requested {
		merged[k] = v
	}

	for k, v := range permitted {
		merged[k] = v // the caller's claims always constrain
	}

	return merged, true
}

// WithScopes enables the namespace-identity endpoints.
func (s *Server) WithScopes(store ScopeStore) *Server {
	s.scopes = store
	return s
}

// jsonEqual compares two scope/claim values by their JSON form (values
// arrive as any via two different decoders — bytes are the honest equality).
func jsonEqual(a, b any) bool {
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return string(ab) == string(bb)
}

// scopeContainsClaims answers whether a namespace's scope CONTAINS every
// scoping claim — the P12 visibility rule, reused as the WRITE rule: a
// bearer manages exactly the namespaces it can see.
func scopeContainsClaims(scope, claims map[string]any) bool {
	for k, want := range claims {
		got, ok := scope[k]
		if !ok || !jsonEqual(got, want) {
			return false
		}
	}

	return true
}

// clusterSeatNamespaceTenantRefusal is F8's message (RFC-0019 review),
// shared by every place a _cluster seat or the operator's own ?tenant=
// query must be refused as a namespace tenant: the reserved _cluster
// tenant holds application and service seats, never namespace data.
// Round three review (finding 5) added stampOwnership's operator branch
// to the list — it resolved ?tenant=_cluster and stamped it without ever
// checking, the one namespace-tenant door refuseClusterSeatAsNamespaceTenant
// does not cover because it only reads a BEARER's own claims.
const clusterSeatNamespaceTenantRefusal = "a cluster seat is not a tenant; use ?tenant= on the operator path"

// errClusterTenantAsNamespaceTenant marks stampOwnership's operator-path
// refusal (finding 5) so its caller can answer the same 403
// clusterSeatNamespaceTenantRefusal names, rather than the generic
// conflictStatus mapping (meant for a display-name conflict) that every
// other stampOwnership error goes through.
var errClusterTenantAsNamespaceTenant = errors.New(clusterSeatNamespaceTenantRefusal)

// errNamespaceClaimedByAnother marks a create whose pin was taken by
// somebody else between the existence guard and the ownership stamp
// (a review finding). The create
// answers 403 rather than 200: the namespace exists, it is not the
// caller's, and nothing of the winner's was touched.
var errNamespaceClaimedByAnother = errors.New("this namespace is not available to you")

// errNamespaceClaimFailed marks a claim that could not RUN — a storage
// error, not a lost race. A later review found this used to be
// logged and treated as success, so a create answered 200 on a pin with
// no tenant and no owner, and the caller's own retry then met the tenant
// check and got 403 on a namespace it had just been told it made.
var errNamespaceClaimFailed = errors.New("could not record namespace ownership")

// refuseClusterSeatAsNamespaceTenant is F8's guard (RFC-0019 review): the
// reserved _cluster tenant holds application/service seats, never
// namespace data, so a bearer whose OWN claims carry tenant: _cluster
// must never be treated as a tenant on the namespace plane. An
// application's scopes never satisfy bearerCan's cap check in the first
// place (I-1), but a future RFC-0015 operator — a person or service
// seated in _cluster and minted literal read/write/manage caps rather
// than scopes — otherwise could. true = refused (response already
// written).
func (s *Server) refuseClusterSeatAsNamespaceTenant(w http.ResponseWriter, r *http.Request) bool {
	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok || id.TenantSlug != postgres.ClusterTenantSlug {
		return false
	}

	writeError(w, http.StatusForbidden, clusterSeatNamespaceTenantRefusal)
	return true
}

// namespaceWritePlane classifies a namespace-mutating caller onto one of
// two planes: the OPERATOR (cluster token — nil claims, unscoped) or a
// BEARER (its scoping claims — tenancy-bounded, checked by the caller).
// Customers create and manage their own datasets with just an API key;
// this is the write half of the product's scoping contract. Refusals are
// already written to w.
//
// R8 (RFC-0019 §14 review): this is the ONLY refuseClusterSeatAsNamespaceTenant
// call every write-plane caller passes through first — bearerCan, called
// only after this returns ok=true, can never itself see a _cluster
// bearer, so its own copy of the same check was unreachable.
//
// Round three review (finding 5): the OPERATOR's own ?tenant=_cluster is
// refused here too, at the same door and for the same reason. It cannot
// wait for stampOwnership, which runs only after handleNamespaceCreate
// has already pinned the namespace and written its scope — a refusal
// there leaves an orphan namespace behind every attempt. The plane is the
// one place that sees every namespace write before any of them writes.
func (s *Server) namespaceWritePlane(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	if r.URL.Query().Get("tenant") == postgres.ClusterTenantSlug {
		writeError(w, http.StatusForbidden, clusterSeatNamespaceTenantRefusal)
		return nil, false
	}

	if !s.cluster.Enabled() {
		return nil, true // dev mode: open control plane (logged at startup)
	}

	if clustercred.Presented(r) && s.cluster.Verify(r) {
		return nil, true
	}

	if s.refuseClusterSeatAsNamespaceTenant(w, r) {
		return nil, false
	}

	// No claims means the operator to each caller, and only the cluster token
	// above may say that. PermittedScope also answers no claims for the read
	// token, which writes nothing.
	if s.scopeAuth != nil {
		if permitted, ok := s.scopeAuth.PermittedScope(r); ok && permitted != nil {
			return permitted, true
		}
	}

	writeError(w, http.StatusUnauthorized, "cluster token or bearer required")
	return nil, false
}

// bearerCan enforces a capability on a bearer caller (RFC-0011 v2
// per-key narrowing). Operators (nil claims) and pre-capability tokens
// pass. Refusals are already written to w.
//
// R8 (RFC-0019 §14 review): no refuseClusterSeatAsNamespaceTenant call
// here — the caller always runs it first via namespaceWritePlane (see its
// doc comment), so a _cluster bearer never reaches this far.
func (s *Server) bearerCan(w http.ResponseWriter, r *http.Request, claims map[string]any, cap string) bool {
	if claims == nil {
		return true
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok || id.Caps == nil || id.Can(cap) {
		return true
	}

	writeError(w, http.StatusForbidden, "this credential lacks the "+cap+" capability")
	return false
}

// bearerOwnsNamespace enforces the write rule for a bearer plane.
// The seat is read before the name. A removed seat is 403 seat_retired
// for every name, including a missing name and a name in another
// organization. A live seat then meets the tenant, and then the scope.
// A pin of another organization answers as a name that is not pinned.
// Refusals are already written to w.
func (s *Server) bearerOwnsNamespace(w http.ResponseWriter, r *http.Request, ns string, claims map[string]any, unnamed bool) bool {
	// A demoted token is 401, so the client exchanges. A removed seat is
	// seat_retired before the name is looked up.
	id, okID := auth.IdentityFromClaims(s.bearerClaims(r))
	if okID && s.writeDenial(w, r, s.seatNow(r.Context(), id)) {
		return false
	}

	meta, ok, err := s.scopes.NamespaceMetaOf(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return false
	}

	// The tenant column is read before the scope check, and before the
	// missing-name answer. A pin of another organization then answers
	// with the same 404 as a missing name, and the scope refusal cannot
	// say that the name exists.
	//
	// Lifecycle inside the tenant wall (PERMISSIONS.md §5): the owner with
	// cap own, or an admin seat with cap manage. An unowned namespace
	// (operator-created) is admin-managed. Never a peer.
	var (
		nsTenant string
		owner    *string
	)
	if s.identity != nil {
		var found bool
		nsTenant, owner, found, err = s.identity.NamespaceOwner(r.Context(), ns)
		if err != nil {
			s.writeInternal(w, r, err)
			return false
		}

		if !found {
			owner = nil // no record = nobody's = admin-managed
		}

		// The PIN's tenant decides, not the scope blob (a review
		// finding). Until now this function trusted scopeContainsClaims
		// alone, so a namespace whose scope merely SAID {"tenant":"other"}
		// was lifecycle-managed by that other tenant's admin — and an
		// application, which may write any scope it likes on what it creates,
		// could hand a namespace in its own tenant to a stranger's admin, or
		// plant one that a stranger's admin would then delete. A scope is a
		// search key the writer controls; the tenant column is the wall.
		//
		// Only a pin that HAS a tenant is judged this way: a legacy pin
		// stamped before RFC-0011 v2 has none, and refusing every bearer on
		// those would be a new outage rather than a fix. An empty tenant
		// on the token (a legacy bearer, the operator) does not trip it.
		if nsTenant != "" && id.TenantID != "" && nsTenant != id.TenantID {
			writeError(w, http.StatusNotFound, "namespace not pinned")
			return false
		}
	}

	if !ok {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return false
	}

	if !scopeContainsClaims(meta.Scope, claims) {
		writeError(w, http.StatusForbidden, "namespace not in your scope")
		return false
	}

	if s.identity == nil {
		return true
	}

	if id.Caps == nil { // pre-capability token: the seat alone decides
		if owner == nil || *owner == id.MembershipID || id.IsAdmin {
			return true
		}
	}

	if owner != nil && *owner == id.MembershipID && id.Can(auth.CapOwn) {
		return true
	}

	if id.IsAdmin && id.Can(auth.CapManage) {
		return true
	}

	// Sponsorship (handoff §2): the seat behind an invited principal is
	// owner-equivalent over what that principal owns, so a person can
	// clean up after their own agent sessions without a grant apiece.
	// Still bounded by the credential's own cap.
	if id.Can(auth.CapOwn) && s.sponsorOwns(r, actor{Identity: id}, owner) {
		return true
	}

	if owner != nil && *owner == id.MembershipID {
		s.refuseDelete(w, unnamed, "this credential lacks the own capability")
		return false
	}

	s.refuseDelete(w, unnamed, "namespace is owned by another member")
	return false
}

// refuseDelete writes the delete rule's refusal. On a restore, that
// refusal is the 404 of a name that is not in the trash.
func (s *Server) refuseDelete(w http.ResponseWriter, unnamed bool, msg string) {
	if unnamed {
		writeError(w, http.StatusNotFound, notInTrash)
		return
	}

	writeError(w, http.StatusForbidden, msg)
}

// stampOwnership records tenant + creating MEMBERSHIP on a fresh pin
// (RFC-0011 v2: creator-owned by default) and the optional display name.
// A display-name collision is reported (unique within the tenant).
//
// The ownership write is a
// CLAIM, not a blind UPDATE. It lands only on a pin whose tenant, owner
// and creator are all still empty, and a create that loses the race to
// another plane — an application claiming the same explicit name — is
// refused with errNamespaceClaimedByAnother rather than silently
// overwriting the winner's tenant and owner and answering 200. A storage
// ERROR stays best effort, as before: the pin exists either way and the
// namespace is usable; it is only the "somebody else got here first"
// answer that must not be mistaken for success.
func (s *Server) stampOwnership(r *http.Request, namespace string) error {
	if s.identity == nil {
		return nil
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok {
		// The operator names the tenant (?tenant=); the namespace is then
		// tenant-owned with no member owner — admin-managed, grantable.
		slug := r.URL.Query().Get("tenant")
		if slug == "" {
			return nil
		}

		// Round three review (finding 5): refuseClusterSeatAsNamespaceTenant
		// only ever reads a BEARER's own claims, so the operator's plain
		// ?tenant=_cluster sailed straight through it into TenantBySlug and
		// got stamped — the reserved seat would then own namespace data,
		// which I-1/F8 exist precisely to prevent. namespaceWritePlane is
		// the outer guard (nothing is pinned before its refusal); this is
		// the inner one, so stampOwnership is correct on its own for any
		// future caller that reaches it another way.
		if slug == postgres.ClusterTenantSlug {
			return errClusterTenantAsNamespaceTenant
		}

		t, found, err := s.identity.TenantBySlug(r.Context(), slug)
		if err != nil || !found {
			return nil
		}

		claimed, err := s.identity.ClaimNamespace(r.Context(), namespace, t.ID, nil, nil)
		if err != nil {
			s.log.Error("tenant stamp failed", "namespace", namespace, "error", err)
			return errNamespaceClaimFailed
		}

		if !claimed {
			return errNamespaceClaimedByAnother
		}

		return nil
	}

	owner := id.MembershipID
	claimed, err := s.identity.ClaimNamespace(r.Context(), namespace, id.TenantID, &owner, nil)
	if err != nil {
		s.log.Error("ownership stamp failed", "namespace", namespace, "error", err)
		return errNamespaceClaimFailed
	}

	if !claimed {
		return errNamespaceClaimedByAnother
	}

	return nil
}

// labelNamespace writes the optional display name, AFTER the claim and
// AFTER the scope (a review finding). It used to ride inside
// stampOwnership, which put a unique-name collision between the claim and
// the scope write: the create answered 409 with the pin owned but its
// scope never written, and since the record route and the lifecycle
// routes check that the scope contains the caller's own tenant, neither
// the owner nor the tenant's admin could then see or delete it — a
// retried POST answered "already exists" without repairing anything, so
// only the operator could clear it. The label is the last thing written
// because it is the only one whose failure leaves a namespace that is
// still entirely usable.
func (s *Server) labelNamespace(r *http.Request, namespace, displayName string) error {
	if s.identity == nil || displayName == "" {
		return nil
	}

	return s.identity.SetNamespaceDisplayName(r.Context(), namespace, displayName)
}

// scopesEnabled answers 503 when the deployment has no scope store.
func (s *Server) scopesEnabled(w http.ResponseWriter) bool {
	if s.scopes == nil {
		writeError(w, http.StatusServiceUnavailable, "namespace identity not enabled")
		return false
	}

	return true
}

// newUUID renders a random (v4) UUID with the standard library only.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// handleNamespaceCreate: POST /api/v1/cluster/namespaces — mint a
// namespace: name defaults to a UUID, placement pins it to a group, and
// the scope blob is recorded on the pin. Idempotent on an explicit name
// (re-creating merges nothing and answers the existing placement; the
// scope is only written when the caller supplies one, and `indexes` and
// `durability` likewise — so the answer's `indexes` echoes what THIS call
// declared, not necessarily what the namespace now holds; GET
// .../namespaces/{ns} is the record).
func (s *Server) handleNamespaceCreate(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.namespaceWritePlane(w, r)
	if !ok || !s.scopesEnabled(w) || s.answerSeat(w, r) || !s.bearerCan(w, r, claims, auth.CapWrite) {
		return
	}

	var req struct {
		Namespace   string                    `json:"namespace"`
		DisplayName string                    `json:"display_name"` // human name, unique within the tenant
		Scope       map[string]any            `json:"scope"`        // search blob; tags:[...] by convention
		Durability  string                    `json:"durability"`   // "" | async | sync (floor at birth)
		Indexes     []cluster.IndexDefinition `json:"indexes"`      // declared at birth (P15 §1); omitted = none yet
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {namespace?, display_name?, scope?, durability?, indexes?}")
		return
	}

	if err := validateIndexDeclaration(req.Indexes); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	scope, ok := scopeAtBirth(req.Scope, claims)
	if !ok {
		writeError(w, http.StatusForbidden, "scope conflicts with your claims")
		return
	}
	req.Scope = scope

	namespace := req.Namespace
	if namespace == "" {
		namespace = newUUID()
	}

	if s.MaxNamespaceLen > 0 && len(namespace) > s.MaxNamespaceLen {
		writeError(w, http.StatusRequestURITooLong, "namespace too long")
		return
	}

	// Round three review (finding 12): creating a name that ALREADY exists
	// never re-owns it. Everything below this line writes.
	if handled := s.reuseExistingNamespace(w, r, namespace, claims); handled {
		return
	}

	// SR-39: the wall on a name being BORN. It sits after the reuse check
	// on purpose: a namespace pinned before the wall keeps its idempotent
	// create, its reads and its writes; only a new name is held to it.
	if s.refuseBadNamespaceName(w, namespace) {
		return
	}

	// A bearer (claims != nil) gets the server's UUID, or must supply one
	// as random; the operator (nil claims) keeps naming rights.
	if claims != nil && s.refuseChosenID(w, namespace) {
		return
	}

	// Placement: the same first-writer-wins pin every resolve takes.
	nodeID, err := s.router.Resolve(r.Context(), namespace)
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}

	// Ownership is claimed BEFORE the scope is written. Writing the scope first meant a create that then
	// LOST the claim had already replaced the winner's scope: the pin
	// stayed in the winner's tenant while its scope blob named the
	// loser's, so the loser's tenant found it by ?scope= and the winner's
	// own members — grant-holders included — stopped finding it. "Nothing
	// touched" has to mean the scope too.
	if err := s.stampOwnership(r, namespace); err != nil {
		if errors.Is(err, errClusterTenantAsNamespaceTenant) {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}

		if errors.Is(err, errNamespaceClaimedByAnother) {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}

		// A claim that failed to RUN (finding 2) is not a create: the pin
		// carries no tenant and no owner, so answering 200 would hand back
		// a namespace whose own retry then 403s on the tenant check.
		if errors.Is(err, errNamespaceClaimFailed) {
			s.unpinAfterFailedCreate(r, namespace, nil)
			s.writeInternal(w, r, err)
			return
		}

		s.writeStoreRefusalFor(w, r, "display_name", err)
		return
	}

	// The namespace is claimed: it exists from here on, also if a later
	// step refuses the request, so the line is written now.
	s.logChange(r, "namespace created", s.namespaceChanger(r), "namespace", namespace, "node_id", nodeID.ID)

	if req.Scope != nil {
		if err := s.scopes.SetScope(r.Context(), namespace, req.Scope, false); err != nil {
			s.writeInternal(w, r, err)
			return
		}
	}

	// The label last: a collision here leaves a namespace that is claimed,
	// scoped and entirely usable — only unnamed (a review
	// finding).
	if err := s.labelNamespace(r, namespace, req.DisplayName); err != nil {
		s.writeStoreRefusalFor(w, r, "display_name", err)
		return
	}

	if req.Durability != "" {
		if err := s.scopes.SetDurability(r.Context(), namespace, req.Durability); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		s.fanoutDurability(r.Context(), namespace, req.Durability)
	}

	out := s.routeAnswer(r.Context(), namespace, nodeID.ID)
	out["scope"] = req.Scope
	out["display_name"] = req.DisplayName
	out["durability"] = req.Durability
	out["indexes"] = req.Indexes
	if !s.declareIndexesAtBirth(w, r, namespace, req.Indexes, out) {
		return
	}

	writeJSON(w, http.StatusOK, out)
}

// reuseExistingNamespace is finding 12's guard: a
// POST naming a namespace that ALREADY exists never re-owns it.
//
// The defect it closes: handleNamespaceCreate resolves the name with the
// ordinary first-writer-wins Resolve, which for an existing name answers
// its EXISTING pin rather than refusing, and then wrote straight over the
// namespace — SetScope with merge=false replacing the scope, and
// stampOwnership's SetNamespaceOwner (a bare UPDATE of tenant_id and
// owner_membership_id) replacing the tenant and the owner. Any bearer
// holding `write` in any tenant could therefore take another tenant's
// namespace simply by naming it: its own claims became the scope, so the
// rightful tenant's own reads (scopeContainsClaims) then failed on the
// data it had written. Nothing else on the create path checks, because
// bearerOwnsNamespace guards enrich and delete, not create.
//
// The rule, for an existing name — the create answers what the record
// route (GET …/namespaces/{ns}, handleNamespaceMeta) would answer:
//
//   - a bearer inside the pin's tenant that may read the RECORD (the same
//     walls: namespaceReadableByBearer — owner, grant, own sponsor, admin,
//     or an operator-made pin of its tenant) → 200 with the record
//     UNCHANGED. Not 409: clients (and the smoke) create idempotently,
//     and a create that answers "it is already yours, here it is" breaks
//     none of them while still overwriting nothing. Changing a namespace
//     is the enrich route's job (PATCH), which has its own owner check.
//   - any other bearer — another tenant, a pin with no tenant, or a seat
//     of the same tenant with no path to the record → 403 "not
//     available", with no record in the body. Without the record wall a
//     member with no grant read the scope, display name and placement of
//     a namespace the record route hides from it (matrix finding MX-1).
//   - the OPERATOR → 200 unchanged, the same idempotent answer, because
//     creation is creation: restamping an existing namespace's tenant is
//     the meta/enrich route's job, not this one's.
//   - then, for whoever passed: a name in the trash → 409 with the purge
//     date (refuseDeletedName), and a namespace an application created →
//     403 to every bearer (see below).
//   - last, a key with write but not read → 200 with only
//     {namespace, existing}: no record, as the record route needs read.
//
// handled=true means the response is already written. Requires the
// identity store: without it (a deployment with no identity subsystem)
// there is no ownership to protect and the old path stands.
//
// Existence is read from NamespaceOwner, which in the store IS the pin
// row (`statefs_cluster_namespace_pin`), so DELETE …/{ns} — whose Unpin
// deletes that row — frees the name for creation again. The api package's
// fake keeps ownership in a map beside an in-memory directory, so a test
// that deleted a namespace and re-created it would see this refuse where
// the store would not; none does today.
func (s *Server) reuseExistingNamespace(w http.ResponseWriter, r *http.Request, namespace string, claims map[string]any) bool {
	if s.identity == nil {
		return false
	}

	ownerTenantID, _, exists, err := s.identity.NamespaceOwner(r.Context(), namespace)
	if err != nil {
		s.writeInternal(w, r, err)
		return true
	}

	if !exists {
		return false
	}

	if !s.mayReuseNamespace(r, claims, ownerTenantID) {
		writeError(w, http.StatusForbidden, "this namespace is not available to this caller")
		return true
	}

	hidden, err := s.recordHiddenFrom(r, namespace, claims)
	if err != nil {
		s.writeInternal(w, r, err)
		return true
	}

	if hidden {
		writeError(w, http.StatusForbidden, "this namespace is not available to this caller")
		return true
	}

	// The name of a namespace in the trash stays taken until its purge
	// (trash.go). Told plainly, with the date, only to a caller that may
	// read the trashed record (the owner, its own sponsor, an admin, the
	// operator) — the checks above already answered everyone else, so a
	// grantee or a plain member never learns the name is in the trash.
	if s.refuseDeletedName(w, r, namespace) {
		return true
	}

	// A namespace an APPLICATION created is never handed back to a
	// bearer, even one that may read its record (an admin, a grantee):
	// this rule is older than the record wall above and stricter than it,
	// and it stays. The operator still gets the idempotent answer, since
	// it sees everything anyway; the application's own re-create goes
	// through its own route, which reads the creator directly.
	if claims != nil {
		_, createdBy, _, err := s.identity.NamespaceCreator(r.Context(), namespace)
		if err != nil {
			s.writeInternal(w, r, err)
			return true
		}

		if createdBy != nil {
			writeError(w, http.StatusForbidden, "this namespace is not available to this caller")
			return true
		}
	}

	// A key with write but not read keeps its idempotent create, but gets
	// no record: the record route refuses it (bearerMayRead), so the
	// create says only that the name exists and is reachable.
	if s.bearerLacksRead(r, claims) {
		writeJSON(w, http.StatusOK, map[string]any{"namespace": namespace, "existing": true})
		return true
	}

	s.writeExistingNamespace(w, r, namespace)
	return true
}

// bearerLacksRead answers whether this bearer's credential is narrowed
// to exclude the read capability. The operator (nil claims) and
// pre-capability tokens hold read, as bearerCan reads them.
func (s *Server) bearerLacksRead(r *http.Request, claims map[string]any) bool {
	if claims == nil {
		return false
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	return ok && id.Caps != nil && !id.Can(auth.CapRead)
}

// mayReuseNamespace answers whether this caller may be handed an existing
// namespace back unchanged: the operator always (nil claims), a bearer
// only inside its own tenant. An unowned pin (tenantID "") is nobody's,
// so no bearer matches it — PERMISSIONS §5's "no record = nobody's".
func (s *Server) mayReuseNamespace(r *http.Request, claims map[string]any, ownerTenantID string) bool {
	if claims == nil {
		return true
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	return ok && ownerTenantID != "" && id.TenantID == ownerTenantID
}

// recordHiddenFrom answers whether the record route would hide this
// namespace's record from the caller (true = refuse). The operator (nil
// claims) sees every record. A bearer is held to the record route's own
// walls (namespaceReadableByBearer); a pin with no record at all is
// hidden, as the record route answers 404 for it.
func (s *Server) recordHiddenFrom(r *http.Request, namespace string, claims map[string]any) (bool, error) {
	if claims == nil {
		return false, nil
	}

	meta, found, err := s.scopes.NamespaceMetaOf(r.Context(), namespace)
	if err != nil {
		return false, err
	}

	return !found || !s.namespaceReadableByBearer(r, meta), nil
}

// writeExistingNamespace answers an existing namespace in the shape a
// create answers, read back from the store rather than echoed from the
// request — the request's scope, display name, durability and indexes
// were NOT applied, and saying otherwise would be a lie a client acts on.
func (s *Server) writeExistingNamespace(w http.ResponseWriter, r *http.Request, namespace string) {
	node, err := s.router.Resolve(r.Context(), namespace)
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}

	out := s.routeAnswer(r.Context(), namespace, node.ID)
	out["existing"] = true
	meta, found, err := s.scopes.NamespaceMetaOf(r.Context(), namespace)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if found {
		out["scope"] = meta.Scope
		out["display_name"] = meta.DisplayName
		out["durability"] = meta.Durability
		out["indexes"] = meta.Indexes
	}

	writeJSON(w, http.StatusOK, out)
}

// scopeAtBirth is the scope a newly created namespace is born with. A
// bearer's namespaces are BORN inside its tenancy: the scoping claims
// merge into the requested scope, so the creator can always see what it
// made. An explicit value that CONTRADICTS a claim is a refusal (ok
// false), never an escape from the tenant wall. An operator (nil claims)
// gets the requested scope untouched, nil included.
func scopeAtBirth(requested, claims map[string]any) (map[string]any, bool) {
	if claims == nil {
		return requested, true
	}

	if requested == nil {
		requested = map[string]any{}
	}

	for k, v := range claims {
		if existing, present := requested[k]; present && !jsonEqual(existing, v) {
			return nil, false
		}

		requested[k] = v
	}

	return requested, true
}

// declareIndexesAtBirth records and fans out the `indexes` a create call
// carried (P15 §1). An EMPTY list at birth is not a declaration — there is
// nothing to replace on a namespace that has just been minted — so the pin
// keeps its `null` ("never declared") and no member is disturbed; dropping
// indexes is PATCH .../indexes' job, where an empty list means something.
// The fan-out's outcome is folded into out under `index_members` /
// `index_converged` rather than dropped: see declareIndexesOnMembers for
// what a false `index_converged` costs and why nothing repairs it.
// Refusals are already written to w; false means the answer is written.
func (s *Server) declareIndexesAtBirth(
	w http.ResponseWriter,
	r *http.Request,
	namespace string,
	defs []cluster.IndexDefinition,
	// --
	out map[string]any) bool {
	if len(defs) == 0 {
		return true
	}

	if err := s.scopes.SetIndexes(r.Context(), namespace, defs); err != nil {
		writeError(w, statusForScopeWrite(err), err.Error())
		return false
	}

	fanout := s.declareIndexesOnMembers(r.Context(), namespace, defs)
	s.reportIndexFanout(namespace, fanout)
	out["index_members"] = fanout.Outcomes
	out["index_converged"] = fanout.converged()
	return true
}

// handleNamespaceMeta: GET /api/v1/cluster/namespaces/{ns} — the
// directory record: placement + scope.
func (s *Server) handleNamespaceMeta(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeRead(w, r) || !s.scopesEnabled(w) || !s.bearerMayRead(w, r) {
		return
	}

	// The seat is read before the name. A demoted token is 401 for every
	// name. A removed seat stays the 404 of a name that is not pinned.
	wrote, closed := s.holdSeat(w, r)
	if wrote {
		return
	}

	if closed {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	meta, ok, err := s.scopes.NamespaceMetaOf(r.Context(), r.PathValue("ns"))
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !ok {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	// The tenant wall applies to the record itself, not only to routing:
	// a bearer sees the metadata of its own tenant's namespaces only, and
	// inside the tenant only what metaVisibleTo allows. The create of an
	// existing name and the index detail route use the same walls.
	if !s.namespaceReadableByBearer(r, meta) {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	writeJSON(w, http.StatusOK, s.namespaceRecordFor(r.Context(), meta))
}

// metaVisibleTo answers whether this caller may read one namespace's
// RECORD — the same set D-A10 narrows the two searches to, applied to the
// single-namespace route (a review finding). Without it a seat
// refused a ticket, and refused by both searches, could still read the
// namespace's display name, scope and placement by asking for it
// directly, which is the same disclosure by another door.
//
// The operator (no identity in the request) and any admin seat keep the
// whole tenant wall. Any other seat sees it when it owns the pin, holds a
// grant on it, sponsors its owner with read or own, or the pin is unowned
// with no creator (an operator-made namespace, tenant-wide as it has
// always been). The pin's own tenant is checked first, never the scope
// blob (finding 1).
func (s *Server) metaVisibleTo(r *http.Request, meta postgres.NamespaceMeta) bool {
	if s.identity == nil {
		return true
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok {
		return true // the operator's own credential; the route's read wall already ran
	}

	if s.seatClosed(r.Context(), id) {
		return false
	}

	// Ownership is read from the IDENTITY store, the same source
	// handleTicket reads, rather than from the scope record handed in:
	// one source of truth for who may reach a namespace, and no way for
	// the two routes to answer differently about the same pin.
	nsTenant, owner, found, err := s.identity.NamespaceOwner(r.Context(), meta.Namespace)
	if err != nil {
		s.log.Error("ownership lookup failed on namespace meta", "namespace", meta.Namespace, "error", err)
		return false
	}

	if !found {
		return true // no identity record at all: nothing to hide behind
	}

	if nsTenant != "" && id.TenantID != "" && nsTenant != id.TenantID {
		return false
	}

	// In the trash the record is the owner's, the sponsor's and the
	// admins' alone — grants no longer open it (trash.go).
	if meta.DeletedAt != nil {
		return s.trashVisibleTo(r, nsTenant, owner)
	}

	if id.IsAdmin {
		return true
	}

	gated, err := s.namespaceNeedsGrant(r.Context(), meta.Namespace, owner, id.MembershipID)
	if err != nil {
		s.log.Error("creator lookup failed on namespace meta", "namespace", meta.Namespace, "error", err)
		return false
	}

	if !gated {
		return true
	}

	// sponsorOwns is owner-equivalent and stays on lifecycle routes.
	// A read sponsor already gets a read ticket. The record must agree,
	// or that seat can read the data and not the name.
	if owner != nil && s.sponsorAccess(r, actor{Identity: id}, owner) != "" {
		return true
	}

	access, err := s.identity.GrantFor(r.Context(), id.MembershipID, meta.Namespace)
	if err != nil {
		s.log.Error("grant lookup failed on namespace meta", "namespace", meta.Namespace, "error", err)
		return false
	}

	return access != ""
}

// findOrderFromQuery reads and validates the `order` query parameter
// shared by handleNamespaceFind's scope path and findByName (delta 14 /
// RFC-0018 §11): "" (absent) keeps each store's historic ordering;
// "last_append" sorts by last append activity. Any other value is a 400
// naming the two — the caller MUST NOT proceed to the store on a false ok.
func findOrderFromQuery(w http.ResponseWriter, r *http.Request) (order string, ok bool) {
	order = r.URL.Query().Get("order")
	if order == "" || order == "last_append" {
		return order, true
	}

	writeError(w, http.StatusBadRequest, `order must be "" or "last_append"`)
	return "", false
}

// handleNamespaceFind: GET /api/v1/cluster/namespaces?scope=<json>&limit=N
// — every namespace whose scope CONTAINS the given keys/values (a
// namespace scoped {"firm":"x","user":"u1"} matches scope={"firm":"x"}).
// ?q=<text> instead searches DISPLAY NAMES within the caller's tenant.
// ?order=last_append (delta 14 / RFC-0018 §11) sorts either path by last
// append activity instead of the historic pinned_at/newest-first order.
func (s *Server) handleNamespaceFind(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeRead(w, r) || !s.scopesEnabled(w) {
		return
	}

	// The trash listing (trash.go): ?deleted=true answers the caller's
	// tenant's deleted namespaces instead of the live ones.
	if wantsTrash(r) {
		s.listTrash(w, r)
		return
	}

	order, ok := findOrderFromQuery(w, r)
	if !ok {
		return
	}

	// The operator console's combined namespace/group viewer: a TRUE operator credential (never an application,
	// and never a bare cluster-plane "write" seat like the node plane's
	// own floor — isOperatorCaller requires manage, the cross-tenant
	// capability, exactly as the permission matrix's F3 case (a write-only
	// _cluster seat) must still be refused here just as it is on every
	// other tenant-shaped read) naming ?tenant= and/or ?group= gets one
	// query that combines every filter (tenant, group, q, scope, owner)
	// with a total count — additive, and only reachable this way, so a
	// tenant seat's or an application's own search (below) is completely
	// unchanged.
	operatorListing := s.isOperatorCaller(r) && (r.URL.Query().Get("tenant") != "" || r.URL.Query().Get("group") != "")

	// The namespace-group parameters (namespaceclasses.go) ride the tenant
	// name search only. Anywhere else they would be silently ignored — a
	// caller asking for one group would get every namespace and believe
	// it filtered — so they are refused instead.
	if hasClassParams(r) && (operatorListing || !r.URL.Query().Has("q")) {
		writeError(w, http.StatusBadRequest, "class, unclassified, counts and tags ride the name search: send q (it may be empty)")
		return
	}

	if operatorListing {
		s.findNamespacesOperator(w, r, order)
		return
	}

	// A tenant caller lists by name (q may be empty = everything), paged.
	if r.URL.Query().Has("q") {
		s.findByName(w, r, r.URL.Query().Get("q"), order)
		return
	}

	// F8 (RFC-0019 review): a cluster seat's own claims never scope a
	// namespace search as if _cluster were a tenant.
	if s.refuseClusterSeatAsNamespaceTenant(w, r) {
		return
	}

	if id, seated := auth.IdentityFromClaims(s.bearerClaims(r)); seated {
		if s.writeDenial(w, r, s.seatNow(r.Context(), id)) {
			return
		}
	}

	scope := map[string]any{}
	if q := r.URL.Query().Get("scope"); q != "" {
		if err := json.Unmarshal([]byte(q), &scope); err != nil {
			writeError(w, http.StatusBadRequest, "scope must be a JSON object")
			return
		}
	}

	scope, allowed := s.callerScope(r, scope)
	if !allowed {
		writeError(w, http.StatusForbidden, "caller claims do not permit this search")
		return
	}

	// D-A10 narrowing on THIS path too (a review finding): scope
	// containment alone would answer an application-created namespace to
	// every seat in the tenant, which is exactly what the ?q= path was
	// already fixed not to do. The two searches must agree, or the one
	// that leaks is the one everybody uses.
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	viewer, tenantID := s.searchViewer(r)
	metas, err := s.scopes.FindByScope(r.Context(), scope, limit, order, viewer, tenantID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"count": len(metas), "namespaces": metas})
}

// isOperatorCaller answers whether r carries a TRUE operator credential —
// the cluster token itself, or a bearer seated in _cluster holding
// manage, the cross-tenant capability — never an application (whose
// cluster-seat scopes are never manage) and never a bare "write" cluster
// seat (the node plane's own floor, RFC-0015 §3 — the permission
// matrix's own F3 case, which must be refused here exactly as it is on
// every other tenant-shaped read this route already guards). It writes
// nothing to w: this is a plain predicate for a handler that must decide
// which of two ALREADY-authorized (authorizeRead) paths to take, not a
// gate of its own.
func (s *Server) isOperatorCaller(r *http.Request) bool {
	if s.cluster.Verify(r) {
		return true
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok || id.TenantSlug != postgres.ClusterTenantSlug || !id.Can(auth.CapManage) {
		return false
	}

	// A removed cluster seat is not the operator. The handler that needs
	// a 401 or a 500 writes the denial itself (authorizeCluster).
	if s.identity == nil {
		return true
	}

	return s.seatNow(r.Context(), id) == nil
}

// findNamespacesOperator answers the operator console's combined
// namespace/group listing: ?tenant=<slug>
// and/or ?group=<node id>, combinable with ?q=, ?scope=, ?owner=,
// ?order=, ?limit= and ?offset=, in one query via ScopeStore.FindNamespaces
// — see its doc comment for why this exists beside FindByName/FindByScope
// rather than inside them. Reachable only from handleNamespaceFind's
// isOperatorCaller branch.
func (s *Server) findNamespacesOperator(w http.ResponseWriter, r *http.Request, order string) {
	q := r.URL.Query()
	var tenantID string
	if slug := q.Get("tenant"); slug != "" {
		if !s.identityEnabled(w) {
			return
		}

		t, ok, err := s.identity.TenantBySlug(r.Context(), slug)
		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		if !ok {
			writeError(w, http.StatusNotFound, "unknown tenant")
			return
		}

		tenantID = t.ID
	}

	scope := map[string]any{}
	if raw := q.Get("scope"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &scope); err != nil {
			writeError(w, http.StatusBadRequest, "scope must be a JSON object")
			return
		}
	}

	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	filter := postgres.NamespaceListFilter{
		TenantID: tenantID, NodeID: q.Get("group"), Query: q.Get("q"), Scope: scope,
		Owner: q.Get("owner"), Order: order, Limit: limit, Offset: offset,
	}

	rows, total, err := s.scopes.FindNamespaces(r.Context(), filter)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if rows == nil {
		rows = []postgres.NamespaceListingRow{}
	}

	// Console index visibility: a compact per-row summary (count declared,
	// worst state, smallest built_through), batched at one InstancesByGroup
	// call per distinct group in the page — see attachIndexSummaries.
	s.attachIndexSummaries(r.Context(), rows)

	writeJSON(w, http.StatusOK, map[string]any{
		"count": len(rows), "total": total, "namespaces": rows,
		"tenant": q.Get("tenant"), "group": q.Get("group"),
	})
}

// searchViewer answers the narrowing argument for the SCOPE search, which
// runs on a bearer's claims rather than through tenantActor — so there is
// no actor here to hand to viewerFor. The rule is the same one:
// nothing to narrow by for the operator (no identity in the request at
// all) or for an admin seat, which keeps the whole tenant wall; any other
// seat narrows to what it could open.
func (s *Server) searchViewer(r *http.Request) (viewer, tenantID string) {
	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok {
		return "", "" // the operator: no narrowing, no tenant wall
	}

	// The TENANT wall applies to every identity bearer, admins included
	// (a review finding). Containment alone let a
	// pin whose scope merely NAMED another tenant be listed to that
	// tenant's admin, while every other route about it answered 404 — a
	// search that shows what nothing else will admit exists. The pin's own
	// tenant_id column decides here too.
	if id.IsAdmin {
		return "", id.TenantID
	}

	return id.MembershipID, id.TenantID
}

// viewerFor answers FindByName's narrowing argument (RFC-0019 §15.10,
// D-A10): empty for the operator or any IsAdmin seat — the whole tenant
// wall, unchanged — and this actor's own membership id otherwise, so an
// ordinary seat's search answers only what it could actually open.
func viewerFor(a actor) string {
	if a.operator || a.IsAdmin {
		return ""
	}

	return a.MembershipID
}

// findByName answers the display-name search (tenant-bounded by the
// acting identity; the operator names ?tenant=). ?owner=<membership id>
// narrows the page to what that seat created — a filter inside the wall,
// not a wider view.
//
// RFC-0019 §15.6/§15.10 (D-A10): a non-admin seat's answer is narrowed
// further, to what handleTicket would actually grant it a ticket for —
// owned, unowned, granted, or sponsored. The operator and any IsAdmin
// seat keep the whole tenant wall (viewerFor answers "" for them), so
// ?owner= keeps working as the console's inspector expects: a filter
// inside whichever wall applies, never a widening of it.
//
// order is delta 14 / RFC-0018 §11's addition, already validated by
// handleNamespaceFind's findOrderFromQuery before this is called.
func (s *Server) findByName(w http.ResponseWriter, r *http.Request, q, order string) {
	if !s.identityEnabled(w) {
		return
	}

	// Search runs on read: the results are already inside the tenant wall.
	a, ok := s.tenantActorCap(w, r, auth.CapRead, false)
	if !ok {
		return
	}

	group, ok := classFilterFromQuery(w, r)
	if !ok {
		return
	}

	owner := r.URL.Query().Get("owner")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))

	// ONE filter for the page and (when asked) the counts: the same
	// tenant, search, owner and D-A10 viewer, so the numbers and the page
	// are always about the same set (namespaceclasses.go).
	filter := postgres.TenantNamespaceFilter{
		TenantID: a.tenant.ID, Query: q, Tags: group.tags, Owner: owner, Viewer: viewerFor(a),
		Class: group.class, Unclassified: group.unclassified,
		Order: order, Limit: limit, Offset: offset,
	}

	metas, err := s.identity.FindTenantNamespaces(r.Context(), filter)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if metas == nil {
		metas = []postgres.NamespaceMeta{}
	}

	body := map[string]any{"count": len(metas), "namespaces": metas, "owner": owner, "limit": limit, "offset": offset, "page_cap": postgres.PageCap}
	if !group.counts {
		writeJSON(w, http.StatusOK, body)
		return
	}

	counts, err := s.identity.NamespaceClassCounts(r.Context(), filter)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	body["counts"], body["total"] = counts, counts.Total
	writeJSON(w, http.StatusOK, body)
}

// handleNamespaceEnrich: PATCH /api/v1/cluster/namespaces/{ns} — merge
// keys into the scope (application enrichment; existing keys the caller
// does not name survive).
func (s *Server) handleNamespaceEnrich(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.namespaceWritePlane(w, r)
	if !ok || !s.scopesEnabled(w) {
		return
	}

	var req struct {
		Scope map[string]any `json:"scope"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil || len(req.Scope) == 0 {
		writeError(w, http.StatusBadRequest, "body must be {scope:{...}} with at least one key")
		return
	}

	ns := r.PathValue("ns")
	if claims != nil {
		if !s.bearerOwnsNamespace(w, r, ns, claims, false) {
			return
		}

		// Enrichment may add keys, never rewrite the caller's own scoping
		// claims — that would move the namespace across a tenancy line.
		for k, v := range req.Scope {
			if cv, isClaim := claims[k]; isClaim && !jsonEqual(v, cv) {
				writeError(w, http.StatusForbidden, "cannot change your scoping claims")
				return
			}
		}
	}
	if s.refuseIfTrashed(w, r, ns) {
		return
	}

	if err := s.scopes.SetScope(r.Context(), ns, req.Scope, true); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	meta, _, _ := s.scopes.NamespaceMetaOf(r.Context(), ns)
	s.logChange(r, "namespace scope set", s.namespaceChanger(r), "namespace", ns)
	writeJSON(w, http.StatusOK, meta)
}

// handleNamespaceDelete: DELETE /api/v1/cluster/namespaces/{ns} — moves
// the namespace to the TRASH (trash.go): stamped deleted, cordoned on
// every member, hidden from every listing, restorable until its
// purge_after, then purged by the directory's sweep through the full
// teardown below. A deployment with no trash store (the in-memory
// directory) keeps the old immediate teardown.
//
// Who may delete is mayDeleteNamespace, unchanged from before the trash.
func (s *Server) handleNamespaceDelete(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.namespaceWritePlane(w, r)
	if !ok || !s.scopesEnabled(w) {
		return
	}

	ns := r.PathValue("ns")
	if !s.mayDeleteNamespace(w, r, ns, claims, false) {
		return
	}

	if s.trash == nil {
		s.tearDownNamespace(w, r, ns)
		return
	}

	s.moveToTrash(w, r, ns, s.deletingMembership(r))
}

// mayDeleteNamespace is THE delete rule, in one place: the operator (nil
// claims), or inside the tenant wall the owner holding `own`, an admin
// seat holding `manage`, or the owner's sponsor (bearerOwnsNamespace).
// Restore runs the same rule — whoever may delete may undo it. A future
// "manage" GRANT level (not built) is one more
// clause here and nowhere else. Refusals are already written to w.
func (s *Server) mayDeleteNamespace(w http.ResponseWriter, r *http.Request, ns string, claims map[string]any, unnamed bool) bool {
	if claims == nil {
		return true
	}

	return s.bearerOwnsNamespace(w, r, ns, claims, unnamed)
}

// tearDownNamespace is the full teardown — the PURGE since the trash
// landed — written as an HTTP answer. It runs only where there is no trash
// store, and for an admin's purge now (handleNamespacePurge); the sweep
// calls runTeardown directly. See runTeardown for the sequence.
func (s *Server) tearDownNamespace(w http.ResponseWriter, r *http.Request, ns string) {
	if s.refuseIfTransferring(w, r, ns) {
		return
	}

	out := s.runTeardown(r.Context(), ns)
	if out.err != nil {
		s.writeInternal(w, r, out.err)
		return
	}

	writeJSON(w, out.status, out.body)
}

// teardownOutcome is runTeardown's answer: the HTTP status and body the
// old DELETE gave, or err for an internal failure (answered 500).
type teardownOutcome struct {
	status int
	body   map[string]any
	err    error
}

// runTeardown is the full teardown itself, shared by every path that
// really removes a namespace (RFC-0019 amendment: the operator's and the
// application's routes once, now the purge paths) so they cannot drift
// apart. The sequence is unchanged: Lookup -> fanoutDelete -> a partial
// failure answers 502 with per-member outcomes and KEEPS the pin (so the
// caller may retry) -> Unpin (pending deletes + quarantine) -> grants
// removed -> RecordEvent + log -> 200.
func (s *Server) runTeardown(ctx context.Context, ns string) teardownOutcome {
	nodeID, ok, err := s.dir.Lookup(ctx, ns)
	if err != nil {
		return teardownOutcome{err: err}
	}

	if !ok {
		return teardownOutcome{status: http.StatusNotFound, body: map[string]any{"error": "namespace not pinned"}}
	}

	// Fan out to every live member (leader AND replicas hold the data).
	outcomes, contacted, failed, err := s.fanoutDelete(ctx, nodeID, ns)
	if err != nil {
		return teardownOutcome{err: err}
	}

	if failed {
		s.log.Warn("namespace delete incomplete — pin kept for retry", "namespace", ns, "outcomes", outcomes)
		return teardownOutcome{status: http.StatusBadGateway, body: map[string]any{
			"error": "delete incomplete on some members; pin kept — retry", "members": outcomes,
		}}
	}

	pending, err := s.unpinForTeardown(ctx, ns, nodeID, contacted)
	if errors.Is(err, cluster.ErrDeleteRaced) {
		s.log.Warn("namespace delete raced a group change — pin kept for retry", "namespace", ns, "node_id", nodeID, "outcomes", outcomes)
		return teardownOutcome{status: http.StatusConflict, body: map[string]any{"error": err.Error(), "members": outcomes}}
	}

	if err != nil {
		return teardownOutcome{err: err}
	}

	for _, id := range pending {
		outcomes[id] = "pending: deletes on return"
	}

	// The sweep removes the direct grants. statefs_grant has no foreign
	// key to the pin, so unpinning alone leaves the rows. The sweep
	// runs after the member data is gone and the pin is released. A
	// sweep that fails must not turn a completed teardown into a 500.
	// A direct grant stores the pin's incarnation. A row the sweep
	// leaves behind does not match a later pin of the same name.
	if s.identity != nil {
		if removed, err := s.identity.DeleteGrantsForNamespace(ctx, ns); err != nil {
			s.log.Error("grant sweep after namespace delete failed", "namespace", ns, "error", err)
		} else if removed > 0 {
			s.log.Info("grants removed with namespace", "namespace", ns, "grants", removed)
		}
	}

	if len(pending) > 0 {
		s.RecordEvent("warn", nodeID, "namespace-delete",
			"namespace "+ns+" deleted and unpinned; delete pending on "+strings.Join(pending, ", ")+" (applies when they return)")
		s.log.Info("namespace deleted, pending on members", "namespace", ns, "node_id", nodeID, "members", outcomes, "pending", pending)
		return teardownOutcome{status: http.StatusOK, body: map[string]any{
			"deleted": ns, "members": outcomes, "complete": false, "pending": pending,
		}}
	}

	s.RecordEvent("warn", nodeID, "namespace-delete", "namespace "+ns+" deleted from all members and unpinned")
	s.log.Info("namespace deleted", "namespace", ns, "node_id", nodeID, "members", outcomes)
	return teardownOutcome{status: http.StatusOK, body: map[string]any{"deleted": ns, "members": outcomes, "complete": true}}
}

// pendingDeletesEnabled reports whether a member that did not take the
// delete becomes a pending row (RFC-0029 §10 step 2). It needs BOTH the
// store and a ticket signer: without a signer the directory cannot sign
// the entries a member verifies (I-10), so a row could never clear and
// would wedge promotion (I-4) and re-pinning (I-6). Without either, a
// skipped member is skipped and unpinned exactly as before this RFC.
func (s *Server) pendingDeletesEnabled() bool {
	return s.pending != nil && s.ticketSigner != nil
}

// unpinForTeardown removes the pin and answers the members that still owe
// the delete. With pending deletes on it is ALWAYS the store's one call
// for I-2, even when every roster member took the delete: only the store
// knows the group's departed members (purged or deregistered, so the
// fan-out never saw them), and it decides who owes the delete from its
// own snapshot. Off, it is the plain Unpin and nobody is pending.
func (s *Server) unpinForTeardown(ctx context.Context, ns, nodeID string, contacted []string) ([]string, error) {
	if !s.pendingDeletesEnabled() {
		return nil, s.dir.Unpin(ctx, ns)
	}

	return s.pending.UnpinWithPendingDeletes(ctx, ns, nodeID, contacted)
}

// fanoutDelete asks every live member of the group to drop the
// namespace's data. Returns per-member outcomes, the members whose delete
// succeeded (contacted: the store writes a pending row for every other
// member, RFC-0029), and whether any live member failed (the caller keeps
// the pin for retry when one did).
func (s *Server) fanoutDelete(ctx context.Context, nodeID, ns string) (map[string]string, []string, bool, error) {
	outcomes := map[string]string{}
	if s.instances == nil {
		return outcomes, nil, false, nil
	}

	members, err := s.instances.InstancesByGroup(ctx, nodeID)
	if err != nil {
		return nil, nil, false, err
	}

	failed := false
	var contacted []string
	for _, m := range members {
		if m.Status == cluster.InstanceDead || m.ControlURL == "" {
			outcomes[m.ID] = "skipped (dead or no control url)"
			continue
		}

		if err := deleteOnMember(ctx, m.ControlURL, ns, s.cluster); err != nil {
			outcomes[m.ID] = err.Error()
			failed = true
			continue
		}

		outcomes[m.ID] = "deleted"
		contacted = append(contacted, m.ID)
	}

	return outcomes, contacted, failed, nil
}

// deleteOnMember asks one member to drop the namespace's local data.
// cred authenticates the directory to the member's admin surface.
func deleteOnMember(ctx context.Context, controlURL, namespace string, cred clustercred.Credential) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		memberAdminURL(controlURL, "namespace", namespace), nil)
	if err != nil {
		return err
	}

	cred.Attach(req)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("member answered HTTP %d", resp.StatusCode)
	}

	return nil
}

// handleNamespaceCordon: POST /api/v1/cluster/namespaces/{ns}/cordon (or
// /uncordon) — the write freeze. The flag lives on the pin; NEW writer
// resolves are refused 423 at the directory, and the freeze fans out to
// every live member so in-flight writers are refused at the door too
// (best effort — a member that misses the fanout reconciles on its own
// via the settings pull, RFC-0018 §10: on its next heartbeat if it is
// live, on registration if it restarted mid-cordon. The directory-side
// 423 refusal is the backstop for that window.)
func (s *Server) handleNamespaceCordon(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.namespaceWritePlane(w, r)
	if !ok || !s.scopesEnabled(w) {
		return
	}

	ns := r.PathValue("ns")
	if claims != nil && !s.bearerOwnsNamespace(w, r, ns, claims, false) {
		return
	}
	// Cordon and uncordon of a deleted namespace are refused: uncordon
	// would reopen writes on it, and restore already puts back the cordon
	// it had before the delete.
	if s.refuseIfTrashed(w, r, ns) || s.refuseIfTransferring(w, r, ns) {
		return
	}

	cordoned := strings.HasSuffix(r.URL.Path, "/cordon")
	if err := s.scopes.SetCordon(r.Context(), ns, cordoned); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	outcomes := s.fanoutCordon(r.Context(), ns, cordoned)

	verb := "cordoned"
	if !cordoned {
		verb = "uncordoned"
	}

	s.RecordEvent("warn", "", "namespace-cordon", "namespace "+ns+" "+verb)
	s.logChange(r, "namespace "+verb, s.namespaceChanger(r), "namespace", ns, "members", outcomes)
	meta, _, _ := s.scopes.NamespaceMetaOf(r.Context(), ns)
	writeJSON(w, http.StatusOK, map[string]any{"namespace": ns, "cordoned": cordoned, "members": outcomes, "meta": meta})
}

// handleNamespaceDurability: POST /api/v1/cluster/namespaces/{ns}/durability
// {"mode":"sync"|"async"} — the namespace durability FLOOR (RFC-0005 §11).
// Persisted on the pin, fanned out to the owning group's live members so
// leaders stamp shipped batches (replica fsync-at-apply) and doors apply
// the floor. Same resilience as cordon: a member that misses the fanout
// reconciles via the settings pull (RFC-0018 §10) — on its next heartbeat
// if it is live, on registration if it restarted — rather than waiting for
// an operator to re-push.
func (s *Server) handleNamespaceDurability(w http.ResponseWriter, r *http.Request) {
	// Lifecycle: the operator, or inside the wall the owner (own) / an
	// admin (manage) — the same rule as scope, cordon, and delete.
	claims, ok := s.namespaceWritePlane(w, r)
	if !ok || !s.scopesEnabled(w) {
		return
	}

	var req struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {mode: async|sync}")
		return
	}

	ns := r.PathValue("ns")
	if claims != nil && !s.bearerOwnsNamespace(w, r, ns, claims, false) {
		return
	}

	if s.refuseIfTrashed(w, r, ns) {
		return
	}

	if err := s.scopes.SetDurability(r.Context(), ns, req.Mode); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	outcomes := s.fanoutDurability(r.Context(), ns, req.Mode)
	s.RecordEvent("warn", "", "namespace-durability", "namespace "+ns+" durability floor -> "+req.Mode)
	s.logChange(r, "namespace durability set", s.namespaceChanger(r), "namespace", ns, "mode", req.Mode, "members", outcomes)
	writeJSON(w, http.StatusOK, map[string]any{"namespace": ns, "durability": req.Mode, "members": outcomes})
}

// fanoutDurability pushes the floor to the owning group's live members —
// guard-clause flat, same shape as the cordon fanout.
func (s *Server) fanoutDurability(ctx context.Context, ns, mode string) map[string]string {
	outcomes := map[string]string{}
	if s.instances == nil {
		return outcomes
	}

	nodeID, ok, err := s.dir.Lookup(ctx, ns)
	if !ok || err != nil {
		return outcomes
	}

	members, err := s.instances.InstancesByGroup(ctx, nodeID)
	if err != nil {
		return outcomes
	}

	for _, m := range members {
		if m.Status == cluster.InstanceDead || m.ControlURL == "" {
			continue
		}

		if err := postJSON(ctx, memberAdminURL(m.ControlURL, "durability", ns), map[string]string{"mode": mode}, s.cluster); err != nil {
			outcomes[m.ID] = err.Error()
			continue
		}

		outcomes[m.ID] = "ok"
	}

	return outcomes
}

// postJSON is the small control-plane POST helper.
func postJSON(ctx context.Context, url string, body any, cred clustercred.Credential) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(b)))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	cred.Attach(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("member answered HTTP %d", resp.StatusCode)
	}

	return nil
}

// fanoutCordon pushes the freeze to the owning group's live members —
// guard-clause flat: any missing piece just means nobody to notify.
func (s *Server) fanoutCordon(ctx context.Context, ns string, cordoned bool) map[string]string {
	outcomes := map[string]string{}
	if s.instances == nil {
		return outcomes
	}

	nodeID, ok, err := s.dir.Lookup(ctx, ns)
	if !ok || err != nil {
		return outcomes
	}

	members, err := s.instances.InstancesByGroup(ctx, nodeID)
	if err != nil {
		return outcomes
	}

	for _, m := range members {
		if m.Status == cluster.InstanceDead || m.ControlURL == "" {
			continue
		}

		if err := cordonOnMember(ctx, m.ControlURL, ns, cordoned, s.cluster); err != nil {
			outcomes[m.ID] = err.Error()
			continue
		}

		outcomes[m.ID] = "ok"
	}

	return outcomes
}

// cordonOnMember pushes the freeze flag to one member (cred = the
// directory's credential for the member admin surface).
func cordonOnMember(ctx context.Context, controlURL, namespace string, cordoned bool, cred clustercred.Credential) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	body, _ := json.Marshal(map[string]bool{"cordoned": cordoned})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		memberAdminURL(controlURL, "cordon", namespace), strings.NewReader(string(body)))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	cred.Attach(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("member answered HTTP %d", resp.StatusCode)
	}

	return nil
}

// namespaceChanger is who created a namespace, with the tenant that
// stampOwnership gave it: a bearer's own tenant, or the operator's
// ?tenant= when that tenant exists (else stampOwnership claims nothing,
// and the line names no tenant). A signed bearer that names no seat is
// named by its sub. The verified cluster credential sent with a bearer
// marks the line authorized_by=cluster_token.
func (s *Server) namespaceChanger(r *http.Request) changer {
	operator := s.cluster.Enabled() && clustercred.Presented(r) && s.cluster.Verify(r)
	claims := s.bearerClaims(r)
	if id, ok := auth.IdentityFromClaims(claims); ok && id.MembershipID != "" {
		return changer{id: id, operator: operator, tenant: id.TenantSlug}
	}

	if sub, _ := claims["sub"].(string); sub != "" {
		tenant, _ := claims["tenant"].(string)
		return changer{sub: sub, operator: operator, tenant: tenant}
	}

	return changer{operator: operator, tenant: s.claimedTenant(r)}
}

// namespaceOfChanger is the caller, named in the tenant the namespace
// belongs to. An application's token is a _cluster seat. The line names
// the pin's tenant, which is the namespace's tenant.
func (s *Server) namespaceOfChanger(r *http.Request, ns string) changer {
	c := s.namespaceChanger(r)
	if slug := s.namespaceTenant(r, ns); slug != "" {
		c.tenant = slug
	}

	return c
}

// namespaceTenant is the slug of the pin's tenant.
func (s *Server) namespaceTenant(r *http.Request, ns string) string {
	if s.identity == nil {
		return ""
	}

	tenantID, _, ok, err := s.identity.NamespaceOwner(r.Context(), ns)
	if err != nil || !ok || tenantID == "" {
		return ""
	}

	t, found, err := s.identity.TenantByID(r.Context(), tenantID)
	if err != nil || !found {
		return ""
	}

	return t.Slug
}

// tenantSlug is the slug of a tenant id. A missing id is an empty slug.
func (s *Server) tenantSlug(ctx context.Context, id *string) string {
	if id == nil || *id == "" || s.identity == nil {
		return ""
	}

	t, found, err := s.identity.TenantByID(ctx, *id)
	if err != nil || !found {
		return ""
	}

	return t.Slug
}

// claimedTenant is the operator's ?tenant= when that tenant exists: the
// one stampOwnership claimed the namespace for.
func (s *Server) claimedTenant(r *http.Request) string {
	slug := r.URL.Query().Get("tenant")
	if slug == "" || s.identity == nil {
		return ""
	}

	if _, found, err := s.identity.TenantBySlug(r.Context(), slug); err != nil || !found {
		return ""
	}

	return slug
}
