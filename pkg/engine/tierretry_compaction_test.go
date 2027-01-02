// tierretry_compaction_test.go tests the retry of the S3 deletes that
// compaction could not make (ENG-8). Unlike a namespace delete, compaction
// leaves the namespace there, so these entries have their own check.
package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// compactingEngine is retryEngine with s3 as its tier, a merge at two blocks
// and no wait before the cleanup of the merged ones.
func compactingEngine(t *testing.T, dir string, s3 types.TierStorage) *Engine {
	t.Helper()
	e := retryEngine(t, dir)
	e.config.Compaction.MinBlocksToCompact = 2
	e.config.Compaction.MaxRowsPerFile = 1000
	e.config.Compaction.TombstoneTTL = 0
	e.WithS3(s3)
	return e
}

func compact(t *testing.T, e *Engine, ns string) {
	t.Helper()
	if err := e.Compact(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
}

// oneS3Block answers the path of the only block of ns, which must be in S3.
func oneS3Block(t *testing.T, e *Engine, ns string) string {
	t.Helper()
	blocks, err := e.manifest.ListBlocks(context.Background(), ns)
	if err != nil {
		t.Fatal(err)
	}

	if len(blocks) != 1 || blocks[0].Tier != types.TierS3 {
		t.Fatalf("%s has %d blocks after the pass, want one in S3: %+v", ns, len(blocks), blocks)
	}

	return blocks[0].Path
}

// leftByCompaction merges ns two times with S3 deletes down, and answers the
// path of the first merged block, which stays in S3, and of the second.
func leftByCompaction(t *testing.T, e *Engine, s3 *flakyTier, ns string) (left, live string) {
	t.Helper()
	fill(t, e, ns, 0, 30, 10)
	sealAll(t, e, ns)
	compact(t, e, ns)
	left = oneS3Block(t, e, ns)

	s3.failWith(errS3Down)
	fill(t, e, ns, 30, 60, 10)
	sealAll(t, e, ns)
	compact(t, e, ns)
	live = oneS3Block(t, e, ns)
	mustHave(t, s3.memTier, left, true)
	return left, live
}

func sealAll(t *testing.T, e *Engine, ns string) {
	t.Helper()
	if _, err := e.SealTail(context.Background(), ns, false); err != nil {
		t.Fatal(err)
	}
}

// An S3 block that compaction merged and could not delete is on the list, and
// the retry deletes it while its namespace is there. No row goes away.
func TestAFailedCompactionDeleteIsRetried(t *testing.T) {
	s3 := newFlakyTier()
	e := compactingEngine(t, t.TempDir(), s3)
	defer e.Close()
	left, live := leftByCompaction(t, e, s3, "ns")

	lines := fileLines(t, e.config.PendingTierDeletesPath)
	if len(lines) != 1 || !strings.Contains(lines[0], left) {
		t.Fatalf("file lines = %q, want one with %s", lines, left)
	}

	if n := e.retryTierDeletes(context.Background()); n != 1 {
		t.Fatalf("with S3 down %d entries remain, want 1", n)
	}

	s3.failWith(nil)
	if n := e.retryTierDeletes(context.Background()); n != 0 {
		t.Fatalf("with S3 back %d entries remain, want 0", n)
	}

	mustHave(t, s3.memTier, left, false)
	mustHave(t, s3.memTier, live, true)
	verifyPrefix(t, e, "ns", 60)
}

// The same after a restart: the mark is in the file.
func TestAFailedCompactionDeleteIsRetriedAfterARestart(t *testing.T) {
	dir, s3 := t.TempDir(), newFlakyTier()
	e := compactingEngine(t, dir, s3)
	left, live := leftByCompaction(t, e, s3, "ns")
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	s3.failWith(nil)
	e = compactingEngine(t, dir, s3)
	defer e.Close()
	if n := e.retryTierDeletes(context.Background()); n != 0 {
		t.Fatalf("%d entries remain after the restart, want 0", n)
	}

	mustHave(t, s3.memTier, left, false)
	mustHave(t, s3.memTier, live, true)
	verifyPrefix(t, e, "ns", 60)
}

// The object is garbage whatever became of the namespace: deleted, or made
// again under the same name. The new one keeps its rows.
func TestAFailedCompactionDeleteOutlivesItsNamespace(t *testing.T) {
	s3 := newFlakyTier()
	e := compactingEngine(t, t.TempDir(), s3)
	defer e.Close()
	left, _ := leftByCompaction(t, e, s3, "ns")
	s3.failWith(nil)
	if err := e.DeleteNamespace(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}

	fill(t, e, "ns", 0, 20, 10)
	if n := e.retryTierDeletes(context.Background()); n != 0 {
		t.Fatalf("%d entries remain, want 0", n)
	}

	mustHave(t, s3.memTier, left, false)
	verifyPrefix(t, e, "ns", 20)
}

// A path that a block of the manifest has is never deleted.
func TestACompactionRetryNeverDeletesABlockInUse(t *testing.T) {
	s3 := newFlakyTier()
	e := compactingEngine(t, t.TempDir(), s3)
	defer e.Close()
	fill(t, e, "ns", 0, 30, 10)
	sealAll(t, e, "ns")
	compact(t, e, "ns")
	live := oneS3Block(t, e, "ns")

	e.recordCompactedTierFailures("ns", []string{live})
	if n := e.retryTierDeletes(context.Background()); n != 0 {
		t.Fatalf("%d entries remain, want the entry dropped", n)
	}

	mustHave(t, s3.memTier, live, true)
	verifyPrefix(t, e, "ns", 30)
}

// The namespace is live, so a slow S3 delete must not stop its appends: the
// retry holds no namespace lock.
func TestACompactionRetryDoesNotStopAppends(t *testing.T) {
	s3 := newFlakyTier()
	e := compactingEngine(t, t.TempDir(), s3)
	defer e.Close()
	leftByCompaction(t, e, s3, "ns")

	slow := &stepTier{memTier: s3.memTier, entered: make(chan string, 1), step: make(chan struct{})}
	e.s3 = slow
	pass := make(chan int, 1)
	go func() { pass <- e.retryTierDeletes(context.Background()) }()
	select {
	case <-slow.entered:
	case n := <-pass:
		t.Fatalf("the pass made no S3 delete; %d entries remain", n)
	}

	appended := make(chan error, 1)
	go func() {
		_, err := e.Append(context.Background(), "ns", []types.Record{{"i": int64(60)}})
		appended <- err
	}()

	var err error
	select {
	case err = <-appended:
	case <-time.After(5 * time.Second):
		t.Error("an append waited for the S3 delete of the retry")
	}

	slow.step <- struct{}{}
	if n := <-pass; n != 0 {
		t.Errorf("%d entries remain, want 0", n)
	}

	if err != nil {
		t.Fatal(err)
	}
}
