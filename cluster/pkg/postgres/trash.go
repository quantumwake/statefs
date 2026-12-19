// trash.go — the namespace trash (2026-11-30): soft delete
// with a retention window.
//
// A deleted namespace is not torn down. Its pin row is stamped with
// deleted_at, deleted_by_membership_id and purge_after, and it is
// cordoned through the same column, settings bump and member pull every
// other cordon uses — so writes are refused on every member while the
// data, the name, the owner and the grants all stay exactly where they
// were. Restore clears the stamp and puts the cordon back to what it was
// before the delete. Once purge_after has passed, the directory's sweep
// runs the ordinary teardown (fan-out delete, pending deletes, unpin,
// quarantine), which removes the pin row and with it every trace here.
//
// "Deleted" is NOT parley's "archived": an archived namespace is still
// wanted and still takes writes. Nothing in this file touches archive.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// DefaultNamespaceRetentionDays is the trash window a tenant gets unless
// the operator sets another.
const DefaultNamespaceRetentionDays = 30

// MinNamespaceRetentionDays and MaxNamespaceRetentionDays bound the
// setting; the schema's CHECK constraint holds the same range.
const (
	MinNamespaceRetentionDays = 1
	MaxNamespaceRetentionDays = 365
)

// PurgeLease is how long one purge run owns a trashed namespace before
// another runner (the sweep on any directory replica, or a retried purge
// now) may take it over. A teardown is bounded by its member fan-out (30 s
// per member), so a lease this long only ever expires on a runner that
// died mid-purge.
const PurgeLease = 10 * time.Minute

// Trash errors. The API maps each onto its own answer.
var (
	// ErrNamespaceNotDeleted: restore or purge of a live namespace.
	ErrNamespaceNotDeleted = errors.New("namespace is not deleted")
	// ErrNamespaceAlreadyDeleted: a delete of a namespace already in the trash.
	ErrNamespaceAlreadyDeleted = errors.New("namespace is already deleted")
	// ErrRestoreWindowClosed: restore after purge_after, or after a purge
	// has started (its member-side delete may already have run).
	ErrRestoreWindowClosed = errors.New("namespace retention window has closed")
	// ErrRetentionOutOfRange: a retention outside 1..365 days.
	ErrRetentionOutOfRange = errors.New("namespace_retention_days must be between 1 and 365")
)

// TrashRecord is one namespace in the trash: what the listing and the
// delete/restore answers carry.
type TrashRecord struct {
	Namespace             string    `json:"namespace"`
	NodeID                string    `json:"node_id"`
	DisplayName           string    `json:"display_name"`
	TenantID              string    `json:"tenant_id,omitempty"`
	OwnerMembershipID     *string   `json:"owner_membership_id,omitempty"`
	CreatedByMembershipID *string   `json:"created_by_membership_id,omitempty"`
	DeletedAt             time.Time `json:"deleted_at"`
	DeletedByMembershipID *string   `json:"deleted_by,omitempty"`
	PurgeAfter            time.Time `json:"purge_after"`
	// CordonedBeforeDelete is the cordon restore puts back. Not on the wire.
	CordonedBeforeDelete bool `json:"-"`
	// PurgeStarted: a purge has claimed this namespace; restore is refused.
	PurgeStarted bool `json:"purge_started,omitempty"`
}

// trashFields maps the three nullable trash columns onto NamespaceMeta's
// pointers (nil on a live namespace).
func trashFields(deletedAt sql.NullTime, deletedBy sql.NullString, purgeAfter sql.NullTime) (*time.Time, *string, *time.Time) {
	if !deletedAt.Valid {
		return nil, nil, nil
	}

	at := deletedAt.Time.UTC()
	var by *string
	if deletedBy.Valid {
		v := deletedBy.String
		by = &v
	}

	var after *time.Time
	if purgeAfter.Valid {
		v := purgeAfter.Time.UTC()
		after = &v
	}

	return &at, by, after
}

const trashColumns = `namespace, node_id, display_name, coalesce(tenant_id::text, ''), owner_membership_id::text,
	created_by_membership_id, deleted_at, deleted_by_membership_id, purge_after, cordoned_before_delete,
	purge_claimed_at IS NOT NULL`

// scanTrash decodes one trashColumns row.
func scanTrash(sc interface{ Scan(...any) error }) (TrashRecord, error) {
	var rec TrashRecord
	var owner, createdBy, deletedBy sql.NullString
	if err := sc.Scan(&rec.Namespace, &rec.NodeID, &rec.DisplayName, &rec.TenantID, &owner, &createdBy,
		&rec.DeletedAt, &deletedBy, &rec.PurgeAfter, &rec.CordonedBeforeDelete, &rec.PurgeStarted); err != nil {
		return rec, err
	}

	rec.DeletedAt = rec.DeletedAt.UTC()
	rec.PurgeAfter = rec.PurgeAfter.UTC()
	rec.OwnerMembershipID = nullableString(owner)
	rec.CreatedByMembershipID = nullableString(createdBy)
	rec.DeletedByMembershipID = nullableString(deletedBy)
	return rec, nil
}

// TrashNamespace moves a live namespace to the trash in ONE statement:
// the stamp, the cordon and the owning group's settings_version bump land
// together (bumpGroupAndSetPin's I-2 shape), so a member that misses the
// cordon push still learns of it on its next settings pull.
//
// purge_after is computed in the same statement from the tenant's
// namespace_retention_days as it stands NOW (a namespace with no tenant —
// an operator pin made without ?tenant= — gets the default), so a later
// change to the setting never moves this date.
//
//	namespace  the pinned, live namespace.
//	deletedBy  the deleting seat's membership id; nil for the operator.
//
// A namespace already in the trash answers ErrNamespaceAlreadyDeleted with
// its existing record; an unpinned one answers ErrNamespaceNotPinned.
func (s *Store) TrashNamespace(ctx context.Context, namespace string, deletedBy *string) (TrashRecord, error) {
	now := s.now().UTC()
	rec, err := scanTrash(s.db.QueryRowContext(ctx,
		`WITH bumped AS (
		   UPDATE statefs_cluster_node
		      SET settings_version = settings_version + 1
		    WHERE node_id = (SELECT node_id FROM statefs_cluster_namespace_pin
		                      WHERE namespace = $1 AND deleted_at IS NULL)
		   RETURNING node_id)
		 UPDATE statefs_cluster_namespace_pin p
		    SET cordoned_before_delete = p.cordoned,
		        cordoned = true,
		        deleted_at = $3::timestamptz,
		        deleted_by_membership_id = $2::text,
		        purge_after = $3::timestamptz + make_interval(days => coalesce(
		            (SELECT t.namespace_retention_days FROM statefs_tenant t WHERE t.id = p.tenant_id), $4::int)),
		        purge_claimed_at = NULL
		  WHERE p.namespace = $1 AND p.deleted_at IS NULL
		    AND p.node_id IN (SELECT node_id FROM bumped)
		 RETURNING `+trashColumns, namespace, deletedBy, now, DefaultNamespaceRetentionDays))
	if err == nil {
		return rec, nil
	}

	if !errors.Is(err, sql.ErrNoRows) {
		return TrashRecord{}, fmt.Errorf("trash namespace: %w", err)
	}

	existing, found, err := s.TrashedNamespace(ctx, namespace)
	if err != nil {
		return TrashRecord{}, err
	}

	if found {
		return existing, ErrNamespaceAlreadyDeleted
	}

	return TrashRecord{}, ErrNamespaceNotPinned
}

// TrashedNamespace answers one namespace's trash record; found=false for
// a live or unpinned namespace.
func (s *Store) TrashedNamespace(ctx context.Context, namespace string) (TrashRecord, bool, error) {
	rec, err := scanTrash(s.db.QueryRowContext(ctx,
		`SELECT `+trashColumns+` FROM statefs_cluster_namespace_pin
		  WHERE namespace = $1 AND deleted_at IS NOT NULL`, namespace))
	if errors.Is(err, sql.ErrNoRows) {
		return TrashRecord{}, false, nil
	}

	if err != nil {
		return TrashRecord{}, false, fmt.Errorf("trashed namespace: %w", err)
	}

	return rec, true, nil
}

// RestoreNamespace takes a namespace out of the trash: the stamp is
// cleared and the cordon goes back to what it was before the delete, in
// one statement with the group's settings bump (so members pull the
// thaw). Owner, labels, scope and grants were never touched, so they come
// back as they were.
//
// Refused with ErrRestoreWindowClosed once purge_after has passed or a
// purge has claimed the namespace, and with ErrNamespaceNotDeleted for a
// live one; an unpinned name answers ErrNamespaceNotPinned.
func (s *Store) RestoreNamespace(ctx context.Context, namespace string) (TrashRecord, error) {
	now := s.now().UTC()
	var cordoned bool
	err := s.db.QueryRowContext(ctx,
		`WITH bumped AS (
		   UPDATE statefs_cluster_node
		      SET settings_version = settings_version + 1
		    WHERE node_id = (SELECT node_id FROM statefs_cluster_namespace_pin
		                      WHERE namespace = $1 AND deleted_at IS NOT NULL
		                        AND purge_after > $2 AND purge_claimed_at IS NULL)
		   RETURNING node_id)
		 UPDATE statefs_cluster_namespace_pin p
		    SET cordoned = p.cordoned_before_delete,
		        cordoned_before_delete = false,
		        deleted_at = NULL,
		        deleted_by_membership_id = NULL,
		        purge_after = NULL
		  WHERE p.namespace = $1 AND p.deleted_at IS NOT NULL
		    AND p.purge_after > $2 AND p.purge_claimed_at IS NULL
		    AND p.node_id IN (SELECT node_id FROM bumped)
		 RETURNING p.cordoned`, namespace, now).Scan(&cordoned)
	if err == nil {
		return TrashRecord{Namespace: namespace, CordonedBeforeDelete: cordoned}, nil
	}

	if !errors.Is(err, sql.ErrNoRows) {
		return TrashRecord{}, fmt.Errorf("restore namespace: %w", err)
	}

	return TrashRecord{}, s.whyNotRestored(ctx, namespace, now)
}

// whyNotRestored names the reason RestoreNamespace's update matched no row.
func (s *Store) whyNotRestored(ctx context.Context, namespace string, now time.Time) error {
	rec, found, err := s.TrashedNamespace(ctx, namespace)
	if err != nil {
		return err
	}

	if found && (rec.PurgeStarted || !rec.PurgeAfter.After(now)) {
		return ErrRestoreWindowClosed
	}

	if found {
		return fmt.Errorf("restore namespace %q: raced another restore or purge", namespace)
	}

	var pinned bool
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_cluster_namespace_pin WHERE namespace = $1)`, namespace).Scan(&pinned); err != nil {
		return fmt.Errorf("restore namespace: %w", err)
	}

	if pinned {
		return ErrNamespaceNotDeleted
	}

	return ErrNamespaceNotPinned
}

// ListTrash answers a tenant's trashed namespaces, soonest purge first.
// viewer narrows the list to the namespaces that seat owns, or whose
// owner it sponsors with `own` access ("" = the whole tenant: an admin
// seat or the operator). A `read` sponsor does not see them: in the trash
// only the owner and an `own` sponsor read the record. The access is read
// as SponsorOf reads it (no invitation = `own`).
// Never crosses the tenant: tenantID is required.
func (s *Store) ListTrash(ctx context.Context, tenantID, viewer string) ([]TrashRecord, error) {
	if tenantID == "" {
		return []TrashRecord{}, nil
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT p.namespace, p.node_id, p.display_name, coalesce(p.tenant_id::text, ''), p.owner_membership_id::text,
		        p.created_by_membership_id, p.deleted_at, p.deleted_by_membership_id, p.purge_after,
		        p.cordoned_before_delete, p.purge_claimed_at IS NOT NULL
		   FROM statefs_cluster_namespace_pin p
		   LEFT JOIN statefs_membership owner_m ON owner_m.id = p.owner_membership_id
		   LEFT JOIN statefs_identity owner_i ON owner_i.id = owner_m.identity_id
		   LEFT JOIN statefs_invitation owner_v ON owner_v.id = owner_i.invited_by
		  WHERE p.tenant_id::text = $1 AND p.deleted_at IS NOT NULL
		    AND ($2 = '' OR p.owner_membership_id::text = $2
		         OR (owner_m.sponsor_id::text = $2 AND coalesce(owner_v.sponsor_access, 'own') = 'own'))
		  ORDER BY p.purge_after, p.namespace
		  LIMIT $3`, tenantID, viewer, PageCap)
	if err != nil {
		return nil, fmt.Errorf("list trash: %w", err)
	}

	return collectTrash(rows)
}

// TrashCreatedBy answers the trashed namespaces one application created
// in one tenant — the application's own ?deleted=true listing.
func (s *Store) TrashCreatedBy(ctx context.Context, tenantID, membershipID string) ([]TrashRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+trashColumns+` FROM statefs_cluster_namespace_pin
		  WHERE tenant_id::text = $1 AND created_by_membership_id = $2 AND deleted_at IS NOT NULL
		  ORDER BY purge_after, namespace
		  LIMIT $3`, tenantID, membershipID, PageCap)
	if err != nil {
		return nil, fmt.Errorf("trash created by: %w", err)
	}

	return collectTrash(rows)
}

func collectTrash(rows *sql.Rows) ([]TrashRecord, error) {
	defer rows.Close()
	out := []TrashRecord{}
	for rows.Next() {
		rec, err := scanTrash(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, rec)
	}

	return out, rows.Err()
}

// DuePurges answers up to limit trashed namespaces the sweep must purge:
// past purge_after, or with a purge already started (a purge now whose
// fan-out failed part way must still finish), and not held by a live
// lease.
func (s *Store) DuePurges(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 100
	}

	now := s.now().UTC()
	rows, err := s.db.QueryContext(ctx,
		`SELECT namespace FROM statefs_cluster_namespace_pin
		  WHERE deleted_at IS NOT NULL
		    AND (purge_after <= $1 OR purge_claimed_at IS NOT NULL)
		    AND (purge_claimed_at IS NULL OR purge_claimed_at <= $2)
		  ORDER BY purge_after, namespace
		  LIMIT $3`, now, now.Add(-PurgeLease), limit)
	if err != nil {
		return nil, fmt.Errorf("due purges: %w", err)
	}

	return scanStrings(rows)
}

// ClaimPurge takes the purge lease on a trashed namespace and answers
// whether this caller got it. due=true (the sweep) also requires
// purge_after to have passed or a purge to have started already; due=false
// (an admin's purge now) claims any trashed namespace. A claim is the
// point of no return: RestoreNamespace refuses from here on.
func (s *Store) ClaimPurge(ctx context.Context, namespace string, due bool) (bool, error) {
	now := s.now().UTC()
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_pin
		    SET purge_claimed_at = $2::timestamptz
		  WHERE namespace = $1 AND deleted_at IS NOT NULL
		    AND (purge_claimed_at IS NULL OR purge_claimed_at <= $3)
		    AND (NOT $4::boolean OR purge_after <= $2 OR purge_claimed_at IS NOT NULL)`,
		namespace, now, now.Add(-PurgeLease), due)
	if err != nil {
		return false, fmt.Errorf("claim purge: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim purge: rows affected: %w", err)
	}

	return n == 1, nil
}

// NamespaceRetentionDays answers a tenant's trash window in days (the
// default for an unknown tenant or "").
func (s *Store) NamespaceRetentionDays(ctx context.Context, tenantID string) (int, error) {
	if tenantID == "" {
		return DefaultNamespaceRetentionDays, nil
	}

	var days int
	err := s.db.QueryRowContext(ctx,
		`SELECT namespace_retention_days FROM statefs_tenant WHERE id::text = $1`, tenantID).Scan(&days)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultNamespaceRetentionDays, nil
	}

	if err != nil {
		return 0, fmt.Errorf("namespace retention days: %w", err)
	}

	return days, nil
}

// SetNamespaceRetentionDays sets a tenant's trash window. found=false for
// an unknown slug. Namespaces already in the trash keep their purge_after.
func (s *Store) SetNamespaceRetentionDays(ctx context.Context, slug string, days int) (bool, error) {
	if days < MinNamespaceRetentionDays || days > MaxNamespaceRetentionDays {
		return false, ErrRetentionOutOfRange
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_tenant SET namespace_retention_days = $2 WHERE slug = $1`, slug, days)
	if err != nil {
		return false, fmt.Errorf("set namespace retention days: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("set namespace retention days: rows affected: %w", err)
	}

	return n == 1, nil
}
