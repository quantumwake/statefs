// Package postgres is the persistent implementation of the cluster Directory and
// NodeRegistry ports, backed by Postgres via database/sql + lib/pq. All queries
// are parameterized (no string interpolation of inputs). Pin uses
// INSERT ... ON CONFLICT DO NOTHING + re-read so concurrent first-writers to a
// new namespace converge on a single owning node.
package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

//go:embed schema.sql
var schemaSQL string

// Options configures the Postgres pool + stats cache. Zero values use defaults.
type Options struct {
	MaxOpenConns  int
	MaxIdleConns  int
	ConnMaxLife   time.Duration
	StatsCacheTTL time.Duration // cache pin counts to avoid a full-table aggregate per poll
}

// Store implements both cluster.Directory and cluster.NodeRegistry over Postgres.
type Store struct {
	db       *sql.DB
	statsTTL time.Duration

	// clock overrides time.Now for the pending-delete quarantine (tests
	// only; nil = the wall clock). See pendingdelete.go.
	clock func() time.Time

	// cached pin counts (refreshed at most once per statsTTL) — /stats is polled
	// every few seconds and COUNT(*)/GROUP BY over millions of pins is expensive.
	cmu       sync.Mutex
	cTotal    int64
	cByNode   map[string]int64
	cTotalAt  time.Time
	cByNodeAt time.Time
}

// New opens a connection pool to dsn and verifies it.
//
//	dsn  a Postgres connection string, e.g.
//	     "postgres://user:pass@host:5432/db?sslmode=disable".
//	opts pool sizing and the stats-cache TTL; the zero value is fine for
//	     development (driver defaults, no stats caching).
//
// Call Migrate afterwards to apply the schema (idempotent).
func New(
	ctx context.Context,
	dsn string,
	opts Options) (*Store, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	maxOpen, maxIdle, life := opts.MaxOpenConns, opts.MaxIdleConns, opts.ConnMaxLife
	if maxOpen <= 0 {
		maxOpen = 10
	}
	if maxIdle <= 0 {
		maxIdle = 5
	}
	if life <= 0 {
		life = 30 * time.Minute
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(life)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &Store{db: db, statsTTL: opts.StatsCacheTTL}, nil
}

// Ping verifies the database is reachable (used by /readyz).
func (s *Store) Ping(ctx context.Context) error {
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return s.db.PingContext(c)
}

// schemaStateSQL records WHICH schema a database is already carrying, so
// a start against an up-to-date database can skip the script entirely.
// Appended to the script rather than prefixed, so schema.sql's own
// advisory lock stays the first statement of the transaction.
const schemaStateSQL = `
CREATE TABLE IF NOT EXISTS statefs_schema_state (
    id          TEXT PRIMARY KEY,
    applied_sha TEXT NOT NULL,
    applied_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
`

// Migrate applies the embedded schema. Idempotent, and — importantly —
// a NO-OP that touches no locks at all once the database already carries
// this exact schema.
//
// That fast path is the point, not an optimisation. schema.sql's
// statements are each individually idempotent (IF NOT EXISTS
// everywhere), but "idempotent" is not "free": ALTER TABLE takes ACCESS
// EXCLUSIVE on its table BEFORE it notices the column already exists, so
// a no-op migration still locks out every table it names, one at a time,
// inside one transaction. Any other transaction that is mid-flight and
// takes those same tables in a different order deadlocks against it —
// which is exactly what an intermittent `pq: deadlock detected` in `go
// test ./cluster/... ./node/...` was: parallel test packages migrate on
// setup while other packages' tests hold multi-table transactions (seen
// between a migrator and `UPDATE statefs_cluster_node … UPDATE
// statefs_cluster_namespace_pin`). schema.sql's advisory lock serialises
// migrators against EACH OTHER; it cannot help against ordinary DML,
// because ordinary DML has no reason to take it.
//
// So the answer is not a retry — a retry would leave a
// rolling deploy taking ACCESS EXCLUSIVE on every table on every replica
// start, for nothing. The answer is not to run the DDL at all unless the
// schema actually changed: the applied SHA of schema.sql is stamped in
// statefs_schema_state, and a matching stamp means there is nothing to
// do. Deriving the stamp from the FILE, rather than from a hand-kept
// version number, is what makes it safe to rely on — editing schema.sql
// in any way changes the hash and forces the script to run again, so
// there is no version constant anybody can forget to bump.
//
// The stamp is written by the same implicit transaction that applies the
// script, so a half-applied schema can never be recorded as applied.
func (s *Store) Migrate(ctx context.Context) error {
	want := schemaSHA()
	applied, err := s.appliedSchemaSHA(ctx)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	if applied == want {
		return nil
	}

	if err := s.applySchema(ctx, want); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	return nil
}

// applySchema runs the whole script unconditionally and stamps sha as
// applied, both in the one implicit transaction schema.sql's advisory
// lock covers — so a half-applied schema can never be recorded as
// applied. Migrate is its only non-test caller; the migration tests
// call it directly when the point of the test IS a migration step (the
// backfill UPDATEs, which Migrate's fast path deliberately does not
// re-run once the script has been applied).
func (s *Store) applySchema(ctx context.Context, sha string) error {
	// sha is 64 hex characters from sha256 — no quoting hazard — and it
	// has to be inlined because a multi-statement simple query, which is
	// what makes the whole script one transaction, cannot carry
	// parameters.
	stamp := `INSERT INTO statefs_schema_state (id, applied_sha) VALUES ('schema', '` + sha + `')
	            ON CONFLICT (id) DO UPDATE SET applied_sha = EXCLUDED.applied_sha, applied_at = now();`
	if _, err := s.db.ExecContext(ctx, withLockTimeout(schemaSQL)+schemaStateSQL+stamp); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}

	return nil
}

// schemaSHA is the identity of the embedded script: any edit to
// schema.sql changes it, which is what makes Migrate's fast path safe to
// rely on — there is no version constant anybody can forget to bump.
// migrateLockTimeout bounds how long any ALTER TABLE in the script waits
// for its ACCESS EXCLUSIVE lock (DB-5): one open
// transaction holding even a read lock on a table the script alters
// stalled the migration — and with it the directory's start — for as
// long as that transaction lived. Now the statement fails with
// "canceling statement due to lock timeout", Migrate returns the error,
// the directory exits, and its restart retries once the transaction is
// gone. The advisory lock that serialises migrators is taken BEFORE the
// timeout is set, so a second migrator queues on it without limit and
// only table locks are bounded.
var migrateLockTimeout = 15 * time.Second

// withLockTimeout inserts SET LOCAL lock_timeout right after the script's
// advisory-lock statement. The script is one simple multi-statement query,
// one implicit transaction, so SET LOCAL scopes to exactly this migration.
func withLockTimeout(script string) string {
	const marker = "pg_advisory_xact_lock"
	i := strings.Index(script, marker)
	if i < 0 {
		return script
	}

	end := strings.Index(script[i:], ";\n")
	if end < 0 {
		return script
	}

	cut := i + end + 2
	return script[:cut] + fmt.Sprintf("SET LOCAL lock_timeout = '%dms';\n", migrateLockTimeout.Milliseconds()) + script[cut:]
}

func schemaSHA() string {
	sum := sha256.Sum256([]byte(schemaSQL))
	return hex.EncodeToString(sum[:])
}

// appliedSchemaSHA answers the schema hash this database last recorded,
// or "" when it has never recorded one — which is also the answer when
// statefs_schema_state itself does not exist yet (an empty database, or
// one migrated before the stamp existed). It is a plain read: no lock, no
// DDL, nothing for concurrent traffic to wait behind.
func (s *Store) appliedSchemaSHA(ctx context.Context) (string, error) {
	var sha string
	err := s.db.QueryRowContext(ctx,
		`SELECT applied_sha FROM statefs_schema_state WHERE id = 'schema'`).Scan(&sha)
	if errors.Is(err, sql.ErrNoRows) || isUndefinedTable(err) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("applied schema sha: %w", err)
	}

	return sha, nil
}

// isUndefinedTable answers Postgres' 42P01: the relation does not exist.
// Matched on the SQLSTATE rather than the message so it survives a
// localised server.
func isUndefinedTable(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "42P01"
}

// Close releases the connection pool.
func (s *Store) Close() error { return s.db.Close() }

// --- Directory ---

func (s *Store) Lookup(ctx context.Context, namespace string) (string, bool, error) {
	var nodeID string
	err := s.db.QueryRowContext(ctx,
		`SELECT node_id FROM statefs_cluster_namespace_pin WHERE namespace = $1`, namespace,
	).Scan(&nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("lookup pin: %w", err)
	}
	return nodeID, true, nil
}

func (s *Store) Pin(ctx context.Context, namespace, nodeID string) (string, error) {
	if err := s.createPin(ctx, namespace, nodeID); err != nil {
		return "", err
	}

	winner, ok, err := s.Lookup(ctx, namespace)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("pin vanished after insert for namespace %q", namespace)
	}
	return winner, nil
}

// createPin is Pin's write. RFC-0029 I-6: a name still being deleted on
// some member (or inside the quarantine after its last row cleared)
// cannot be pinned again. The check and the insert hold lockName, the
// lock every teardown holds, so no teardown can unpin and write rows
// between them. A name that is already pinned is not a new name: the
// insert below is then a no-op and the check is skipped.
func (s *Store) createPin(ctx context.Context, namespace, nodeID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("pin begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if err := lockName(ctx, tx, namespace); err != nil {
		return err
	}

	var pinned bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_cluster_namespace_pin WHERE namespace = $1)`, namespace).Scan(&pinned); err != nil {
		return fmt.Errorf("pin exists: %w", err)
	}

	if !pinned {
		if err := s.refuseIfDeleting(ctx, tx, namespace); err != nil {
			return err
		}

		// The router filters groups with a leftover before it picks one;
		// this check under the name lock is the backstop (RFC-0036 §4.2).
		var held bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM statefs_cluster_namespace_leftover WHERE namespace = $1 AND group_id = $2)`,
			namespace, nodeID).Scan(&held); err != nil {
			return fmt.Errorf("pin leftover: %w", err)
		}

		if held {
			return cluster.ErrTargetHasLeftover
		}
	}

	// First writer wins; losers get the winner on re-read.
	//
	// A pin that was genuinely CREATED starts this name's life over, so any
	// per-member state a previous incarnation of the same name left behind
	// goes with it (namespacemember.go): metadata cleanup only, never a
	// namespace's data. It rides the SAME statement as the insert — the
	// `created` CTE feeds the delete, so a name is never pinned with the
	// old incarnation's rows still attached, whatever fails or races. The
	// hot path is unchanged: re-resolving a pin that already exists returns
	// no row from the CTE, so the delete matches nothing and the whole call
	// is still one statement plus the read-back below.
	if _, err := tx.ExecContext(ctx,
		`WITH created AS (
		   INSERT INTO statefs_cluster_namespace_pin (namespace, node_id)
		   VALUES ($1, $2) ON CONFLICT (namespace) DO NOTHING
		   RETURNING namespace
		 )
		 DELETE FROM statefs_cluster_namespace_member_state
		  WHERE namespace IN (SELECT namespace FROM created)`, namespace, nodeID,
	); err != nil {
		return fmt.Errorf("insert pin: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("pin commit: %w", err)
	}

	return nil
}

func (s *Store) Unpin(ctx context.Context, namespace string) error {
	// The team grants go with the pin. statefs_team_grant has no foreign
	// key, so the delete is in this statement. A missed row stays inert:
	// its incarnation is not the next pin's.
	if _, err := s.db.ExecContext(ctx,
		`WITH pin AS (
		   DELETE FROM statefs_cluster_namespace_pin WHERE namespace = $1
		   RETURNING namespace
		 )
		 DELETE FROM statefs_team_grant WHERE namespace IN (SELECT namespace FROM pin)`, namespace); err != nil {
		return fmt.Errorf("unpin: %w", err)
	}

	// The per-member state rows for this namespace (namespacemember.go)
	// are deliberately LEFT: without a pin they are invisible to every
	// reader there, and deleting them behind a member's back would shrink
	// the row count it measures directory drift against
	// (HeartbeatAck.UpdatesKnown) and cost it a full re-report pass on
	// every namespace delete. The member that held the namespace stops
	// holding it and TOMBSTONES the row on its own next beat
	// (cluster.NamespaceUpdate.Gone), which removes it without either side
	// losing count. Pin cleans up whatever is left if the name is ever
	// used again; otherwise they die with the instance row.
	return nil
}

func (s *Store) NamespacesByNode(ctx context.Context, nodeID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT namespace FROM statefs_cluster_namespace_pin WHERE node_id = $1 ORDER BY namespace`, nodeID)
	if err != nil {
		return nil, fmt.Errorf("namespaces by node: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// CountPins returns the total pin count, cached for statsTTL to avoid a
// full-table COUNT(*) on every /stats poll.
func (s *Store) CountPins(ctx context.Context) (int64, error) {
	s.cmu.Lock()
	if s.statsTTL > 0 && !s.cTotalAt.IsZero() && time.Since(s.cTotalAt) < s.statsTTL {
		n := s.cTotal
		s.cmu.Unlock()
		return n, nil
	}
	s.cmu.Unlock()

	var n int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM statefs_cluster_namespace_pin`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count pins: %w", err)
	}
	s.cmu.Lock()
	s.cTotal, s.cTotalAt = n, time.Now()
	s.cmu.Unlock()
	return n, nil
}

// CountPinsByNode returns per-node pin counts, cached for statsTTL (a GROUP BY
// over the whole pin table is expensive at scale).
func (s *Store) CountPinsByNode(ctx context.Context) (map[string]int64, error) {
	s.cmu.Lock()
	if s.statsTTL > 0 && !s.cByNodeAt.IsZero() && time.Since(s.cByNodeAt) < s.statsTTL {
		out := s.cByNode
		s.cmu.Unlock()
		return out, nil
	}
	s.cmu.Unlock()

	rows, err := s.db.QueryContext(ctx,
		`SELECT node_id, count(*) FROM statefs_cluster_namespace_pin GROUP BY node_id`)
	if err != nil {
		return nil, fmt.Errorf("count pins by node: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int64)
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.cmu.Lock()
	s.cByNode, s.cByNodeAt = out, time.Now()
	s.cmu.Unlock()
	return out, nil
}

// Repin moves a namespace to a different node (operator recovery, D4-11
// promotion follow-up). review finding 4 (2026-09-14): head only ever
// RISES (RecordAppends's guard), so a move to a node whose own head is
// lower than what the pin already recorded would otherwise leave head
// stuck above the live truth — nothing stamps again until real activity
// climbs back past the stale high-water mark.
//
// head is therefore set to NULL — "unknown, adopt the next report without
// reading it as activity" (RecordAppends). Round two of the review
// (2026-09-14) caught that resetting it to 0 instead, as this first did,
// makes the new owner's first report a rise from zero and so stamps an
// IDLE namespace "active now" at the moment of the move; NULL adopts the
// same head with no stamp. last_append_at is left exactly as it was for
// the same reason: a move is not an append, so it must not read as
// activity that never happened. The INSERT path (an operator repinning a
// name with no pin row at all) writes NULL too, rather than leaning on
// the column default of 0: whatever the target member holds under that
// name predates this pin, so its first report is an adoption here as
// well. A namespace CREATED through Pin still starts at 0 — that pin and
// its data are born together, so its first append is genuine activity.
func (s *Store) Repin(ctx context.Context, namespace, nodeID string) error {
	// RFC-0029 I-6: moving an EXISTING pin to another group is not a new
	// name and is never refused. The INSERT path below (no pin row at all)
	// does create a name, so it is refused while the name is deleting. The
	// "is it pinned" read and the write hold lockName, so a teardown cannot
	// unpin and write rows between them (the read said "pinned", the
	// upsert would then have inserted a fresh pin on a deleting name).
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("repin begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if err := lockName(ctx, tx, namespace); err != nil {
		return err
	}

	var held bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_cluster_namespace_leftover WHERE namespace = $1 AND group_id = $2)`,
		namespace, nodeID).Scan(&held); err != nil {
		return fmt.Errorf("repin leftover: %w", err)
	}

	if held {
		return cluster.ErrTargetHasLeftover
	}

	var oldNode, oldInc string
	err = tx.QueryRowContext(ctx,
		`SELECT node_id, incarnation::text FROM statefs_cluster_namespace_pin WHERE namespace = $1`, namespace).Scan(&oldNode, &oldInc)
	pinned := err == nil
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}

	if err != nil {
		return fmt.Errorf("repin: %w", err)
	}

	if !pinned {
		if err := s.refuseIfDeleting(ctx, tx, namespace); err != nil {
			return err
		}
	}

	// Both groups' settings_version bump in the same statement as the pin
	// (DB-2): the namespace's sync floor, cordon and
	// index declarations ride the group's settings pull (RFC-0018 §10), and
	// a member only re-pulls when its group's version moves. Without the
	// bump the NEW group's members never learned the namespace's settings,
	// and the OLD group's members kept serving a stale entry. The old group
	// is found from the current pin before it is overwritten; a first pin
	// (no current row) bumps the new group alone. A pin to a group that
	// does not exist is refused by the pin table's FK, and the statement
	// is one transaction, so the bump rolls back with it.
	// A repin moves no data (without_data): the namespace starts a new
	// history in the new group, so it gets a new incarnation. A repin to the
	// group that already holds it changes no history and keeps it. A failed copy
	// recorded under the old one is then never taken for the same life
	// (RFC-0036 §4.2).
	if _, err := tx.ExecContext(ctx,
		`WITH bumped AS (
		   UPDATE statefs_cluster_node
		      SET settings_version = settings_version + 1
		    WHERE node_id = $2
		       OR node_id = (SELECT node_id FROM statefs_cluster_namespace_pin WHERE namespace = $1)
		   RETURNING node_id)
		 INSERT INTO statefs_cluster_namespace_pin (namespace, node_id, head) VALUES ($1, $2, NULL)
		 ON CONFLICT (namespace) DO UPDATE SET node_id = EXCLUDED.node_id, pinned_at = now(), head = NULL,
		   incarnation = CASE WHEN statefs_cluster_namespace_pin.node_id = EXCLUDED.node_id
		                      THEN statefs_cluster_namespace_pin.incarnation ELSE gen_random_uuid() END`,
		namespace, nodeID); err != nil {
		return fmt.Errorf("repin: %w", err)
	}

	// A move to another group starts a new history, so the pin has a new
	// incarnation. The direct grants and the team grants of this life
	// take that incarnation in this one statement. A direct read or none
	// left on the old incarnation would go stale, and the team grant
	// would apply. A grant from an earlier life keeps its old incarnation
	// and stays inert. A repin onto the same group changes neither.
	// Postgres runs the team update even though the direct update does
	// not read it: a data-modifying CTE always runs.
	if pinned && oldNode != nodeID {
		if _, err := tx.ExecContext(ctx,
			`WITH pin AS (
			   SELECT incarnation FROM statefs_cluster_namespace_pin WHERE namespace = $1
			 ), moved_team AS (
			   UPDATE statefs_team_grant
			      SET incarnation = (SELECT incarnation FROM pin)
			    WHERE namespace = $1 AND incarnation = $2::uuid
			 )
			 UPDATE statefs_grant
			    SET incarnation = (SELECT incarnation FROM pin)
			  WHERE namespace = $1 AND incarnation = $2::uuid`,
			namespace, oldInc); err != nil {
			return fmt.Errorf("repin team grants: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("repin commit: %w", err)
	}

	// The OLD owning group's per-member state for this namespace
	// (namespacemember.go) means nothing on the new one: metadata cleanup
	// only, never a namespace's data. Dropping it rather than leaving it
	// inert is what keeps a move BACK to the old group honest — the old
	// members would otherwise still have it in their acknowledged
	// baselines and would never re-report it, leaving the return to read
	// from evidence taken before the namespace left. The old members
	// notice the missing rows through the heartbeat's drift count
	// (HeartbeatAck.UpdatesKnown) and re-report under the normal cap.
	if err := s.DeleteNamespaceMemberStateOf(ctx, namespace); err != nil {
		return fmt.Errorf("repin: %w", err)
	}

	s.invalidateStats()
	return nil
}

func (s *Store) invalidateStats() {
	s.cmu.Lock()
	s.cTotalAt, s.cByNodeAt = time.Time{}, time.Time{}
	s.cmu.Unlock()
}

var _ cluster.Directory = (*Store)(nil)

// --- NodeRegistry ---

// Register upserts a group's row. Every member calls it on start
// (node/node.go), so a re-registration must not undo an operator's
// decision: a stored DRAINING (cordon) is kept, and only the operator's
// uncordon (SetStatus) clears it. Every other stored state is the
// registry's own (ACTIVE, or DOWN from the reaper) and takes the new
// status, so a restart still revives a DOWN group.
func (s *Store) Register(ctx context.Context, n cluster.Node) error {
	meta, err := json.Marshal(n.Meta)
	if err != nil {
		return fmt.Errorf("marshal meta: %w", err)
	}
	if n.Status == "" {
		n.Status = cluster.NodeActive
	}
	if n.LastHeartbeat.IsZero() {
		n.LastHeartbeat = time.Now().UTC()
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO statefs_cluster_node (node_id, base_url, status, last_heartbeat, meta_json)
		 VALUES ($1, $2, $3, $4, $5::jsonb)
		 ON CONFLICT (node_id) DO UPDATE SET
		   base_url = EXCLUDED.base_url,
		   status = CASE WHEN statefs_cluster_node.status = $6 THEN statefs_cluster_node.status
		                 ELSE EXCLUDED.status END,
		   last_heartbeat = EXCLUDED.last_heartbeat,
		   meta_json = EXCLUDED.meta_json`,
		n.ID, n.BaseURL, string(n.Status), n.LastHeartbeat.UTC(), string(meta), string(cluster.NodeDraining),
	)
	if err != nil {
		return fmt.Errorf("register node: %w", err)
	}
	return nil
}

func (s *Store) Heartbeat(ctx context.Context, nodeID string) error {
	// A heartbeat also revives a node previously marked DOWN.
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_node
		   SET last_heartbeat = now(),
		       status = CASE WHEN status = 'DOWN' THEN 'ACTIVE' ELSE status END
		 WHERE node_id = $1`, nodeID)
	if err != nil {
		return fmt.Errorf("heartbeat: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return cluster.ErrNodeNotFound
	}
	return nil
}

func (s *Store) Get(ctx context.Context, nodeID string) (cluster.Node, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT node_id, base_url, status, last_heartbeat, registered_at, meta_json
		   FROM statefs_cluster_node WHERE node_id = $1`, nodeID)
	n, err := scanNode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return cluster.Node{}, false, nil
	}
	if err != nil {
		return cluster.Node{}, false, err
	}
	return n, true, nil
}

func (s *Store) ListActive(ctx context.Context) ([]cluster.Node, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT node_id, base_url, status, last_heartbeat, registered_at, meta_json
		   FROM statefs_cluster_node WHERE status = 'ACTIVE' ORDER BY node_id`)
	if err != nil {
		return nil, fmt.Errorf("list active: %w", err)
	}
	defer rows.Close()
	var out []cluster.Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) Reap(ctx context.Context, ttl time.Duration) ([]cluster.Node, error) {
	cutoff := time.Now().UTC().Add(-ttl)
	rows, err := s.db.QueryContext(ctx,
		`UPDATE statefs_cluster_node
		    SET status = 'DOWN'
		  WHERE status = 'ACTIVE' AND last_heartbeat < $1
		  RETURNING node_id, base_url, status, last_heartbeat, registered_at, meta_json`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("reap: %w", err)
	}
	defer rows.Close()
	var out []cluster.Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) SetStatus(ctx context.Context, nodeID string, status cluster.NodeStatus) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_node SET status = $2 WHERE node_id = $1`, nodeID, string(status))
	if err != nil {
		return fmt.Errorf("set status: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return cluster.ErrNodeNotFound
	}
	return nil
}

func (s *Store) Remove(ctx context.Context, nodeID string) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM statefs_cluster_node WHERE node_id = $1`, nodeID); err != nil {
		return fmt.Errorf("remove node: %w", err)
	}
	return nil
}

var _ cluster.NodeRegistry = (*Store)(nil)

// scanner abstracts *sql.Row and *sql.Rows for scanNode.
type scanner interface {
	Scan(dest ...any) error
}

func scanNode(sc scanner) (cluster.Node, error) {
	var (
		n    cluster.Node
		stat string
		meta []byte
	)
	if err := sc.Scan(&n.ID, &n.BaseURL, &stat, &n.LastHeartbeat, &n.RegisteredAt, &meta); err != nil {
		return cluster.Node{}, err
	}
	n.Status = cluster.NodeStatus(stat)
	if len(meta) > 0 {
		_ = json.Unmarshal(meta, &n.Meta)
	}
	return n, nil
}
