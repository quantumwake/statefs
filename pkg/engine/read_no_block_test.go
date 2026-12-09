// read_no_block_test.go — guards the readRows contract that client.Head and
// client.Scan rely on (see client/named.go, client/client.go): a zero-limit
// read must answer TotalRows without listing or reading a single sealed
// block. Without this guard, a future change to readRows' early return
// (pkg/engine/read.go) could silently make limit=0 expensive again,
// reintroducing the 2026-09-18 OOM — a one-row Head read every 1.5 seconds
// forced the member to decode an entire 117 MB sealed block each time.

package engine

import (
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/quantumwake/statefs/pkg/manifest"
	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"
)

// countingTier wraps a real types.TierStorage and counts calls to Read — the
// seam already used by bench_attribution_test.go's nullTier/newEngineWithDeps
// pair, here counting reads instead of discarding writes.
//
// On its own this is NOT enough to prove no block was touched: readBlockData
// serves a LOCAL-tier block straight off disk (ensureLocal + os.ReadFile,
// read.go) and only falls through to the tier on an S3 block or a failed
// local read. countingManifest below closes that hole, since every block a
// read consumes must first be resolved through ListBlocksInRange.
type countingTier struct {
	types.TierStorage
	reads atomic.Int64
}

func (c *countingTier) Read(ctx context.Context, path string) (io.ReadCloser, error) {
	c.reads.Add(1)
	return c.TierStorage.Read(ctx, path)
}

// countingManifest wraps a real types.Manifest and counts ListBlocksInRange,
// the only door into the sealed-block half of the read loop (read.go's history
// branch). A zero-limit read that never opens that door cannot have read a
// block, whatever tier the block lives on.
type countingManifest struct {
	types.Manifest
	blockListings atomic.Int64
}

func (c *countingManifest) ListBlocksInRange(
	ctx context.Context,
	namespace string,
	rowStart, rowEnd int64) ([]*types.Block, error) {
	c.blockListings.Add(1)
	return c.Manifest.ListBlocksInRange(ctx, namespace, rowStart, rowEnd)
}

// countingEngine builds an engine over cfg whose manifest counts block
// listings and whose local tier counts block reads.
func countingEngine(t *testing.T, cfg Config) (*Engine, *countingManifest, *countingTier) {
	t.Helper()

	sqlite, err := manifest.NewSQLiteManifest(cfg.ManifestPath)
	if err != nil {
		t.Fatalf("new manifest: %v", err)
	}

	local, err := tier.NewLocalStorage(cfg.LocalPath)
	if err != nil {
		t.Fatalf("new local storage: %v", err)
	}

	countedManifest := &countingManifest{Manifest: sqlite}
	countedTier := &countingTier{TierStorage: local}

	engine, err := newEngineWithDeps(cfg, testLogger(), countedManifest, countedTier)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	t.Cleanup(func() { engine.Close() })

	return engine, countedManifest, countedTier
}

// assertZeroLimitReadIsFree runs the zero-limit read and asserts the whole
// contract: the logical row count comes back, no records come back, and the
// engine neither listed nor read a block to answer.
func assertZeroLimitReadIsFree(
	t *testing.T,
	engine *Engine,
	countedManifest *countingManifest,
	countedTier *countingTier,
	namespace string,
	wantTotalRows int64) {
	t.Helper()

	// Only count what the read itself does — the appends and seals above
	// legitimately touch both the manifest and the tier.
	countedManifest.blockListings.Store(0)
	countedTier.reads.Store(0)

	result, err := engine.Read(context.Background(), namespace, 0, 0)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if result.TotalRows != wantTotalRows {
		t.Errorf("TotalRows = %d, want %d", result.TotalRows, wantTotalRows)
	}

	if len(result.Records) != 0 {
		t.Errorf("Records = %d, want 0 (limit=0 asked for none)", len(result.Records))
	}

	// The shape the early return hands back: the page is closed at the head,
	// not left open at offset 0. Taking the loop's exit instead — which is
	// what dropping `limit <= 0` from the early return would do — reports
	// HasMore with NextOffset still at the offset asked for.
	if result.HasMore {
		t.Errorf("HasMore = true, want false (a zero-limit read is answered by readRows' early return)")
	}

	if result.NextOffset != wantTotalRows {
		t.Errorf("NextOffset = %d, want %d (the head)", result.NextOffset, wantTotalRows)
	}

	if n := countedManifest.blockListings.Load(); n != 0 {
		t.Errorf("ListBlocksInRange was called %d time(s); a limit=0 read must never resolve a block", n)
	}

	if n := countedTier.reads.Load(); n != 0 {
		t.Errorf("tier.Read was called %d time(s); a limit=0 read must never read a block", n)
	}
}

// TestReadZeroLimitTouchesNoBlock is the library shape: WALEnabled is false,
// so each Append writes one immutable, sealed Parquet block directly (see
// append.go) and every row lives in a block.
func TestReadZeroLimitTouchesNoBlock(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"

	engine, countedManifest, countedTier := countingEngine(t, cfg)
	ctx := context.Background()
	if _, err := engine.Append(ctx, "ns-1", []types.Record{
		{"id": "1"}, {"id": "2"}, {"id": "3"},
	}); err != nil {
		t.Fatalf("append: %v", err)
	}

	blocks, err := engine.SealedBlocks(ctx, "ns-1")
	if err != nil {
		t.Fatalf("sealed blocks: %v", err)
	}

	if len(blocks) == 0 {
		t.Fatal("expected at least one sealed block after append (WALEnabled is false by default)")
	}

	assertZeroLimitReadIsFree(t, engine, countedManifest, countedTier, "ns-1", 3)
}

// TestReadZeroLimitTouchesNoBlockWithWAL is the PRODUCTION shape: a member
// runs with the WAL on (node/cmd/statefs-member/main.go), so a namespace is
// split between sealed blocks and an unsealed tail. The zero-limit read must
// still answer the FULL logical count (sealed + tail) for free — that count
// is what client.Head returns and what an unbounded client.Scan pins to.
func TestReadZeroLimitTouchesNoBlockWithWAL(t *testing.T) {
	cfg := walConfig(t.TempDir()) // WALEnabled, seals every 100 rows
	engine, countedManifest, countedTier := countingEngine(t, cfg)
	ctx := context.Background()

	// 250 rows rotate and seal twice; the remainder stays in the memtable.
	if _, err := engine.Append(ctx, "ns-1", makeRecs(0, 250)); err != nil {
		t.Fatalf("append sealed rows: %v", err)
	}

	waitForSealed(t, engine, "ns-1", 200)

	// 7 more rows that are still in the unsealed tail at read time.
	if _, err := engine.Append(ctx, "ns-1", makeRecs(250, 7)); err != nil {
		t.Fatalf("append tail rows: %v", err)
	}

	sealed, err := engine.manifest.GetNamespaceRowCount(ctx, "ns-1")
	if err != nil {
		t.Fatalf("sealed row count: %v", err)
	}

	if sealed == 0 || sealed >= 257 {
		t.Fatalf("sealed rows = %d, want a split namespace (some sealed, some in the tail of 257)", sealed)
	}

	assertZeroLimitReadIsFree(t, engine, countedManifest, countedTier, "ns-1", 257)
}
