package manifest

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// newTestManifest opens an in-memory manifest that is closed when the test ends.
func newTestManifest(t *testing.T) *SQLiteManifest {
	t.Helper()
	m, err := NewSQLiteManifest(":memory:")
	if err != nil {
		t.Fatalf("create manifest: %v", err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

// testBlock builds an ACTIVE local-tier block covering [rowStart, rowEnd].
func testBlock(id, namespace string, rowStart, rowEnd int64) *types.Block {
	return &types.Block{
		ID:        id,
		Namespace: namespace,
		Tier:      types.TierLocal,
		Path:      namespace + "/" + id + ".parquet",
		RowStart:  rowStart,
		RowEnd:    rowEnd,
		RowCount:  int(rowEnd - rowStart + 1),
		Status:    types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	}
}

// mustInsert inserts blocks into the manifest, failing the test on error.
func mustInsert(t *testing.T, m *SQLiteManifest, blocks ...*types.Block) {
	t.Helper()
	for _, b := range blocks {
		if err := m.InsertBlock(context.Background(), b); err != nil {
			t.Fatalf("insert block %s: %v", b.ID, err)
		}
	}
}

// TestInsertAndListBlocks verifies ListBlocks returns only the requested
// namespace's blocks, ordered by row_start.
func TestInsertAndListBlocks(t *testing.T) {
	m := newTestManifest(t)
	ctx := context.Background()

	mustInsert(t, m,
		testBlock("b1", "ns1", 0, 99),
		testBlock("b2", "ns1", 100, 149),
		testBlock("b3", "ns2", 0, 9),
	)

	result, err := m.ListBlocks(ctx, "ns1")
	if err != nil {
		t.Fatalf("list blocks: %v", err)
	}
	if len(result) != 2 {
		t.Fatalf("expected 2 blocks, got %d", len(result))
	}
	if result[0].ID != "b1" || result[1].ID != "b2" {
		t.Error("blocks not in expected order")
	}
}

// TestListBlocksInRange verifies range queries use overlap semantics: a block
// is returned when any part of its row range intersects the requested range.
func TestListBlocksInRange(t *testing.T) {
	m := newTestManifest(t)
	ctx := context.Background()

	mustInsert(t, m,
		testBlock("b1", "ns1", 0, 99),
		testBlock("b2", "ns1", 100, 199),
		testBlock("b3", "ns1", 200, 299),
	)

	result, err := m.ListBlocksInRange(ctx, "ns1", 150, 250)
	if err != nil {
		t.Fatalf("list in range: %v", err)
	}
	if len(result) != 2 {
		t.Fatalf("expected 2 blocks, got %d", len(result))
	}
	if result[0].ID != "b2" || result[1].ID != "b3" {
		t.Error("wrong blocks returned")
	}
}

// TestTombstoneAndCleanup verifies the block lifecycle: a tombstoned block
// disappears from ListBlocks, and DeleteTombstoned removes it and returns it
// once its tombstoned_at falls before the cutoff.
func TestTombstoneAndCleanup(t *testing.T) {
	m := newTestManifest(t)
	ctx := context.Background()

	mustInsert(t, m, testBlock("b1", "ns1", 0, 99))

	if err := m.TombstoneBlocks(ctx, []string{"b1"}); err != nil {
		t.Fatalf("tombstone: %v", err)
	}

	active, err := m.ListBlocks(ctx, "ns1")
	if err != nil {
		t.Fatalf("list blocks: %v", err)
	}
	if len(active) != 0 {
		t.Fatal("tombstoned block still appears as active")
	}

	deleted, err := m.DeleteTombstoned(ctx, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if len(deleted) != 1 || deleted[0].ID != "b1" {
		t.Error("expected deleted block b1")
	}
}

// TestGetNamespaceRowCount verifies the row count is MAX(row_end)+1 over
// ACTIVE blocks, and 0 for a namespace with no blocks.
func TestGetNamespaceRowCount(t *testing.T) {
	m := newTestManifest(t)
	ctx := context.Background()

	count, err := m.GetNamespaceRowCount(ctx, "empty")
	if err != nil {
		t.Fatalf("get count: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0, got %d", count)
	}

	mustInsert(t, m,
		testBlock("b1", "ns1", 0, 99),
		testBlock("b2", "ns1", 100, 149),
	)

	count, err = m.GetNamespaceRowCount(ctx, "ns1")
	if err != nil {
		t.Fatalf("get count: %v", err)
	}
	if count != 150 {
		t.Fatalf("expected 150, got %d", count)
	}
}

// TestManifestCommitsAreFsynced pins STAB-ENG-7: the manifest runs
// synchronous=FULL, so a committed seal survives power loss — retireHead
// deletes the segment's WAL file on the strength of that commit.
func TestManifestCommitsAreFsynced(t *testing.T) {
	m, err := NewSQLiteManifest(t.TempDir() + "/statefs.db")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	var mode int
	if err := m.db.QueryRow("PRAGMA synchronous").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != 2 { // 2 = FULL, 1 = NORMAL
		t.Fatalf("PRAGMA synchronous = %d, want 2 (FULL): a committed seal could be lost to power loss after its WAL file is deleted", mode)
	}
}

// TestMigrateAddsByteSizeToAnOlderManifest pins PERF-6's migration: a
// manifest whose blocks table predates byte_size gets the column on open,
// its old rows read as 0, and new rows keep their size. Opening it again
// is a no-op (SQLite has no ADD COLUMN IF NOT EXISTS).
func TestMigrateAddsByteSizeToAnOlderManifest(t *testing.T) {
	path := t.TempDir() + "/old.db"
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`CREATE TABLE blocks (
		id TEXT PRIMARY KEY, namespace TEXT NOT NULL, tier TEXT NOT NULL, path TEXT NOT NULL,
		row_start INTEGER NOT NULL, row_end INTEGER NOT NULL, row_count INTEGER NOT NULL,
		status TEXT NOT NULL DEFAULT 'ACTIVE', created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, tombstoned_at DATETIME);
		INSERT INTO blocks (id, namespace, tier, path, row_start, row_end, row_count) VALUES ('old', 'ns', 'LOCAL', 'ns/old.parquet', 0, 0, 1)`); err != nil {
		t.Fatal(err)
	}
	_ = old.Close()

	for pass := 0; pass < 2; pass++ {
		m, err := NewSQLiteManifest(path)
		if err != nil {
			t.Fatalf("open pass %d: %v", pass, err)
		}
		if pass == 0 {
			if err := m.InsertBlock(context.Background(), &types.Block{ID: "new", Namespace: "ns", Tier: types.TierLocal, Path: "ns/new.parquet",
				RowStart: 1, RowEnd: 1, RowCount: 1, Status: types.BlockStatusActive, CreatedAt: time.Now().UTC(), ByteSize: 4096}); err != nil {
				t.Fatal(err)
			}
		}
		blocks, err := m.ListBlocks(context.Background(), "ns")
		if err != nil {
			t.Fatal(err)
		}
		_ = m.Close()
		if len(blocks) != 2 || blocks[0].ByteSize != 0 || blocks[1].ByteSize != 4096 {
			t.Fatalf("pass %d: blocks = %+v, want old size 0 and new size 4096", pass, blocks)
		}
	}
}
