// scopes.go — namespace identity metadata: the scope blob (claim-like
// keys and values: user id, firm, tenant, …) each namespace is linked
// to, living ON the pin row (the pin IS the namespace's directory
// record). Search is JSONB containment over a GIN index.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// ErrNamespaceNotPinned is what a pin-row writer returns when the
// namespace has no pin row: the caller asked to change a namespace that
// does not exist, which is a 404 at the API, not a storage failure.
var ErrNamespaceNotPinned = errors.New("namespace is not pinned")

// ErrGroupUnknown is what NamespaceSettingsByNode returns when nodeID
// names no group row at all (RFC-0018 §10.9.3) — a member pulling
// settings for a group the directory has never registered, distinct
// from a registered group that simply has no pins.
var ErrGroupUnknown = errors.New("group is not registered")

// NamespaceMeta is one namespace's directory record: placement + scope.
type NamespaceMeta struct {
	Namespace  string         `json:"namespace"`
	NodeID     string         `json:"node_id"`
	PinnedAt   time.Time      `json:"pinned_at"`
	Scope      map[string]any `json:"scope"`
	Cordoned   bool           `json:"cordoned"`   // writes refused while true
	Durability string         `json:"durability"` // 'async' | 'sync' — the namespace durability FLOOR (RFC-0005 §11)
	// RFC-0011 v2: human name (searchable; "" = unnamed) + ownership.
	DisplayName       string  `json:"display_name"`
	TenantID          string  `json:"tenant_id,omitempty"`
	OwnerMembershipID *string `json:"owner_membership_id,omitempty"`
	// CreatedByMembershipID is the RFC-0019 amendment's confinement key: an
	// application's own seat, stamped ONCE at creation (StampNamespaceCreator)
	// and never changed — nil for a namespace the operator created, or one
	// created before this amendment. Distinct from OwnerMembershipID (which
	// an application-created namespace never carries: the application holds
	// no ticket and no grant on what it creates).
	CreatedByMembershipID *string `json:"created_by_membership_id,omitempty"`
	// Indexes is what the namespace declares (P15 §1 / RFC-0018 §3),
	// beside scope and durability. It carries NO omitempty on purpose:
	// the three states must stay distinguishable on the wire, and
	// omitempty would collapse the first two —
	//
	//	null  never declared        (indexes_json IS NULL)
	//	[]    declared, then dropped (indexes_json = '[]')
	//	[...] declared
	//
	// The per-member STATE of each declared index (aggregated from
	// heartbeats) is not stored here: it is computed at read time
	// (cluster/pkg/api's index_state) because it depends on live group
	// membership, not the pin row.
	Indexes []cluster.IndexDefinition `json:"indexes"`
	// AllowedKinds is the namespace's rules for row kinds (RFC-0035). nil,
	// and no field on the wire, means no rules.
	AllowedKinds *cluster.AllowedKinds `json:"allowed_kinds,omitempty"`
	// Head and LastAppendAt are delta 14's activity signal (RFC-0018
	// §11): Head is the head RecordAppends last applied for this
	// namespace — usually the highest ever seen, though a PRIMARY's
	// report LOWERS it when it corrects a stale high-water mark (review
	// finding 4). LastAppendAt is the heartbeat receive time of the last
	// genuine RISE (nil = never; neither a lowering nor a post-repin
	// adoption moves it). Both are stamped ONLY by RecordAppends, from a
	// member's heartbeat — never by an append itself.
	//
	// Head is a POINTER so the wire keeps three states apart, which low
	// note (b) of the round-two re-read asked for: `"head": 0` is "never
	// reported a rise", a number is the reported head, and NO head key at
	// all is "unknown" — the state a repin leaves behind until the new
	// primary's first report is adopted. Reading `head: 0` beside an old
	// `last_append_at` would otherwise say a namespace with real history
	// is empty, which is not what the row means.
	Head         *int64     `json:"head,omitempty"`
	LastAppendAt *time.Time `json:"last_append_at,omitempty"`
	// DeletedAt, DeletedByMembershipID and PurgeAfter are the trash
	// (trash.go): nil on a live namespace. A namespace with DeletedAt set is
	// cordoned, hidden from every listing, readable only by its owner and
	// the tenant's admins, and purged by the directory's sweep once
	// PurgeAfter has passed — unless restored first.
	DeletedAt             *time.Time `json:"deleted_at,omitempty"`
	DeletedByMembershipID *string    `json:"deleted_by,omitempty"`
	PurgeAfter            *time.Time `json:"purge_after,omitempty"`
}

// SetScope writes a namespace's scope. Merge folds the given keys into
// the existing blob (JSONB ||, application enrichment); otherwise the
// blob is replaced whole.
//
//	namespace the pinned namespace.
//	scope     the keys/values to record.
//	merge     true = enrich (existing keys survive), false = replace.
func (s *Store) SetScope(
	ctx context.Context,
	namespace string,
	scope map[string]any,
	// --
	merge bool) error {
	b, err := json.Marshal(scope)
	if err != nil {
		return fmt.Errorf("marshal scope: %w", err)
	}

	expr := `$2::jsonb`
	if merge {
		expr = `scope || $2::jsonb`
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_pin SET scope = `+expr+` WHERE namespace = $1`,
		namespace, string(b))
	if err != nil {
		return fmt.Errorf("set scope: %w", err)
	}

	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("set scope: namespace %q is not pinned", namespace)
	}

	return nil
}

// NamespaceMetaByNode lists a node's pins WITH their identity (display
// name, scope, tenant, owner) — what the operator console shows per group.
func (s *Store) NamespaceMetaByNode(ctx context.Context, nodeID string) ([]NamespaceMeta, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+pinColumns+` FROM statefs_cluster_namespace_pin WHERE node_id = $1 ORDER BY display_name, namespace`, nodeID)
	if err != nil {
		return nil, fmt.Errorf("namespace meta by node: %w", err)
	}

	defer rows.Close()
	var out []NamespaceMeta
	for rows.Next() {
		meta, err := scanPin(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, meta)
	}

	return out, rows.Err()
}

const pinColumns = `namespace, node_id, pinned_at, scope::text, cordoned, durability, display_name, tenant_id, owner_membership_id, indexes_json::text, head, last_append_at, created_by_membership_id, deleted_at, deleted_by_membership_id, purge_after, allowed_kinds::text`

// pinColumnsP is pinColumns qualified by the alias p, for the readers that
// join other tables (statefs_grant has its own namespace column).
const pinColumnsP = `p.namespace, p.node_id, p.pinned_at, p.scope::text, p.cordoned, p.durability,
		        p.display_name, p.tenant_id, p.owner_membership_id, p.indexes_json::text,
		        p.head, p.last_append_at, p.created_by_membership_id,
		        p.deleted_at, p.deleted_by_membership_id, p.purge_after, p.allowed_kinds::text`

// scanPin decodes one pin row (shared by the meta/find readers).
func scanPin(sc interface{ Scan(...any) error }) (NamespaceMeta, error) {
	var meta NamespaceMeta
	var scope string
	var tid, oid, indexesJSON, createdBy, deletedBy, allowedKinds sql.NullString
	var lastAppendAt, deletedAt, purgeAfter sql.NullTime
	// head is NULLABLE: NULL is "unknown after a repin" (see Repin) and
	// stays nil here, so it leaves the wire entirely rather than reading
	// as the 0 that means "never reported a rise" (low note (b)).
	var head sql.NullInt64
	if err := sc.Scan(&meta.Namespace, &meta.NodeID, &meta.PinnedAt, &scope, &meta.Cordoned, &meta.Durability, &meta.DisplayName, &tid, &oid, &indexesJSON, &head, &lastAppendAt, &createdBy, &deletedAt, &deletedBy, &purgeAfter, &allowedKinds); err != nil {
		return meta, err
	}

	meta.DeletedAt, meta.DeletedByMembershipID, meta.PurgeAfter = trashFields(deletedAt, deletedBy, purgeAfter)

	if head.Valid {
		value := head.Int64
		meta.Head = &value
	}

	if err := json.Unmarshal([]byte(scope), &meta.Scope); err != nil {
		return meta, fmt.Errorf("unmarshal scope: %w", err)
	}

	meta.TenantID = tid.String
	if oid.Valid {
		meta.OwnerMembershipID = &oid.String
	}

	if createdBy.Valid {
		meta.CreatedByMembershipID = &createdBy.String
	}

	if lastAppendAt.Valid {
		// review nit (2026-09-14): lib/pq scans a TIMESTAMPTZ back in the
		// session's own location, not necessarily UTC — normalise here so
		// the wire (RFC3339 via json.Marshal) never carries a
		// session-local offset for what is always a UTC instant
		// (RecordAppends stores at.UTC()).
		t := lastAppendAt.Time.UTC()
		meta.LastAppendAt = &t
	}

	// A NULL or `null` indexes_json leaves meta.Indexes nil — "never
	// declared". A stored `[]` decodes to an empty, NON-nil slice, which
	// is the "declared, then dropped" the wire shape depends on.
	if declared, ok := decodableJSON(indexesJSON); ok {
		if err := json.Unmarshal(declared, &meta.Indexes); err != nil {
			return meta, fmt.Errorf("unmarshal indexes of %q: %w", meta.Namespace, err)
		}
	}

	rules, err := decodeAllowedKinds(allowedKinds)
	if err != nil {
		return meta, fmt.Errorf("allowed kinds of %q: %w", meta.Namespace, err)
	}

	meta.AllowedKinds = rules
	return meta, nil
}

// NamespaceMetaOf answers one namespace's directory record.
func (s *Store) NamespaceMetaOf(ctx context.Context, namespace string) (NamespaceMeta, bool, error) {
	meta, err := scanPin(s.db.QueryRowContext(ctx,
		`SELECT `+pinColumns+` FROM statefs_cluster_namespace_pin WHERE namespace = $1`, namespace))
	if errors.Is(err, sql.ErrNoRows) {
		return meta, false, nil
	}

	if err != nil {
		return meta, false, fmt.Errorf("namespace meta: %w", err)
	}

	return meta, true, nil
}

// namespaceFindOrderBy renders the `order` parameter FindByName and
// FindByScope both accept (delta 14 / RFC-0018 §11) as an ORDER BY clause
// fragment: "" keeps the historic pinned_at-descending order; "last_append"
// sorts by the last heartbeat that stamped a rise, descending, with
// never-stamped rows last, then by namespace for a stable order among
// those (RecordAppends is what stamps last_append_at; nothing on the
// append path does). qualify prefixes each column reference — FindByName
// joins other tables and needs "p." to stay unambiguous (statefs_grant
// has its own namespace column); FindByScope joins nothing and passes "".
// The API layer rejects any value other than "" or "last_append" before
// either store method is ever called, so an unrecognized value reaching
// here still answers a valid, safe default rather than malformed SQL.
func namespaceFindOrderBy(order, qualify string) string {
	if order == "last_append" {
		return qualify + "last_append_at DESC NULLS LAST, " + qualify + "namespace"
	}

	return qualify + "pinned_at DESC"
}

// FindByScope lists namespaces whose scope CONTAINS every given key/value
// (JSONB @> — a namespace scoped {"firm":"x","user":"u1"} matches a
// search for {"firm":"x"}). Newest pins first, or `order="last_append"`
// for the delta-14 activity ordering (see namespaceFindOrderBy).
//
//	scope the required key/value pairs (empty matches everything).
//	limit max rows (<=0 takes 100).
//	order "" (pinned_at desc) or "last_append".
func (s *Store) FindByScope(
	ctx context.Context,
	scope map[string]any,
	// --
	limit int,
	order string,
	// --
	viewer string,
	tenantID string) ([]NamespaceMeta, error) {
	if limit <= 0 {
		limit = 100
	}

	b, err := json.Marshal(scope)
	if err != nil {
		return nil, fmt.Errorf("marshal scope: %w", err)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+pinColumnsP+`
		   FROM statefs_cluster_namespace_pin p
		   LEFT JOIN statefs_effective_grant g ON g.membership_id::text = $3 AND g.namespace = p.namespace
		   LEFT JOIN statefs_membership owner_m ON owner_m.id = p.owner_membership_id
		  WHERE p.scope @> $1::jsonb
		    AND p.deleted_at IS NULL
		    AND ($4 = '' OR p.tenant_id::text = $4)
		    AND ($3 = '' OR p.owner_membership_id::text = $3
		         OR (p.owner_membership_id IS NULL AND p.created_by_membership_id IS NULL)
		         OR g.access IN ('read', 'write') OR owner_m.sponsor_id::text = $3)
		  ORDER BY `+namespaceFindOrderBy(order, "p.")+`
		  LIMIT $2`, string(b), limit, viewer, tenantID)
	if err != nil {
		return nil, fmt.Errorf("find by scope: %w", err)
	}

	return collectPins(rows)
}

// FindByName lists a tenant's namespaces whose display name contains q
// (case-insensitive) — the console's search box. Newest first.
// An empty q lists everything, one page at a time (PageCap). A non-empty
// owner (a membership id) narrows the page to the namespaces that seat
// created — the inspector's "Owns" list.
//
// RFC-0019 §15.6/§15.10 (D-A10): viewer is the caller's own membership id;
// empty means no narrowing (the operator and an admin seat pass empty, so
// they keep the whole tenant wall). A non-empty viewer restricts the
// result to pins this caller could obtain a ticket for — handleTicket's
// own rule (§15.6), re-read as a set: the viewer owns the pin, or the pin
// is unowned AND has no creator (an operator-made pin — reachable by any
// seat in the tenant, exactly as at ticket time), or the viewer's
// effective grant on the namespace is read or write, or the pin's owner
// is a seat the viewer sponsors. RFC-0019 §16 (I-A11.6) is why "unowned" alone is not enough
// any more: an APPLICATION-created pin is unowned by design and is
// grant-gated at ticket time, so listing it to every seat in the tenant
// would break the parity this clause exists to keep — a seat would read
// the name, label and scope of a namespace it could never open. The narrowing is one
// more clause in the SAME WHERE as q and owner — not a second read
// intersected in Go — so LIMIT/OFFSET page the NARROWED set: filter
// before paging, never a short page padded from rows the caller cannot
// see, and no count or offset ever discloses the size of what the tenant
// actually holds. The two LEFT JOINs answer at most one row apiece
// (statefs_effective_grant is one row per seat and namespace;
// statefs_membership's key is its own id), so neither can multiply a pin
// into duplicate rows. A direct none is not access.
//
// order is delta 14's addition (RFC-0018 §11): "" keeps the ORDER BY
// above; "last_append" sorts by last_append_at descending, never-stamped
// last, then namespace (see namespaceFindOrderBy) — limit/offset and the
// viewer narrowing above are unchanged and still apply to the NARROWED
// set before either ordering runs.
func (s *Store) FindByName(ctx context.Context, tenantID, q, owner, viewer string, limit, offset int, order string) ([]NamespaceMeta, error) {
	// The WHERE above lives in tenantNamespaceBase (nsclasses.go), shared
	// with the class page and the class counts so the three can never
	// disagree about what a caller may list. No class filter here.
	return s.FindTenantNamespaces(ctx, TenantNamespaceFilter{
		TenantID: tenantID, Query: q, Owner: owner, Viewer: viewer,
		Order: order, Limit: limit, Offset: offset,
	})
}

// NamespaceListFilter is the operator console's combined "namespaces /
// groups" tab query: every filter the tab
// needs — tenant, group, a name substring, scope containment, and an
// owner — in ONE struct, so FindNamespaces answers one narrowed set that
// paging and the total both agree on, rather than a Go-side intersection
// of several separate reads. Operator-plane only: see
// Server.findNamespacesOperator, the one caller, which is gated to a
// true operator credential or a _cluster seat holding write/manage — it
// carries no D-A10 viewer narrowing, because the operator plane already
// sees the whole installation.
type NamespaceListFilter struct {
	TenantID string         // "" = every tenant
	NodeID   string         // "" = every group (the pin's node_id)
	Query    string         // display-name/namespace substring; "" = no filter
	Scope    map[string]any // containment; nil/empty = no filter
	Owner    string         // owner membership id; "" = no filter
	Order    string         // "" | "last_append" (namespaceFindOrderBy)
	Limit    int
	Offset   int
}

// NamespaceListingRow is one row of the combined listing: a NamespaceMeta
// plus the two joined display fields the console table needs (tenant
// slug, owner username) so it never has to resolve a tenant id or a
// membership id into a name of its own, and an explicit
// ApplicationCreated flag (CreatedByMembershipID says the same thing,
// but the console asked for it named plainly).
type NamespaceListingRow struct {
	NamespaceMeta
	TenantSlug         string `json:"tenant_slug,omitempty"`
	OwnerUsername      string `json:"owner_username,omitempty"`
	ApplicationCreated bool   `json:"application_created"`
	// IndexSummary is left nil HERE — FindNamespaces has no view of live
	// group membership, only the pin row — and filled in by the API layer
	// (Server.attachIndexSummaries, cluster/pkg/api/indexes.go) for every
	// row whose Indexes is non-empty, batched at ONE InstancesByGroup call
	// per distinct node_id in the page rather than once per namespace.
	IndexSummary *cluster.IndexSummary `json:"index_summary,omitempty"`
}

// namespaceListPageCap is this listing's own page cap: 500, smaller than the general PageCap (1000) because
// every row here carries two extra joins.
const namespaceListPageCap = 500

func clampNamespaceListPage(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = 100
	}

	if limit > namespaceListPageCap {
		limit = namespaceListPageCap
	}

	if offset < 0 {
		offset = 0
	}

	return limit, offset
}

// FindNamespaces is the operator console's combined namespace/group
// viewer. It exists because FindByName and FindByScope each answer only
// half of what the console's "namespaces" tab needs: FindByName takes a
// tenant and a name but no scope or group filter and no total; FindByScope
// takes a scope but resolves its own tenant narrowing from the CALLER's
// bearer claims rather than an explicit tenant, and offers no group
// filter, no name substring, and no offset. Combining the filters here —
// tenant, group (node_id), name, scope, owner, one page, one total — is
// additive: it changes nothing about either existing method or the tenant-
// seat/application searches built on them (D-A10 is untouched).
//
// total is a second COUNT(*) over the identical WHERE clause — an extra
// sequential pass at today's namespace counts (thousands, per RFC-0023
// §1's evidence), which is an acceptable cost for a console pager. A
// keyset-paginated count (or dropping the total for a plain "load more")
// is the scalable fix once a single tenant's namespace count outgrows
// this, and is left as FUTURE WORK rather than solved here.
func (s *Store) FindNamespaces(ctx context.Context, f NamespaceListFilter) ([]NamespaceListingRow, int, error) {
	limit, offset := clampNamespaceListPage(f.Limit, f.Offset)
	scope := f.Scope
	if scope == nil {
		scope = map[string]any{}
	}

	scopeJSON, err := json.Marshal(scope)
	if err != nil {
		return nil, 0, fmt.Errorf("find namespaces: marshal scope: %w", err)
	}

	const where = `
		  WHERE ($1 = '' OR p.tenant_id::text = $1)
		    AND ($2 = '' OR p.node_id = $2)
		    AND ($3 = '' OR p.display_name ILIKE '%' || $3 || '%' OR p.namespace ILIKE '%' || $3 || '%')
		    AND ($4 = '' OR p.owner_membership_id::text = $4)
		    AND p.scope @> $5::jsonb
		    AND p.deleted_at IS NULL`

	args := []any{f.TenantID, f.NodeID, f.Query, f.Owner, string(scopeJSON)}

	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM statefs_cluster_namespace_pin p`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("find namespaces: count: %w", err)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT p.namespace, p.node_id, p.pinned_at, p.scope::text, p.cordoned, p.durability,
		        p.display_name, p.tenant_id, p.owner_membership_id, p.indexes_json::text,
		        p.head, p.last_append_at, p.created_by_membership_id,
		        p.deleted_at, p.deleted_by_membership_id, p.purge_after, p.allowed_kinds::text,
		        coalesce(t.slug, ''), coalesce(oi.username, '')
		   FROM statefs_cluster_namespace_pin p
		   LEFT JOIN statefs_tenant t ON t.id = p.tenant_id
		   LEFT JOIN statefs_membership om ON om.id = p.owner_membership_id
		   LEFT JOIN statefs_identity oi ON oi.id = om.identity_id`+where+`
		  ORDER BY `+namespaceFindOrderBy(f.Order, "p.")+`
		  LIMIT $6 OFFSET $7`, append(append([]any{}, args...), limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("find namespaces: %w", err)
	}

	defer rows.Close()
	out := []NamespaceListingRow{}
	for rows.Next() {
		var row NamespaceListingRow
		var scopeText string
		var tid, oid, indexesJSON, createdBy, deletedBy, allowedKinds sql.NullString
		var lastAppendAt, deletedAt, purgeAfter sql.NullTime
		var head sql.NullInt64
		if err := rows.Scan(&row.Namespace, &row.NodeID, &row.PinnedAt, &scopeText, &row.Cordoned, &row.Durability,
			&row.DisplayName, &tid, &oid, &indexesJSON, &head, &lastAppendAt, &createdBy,
			&deletedAt, &deletedBy, &purgeAfter, &allowedKinds,
			&row.TenantSlug, &row.OwnerUsername); err != nil {
			return nil, 0, fmt.Errorf("find namespaces: scan: %w", err)
		}

		row.DeletedAt, row.DeletedByMembershipID, row.PurgeAfter = trashFields(deletedAt, deletedBy, purgeAfter)

		if head.Valid {
			v := head.Int64
			row.Head = &v
		}

		if err := json.Unmarshal([]byte(scopeText), &row.Scope); err != nil {
			return nil, 0, fmt.Errorf("find namespaces: unmarshal scope: %w", err)
		}

		row.TenantID = tid.String
		if oid.Valid {
			row.OwnerMembershipID = &oid.String
		}

		if createdBy.Valid {
			c := createdBy.String
			row.CreatedByMembershipID = &c
			row.ApplicationCreated = true
		}

		if lastAppendAt.Valid {
			t := lastAppendAt.Time.UTC()
			row.LastAppendAt = &t
		}

		if declared, ok := decodableJSON(indexesJSON); ok {
			if err := json.Unmarshal(declared, &row.Indexes); err != nil {
				return nil, 0, fmt.Errorf("find namespaces: unmarshal indexes of %q: %w", row.Namespace, err)
			}
		}

		rules, err := decodeAllowedKinds(allowedKinds)
		if err != nil {
			return nil, 0, fmt.Errorf("find namespaces: allowed kinds of %q: %w", row.Namespace, err)
		}

		row.AllowedKinds = rules
		out = append(out, row)
	}

	return out, total, rows.Err()
}

// RecordAppends stamps the activity signal a heartbeat's Appended detail
// carries (delta 14 / RFC-0018 §11): for every namespace in appended
// whose reported head is HIGHER than the pin's stored head, head advances
// to the reported value and last_append_at becomes at (the directory's
// heartbeat receive time — see cluster.HeartbeatObservation.ReceivedAt,
// never the append's own instant). One statement for the whole map, so a
// heartbeat with many risen namespaces costs one indexed UPDATE, not one
// per namespace.
//
// The `a.head > p.head` guard is what makes a rise idempotent and immune
// to out-of-order delivery: a retried or duplicate heartbeat (or two
// directory replicas racing on the same store) can only ever raise head
// this way, never lower it or refresh last_append_at for a head that did
// not actually move. `p.node_id = $4` additionally refuses to touch a
// namespace that has since moved to another node — a stale heartbeat
// from the namespace's PREVIOUS owner must not stamp the new owner's pin
// row.
//
// review finding 4 (2026-09-14): a head that only ever rises goes stale
// when the live one drops BELOW it — an operator repin to a node with a
// lower head (see Repin, which sets head to NULL for exactly this reason),
// or a failover whose new primary truncated to a fork point. Nothing then
// stamps again until real activity climbs back past the old high-water
// mark. So a report whose head is LOWER than the stored one is not simply
// ignored: when role is the group's PRIMARY, the stored head is lowered
// to match (the primary's own head is the authoritative one after a
// truncation) but last_append_at is left exactly as it was — a lowering
// is a correction, not an append, so it must not read as fresher activity
// than genuinely happened. A REPLICA's lower report is still ignored
// outright: a replica can legitimately lag the primary mid-catch-up, and
// that lag must never be mistaken for the primary's own truncation.
//
// review round two (2026-09-14), the repin case: a NULL stored head is
// "unknown", and the first report after it is ADOPTED at whatever value
// it carries with last_append_at left alone — a move is not activity, and
// a namespace idle for a month must not read as active the instant an
// operator repins it. Only Repin writes NULL; a fresh pin still starts at
// 0, so a genuinely new namespace's first append is still stamped.
//
// Low note (a) from the round-two re-read: only the PRIMARY may adopt.
// A replica of the new group can report first, mid-catch-up, and an
// adoption of its LAGGING head would leave the pin below the live truth —
// the primary's own next report then looks like a rise and stamps "now"
// for rows that predate the move, which is the very thing the NULL is
// there to prevent. So the unknown head waits for the primary; until it
// arrives the pin simply stays unknown, which is the honest answer.
//
// review finding 1 (2026-09-14): names/heads used to come straight off Go
// map iteration, so two concurrent callers reporting the SAME risen
// namespaces (a group's primary and its replicas heartbeating together)
// built their arrays in unrelated orders. The UPDATE's nested-loop plan
// takes each unnest() row's pin lock in ARRAY order, so different orders
// meant different lock orders — measured on a real rig: 6 writers x 100
// rounds x 512 entries produced 597 deadlocks in 600 calls. Sorting by
// namespace before building the arrays gives every caller the SAME lock
// order regardless of map iteration, at no cost to the statement's shape
// (still one UPDATE for the whole map) — measured 0 deadlocks. A
// deadlocked call is not merely slow: it stalls the heartbeat ack for the
// deadlock timeout and loses that beat's stamps, which the member never
// re-sends because its baseline (node.reportedHeads) has already moved.
//
// This is telemetry, not a setting (RFC-0018 §10's I-2 bump does NOT
// apply): head/last_append_at are never pulled or applied by a member,
// so there is nothing here for a member to converge on, and no
// settings_version bump belongs on this write.
//
//	nodeID   the group whose pin rows may be stamped — only pins currently
//	         owned by this node are touched (see above).
//	role     the reporting member's OWN role (from the heartbeat ack) —
//	         only a PRIMARY's report may lower a stale stored head.
//	appended namespace -> the new head to (maybe) stamp; empty is a no-op.
//	at       the heartbeat's receive time (cluster.HeartbeatObservation.ReceivedAt).
func (s *Store) RecordAppends(ctx context.Context, nodeID string, role cluster.Role, appended map[string]int64, at time.Time) error {
	if len(appended) == 0 {
		return nil
	}

	// Sorted pairs, not raw map iteration — see the deadlock finding above.
	type appendPair struct {
		ns   string
		head int64
	}

	pairs := make([]appendPair, 0, len(appended))
	for ns, head := range appended {
		pairs = append(pairs, appendPair{ns: ns, head: head})
	}

	sort.Slice(pairs, func(i, j int) bool { return pairs[i].ns < pairs[j].ns })

	names := make([]string, len(pairs))
	heads := make([]int64, len(pairs))
	for i, p := range pairs {
		names[i] = p.ns
		heads[i] = p.head
	}

	_, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_pin p
		    SET head = a.head,
		        last_append_at = CASE WHEN p.head IS NOT NULL AND a.head > p.head THEN $3 ELSE p.last_append_at END
		   FROM unnest($1::text[], $2::bigint[]) AS a(ns, head)
		  WHERE p.namespace = a.ns AND p.node_id = $4
		    AND (a.head > p.head
		         OR (p.head IS NULL AND $5 = 'PRIMARY')
		         OR (a.head < p.head AND $5 = 'PRIMARY'))`,
		pq.Array(names), pq.Array(heads), at.UTC(), nodeID, string(role))
	if err != nil {
		return fmt.Errorf("record appends: %w", err)
	}

	return nil
}

// collectPins drains a pin query.
func collectPins(rows *sql.Rows) ([]NamespaceMeta, error) {
	defer rows.Close()
	var out []NamespaceMeta
	for rows.Next() {
		meta, err := scanPin(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, meta)
	}

	return out, rows.Err()
}

// bumpGroupAndSetPin is the shared shape every settings writer uses
// (RFC-0018 §10.9.2 / I-2): in ONE statement it locks and bumps the
// settings_version of the group row that owns namespace, then applies
// setClause to the pin row — so the version bump and the pin write are
// never observable apart. setClause must assign exactly one column via
// $2 (e.g. "cordoned = $2"); value is that column's new value. It is a
// STRING LITERAL at every call site and must stay one: it is spliced
// into the statement, so caller-supplied text here would be injection.
//
// Why it is gapless (I-2). Postgres runs a data-modifying WITH exactly
// once and always to completion, whether or not the outer query reads
// its output, so the bump is not conditional on the pin update. The
// bump's UPDATE takes the group row's lock; a second settings write to
// ANY namespace of the same group blocks there, and when the first
// commits, READ COMMITTED re-evaluates the second against the committed
// row, so `settings_version + 1` counts from the value the first left.
// Two writers of one group therefore produce v+1 and v+2, never two
// v+1s and never a skipped number.
//
// Why RowsAffected still means "not pinned". The statement's row count
// is the OUTER update's — the pin write. With no pin row the scalar
// subquery is NULL, the bump matches nothing, `bumped` is empty, and
// the pin update's IN list is empty: zero rows, no bump, the caller's
// existing not-pinned signal unchanged. The converse holds because the
// pin's node_id is a FOREIGN KEY into statefs_cluster_node: a pinned
// namespace always has a group row to lock, so `bumped` is never empty
// for a pin that exists, and a real pin can never be misreported as
// unpinned. The seemingly redundant `node_id IN (SELECT ...)` is what
// ties the two halves together: were that FK ever dropped, an orphan
// pin would be refused rather than written without a bump.
//
//	namespace  the pinned namespace whose group settings_version bumps.
//	setClause  the pin column assignment, e.g. "cordoned = $2".
//	value      the value bound to $2 in setClause.
func (s *Store) bumpGroupAndSetPin(ctx context.Context, namespace, setClause string, value any) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`WITH bumped AS (
		   UPDATE statefs_cluster_node
		      SET settings_version = settings_version + 1
		    WHERE node_id = (SELECT node_id FROM statefs_cluster_namespace_pin WHERE namespace = $1)
		   RETURNING node_id)
		 UPDATE statefs_cluster_namespace_pin
		    SET `+setClause+`
		  WHERE namespace = $1 AND node_id IN (SELECT node_id FROM bumped)`,
		namespace, value)
	if err != nil {
		return 0, err
	}

	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected: %w", err)
	}

	return rowsAffected, nil
}

// SetCordon flips a namespace's write freeze. Cordoned namespaces refuse
// NEW writer resolves at the directory and appends at cooperating
// members; reads are untouched. Bumps the owning group's
// settings_version in the same statement as the pin write (RFC-0018
// §10.4 I-2), so a member's next heartbeat ack can tell the change
// happened even if the cordon push never reached it.
func (s *Store) SetCordon(ctx context.Context, namespace string, cordoned bool) error {
	rowsAffected, err := s.bumpGroupAndSetPin(ctx, namespace, "cordoned = $2", cordoned)
	if err != nil {
		return fmt.Errorf("set cordon: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("set cordon: namespace %q is not pinned", namespace)
	}

	return nil
}

// SetDurability flips a namespace's durability FLOOR (RFC-0005 §11
// three-level resolution: floor -> session -> call, strengthen-only).
// Bumps the owning group's settings_version in the same statement as the
// pin write (RFC-0018 §10.4 I-2), so a member's next heartbeat ack can
// tell the change happened even if the durability push never reached it.
func (s *Store) SetDurability(ctx context.Context, namespace, mode string) error {
	if mode != "async" && mode != "sync" {
		return fmt.Errorf("durability must be async|sync, got %q", mode)
	}

	rowsAffected, err := s.bumpGroupAndSetPin(ctx, namespace, "durability = $2", mode)
	if err != nil {
		return fmt.Errorf("set durability: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("set durability: namespace %q is not pinned", namespace)
	}

	return nil
}

// SetIndexes replaces a namespace's declared indexes WHOLESALE (P15 §1 /
// RFC-0018 §3) — birth (POST /namespaces) or a later
// PATCH /namespaces/{ns}/indexes. defs is stored exactly as given; nil
// stores an empty JSON array, not SQL NULL, so a caller that once declared
// indexes and now drops all of them reads back `"indexes": []`, not the
// `null` that means "never declared". Validation is the API layer's job
// (cluster/pkg/api mirrors pkg/index's rules) — this is storage only.
// Bumps the owning group's settings_version in the same statement as the
// pin write (RFC-0018 §10.4 I-2), so a member's next heartbeat ack can
// tell the declaration changed even if the fan-out push never reached it.
//
// An unpinned namespace is ErrNamespaceNotPinned, so the API can answer
// 404 for it and 500 for a genuine storage failure.
func (s *Store) SetIndexes(ctx context.Context, namespace string, defs []cluster.IndexDefinition) error {
	if defs == nil {
		defs = []cluster.IndexDefinition{}
	}

	b, err := json.Marshal(defs)
	if err != nil {
		return fmt.Errorf("marshal indexes: %w", err)
	}

	rowsAffected, err := s.bumpGroupAndSetPin(ctx, namespace, "indexes_json = $2::jsonb", string(b))
	if err != nil {
		return fmt.Errorf("set indexes %q: %w", namespace, err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("set indexes %q: %w", namespace, ErrNamespaceNotPinned)
	}

	return nil
}

// NamespaceSettingsByNode answers a member's settings pull (RFC-0018
// §10.9.3): the group's settings_version and one entry — cordon,
// durability, indexes — per namespace pinned to it. settings_version is
// read from statefs_cluster_node BEFORE the pin rows are read, never
// after (I-3), so a settings write racing this call can only make the
// returned version an UNDER-claim relative to the rows paired with it —
// never a claim of more than the rows actually carry. An under-claim
// costs the caller one extra pull on the next ack; an over-claim would
// cost a missed change, which this ordering rules out. A nodeID with no
// group row at all is ErrGroupUnknown, distinct from a registered group
// that simply has no pins (which answers version 0 and an empty list).
// The reverse — pins whose group row is missing — cannot happen: the pin's
// node_id is a FOREIGN KEY into statefs_cluster_node, so a group that has
// pins always has a row for the version read to find.
//
// On any error the settings slice is nil: a caller must never mistake a
// truncated read for the group's whole record and record the version as
// applied over it (that would be exactly the over-claim I-3 forbids).
//
//	nodeID the group whose settings are being pulled.
func (s *Store) NamespaceSettingsByNode(ctx context.Context, nodeID string) (int64, []cluster.NamespaceSettings, error) {
	var version int64
	err := s.db.QueryRowContext(ctx,
		`SELECT settings_version FROM statefs_cluster_node WHERE node_id = $1`, nodeID).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, ErrGroupUnknown
	}

	if err != nil {
		return 0, nil, fmt.Errorf("namespace settings version of %q: %w", nodeID, err)
	}

	// Only now the rows: the version above is already fixed, so it can
	// only under-claim what these rows carry, never over-claim it (I-3).
	rows, err := s.db.QueryContext(ctx,
		`SELECT namespace, cordoned, durability, indexes_json::text
		   FROM statefs_cluster_namespace_pin WHERE node_id = $1 ORDER BY namespace`, nodeID)
	if err != nil {
		return version, nil, fmt.Errorf("namespace settings by node %q: %w", nodeID, err)
	}

	defer rows.Close()
	settings, err := collectNamespaceSettings(rows)
	if err != nil {
		return version, nil, fmt.Errorf("namespace settings by node %q: %w", nodeID, err)
	}

	return version, settings, nil
}

// BumpSettingsEpoch advances the cluster-wide settings epoch (RFC-0019
// §15.5, D-A9, amended 2026-09-13) by exactly one and answers the new
// value. Called whenever an application's own CORS origin list changes
// — SetApplicationCORSOrigins — or an application carrying a non-empty
// list is revoked or purged, so a change that moves no group's OWN
// settings_version still reaches every member within one heartbeat
// (group_version + epoch is what handleGroupSettings and the heartbeat
// ack both report). Persisted rather than kept in memory: it must never
// go backward across a directory restart, which an in-memory counter
// reset to 0 on every boot would risk the moment group_version had
// already advanced past a prior bump.
func (s *Store) BumpSettingsEpoch(ctx context.Context) (int64, error) {
	var epoch int64
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO statefs_cluster_settings (id, epoch) VALUES ('singleton', 1)
		   ON CONFLICT (id) DO UPDATE SET epoch = statefs_cluster_settings.epoch + 1
		 RETURNING epoch`).Scan(&epoch)
	if err != nil {
		return 0, fmt.Errorf("bump settings epoch: %w", err)
	}

	return epoch, nil
}

// SettingsEpoch reads the cluster-wide settings epoch without changing
// it — 0 when nothing has ever bumped it (no row yet).
func (s *Store) SettingsEpoch(ctx context.Context) (int64, error) {
	var epoch int64
	err := s.db.QueryRowContext(ctx, `SELECT epoch FROM statefs_cluster_settings WHERE id = 'singleton'`).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}

	if err != nil {
		return 0, fmt.Errorf("settings epoch: %w", err)
	}

	return epoch, nil
}

// ApplicationCORSOriginsOf answers one application identity's own CORS
// origin allowlist (RFC-0019 §15.5, D-A9, amended). found=false: no such
// identity. isApplication=false: the row exists but is some other kind.
// Both are 404 "unknown application" at the handler — an application may
// not learn which of the two it hit, since that would answer "does this
// username exist" for every identity in the installation.
func (s *Store) ApplicationCORSOriginsOf(ctx context.Context, identityID string) (origins []string, isApplication, found bool, err error) {
	var kind, joined string
	err = s.db.QueryRowContext(ctx,
		`SELECT kind, cors_origins FROM statefs_identity WHERE id = $1`, identityID).Scan(&kind, &joined)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, false, nil
	}

	if err != nil {
		return nil, false, false, fmt.Errorf("application cors origins: %w", err)
	}

	return SplitCaps(joined), kind == "application", true, nil
}

// SetApplicationCORSOrigins replaces one application identity's own CORS
// origin allowlist wholesale (RFC-0019 §15.5, D-A9, amended) — validated
// by the caller (the API layer) before it ever reaches here. ok=false:
// no such identity, or it is not kind 'application'.
func (s *Store) SetApplicationCORSOrigins(ctx context.Context, identityID string, origins []string) (ok bool, err error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_identity SET cors_origins = $2 WHERE id = $1 AND kind = 'application'`,
		identityID, strings.Join(origins, ","))
	if err != nil {
		return false, fmt.Errorf("set application cors origins: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ApplicationOrigins answers the settings pull's two CORS shapes
// (RFC-0019 §15.5/§15.10, D-A9 amended): union is every DISTINCT origin
// any LIVE application (a non-retired _cluster seat) has registered, and
// byTenant maps each tenant's slug to the origins of the application
// that CREATED it — the narrower list the member's per-request check
// (D-A9's "tighter check") applies once a ticket names that tenant. A
// retired application's row is excluded from both by the join on
// m.retired_at IS NULL, so revoking one drops its origins on the very
// next pull with no separate cleanup step.
//
// byTenant carries an entry for EVERY tenant a live application created,
// including one whose application has registered no origin of its own
// (an empty entry, which the API layer then fills with the operator's
// own list alone). Filtering those out instead would be the weaker
// answer: absence from the map means "fall back to the union", so a
// tenant belonging to an application that declared nothing would be
// reachable from any OTHER application's registered origin — exactly the
// cross-application reach the tighter check exists to close.
func (s *Store) ApplicationOrigins(ctx context.Context) (union []string, byTenant map[string][]string, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT i.cors_origins
		   FROM statefs_identity i
		   JOIN statefs_membership m ON m.identity_id = i.id
		   JOIN statefs_tenant ct ON ct.id = m.tenant_id AND ct.slug = $1
		  WHERE i.kind = 'application' AND m.retired_at IS NULL AND i.cors_origins <> ''`,
		ClusterTenantSlug)
	if err != nil {
		return nil, nil, fmt.Errorf("application origins (union): %w", err)
	}

	seen := map[string]bool{}
	for rows.Next() {
		var joined string
		if err := rows.Scan(&joined); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("application origins (union): %w", err)
		}

		for _, o := range SplitCaps(joined) {
			if !seen[o] {
				seen[o] = true
				union = append(union, o)
			}
		}
	}

	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("application origins (union): %w", err)
	}

	rows.Close()

	tenantRows, err := s.db.QueryContext(ctx,
		`SELECT t.slug, i.cors_origins
		   FROM statefs_tenant t
		   JOIN statefs_membership m ON m.id = t.created_by_membership_id
		   JOIN statefs_identity i ON i.id = m.identity_id
		  WHERE i.kind = 'application' AND m.retired_at IS NULL`)
	if err != nil {
		return nil, nil, fmt.Errorf("application origins (by tenant): %w", err)
	}

	defer tenantRows.Close()
	byTenant = map[string][]string{}
	for tenantRows.Next() {
		var slug, joined string
		if err := tenantRows.Scan(&slug, &joined); err != nil {
			return nil, nil, fmt.Errorf("application origins (by tenant): %w", err)
		}

		byTenant[slug] = SplitCaps(joined)
	}

	if err := tenantRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("application origins (by tenant): %w", err)
	}

	return union, byTenant, nil
}

// collectNamespaceSettings drains a pin-row cursor into the settings a
// member must hold, one entry per row, in the cursor's order.
//
// The Indexes decode is scanPin's three-state rule verbatim: a SQL NULL
// or the JSON literal `null` leaves Indexes nil ("never declared"), while
// a stored `[]` decodes to an empty, NON-nil slice ("declared, then
// dropped"). The member reads those two the same way; the wire keeps them
// apart because the directory's own record does.
//
//	rows a cursor over namespace, cordoned, durability, indexes_json::text.
func collectNamespaceSettings(rows *sql.Rows) ([]cluster.NamespaceSettings, error) {
	var out []cluster.NamespaceSettings
	for rows.Next() {
		var settings cluster.NamespaceSettings
		var indexesJSON sql.NullString
		if err := rows.Scan(&settings.Namespace, &settings.Cordoned, &settings.Durability, &indexesJSON); err != nil {
			return nil, fmt.Errorf("scan namespace settings: %w", err)
		}

		if declared, ok := decodableJSON(indexesJSON); ok {
			if err := json.Unmarshal(declared, &settings.Indexes); err != nil {
				return nil, fmt.Errorf("unmarshal indexes of %q: %w", settings.Namespace, err)
			}
		}

		out = append(out, settings)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate namespace settings: %w", err)
	}

	return out, nil
}
