package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

func nsRootExists(e *Engine, ns string) bool {
	_, err := os.Stat(filepath.Join(e.config.LocalPath, ns))
	return err == nil
}

func installMeta(ns, id string) *types.Block {
	return &types.Block{ID: id, Namespace: ns, Path: ns + "/blocks/" + id + ".parquet",
		RowStart: 0, RowEnd: 4, RowCount: 5, CreatedAt: time.Now().UTC()}
}

// Control: with no delete in between, the install commits (file, row).
func TestInstallBlockCommitsWithoutADelete(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	ctx := context.Background()
	meta := installMeta("ns", "b1")
	if err := e.InstallBlock(ctx, meta, []byte("parquet")); err != nil {
		t.Fatal(err)
	}

	blocks, _ := e.manifest.ListBlocks(ctx, "ns")
	if len(blocks) != 1 {
		t.Fatalf("manifest holds %d blocks, want 1", len(blocks))
	}

	if _, err := os.Stat(filepath.Join(e.config.LocalPath, meta.Path)); err != nil {
		t.Fatalf("installed file missing: %v", err)
	}
}

// stagedFiles lists the staged (not yet renamed) files under ns/blocks.
func stagedFiles(t *testing.T, e *Engine, ns string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(e.config.LocalPath, ns, "blocks", "*.stage-*"))
	if err != nil {
		t.Fatal(err)
	}

	return files
}

// rewriteStaged writes the staged files again after a delete removed them:
// a slow write that lands after the delete's RemoveAll.
func rewriteStaged(t *testing.T, files []string) {
	t.Helper()
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(f, []byte("parquet"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// RFC-0029 C3 step 9, path 1: a delete finishes between the install's start
// and its commit; the install's staged write lands after the delete's
// RemoveAll (simulated by writing it again from the hook). The install must
// be discarded: no manifest row, nothing under LocalPath.
func TestInstallBlockRacingADeleteIsDiscarded(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	ctx := context.Background()
	meta := installMeta("ns", "b1")
	e.beforeCommit = func(site string) {
		e.beforeCommit = nil
		staged := stagedFiles(t, e, "ns")
		if len(staged) != 1 {
			t.Errorf("staged files = %v, want one", staged)
		}

		if err := e.DeleteNamespace(ctx, "ns"); err != nil {
			t.Error(err)
		}

		rewriteStaged(t, staged) // the slow write finishing after the delete
	}

	err := e.InstallBlock(ctx, meta, []byte("parquet"))
	if !errors.Is(err, ErrNamespaceDeleted) {
		t.Fatalf("InstallBlock = %v, want ErrNamespaceDeleted", err)
	}

	if blocks, _ := e.manifest.ListBlocks(ctx, "ns"); len(blocks) != 0 {
		t.Fatalf("a manifest row outlived the delete: %d blocks", len(blocks))
	}

	if nsRootExists(e, "ns") {
		t.Fatal("the install left <LocalPath>/ns behind")
	}
}

func fillTestBlock(t *testing.T, e *Engine, s3 types.TierStorage) *types.Block {
	t.Helper()
	e.WithS3(s3)
	meta := &types.Block{ID: "b1", Namespace: "ns", Tier: types.TierS3, Path: "ns/blocks/b1.parquet",
		RowStart: 0, RowEnd: 4, RowCount: 5, Status: types.BlockStatusActive, CreatedAt: time.Now().UTC()}
	if err := e.manifest.InsertBlock(context.Background(), meta); err != nil {
		t.Fatal(err)
	}

	if _, err := s3.Write(context.Background(), meta.Path, strings.NewReader("parquet")); err != nil {
		t.Fatal(err)
	}

	return meta
}

// Control: with no delete in between, a fill stages the block and caches it.
func TestDiskCacheFillCommitsWithoutADelete(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	meta := fillTestBlock(t, e, newMemTier())
	if _, err := e.fetchBlockToDisk(context.Background(), meta); err != nil {
		t.Fatal(err)
	}

	if !e.diskCache.Has(meta.Path) {
		t.Fatal("the fill was not cached")
	}

	if _, err := os.Stat(filepath.Join(e.config.LocalPath, meta.Path)); err != nil {
		t.Fatalf("staged file missing: %v", err)
	}
}

// Path 2: a delete runs while the download is in flight; the fill must not
// recreate <LocalPath>/ns/... nor register it in the disk cache.
func TestDiskCacheFillRacingADeleteIsDiscarded(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	ctx := context.Background()
	meta := fillTestBlock(t, e, newMemTier())
	e.beforeCommit = func(site string) {
		e.beforeCommit = nil
		staged := stagedFiles(t, e, "ns")
		if len(staged) != 1 {
			t.Errorf("staged files = %v, want one", staged)
		}

		if err := e.DeleteNamespace(ctx, "ns"); err != nil {
			t.Error(err)
		}

		rewriteStaged(t, staged) // the download finishing after the delete
	}

	_, err := e.fetchBlockToDisk(ctx, meta)
	if !errors.Is(err, ErrNamespaceDeleted) {
		t.Fatalf("fetchBlockToDisk = %v, want ErrNamespaceDeleted", err)
	}

	if e.diskCache.Has(meta.Path) {
		t.Fatal("the fill registered a block of a deleted namespace in the disk cache")
	}

	if nsRootExists(e, "ns") {
		t.Fatal("the fill recreated <LocalPath>/ns after the delete")
	}
}

// Control: with no delete in between, AppendAt opens the namespace.
func TestAppendAtAtZeroCommitsWithoutADelete(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	if _, err := e.AppendAt(context.Background(), "ns", []types.Record{{"i": int64(0)}}, 0); err != nil {
		t.Fatal(err)
	}

	if n, _ := e.logicalRowCount(context.Background(), "ns"); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
}

// Path 3: a follower AppendAt at position 0 that began before a delete
// finished must not reopen the namespace.
func TestAppendAtAtZeroRacingADeleteIsDiscarded(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	ctx := context.Background()
	e.beforeCommit = func(site string) {
		e.beforeCommit = nil
		if err := e.DeleteNamespace(ctx, "ns"); err != nil {
			t.Error(err)
		}
	}

	_, err := e.AppendAt(ctx, "ns", []types.Record{{"i": int64(0)}}, 0)
	if !errors.Is(err, ErrNamespaceDeleted) {
		t.Fatalf("AppendAt = %v, want ErrNamespaceDeleted", err)
	}

	if nsRootExists(e, "ns") {
		t.Fatal("the append recreated <LocalPath>/ns")
	}

	if names, _ := e.ListNamespaces(ctx); len(names) != 0 {
		t.Fatalf("namespaces = %v, want none", names)
	}
}

// The generation survives delete and recreate in-process: a namespace that
// is deleted, recreated and deleted again keeps counting.
func TestDeleteGenerationSurvivesRecreate(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	ctx := context.Background()
	fill(t, e, "ns", 0, 5, 5)
	g0 := e.deleteGen("ns")
	_ = e.DeleteNamespace(ctx, "ns")
	fill(t, e, "ns", 0, 5, 5)
	_ = e.DeleteNamespace(ctx, "ns")
	if got := e.deleteGen("ns"); got != g0+2 {
		t.Fatalf("generation = %d, want %d", got, g0+2)
	}
}

// gateTier is a memTier whose Delete parks until released, so a test can
// hold a DeleteNamespace in the middle of its run: past its manifest
// delete, before its RemoveAll.
type gateTier struct {
	*memTier
	entered chan struct{}
	release chan struct{}
}

func newGateTier() *gateTier {
	return &gateTier{memTier: newMemTier(), entered: make(chan struct{}, 1), release: make(chan struct{})}
}

func (g *gateTier) Delete(ctx context.Context, path string) error {
	select {
	case g.entered <- struct{}{}:
	default:
	}

	<-g.release
	return g.memTier.Delete(ctx, path)
}

// midDelete starts DeleteNamespace("ns") on an engine whose only block of
// "ns" is in the gated tier, waits until it is parked inside its tier
// delete, and answers a func that lets it finish and waits for it.
func midDelete(t *testing.T, e *Engine) (finish func()) {
	t.Helper()
	gate := newGateTier()
	e.WithS3(gate)
	b := &types.Block{ID: "old", Namespace: "ns", Tier: types.TierS3, Path: "ns/blocks/old.parquet",
		RowStart: 0, RowEnd: 4, RowCount: 5, Status: types.BlockStatusActive, CreatedAt: time.Now().UTC()}
	if err := e.manifest.InsertBlock(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- e.DeleteNamespace(context.Background(), "ns") }()
	<-gate.entered
	return func() {
		close(gate.release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

// Work that STARTS while a delete is running (after its generation moved,
// before its manifest delete and RemoveAll finished) must not commit
// either: its token is odd. Without the odd phase the install read the
// moved generation, matched it at commit, and its manifest row outlived the
// delete (RFC-0029 C3 step 9).
func TestInstallStartedDuringADeleteIsDiscarded(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	ctx := context.Background()
	finish := midDelete(t, e)

	err := e.InstallBlock(ctx, installMeta("ns", "b2"), []byte("parquet"))
	finish()
	if !errors.Is(err, ErrNamespaceDeleted) {
		t.Fatalf("InstallBlock during a delete = %v, want ErrNamespaceDeleted", err)
	}

	if blocks, _ := e.manifest.ListBlocks(ctx, "ns"); len(blocks) != 0 {
		t.Fatalf("a manifest row outlived the delete: %d blocks", len(blocks))
	}

	if nsRootExists(e, "ns") {
		t.Fatal("the install left <LocalPath>/ns behind")
	}
}

// The same for a disk-cache fill that starts mid-delete.
func TestFillStartedDuringADeleteIsDiscarded(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	ctx := context.Background()
	finish := midDelete(t, e)
	meta := &types.Block{ID: "b2", Namespace: "ns", Tier: types.TierS3, Path: "ns/blocks/b2.parquet",
		RowStart: 5, RowEnd: 9, RowCount: 5, Status: types.BlockStatusActive, CreatedAt: time.Now().UTC()}
	if _, err := e.s3.Write(ctx, meta.Path, strings.NewReader("parquet")); err != nil {
		t.Fatal(err)
	}

	_, err := e.fetchBlockToDisk(ctx, meta)
	finish()
	if !errors.Is(err, ErrNamespaceDeleted) {
		t.Fatalf("fill during a delete = %v, want ErrNamespaceDeleted", err)
	}

	if e.diskCache.Has(meta.Path) || nsRootExists(e, "ns") {
		t.Fatal("a fill that started mid-delete left the block behind")
	}
}

// An AppendAt at position 0 that takes its token while a delete runs, then
// waits for the namespace lock, must not reopen the namespace once the
// delete lets go.
func TestAppendAtStartedDuringADeleteIsDiscarded(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	ctx := context.Background()
	finish := midDelete(t, e)
	tokenTaken := make(chan struct{})
	e.beforeCommit = func(string) { close(tokenTaken) }
	result := make(chan error, 1)
	go func() {
		_, err := e.AppendAt(ctx, "ns", []types.Record{{"i": int64(0)}}, 0)
		result <- err
	}()

	<-tokenTaken
	finish()
	if err := <-result; !errors.Is(err, ErrNamespaceDeleted) {
		t.Fatalf("AppendAt = %v, want ErrNamespaceDeleted", err)
	}

	if names, _ := e.ListNamespaces(ctx); len(names) != 0 {
		t.Fatalf("namespaces = %v, want none", names)
	}
}

// A discarded fill removes only its own staged file. Here the namespace is
// deleted and at once re-seeded with the SAME block (bootstrap keeps the
// leader's block ids and paths, and a library Reconciler such as
// DiscardRebuild deletes then re-seeds) while an older fill of that path is
// in flight. The old fill is refused, and the re-seeded block's file must
// survive it: removing the block path would leave a manifest row with no
// file.
func TestADiscardedFillNeverRemovesAReseededFile(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	ctx := context.Background()
	meta := fillTestBlock(t, e, newMemTier())
	e.beforeCommit = func(site string) {
		e.beforeCommit = nil
		if err := e.DeleteNamespace(ctx, "ns"); err != nil {
			t.Error(err)
		}

		if err := e.InstallBlock(ctx, installMeta("ns", "b1"), []byte("reseeded")); err != nil {
			t.Error(err)
		}
	}

	if _, err := e.fetchBlockToDisk(ctx, meta); !errors.Is(err, ErrNamespaceDeleted) {
		t.Fatalf("fetchBlockToDisk = %v, want ErrNamespaceDeleted", err)
	}

	got, err := os.ReadFile(filepath.Join(e.config.LocalPath, "ns/blocks/b1.parquet"))
	if err != nil || string(got) != "reseeded" {
		t.Fatalf("re-seeded block file = %q, %v; want it intact", got, err)
	}

	if blocks, _ := e.manifest.ListBlocks(ctx, "ns"); len(blocks) != 1 {
		t.Fatalf("manifest holds %d blocks, want the re-seeded one", len(blocks))
	}
}

// A token taken before a delete refuses work committed after it, however
// long after; one taken after the delete ended commits.
func TestDeleteTokenAcrossADelete(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	before := e.DeleteToken("ns")
	if err := e.DeleteNamespace(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}

	if !e.deletedSince("ns", before) {
		t.Fatal("a token from before the delete still commits")
	}

	if after := e.DeleteToken("ns"); e.deletedSince("ns", after) {
		t.Fatal("a token from after the delete is refused")
	}
}

// Path 3, past position 0: a batch at a later position that began before a
// delete (the stream was mid-flight when the delete ran; the follow loop's
// skip check passed just before the guard went up) must not recreate
// <LocalPath>/<ns>/wal either. Without the check, ensureActive opened a
// fresh WAL segment under the deleted name before the position gap was
// seen, and the empty directory then made the namespace look present again
// (the tier retry reads it as reused and drops its entries).
func TestAppendAtPastZeroRacingADeleteIsDiscarded(t *testing.T) {
	e := truncEngine(t, t.TempDir())
	defer e.Close()
	ctx := context.Background()
	if _, err := e.AppendAt(ctx, "ns", []types.Record{{"i": int64(0)}, {"i": int64(1)}}, 0); err != nil {
		t.Fatal(err)
	}

	e.beforeCommit = func(site string) {
		e.beforeCommit = nil
		if err := e.DeleteNamespace(ctx, "ns"); err != nil {
			t.Error(err)
		}
	}

	_, err := e.AppendAt(ctx, "ns", []types.Record{{"i": int64(2)}}, 2)
	if nsRootExists(e, "ns") {
		t.Error("the append recreated <LocalPath>/ns")
	}

	if !errors.Is(err, ErrNamespaceDeleted) {
		t.Errorf("AppendAt at 2 = %v, want ErrNamespaceDeleted", err)
	}

	if names, _ := e.ListNamespaces(ctx); len(names) != 0 {
		t.Errorf("namespaces = %v, want none", names)
	}
}
