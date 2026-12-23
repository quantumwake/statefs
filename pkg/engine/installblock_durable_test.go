package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestInstallBlockSyncsTheNameBeforeTheManifest: an installed block gets its
// name by a rename. If that name cannot be made durable, the manifest must
// not name the block; the next try installs it.
func TestInstallBlockSyncsTheNameBeforeTheManifest(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}

	ctx := context.Background()
	source := openEngine(t, walConfig(t.TempDir()))
	defer source.Close()
	if _, err := source.Append(ctx, "ns", makeRecs(0, 100)); err != nil {
		t.Fatal(err)
	}
	if _, err := source.SealTail(ctx, "ns", false); err != nil {
		t.Fatal(err)
	}

	blocks, err := source.SealedBlocks(ctx, "ns")
	if err != nil || len(blocks) != 1 {
		t.Fatalf("source blocks: %d, %v", len(blocks), err)
	}
	data, meta, err := source.ReadBlockFile(ctx, "ns", blocks[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	cfg := walConfig(t.TempDir())
	joiner := openEngine(t, cfg)
	defer joiner.Close()
	dir := filepath.Join(cfg.LocalPath, "ns", "blocks")
	joiner.beforeCommit = func(string) {
		// The rename still works in this directory; opening it for a sync
		// does not.
		if err := os.Chmod(dir, 0o300); err != nil {
			t.Error(err)
		}
	}
	first := *meta
	err = joiner.InstallBlock(ctx, &first, data)
	if chmodErr := os.Chmod(dir, 0o755); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err == nil {
		t.Fatal("the block was installed with a name that is not durable")
	}
	if installed, _ := joiner.SealedBlocks(ctx, "ns"); len(installed) != 0 {
		t.Fatalf("the manifest names %d blocks after a failed install", len(installed))
	}

	joiner.beforeCommit = nil
	again := *meta
	if err := joiner.InstallBlock(ctx, &again, data); err != nil {
		t.Fatalf("second install: %v", err)
	}

	var installed []*types.Block
	if installed, err = joiner.SealedBlocks(ctx, "ns"); err != nil || len(installed) != 1 {
		t.Fatalf("blocks after the second install: %d, %v", len(installed), err)
	}
	res, err := joiner.Read(ctx, "ns", 0, 200)
	if err != nil || len(res.Records) != 100 {
		t.Fatalf("read: %d rows, %v", len(res.Records), err)
	}
	assertContiguous(t, res.Records, 0)
}
