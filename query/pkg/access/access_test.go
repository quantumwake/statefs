package access

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// fakeBlocks serves a scripted manifest and counts fetches — the oracle
// for fetch-once and fork-invalidation behaviour.
type fakeBlocks struct {
	manifest Manifest
	fetches  map[string]int
	mu       sync.Mutex // the background fill fetches from several goroutines
}

func (f *fakeBlocks) Manifest(context.Context, Member, string) (Manifest, error) {
	return f.manifest, nil
}

func (f *fakeBlocks) FetchBlock(_ context.Context, _ Member, _ string, ref BlockRef, dest string) error {
	f.mu.Lock()
	if f.fetches == nil {
		f.fetches = map[string]int{}
	}
	f.fetches[ref.ID]++
	f.mu.Unlock()
	return os.WriteFile(dest, []byte("parquet-bytes-"+ref.ID), 0o644)
}

type fakeTail struct{ head int64 }

func (f fakeTail) WriteTail(_ context.Context, _ Member, _ string, from int64, dest string) (int64, error) {
	if f.head > from {
		return f.head, os.WriteFile(dest, []byte("{\"tail\":true}\n"), 0o644)
	}
	return f.head, nil
}

func (f fakeTail) Head(context.Context, Member, string) (int64, error) { return f.head, nil }

type fixedPlacement struct{ m Member }

func (p fixedPlacement) Pick(string, []Member) (Member, error) { return p.m, nil }

func newTestLayer(t *testing.T, blocks *fakeBlocks, tail TailSource) *Layer {
	t.Helper()
	l, err := New(t.TempDir(), 1, fixedPlacement{m: Member{ID: "m-0"}}, blocks, tail)
	if err != nil {
		t.Fatal(err)
	}
	l.RefreshDebounce = 0 // tests drive refresh explicitly
	return l
}

// A block is fetched ONCE; later views reuse the cached file (the whole
// point of the layer — repeat queries stop paying materialization).
func TestOpenView_BlocksFetchedOnce(t *testing.T) {
	blocks := &fakeBlocks{manifest: Manifest{
		Blocks:    []BlockRef{{ID: "b1", RowEnd: 100}, {ID: "b2", RowStart: 100, RowEnd: 200}},
		Watermark: 200,
	}}
	l := newTestLayer(t, blocks, fakeTail{head: 250})

	for i := 0; i < 3; i++ {
		v, err := l.OpenView(context.Background(), "ns", nil, 7)
		if err != nil {
			t.Fatal(err)
		}
		if len(v.BlockFiles) != 2 || v.TailFile == "" || v.AsOfHead != 250 || v.AsOfTerm != 7 {
			t.Fatalf("view #%d: %+v", i, v)
		}
		v.Close()
	}

	if blocks.fetches["b1"] != 1 || blocks.fetches["b2"] != 1 {
		t.Fatalf("blocks must be fetched exactly once, got %v", blocks.fetches)
	}
}

// An empty tail (head == watermark) yields no tail file — the blocks are
// the whole namespace.
func TestOpenView_EmptyTail(t *testing.T) {
	blocks := &fakeBlocks{manifest: Manifest{Blocks: []BlockRef{{ID: "b1"}}, Watermark: 100}}
	l := newTestLayer(t, blocks, fakeTail{head: 100})

	v, err := l.OpenView(context.Background(), "ns", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if v.TailFile != "" {
		t.Fatalf("empty tail must yield no tail file, got %q", v.TailFile)
	}
}

// The FORK RULE: a term change drops every cached block of the namespace
// so the next view re-fetches against the new manifest — a query must
// never read stale-fork rows (the P10 bootstrap rule, in cache form).
func TestOpenView_TermChangeInvalidates(t *testing.T) {
	blocks := &fakeBlocks{manifest: Manifest{Blocks: []BlockRef{{ID: "b1"}}, Watermark: 100}}
	l := newTestLayer(t, blocks, fakeTail{head: 100})

	v, err := l.OpenView(context.Background(), "ns", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	cached := v.BlockFiles[0]
	v.Close()

	// Leadership changed (term 2): the cached file must be re-fetched.
	if _, err := l.OpenView(context.Background(), "ns", nil, 2); err != nil {
		t.Fatal(err)
	}
	if blocks.fetches["b1"] != 2 {
		t.Fatalf("term change must re-fetch, got %d fetches", blocks.fetches["b1"])
	}
	if _, err := os.Stat(cached); err == nil {
		// The re-fetch wrote the same path; the point is the DROP happened —
		// asserted by the fetch count above.
		_ = cached
	}
}

// taggedTail writes content that names the watermark it was scanned from,
// so a test can tell two views' tail files apart by content, not just by
// path.
type taggedTail struct{}

func (taggedTail) WriteTail(_ context.Context, _ Member, _ string, from int64, dest string) (int64, error) {
	return from + 10, os.WriteFile(dest, []byte(fmt.Sprintf("from=%d\n", from)), 0o644)
}

func (taggedTail) Head(context.Context, Member, string) (int64, error) { return 0, nil }

// fixedManifest is a BlockSource with no blocks at all — everything is
// tail — so TestOpenView_ConcurrentViewsGetOwnTailFile can isolate I1 to
// the tail file alone.
type fixedManifest struct{ watermark int64 }

func (m fixedManifest) Manifest(context.Context, Member, string) (Manifest, error) {
	return Manifest{Watermark: m.watermark}, nil
}

func (fixedManifest) FetchBlock(context.Context, Member, string, BlockRef, string) error {
	return fmt.Errorf("no blocks to fetch")
}

// TestOpenView_ConcurrentViewsGetOwnTailFile is the I1 oracle: two views
// opened on the SAME namespace — one as if a seal had already moved the
// watermark past the other's — must never share a tail path. Before the
// fix both writes landed on nsDir/tail.jsonl; whichever OpenView's
// WriteTail ran last would truncate the other's file out from under it,
// and the older view's still-open DuckDB would then join the newer
// content against positions numbered from the OLDER watermark.
func TestOpenView_ConcurrentViewsGetOwnTailFile(t *testing.T) {
	root := t.TempDir()
	placement := fixedPlacement{m: Member{ID: "m-0"}}

	l1, err := New(root, 1, placement, fixedManifest{watermark: 0}, taggedTail{})
	if err != nil {
		t.Fatal(err)
	}
	l1.RefreshDebounce = 0

	l2, err := New(root, 1, placement, fixedManifest{watermark: 50}, taggedTail{})
	if err != nil {
		t.Fatal(err)
	}
	l2.RefreshDebounce = 0

	var v1, v2 *View
	var err1, err2 error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); v1, err1 = l1.OpenView(context.Background(), "ns", nil, 1) }()
	go func() { defer wg.Done(); v2, err2 = l2.OpenView(context.Background(), "ns", nil, 1) }()
	wg.Wait()

	if err1 != nil || err2 != nil {
		t.Fatalf("open errors: %v / %v", err1, err2)
	}

	if v1.TailFile == "" || v2.TailFile == "" {
		t.Fatalf("both views must get a tail file, got %q and %q", v1.TailFile, v2.TailFile)
	}

	if v1.TailFile == v2.TailFile {
		t.Fatalf("views on one namespace must never share a tail file, both got %q", v1.TailFile)
	}

	// Each view's own positions: its tail's content and TailStart must
	// reflect the watermark IT was opened at, not the other view's.
	if v1.TailStart != 0 || v2.TailStart != 50 {
		t.Fatalf("TailStart = %d / %d, want 0 / 50", v1.TailStart, v2.TailStart)
	}

	b1, err := os.ReadFile(v1.TailFile)
	if err != nil || string(b1) != "from=0\n" {
		t.Fatalf("v1 tail content = %q (err %v), want \"from=0\\n\"", b1, err)
	}

	b2, err := os.ReadFile(v2.TailFile)
	if err != nil || string(b2) != "from=50\n" {
		t.Fatalf("v2 tail content = %q (err %v), want \"from=50\\n\"", b2, err)
	}

	// Close is per-view: closing one must not touch the other's file.
	v1.Close()
	if _, err := os.Stat(v1.TailFile); !os.IsNotExist(err) {
		t.Fatalf("v1's tail file must be removed by v1.Close(), stat err = %v", err)
	}

	if _, err := os.Stat(v2.TailFile); err != nil {
		t.Fatalf("v2's tail file must survive v1.Close(): %v", err)
	}

	v2.Close()
	if _, err := os.Stat(v2.TailFile); !os.IsNotExist(err) {
		t.Fatalf("v2's tail file must be removed by v2.Close(), stat err = %v", err)
	}
}

// countingTail records whether the tail was materialized and answers a
// head the manifest's watermark cannot be mistaken for.
type countingTail struct {
	head   int64
	writes int
	heads  int
}

func (c *countingTail) WriteTail(_ context.Context, _ Member, _ string, from int64, dest string) (int64, error) {
	c.writes++
	return c.head, os.WriteFile(dest, []byte("{\"tail\":true}\n"), 0o644)
}

func (c *countingTail) Head(context.Context, Member, string) (int64, error) {
	c.heads++
	return c.head, nil
}

// TestOpenViewForPositions_FetchesOnlyWhatItNeeds is the P1 oracle at the
// access layer: only the blocks that can hold a resolved position are
// fetched, the tail is materialized only when a position reaches the
// watermark — and, crucially, the head the view reports is the MEMBER's
// head either way. Reporting the watermark when the tail is skipped would
// make every selective filter understate the namespace, which is the
// number RFC-0018 §4 has readers compare built_through against.
func TestOpenViewForPositions_FetchesOnlyWhatItNeeds(t *testing.T) {
	manifest := Manifest{
		Blocks:    []BlockRef{{ID: "b0", RowStart: 0, RowEnd: 99}, {ID: "b1", RowStart: 100, RowEnd: 199}},
		Watermark: 200,
	}

	t.Run("below the watermark: one block, no tail, true head", func(t *testing.T) {
		blocks := &fakeBlocks{manifest: manifest}
		tail := &countingTail{head: 275}
		l := newTestLayer(t, blocks, tail)

		v, err := l.OpenViewForPositions(context.Background(), "ns", nil, 1, []int64{150})
		if err != nil {
			t.Fatal(err)
		}

		defer v.Close()
		if len(v.BlockFiles) != 1 || len(v.Blocks) != 1 || v.Blocks[0].ID != "b1" {
			t.Fatalf("view must bind only b1, got %v / %v", v.BlockFiles, v.Blocks)
		}

		if blocks.fetches["b0"] != 0 {
			t.Fatalf("b0 holds no resolved position and must never be fetched, got %d", blocks.fetches["b0"])
		}

		if tail.writes != 0 || v.TailFile != "" {
			t.Fatalf("tail must not be materialized: writes=%d file=%q", tail.writes, v.TailFile)
		}

		if v.AsOfHead != 275 {
			t.Fatalf("AsOfHead = %d, want the member's head 275 (not the watermark)", v.AsOfHead)
		}

		if v.TailStart != 200 {
			t.Fatalf("TailStart = %d, want the manifest watermark 200", v.TailStart)
		}
	})

	t.Run("past the watermark: the tail is written", func(t *testing.T) {
		blocks := &fakeBlocks{manifest: manifest}
		tail := &countingTail{head: 275}
		l := newTestLayer(t, blocks, tail)

		v, err := l.OpenViewForPositions(context.Background(), "ns", nil, 1, []int64{250})
		if err != nil {
			t.Fatal(err)
		}

		defer v.Close()
		if len(v.BlockFiles) != 0 {
			t.Fatalf("no block holds position 250, got %v", v.BlockFiles)
		}

		if tail.writes != 1 || v.TailFile == "" {
			t.Fatalf("tail must be materialized: writes=%d file=%q", tail.writes, v.TailFile)
		}

		if v.AsOfHead != 275 {
			t.Fatalf("AsOfHead = %d, want 275", v.AsOfHead)
		}
	})
}

// A member that contradicts its own manifest — a head BEHIND the watermark
// it just served — must not produce a view claiming rows it holds are past
// its head. The watermark is the floor.
func TestOpenViewForPositions_HeadBehindWatermark(t *testing.T) {
	blocks := &fakeBlocks{manifest: Manifest{
		Blocks:    []BlockRef{{ID: "b0", RowStart: 0, RowEnd: 99}},
		Watermark: 100,
	}}
	l := newTestLayer(t, blocks, &countingTail{head: 7})

	v, err := l.OpenViewForPositions(context.Background(), "ns", nil, 1, []int64{5})
	if err != nil {
		t.Fatal(err)
	}

	defer v.Close()
	if v.AsOfHead != 100 {
		t.Fatalf("AsOfHead = %d, want the watermark 100 as the floor", v.AsOfHead)
	}
}

// ReplicaHash: deterministic per namespace, prefers caught-up followers,
// excludes laggards, falls back to the leader when no follower qualifies.
func TestReplicaHash(t *testing.T) {
	members := []Member{
		{ID: "g-0", Role: "PRIMARY", Status: "ACTIVE"},
		{ID: "g-1", Role: "REPLICA", Status: "ACTIVE", Lag: 0},
		{ID: "g-2", Role: "REPLICA", Status: "ACTIVE", Lag: 50_000}, // too far behind
	}
	r := ReplicaHash{}

	first, err := r.Pick("ns-x", members)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != "g-1" {
		t.Fatalf("want the caught-up follower, got %s", first.ID)
	}

	for i := 0; i < 5; i++ {
		m, _ := r.Pick("ns-x", members)
		if m.ID != first.ID {
			t.Fatal("placement must be deterministic per namespace")
		}
	}

	// No follower qualifies → the leader serves rather than stalling.
	m, err := r.Pick("ns-x", []Member{
		{ID: "g-0", Role: "PRIMARY", Status: "ACTIVE"},
		{ID: "g-2", Role: "REPLICA", Status: "ACTIVE", Lag: 50_000},
	})
	if err != nil || m.ID != "g-0" {
		t.Fatalf("want leader fallback, got %v %v", m, err)
	}

	if _, err := r.Pick("ns-x", []Member{{ID: "g-2", Role: "REPLICA", Status: "DEAD"}}); err == nil {
		t.Fatal("no live member must be an error")
	}
}

// Namespace names become safe directory names (UUIDs pass through).
func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"c836453d-f669-4551-9dfb-1c70e323ee72": "c836453d-f669-4551-9dfb-1c70e323ee72",
		"weird/ns name":                        "weird_ns_name",
	} {
		if got := safeName(in); got != want {
			t.Fatalf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
}

// Cached blocks live under the namespace's own directory inside the root
// (wall 2's allowed_directories boundary).
func TestOpenView_FilesUnderRoot(t *testing.T) {
	blocks := &fakeBlocks{manifest: Manifest{Blocks: []BlockRef{{ID: "b1"}}, Watermark: 10}}
	l := newTestLayer(t, blocks, fakeTail{head: 10})

	v, err := l.OpenView(context.Background(), "my-ns", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	rel, err := filepath.Rel(l.Root, v.BlockFiles[0])
	if err != nil || rel != filepath.Join("my-ns", "b1.parquet") {
		t.Fatalf("block path %q not under root (%v)", v.BlockFiles[0], err)
	}
}

func ExampleReplicaHash() {
	m, _ := ReplicaHash{}.Pick("orders", []Member{
		{ID: "g-0", Role: "PRIMARY", Status: "ACTIVE"},
		{ID: "g-1", Role: "REPLICA", Status: "ACTIVE"},
	})
	fmt.Println(m.ID)
	// Output: g-1
}
