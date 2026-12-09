package compaction

// dm10_test.go covers RFC-0022 D-M10: the file-backed, batched source-block
// read (openBlockFile/resolveBlockSource/BlockBatchReader — see
// compactor.go and pkg/parquet/batch_reader.go) and the byte target on a
// merged file's size (Config.MaxBytesPerFile, planMerge).

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/cache"
	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
)

// writeBlockAsTier is writeBlock (compactor_test.go) for a caller that needs
// to choose the block's TIER directly instead of writeBlock's hardcoded
// TierLocal — for a test that wants an S3-tier source block resolved
// through a SECOND real LocalStorage standing in for S3, so openBlockFile
// takes its real stage/open/cleanup path, not a mock's byte-loading
// fallback.
func writeBlockAsTier(t *testing.T, ctx context.Context, m types.Manifest, storage types.TierStorage, tier types.Tier, ns string, records []types.Record, rowStart int64) *types.Block {
	t.Helper()
	w := parquet.NewWriter()
	data, err := w.WriteBlock(records)
	if err != nil {
		t.Fatalf("write parquet: %v", err)
	}

	id := testIDGen()
	path := fmt.Sprintf("%s/%s.parquet", ns, id)
	if _, err := storage.Write(ctx, path, bytes.NewReader(data)); err != nil {
		t.Fatalf("write to storage: %v", err)
	}

	block := &types.Block{
		ID:        id,
		Namespace: ns,
		Tier:      tier,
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

// ---------------------------------------------------------------------------
// openBlockFile: resident LOCAL vs staged S3
// ---------------------------------------------------------------------------

// TestOpenBlockFile_ResidentLocal: a LOCAL-tier block on a real LocalStorage
// resolves to a real *os.File (the fast path every production member takes).
func TestOpenBlockFile_ResidentLocal(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	ls := testLocal(t)

	block := writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "v"}}, 0)
	c := newCompactor(m, ls, DefaultConfig())

	f, size, cleanup, ok := c.openBlockFile(ctx, block)
	if !ok {
		t.Fatal("expected a resident local file")
	}
	defer cleanup()
	if size <= 0 {
		t.Errorf("expected a positive size, got %d", size)
	}
	if _, err := f.Stat(); err != nil {
		t.Errorf("file should still be open: %v", err)
	}
}

// TestOpenBlockFile_StagesS3ThenCleansUp: an S3-tier block not yet resident
// on c.local is staged to a private temp file (never block.Path itself) and
// opened as a real file; cleanup() removes ONLY the staged temp copy, never
// the source S3 object, and leaves no other file behind.
func TestOpenBlockFile_StagesS3ThenCleansUp(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	local := testLocal(t)
	s3 := testLocal(t) // a second real LocalStorage instance stands in for S3.

	block := writeBlockAsTier(t, ctx, m, s3, types.TierS3, "ns1", []types.Record{{"k": "v"}}, 0)

	c := NewCompactor(m, local, s3, cache.NewLRU(10, time.Minute), testIDGen, DefaultConfig(), testLogger())

	f, size, cleanup, ok := c.openBlockFile(ctx, block)
	if !ok {
		t.Fatal("expected the S3 block to stage and open")
	}
	if size <= 0 {
		t.Errorf("expected a positive size, got %d", size)
	}

	stagePath := compactionStagePath(block.ID)
	if staged, _ := local.Exists(ctx, stagePath); !staged {
		t.Fatal("expected a staged temp file on the local tier while the file is open")
	}

	cleanup()
	_ = f

	if staged, _ := local.Exists(ctx, stagePath); staged {
		t.Error("cleanup should have deleted the staged temp file")
	}
	if sourceStillThere, _ := s3.Exists(ctx, block.Path); !sourceStillThere {
		t.Error("cleanup must never delete the source S3 object")
	}
}

// ---------------------------------------------------------------------------
// Compact: S3 source blocks round-trip through the file-backed staging path
// ---------------------------------------------------------------------------

// TestCompact_S3SourceBlocksFileBackedRoundTrip merges a LOCAL block and an
// S3-tier block (S3 stood in by a second real LocalStorage, so openBlockFile
// takes its REAL stage/open/cleanup path, not a mock's byte-loading
// fallback) and checks: the merged output holds both blocks' rows correctly
// ordered, and no staged temp file is left behind afterward.
func TestCompact_S3SourceBlocksFileBackedRoundTrip(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	local := testLocal(t)
	s3 := testLocal(t)

	writeBlock(t, ctx, m, local, "ns1", []types.Record{
		{"name": "alice", "score": 1.5},
	}, 0)
	s3Block := writeBlockAsTier(t, ctx, m, s3, types.TierS3, "ns1", []types.Record{
		{"name": "bob", "score": 2.5},
	}, 1)

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.TombstoneTTL = 0
	c := NewCompactor(m, local, s3, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())

	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	blocks, err := m.ListBlocks(ctx, "ns1")
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 {
		t.Fatalf("expected 1 merged block, got %d", len(blocks))
	}
	merged := blocks[0]
	if merged.RowCount != 2 {
		t.Fatalf("expected 2 merged rows, got %d", merged.RowCount)
	}

	records := readBackBlock(t, ctx, local, s3, merged)
	if records[0]["name"] != "alice" || records[1]["name"] != "bob" {
		t.Errorf("row order/content wrong: %v", records)
	}

	if staged, _ := local.Exists(ctx, compactionStagePath(s3Block.ID)); staged {
		t.Error("expected the staged temp file to be gone once the merge finished")
	}
}

// readBackBlock reads a block's records off whichever tier owns it (a small
// test helper — production code never needs this because it always streams).
func readBackBlock(t *testing.T, ctx context.Context, local, s3 types.TierStorage, block *types.Block) []types.Record {
	t.Helper()
	tierStorage := local
	if block.Tier == types.TierS3 {
		tierStorage = s3
	}
	rc, err := tierStorage.Read(ctx, block.Path)
	if err != nil {
		t.Fatalf("read merged block: %v", err)
	}
	defer rc.Close()
	f, ok := rc.(*os.File)
	if !ok {
		t.Fatal("expected a real file from LocalStorage.Read")
	}
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	records, err := parquet.NewReader().ReadBlockAt(f, info.Size(), 0, int64(block.RowCount))
	if err != nil {
		t.Fatalf("read block: %v", err)
	}
	return records
}

// TestOpenBlockFile_TruncatedDiskCacheCopyRestagesFromS3: the disk cache
// writes an S3 block's local copy in place, unsynced, with no rename
// (pkg/engine/read.go's fetchBlockToDisk), so a member killed mid-fetch
// leaves a TRUNCATED file at block.Path. openBlockFile must not hand that
// file to the merge — it must notice it does not open as parquet and stage
// a fresh copy from S3, which is still authoritative. (Before this guard,
// every compaction pass on that namespace failed, forever, on a member that
// was otherwise healthy.)
func TestOpenBlockFile_TruncatedDiskCacheCopyRestagesFromS3(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	local := testLocal(t)
	s3 := testLocal(t)

	block := writeBlockAsTier(t, ctx, m, s3, types.TierS3, "ns1", []types.Record{{"k": "v"}}, 0)

	// A half-written disk-cache copy at the block's own path.
	if _, err := local.Write(ctx, block.Path, strings.NewReader("PAR1 truncated")); err != nil {
		t.Fatal(err)
	}

	c := NewCompactor(m, local, s3, cache.NewLRU(10, time.Minute), testIDGen, DefaultConfig(), testLogger())

	f, size, cleanup, ok := c.openBlockFile(ctx, block)
	if !ok {
		t.Fatal("expected the block to resolve by re-staging from S3")
	}
	defer cleanup()

	records, err := parquet.NewReader().ReadBlockAt(f, size, 0, 10)
	if err != nil {
		t.Fatalf("the resolved file must be readable parquet: %v", err)
	}
	if len(records) != 1 || records[0]["k"] != "v" {
		t.Fatalf("resolved the wrong file's contents: %v", records)
	}
	if staged, _ := local.Exists(ctx, compactionStagePath(block.ID)); !staged {
		t.Error("expected a freshly staged temp copy while the file is open")
	}
}

// TestCompact_SweepsStagedBlocksLeftByACrashedRun: a merge cleans up its own
// staged copies, but a member KILLED mid-merge never runs that cleanup. The
// next pass must sweep the staging directory, or a crash-looping member
// accumulates one abandoned temp copy per merge it never finished — on the
// same volume its blocks live on. The sweep must touch NOTHING outside
// .compaction-tmp/.
func TestCompact_SweepsStagedBlocksLeftByACrashedRun(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	ls := testLocal(t)

	survivor := writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "1"}}, 0)
	writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"k": "2"}}, 1)

	// Two leftovers from runs that were killed before their cleanup ran.
	leftovers := []string{compactionStagePath("gone-1"), compactionStagePath("gone-2")}
	for _, path := range leftovers {
		if _, err := ls.Write(ctx, path, strings.NewReader("stale")); err != nil {
			t.Fatal(err)
		}
	}

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	c := newCompactor(m, ls, cfg)

	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	for _, path := range leftovers {
		if left, _ := ls.Exists(ctx, path); left {
			t.Errorf("leftover %s should have been swept", path)
		}
	}
	if exists, _ := ls.Exists(ctx, survivor.Path); !exists {
		t.Error("the sweep must never touch a real block file")
	}
}

// ---------------------------------------------------------------------------
// planMerge: byte target (Config.MaxBytesPerFile)
// ---------------------------------------------------------------------------

// TestPlanMerge_RespectsMaxBytesPerFile groups by BYTES the same way
// TestPlanMerge_SplitsIntoBatches groups by rows: blocks large enough that
// only two fit under MaxBytesPerFile must batch two-at-a-time, even though
// MaxRowsPerFile alone would allow more.
func TestPlanMerge_RespectsMaxBytesPerFile(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	ls := testLocal(t)

	payload := strings.Repeat("x", 50<<10)
	var blocks []*types.Block
	for i := 0; i < 4; i++ {
		b := writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"payload": payload}}, int64(i))
		blocks = append(blocks, b)
	}

	// The byte target is derived from the block's REAL on-disk size rather
	// than a literal: a change to what the writer emits (RFC-0022 D-M11
	// dropped the page bounds that used to make a one-row block of a 50 KiB
	// value weigh ~150 KiB instead of ~51 KiB) must not silently turn this
	// into a test of something else. Two blocks must fit, three must not.
	blockSize, err := ls.Size(ctx, blocks[0].Path)
	if err != nil {
		t.Fatalf("size: %v", err)
	}

	cfg := DefaultConfig()
	cfg.MaxRowsPerFile = 1_000_000 // never the limiting factor here.
	cfg.MaxBytesPerFile = blockSize*2 + blockSize/2
	c := newCompactor(m, ls, cfg)

	batches := c.planMerge(ctx, blocks)
	if len(batches) != 2 {
		t.Fatalf("expected 2 batches of 2 blocks each, got %d batches", len(batches))
	}
	for i, batch := range batches {
		if len(batch) != 2 {
			t.Errorf("batch %d: expected 2 blocks, got %d", i, len(batch))
		}
	}
}

// TestPlanMerge_SkipsBlocksAtMaxBytesPerFile: a block already at (or past)
// the byte target is left alone even though it is well under MaxRowsPerFile
// — the byte counterpart of TestPlanMerge_SkipsMaxSizeBlocks.
func TestPlanMerge_SkipsBlocksAtMaxBytesPerFile(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	ls := testLocal(t)

	big := writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"payload": strings.Repeat("x", 100<<10)}}, 0)
	small1 := writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"payload": "a"}}, 1)
	small2 := writeBlock(t, ctx, m, ls, "ns1", []types.Record{{"payload": "b"}}, 2)

	cfg := DefaultConfig()
	cfg.MaxRowsPerFile = 1_000_000
	cfg.MaxBytesPerFile = 50 << 10 // big already exceeds this; the two small ones together do not.
	c := newCompactor(m, ls, cfg)

	batches := c.planMerge(ctx, []*types.Block{big, small1, small2})
	if len(batches) != 1 {
		t.Fatalf("expected 1 batch (the two small blocks), got %d", len(batches))
	}
	if len(batches[0]) != 2 {
		t.Fatalf("expected 2 blocks in the batch, got %d", len(batches[0]))
	}
	for _, b := range batches[0] {
		if b.ID == big.ID {
			t.Error("the block already at MaxBytesPerFile must not be re-merged")
		}
	}
}

// ---------------------------------------------------------------------------
// Error mid-merge: no temp file, no partial block, sources untouched
// ---------------------------------------------------------------------------

// failingWriteTier wraps a real types.TierStorage, delegating everything to
// it EXCEPT Write, which always fails — for a test that needs an S3 stand-in
// to serve real, file-backed READS (so openBlockFile's staging path runs for
// real) while its WRITE (the merge's offload target) fails.
type failingWriteTier struct {
	types.TierStorage
	writeErr error
}

func (f failingWriteTier) Write(ctx context.Context, path string, data io.Reader) (int64, error) {
	return 0, f.writeErr
}

// TestCompact_ErrorMidMergeStagedTempFileIsCleanedUp merges a LOCAL block
// and a REAL staged S3 block into a target that fails the write, and checks
// all three D-M10 cleanup guarantees: the staged S3 temp file is gone (its
// cleanup is unconditional, not just on success), no merged block was
// registered, and both source blocks are still ACTIVE and their files
// untouched.
func TestCompact_ErrorMidMergeStagedTempFileIsCleanedUp(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	local := testLocal(t)
	realS3 := testLocal(t)

	localBlock := writeBlock(t, ctx, m, local, "ns1", []types.Record{{"k": "1"}}, 0)
	s3Block := writeBlockAsTier(t, ctx, m, realS3, types.TierS3, "ns1", []types.Record{{"k": "2"}}, 1)

	// s3 reads for real (staging the source block from realS3 onto local),
	// but the merge's offload WRITE — the same tier, per OffloadToS3 — fails.
	s3 := failingWriteTier{TierStorage: realS3, writeErr: fmt.Errorf("target unavailable")}

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.OffloadToS3 = true
	c := NewCompactor(m, local, s3, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())

	err := c.Compact(ctx, "ns1")
	if err == nil {
		t.Fatal("expected an error from the failing target write")
	}

	blocks, lerr := m.ListBlocks(ctx, "ns1")
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(blocks) != 2 {
		t.Fatalf("expected the 2 original source blocks untouched, got %d blocks", len(blocks))
	}
	for _, b := range blocks {
		if b.Status != types.BlockStatusActive {
			t.Errorf("block %s: expected ACTIVE, got %s", b.ID, b.Status)
		}
	}
	if exists, _ := local.Exists(ctx, localBlock.Path); !exists {
		t.Error("local source block file must survive a failed merge")
	}
	if exists, _ := realS3.Exists(ctx, s3Block.Path); !exists {
		t.Error("S3 source block object must survive a failed merge")
	}
	if staged, _ := local.Exists(ctx, compactionStagePath(s3Block.ID)); staged {
		t.Error("staged temp file must be cleaned up even when the merge fails")
	}
}

// ---------------------------------------------------------------------------
// Steady state: repeated Compact() on large-row blocks terminates
// ---------------------------------------------------------------------------

// TestCompactionByteTargetReachesSteadyState proves MaxBytesPerFile gives a
// namespace of large-row blocks a STOPPING POINT: once merged blocks reach
// the byte target, a further Compact() pass merges nothing more. Without a
// byte target (pre-D-M10), MaxRowsPerFile alone never stops such a
// namespace from being re-merged into one ever-growing file every pass.
func TestCompactionByteTargetReachesSteadyState(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	ls := testLocal(t)

	// 6 blocks of 10 rows x 100 KiB ~= 1 MiB/block.
	payload := strings.Repeat("x", 100<<10)
	for i := 0; i < 6; i++ {
		records := make([]types.Record, 10)
		for r := range records {
			records[r] = types.Record{"payload": payload}
		}
		writeBlock(t, ctx, m, ls, "ns1", records, int64(i*10))
	}

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 1_000_000
	cfg.MaxBytesPerFile = int64(2.5 * (1 << 20)) // fits ~2 of the ~1 MiB blocks, not 3.
	cfg.TombstoneTTL = 0
	c := newCompactor(m, ls, cfg)

	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("first compact: %v", err)
	}
	afterFirst, err := m.ListBlocks(ctx, "ns1")
	if err != nil {
		t.Fatal(err)
	}
	if len(afterFirst) != 3 {
		t.Fatalf("expected 3 blocks after the first pass (6 blocks merged 2-at-a-time), got %d", len(afterFirst))
	}

	// Every FURTHER pass must merge NOTHING: each ~2 MiB merged block is
	// already past half the byte target, so no two of them fit together.
	// Several passes, not one — "the second pass was a no-op" would also be
	// true of a namespace that merges on every OTHER pass, which is not a
	// steady state.
	for pass := 2; pass <= 5; pass++ {
		if err := c.Compact(ctx, "ns1"); err != nil {
			t.Fatalf("compact pass %d: %v", pass, err)
		}
		after, err := m.ListBlocks(ctx, "ns1")
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != len(afterFirst) {
			t.Fatalf("compaction did not reach steady state: %d blocks after pass 1, %d after pass %d",
				len(afterFirst), len(after), pass)
		}
		for i := range afterFirst {
			if afterFirst[i].ID != after[i].ID {
				t.Fatalf("pass %d changed the block set even though row/byte counts should have prevented any merge: %s != %s",
					pass, afterFirst[i].ID, after[i].ID)
			}
		}
	}
}

// TestCompactionSmallRowNamespaceStillCompactsByRows: the byte target must
// not change what an ORDINARY namespace of narrow rows does — there the ROW
// target is the binding one and blocks merge exactly as they did before
// MaxBytesPerFile existed.
func TestCompactionSmallRowNamespaceStillCompactsByRows(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	ls := testLocal(t)

	for i := 0; i < 6; i++ {
		records := make([]types.Record, 100)
		for r := range records {
			records[r] = types.Record{"i": int64(r), "name": "narrow"}
		}
		writeBlock(t, ctx, m, ls, "ns1", records, int64(i*100))
	}

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.TombstoneTTL = 0
	c := newCompactor(m, ls, cfg) // DEFAULT MaxBytesPerFile (256 MiB) — far above 6 tiny blocks.

	if err := c.Compact(ctx, "ns1"); err != nil {
		t.Fatalf("compact: %v", err)
	}
	blocks, err := m.ListBlocks(ctx, "ns1")
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 {
		t.Fatalf("expected all 6 narrow blocks merged into 1, got %d", len(blocks))
	}
	if blocks[0].RowCount != 600 {
		t.Fatalf("expected 600 merged rows, got %d", blocks[0].RowCount)
	}
}
