package access

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// slowBlocks is a BlockSource whose every block fetch takes delay (or
// until its context ends), counting fetches and the most that ran at once.
type slowBlocks struct {
	manifest Manifest
	delay    time.Duration

	mu       sync.Mutex
	fetches  map[string]int
	running  int
	maxAtOne int

	// onFetch, when set, runs inside each fetch (before the write).
	onFetch func(ref BlockRef)
}

func (s *slowBlocks) Manifest(context.Context, Member, string) (Manifest, error) {
	return s.manifest, nil
}

func (s *slowBlocks) FetchBlock(ctx context.Context, _ Member, _ string, ref BlockRef, dest string) error {
	s.mu.Lock()
	if s.fetches == nil {
		s.fetches = map[string]int{}
	}
	s.fetches[ref.ID]++
	s.running++
	if s.running > s.maxAtOne {
		s.maxAtOne = s.running
	}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.running--
		s.mu.Unlock()
	}()

	s.mu.Lock()
	delay := s.delay
	s.mu.Unlock()

	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return fmt.Errorf("fetch stream: %w", ctx.Err())
	}

	if s.onFetch != nil {
		s.onFetch(ref)
	}

	return os.WriteFile(dest, []byte("parquet-bytes-"+ref.ID), 0o644)
}

func (s *slowBlocks) fetchCounts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for k, v := range s.fetches {
		out[k] = v
	}

	return out
}

// manifestOf answers a manifest of n blocks of 100 rows each.
func manifestOf(n int) Manifest {
	m := Manifest{Watermark: int64(n * 100)}
	for i := 0; i < n; i++ {
		m.Blocks = append(m.Blocks, BlockRef{ID: fmt.Sprintf("b%02d", i), RowStart: int64(i * 100), RowEnd: int64(i*100 + 99)})
	}

	return m
}

func newSlowLayer(t *testing.T, blocks BlockSource) *Layer {
	t.Helper()
	l, err := New(t.TempDir(), 1, fixedPlacement{m: Member{ID: "m-0"}}, blocks, fakeTail{head: 0})
	if err != nil {
		t.Fatal(err)
	}

	l.RefreshDebounce = 0
	return l
}

// waitIdle waits until the namespace has no running fill.
func waitIdle(t *testing.T, l *Layer, ns string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		l.fillMu.Lock()
		_, running := l.fills[ns]
		l.fillMu.Unlock()
		if !running {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatal("the background fill did not finish")
}

// TestFill_ColdNamespaceOutlivesTheDeadline is the production symptom: a
// cold namespace whose fetch takes longer than the query's deadline. The
// query is answered with a WarmingError that counts the ready blocks, the
// fetch goes on without it, and the next query is served from the cache
// without a second fetch of any block.
func TestFill_ColdNamespaceOutlivesTheDeadline(t *testing.T) {
	blocks := &slowBlocks{manifest: manifestOf(8), delay: 40 * time.Millisecond}
	l := newSlowLayer(t, blocks)
	l.FetchConcurrency = 2

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := l.OpenView(ctx, "ns", nil, 1)

	var warming *WarmingError
	if !errors.As(err, &warming) {
		t.Fatalf("a cold fetch past the deadline must answer a WarmingError, got %v", err)
	}

	if warming.Total != 8 || warming.Ready >= 8 {
		t.Fatalf("progress = %d of %d, want fewer than 8 of 8", warming.Ready, warming.Total)
	}

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the WarmingError must carry the deadline as its cause, got %v", err)
	}

	waitIdle(t, l, "ns")
	v, err := l.OpenView(context.Background(), "ns", nil, 1)
	if err != nil {
		t.Fatalf("the query after the fill must succeed: %v", err)
	}

	defer v.Close()
	if len(v.BlockFiles) != 8 {
		t.Fatalf("view binds %d blocks, want 8", len(v.BlockFiles))
	}

	for id, n := range blocks.fetchCounts() {
		if n != 1 {
			t.Fatalf("block %s fetched %d times, want once (the fill must not restart)", id, n)
		}
	}

	if blocks.maxAtOne > 2 {
		t.Fatalf("%d fetches ran at once, want at most FetchConcurrency=2", blocks.maxAtOne)
	}
}

// TestFill_ConcurrentQueriesShareOneFetch: queries that arrive together on
// one cold namespace wait on the SAME fetch of each block.
func TestFill_ConcurrentQueriesShareOneFetch(t *testing.T) {
	blocks := &slowBlocks{manifest: manifestOf(6), delay: 20 * time.Millisecond}
	l := newSlowLayer(t, blocks)

	var wg sync.WaitGroup
	var failures atomic.Int32
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := l.OpenView(context.Background(), "ns", nil, 1)
			if err != nil {
				failures.Add(1)
				return
			}

			v.Close()
		}()
	}

	wg.Wait()
	if failures.Load() != 0 {
		t.Fatalf("%d concurrent queries failed", failures.Load())
	}

	counts := blocks.fetchCounts()
	if len(counts) != 6 {
		t.Fatalf("fetched %d distinct blocks, want 6", len(counts))
	}

	for id, n := range counts {
		if n != 1 {
			t.Fatalf("block %s fetched %d times by 5 concurrent queries, want once", id, n)
		}
	}
}

// TestFill_StopsWhenTheCacheCannotHoldTheNamespace: when the cache evicts
// a block the same fill landed, the fill stops with ErrCacheTooSmall
// instead of fetching the rest only to evict the start again.
func TestFill_StopsWhenTheCacheCannotHoldTheNamespace(t *testing.T) {
	blocks := &slowBlocks{manifest: manifestOf(6), delay: time.Millisecond}
	l := newSlowLayer(t, blocks)
	l.FetchConcurrency = 1

	// Simulate a full cache: each fetch after the first evicts the block
	// fetched before it, which is what the LRU does when it has nothing
	// older to evict.
	var previous string
	blocks.onFetch = func(ref BlockRef) {
		if previous != "" {
			l.cache.Drop(blockKey("ns", previous))
		}

		previous = ref.ID
	}

	_, err := l.OpenView(context.Background(), "ns", nil, 1)
	if !errors.Is(err, ErrCacheTooSmall) {
		t.Fatalf("want ErrCacheTooSmall, got %v", err)
	}

	waitIdle(t, l, "ns")
	if n := len(blocks.fetchCounts()); n >= 6 {
		t.Fatalf("the fill fetched %d blocks after the cache proved too small, want it stopped early", n)
	}
}

// TestFill_BoundedByFillTimeout: a fill cannot run forever. A source that
// never answers is cut at FillTimeout, and its flights end with an error.
func TestFill_BoundedByFillTimeout(t *testing.T) {
	blocks := &slowBlocks{manifest: manifestOf(2), delay: time.Hour}
	l := newSlowLayer(t, blocks)
	l.FillTimeout = 30 * time.Millisecond

	_, err := l.OpenView(context.Background(), "ns", nil, 1)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the fill's own deadline, got %v", err)
	}

	waitIdle(t, l, "ns")
}

// TestFill_ForkCancelsTheFill: a term change stops the running fill (its
// blocks belong to the old manifest) and a block it fetched after the
// cancel is never added to the cache.
func TestFill_ForkCancelsTheFill(t *testing.T) {
	blocks := &slowBlocks{manifest: manifestOf(2), delay: time.Hour}
	l := newSlowLayer(t, blocks)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := l.OpenView(ctx, "ns", nil, 1); err == nil {
		t.Fatal("want a WarmingError")
	}

	// Term 2: the manifest re-check cancels the term-1 fill.
	blocks.mu.Lock()
	blocks.delay = time.Millisecond
	blocks.mu.Unlock()
	v, err := l.OpenView(context.Background(), "ns", nil, 2)
	if err != nil {
		t.Fatalf("the query after the fork must start a fresh fill: %v", err)
	}

	v.Close()
}

// TestOpenSchemaView_FetchesOnlyTheNewestBlock: DESCRIBE rows needs the
// column list, not every block — the schema view fetches the newest
// sealed block alone and still binds the tail and the true head.
func TestOpenSchemaView_FetchesOnlyTheNewestBlock(t *testing.T) {
	blocks := &slowBlocks{manifest: manifestOf(20), delay: time.Millisecond}
	l, err := New(t.TempDir(), 1, fixedPlacement{m: Member{ID: "m-0"}}, blocks, fakeTail{head: 2050})
	if err != nil {
		t.Fatal(err)
	}

	v, err := l.OpenSchemaView(context.Background(), "ns", nil, 1)
	if err != nil {
		t.Fatal(err)
	}

	counts := blocks.fetchCounts()
	if len(counts) != 1 || counts["b19"] != 1 {
		t.Fatalf("schema view fetched %v, want only the newest block b19", counts)
	}

	if len(v.BlockFiles) != 1 || v.SealedBlocks != 20 || v.TailFile == "" || v.AsOfHead != 2050 {
		t.Fatalf("schema view = %d of %d blocks, tail %q, head %d; want 1 of 20, a tail, 2050", len(v.BlockFiles), v.SealedBlocks, v.TailFile, v.AsOfHead)
	}
	v.Close()

	// Once the namespace is warm, the schema view binds every block (their
	// footers give the whole union) and still fetches nothing more.
	full, err := l.OpenView(context.Background(), "ns", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	full.Close()

	warm, err := l.OpenSchemaView(context.Background(), "ns", nil, 1)
	if err != nil {
		t.Fatal(err)
	}

	defer warm.Close()
	if len(warm.BlockFiles) != 20 {
		t.Fatalf("warm schema view binds %d blocks, want all 20", len(warm.BlockFiles))
	}

	for id, n := range blocks.fetchCounts() {
		if n != 1 {
			t.Fatalf("block %s fetched %d times", id, n)
		}
	}
}

// TestFill_TooSmallIsNotForgottenByTheNextFill: once a namespace has
// proved too large for the cache, a later query must not re-fetch block
// after block until its deadline (each new fill's budget check sees only
// its own landings). A block that was cached earlier in the same call and
// is gone again ends the call with ErrCacheTooSmall.
func TestFill_TooSmallIsNotForgottenByTheNextFill(t *testing.T) {
	blocks := &slowBlocks{manifest: manifestOf(6), delay: time.Millisecond}
	l := newSlowLayer(t, blocks)
	l.FetchConcurrency = 1

	// A cache with room for 5 of the 6 blocks: each landing past 5 evicts
	// the least recently landed one.
	var mu sync.Mutex
	var order []string
	blocks.onFetch = func(ref BlockRef) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, ref.ID)
		if len(order) > 5 {
			l.cache.Drop(blockKey("ns", order[0]))
			order = order[1:]
		}
	}

	if _, err := l.OpenView(context.Background(), "ns", nil, 1); !errors.Is(err, ErrCacheTooSmall) {
		t.Fatalf("first query: want ErrCacheTooSmall, got %v", err)
	}

	waitIdle(t, l, "ns")
	before := 0
	for _, n := range blocks.fetchCounts() {
		before += n
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := l.OpenView(ctx, "ns", nil, 1)
	if !errors.Is(err, ErrCacheTooSmall) {
		t.Fatalf("second query: want ErrCacheTooSmall, got %v", err)
	}

	waitIdle(t, l, "ns")
	after := 0
	for _, n := range blocks.fetchCounts() {
		after += n
	}

	if after-before > 3 {
		t.Fatalf("second query fetched %d blocks before refusing, want a handful (no thrash)", after-before)
	}
}
