package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// latencyTier wraps an in-memory tier (memTier) and adds a per-Read delay plus
// optional failure injection. It records the PEAK number of Reads in flight at
// once, which is a scheduler-independent proof of parallelism: a sequential
// MaterializeLocal can never push peak above 1. It also sums the time spent
// INSIDE Reads (busy) and the span from the first Read entering to the last
// one leaving (firstIn, lastOut), so a test can measure overlap from the
// fetches alone: busy / span is the average number in flight. Nothing outside
// the Reads (staging to disk, a stalled runner between goroutines) enters
// either number.
type latencyTier struct {
	*memTier
	delay  time.Duration
	failOn string // S3 path whose Read returns an error (empty = none)

	inFlight atomic.Int32
	peak     atomic.Int32
	reads    atomic.Int32
	busy     atomic.Int64 // nanoseconds spent inside Read, summed over every Read
	firstIn  atomic.Int64 // unix nanos the first Read entered (0 = none yet)
	lastOut  atomic.Int64 // unix nanos the latest Read left
}

// span is how long the fetch phase lasted: first Read in, last Read out.
func (l *latencyTier) span() time.Duration {
	return time.Duration(l.lastOut.Load() - l.firstIn.Load())
}

func newLatencyTier(delay time.Duration) *latencyTier {
	return &latencyTier{memTier: newMemTier(), delay: delay}
}

func (l *latencyTier) Read(ctx context.Context, path string) (io.ReadCloser, error) {
	cur := l.inFlight.Add(1)
	for { // record the high-water mark of concurrent reads
		p := l.peak.Load()
		if cur <= p || l.peak.CompareAndSwap(p, cur) {
			break
		}
	}
	defer l.inFlight.Add(-1)
	l.reads.Add(1)

	entered := time.Now()
	l.firstIn.CompareAndSwap(0, entered.UnixNano())
	defer func() {
		left := time.Now()
		l.busy.Add(int64(left.Sub(entered)))
		for { // keep the latest exit
			prev := l.lastOut.Load()
			if left.UnixNano() <= prev || l.lastOut.CompareAndSwap(prev, left.UnixNano()) {
				break
			}
		}
	}()

	if l.delay > 0 {
		select {
		case <-time.After(l.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if path == l.failOn {
		return nil, fmt.Errorf("injected read failure for %s", path)
	}
	return l.memTier.Read(ctx, path)
}

// newPrefetchEngine builds a local engine fronted by the given S3 tier, with an
// explicit MaterializePrefetchConcurrency (0 ⇒ default).
func newPrefetchEngine(tb testing.TB, s3 types.TierStorage, concurrency int) *Engine {
	tb.Helper()
	dir, err := os.MkdirTemp("", "statefs-prefetch-*")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { os.RemoveAll(dir) })

	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.MaterializePrefetchConcurrency = concurrency

	eng, err := NewEngine(cfg, nil)
	if err != nil {
		tb.Fatalf("new engine: %v", err)
	}
	tb.Cleanup(func() { eng.Close() })
	eng.WithS3(s3)
	return eng
}

// seedS3Block writes content to the S3 tier and registers an S3-tier manifest
// block pointing at it (row index i keeps ranges distinct + ordered).
func seedS3Block(tb testing.TB, eng *Engine, s3 types.TierStorage, ns, id string, i int, content []byte) {
	tb.Helper()
	ctx := context.Background()
	path := fmt.Sprintf("%s/blocks/%s.parquet", ns, id)
	if _, err := s3.Write(ctx, path, bytes.NewReader(content)); err != nil {
		tb.Fatalf("seed s3 write: %v", err)
	}
	blk := &types.Block{
		ID:        id,
		Namespace: ns,
		Tier:      types.TierS3,
		Path:      path,
		RowStart:  int64(i),
		RowEnd:    int64(i),
		RowCount:  1,
		Status:    types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
	}
	if err := eng.manifest.InsertBlock(ctx, blk); err != nil {
		tb.Fatalf("seed manifest: %v", err)
	}
}

func TestMaterializePrefetchRunsInParallel(t *testing.T) {
	const (
		n     = 8
		delay = 60 * time.Millisecond
	)
	s3 := newLatencyTier(delay)
	eng := newPrefetchEngine(t, s3, 0) // default concurrency (>= n)
	ns := "state-parallel"

	want := make(map[string][]byte) // staged path content keyed by block path
	for i := 0; i < n; i++ {
		content := []byte(fmt.Sprintf("block-%d-payload", i))
		seedS3Block(t, eng, s3, ns, fmt.Sprintf("blk%02d", i), i, content)
		want[fmt.Sprintf("%s/blocks/blk%02d.parquet", ns, i)] = content
	}

	start := time.Now()
	paths, cleanup, err := eng.MaterializeLocal(context.Background(), ns)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("MaterializeLocal: %v", err)
	}
	defer cleanup()

	if len(paths) != n {
		t.Fatalf("got %d paths, want %d", len(paths), n)
	}
	if s3.reads.Load() != n {
		t.Fatalf("got %d S3 reads, want %d", s3.reads.Load(), n)
	}
	// Core parallelism proof: a sequential stage cannot exceed peak 1.
	if peak := s3.peak.Load(); peak < 2 {
		t.Fatalf("peak concurrent S3 reads = %d; expected >= 2 (fetches did not overlap)", peak)
	}
	// Overlap proof by measurement: the time spent inside the fetches,
	// divided by the span of the fetch phase, is the average number in
	// flight. The peak check above proves SOME overlap; this guards against
	// a stage that serialises while still touching two fetches at once
	// (average 2). With the default concurrency of 8 the average is close
	// to 8, so "more than 3" leaves a wide margin on both sides.
	//
	// Both numbers come from inside the Reads. Two earlier forms compared
	// the stage's WALL CLOCK with a budget (n*delay, then the busy time)
	// and failed builds that overlapped correctly, because a loaded CI
	// runner spends the wall clock outside the fetches: 988 ms with all
	// eight in flight together (2026-09-20), then 424 ms for 542 ms of
	// fetching on a two-core runner the same day.
	if busy, span := time.Duration(s3.busy.Load()), s3.span(); span*3 >= busy {
		t.Fatalf("fetch phase lasted %v for %v spent inside fetches (average %.1f in flight; stage took %v) — fetches not overlapped",
			span, busy, float64(busy)/float64(span), elapsed)
	}

	// Order + content: paths[i] must correspond to ListBlocks order, and each
	// staged file must hold the bytes we stored for that block.
	blocks, err := eng.manifest.ListBlocks(context.Background(), ns)
	if err != nil {
		t.Fatalf("list blocks: %v", err)
	}
	for i, p := range paths {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read staged path %s: %v", p, err)
		}
		expect := want[blocks[i].Path]
		if !bytes.Equal(got, expect) {
			t.Fatalf("path[%d] (%s) content = %q, want %q (order not preserved?)", i, p, got, expect)
		}
	}
}

func TestMaterializePrefetchRespectsConcurrencyLimit(t *testing.T) {
	const (
		n     = 6
		limit = 2
		delay = 40 * time.Millisecond
	)
	s3 := newLatencyTier(delay)
	eng := newPrefetchEngine(t, s3, limit)
	ns := "state-limited"
	for i := 0; i < n; i++ {
		seedS3Block(t, eng, s3, ns, fmt.Sprintf("blk%02d", i), i, []byte(fmt.Sprintf("p%d", i)))
	}

	_, cleanup, err := eng.MaterializeLocal(context.Background(), ns)
	if err != nil {
		t.Fatalf("MaterializeLocal: %v", err)
	}
	defer cleanup()

	if peak := s3.peak.Load(); peak > limit {
		t.Fatalf("peak concurrent S3 reads = %d; exceeded configured limit %d", peak, limit)
	}
	if peak := s3.peak.Load(); peak < limit {
		t.Fatalf("peak concurrent S3 reads = %d; expected to reach the limit %d", peak, limit)
	}
}

func TestMaterializePrefetchErrorPropagates(t *testing.T) {
	const n = 5
	s3 := newLatencyTier(5 * time.Millisecond)
	eng := newPrefetchEngine(t, s3, 0)
	ns := "state-err"
	for i := 0; i < n; i++ {
		seedS3Block(t, eng, s3, ns, fmt.Sprintf("blk%02d", i), i, []byte("payload"))
	}
	// Make one block's S3 read fail; MaterializeLocal must surface an error
	// (not panic, not return partial paths).
	s3.failOn = fmt.Sprintf("%s/blocks/blk02.parquet", ns)

	paths, cleanup, err := eng.MaterializeLocal(context.Background(), ns)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil {
		t.Fatalf("expected error from failed block staging, got nil (paths=%v)", paths)
	}
	if paths != nil {
		t.Fatalf("expected nil paths on error, got %v", paths)
	}
}
