package engine

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// The bootstrap manifest names every block the leader can serve: local
// blocks, and tiered blocks once a tier is configured; and FetchBlock's
// read reaches a tiered block through the tier. Without a tier, a tiered
// block is left out rather than promised (HANDOFF-2026-09-20 item 3).
func TestSealedBlocksNamesTieredBlocksTheTierCanServe(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.DiskCacheDisabled = true
	eng, err := NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	ctx := context.Background()
	const ns = "tiered-ns"

	// one local block, one block that lives only in the tier
	local := &types.Block{ID: "b-local", Namespace: ns, Tier: types.TierLocal, Path: "local.parquet", RowStart: 0, RowEnd: 9, RowCount: 10, Status: types.BlockStatusActive}
	if _, err := eng.local.Write(ctx, local.Path, bytes.NewReader([]byte("local-bytes"))); err != nil {
		t.Fatal(err)
	}
	if err := eng.manifest.InsertBlock(ctx, local); err != nil {
		t.Fatal(err)
	}
	tiered := &types.Block{ID: "b-tiered", Namespace: ns, Tier: types.TierS3, Path: "tiered.parquet", RowStart: 10, RowEnd: 19, RowCount: 10, Status: types.BlockStatusActive}
	if err := eng.manifest.InsertBlock(ctx, tiered); err != nil {
		t.Fatal(err)
	}

	// no tier configured: the tiered block is not promised
	blocks, err := eng.SealedBlocks(ctx, ns)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].ID != "b-local" {
		t.Fatalf("without a tier the manifest is %v, want the local block alone", ids(blocks))
	}

	// with the tier: both, and the tiered block's bytes come from the tier
	mem := newMemTier()
	if _, err := mem.Write(ctx, tiered.Path, bytes.NewReader([]byte("tiered-bytes"))); err != nil {
		t.Fatal(err)
	}
	eng.s3 = mem
	blocks, err = eng.SealedBlocks(ctx, ns)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 || blocks[0].ID != "b-local" || blocks[1].ID != "b-tiered" {
		t.Fatalf("with a tier the manifest is %v, want [b-local b-tiered]", ids(blocks))
	}
	data, meta, err := eng.ReadBlockFile(ctx, ns, "b-tiered")
	if err != nil {
		t.Fatalf("read the tiered block for a joiner: %v", err)
	}
	if string(data) != "tiered-bytes" || meta.Tier != types.TierS3 {
		t.Fatalf("tiered block read = %q (tier %v), want the tier's bytes", data, meta.Tier)
	}
}

func ids(blocks []*types.Block) []string {
	out := make([]string, len(blocks))
	for i, b := range blocks {
		out[i] = b.ID
	}
	return out
}
