package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestDeleteNamespaceRemovesForkArchives is SR-47:
// a whole-namespace fork archive used to outlive DeleteNamespace — its
// directory sits under the namespace root, outside the WAL and index
// directories the delete removed, and its S3-tiered blocks were named
// nowhere once the manifest forgot them. Now the archive names them, the
// quarantine keeps them until the delete, and the delete removes both.
func TestDeleteNamespaceRemovesForkArchives(t *testing.T) {
	dir := t.TempDir()
	e := truncEngine(t, dir)
	defer e.Close()
	ctx := context.Background()

	fill(t, e, "ns", 0, 30, 5)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if n, _ := e.manifest.GetNamespaceRowCount(ctx, "ns"); n >= 30 {
			break
		}

		time.Sleep(20 * time.Millisecond)
	}

	// One block lives on the S3 tier, as the compactor's offload leaves it.
	s3 := newMemTier()
	e.s3 = s3
	tiered := &types.Block{
		ID: "tiered", Namespace: "ns", Tier: types.TierS3, Path: "ns/blocks/tiered.parquet",
		RowStart: 30, RowEnd: 34, RowCount: 5, Status: types.BlockStatusActive, CreatedAt: time.Now().UTC(),
	}
	if err := e.manifest.InsertBlock(ctx, tiered); err != nil {
		t.Fatal(err)
	}

	if _, err := s3.Write(ctx, tiered.Path, strings.NewReader("parquet")); err != nil {
		t.Fatal(err)
	}

	rep, err := e.TruncateToFork(ctx, "ns", 15, "term-9")
	if err != nil {
		t.Fatal(err)
	}

	if rep.Mode != "namespace" {
		t.Fatalf("mode = %q, want namespace (deep fork)", rep.Mode)
	}

	// The quarantine names the tiered block and keeps its object.
	raw, err := os.ReadFile(filepath.Join(dir, "blocks", "ns", "forked", "term-9", "ARCHIVE.json"))
	if err != nil {
		t.Fatal(err)
	}

	var desc ForkArchive
	if err := json.Unmarshal(raw, &desc); err != nil {
		t.Fatal(err)
	}

	if len(desc.S3Blocks) != 1 || desc.S3Blocks[0] != tiered.Path {
		t.Fatalf("ARCHIVE.json s3_blocks = %v, want [%s]", desc.S3Blocks, tiered.Path)
	}

	if _, ok := s3.get(tiered.Path); !ok {
		t.Fatal("the archive dropped the tiered block's object; the quarantine must keep it until the delete")
	}

	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, "blocks", "ns")); !os.IsNotExist(err) {
		t.Fatalf("the namespace root survived the delete (stat err %v)", err)
	}

	if _, ok := s3.get(tiered.Path); ok {
		t.Fatal("the archived S3 block survived the delete")
	}
}

// TestDeleteNamespaceLeavesOtherNamespaces: removing a root is scoped to
// that namespace — a sibling's files and rows are untouched.
func TestDeleteNamespaceLeavesOtherNamespaces(t *testing.T) {
	dir := t.TempDir()
	e := truncEngine(t, dir)
	defer e.Close()
	ctx := context.Background()

	fill(t, e, "gone", 0, 12, 4)
	fill(t, e, "kept", 0, 12, 4)

	if err := e.DeleteNamespace(ctx, "gone"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, "blocks", "gone")); !os.IsNotExist(err) {
		t.Fatalf("the deleted namespace's root survived (stat err %v)", err)
	}

	verifyPrefix(t, e, "kept", 12)
}

// TestDeleteNamespaceSkipsArchivedPathsOutsideIt: ARCHIVE.json is a file
// on disk, so its s3_blocks are checked against the namespace before any
// delete — a corrupt or edited descriptor can't reach another
// namespace's objects (a review found this), not even a sibling
// whose name starts with this one's (gone2/ beside gone/).
func TestDeleteNamespaceSkipsArchivedPathsOutsideIt(t *testing.T) {
	dir := t.TempDir()
	e := truncEngine(t, dir)
	defer e.Close()
	ctx := context.Background()

	s3 := newMemTier()
	e.s3 = s3
	for _, path := range []string{"gone/blocks/a.parquet", "kept/blocks/b.parquet", "gone2/blocks/c.parquet"} {
		if _, err := s3.Write(ctx, path, strings.NewReader("parquet")); err != nil {
			t.Fatal(err)
		}
	}

	archive := filepath.Join(dir, "blocks", "gone", "forked", "t1")
	if err := os.MkdirAll(archive, 0o755); err != nil {
		t.Fatal(err)
	}

	desc, _ := json.Marshal(ForkArchive{Namespace: "gone", S3Blocks: []string{"gone/blocks/a.parquet", "kept/blocks/b.parquet", "gone2/blocks/c.parquet"}})
	if err := os.WriteFile(filepath.Join(archive, "ARCHIVE.json"), desc, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := e.DeleteNamespace(ctx, "gone"); err != nil {
		t.Fatal(err)
	}

	if _, ok := s3.get("gone/blocks/a.parquet"); ok {
		t.Fatal("the namespace's own archived object survived the delete")
	}

	for _, path := range []string{"kept/blocks/b.parquet", "gone2/blocks/c.parquet"} {
		if _, ok := s3.get(path); !ok {
			t.Fatalf("a descriptor naming another namespace's object deleted %s", path)
		}
	}
}
