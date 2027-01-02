package compaction

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/cache"
	"github.com/quantumwake/statefs/pkg/manifest"
	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func testManifest(t *testing.T) *manifest.SQLiteManifest {
	t.Helper()
	m, err := manifest.NewSQLiteManifest(":memory:")
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

func testLocal(t *testing.T) *tier.LocalStorage {
	t.Helper()
	dir, err := os.MkdirTemp("", "compact-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ls, err := tier.NewLocalStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ls
}

var idCounter atomic.Int64

func testIDGen() string {
	return fmt.Sprintf("block-%04d", idCounter.Add(1))
}

// writeBlock is a helper that creates a parquet block, writes it to storage,
// and registers it in the manifest.
func writeBlock(t *testing.T, ctx context.Context, m types.Manifest, ls types.TierStorage, ns string, records []types.Record, rowStart int64) *types.Block {
	t.Helper()
	w := parquet.NewWriter()
	data, err := w.WriteBlock(records)
	if err != nil {
		t.Fatalf("write parquet: %v", err)
	}

	id := testIDGen()
	path := fmt.Sprintf("%s/%s.parquet", ns, id)
	if _, err := ls.Write(ctx, path, bytes.NewReader(data)); err != nil {
		t.Fatalf("write to local: %v", err)
	}

	block := &types.Block{
		ID:        id,
		Namespace: ns,
		Tier:      types.TierLocal,
		Path:      path,
		RowStart:  rowStart,
		RowEnd:    rowStart + int64(len(records)) - 1,
		RowCount:  len(records),
		Status:    types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	}
	if err := m.InsertBlock(ctx, block); err != nil {
		t.Fatalf("insert block: %v", err)
	}
	return block
}

func newCompactor(m types.Manifest, ls types.TierStorage, cfg Config) *Compactor {
	return NewCompactor(m, ls, nil, cache.NewLRU(100, 5*time.Minute), testIDGen, cfg, testLogger())
}

// ---------------------------------------------------------------------------
// mock manifest (wraps real manifest with error injection)
// ---------------------------------------------------------------------------

type mockManifest struct {
	types.Manifest      // embed real manifest
	insertBlockErr      error
	tombstoneBlocksErr  error
	deleteTombstonedErr error
	getRowCountErr      error
	upsertProfileErr    error
}

func (m *mockManifest) InsertBlock(ctx context.Context, block *types.Block) error {
	if m.insertBlockErr != nil {
		return m.insertBlockErr
	}
	return m.Manifest.InsertBlock(ctx, block)
}

func (m *mockManifest) TombstoneBlocks(ctx context.Context, ids []string) error {
	if m.tombstoneBlocksErr != nil {
		return m.tombstoneBlocksErr
	}
	return m.Manifest.TombstoneBlocks(ctx, ids)
}

// ReplaceBlocks is the compaction commit point; it inserts + tombstones in one
// txn. Honor the existing insert/tombstone error hooks so the error-injection
// tests still exercise both failure modes of the merged commit.
func (m *mockManifest) ReplaceBlocks(ctx context.Context, newBlock *types.Block, tombstoneIDs []string) error {
	if m.insertBlockErr != nil {
		return m.insertBlockErr
	}
	if m.tombstoneBlocksErr != nil {
		return m.tombstoneBlocksErr
	}
	return m.Manifest.ReplaceBlocks(ctx, newBlock, tombstoneIDs)
}

func (m *mockManifest) DeleteTombstoned(ctx context.Context, before time.Time) ([]*types.Block, error) {
	if m.deleteTombstonedErr != nil {
		return nil, m.deleteTombstonedErr
	}
	return m.Manifest.DeleteTombstoned(ctx, before)
}

func (m *mockManifest) GetNamespaceRowCount(ctx context.Context, ns string) (int64, error) {
	if m.getRowCountErr != nil {
		return 0, m.getRowCountErr
	}
	return m.Manifest.GetNamespaceRowCount(ctx, ns)
}
func (m *mockManifest) NamespaceHeads(ctx context.Context) (map[string]int64, error) {
	names, err := m.ListNamespaces(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, ns := range names {
		n, err := m.GetNamespaceRowCount(ctx, ns)
		if err != nil {
			return nil, err
		}
		out[ns] = n
	}
	return out, nil
}

func (m *mockManifest) UpsertProfile(ctx context.Context, ns string, json string) error {
	if m.upsertProfileErr != nil {
		return m.upsertProfileErr
	}
	return m.Manifest.UpsertProfile(ctx, ns, json)
}

// ---------------------------------------------------------------------------
// mock tier storage (for error injection)
// ---------------------------------------------------------------------------

type mockTierStorage struct {
	mu        sync.Mutex
	sizeCalls int // metadata calls planning made (PERF-6 pins zero for recorded sizes)
	files     map[string][]byte
	readErr   error
	writeErr  error
	deleteErr error
}

func newMockTierStorage() *mockTierStorage {
	return &mockTierStorage{files: make(map[string][]byte)}
}

func (m *mockTierStorage) Write(_ context.Context, path string, data io.Reader) (int64, error) {
	if m.writeErr != nil {
		return 0, m.writeErr
	}
	// Read OUTSIDE the lock — real tiers (local file, S3 uploader) don't hold a
	// shared lock across I/O, and the streaming compactor now reads source
	// blocks from this same tier concurrently with this write. Holding the mutex
	// across io.ReadAll would deadlock against a concurrent Read.
	b, err := io.ReadAll(data)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	m.files[path] = b
	m.mu.Unlock()
	return int64(len(b)), nil
}

func (m *mockTierStorage) Read(_ context.Context, path string) (io.ReadCloser, error) {
	if m.readErr != nil {
		return nil, m.readErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[path]
	if !ok {
		return nil, fmt.Errorf("not found: %s", path)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *mockTierStorage) Delete(_ context.Context, path string) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, path)
	return nil
}

func (m *mockTierStorage) Exists(_ context.Context, path string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.files[path]
	return ok, nil
}

func (m *mockTierStorage) Size(_ context.Context, path string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sizeCalls++
	b, ok := m.files[path]
	if !ok {
		return 0, fmt.Errorf("not found: %s", path)
	}
	return int64(len(b)), nil
}

// ---------------------------------------------------------------------------
// DefaultConfig tests
// ---------------------------------------------------------------------------

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.MaxRowsPerFile != 500_000 {
		t.Errorf("expected MaxRowsPerFile 500000, got %d", cfg.MaxRowsPerFile)
	}
	if cfg.MinBlocksToCompact != 5 {
		t.Errorf("expected MinBlocksToCompact 5, got %d", cfg.MinBlocksToCompact)
	}
	if cfg.MaxBlockAge != 1*time.Hour {
		t.Errorf("expected MaxBlockAge 1h, got %v", cfg.MaxBlockAge)
	}
	if cfg.TombstoneTTL != 60*time.Second {
		t.Errorf("expected TombstoneTTL 60s, got %v", cfg.TombstoneTTL)
	}
	if cfg.OffloadToS3 {
		t.Error("expected OffloadToS3 false")
	}
}

// ---------------------------------------------------------------------------
// Compact: skip when not enough blocks
// ---------------------------------------------------------------------------

func TestCompact_SkipNotEnoughBlocks(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 3

	// Write only 2 blocks — should skip.
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"a": "1"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"a": "2"}}, 1)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// Both original blocks should still be active (no merge happened).
	blocks, _ := m.ListBlocks(ctx, "ns1")
	if len(blocks) != 2 {
		t.Errorf("expected 2 blocks, got %d", len(blocks))
	}
}

// ---------------------------------------------------------------------------
// Compact: basic merge
// ---------------------------------------------------------------------------

func TestCompact_BasicMerge(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0 // immediate cleanup

	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"x": "a"}, {"x": "b"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"x": "c"}, {"x": "d"}}, 2)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"x": "e"}}, 4)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// After compaction: one merged block.
	blocks, _ := m.ListBlocks(ctx, "ns1")
	if len(blocks) != 1 {
		t.Errorf("expected 1 block after merge, got %d", len(blocks))
	}
	if blocks[0].RowCount != 5 {
		t.Errorf("expected 5 rows, got %d", blocks[0].RowCount)
	}
	if blocks[0].RowStart != 0 || blocks[0].RowEnd != 4 {
		t.Errorf("expected [0,4], got [%d,%d]", blocks[0].RowStart, blocks[0].RowEnd)
	}

	// Verify data integrity — read back the merged block.
	r := parquet.NewReader()
	rc, _ := ls.Read(ctx, blocks[0].Path)
	data, _ := io.ReadAll(rc)
	rc.Close()
	records, err := r.ReadBlock(data, 0, 100)
	if err != nil {
		t.Fatalf("read merged block: %v", err)
	}
	if len(records) != 5 {
		t.Fatalf("expected 5 records, got %d", len(records))
	}
	if records[0]["x"] != "a" || records[4]["x"] != "e" {
		t.Errorf("data mismatch: first=%v last=%v", records[0]["x"], records[4]["x"])
	}
}

// ---------------------------------------------------------------------------
// Compact: sparse columns across blocks
// ---------------------------------------------------------------------------

func TestCompact_SparseColumns(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	// Block 1 has {name, age}, block 2 has {name, email}.
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{
		{"name": "alice", "age": int64(30)},
	}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{
		{"name": "bob", "email": "bob@test.com"},
	}, 1)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	blocks, _ := m.ListBlocks(ctx, "ns1")
	if len(blocks) != 1 {
		t.Fatalf("expected 1 block, got %d", len(blocks))
	}

	// Read and verify union schema is preserved.
	r := parquet.NewReader()
	rc, _ := ls.Read(ctx, blocks[0].Path)
	data, _ := io.ReadAll(rc)
	rc.Close()

	records, _ := r.ReadBlock(data, 0, 100)
	if len(records) != 2 {
		t.Fatalf("expected 2 records, got %d", len(records))
	}

	// alice should have name + age but no email.
	if records[0]["name"] != "alice" || records[0]["age"] != int64(30) {
		t.Errorf("alice mismatch: %v", records[0])
	}
	if _, has := records[0]["email"]; has {
		t.Error("alice should not have email")
	}

	// bob should have name + email but no age.
	if records[1]["name"] != "bob" || records[1]["email"] != "bob@test.com" {
		t.Errorf("bob mismatch: %v", records[1])
	}
	if _, has := records[1]["age"]; has {
		t.Error("bob should not have age")
	}

	// Schema should have all 3 columns.
	schema, _ := r.ReadSchema(data)
	if len(schema) != 3 {
		t.Errorf("expected 3 columns in union schema, got %d", len(schema))
	}
}

// ---------------------------------------------------------------------------
// Compact: age-based trigger
// ---------------------------------------------------------------------------

func TestCompact_AgeTriggered(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 100 // high threshold — would normally skip
	cfg.MaxBlockAge = 1 * time.Millisecond
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	// Write 2 blocks, then sleep so they age past MaxBlockAge.
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "2"}}, 1)
	time.Sleep(5 * time.Millisecond)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	blocks, _ := m.ListBlocks(ctx, "ns1")
	if len(blocks) != 1 {
		t.Errorf("expected 1 block (age-triggered merge), got %d", len(blocks))
	}
}

// ---------------------------------------------------------------------------
// Compact: MaxBlockAge zero disables age check
// ---------------------------------------------------------------------------

func TestCompact_AgeDisabledWhenZero(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 100
	cfg.MaxBlockAge = 0 // disabled
	cfg.MaxRowsPerFile = 100

	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// Should not have merged — age check disabled and not enough blocks.
	blocks, _ := m.ListBlocks(ctx, "ns1")
	if len(blocks) != 2 {
		t.Errorf("expected 2 blocks (no merge), got %d", len(blocks))
	}
}

// ---------------------------------------------------------------------------
// planMerge: respects MaxRowsPerFile
// ---------------------------------------------------------------------------

// inRow gives the blocks positions, one after the other.
func inRow(blocks ...*types.Block) []*types.Block {
	next := int64(0)
	for _, b := range blocks {
		b.RowStart, b.RowEnd = next, next+int64(b.RowCount)-1
		next = b.RowEnd + 1
	}

	return blocks
}

func TestPlanMerge_SplitsIntoBatches(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxRowsPerFile = 5

	c := &Compactor{config: cfg}

	blocks := inRow(
		&types.Block{ID: "1", RowCount: 2},
		&types.Block{ID: "2", RowCount: 2},
		&types.Block{ID: "3", RowCount: 2},
		&types.Block{ID: "4", RowCount: 2},
	)

	batches := c.planMerge(context.Background(), blocks)
	// 2+2=4 fits in 5, next 2+2=4 fits in 5 → 2 batches.
	if len(batches) != 2 {
		t.Errorf("expected 2 batches, got %d", len(batches))
	}
	for i, batch := range batches {
		if len(batch) != 2 {
			t.Errorf("batch %d: expected 2 blocks, got %d", i, len(batch))
		}
	}
}

func TestPlanMerge_SkipsMaxSizeBlocks(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxRowsPerFile = 10

	c := &Compactor{config: cfg}

	blocks := inRow(
		&types.Block{ID: "1", RowCount: 3},
		&types.Block{ID: "2", RowCount: 10}, // at max — triggers flush, then skipped
		&types.Block{ID: "3", RowCount: 3},
		&types.Block{ID: "4", RowCount: 3},
	)

	batches := c.planMerge(context.Background(), blocks)
	// Block 1 (3 rows) starts current. Block 2 (10 rows) triggers flush of current=[1]
	// which is single block → dropped. Block 2 is then skipped (at max).
	// Blocks 3+4 form a new batch (3+3=6 ≤ 10).
	if len(batches) != 1 {
		t.Fatalf("expected 1 batch, got %d", len(batches))
	}
	if len(batches[0]) != 2 {
		t.Errorf("expected 2 blocks in batch (3+4), got %d", len(batches[0]))
	}
}

func TestPlanMerge_SingleBlockNotBatched(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxRowsPerFile = 5

	c := &Compactor{config: cfg}

	blocks := inRow(
		&types.Block{ID: "1", RowCount: 4},
		&types.Block{ID: "2", RowCount: 4},
	)

	batches := c.planMerge(context.Background(), blocks)
	// 4 fits, then 4+4=8 > 5 → first batch has only 1 block → skipped (len > 1 required).
	// Second "batch" is also 1 block → skipped.
	// So no batches.
	if len(batches) != 0 {
		t.Errorf("expected 0 batches (single blocks can't merge), got %d", len(batches))
	}
}

func TestPlanMerge_EmptyInput(t *testing.T) {
	c := &Compactor{config: DefaultConfig()}
	batches := c.planMerge(context.Background(), nil)
	if len(batches) != 0 {
		t.Errorf("expected 0 batches, got %d", len(batches))
	}
}

// ---------------------------------------------------------------------------
// Compact: empty namespace
// ---------------------------------------------------------------------------

func TestCompact_EmptyNamespace(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	c := newCompactor(m, ls, DefaultConfig())
	if err := c.Compact(ctx, "empty"); err != nil {
		t.Fatalf("compact empty: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Compact: S3 offload
// ---------------------------------------------------------------------------

func TestCompact_OffloadToS3(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	s3 := newMockTierStorage()
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0
	cfg.OffloadToS3 = true

	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	c := NewCompactor(m, ls, s3, cache.NewLRU(100, 5*time.Minute), testIDGen, cfg, testLogger())
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	blocks, _ := m.ListBlocks(ctx, "ns1")
	if len(blocks) != 1 {
		t.Fatalf("expected 1 block, got %d", len(blocks))
	}
	if blocks[0].Tier != types.TierS3 {
		t.Errorf("expected S3 tier, got %s", blocks[0].Tier)
	}

	// Verify the data was written to mock S3.
	s3.mu.Lock()
	if len(s3.files) != 1 {
		t.Errorf("expected 1 file in S3, got %d", len(s3.files))
	}
	s3.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Compact: multiple batches due to MaxRowsPerFile
// ---------------------------------------------------------------------------

func TestCompact_MultipleBatches(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 3
	cfg.TombstoneTTL = 0

	// 5 blocks × 1 row each, max 3 rows/file → 2 batches: [3 blocks], [2 blocks].
	for i := 0; i < 5; i++ {
		writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"i": int64(i)}}, int64(i))
	}

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	blocks, _ := m.ListBlocks(ctx, "ns1")
	if len(blocks) != 2 {
		t.Errorf("expected 2 compacted blocks, got %d", len(blocks))
	}

	totalRows := 0
	for _, b := range blocks {
		totalRows += b.RowCount
	}
	if totalRows != 5 {
		t.Errorf("expected 5 total rows, got %d", totalRows)
	}
}

// ---------------------------------------------------------------------------
// cleanup: tombstone expiry and file deletion
// ---------------------------------------------------------------------------

func TestCleanup_DeletesTombstonedBlocks(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0 // immediate cleanup

	b1 := writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	b2 := writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	// Verify source files exist before compaction.
	exists1, _ := ls.Exists(ctx, b1.Path)
	exists2, _ := ls.Exists(ctx, b2.Path)
	if !exists1 || !exists2 {
		t.Fatal("source blocks should exist before compaction")
	}

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// Original block files should have been deleted.
	exists1, _ = ls.Exists(ctx, b1.Path)
	exists2, _ = ls.Exists(ctx, b2.Path)
	if exists1 || exists2 {
		t.Error("tombstoned block files should be deleted after cleanup")
	}
}

func TestCleanup_RespectsNonZeroTTL(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 1 * time.Hour // blocks should NOT be cleaned up

	b1 := writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// Original files should still exist (TTL not expired).
	exists, _ := ls.Exists(ctx, b1.Path)
	if !exists {
		t.Error("tombstoned block files should still exist (TTL not expired)")
	}
}

// ---------------------------------------------------------------------------
// Compact: profile is computed after merge
// ---------------------------------------------------------------------------

func TestCompact_ProfileComputed(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	writeBlock(t, ctx, m, ls, "ns1", []types.Record{
		{"name": "alice", "score": 90.5},
		{"name": "bob", "score": 85.0},
	}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{
		{"name": "carol", "score": 95.0},
	}, 2)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	profileJSON, updatedAt, err := m.GetProfile(ctx, "ns1")
	if err != nil {
		t.Fatalf("get profile: %v", err)
	}
	if profileJSON == "" {
		t.Fatal("expected profile to be computed")
	}
	if updatedAt.IsZero() {
		t.Error("expected non-zero updated_at")
	}
}

// ---------------------------------------------------------------------------
// readBlockData: reads from S3 tier
// ---------------------------------------------------------------------------

func TestReadBlockData_S3Tier(t *testing.T) {
	m := testManifest(t)
	s3 := newMockTierStorage()
	local := newMockTierStorage()
	ctx := context.Background()

	// Write data to the mock S3.
	w := parquet.NewWriter()
	data, _ := w.WriteBlock([]types.Record{{"k": "v"}})
	s3.Write(ctx, "ns/test.parquet", bytes.NewReader(data))

	block := &types.Block{
		ID:   "b1",
		Tier: types.TierS3,
		Path: "ns/test.parquet",
	}

	c := NewCompactor(m, local, s3, cache.NewLRU(10, time.Minute), testIDGen, DefaultConfig(), testLogger())

	got, err := c.readBlockData(ctx, block)
	if err != nil {
		t.Fatalf("readBlockData: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Error("data mismatch from S3")
	}
}

func TestReadBlockData_UsesCache(t *testing.T) {
	m := testManifest(t)
	local := newMockTierStorage()
	ctx := context.Background()

	lru := cache.NewLRU(10, time.Minute)
	lru.Put("cached/path.parquet", []byte("cached-data"))

	block := &types.Block{
		ID:   "b1",
		Tier: types.TierLocal,
		Path: "cached/path.parquet",
	}

	c := NewCompactor(m, local, nil, lru, testIDGen, DefaultConfig(), testLogger())

	got, err := c.readBlockData(ctx, block)
	if err != nil {
		t.Fatalf("readBlockData: %v", err)
	}
	if string(got) != "cached-data" {
		t.Errorf("expected cached data, got %s", got)
	}
}

func TestReadBlockData_ReadError(t *testing.T) {
	m := testManifest(t)
	local := newMockTierStorage()
	local.readErr = fmt.Errorf("disk failure")
	ctx := context.Background()

	block := &types.Block{
		ID:   "b1",
		Tier: types.TierLocal,
		Path: "missing.parquet",
	}

	c := NewCompactor(m, local, nil, cache.NewLRU(10, time.Minute), testIDGen, DefaultConfig(), testLogger())

	_, err := c.readBlockData(ctx, block)
	if err == nil {
		t.Fatal("expected error")
	}
}

// ---------------------------------------------------------------------------
// Compact: write error during merge
// ---------------------------------------------------------------------------

func TestCompact_WriteError(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	s3 := newMockTierStorage()
	s3.writeErr = fmt.Errorf("s3 unavailable")
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.OffloadToS3 = true

	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	c := NewCompactor(m, ls, s3, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())
	err := c.Compact(ctx, "ns1")
	if err == nil {
		t.Fatal("expected error from S3 write failure")
	}
}

// ---------------------------------------------------------------------------
// Compact: delete file error during cleanup is non-fatal
// ---------------------------------------------------------------------------

func TestCleanup_DeleteFileError_NonFatal(t *testing.T) {
	m := testManifest(t)
	ctx := context.Background()

	// Use mock local that fails on delete — cleanup should warn, not fail.
	local := newMockTierStorage()
	w := parquet.NewWriter()

	data1, _ := w.WriteBlock([]types.Record{{"k": "1"}})
	data2, _ := w.WriteBlock([]types.Record{{"k": "2"}})
	local.Write(ctx, "ns1/b1.parquet", bytes.NewReader(data1))
	local.Write(ctx, "ns1/b2.parquet", bytes.NewReader(data2))

	m.InsertBlock(ctx, &types.Block{
		ID: "b1", Namespace: "ns1", Tier: types.TierLocal, Path: "ns1/b1.parquet",
		RowStart: 0, RowEnd: 0, RowCount: 1, Status: types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	})
	m.InsertBlock(ctx, &types.Block{
		ID: "b2", Namespace: "ns1", Tier: types.TierLocal, Path: "ns1/b2.parquet",
		RowStart: 1, RowEnd: 1, RowCount: 1, Status: types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	})

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	c := NewCompactor(m, local, nil, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())

	// Set delete error AFTER blocks are written but compaction will try to clean them up.
	local.deleteErr = fmt.Errorf("permission denied")

	err := c.Compact(ctx, "ns1")
	// Should succeed — delete errors during cleanup are logged as warnings.
	if err != nil {
		t.Fatalf("compact should succeed despite delete errors: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Compact: list blocks error
// ---------------------------------------------------------------------------

func TestCompact_ListBlocksError(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	c := newCompactor(m, ls, DefaultConfig())

	// Close the manifest to cause errors.
	m.Close()

	err := c.Compact(ctx, "ns1")
	if err == nil {
		t.Fatal("expected error from closed manifest")
	}
}

// ---------------------------------------------------------------------------
// Compact: readBlock integration
// ---------------------------------------------------------------------------

func TestReadBlock(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	block := writeBlock(t, ctx, m, ls, "ns1", []types.Record{
		{"name": "alice", "age": int64(30)},
		{"name": "bob", "age": int64(25)},
	}, 0)

	c := newCompactor(m, ls, DefaultConfig())
	records, err := c.readBlock(ctx, block)
	if err != nil {
		t.Fatalf("readBlock: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("expected 2 records, got %d", len(records))
	}
	if records[0]["name"] != "alice" {
		t.Errorf("expected alice, got %v", records[0]["name"])
	}
}

// ---------------------------------------------------------------------------
// Compact: data integrity across multiple types
// ---------------------------------------------------------------------------

func TestCompact_MixedTypes(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	writeBlock(t, ctx, m, ls, "ns1", []types.Record{
		{"name": "alice", "age": int64(30), "score": 95.5, "active": true},
	}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{
		{"name": "bob", "age": int64(25), "score": 87.3, "active": false},
	}, 1)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	blocks, _ := m.ListBlocks(ctx, "ns1")
	r := parquet.NewReader()
	rc, _ := ls.Read(ctx, blocks[0].Path)
	data, _ := io.ReadAll(rc)
	rc.Close()

	records, _ := r.ReadBlock(data, 0, 100)
	if records[0]["age"] != int64(30) {
		t.Errorf("expected int64(30), got %v (%T)", records[0]["age"], records[0]["age"])
	}
	if records[1]["score"] != 87.3 {
		t.Errorf("expected 87.3, got %v", records[1]["score"])
	}
	if records[0]["active"] != true {
		t.Errorf("expected true, got %v", records[0]["active"])
	}
}

// ---------------------------------------------------------------------------
// NewCompactor
// ---------------------------------------------------------------------------

func TestNewCompactor(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	cfg := DefaultConfig()

	c := NewCompactor(m, ls, nil, cache.NewLRU(10, time.Minute), testIDGen, cfg, testLogger())
	if c == nil {
		t.Fatal("expected non-nil compactor")
	}
	if c.s3 != nil {
		t.Error("expected nil s3 tier")
	}
}

// ---------------------------------------------------------------------------
// Compact: single block namespaces are left alone
// ---------------------------------------------------------------------------

func TestCompact_SingleBlock(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2

	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "1"}}, 0)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	blocks, _ := m.ListBlocks(ctx, "ns1")
	if len(blocks) != 1 {
		t.Errorf("single block should not be merged, got %d blocks", len(blocks))
	}
}

// ---------------------------------------------------------------------------
// Compact: blocks already at max size are skipped in merge
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// planMerge: respects maxBlocksPerBatch cap
// ---------------------------------------------------------------------------

func TestPlanMerge_CapsBlocksPerBatch(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxRowsPerFile = 1_000_000 // very high — won't limit

	c := &Compactor{config: cfg}

	// Create 250 blocks — should be split into batches of maxBlocksPerBatch.
	blocks := make([]*types.Block, 250)
	for i := range blocks {
		blocks[i] = &types.Block{ID: fmt.Sprintf("b%d", i), RowCount: 1}
	}
	inRow(blocks...)

	batches := c.planMerge(context.Background(), blocks)
	if len(batches) != 3 { // 100 + 100 + 50
		t.Errorf("expected 3 batches, got %d", len(batches))
	}
	if len(batches[0]) != maxBlocksPerBatch {
		t.Errorf("first batch: expected %d blocks, got %d", maxBlocksPerBatch, len(batches[0]))
	}
	if len(batches[1]) != maxBlocksPerBatch {
		t.Errorf("second batch: expected %d blocks, got %d", maxBlocksPerBatch, len(batches[1]))
	}
	if len(batches[2]) != 50 {
		t.Errorf("third batch: expected 50 blocks, got %d", len(batches[2]))
	}
}

// ---------------------------------------------------------------------------
// mergeBatch error paths
// ---------------------------------------------------------------------------

func TestMergeBatch_InsertBlockError(t *testing.T) {
	realM := testManifest(t)
	mm := &mockManifest{Manifest: realM, insertBlockErr: fmt.Errorf("insert failed")}
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	writeBlock(t, ctx, realM, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, realM, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	c := NewCompactor(mm, ls, nil, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())
	err := c.Compact(ctx, "ns1")
	if err == nil {
		t.Fatal("expected insert block error")
	}
}

func TestMergeBatch_TombstoneError(t *testing.T) {
	realM := testManifest(t)
	mm := &mockManifest{Manifest: realM, tombstoneBlocksErr: fmt.Errorf("tombstone failed")}
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100

	writeBlock(t, ctx, realM, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, realM, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	c := NewCompactor(mm, ls, nil, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())
	err := c.Compact(ctx, "ns1")
	if err == nil {
		t.Fatal("expected tombstone error")
	}
}

// ---------------------------------------------------------------------------
// cleanup error paths
// ---------------------------------------------------------------------------

func TestCleanup_DeleteTombstonedError(t *testing.T) {
	realM := testManifest(t)
	mm := &mockManifest{Manifest: realM, deleteTombstonedErr: fmt.Errorf("db error")}
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	writeBlock(t, ctx, realM, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, realM, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	c := NewCompactor(mm, ls, nil, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())
	err := c.Compact(ctx, "ns1")
	if err == nil {
		t.Fatal("expected deleteTombstoned error")
	}
}

// ---------------------------------------------------------------------------
// updateProfileFromBlock error paths
// ---------------------------------------------------------------------------

func TestCompact_ProfileRowCountError_NonFatal(t *testing.T) {
	realM := testManifest(t)
	mm := &mockManifest{Manifest: realM, getRowCountErr: fmt.Errorf("row count error")}
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	writeBlock(t, ctx, realM, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, realM, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	c := NewCompactor(mm, ls, nil, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())
	// Should succeed — profile errors are non-fatal.
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact should succeed despite profile row count error: %v", err)
	}
}

func TestCompact_ProfileUpsertError_NonFatal(t *testing.T) {
	realM := testManifest(t)
	mm := &mockManifest{Manifest: realM, upsertProfileErr: fmt.Errorf("upsert error")}
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	writeBlock(t, ctx, realM, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, realM, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	c := NewCompactor(mm, ls, nil, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact should succeed despite profile upsert error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// readBlockData error: io.ReadAll failure
// ---------------------------------------------------------------------------

type failingReadCloser struct{}

func (f *failingReadCloser) Read(p []byte) (int, error) { return 0, fmt.Errorf("read failure") }
func (f *failingReadCloser) Close() error               { return nil }

type failReadTierStorage struct {
	mockTierStorage
}

func (f *failReadTierStorage) Read(_ context.Context, _ string) (io.ReadCloser, error) {
	return &failingReadCloser{}, nil
}

func TestReadBlockData_ReadAllError(t *testing.T) {
	m := testManifest(t)
	local := &failReadTierStorage{}
	ctx := context.Background()

	block := &types.Block{
		ID:   "b1",
		Tier: types.TierLocal,
		Path: "some/path.parquet",
	}

	c := NewCompactor(m, local, nil, cache.NewLRU(10, time.Minute), testIDGen, DefaultConfig(), testLogger())
	_, err := c.readBlockData(ctx, block)
	if err == nil {
		t.Fatal("expected read error")
	}
}

// ---------------------------------------------------------------------------
// readBlock error propagation
// ---------------------------------------------------------------------------

func TestReadBlock_Error(t *testing.T) {
	m := testManifest(t)
	local := newMockTierStorage()
	local.readErr = fmt.Errorf("storage error")
	ctx := context.Background()

	block := &types.Block{
		ID:   "b1",
		Tier: types.TierLocal,
		Path: "missing.parquet",
	}

	c := NewCompactor(m, local, nil, cache.NewLRU(10, time.Minute), testIDGen, DefaultConfig(), testLogger())
	_, err := c.readBlock(ctx, block)
	if err == nil {
		t.Fatal("expected error")
	}
}

// ---------------------------------------------------------------------------
// cleanup: S3 tier block deletion
// ---------------------------------------------------------------------------

func TestCleanup_S3BlockDeletion(t *testing.T) {
	m := testManifest(t)
	local := newMockTierStorage()
	s3 := newMockTierStorage()
	ctx := context.Background()

	w := parquet.NewWriter()

	// Write blocks to different tiers.
	data1, _ := w.WriteBlock([]types.Record{{"k": "1"}})
	data2, _ := w.WriteBlock([]types.Record{{"k": "2"}})
	local.Write(ctx, "ns1/local.parquet", bytes.NewReader(data1))
	s3.Write(ctx, "ns1/s3.parquet", bytes.NewReader(data2))

	m.InsertBlock(ctx, &types.Block{
		ID: "local-b", Namespace: "ns1", Tier: types.TierLocal, Path: "ns1/local.parquet",
		RowStart: 0, RowEnd: 0, RowCount: 1, Status: types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	})
	m.InsertBlock(ctx, &types.Block{
		ID: "s3-b", Namespace: "ns1", Tier: types.TierS3, Path: "ns1/s3.parquet",
		RowStart: 1, RowEnd: 1, RowCount: 1, Status: types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	})

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	c := NewCompactor(m, local, s3, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// Original files should be deleted from their respective tiers.
	s3.mu.Lock()
	_, s3Exists := s3.files["ns1/s3.parquet"]
	s3.mu.Unlock()
	if s3Exists {
		t.Error("S3 block should be deleted after cleanup")
	}

	local.mu.Lock()
	_, localExists := local.files["ns1/local.parquet"]
	local.mu.Unlock()
	if localExists {
		t.Error("local block should be deleted after cleanup")
	}
}

// ---------------------------------------------------------------------------
// mergeBatch: read block error during streaming phase
// ---------------------------------------------------------------------------

func TestMergeBatch_ReadBlockErrorDuringStreaming(t *testing.T) {
	realM := testManifest(t)
	ctx := context.Background()

	// Use mock local that works for first block but fails on second.
	local := newMockTierStorage()

	w := parquet.NewWriter()
	data1, _ := w.WriteBlock([]types.Record{{"k": "1"}})
	local.Write(ctx, "ns1/b1.parquet", bytes.NewReader(data1))

	// Register two blocks but only write data for one.
	realM.InsertBlock(ctx, &types.Block{
		ID: "b1", Namespace: "ns1", Tier: types.TierLocal, Path: "ns1/b1.parquet",
		RowStart: 0, RowEnd: 0, RowCount: 1, Status: types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	})
	realM.InsertBlock(ctx, &types.Block{
		ID: "b2", Namespace: "ns1", Tier: types.TierLocal, Path: "ns1/b2-missing.parquet",
		RowStart: 1, RowEnd: 1, RowCount: 1, Status: types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	})

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100

	c := NewCompactor(realM, local, nil, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())
	err := c.Compact(ctx, "ns1")
	if err == nil {
		t.Fatal("expected error from missing block during streaming")
	}
}

// ---------------------------------------------------------------------------
// updateProfileFromSample: empty sample is a no-op
// ---------------------------------------------------------------------------

func TestUpdateProfileFromSample_EmptySample(t *testing.T) {
	m := testManifest(t)
	ctx := context.Background()

	c := NewCompactor(m, nil, nil, cache.NewLRU(10, time.Minute), testIDGen, DefaultConfig(), testLogger())
	// No sample → returns early, no profile written, no panic.
	c.updateProfileFromSample(ctx, "ns1", []types.ColumnInfo{{Name: "k", Type: types.ColumnTypeString, Nullable: true}}, nil, 0)

	if profileJSON, _, _ := m.GetProfile(ctx, "ns1"); profileJSON != "" {
		t.Error("no profile should be written for an empty sample")
	}
}

// ---------------------------------------------------------------------------
// updateProfileFromSample: row-count error falls back to the merged row count
// ---------------------------------------------------------------------------

func TestUpdateProfileFromSample_RowCountFallback(t *testing.T) {
	realM := testManifest(t)
	ctx := context.Background()

	schema := []types.ColumnInfo{{Name: "k", Type: types.ColumnTypeString, Nullable: true}}
	sample := []types.Record{{"k": "v"}}

	// GetNamespaceRowCount fails → profile still saved using the fallback count.
	mm := &mockManifest{Manifest: realM, getRowCountErr: fmt.Errorf("row count err")}
	c := NewCompactor(mm, nil, nil, cache.NewLRU(10, time.Minute), testIDGen, DefaultConfig(), testLogger())
	c.updateProfileFromSample(ctx, "ns1", schema, sample, 1)

	profileJSON, _, _ := realM.GetProfile(ctx, "ns1")
	if profileJSON == "" {
		t.Error("profile should be saved even with row count error (using fallback)")
	}
}

// ---------------------------------------------------------------------------
// updateProfileFromSample: upsert error is logged, not fatal
// ---------------------------------------------------------------------------

func TestUpdateProfileFromSample_UpsertError(t *testing.T) {
	realM := testManifest(t)
	mm := &mockManifest{Manifest: realM, upsertProfileErr: fmt.Errorf("upsert failed")}
	ctx := context.Background()

	schema := []types.ColumnInfo{{Name: "k", Type: types.ColumnTypeString, Nullable: true}}
	sample := []types.Record{{"k": "v"}}

	c := NewCompactor(mm, nil, nil, cache.NewLRU(10, time.Minute), testIDGen, DefaultConfig(), testLogger())
	// Should not panic — just logs a warning.
	c.updateProfileFromSample(ctx, "ns1", schema, sample, 1)
}

// ---------------------------------------------------------------------------
// mergeBatch: empty records in a block (records == 0)
// ---------------------------------------------------------------------------

func TestCompact_EmptyRecordsBlock(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	// Write a normal block and a block that claims 1 row but has valid data.
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	// Verify merge succeeded.
	blocks, _ := m.ListBlocks(ctx, "ns1")
	if len(blocks) != 1 {
		t.Errorf("expected 1 block, got %d", len(blocks))
	}
}

// ---------------------------------------------------------------------------
// mergeBatch: schema read error on a block during phase 1
// ---------------------------------------------------------------------------

func TestMergeBatch_SchemaReadError(t *testing.T) {
	realM := testManifest(t)
	local := newMockTierStorage()
	ctx := context.Background()

	// Write one valid block and one with corrupt data.
	w := parquet.NewWriter()
	data1, _ := w.WriteBlock([]types.Record{{"k": "1"}})
	local.Write(ctx, "ns1/b1.parquet", bytes.NewReader(data1))
	local.Write(ctx, "ns1/b2.parquet", bytes.NewReader([]byte("corrupt")))

	realM.InsertBlock(ctx, &types.Block{
		ID: "b1", Namespace: "ns1", Tier: types.TierLocal, Path: "ns1/b1.parquet",
		RowStart: 0, RowEnd: 0, RowCount: 1, Status: types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	})
	realM.InsertBlock(ctx, &types.Block{
		ID: "b2", Namespace: "ns1", Tier: types.TierLocal, Path: "ns1/b2.parquet",
		RowStart: 1, RowEnd: 1, RowCount: 1, Status: types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	})

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100

	c := NewCompactor(realM, local, nil, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())
	err := c.Compact(ctx, "ns1")
	if err == nil {
		t.Fatal("expected schema read error")
	}
}

func TestCompact_MaxSizeBlocksSkipped(t *testing.T) {
	m := testManifest(t)
	ls := testLocal(t)
	ctx := context.Background()

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 2
	cfg.TombstoneTTL = 0

	// Block 1 has 2 rows (at max), block 2 has 1 row, block 3 has 1 row.
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "a"}, {"k": "b"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "c"}}, 2)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "d"}}, 3)

	c := newCompactor(m, ls, cfg)
	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	blocks, _ := m.ListBlocks(ctx, "ns1")
	// Block 1 (2 rows, at max) should be untouched. Blocks 2+3 should be merged.
	if len(blocks) != 2 {
		t.Errorf("expected 2 blocks (1 original + 1 merged), got %d", len(blocks))
	}

	totalRows := 0
	for _, b := range blocks {
		totalRows += b.RowCount
	}
	if totalRows != 4 {
		t.Errorf("expected 4 total rows, got %d", totalRows)
	}
}

// ---------------------------------------------------------------------------
// Compact: a stale plan (STAB-ENG-5) — the sources vanish during the merge
// ---------------------------------------------------------------------------

// TestCompact_DiscardsMergeWhenSourcesVanishMidMerge: a merge planned against
// three blocks runs for as long as the blocks are big; if a namespace delete
// or a truncate removes a source before the commit, the merged block must
// NOT land — it would bring the removed rows back — and the pass is not a
// failure. The beforeCommit seam is that window.
func TestCompact_DiscardsMergeWhenSourcesVanishMidMerge(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 100
	cfg.TombstoneTTL = 0

	setup := func(t *testing.T) (*manifest.SQLiteManifest, *Compactor) {
		m := testManifest(t)
		ls := testLocal(t)
		writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"x": "a"}, {"x": "b"}}, 0)
		writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"x": "c"}, {"x": "d"}}, 2)
		writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"x": "e"}}, 4)
		return m, newCompactor(m, ls, cfg)
	}

	t.Run("namespace deleted during the merge", func(t *testing.T) {
		m, c := setup(t)
		c.beforeCommit = func() {
			if _, err := m.DeleteNamespace(ctx, "ns1"); err != nil {
				t.Errorf("delete namespace mid-merge: %v", err)
			}
		}

		if err := c.Compact(ctx, "ns1"); err != nil {
			t.Fatalf("a stale plan is not a failed pass: %v", err)
		}

		blocks, _ := m.ListBlocks(ctx, "ns1")
		if len(blocks) != 0 {
			t.Fatalf("the deleted namespace came back with %d block(s): the merged block was committed over the delete", len(blocks))
		}
		if n, _ := m.GetNamespaceRowCount(ctx, "ns1"); n != 0 {
			t.Fatalf("row count after delete + stale commit = %d, want 0", n)
		}
	})

	t.Run("a source truncated away during the merge", func(t *testing.T) {
		m, c := setup(t)
		c.beforeCommit = func() {
			// What a truncate to fork 4 does to the manifest: the block past
			// the fork is gone.
			blocks, _ := m.ListBlocks(ctx, "ns1")
			if err := m.TombstoneBlocks(ctx, []string{blocks[len(blocks)-1].ID}); err != nil {
				t.Errorf("tombstone last source mid-merge: %v", err)
			}
		}

		if err := c.Compact(ctx, "ns1"); err != nil {
			t.Fatalf("a stale plan is not a failed pass: %v", err)
		}

		blocks, _ := m.ListBlocks(ctx, "ns1")
		if len(blocks) != 2 || blocks[0].RowStart != 0 || blocks[1].RowEnd != 3 {
			t.Fatalf("after the truncate the two surviving sources must be the whole namespace, no merged block: %+v", blocks)
		}
		if n, _ := m.GetNamespaceRowCount(ctx, "ns1"); n != 4 {
			t.Fatalf("row count = %d, want 4 (rows 0-3); the truncated row 4 came back", n)
		}
	})
}

// ---------------------------------------------------------------------------
// Compact: S3 objects that a delete left behind (ENG-8)
// ---------------------------------------------------------------------------

// reported keeps what the compactor hands to OnTierDeleteFailed.
func reported(c *Compactor) map[string][]string {
	got := map[string][]string{}
	c.OnTierDeleteFailed(func(namespace string, paths []string) {
		got[namespace] = append(got[namespace], paths...)
	})
	return got
}

// The cleanup runs for every namespace, so each S3 path goes out with its own
// one. A local file that stays is logged only.
func TestCleanup_ReportsTheS3ObjectsThatStay(t *testing.T) {
	m, s3, local := testManifest(t), newMockTierStorage(), newMockTierStorage()
	ctx := context.Background()
	var ids []string
	for _, b := range []types.Block{
		{ID: "a1", Namespace: "a", Tier: types.TierS3}, {ID: "a2", Namespace: "a", Tier: types.TierS3, RowStart: 1, RowEnd: 1},
		{ID: "b1", Namespace: "b", Tier: types.TierS3}, {ID: "c1", Namespace: "c", Tier: types.TierLocal},
	} {
		b.Path, b.RowCount, b.Status, b.CreatedAt = b.Namespace+"/"+b.ID, 1, types.BlockStatusActive, time.Now().UTC()
		if err := m.InsertBlock(ctx, &b); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, b.ID)
	}
	if err := m.TombstoneBlocks(ctx, ids); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.TombstoneTTL = -time.Minute
	c := NewCompactor(m, local, s3, nil, testIDGen, cfg, testLogger())
	got := reported(c)
	s3.deleteErr, local.deleteErr = errors.New("refused"), errors.New("refused")
	if err := c.cleanup(ctx); err != nil {
		t.Fatal(err)
	}

	slices.Sort(got["a"])
	want := map[string][]string{"a": {"a/a1", "a/a2"}, "b": {"b/b1"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reported %v, want %v", got, want)
	}
}

// A merged block that is in S3 and is not committed is reported too when its
// delete fails. Without a listener the pass still ends well.
func TestCompact_ReportsADiscardedMergeThatStays(t *testing.T) {
	for _, listens := range []bool{true, false} {
		m, ls, s3 := testManifest(t), testLocal(t), newMockTierStorage()
		ctx := context.Background()
		cfg := DefaultConfig()
		cfg.MinBlocksToCompact, cfg.MaxRowsPerFile, cfg.OffloadToS3 = 2, 100, true
		writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"x": "a"}}, 0)
		writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"x": "b"}}, 1)

		c := NewCompactor(m, ls, s3, nil, testIDGen, cfg, testLogger())
		got := map[string][]string{}
		if listens {
			got = reported(c)
		}
		s3.deleteErr = errors.New("refused")
		c.beforeCommit = func() {
			if _, err := m.DeleteNamespace(ctx, "ns1"); err != nil {
				t.Error(err)
			}
		}
		if err := c.Compact(ctx, "ns1"); err != nil {
			t.Fatal(err)
		}

		if !listens {
			continue
		}
		if len(got["ns1"]) != 1 || s3.files[got["ns1"][0]] == nil {
			t.Fatalf("reported %v, want the one merged object that is still there", got)
		}
	}
}

// A failed upload completes no object, so there is nothing to report.
func TestCompact_DoesNotReportAFailedUpload(t *testing.T) {
	m, ls, s3 := testManifest(t), testLocal(t), newMockTierStorage()
	ctx := context.Background()
	cfg := DefaultConfig()
	cfg.MinBlocksToCompact, cfg.MaxRowsPerFile, cfg.OffloadToS3 = 2, 100, true
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"x": "a"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"x": "b"}}, 1)

	c := NewCompactor(m, ls, s3, nil, testIDGen, cfg, testLogger())
	got := reported(c)
	s3.writeErr, s3.deleteErr = errors.New("down"), errors.New("down")
	if err := c.Compact(ctx, "ns1"); err == nil {
		t.Fatal("want the error of the upload")
	}

	if len(got) != 0 {
		t.Fatalf("reported %v, want nothing", got)
	}
}
