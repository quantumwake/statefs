// transfer.go — RFC-0036 step 3, the store side of a namespace transfer.
//
// One row in statefs_cluster_namespace_transfer is one move. The worker
// (cluster/pkg/api/transferworker.go) holds a lease on the row while it
// works: lease_owner and lease_until use the DATABASE clock only, so two
// directory replicas never judge a lease by their own clocks. Every write by
// the worker names its owner and fails with ErrTransferLeaseLost when the
// lease went to another worker.
//
// SwitchTransfer is the one transaction that changes the owner group. It is
// the authority on "nothing changed meanwhile": the worker's checks before
// it are only there to fail early.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

const transferColumns = `id, namespace, kind, source_group, target_group, state, head, cordon_before,
	error, created_by, source_leader, target_leader, rows_copied, attempts, import_started,
	cancel_requested, tickets_end_at, compare_since, next_attempt_at, created_at, updated_at, finished_at,
	release_owed, release_attempts`

func scanTransfer(sc scanner) (cluster.Transfer, error) {
	var t cluster.Transfer
	var head sql.NullInt64
	var compare, finished sql.NullTime
	var state string
	err := sc.Scan(&t.ID, &t.Namespace, &t.Kind, &t.SourceGroup, &t.TargetGroup, &state, &head, &t.CordonBefore,
		&t.Error, &t.CreatedBy, &t.SourceLeader, &t.TargetLeader, &t.RowsCopied, &t.Attempts, &t.ImportStarted,
		&t.CancelRequested, &t.TicketsEndAt, &compare, &t.NextAttemptAt, &t.CreatedAt, &t.UpdatedAt, &finished, pq.Array(&t.ReleaseOwed), &t.ReleaseAttempts)
	if err != nil {
		return cluster.Transfer{}, err
	}

	t.State = cluster.TransferState(state)
	if head.Valid {
		t.Head = &head.Int64
	}

	if compare.Valid {
		t.CompareSince = &compare.Time
	}

	if finished.Valid {
		t.FinishedAt = &finished.Time
	}

	return t, nil
}

// CreateTransfer records a move in state `checking`. In ONE transaction,
// under the namespace-name lock and the pin row lock, it reads the owner
// group and the cordon (so cordon_before and source_group are what the pin
// said at that moment) and inserts the row. A namespace with a transfer that
// is not final gets *cluster.TransferRunningError.
func (s *Store) CreateTransfer(ctx context.Context, in cluster.TransferNew) (cluster.Transfer, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return cluster.Transfer{}, fmt.Errorf("create transfer begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()
	if err := lockName(ctx, tx, in.Namespace); err != nil {
		return cluster.Transfer{}, err
	}

	var source string
	var cordoned, deleted bool
	err = tx.QueryRowContext(ctx,
		`SELECT node_id, cordoned, deleted_at IS NOT NULL FROM statefs_cluster_namespace_pin
		  WHERE namespace = $1 FOR UPDATE`, in.Namespace).Scan(&source, &cordoned, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return cluster.Transfer{}, ErrNamespaceNotPinned
	}

	if err != nil {
		return cluster.Transfer{}, fmt.Errorf("create transfer pin: %w", err)
	}

	if deleted {
		return cluster.Transfer{}, ErrNamespaceAlreadyDeleted
	}

	if source == in.TargetGroup {
		return cluster.Transfer{}, ErrTransferSameGroup
	}

	id, err := newRandomUUID()
	if err != nil {
		return cluster.Transfer{}, err
	}

	row := tx.QueryRowContext(ctx,
		`INSERT INTO statefs_cluster_namespace_transfer
		   (id, namespace, kind, source_group, target_group, state, cordon_before, created_by, tickets_end_at)
		 VALUES ($1, $2, 'move', $3, $4, 'checking', $5, $6, clock_timestamp() + make_interval(secs => $7))
		 RETURNING `+transferColumns, id, in.Namespace, source, in.TargetGroup, cordoned, in.CreatedBy, in.TicketsWait.Seconds())
	t, err := scanTransfer(row)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		_ = tx.Rollback()
		active, found, aerr := s.ActiveTransferOf(ctx, in.Namespace)
		if aerr != nil || !found {
			return cluster.Transfer{}, cluster.ErrTransferRunning
		}

		return cluster.Transfer{}, &cluster.TransferRunningError{Transfer: active}
	}

	if err != nil {
		return cluster.Transfer{}, fmt.Errorf("create transfer: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return cluster.Transfer{}, fmt.Errorf("create transfer commit: %w", err)
	}

	return t, nil
}

// TransferByID answers one transfer; found=false for an unknown id.
func (s *Store) TransferByID(ctx context.Context, id string) (cluster.Transfer, bool, error) {
	if !uuidShape.MatchString(id) {
		return cluster.Transfer{}, false, nil
	}

	t, err := scanTransfer(s.db.QueryRowContext(ctx,
		`SELECT `+transferColumns+` FROM statefs_cluster_namespace_transfer WHERE id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return cluster.Transfer{}, false, nil
	}

	if err != nil {
		return cluster.Transfer{}, false, fmt.Errorf("transfer by id: %w", err)
	}

	return t, true, nil
}

// ActiveTransferOf answers the transfer of a namespace that is not final.
func (s *Store) ActiveTransferOf(ctx context.Context, namespace string) (cluster.Transfer, bool, error) {
	t, err := scanTransfer(s.db.QueryRowContext(ctx,
		`SELECT `+transferColumns+` FROM statefs_cluster_namespace_transfer
		  WHERE namespace = $1 AND state IN ('checking','copying','comparing','switching')`, namespace))
	if errors.Is(err, sql.ErrNoRows) {
		return cluster.Transfer{}, false, nil
	}

	if err != nil {
		return cluster.Transfer{}, false, fmt.Errorf("active transfer: %w", err)
	}

	return t, true, nil
}

// TransfersOf lists the history of a namespace, newest first.
func (s *Store) TransfersOf(ctx context.Context, namespace string, limit int) ([]cluster.Transfer, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+transferColumns+` FROM statefs_cluster_namespace_transfer
		  WHERE namespace = $1 ORDER BY created_at DESC LIMIT $2`, namespace, limit)
	if err != nil {
		return nil, fmt.Errorf("transfers of: %w", err)
	}

	defer rows.Close()
	var out []cluster.Transfer
	for rows.Next() {
		t, err := scanTransfer(rows)
		if err != nil {
			return nil, fmt.Errorf("transfers of: %w", err)
		}

		out = append(out, t)
	}

	return out, rows.Err()
}

// ClaimTransfer gives the lease of the OLDEST transfer that is not final to
// owner, for lease. One transfer at a time (RFC-0036 §6): if the oldest is
// held by another worker, or is waiting for its next attempt, nothing is
// claimed, and a younger transfer does not jump ahead of it.
func (s *Store) ClaimTransfer(ctx context.Context, owner string, lease time.Duration) (cluster.Transfer, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return cluster.Transfer{}, false, fmt.Errorf("claim transfer begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()
	var id string
	var due bool
	err = tx.QueryRowContext(ctx,
		`SELECT id, next_attempt_at <= now()
		        AND (lease_until IS NULL OR lease_until <= now() OR lease_owner = $1)
		   FROM statefs_cluster_namespace_transfer
		  WHERE state IN ('checking','copying','comparing','switching')
		  ORDER BY created_at, id LIMIT 1 FOR UPDATE`, owner).Scan(&id, &due)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !due) {
		return cluster.Transfer{}, false, nil
	}

	if err != nil {
		return cluster.Transfer{}, false, fmt.Errorf("claim transfer: %w", err)
	}

	t, err := scanTransfer(tx.QueryRowContext(ctx,
		`UPDATE statefs_cluster_namespace_transfer
		    SET lease_owner = $2, lease_until = now() + make_interval(secs => $3), updated_at = now()
		  WHERE id = $1 RETURNING `+transferColumns, id, owner, lease.Seconds()))
	if err != nil {
		return cluster.Transfer{}, false, fmt.Errorf("claim transfer lease: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return cluster.Transfer{}, false, fmt.Errorf("claim transfer commit: %w", err)
	}

	return t, true, nil
}

// RenewTransferLease extends the lease. ErrTransferLeaseLost if it is gone.
func (s *Store) RenewTransferLease(ctx context.Context, id, owner string, lease time.Duration) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_transfer
		    SET lease_until = now() + make_interval(secs => $3)
		  WHERE id = $1 AND lease_owner = $2 AND lease_until > now()`, id, owner, lease.Seconds())
	return leaseResult(res, err, "renew transfer lease")
}

// ReleaseTransferLease gives the lease up so the next tick may take it.
func (s *Store) ReleaseTransferLease(ctx context.Context, id, owner string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_transfer SET lease_owner = '', lease_until = NULL
		  WHERE id = $1 AND lease_owner = $2`, id, owner)
	if err != nil {
		return fmt.Errorf("release transfer lease: %w", err)
	}

	return nil
}

func leaseResult(res sql.Result, err error, what string) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	if n == 0 {
		return cluster.ErrTransferLeaseLost
	}

	return nil
}

// UpdateTransfer applies the patch if owner still holds the lease, and
// answers the row after the change.
func (s *Store) UpdateTransfer(ctx context.Context, id, owner string, p cluster.TransferPatch) (cluster.Transfer, error) {
	sets := []string{"updated_at = now()"}
	args := []any{id, owner}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}

	if p.State != nil {
		add("state", string(*p.State))
		if p.State.Final() {
			sets = append(sets, "finished_at = now()", "lease_owner = ''", "lease_until = NULL")
		}
	}

	if p.Head != nil {
		add("head", *p.Head)
	}

	if p.Error != nil {
		add("error", *p.Error)
	}

	if p.SourceLeader != nil {
		add("source_leader", *p.SourceLeader)
	}

	if p.TargetLeader != nil {
		add("target_leader", *p.TargetLeader)
	}

	if p.RowsCopied != nil {
		add("rows_copied", *p.RowsCopied)
	}

	if p.Attempts != nil {
		add("attempts", *p.Attempts)
	}

	if p.ImportStarted != nil {
		add("import_started", *p.ImportStarted)
	}

	if p.CompareSince != nil {
		add("compare_since", *p.CompareSince)
	}

	if p.ClearCompare {
		sets = append(sets, "compare_since = NULL")
	}

	if p.ReleaseOwed != nil {
		owed := append([]string{}, *p.ReleaseOwed...) // never NULL
		add("release_owed", pq.Array(owed))
	}

	if p.NextAttemptIn != nil {
		args = append(args, p.NextAttemptIn.Seconds())
		sets = append(sets, fmt.Sprintf("next_attempt_at = now() + make_interval(secs => $%d)", len(args)))
	}

	t, err := scanTransfer(s.db.QueryRowContext(ctx,
		`UPDATE statefs_cluster_namespace_transfer SET `+strings.Join(sets, ", ")+`
		  WHERE id = $1 AND lease_owner = $2 AND lease_until > now()
		  RETURNING `+transferColumns, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return cluster.Transfer{}, cluster.ErrTransferLeaseLost
	}

	if err != nil {
		return cluster.Transfer{}, fmt.Errorf("update transfer: %w", err)
	}

	return t, nil
}

// RequestTransferCancel marks a transfer for cancel. The worker finishes the
// job (release, cordon back). Refused with ErrTransferTooLate once the state
// is `switching`; a final transfer is answered as it is.
func (s *Store) RequestTransferCancel(ctx context.Context, id string) (cluster.Transfer, error) {
	if !uuidShape.MatchString(id) {
		return cluster.Transfer{}, cluster.ErrTransferNotFound
	}

	t, err := scanTransfer(s.db.QueryRowContext(ctx,
		`UPDATE statefs_cluster_namespace_transfer SET cancel_requested = true, updated_at = now()
		  WHERE id = $1 AND state IN ('checking','copying','comparing')
		  RETURNING `+transferColumns, id))
	if err == nil {
		return t, nil
	}

	if !errors.Is(err, sql.ErrNoRows) {
		return cluster.Transfer{}, fmt.Errorf("cancel transfer: %w", err)
	}

	cur, found, err := s.TransferByID(ctx, id)
	if err != nil {
		return cluster.Transfer{}, err
	}

	if !found {
		return cluster.Transfer{}, cluster.ErrTransferNotFound
	}

	if cur.State == cluster.TransferSwitching {
		return cur, cluster.ErrTransferTooLate
	}

	return cur, nil
}

// SwitchTransfer is the switch: ONE transaction that gives the namespace to
// the target group, only if it is still in the source group, still cordoned,
// and not in the trash; it also writes the record of the old copy (§4.2),
// puts the cordon back to cordon_before, bumps both groups' settings
// version (members pull the change) and ends the transfer as done. If any
// condition fails it writes nothing and answers ErrTransferSwitchRefused
// with the reason.
//
// Lock order is the same as Repin and the delete: the name, then the groups'
// rows, then the pin.
func (s *Store) SwitchTransfer(ctx context.Context, id, owner string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("switch transfer begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()
	var ns, source, target, state string
	var cordonBefore, cancel bool
	err = tx.QueryRowContext(ctx,
		`SELECT namespace, source_group, target_group, state, cordon_before, cancel_requested
		   FROM statefs_cluster_namespace_transfer
		  WHERE id = $1 AND lease_owner = $2 AND lease_until > now() FOR UPDATE`, id, owner).
		Scan(&ns, &source, &target, &state, &cordonBefore, &cancel)
	if errors.Is(err, sql.ErrNoRows) {
		return cluster.ErrTransferLeaseLost
	}

	if err != nil {
		return fmt.Errorf("switch transfer read: %w", err)
	}

	if state != string(cluster.TransferSwitching) || cancel {
		return fmt.Errorf("%w: the transfer is %s", cluster.ErrTransferSwitchRefused, state)
	}

	if err := lockName(ctx, tx, ns); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE statefs_cluster_node SET settings_version = settings_version + 1 WHERE node_id IN ($1, $2)`,
		source, target); err != nil {
		return fmt.Errorf("switch transfer bump: %w", err)
	}

	var owner0 string
	var cordoned, deleted bool
	err = tx.QueryRowContext(ctx,
		`SELECT node_id, cordoned, deleted_at IS NOT NULL FROM statefs_cluster_namespace_pin
		  WHERE namespace = $1 FOR UPDATE`, ns).Scan(&owner0, &cordoned, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: the namespace is not pinned", cluster.ErrTransferSwitchRefused)
	}

	if err != nil {
		return fmt.Errorf("switch transfer pin: %w", err)
	}

	switch {
	case owner0 != source:
		return fmt.Errorf("%w: the namespace is in group %s now", cluster.ErrTransferSwitchRefused, owner0)
	case !cordoned:
		return fmt.Errorf("%w: the cordon was lifted", cluster.ErrTransferSwitchRefused)
	case deleted:
		return fmt.Errorf("%w: the namespace is in the trash", cluster.ErrTransferSwitchRefused)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_pin
		    SET node_id = $2, pinned_at = now(), head = NULL, cordoned = $3
		  WHERE namespace = $1`, ns, target, cordonBefore); err != nil {
		return fmt.Errorf("switch transfer pin write: %w", err)
	}

	if err := insertLeftover(ctx, tx, ns, source, id, cluster.LeftoverMoved); err != nil {
		return err
	}

	// A partial copy that an earlier failed move left in the target is now the
	// namespace's live copy (the import resumed on it): it is no leftover.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_cluster_namespace_leftover WHERE namespace = $1 AND group_id = $2 AND reason = $3`,
		ns, target, cluster.LeftoverFailedCopy); err != nil {
		return fmt.Errorf("switch transfer clear failed copy: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_transfer
		    SET state = 'done', error = '', finished_at = now(), updated_at = now(), lease_owner = '', lease_until = NULL
		  WHERE id = $1`, id); err != nil {
		return fmt.Errorf("switch transfer done: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("switch transfer commit: %w", err)
	}

	// Metadata only, as after a Repin: the old group's per-member state of
	// this namespace means nothing on the new group.
	if err := s.DeleteNamespaceMemberStateOf(ctx, ns); err != nil {
		return fmt.Errorf("switch transfer: %w", err)
	}

	s.invalidateStats()
	return nil
}

func insertLeftover(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, namespace, group, transferID, reason string) error {
	_, err := q.ExecContext(ctx,
		`INSERT INTO statefs_cluster_namespace_leftover (namespace, group_id, transfer_id, reason, incarnation)
		 VALUES ($1, $2, $3, $4, (SELECT incarnation FROM statefs_cluster_namespace_pin WHERE namespace = $1))
		 ON CONFLICT (namespace, group_id) DO UPDATE SET transfer_id = EXCLUDED.transfer_id, reason = EXCLUDED.reason,
		   incarnation = EXCLUDED.incarnation, created_at = now()`,
		namespace, group, transferID, reason)
	if err != nil {
		return fmt.Errorf("insert leftover: %w", err)
	}

	return nil
}

// RecordLeftover notes a copy that stays in a group (a failed copy).
func (s *Store) RecordLeftover(ctx context.Context, namespace, group, transferID, reason string) error {
	return insertLeftover(ctx, s.db, namespace, group, transferID, reason)
}

// LeftoverIn answers the old copy that the group holds of the name:
// its reason (cluster.LeftoverMoved or cluster.LeftoverFailedCopy), and
// sameLife = the copy was recorded for the SAME life of the name as the
// namespace has now (pin incarnation; a delete and a new create make a new one).
// found=false if the group holds none.
func (s *Store) LeftoverIn(ctx context.Context, namespace, group string) (reason string, sameLife, found bool, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT l.reason, COALESCE(l.incarnation = (SELECT incarnation FROM statefs_cluster_namespace_pin WHERE namespace = $1), false)
		   FROM statefs_cluster_namespace_leftover l WHERE l.namespace = $1 AND l.group_id = $2`, namespace, group).Scan(&reason, &sameLife)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}

	if err != nil {
		return "", false, false, fmt.Errorf("leftover in: %w", err)
	}

	return reason, sameLife, true, nil
}

// Leftovers lists the recorded old copies of a namespace.
func (s *Store) Leftovers(ctx context.Context, namespace string) ([]cluster.Leftover, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT namespace, group_id, transfer_id::text, reason, created_at
		   FROM statefs_cluster_namespace_leftover WHERE namespace = $1 ORDER BY group_id`, namespace)
	if err != nil {
		return nil, fmt.Errorf("leftovers: %w", err)
	}

	defer rows.Close()
	var out []cluster.Leftover
	for rows.Next() {
		var l cluster.Leftover
		if err := rows.Scan(&l.Namespace, &l.Group, &l.TransferID, &l.Reason, &l.CreatedAt); err != nil {
			return nil, fmt.Errorf("leftovers: %w", err)
		}

		out = append(out, l)
	}

	return out, rows.Err()
}

// TargetMembersOn answers the members of a group with their position on one
// namespace, for the compare of a transfer (RFC-0036 §5.3).
//
// InstancesForNamespace is not used here: it joins the pin to the group
// (namespaceMemberStateOf), and during a transfer the pin is still the SOURCE
// group, so the per-namespace rows of the target members would be dropped and
// only the capped heartbeat blob (the 64 largest namespaces) could answer.
// Here the member-state row is read by instance id alone. The rule for the
// position is the same one positionOn applies: the blob if it names the
// namespace, else the row, else the blob's bare marks.
func (s *Store) TargetMembersOn(ctx context.Context, group, namespace string) ([]cluster.Instance, error) {
	members, err := instancesOnNamespace(ctx, s.db, group, namespace)
	if err != nil || len(members) == 0 {
		return nil, err
	}

	ids := make([]string, len(members))
	for i, m := range members {
		ids[i] = m.ID
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT instance_id, head FROM statefs_cluster_namespace_member_state
		  WHERE namespace = $1 AND instance_id = ANY($2)`, namespace, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("target members on %s: %w", namespace, err)
	}

	defer rows.Close()
	reported := map[string]namespaceMemberStateRow{}
	for rows.Next() {
		var id string
		var head int64
		if err := rows.Scan(&id, &head); err != nil {
			return nil, fmt.Errorf("target members on %s: scan: %w", namespace, err)
		}

		reported[id] = namespaceMemberStateRow{marks: cluster.Marks{Heard: head, Written: head}}
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i := range members {
		marks, found := positionOn(members[i], reported, namespace)
		members[i].Sizes, members[i].Marks = nil, nil
		if found {
			members[i].Marks = map[string]cluster.Marks{namespace: marks}
		}
	}

	return members, nil
}

// ErrTransferSameGroup refuses a move to the group that already owns the
// namespace. The check runs under the pin lock; the schema has the same rule.
var ErrTransferSameGroup = errors.New("the namespace is already in the target group")

// OwedReleases lists final transfers that still owe a release call and are
// due (release_next_at). Two rules keep an old debt from undoing a newer
// transfer's freeze:
//   - a newer transfer that is not final hides the whole debt: it prepares
//     and releases on its own;
//   - a newer move that is done hides the debt of the members of its source
//     group: that is the old copy, frozen on purpose (§4.2). A debt on any
//     other member (an importing mark on a target member, say) is still paid;
//   - a newer transfer that failed or was cancelled hides the debt only for the
//     members it prepared or imported on (its recorded leaders). One that ended
//     before it prepared hides nothing.
//
// The list of each returned transfer is already cut to what is still owed.
func (s *Store) OwedReleases(ctx context.Context, limit int) ([]cluster.Transfer, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+transferColumns+` FROM statefs_cluster_namespace_transfer t
		  WHERE state IN ('failed','cancelled') AND cardinality(release_owed) > 0 AND release_next_at <= now()
		    AND NOT EXISTS (SELECT 1 FROM statefs_cluster_namespace_transfer n
		                     WHERE n.namespace = t.namespace AND n.created_at > t.created_at
		                       AND n.state IN ('checking','copying','comparing','switching'))
		  ORDER BY release_next_at LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("owed releases: %w", err)
	}

	var all []cluster.Transfer
	for rows.Next() {
		t, err := scanTransfer(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("owed releases scan: %w", err)
		}

		all = append(all, t)
	}

	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}

	_ = rows.Close()
	var out []cluster.Transfer
	for _, t := range all {
		kept, err := s.owedNotHandled(ctx, t)
		if err != nil {
			return nil, err
		}

		if len(kept) == len(t.ReleaseOwed) {
			out = append(out, t)
			continue
		}

		if err := s.SettleRelease(ctx, t.ID, kept, 0); err != nil {
			return nil, err
		}

		if len(kept) > 0 {
			t.ReleaseOwed = kept
			out = append(out, t)
		}
	}

	return out, nil
}

// owedNotHandled removes from the owed list the members that a newer failed or
// cancelled transfer recorded as its leaders (that transfer released them or
// owes them itself), and the members of the source group of a newer move that
// is done (the old copy, frozen on purpose).
func (s *Store) owedNotHandled(ctx context.Context, t cluster.Transfer) ([]string, error) {
	handled, oldCopy, err := s.newerTransfersOf(ctx, t)
	if err != nil {
		return nil, err
	}

	kept := []string{}
	for _, id := range t.ReleaseOwed {
		if handled[id] {
			continue
		}

		inOld, err := s.memberInGroups(ctx, id, oldCopy)
		if err != nil {
			return nil, err
		}

		if inOld {
			continue
		}

		kept = append(kept, id)
	}

	return kept, nil
}

// newerTransfersOf reads the transfers of t's namespace created after t: the
// leaders that the failed or cancelled ones recorded, and the source groups of
// the done ones.
func (s *Store) newerTransfersOf(ctx context.Context, t cluster.Transfer) (map[string]bool, []string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT source_leader, target_leader, state, source_group FROM statefs_cluster_namespace_transfer
		  WHERE namespace = $1 AND created_at > $2`, t.Namespace, t.CreatedAt)
	if err != nil {
		return nil, nil, fmt.Errorf("owed releases newer: %w", err)
	}

	defer rows.Close()
	handled := map[string]bool{}
	var oldCopy []string
	for rows.Next() {
		var a, b, state, source string
		if err := rows.Scan(&a, &b, &state, &source); err != nil {
			return nil, nil, err
		}

		if state == string(cluster.TransferDone) {
			oldCopy = append(oldCopy, source)
			continue
		}

		handled[a], handled[b] = true, true
	}

	return handled, oldCopy, rows.Err()
}

// memberInGroups says whether the instance is a member of one of the groups.
// No groups, or an instance row that is gone: in none (the sweep settles a
// gone member's debt).
func (s *Store) memberInGroups(ctx context.Context, instanceID string, groups []string) (bool, error) {
	if len(groups) == 0 {
		return false, nil
	}

	var in bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_cluster_node_instance WHERE instance_id = $1 AND node_id = ANY($2))`,
		instanceID, pq.Array(groups)).Scan(&in)
	if err != nil {
		return false, fmt.Errorf("owed member group: %w", err)
	}

	return in, nil
}

// SettleRelease records what a sweep left owed: the members that still failed
// (empty = done) and when to try again. It needs no lease: the transfer is
// final and only the sweeper reads it.
func (s *Store) SettleRelease(ctx context.Context, id string, remaining []string, retryIn time.Duration) error {
	if remaining == nil {
		remaining = []string{}
	}

	_, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_transfer
		    SET release_owed = $2, release_attempts = release_attempts + 1,
		        release_next_at = now() + make_interval(secs => $3), updated_at = now()
		  WHERE id = $1`, id, pq.Array(remaining), retryIn.Seconds())
	if err != nil {
		return fmt.Errorf("settle release: %w", err)
	}

	return nil
}

// The router reads the leftovers through this port (RFC-0036 §4.2).
var _ cluster.LeftoverSource = (*Store)(nil)
