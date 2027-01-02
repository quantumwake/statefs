// indexmanage.go — index management one index at a time, for the CLI's
// `statefs index` verbs and the home portal's Indexes panel:
//
//	POST   /api/v1/cluster/namespaces/{ns}/indexes                 add one index
//	DELETE /api/v1/cluster/namespaces/{ns}/indexes/{name}          drop one index
//	POST   /api/v1/cluster/namespaces/{ns}/indexes/{name}/rebuild  rebuild one index
//	GET    /api/v1/cluster/namespaces/{ns}/columns                 the namespace's columns
//
// The first three change the declaration that PATCH .../indexes replaces
// wholesale (indexes.go), and take the SAME gate: the operator, or a
// bearer that owns the namespace (cap own) or administers its tenant (cap
// manage) — namespaceWritePlane then bearerOwnsNamespace, PERMISSIONS.md
// §0. A peer that only holds a grant on the namespace is refused. Each one
// reads the stored declaration, changes one entry, validates the result
// with the same mirror of pkg/index's rules, and ends in
// storeIndexDeclaration: the pin row, the push to every live member, and
// the settings version the members pull from when a push misses them.
//
// A rebuild raises the index's Generation. The member compares a
// definition as a whole, so the raised generation is a changed definition:
// it drops the index's postings and files and builds them again from
// position zero, in the background when the namespace is large (pkg/index
// build.go). The rebuild needs no member route of its own, and a member
// that was down catches up through its settings pull like any change.
//
// Two changes made at the same moment are last-writer-wins on the pin
// row, exactly as two PATCH calls are: the declaration is one value.
//
// The columns route reads the schema from a live member of the owning
// group (GET /admin/schema/{ns} on its control endpoint, the newest sealed
// block's Parquet footer, or a sample of the newest rows when nothing has
// sealed yet). It takes the read gate of GET .../namespaces/{ns}: anyone
// who may read the namespace's record may read its column names.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// errIndexChange is a declaration change the caller asked for that cannot
// be made; status is what the route answers.
type errIndexChange struct {
	status  int
	message string
}

func (e errIndexChange) Error() string { return e.message }

// indexChange turns the stored declaration into the new one.
type indexChange func(current []cluster.IndexDefinition) ([]cluster.IndexDefinition, error)

// changeIndexDeclaration is the shared body of the add, drop and rebuild
// routes: the lifecycle gate, the stored declaration, the change, the
// validation, and storeIndexDeclaration. Refusals are written to w.
func (s *Server) changeIndexDeclaration(w http.ResponseWriter, r *http.Request, change indexChange) {
	claims, ok := s.namespaceWritePlane(w, r)
	if !ok || !s.scopesEnabled(w) {
		return
	}

	ns := r.PathValue("ns")
	if claims != nil && !s.bearerOwnsNamespace(w, r, ns, claims, false) {
		return
	}

	if s.refuseIfTrashed(w, r, ns) {
		return
	}

	meta, found, err := s.scopes.NamespaceMetaOf(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !found {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	defs, err := change(meta.Indexes)
	var refusal errIndexChange
	if errors.As(err, &refusal) {
		writeError(w, refusal.status, refusal.message)
		return
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if err := validateIndexDeclaration(defs); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.storeIndexDeclaration(w, r, ns, defs)
}

// indexPosition answers where name sits in defs, or -1.
func indexPosition(defs []cluster.IndexDefinition, name string) int {
	for i, def := range defs {
		if def.Name == name {
			return i
		}
	}

	return -1
}

// handleIndexAdd: POST /api/v1/cluster/namespaces/{ns}/indexes with one
// definition as the body ({"name","type","column"} plus the vector
// fields). A name already declared answers 409: a changed definition under
// an existing name is a different index, and the caller drops the old one
// first so that the change is deliberate. The generation always starts at
// zero.
func (s *Server) handleIndexAdd(w http.ResponseWriter, r *http.Request) {
	var def cluster.IndexDefinition
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&def); err != nil {
		writeError(w, http.StatusBadRequest, "body must be one index definition {name, type, column}")
		return
	}

	def.Generation = 0
	s.changeIndexDeclaration(w, r, func(current []cluster.IndexDefinition) ([]cluster.IndexDefinition, error) {
		if indexPosition(current, def.Name) >= 0 {
			return nil, errIndexChange{http.StatusConflict, fmt.Sprintf("index %q is already declared; drop it first to change it", def.Name)}
		}

		return append(append([]cluster.IndexDefinition{}, current...), def), nil
	})
}

// handleIndexDrop: DELETE /api/v1/cluster/namespaces/{ns}/indexes/{name}.
// The members delete the index's postings and files on their next open of
// the declaration. A name not declared answers 404.
func (s *Server) handleIndexDrop(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.changeIndexDeclaration(w, r, func(current []cluster.IndexDefinition) ([]cluster.IndexDefinition, error) {
		at := indexPosition(current, name)
		if at < 0 {
			return nil, errIndexChange{http.StatusNotFound, fmt.Sprintf("no index %q on this namespace", name)}
		}

		kept := make([]cluster.IndexDefinition, 0, len(current)-1)
		kept = append(kept, current[:at]...)
		return append(kept, current[at+1:]...), nil
	})
}

// handleIndexRebuild: POST
// /api/v1/cluster/namespaces/{ns}/indexes/{name}/rebuild. It raises the
// index's generation (see this file's doc comment). A name not declared
// answers 404.
func (s *Server) handleIndexRebuild(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.changeIndexDeclaration(w, r, func(current []cluster.IndexDefinition) ([]cluster.IndexDefinition, error) {
		at := indexPosition(current, name)
		if at < 0 {
			return nil, errIndexChange{http.StatusNotFound, fmt.Sprintf("no index %q on this namespace", name)}
		}

		changed := append([]cluster.IndexDefinition{}, current...)
		changed[at].Generation++
		return changed, nil
	})
}

// isTenantBearer answers whether r carries a bearer of an ordinary tenant
// seat: a person, an agent or an application inside a tenant. The read
// and service tokens are not bearers; a _cluster seat is not a tenant.
func (s *Server) isTenantBearer(r *http.Request) bool {
	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	return ok && id.TenantSlug != postgres.ClusterTenantSlug
}

// namespaceReadableByBearer is the record-read wall of handleNamespaceMeta
// for one bearer: the namespace is inside the caller's tenant wall
// (insideScopeWall), and metaVisibleTo lets this seat see it (owner,
// grant, sponsor, admin, or a tenant-wide namespace).
func (s *Server) namespaceReadableByBearer(r *http.Request, meta postgres.NamespaceMeta) bool {
	return s.insideScopeWall(r, meta) && s.metaVisibleTo(r, meta)
}

// bearerMayRead refuses a bearer whose credential lacks the read
// capability, on the routes that read one namespace's record: the record,
// its columns and its index detail. The ticket route already refuses such
// a credential a read ticket; without this, a key minted with manage (or
// write) alone could read a record whose data it cannot open. The
// operator (the cluster token, or a _cluster seat holding manage), the
// read and service tokens, and pre-capability tokens pass, as bearerCan
// lets them. Refusals are already written to w.
func (s *Server) bearerMayRead(w http.ResponseWriter, r *http.Request) bool {
	if s.isOperatorCaller(r) {
		return true
	}

	return s.bearerCan(w, r, s.bearerClaims(r), auth.CapRead)
}

// insideScopeWall answers whether the namespace is inside the caller's
// permitted scope (P12). The operator and the read token have no scope
// constraint. The ordinary test: the namespace's scope blob contains the
// caller's scoping claims.
//
// One more way in, for an identity bearer whose only scoping claim is its
// own tenant: the pin's tenant_id column names that tenant. The pin's
// column is the source of truth for the tenant (PERMISSIONS §5.3.3), and
// it is what the ticket route checks. Without this, a pin the operator
// made with ?tenant= and no scope gave the tenant's members a ticket, but
// a 404 on the record and a 403 on the create of its name. A pin with
// no tenant_id still needs the scope blob, as before; a bearer with
// narrower scoping claims than its tenant still needs the blob too.
func (s *Server) insideScopeWall(r *http.Request, meta postgres.NamespaceMeta) bool {
	if s.scopeAuth == nil {
		return true
	}

	permitted, ok := s.scopeAuth.PermittedScope(r)
	if !ok || permitted == nil || scopeContainsClaims(meta.Scope, permitted) {
		return true
	}

	return s.pinInBearersOwnTenant(r, meta.Namespace, permitted)
}

// pinInBearersOwnTenant answers whether the bearer is an identity whose
// only scoping claim is its own tenant, and the pin's tenant_id is that
// tenant. Ownership is read from the identity store, as metaVisibleTo and
// the ticket route read it. A lookup error answers false (fails closed).
func (s *Server) pinInBearersOwnTenant(r *http.Request, namespace string, permitted map[string]any) bool {
	if s.identity == nil || len(permitted) != 1 {
		return false
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok || id.TenantID == "" || !jsonEqual(permitted["tenant"], id.TenantSlug) {
		return false
	}

	nsTenant, _, found, err := s.identity.NamespaceOwner(r.Context(), namespace)
	if err != nil {
		s.log.Error("ownership lookup failed on the scope wall", "namespace", namespace, "error", err)
		return false
	}

	return found && nsTenant == id.TenantID
}

// redactFleetCounts removes what a tenant must not read from the detail
// answer: how many namespaces each member reported and holds, across
// every tenant on it. The member's state for THIS namespace stays.
func (detail *namespaceIndexesDetail) redactFleetCounts() {
	for i := range detail.Indexes {
		for j := range detail.Indexes[i].Members {
			detail.Indexes[i].Members[j].ReportedNamespaces = 0
			detail.Indexes[i].Members[j].HeldNamespaces = 0
		}
	}
}

// namespaceColumns is GET .../columns' answer: the column names and types
// a member reads for the namespace, and where they came from ("block": the
// newest sealed block's schema; "sample": the newest rows, because nothing
// has sealed yet; "none": the namespace holds no rows).
type namespaceColumns struct {
	Namespace string            `json:"namespace"`
	Source    string            `json:"source"`
	Columns   []namespaceColumn `json:"columns"`
}

// namespaceColumn is one column: its name and the type the member read.
type namespaceColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// columnsTimeout bounds the member call behind GET .../columns. A schema
// read touches one Parquet footer or a few rows.
const columnsTimeout = 5 * time.Second

// handleNamespaceColumns: GET /api/v1/cluster/namespaces/{ns}/columns.
// The read gate is handleNamespaceMeta's. The members are asked in order,
// the primary first, and the first answer wins; no live member answers
// 503, because the columns exist but nobody can read them now.
func (s *Server) handleNamespaceColumns(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeRead(w, r) || !s.scopesEnabled(w) || !s.bearerMayRead(w, r) {
		return
	}

	meta, ok, err := s.scopes.NamespaceMetaOf(r.Context(), r.PathValue("ns"))
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	wrote, closed := s.holdSeat(w, r)
	if wrote {
		return
	}

	if !ok || (!s.isOperatorCaller(r) && s.bearerClaims(r) != nil && (closed || !s.namespaceReadableByBearer(r, meta))) {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	members, err := s.groupMembers(r.Context(), meta.Namespace)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	var lastErr error
	for _, m := range primaryFirst(members) {
		if !m.Alive() || m.ControlURL == "" {
			continue
		}

		columns, err := s.memberColumns(r.Context(), m, meta.Namespace)
		if err != nil {
			lastErr = err
			continue
		}

		writeJSON(w, http.StatusOK, columns)
		return
	}

	message := "no live member could read the columns"
	if lastErr != nil {
		message += ": " + lastErr.Error()
	}

	writeError(w, http.StatusServiceUnavailable, message)
}

// primaryFirst orders a group's members with the primary first, so the
// columns come from the member that has seen the newest rows.
func primaryFirst(members []cluster.Instance) []cluster.Instance {
	ordered := make([]cluster.Instance, 0, len(members))
	for _, m := range members {
		if m.Role == cluster.RolePrimary {
			ordered = append(ordered, m)
		}
	}

	for _, m := range members {
		if m.Role != cluster.RolePrimary {
			ordered = append(ordered, m)
		}
	}

	return ordered
}

// memberColumns asks one member for a namespace's columns:
//
//	GET {control_url}/admin/schema/{ns}
//
// with the cluster credential, the same door the declaration push uses.
func (s *Server) memberColumns(ctx context.Context, m cluster.Instance, ns string) (namespaceColumns, error) {
	ctx, cancel := context.WithTimeout(ctx, columnsTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, memberAdminURL(m.ControlURL, "schema", ns), nil)
	if err != nil {
		return namespaceColumns{}, err
	}

	s.cluster.Attach(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return namespaceColumns{}, fmt.Errorf("columns from %s: %w", m.ID, err)
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return namespaceColumns{}, fmt.Errorf("columns from %s: status %d", m.ID, resp.StatusCode)
	}

	var out namespaceColumns
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&out); err != nil {
		return namespaceColumns{}, fmt.Errorf("columns from %s: %w", m.ID, err)
	}

	out.Namespace = ns
	if out.Columns == nil {
		out.Columns = []namespaceColumn{}
	}

	return out, nil
}
