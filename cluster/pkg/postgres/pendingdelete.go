// pendingdelete.go — RFC-0029 (SR-48), the directory side of "a delete
// that finishes". When a namespace is deleted while a member is down, the
// directory records one pending row per such member, in the SAME
// transaction that unpins the name and bumps the group's settings_version
// (I-2). The rows reach members through the settings pull, members confirm
// them on the heartbeat, and the rows then guard three things: promotion
// (I-4), re-pinning the name (I-6), and registration of a released
// instance id (§7). A member that left the roster (purged or
// deregistered) is a DEPARTED member and still gets rows (I-1, I-2).
//
// Nothing in this file deletes data. A row only records that an owner
// already asked for a delete a member has not confirmed.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// now answers the store's clock: the wall clock, or the test override.
func (s *Store) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}

	return time.Now()
}

// uuidShape matches a canonical UUID. Heartbeat ids come from the wire;
// anything else cannot be a row id and must not reach a ::uuid cast, which
// would fail the whole statement.
var uuidShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// lockName takes the transaction-scoped lock on a namespace NAME that
// every pin-creating path (Pin, Repin's insert) and every teardown
// (UnpinWithPendingDeletes) holds while it decides. It closes I-6's
// check-then-act window: without it a Repin could read "pinned, so not a
// new name", a teardown could then unpin and write rows, and the Repin's
// insert would create the name on top of them. A pin row lock cannot do
// this job, because a name that has no pin has no row to lock. Two names
// whose hashes collide merely wait for each other.
func lockName(ctx context.Context, tx *sql.Tx, namespace string) error {
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('statefs-namespace-name'), hashtext($1))`, namespace); err != nil {
		return fmt.Errorf("lock namespace name: %w", err)
	}

	return nil
}

// lockInstance is lockName for an instance id: RegisterInstance and
// ReleasePendingDeletes hold it, so a release can never retire an id in
// the gap between a registration's "not retired" check and its roster
// write (the member would be back, holding the data, with its rows gone).
func lockInstance(ctx context.Context, tx *sql.Tx, instanceID string) error {
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtext('statefs-instance-id'), hashtext($1))`, instanceID); err != nil {
		return fmt.Errorf("lock instance id: %w", err)
	}

	return nil
}

// UnpinWithPendingDeletes is the one call for I-2 (RFC-0029 §6.4): in ONE
// transaction it writes a pending row for every member of the group that
// did NOT take the delete, bumps the group's settings_version, and removes
// the pin. Either all three happen or none does, so an unpin with a member
// left holding the data and no row for it is impossible.
//
//	namespace the name being torn down.
//	nodeID    the group the caller's fan-out walked (its pin lookup). A
//	          pin that has since moved to another group is ErrDeleteRaced.
//	contacted the members whose delete the fan-out saw succeed.
//
// The members owing the delete are decided HERE, from one snapshot, not
// from the fan-out's: every roster member of the group plus every
// DEPARTED one (statefs_departed_instance: purged or deregistered, so the
// fan-out never saw it), minus contacted, minus retired ids. A member
// that registered after the fan-out read the roster is therefore covered
// too, and RegisterInstance moves a member from departed to the roster in
// one transaction, so no snapshot sees it in neither.
//
// The group row is locked FOR NO KEY UPDATE before that set is read. That
// is I-4's half of the race: promoteOnce bumps the same row, so a
// promotion that committed first is visible to the reads below (and a
// live PRIMARY among the owing members is ErrDeleteRaced, never a row),
// and one still running fails its serializable commit on this
// transaction's settings_version bump, retries, and then sees the row.
// It is locked BEFORE the pin row: every other path that holds both
// (bumpGroupAndSetPin's cordon and durability writes, Repin) takes the
// group first and the pin second, so the opposite order here would be a
// deadlock with an operator cordoning the name it is deleting.
//
// The bump is what makes every member of the group pull; it is written in
// the same transaction as the rows, so the settings answer — which reads
// the version BEFORE the rows — can carry a row newer than its version but
// never a version without the rows that preceded it. A second delete of
// the same (group, instance, namespace) is a no-op (the unique key).
//
// Answers every member that still owes this namespace's delete, sorted.
// A namespace with no pin changes nothing: another teardown won, and the
// answer is the rows that one left.
func (s *Store) UnpinWithPendingDeletes(ctx context.Context, namespace, nodeID string, contacted []string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("unpin with pending deletes begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// pq.Array(nil) is SQL NULL, and `x = ANY(NULL)` is NULL, never false:
	// NOT of it would drop EVERY member from the owing set below.
	if contacted == nil {
		contacted = []string{}
	}

	if err := lockName(ctx, tx, namespace); err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx,
		`SELECT 1 FROM statefs_cluster_node WHERE node_id = $1 FOR NO KEY UPDATE`, nodeID); err != nil {
		return nil, fmt.Errorf("unpin with pending deletes lock group: %w", err)
	}

	var pinnedTo string
	err = tx.QueryRowContext(ctx,
		`SELECT node_id FROM statefs_cluster_namespace_pin WHERE namespace = $1 FOR UPDATE`, namespace).Scan(&pinnedTo)
	if errors.Is(err, sql.ErrNoRows) {
		return pendingInstancesOf(ctx, tx, namespace)
	}

	if err != nil {
		return nil, fmt.Errorf("unpin with pending deletes pin: %w", err)
	}

	if pinnedTo != nodeID {
		return nil, cluster.ErrDeleteRaced
	}

	// I-4: a member the fan-out did not reach that leads the group NOW was
	// promoted after the fan-out read the roster.
	var leader string
	err = tx.QueryRowContext(ctx,
		`SELECT instance_id FROM statefs_cluster_node_instance
		  WHERE node_id = $1 AND role = 'PRIMARY' AND status <> 'DEAD'
		    AND NOT (instance_id = ANY($2::text[]))
		  LIMIT 1`, nodeID, pq.Array(contacted)).Scan(&leader)
	if err == nil {
		return nil, cluster.ErrDeleteRaced
	}

	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("unpin with pending deletes leader check: %w", err)
	}

	rows, err := tx.QueryContext(ctx,
		`INSERT INTO statefs_pending_delete (id, node_id, instance_id, namespace)
		 SELECT gen_random_uuid(), $1, owing.instance_id, $2
		   FROM (SELECT instance_id FROM statefs_cluster_node_instance WHERE node_id = $1
		         UNION
		         SELECT instance_id FROM statefs_departed_instance WHERE node_id = $1) AS owing
		  WHERE NOT (owing.instance_id = ANY($3::text[]))
		    AND NOT EXISTS (SELECT 1 FROM statefs_retired_instance r WHERE r.instance_id = owing.instance_id)
		 ON CONFLICT (node_id, instance_id, namespace) DO NOTHING
		 RETURNING instance_id`, nodeID, namespace, pq.Array(contacted))
	if err != nil {
		return nil, fmt.Errorf("unpin with pending deletes insert: %w", err)
	}

	written, err := scanStrings(rows)
	if err != nil {
		return nil, fmt.Errorf("unpin with pending deletes insert: %w", err)
	}

	if len(written) > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE statefs_cluster_node SET settings_version = settings_version + 1 WHERE node_id = $1`,
			nodeID); err != nil {
			return nil, fmt.Errorf("unpin with pending deletes bump: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_cluster_namespace_pin WHERE namespace = $1`, namespace); err != nil {
		return nil, fmt.Errorf("unpin with pending deletes unpin: %w", err)
	}

	// Team grants have no foreign key to the pin. They go in this
	// transaction, so a rolled-back unpin keeps them.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_team_grant WHERE namespace = $1`, namespace); err != nil {
		return nil, fmt.Errorf("unpin with pending deletes team grants: %w", err)
	}

	owing, err := pendingInstancesOf(ctx, tx, namespace)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("unpin with pending deletes commit: %w", err)
	}

	s.invalidateStats()
	return owing, nil
}

// pendingInstancesOf answers the members that still owe a namespace's
// delete, sorted, from any group.
func pendingInstancesOf(ctx context.Context, q queryer, namespace string) ([]string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT instance_id FROM statefs_pending_delete WHERE namespace = $1 ORDER BY instance_id`, namespace)
	if err != nil {
		return nil, fmt.Errorf("pending instances of namespace: %w", err)
	}

	return scanStrings(rows)
}

// ListPendingDeletes answers a group's pending rows, one per (namespace,
// member still owing it). The settings handler calls it AFTER
// NamespaceSettingsByNode has read the version (RFC-0029 §6.4).
func (s *Store) ListPendingDeletes(ctx context.Context, nodeID string) ([]cluster.PendingDeleteRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id::text, instance_id, namespace FROM statefs_pending_delete
		  WHERE node_id = $1 ORDER BY namespace, instance_id`, nodeID)
	if err != nil {
		return nil, fmt.Errorf("list pending deletes: %w", err)
	}

	defer rows.Close()
	var out []cluster.PendingDeleteRow
	for rows.Next() {
		var r cluster.PendingDeleteRow
		if err := rows.Scan(&r.ID, &r.Instance, &r.Namespace); err != nil {
			return nil, err
		}

		out = append(out, r)
	}

	return out, rows.Err()
}

// ClearPendingDeletes removes the rows an instance has confirmed (I-3 is
// the member's side: it confirms only after its delete returned nil). Only
// THAT instance's own rows go: an id that belongs to another member, or to
// nobody, matches nothing. At most cluster.MaxDeletesAppliedPerBeat ids
// are honoured per call; the member re-sends the rest on its next beat.
//
// When a namespace's LAST row clears, its name is quarantined until
// now + cluster.PendingDeleteQuarantine (I-6), in the same transaction.
// Answers how many rows were removed.
func (s *Store) ClearPendingDeletes(ctx context.Context, instanceID string, ids []string) (int, error) {
	if len(ids) > cluster.MaxDeletesAppliedPerBeat {
		ids = ids[:cluster.MaxDeletesAppliedPerBeat]
	}

	valid := make([]string, 0, len(ids))
	for _, id := range ids {
		if uuidShape.MatchString(id) {
			valid = append(valid, id)
		}
	}

	if len(valid) == 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("clear pending deletes begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`DELETE FROM statefs_pending_delete
		  WHERE instance_id = $1 AND id = ANY($2::uuid[])
		  RETURNING namespace`, instanceID, pq.Array(valid))
	if err != nil {
		return 0, fmt.Errorf("clear pending deletes: %w", err)
	}

	cleared, err := scanStrings(rows)
	if err != nil {
		return 0, fmt.Errorf("clear pending deletes: %w", err)
	}

	if err := s.quarantineIfLast(ctx, tx, cleared); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("clear pending deletes commit: %w", err)
	}

	return len(cleared), nil
}

// execer is the write half the quarantine needs, satisfied by *sql.Tx.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// quarantineIfLast quarantines every namespace in cleared (one entry per
// removed row, so repeats are fine) that has no pending row left, from
// any member. Runs inside the clearing transaction, so there is no instant
// at which the name is neither pending nor quarantined.
//
// Two clears of one namespace's last two rows (two members confirming in
// the same instant, or a release racing a confirm) each see the other's
// row still there (its delete is uncommitted), and neither would
// quarantine: the name would be free the moment both commit, with signed
// entries for it still valid. So each namespace's decision runs under a
// transaction-scoped lock on the name, taken in sorted order: the second
// clear waits for the first to commit and then sees no row. The key is
// its own, not lockName's, so a clear never waits on a pin or teardown.
func (s *Store) quarantineIfLast(ctx context.Context, tx execer, cleared []string) error {
	if len(cleared) == 0 {
		return nil
	}

	names := slices.Clone(cleared)
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if _, err := tx.ExecContext(ctx,
			`SELECT pg_advisory_xact_lock(hashtext('statefs-namespace-clear'), hashtext($1))`, name); err != nil {
			return fmt.Errorf("lock namespace clear: %w", err)
		}
	}

	_, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_namespace_quarantine (namespace, until)
		 SELECT DISTINCT n, $2::timestamptz FROM unnest($1::text[]) AS n
		  WHERE NOT EXISTS (SELECT 1 FROM statefs_pending_delete p WHERE p.namespace = n)
		 ON CONFLICT (namespace) DO UPDATE SET until = EXCLUDED.until`,
		pq.Array(cleared), s.now().Add(cluster.PendingDeleteQuarantine).UTC())
	if err != nil {
		return fmt.Errorf("quarantine namespaces: %w", err)
	}

	return nil
}

// PendingDeleteNamespaces answers the namespaces an instance still owes a
// delete for (empty = none): the promotion guard's advisory pre-check.
// The authoritative check is inside the promotion transaction.
func (s *Store) PendingDeleteNamespaces(ctx context.Context, instanceID string) ([]string, error) {
	return pendingNamespacesOf(ctx, s.db, instanceID)
}

// pendingNamespacesOf is PendingDeleteNamespaces over any reader, so
// promoteOnce can run it inside its serializable transaction.
func pendingNamespacesOf(ctx context.Context, q queryer, instanceID string) ([]string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT namespace FROM statefs_pending_delete WHERE instance_id = $1 ORDER BY namespace`, instanceID)
	if err != nil {
		return nil, err
	}

	return scanStrings(rows)
}

// NamespaceDeleting answers whether a name is being deleted (I-6): true
// when any pending row names it, or its quarantine is still in the
// future. instances names the members still owing it (empty during the
// quarantine alone).
func (s *Store) NamespaceDeleting(ctx context.Context, namespace string) (instances []string, deleting bool, err error) {
	return s.namespaceDeleting(ctx, s.db, namespace)
}

// readerQueryer reads rows and single rows, satisfied by *sql.DB and
// *sql.Tx.
type readerQueryer interface {
	queryer
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) namespaceDeleting(ctx context.Context, q readerQueryer, namespace string) ([]string, bool, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT instance_id FROM statefs_pending_delete WHERE namespace = $1 ORDER BY instance_id`, namespace)
	if err != nil {
		return nil, false, fmt.Errorf("namespace deleting: %w", err)
	}

	instances, err := scanStrings(rows)
	if err != nil {
		return nil, false, fmt.Errorf("namespace deleting: %w", err)
	}

	if len(instances) > 0 {
		return instances, true, nil
	}

	var quarantined bool
	err = q.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_namespace_quarantine WHERE namespace = $1 AND until > $2)`,
		namespace, s.now().UTC()).Scan(&quarantined)
	if err != nil {
		return nil, false, fmt.Errorf("namespace quarantine: %w", err)
	}

	return nil, quarantined, nil
}

// refuseIfDeleting answers *cluster.NamespaceDeletingError when the name
// is being deleted, nil otherwise. Pin and Repin's insert path call it.
func (s *Store) refuseIfDeleting(ctx context.Context, q readerQueryer, namespace string) error {
	instances, deleting, err := s.namespaceDeleting(ctx, q, namespace)
	if err != nil {
		return err
	}

	if !deleting {
		return nil
	}

	return &cluster.NamespaceDeletingError{Namespace: namespace, Instances: instances}
}

// ReleasePendingDeletes is the operator's release (RFC-0029 §7): for a
// member that is gone for good, in ONE transaction it removes every row
// (group, instance) holds, ends its departed record, quarantines each
// namespace whose last row went, and retires the instance id so a later
// registration under it is refused. It removes rows only, never data.
// Answers how many rows were removed.
//
// It applies only to a member that is DEAD on the roster, departed, or
// unknown to the roster. A member on the roster and not DEAD answers
// *cluster.InstanceLiveError and changes nothing: it clears its own rows
// on its next pull, and retiring a running id would lock it out. The
// check and the retirement hold lockInstance, so a registration cannot
// slip between them.
//
// The instance must belong to the group in the path: its roster row's
// node_id, its departed record's node_id, or a pending row under that
// group. Known only under ANOTHER group answers
// *cluster.InstanceGroupError and changes nothing, so a wrong-group
// release can neither retire the id nor end its departed record while the
// right group's rows stay. A member that re-registered under another
// group keeps its old group's rows (fail-safe: it still owes those
// deletes), so releasing it from the OLD group is allowed and undoes them.
//
// A release of an instance known nowhere (no roster row, no departed
// record, no rows) still retires the id: the operator's statement is
// "this member is not coming back", and retiring an id nobody holds
// cannot lock out a member.
func (s *Store) ReleasePendingDeletes(ctx context.Context, nodeID, instanceID, reason string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("release pending deletes begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if err := lockInstance(ctx, tx, instanceID); err != nil {
		return 0, err
	}

	if err := refuseIfOtherGroup(ctx, tx, nodeID, instanceID); err != nil {
		return 0, err
	}

	var live bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_cluster_node_instance WHERE instance_id = $1 AND status <> 'DEAD')`,
		instanceID).Scan(&live); err != nil {
		return 0, fmt.Errorf("release pending deletes liveness: %w", err)
	}

	if live {
		return 0, &cluster.InstanceLiveError{Instance: instanceID}
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_departed_instance WHERE instance_id = $1`, instanceID); err != nil {
		return 0, fmt.Errorf("release departed record: %w", err)
	}

	rows, err := tx.QueryContext(ctx,
		`DELETE FROM statefs_pending_delete WHERE node_id = $1 AND instance_id = $2 RETURNING namespace`,
		nodeID, instanceID)
	if err != nil {
		return 0, fmt.Errorf("release pending deletes: %w", err)
	}

	released, err := scanStrings(rows)
	if err != nil {
		return 0, fmt.Errorf("release pending deletes: %w", err)
	}

	if err := s.quarantineIfLast(ctx, tx, released); err != nil {
		return 0, err
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_retired_instance (instance_id, node_id, retired_at, reason)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (instance_id) DO NOTHING`,
		instanceID, nodeID, s.now().UTC(), reason); err != nil {
		return 0, fmt.Errorf("retire instance: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("release pending deletes commit: %w", err)
	}

	return len(released), nil
}

// refuseIfOtherGroup answers *cluster.InstanceGroupError when the
// instance is known (roster, departed record, pending rows) and none of
// that knowledge is under nodeID. Unknown everywhere is not a refusal.
func refuseIfOtherGroup(ctx context.Context, tx *sql.Tx, nodeID, instanceID string) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT node_id FROM statefs_cluster_node_instance WHERE instance_id = $1
		 UNION SELECT node_id FROM statefs_departed_instance WHERE instance_id = $1
		 UNION SELECT node_id FROM statefs_pending_delete WHERE instance_id = $1
		 ORDER BY node_id`, instanceID)
	if err != nil {
		return fmt.Errorf("release pending deletes group check: %w", err)
	}

	groups, err := scanStrings(rows)
	if err != nil {
		return fmt.Errorf("release pending deletes group check: %w", err)
	}

	if len(groups) == 0 || slices.Contains(groups, nodeID) {
		return nil
	}

	return &cluster.InstanceGroupError{Instance: instanceID, Group: groups[0]}
}

// refuseIfRetired answers cluster.ErrInstanceRetired for a released id.
// RegisterInstance runs it inside its transaction, under lockInstance.
func refuseIfRetired(ctx context.Context, tx *sql.Tx, instanceID string) error {
	var retired bool
	err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_retired_instance WHERE instance_id = $1)`, instanceID).Scan(&retired)
	if err != nil {
		return fmt.Errorf("retired instance check: %w", err)
	}

	if retired {
		return cluster.ErrInstanceRetired
	}

	return nil
}

// scanStrings drains a one-column text result and closes it.
func scanStrings(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}

		out = append(out, v)
	}

	return out, rows.Err()
}
