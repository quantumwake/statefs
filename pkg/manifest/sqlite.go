// Package manifest provides block manifest implementations.
// The manifest tracks which blocks exist, where they live, and their row ranges.
package manifest

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/quantumwake/statefs/pkg/types"

	_ "modernc.org/sqlite"
)

// blockCols is the column list for every SELECT that feeds scanBlocks.
// Column order must match the rows.Scan call in scanBlocks.
const blockCols = "id, namespace, tier, path, row_start, row_end, row_count, status, created_at, tombstoned_at, byte_size"

const (
	sqlSchema = `
		CREATE TABLE IF NOT EXISTS blocks (
			id            TEXT PRIMARY KEY,
			namespace     TEXT NOT NULL,
			tier          TEXT NOT NULL,
			path          TEXT NOT NULL,
			row_start     INTEGER NOT NULL,
			row_end       INTEGER NOT NULL,
			row_count     INTEGER NOT NULL,
			status        TEXT NOT NULL DEFAULT 'ACTIVE',
			created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			tombstoned_at DATETIME,
			byte_size     INTEGER NOT NULL DEFAULT 0
		);

		CREATE INDEX IF NOT EXISTS idx_blocks_namespace_rows
			ON blocks(namespace, row_start, row_end)
			WHERE status = 'ACTIVE';

		CREATE INDEX IF NOT EXISTS idx_blocks_tombstoned
			ON blocks(status, tombstoned_at)
			WHERE status = 'TOMBSTONED';

		CREATE TABLE IF NOT EXISTS namespace_profiles (
			namespace    TEXT PRIMARY KEY,
			profile_json TEXT NOT NULL,
			updated_at   DATETIME NOT NULL
		);`

	sqlInsertBlock = `
		INSERT INTO blocks (id, namespace, tier, path, row_start, row_end, row_count, status, created_at, byte_size)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	sqlTombstoneBlock = `
		UPDATE blocks
		SET status = ?, tombstoned_at = ?
		WHERE id = ?`

	// sqlCountActiveBlock: 1 if the block exists with the given status, else 0
	// (ReplaceBlocks' source check).
	sqlCountActiveBlock = `
		SELECT COUNT(*) FROM blocks
		WHERE id = ? AND status = ?`

	sqlListActiveBlocks = `
		SELECT ` + blockCols + `
		FROM blocks
		WHERE namespace = ? AND status = ?
		ORDER BY row_start ASC`

	sqlListBlocksInRange = `
		SELECT ` + blockCols + `
		FROM blocks
		WHERE namespace = ? AND status = ? AND row_end >= ? AND row_start <= ?
		ORDER BY row_start ASC`

	sqlSelectTombstonedBefore = `
		SELECT ` + blockCols + `
		FROM blocks
		WHERE status = ? AND tombstoned_at < ?`

	sqlDeleteTombstonedBefore = `
		DELETE FROM blocks
		WHERE status = ? AND tombstoned_at < ?`

	sqlNamespaceRowCount = `
		SELECT MAX(row_end) + 1
		FROM blocks
		WHERE namespace = ? AND status = ?`

	sqlListNamespaces = `
		SELECT DISTINCT namespace
		FROM blocks
		WHERE status = ?
		ORDER BY namespace`

	// sqlNamespaceHeads: every namespace's sealed head in one pass
	// (NamespaceHeads) — the batch form of sqlNamespaceRowCount.
	sqlNamespaceHeads = `
		SELECT namespace, MAX(row_end) + 1
		FROM blocks
		WHERE status = ?
		GROUP BY namespace`

	// sqlNamespacesOutOfRow: a block that does not start where the one before
	// it ends (the first one: at row 0), or that has not one row for each
	// position.
	sqlNamespacesOutOfRow = `
		SELECT DISTINCT namespace
		FROM (
			SELECT namespace, row_start, row_end, row_count,
			       LAG(row_end, 1, -1) OVER (PARTITION BY namespace ORDER BY row_start, row_end) AS before
			FROM blocks
			WHERE status = ?
		)
		WHERE row_start <> before + 1 OR row_count <> row_end - row_start + 1
		ORDER BY namespace`

	sqlSelectNamespaceBlocks = `
		SELECT ` + blockCols + `
		FROM blocks
		WHERE namespace = ?`

	sqlDeleteNamespaceBlocks = `
		DELETE FROM blocks
		WHERE namespace = ?`

	sqlDeleteNamespaceProfile = `
		DELETE FROM namespace_profiles
		WHERE namespace = ?`

	sqlUpsertProfile = `
		INSERT INTO namespace_profiles (namespace, profile_json, updated_at)
		VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(namespace) DO UPDATE SET
			profile_json = excluded.profile_json,
			updated_at   = CURRENT_TIMESTAMP`

	sqlGetProfile = `
		SELECT profile_json, updated_at
		FROM namespace_profiles
		WHERE namespace = ?`
)

// SQLiteManifest implements types.Manifest backed by a SQLite database.
// All access is serialized through a single connection (see NewSQLiteManifest),
// so it is safe for concurrent use.
type SQLiteManifest struct {
	db *sql.DB
}

// NewSQLiteManifest opens (creating if needed) a SQLite-backed manifest at the
// given path and applies the schema. Use ":memory:" for an in-memory database
// (useful for testing).
func NewSQLiteManifest(dbPath string) (*SQLiteManifest, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// Force a single connection — all access serialized, no SQLITE_BUSY possible.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0) // never close the idle connection

	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	// Apply pragmas explicitly on the one connection. busy_timeout MUST come
	// first: it is per-connection and lock-free, while journal_mode=WAL and the
	// checkpoint take file locks — with the default busy_timeout of 0 a second
	// process opening the manifest concurrently would fail SQLITE_BUSY instead
	// of waiting (e.g. the state-converter CLI exec'd alongside a running node).
	pragmas := []string{
		"PRAGMA busy_timeout=10000",
		"PRAGMA journal_mode=WAL",
		// FULL, not NORMAL (STAB-ENG-7): in WAL mode NORMAL fsyncs the
		// database only at checkpoint, so a committed seal could be lost to
		// power loss while retireHead had already deleted the segment's
		// WAL file on the strength of that commit — the rows gone from
		// both places. FULL fsyncs the manifest's WAL at every commit; the
		// manifest commits per seal/compaction/index state, not per
		// append, so the cost is one fsync per block.
		"PRAGMA synchronous=FULL",
		"PRAGMA wal_checkpoint(TRUNCATE)",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	// Verify pragmas are set.
	var journalMode string
	var busyTimeout int
	db.QueryRow("PRAGMA journal_mode").Scan(&journalMode)
	db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout)
	// Debug-level: silent by default (slog Info threshold) so tests/benchmarks that
	// open many manifests stay quiet; surfaces on stderr when debug logging is on.
	slog.Default().Debug("manifest sqlite opened", "path", dbPath, "journal_mode", journalMode, "busy_timeout", busyTimeout)

	m := &SQLiteManifest{db: db}
	if err := m.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}

	return m, nil
}

// migrate applies the schema. Every statement is IF NOT EXISTS, so it is
// idempotent and runs on every open. Columns added after a table shipped
// are applied by addColumnIfMissing, since SQLite has no ADD COLUMN IF NOT
// EXISTS.
func (m *SQLiteManifest) migrate() error {
	if _, err := m.db.Exec(sqlSchema); err != nil {
		return err
	}

	return m.addColumnIfMissing("blocks", "byte_size", "INTEGER NOT NULL DEFAULT 0")
}

// addColumnIfMissing adds column to table unless PRAGMA table_info already
// lists it. A manifest created before the column existed gets it on its
// next open; rows recorded before then carry the column's default.
func (m *SQLiteManifest) addColumnIfMissing(table, column, definition string) error {
	rows, err := m.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return fmt.Errorf("table_info %s: %w", table, err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid        int
			name, typ  string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultVal, &pk); err != nil {
			return fmt.Errorf("table_info %s: %w", table, err)
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	_, err = m.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition))
	if err != nil {
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}

	return nil
}

// InsertBlock records a new block in the manifest.
func (m *SQLiteManifest) InsertBlock(ctx context.Context, block *types.Block) error {
	if err := insertBlock(ctx, m.db, block); err != nil {
		return fmt.Errorf("insert block: %w", err)
	}
	return nil
}

// ListBlocks returns all ACTIVE blocks in a namespace, ordered by row_start.
func (m *SQLiteManifest) ListBlocks(ctx context.Context, namespace string) ([]*types.Block, error) {
	rows, err := m.db.QueryContext(ctx, sqlListActiveBlocks, namespace, types.BlockStatusActive)
	if err != nil {
		return nil, fmt.Errorf("list blocks: %w", err)
	}
	defer rows.Close()

	return scanBlocks(rows)
}

// ListBlocksInRange returns the ACTIVE blocks in a namespace whose
// [row_start, row_end] interval overlaps [rowStart, rowEnd], ordered by row_start.
func (m *SQLiteManifest) ListBlocksInRange(ctx context.Context, namespace string, rowStart, rowEnd int64) ([]*types.Block, error) {
	rows, err := m.db.QueryContext(ctx, sqlListBlocksInRange,
		namespace, types.BlockStatusActive, rowStart, rowEnd)
	if err != nil {
		return nil, fmt.Errorf("list blocks in range: %w", err)
	}
	defer rows.Close()

	return scanBlocks(rows)
}

// TombstoneBlocks marks the given blocks TOMBSTONED in a single transaction,
// all stamped with the same tombstoned_at time. No-op on an empty slice.
func (m *SQLiteManifest) TombstoneBlocks(ctx context.Context, blockIDs []string) error {
	if len(blockIDs) == 0 {
		return nil
	}

	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	if err := tombstoneBlocks(ctx, tx, blockIDs); err != nil {
		return err
	}
	return tx.Commit()
}

// ReplaceBlocks inserts newBlock and tombstones tombstoneIDs in a SINGLE
// transaction — the compaction commit point. The manifest runs on one connection
// (SetMaxOpenConns(1)), so a concurrent ListBlocks / ListBlocksInRange cannot run
// between the insert and the tombstone: it observes either the sources (before
// COMMIT) or the merged block (after), never both ACTIVE at once. That closes the
// duplicate-rows window for readers that union the full ACTIVE set (Snapshot,
// MaterializeLocal). On any error the whole swap rolls back, so a failed compaction
// never leaves the merged block inserted without its sources tombstoned.
//
// The swap is CONDITIONAL on every source still being ACTIVE inside the same
// transaction. The compactor plans against a ListBlocks answer, then merges
// for as long as the blocks are big; a DeleteNamespace or a TruncateToFork
// meanwhile removes the sources from this table, and an unconditional insert
// would put the merged rows back into a namespace that no longer has them
// (STAB-ENG-5). A source that is gone or already
// tombstoned answers types.ErrCompactionSourcesGone with nothing written.
func (m *SQLiteManifest) ReplaceBlocks(ctx context.Context, newBlock *types.Block, tombstoneIDs []string) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	if err := requireActive(ctx, tx, tombstoneIDs); err != nil {
		return err
	}
	if err := insertBlock(ctx, tx, newBlock); err != nil {
		return fmt.Errorf("insert replacement block: %w", err)
	}
	if err := tombstoneBlocks(ctx, tx, tombstoneIDs); err != nil {
		return err
	}
	return tx.Commit()
}

// requireActive answers types.ErrCompactionSourcesGone unless every id is an
// ACTIVE block right now, in this transaction. Read under the same single
// connection as the swap, so nothing can remove a source between the check
// and the commit.
func requireActive(ctx context.Context, tx *sql.Tx, blockIDs []string) error {
	if len(blockIDs) == 0 {
		return nil
	}

	stmt, err := tx.PrepareContext(ctx, sqlCountActiveBlock)
	if err != nil {
		return fmt.Errorf("prepare source check: %w", err)
	}
	defer stmt.Close()

	for _, id := range blockIDs {
		var n int
		if err := stmt.QueryRowContext(ctx, id, types.BlockStatusActive).Scan(&n); err != nil {
			return fmt.Errorf("check source %s: %w", id, err)
		}
		if n != 1 {
			return fmt.Errorf("source block %s: %w", id, types.ErrCompactionSourcesGone)
		}
	}
	return nil
}

// DeleteTombstoned permanently removes blocks tombstoned before the cutoff and
// returns them so the caller can delete the underlying files.
// Returns nil (not an error) when nothing matches.
func (m *SQLiteManifest) DeleteTombstoned(ctx context.Context, before time.Time) ([]*types.Block, error) {
	// tombstoned_at is stored in UTC (TombstoneBlocks); normalize the cutoff to UTC
	// too so the SQLite timestamp-string comparison isn't skewed by a local tz offset.
	before = before.UTC()
	rows, err := m.db.QueryContext(ctx, sqlSelectTombstonedBefore, types.BlockStatusTombstoned, before)
	if err != nil {
		return nil, fmt.Errorf("query tombstoned: %w", err)
	}
	defer rows.Close()

	blocks, err := scanBlocks(rows)
	if err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		return nil, nil
	}

	if _, err := m.db.ExecContext(ctx, sqlDeleteTombstonedBefore, types.BlockStatusTombstoned, before); err != nil {
		return nil, fmt.Errorf("delete tombstoned: %w", err)
	}
	return blocks, nil
}

// GetNamespaceRowCount returns the logical row count of a namespace:
// MAX(row_end)+1 over its ACTIVE blocks, or 0 if the namespace has none.
func (m *SQLiteManifest) GetNamespaceRowCount(ctx context.Context, namespace string) (int64, error) {
	var count sql.NullInt64
	err := m.db.QueryRowContext(ctx, sqlNamespaceRowCount, namespace, types.BlockStatusActive).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("get row count: %w", err)
	}
	if !count.Valid {
		return 0, nil
	}
	return count.Int64, nil
}

// NamespaceHeads answers every namespace's sealed head (MAX(row_end)+1 over
// its ACTIVE blocks) in one query: what the engine seeds its in-memory
// heads from at startup, instead of one GetNamespaceRowCount per cold
// namespace (PERF-3).
func (m *SQLiteManifest) NamespaceHeads(ctx context.Context) (map[string]int64, error) {
	rows, err := m.db.QueryContext(ctx, sqlNamespaceHeads, types.BlockStatusActive)
	if err != nil {
		return nil, fmt.Errorf("namespace heads: %w", err)
	}
	defer rows.Close()

	out := map[string]int64{}
	for rows.Next() {
		var ns string
		var head int64
		if err := rows.Scan(&ns, &head); err != nil {
			return nil, fmt.Errorf("scan namespace head: %w", err)
		}
		out[ns] = head
	}
	return out, rows.Err()
}

// ListNamespaces returns the sorted set of namespaces that have at least one
// ACTIVE block.
func (m *SQLiteManifest) ListNamespaces(ctx context.Context) ([]string, error) {
	return m.names(ctx, sqlListNamespaces)
}

// NamespacesOutOfRow names the namespaces whose ACTIVE blocks have a gap, an
// overlap or a row count that is not their number of positions, in one query
// over all blocks.
func (m *SQLiteManifest) NamespacesOutOfRow(ctx context.Context) ([]string, error) {
	return m.names(ctx, sqlNamespacesOutOfRow)
}

// names runs a query over the ACTIVE blocks that answers one namespace a row.
func (m *SQLiteManifest) names(ctx context.Context, query string) ([]string, error) {
	rows, err := m.db.QueryContext(ctx, query, types.BlockStatusActive)
	if err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	defer rows.Close()

	var namespaces []string
	for rows.Next() {
		var ns string
		if err := rows.Scan(&ns); err != nil {
			return nil, fmt.Errorf("scan namespace: %w", err)
		}
		namespaces = append(namespaces, ns)
	}
	return namespaces, rows.Err()
}

// UpsertProfile stores a JSON-encoded namespace profile, replacing any existing one.
func (m *SQLiteManifest) UpsertProfile(ctx context.Context, namespace string, profileJSON string) error {
	if _, err := m.db.ExecContext(ctx, sqlUpsertProfile, namespace, profileJSON); err != nil {
		return fmt.Errorf("upsert profile: %w", err)
	}
	return nil
}

// GetProfile retrieves a stored profile for a namespace.
// Returns empty string and zero time if no profile exists (not an error).
func (m *SQLiteManifest) GetProfile(ctx context.Context, namespace string) (string, time.Time, error) {
	var profileJSON string
	var updatedAt time.Time

	err := m.db.QueryRowContext(ctx, sqlGetProfile, namespace).Scan(&profileJSON, &updatedAt)
	if err == sql.ErrNoRows {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("get profile: %w", err)
	}
	return profileJSON, updatedAt, nil
}

// DeleteNamespace removes all blocks (active and tombstoned) and the profile
// for a namespace. It returns the deleted blocks so the caller can clean up
// storage tiers.
func (m *SQLiteManifest) DeleteNamespace(ctx context.Context, namespace string) ([]*types.Block, error) {
	// First, fetch all blocks (active + tombstoned) so the caller can delete files.
	rows, err := m.db.QueryContext(ctx, sqlSelectNamespaceBlocks, namespace)
	if err != nil {
		return nil, fmt.Errorf("query blocks for delete: %w", err)
	}
	defer rows.Close()

	blocks, err := scanBlocks(rows)
	if err != nil {
		return nil, err
	}

	// Delete all blocks and the profile in a transaction.
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, sqlDeleteNamespaceBlocks, namespace); err != nil {
		return nil, fmt.Errorf("delete blocks: %w", err)
	}
	if _, err := tx.ExecContext(ctx, sqlDeleteNamespaceProfile, namespace); err != nil {
		return nil, fmt.Errorf("delete profile: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit delete: %w", err)
	}
	return blocks, nil
}

// Close closes the underlying database connection.
func (m *SQLiteManifest) Close() error {
	return m.db.Close()
}

// execer is the subset of *sql.DB and *sql.Tx used by helpers shared between
// transactional and standalone paths.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertBlock executes sqlInsertBlock for a single block on a DB or transaction.
func insertBlock(ctx context.Context, e execer, b *types.Block) error {
	_, err := e.ExecContext(ctx, sqlInsertBlock,
		b.ID, b.Namespace, b.Tier, b.Path,
		b.RowStart, b.RowEnd, b.RowCount,
		b.Status, b.CreatedAt, b.ByteSize,
	)
	return err
}

// tombstoneBlocks marks the given blocks TOMBSTONED within tx, all stamped
// with the same tombstoned_at time. No-op on an empty slice.
func tombstoneBlocks(ctx context.Context, tx *sql.Tx, blockIDs []string) error {
	if len(blockIDs) == 0 {
		return nil
	}

	stmt, err := tx.PrepareContext(ctx, sqlTombstoneBlock)
	if err != nil {
		return fmt.Errorf("prepare tombstone: %w", err)
	}
	defer stmt.Close()

	now := time.Now().UTC()
	for _, id := range blockIDs {
		res, err := stmt.ExecContext(ctx, types.BlockStatusTombstoned, now, id)
		if err != nil {
			return fmt.Errorf("tombstone block %s: %w", id, err)
		}
		// A tombstone that matched no row is a source that vanished: the
		// caller's plan is stale, and the transaction it is in rolls back.
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return fmt.Errorf("tombstone block %s: %w", id, types.ErrCompactionSourcesGone)
		}
	}
	return nil
}

// scanBlocks reads all rows into Block values. The query's column list must be
// blockCols — Scan order here depends on it.
func scanBlocks(rows *sql.Rows) ([]*types.Block, error) {
	var blocks []*types.Block
	for rows.Next() {
		b := &types.Block{}
		var tombstonedAt sql.NullTime
		err := rows.Scan(
			&b.ID, &b.Namespace, &b.Tier, &b.Path,
			&b.RowStart, &b.RowEnd, &b.RowCount,
			&b.Status, &b.CreatedAt, &tombstonedAt, &b.ByteSize,
		)
		if err != nil {
			return nil, fmt.Errorf("scan block: %w", err)
		}
		if tombstonedAt.Valid {
			b.TombstonedAt = &tombstonedAt.Time
		}
		blocks = append(blocks, b)
	}
	return blocks, rows.Err()
}
