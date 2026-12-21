package engine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// flakyTier is a memTier whose Delete fails on demand: with errDelete set it
// answers that error and removes nothing, as an unreachable bucket does.
type flakyTier struct {
	*memTier
	errDelete atomic.Value // error
}

func newFlakyTier() *flakyTier { return &flakyTier{memTier: newMemTier()} }

func (f *flakyTier) failWith(err error) {
	if err == nil {
		f.errDelete.Store(errBox{})
		return
	}

	f.errDelete.Store(errBox{err})
}

type errBox struct{ err error }

func (f *flakyTier) Delete(ctx context.Context, path string) error {
	if box, ok := f.errDelete.Load().(errBox); ok && box.err != nil {
		return box.err
	}

	return f.memTier.Delete(ctx, path)
}

var _ types.TierStorage = (*flakyTier)(nil)

var errS3Down = errors.New("s3: connection refused")

// retryEngine is truncEngine with the tier retry list on, in a file beside
// LocalPath exactly as the member lays it out.
func retryEngine(t *testing.T, dir string) *Engine {
	t.Helper()
	return retryEngineAt(t, dir, filepath.Join(dir, "pending-tier-deletes"))
}

func retryEngineAt(t *testing.T, dir, file string) *Engine {
	t.Helper()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 10
	cfg.WALRetainUnacked = true
	cfg.PendingTierDeletesPath = file
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	e, err := NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// s3Block registers one S3-tier block of ns in the manifest and puts its
// object in the tier, as the compactor's offload leaves it.
func s3Block(t *testing.T, e *Engine, tierObjects types.TierStorage, ns, id string, rowStart int64) string {
	t.Helper()
	ctx := context.Background()
	p := ns + "/blocks/" + id + ".parquet"
	b := &types.Block{ID: id, Namespace: ns, Tier: types.TierS3, Path: p,
		RowStart: rowStart, RowEnd: rowStart + 4, RowCount: 5, Status: types.BlockStatusActive, CreatedAt: time.Now().UTC()}
	if err := e.manifest.InsertBlock(ctx, b); err != nil {
		t.Fatal(err)
	}

	if _, err := tierObjects.Write(ctx, p, strings.NewReader("parquet")); err != nil {
		t.Fatal(err)
	}

	return p
}

func fileLines(t *testing.T, file string) []string {
	t.Helper()
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}

	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}

	return lines
}

func mustHave(t *testing.T, tier *memTier, path string, want bool) {
	t.Helper()
	if _, ok := tier.get(path); ok != want {
		t.Fatalf("object %s present = %v, want %v", path, ok, want)
	}
}

// A failed S3 delete is written to the file, the file is beside LocalPath,
// and Status's count reports it (RFC-0029 C3 step 8).
func TestFailedTierDeleteIsRecordedBesideLocalPath(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	p := s3Block(t, e, s3, "ns", "b1", 0)

	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}

	if got := e.PendingTierDeletes(); got != 1 {
		t.Fatalf("PendingTierDeletes = %d, want 1", got)
	}

	file := e.config.PendingTierDeletesPath
	lines := fileLines(t, file)
	if len(lines) != 1 || !strings.Contains(lines[0], p) {
		t.Fatalf("file lines = %q, want one naming %s", lines, p)
	}

	rel, err := filepath.Rel(e.config.LocalPath, file)
	if err != nil || !strings.HasPrefix(rel, "..") {
		t.Fatalf("the list %s is inside LocalPath %s (rel %q)", file, e.config.LocalPath, rel)
	}
}

// Config refuses a list path inside LocalPath, and a namespace named like
// the list cannot take it down because it lives outside.
func TestConfigRefusesTheListInsideLocalPath(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	for _, inside := range []string{
		filepath.Join(cfg.LocalPath, ".pending-tier-deletes"),
		filepath.Join(cfg.LocalPath, "a", "b"),
		cfg.LocalPath,
		filepath.Join(cfg.LocalPath, "..", "blocks", "x"),
	} {
		cfg.PendingTierDeletesPath = inside
		if err := cfg.Validate(); err == nil {
			t.Fatalf("a list at %s, inside LocalPath, passed Validate", inside)
		}
	}

	for _, outside := range []string{filepath.Join(dir, "pending-tier-deletes"), filepath.Join(dir, "blocks2", "x"), ""} {
		cfg.PendingTierDeletesPath = outside
		if err := cfg.Validate(); err != nil {
			t.Fatalf("a list at %q was refused: %v", outside, err)
		}
	}
}

func TestDeletingANamespaceNamedLikeTheListLeavesTheList(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	s3Block(t, e, s3, "gone", "b1", 0)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(context.Background(), "gone"); err != nil {
		t.Fatal(err)
	}

	fill(t, e, ".pending-tier-deletes", 0, 5, 5)
	if err := e.DeleteNamespace(context.Background(), ".pending-tier-deletes"); err != nil {
		t.Fatal(err)
	}

	if lines := fileLines(t, e.config.PendingTierDeletesPath); len(lines) != 1 {
		t.Fatalf("the list lost its entry to a namespace named like it: %q", lines)
	}
}

// A restart reads the file, and the loop drains it once the tier recovers.
func TestTierDeletesSurviveARestartAndDrain(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	s3 := newFlakyTier()
	e.s3 = s3
	p1 := s3Block(t, e, s3, "ns", "b1", 0)
	p2 := s3Block(t, e, s3, "ns", "b2", 5)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}

	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e2 := retryEngine(t, dir)
	defer e2.Close()
	if got := e2.PendingTierDeletes(); got != 2 {
		t.Fatalf("after a restart PendingTierDeletes = %d, want 2", got)
	}

	e2.s3 = s3
	if left := e2.retryTierDeletes(context.Background()); left != 2 {
		t.Fatalf("with the tier still down %d remain, want 2 kept", left)
	}

	s3.failWith(nil)
	if left := e2.retryTierDeletes(context.Background()); left != 0 {
		t.Fatalf("with the tier back %d remain, want 0", left)
	}

	mustHave(t, s3.memTier, p1, false)
	mustHave(t, s3.memTier, p2, false)
	if lines := fileLines(t, e2.config.PendingTierDeletesPath); len(lines) != 0 {
		t.Fatalf("file still holds %q", lines)
	}
}

// The background loop itself (not just a pass) drains the list.
func TestTheRetryLoopDrainsOnItsOwn(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	p := s3Block(t, e, s3, "ns", "b1", 0)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}

	e.tierRetry.initial, e.tierRetry.ceiling = 5*time.Millisecond, 20*time.Millisecond
	e.startTierRetry()
	time.Sleep(60 * time.Millisecond)
	if e.PendingTierDeletes() != 1 {
		t.Fatal("the loop dropped an entry while the tier was down")
	}

	s3.failWith(nil)
	deadline := time.Now().Add(5 * time.Second)
	for e.PendingTierDeletes() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	if e.PendingTierDeletes() != 0 {
		t.Fatal("the loop did not drain the list after the tier recovered")
	}

	mustHave(t, s3.memTier, p, false)
}

// An object that is already gone counts as deleted.
func TestNotFoundCountsAsDeleted(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	s3Block(t, e, s3, "ns", "b1", 0)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}

	s3.failWith(&fs.PathError{Op: "delete", Path: "ns/blocks/b1.parquet", Err: fs.ErrNotExist})
	if left := e.retryTierDeletes(context.Background()); left != 0 {
		t.Fatalf("a not-found kept %d entries, want 0", left)
	}
}

// A listed path outside its namespace is never deleted (a hand-edited or
// corrupt file); the entry is DROPPED, since no retry could make it valid.
func TestARetryNeverDeletesAPathOutsideItsNamespace(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "pending-tier-deletes")
	bad := `{"ns":"gone","path":"kept/blocks/b.parquet"}
{"ns":"gone","path":"gone2/blocks/c.parquet"}
{"ns":"gone","path":"gone/../kept/blocks/b.parquet"}
{"ns":"gone","path":"gone"}
{"ns":"../kept","path":"../kept/blocks/b.parquet"}
{"ns":"gone","path":"gone/blocks/a.parquet"}
`
	if err := os.WriteFile(file, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}

	e := retryEngineAt(t, dir, file)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	ctx := context.Background()
	// the traversal key is stored literally, so a delete that reached it
	// (a tier or proxy that normalises "..") is visible as its absence.
	for _, p := range []string{"gone/blocks/a.parquet", "kept/blocks/b.parquet", "gone2/blocks/c.parquet", "gone/../kept/blocks/b.parquet"} {
		if _, err := s3.Write(ctx, p, strings.NewReader("parquet")); err != nil {
			t.Fatal(err)
		}
	}

	if got := e.PendingTierDeletes(); got != 6 {
		t.Fatalf("loaded %d entries, want 6", got)
	}

	if left := e.retryTierDeletes(ctx); left != 0 {
		t.Fatalf("%d entries remain; refused ones are dropped and the valid one deleted", left)
	}

	mustHave(t, s3.memTier, "gone/blocks/a.parquet", false)
	mustHave(t, s3.memTier, "kept/blocks/b.parquet", true)
	mustHave(t, s3.memTier, "gone2/blocks/c.parquet", true)
	mustHave(t, s3.memTier, "gone/../kept/blocks/b.parquet", true)
}

// A sibling namespace's objects survive, even one whose name starts with
// the deleted one's (through the retry path).
func TestRetrySparesASiblingNamespace(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	pg := s3Block(t, e, s3, "gone", "b1", 0)
	pk := s3Block(t, e, s3, "kept", "b2", 0)
	pg2 := s3Block(t, e, s3, "gone2", "b3", 0)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(context.Background(), "gone"); err != nil {
		t.Fatal(err)
	}

	s3.failWith(nil)
	if left := e.retryTierDeletes(context.Background()); left != 0 {
		t.Fatalf("%d remain", left)
	}

	mustHave(t, s3.memTier, pg, false)
	mustHave(t, s3.memTier, pk, true)
	mustHave(t, s3.memTier, pg2, true)
}

// The list stops growing at its cap, logs, and never fails a delete.
func TestTheListIsCapped(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	e.tierRetry.limit = 3
	for i, id := range []string{"a", "b", "c", "d", "e"} {
		s3Block(t, e, s3, "ns", id, int64(i)*5)
	}

	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}

	if got := e.PendingTierDeletes(); got != 3 {
		t.Fatalf("PendingTierDeletes = %d, want the cap 3", got)
	}

	if lines := fileLines(t, e.config.PendingTierDeletesPath); len(lines) != 3 {
		t.Fatalf("file has %d lines, want 3", len(lines))
	}
}

// RFC-0029 C3 step 8: an S3 outage can outlast the re-pin
// quarantine. If the name is created again before the retry succeeds, the
// namespace + "/" prefix check still passes, and a block path could even be
// the same one; the retry must delete NOTHING and drop the entry.
func TestRetryNeverDeletesAReusedNamesNewObjects(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	ctx := context.Background()
	old := s3Block(t, e, s3, "ns", "same", 0)

	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	// The name is created again and its data reaches the tier, under the very
	// same key (the worst case: nothing about the path tells the two apart).
	fill(t, e, "ns", 0, 12, 4)
	if p := s3Block(t, e, s3, "ns", "same", 100); p != old {
		t.Fatal("test setup: the new object must reuse the old key")
	}

	s3.failWith(nil)
	if left := e.retryTierDeletes(ctx); left != 0 {
		t.Fatalf("%d entries remain; an entry for a reused name is dropped", left)
	}

	mustHave(t, s3.memTier, old, true)
	verifyPrefix(t, e, "ns", 12)
}

// After a restart the generation is gone, so the namespace-absent check
// alone must hold the same line.
func TestRetryAfterARestartNeverDeletesAReusedName(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	s3 := newFlakyTier()
	e.s3 = s3
	ctx := context.Background()
	old := s3Block(t, e, s3, "ns", "same", 0)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	fill(t, e, "ns", 0, 12, 4)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e2 := retryEngine(t, dir)
	defer e2.Close()
	e2.s3 = s3
	if _, err := s3.Write(ctx, old, strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}

	s3.failWith(nil)
	if left := e2.retryTierDeletes(ctx); left != 0 {
		t.Fatalf("%d entries remain", left)
	}

	mustHave(t, s3.memTier, old, true)
}

// The generation check on its own: the namespace is absent, but it was
// deleted again after a reuse (the generation moved with no restamp), so the
// old entry is not run.
func TestRetryDropsAnEntryFromAnEarlierGeneration(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	ctx := context.Background()
	p := s3Block(t, e, s3, "ns", "b1", 0)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	e.beginDelete("ns") // a later incarnation was created and deleted; no restamp
	e.endDelete("ns")
	s3.failWith(nil)
	if left := e.retryTierDeletes(ctx); left != 0 {
		t.Fatalf("%d remain", left)
	}

	mustHave(t, s3.memTier, p, true)
}

// A repeat delete of an ABSENT namespace (the directory re-lists a pending
// delete on every pull) must not orphan the entries the first one left.
func TestRepeatDeleteOfAnAbsentNamespaceKeepsItsEntries(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	ctx := context.Background()
	p := s3Block(t, e, s3, "ns", "b1", 0)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3; i++ {
		if err := e.DeleteNamespace(ctx, "ns"); err != nil {
			t.Fatal(err)
		}
	}

	s3.failWith(nil)
	if left := e.retryTierDeletes(ctx); left != 0 {
		t.Fatalf("%d remain", left)
	}

	mustHave(t, s3.memTier, p, false)
}

// The file is one JSON object per line: a path with a newline or a tab
// round-trips as one entry.
func TestListLinesSurviveNewlinesAndTabs(t *testing.T) {
	file := filepath.Join(t.TempDir(), "list")
	in := []tierEntry{{Namespace: "ns", Path: "ns/a\nb\tc", Gen: 1}, {Namespace: "ns", Path: "ns/d", Gen: 1}}
	if err := appendTierEntries(file, in); err != nil {
		t.Fatal(err)
	}

	if lines := fileLines(t, file); len(lines) != 2 {
		t.Fatalf("%d lines, want 2: %q", len(lines), lines)
	}

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	e := &Engine{logger: quiet}
	got, err := e.openTierRetry(file)
	if err != nil {
		t.Fatal(err)
	}

	if len(got.entries) != 2 || got.entries[0].Path != "ns/a\nb\tc" {
		t.Fatalf("round trip = %+v", got.entries)
	}
}

// deleteArchivedS3Blocks records its failed deletes too, and the retry then
// removes only the namespace's own archived objects.
func TestFailedArchivedS3DeleteIsRecordedAndRetried(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	ctx := context.Background()
	for _, p := range []string{"gone/blocks/a.parquet", "kept/blocks/b.parquet"} {
		if _, err := s3.Write(ctx, p, strings.NewReader("parquet")); err != nil {
			t.Fatal(err)
		}
	}

	archive := filepath.Join(dir, "blocks", "gone", "forked", "t1")
	if err := os.MkdirAll(archive, 0o755); err != nil {
		t.Fatal(err)
	}

	desc := `{"namespace":"gone","s3_blocks":["gone/blocks/a.parquet","kept/blocks/b.parquet"]}`
	if err := os.WriteFile(filepath.Join(archive, "ARCHIVE.json"), []byte(desc), 0o644); err != nil {
		t.Fatal(err)
	}

	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(ctx, "gone"); err != nil {
		t.Fatal(err)
	}

	if got := e.PendingTierDeletes(); got != 1 {
		t.Fatalf("PendingTierDeletes = %d, want 1 (the sibling's path is never listed)", got)
	}

	s3.failWith(nil)
	if left := e.retryTierDeletes(ctx); left != 0 {
		t.Fatalf("%d remain", left)
	}

	mustHave(t, s3.memTier, "gone/blocks/a.parquet", false)
	mustHave(t, s3.memTier, "kept/blocks/b.parquet", true)
}

// deleteCountingTier counts the deletes that reach a flakyTier.
type deleteCountingTier struct {
	*flakyTier
	deletes atomic.Int32
}

func (c *deleteCountingTier) Delete(ctx context.Context, path string) error {
	c.deletes.Add(1)
	return c.flakyTier.Delete(ctx, path)
}

// A pass stops at the first tier delete that fails: with the tier still
// down, timing out on every entry would make one pass last entries x
// tierRetryDeleteTimeout, holding namespace locks all the while, and the
// loop's backoff would never apply.
func TestAPassStopsAtTheFirstTierFailure(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := &deleteCountingTier{flakyTier: newFlakyTier()}
	e.s3 = s3
	ctx := context.Background()
	for _, ns := range []string{"a", "b"} {
		for i, id := range []string{"b1", "b2", "b3"} {
			s3Block(t, e, s3.memTier, ns, ns+id, int64(5*i))
		}
	}

	s3.failWith(errS3Down)
	for _, ns := range []string{"a", "b"} {
		if err := e.DeleteNamespace(ctx, ns); err != nil {
			t.Fatal(err)
		}
	}

	s3.deletes.Store(0)
	if left := e.retryTierDeletes(ctx); left != 6 {
		t.Fatalf("%d remain, want all 6 kept", left)
	}

	if n := s3.deletes.Load(); n != 1 {
		t.Fatalf("a pass against a down tier tried %d deletes, want 1", n)
	}

	s3.failWith(nil)
	if left := e.retryTierDeletes(ctx); left != 0 {
		t.Fatalf("with the tier back %d remain, want 0", left)
	}
}

// A crash can cut the last append short, leaving a line with no newline.
// The engine repairs the file when it opens it, so the next append starts
// on a line of its own and survives the following restart.
// Two cuts: mid-line, and after a whole line but before its newline.
func TestATornTailDoesNotSwallowTheNextEntry(t *testing.T) {
	line := `{"ns":"old","path":"old/blocks/a.parquet","gen":1}`
	t.Run("mid-line", func(t *testing.T) { tornTailCase(t, line+"\n"+`{"ns":"old","path":"old/blo`, 1) })
	t.Run("before-newline", func(t *testing.T) { tornTailCase(t, line, 1) })
}

func tornTailCase(t *testing.T, torn string, loaded int) {
	dir := t.TempDir()
	file := filepath.Join(dir, "pending-tier-deletes")
	if err := os.WriteFile(file, []byte(torn), 0o600); err != nil {
		t.Fatal(err)
	}

	e := retryEngine(t, dir)
	if got := e.PendingTierDeletes(); got != loaded {
		t.Fatalf("PendingTierDeletes = %d, want %d", got, loaded)
	}

	s3 := newFlakyTier()
	e.s3 = s3
	s3Block(t, e, s3.memTier, "ns", "b1", 0)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}

	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e2 := retryEngine(t, dir)
	defer e2.Close()
	if got := e2.PendingTierDeletes(); got != loaded+1 {
		t.Fatalf("after a restart PendingTierDeletes = %d, want %d (lines: %q)", got, loaded+1, fileLines(t, file))
	}
}

// stepTier parks every Delete until the test lets one through.
type stepTier struct {
	*memTier
	entered chan string
	step    chan struct{}
}

func (s *stepTier) Delete(ctx context.Context, path string) error {
	s.entered <- path
	select {
	case <-s.step:
	case <-ctx.Done():
		return ctx.Err()
	}

	return s.memTier.Delete(ctx, path)
}

// The retry holds the namespace lock for one entry's check and delete, not
// across many: a writer of the (absent) name gets in between two of them,
// and once it has recreated the name the remaining entries are dropped with
// nothing deleted. The check and the delete of each entry
// stay under one hold, so no recreate can fall between them.
//
// Go's mutex hands off to a waiter only after the waiter woke up one time and
// lost. How many entries pass until then depends on the machine, so there are
// many, and the test asks only that the writer did not wait for all of them.
func TestARetryHoldsTheLockForOneEntryOnly(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	flaky := newFlakyTier()
	e.s3 = flaky
	ctx := context.Background()
	var paths []string
	for i := range 64 {
		paths = append(paths, s3Block(t, e, flaky.memTier, "ns", fmt.Sprintf("b%d", i), int64(5*i)))
	}

	flaky.failWith(errS3Down)
	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	step := &stepTier{memTier: flaky.memTier, entered: make(chan string, len(paths)), step: make(chan struct{})}
	e.s3 = step
	passDone := make(chan int, 1)
	go func() { passDone <- e.retryTierDeletes(ctx) }()

	<-step.entered // the retry is parked inside its first delete
	appended := make(chan error, 1)
	go func() {
		_, err := e.Append(ctx, "ns", []types.Record{{"i": int64(0)}})
		appended <- err
	}()

	steps := 0
	for done := false; !done; {
		time.Sleep(time.Millisecond) // let the writer run: it must stand in line, or wake
		step.step <- struct{}{}
		steps++
		select {
		case err := <-appended:
			if err != nil {
				t.Fatal(err)
			}

			done = true
		case <-step.entered:
		}
	}

	if steps == len(paths) {
		t.Fatalf("the writer waited for all %d tier deletes: the retry holds the lock across them", steps)
	}

	if left := <-passDone; left != 0 {
		t.Fatalf("%d remain, want the rest dropped once the name exists again", left)
	}

	kept := 0
	for _, p := range paths {
		if _, ok := flaky.memTier.get(p); ok {
			kept++
		}
	}

	if kept != len(paths)-steps {
		t.Fatalf("%d objects kept, want %d: nothing is deleted once the name exists again", kept, len(paths)-steps)
	}
}

// A path listed under an earlier generation that fails its delete again under
// a later one (a reused name whose new block took the same key, then was
// deleted while the tier was down) is owed under the NEW generation: the
// entry is restamped, not left to be dropped as stale.
func TestARepeatedFailureOnTheSamePathIsOwedUnderTheNewGeneration(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	s3 := newFlakyTier()
	e.s3 = s3
	ctx := context.Background()
	p := s3Block(t, e, s3, "ns", "same", 0)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	// The name is reused, its new block lands under the same key, and the
	// delete of that incarnation fails on it too.
	fill(t, e, "ns", 0, 12, 4)
	if q := s3Block(t, e, s3, "ns", "same", 100); q != p {
		t.Fatal("test setup: the new object must reuse the old key")
	}

	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	if got := e.PendingTierDeletes(); got != 1 {
		t.Fatalf("PendingTierDeletes = %d, want 1 (one key, owed once)", got)
	}

	s3.failWith(nil)
	if left := e.retryTierDeletes(ctx); left != 0 {
		t.Fatalf("%d entries remain", left)
	}

	mustHave(t, s3.memTier, p, false)
}

// A create of the name that arrives after the retry's absent check waits
// until that entry's tier delete is done, so no new object can fall between
// the check and the delete; once it has run, the new name's objects are
// never touched (a review found this).
func TestACreateDuringARetryDeleteWaitsAndKeepsItsObjects(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	defer e.Close()
	flaky := newFlakyTier()
	e.s3 = flaky
	ctx := context.Background()
	old := s3Block(t, e, flaky.memTier, "ns", "same", 0)

	flaky.failWith(errS3Down)
	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	step := &stepTier{memTier: flaky.memTier, entered: make(chan string, 1), step: make(chan struct{})}
	e.s3 = step
	passDone := make(chan int, 1)
	go func() { passDone <- e.retryTierDeletes(ctx) }()

	<-step.entered // past the absent check, parked inside the delete
	appended := make(chan error, 1)
	go func() {
		_, err := e.Append(ctx, "ns", []types.Record{{"i": int64(0)}})
		appended <- err
	}()

	select {
	case err := <-appended:
		t.Fatalf("the create finished (err %v) while the retry's delete was in flight; it must wait for the lock", err)
	case <-time.After(50 * time.Millisecond):
	}

	step.step <- struct{}{}
	if err := <-appended; err != nil {
		t.Fatal(err)
	}

	if left := <-passDone; left != 0 {
		t.Fatalf("%d remain, want 0", left)
	}

	mustHave(t, flaky.memTier, old, false)

	// The new name's data reaches the tier under the very same key; no
	// later pass touches it.
	e.s3 = flaky
	fill(t, e, "ns", 1, 12, 4)
	if p := s3Block(t, e, flaky.memTier, "ns", "same", 100); p != old {
		t.Fatal("test setup: the new object must reuse the old key")
	}

	if left := e.retryTierDeletes(ctx); left != 0 {
		t.Fatalf("%d remain, want 0", left)
	}

	mustHave(t, flaky.memTier, old, true)
	verifyPrefix(t, e, "ns", 12)
}

// A line written twice (a crash between an append and a rewrite) loads as
// one entry.
func TestADuplicatedLineLoadsOnce(t *testing.T) {
	dir := t.TempDir()
	e := retryEngine(t, dir)
	s3 := newFlakyTier()
	e.s3 = s3
	s3Block(t, e, s3, "ns", "b1", 0)
	s3.failWith(errS3Down)
	if err := e.DeleteNamespace(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}

	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(dir, "pending-tier-deletes")
	lines := fileLines(t, file)
	if len(lines) != 1 {
		t.Fatalf("test setup: %d lines, want 1", len(lines))
	}

	if err := os.WriteFile(file, []byte(lines[0]+"\n"+lines[0]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	e2 := retryEngine(t, dir)
	defer e2.Close()
	if got := e2.PendingTierDeletes(); got != 1 {
		t.Fatalf("PendingTierDeletes = %d after loading a duplicated line, want 1", got)
	}
}
