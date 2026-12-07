package access

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// refusingPlacement has no member to offer.
type refusingPlacement struct{}

func (refusingPlacement) Pick(string, []Member) (Member, error) {
	return Member{}, errors.New("no live member can serve reads")
}

// scriptedBlocks answers a manifest or its error, and fails the fetch of
// one named block.
type scriptedBlocks struct {
	fakeBlocks
	manifestErr error
	failFetch   string
	manifests   int
}

func (s *scriptedBlocks) Manifest(ctx context.Context, m Member, ns string) (Manifest, error) {
	s.manifests++
	if s.manifestErr != nil {
		return Manifest{}, s.manifestErr
	}

	return s.fakeBlocks.Manifest(ctx, m, ns)
}

func (s *scriptedBlocks) FetchBlock(ctx context.Context, m Member, ns string, ref BlockRef, dest string) error {
	if ref.ID == s.failFetch {
		return errors.New("member closed the stream")
	}

	return s.fakeBlocks.FetchBlock(ctx, m, ns, ref, dest)
}

// failingTail fails the tail scan after writing part of it, or fails Head.
type failingTail struct{ headErr error }

func (failingTail) WriteTail(_ context.Context, _ Member, _ string, _ int64, dest string) (int64, error) {
	_ = os.WriteFile(dest, []byte("{\"half\":"), 0o644)
	return 0, errors.New("scan interrupted")
}

func (f failingTail) Head(context.Context, Member, string) (int64, error) { return 0, f.headErr }

func twoBlocks() Manifest {
	return Manifest{
		Blocks:    []BlockRef{{ID: "b0", RowStart: 0, RowEnd: 99}, {ID: "b1", RowStart: 100, RowEnd: 199}},
		Watermark: 200,
	}
}

// TestOpenView_RefusalsSayWhichStepFailed: a view that cannot be built
// answers no view, and the error names the step (placement, manifest,
// block fetch, tail, head), so an operator knows which member to look at.
func TestOpenView_RefusalsSayWhichStepFailed(t *testing.T) {
	ctx := context.Background()

	l, _ := New(t.TempDir(), 1, refusingPlacement{}, &scriptedBlocks{}, fakeTail{})
	if v, err := l.OpenView(ctx, "ns", nil, 1); v != nil || err == nil || !strings.HasPrefix(err.Error(), "read placement:") {
		t.Fatalf("placement refusal: view %v, err %v", v, err)
	}

	l = newTestLayer(t, nil, fakeTail{})
	l.Blocks = &scriptedBlocks{manifestErr: errors.New("feed unavailable")}
	if v, err := l.OpenView(ctx, "ns", nil, 1); v != nil || err == nil || !strings.HasPrefix(err.Error(), "manifest:") {
		t.Fatalf("manifest refusal: view %v, err %v", v, err)
	}

	l.Blocks = &scriptedBlocks{fakeBlocks: fakeBlocks{manifest: twoBlocks()}, failFetch: "b1"}
	if v, err := l.OpenView(ctx, "ns", nil, 1); v != nil || err == nil || !strings.Contains(err.Error(), "fetch block b1") {
		t.Fatalf("fetch refusal: view %v, err %v", v, err)
	}

	l.Blocks = &scriptedBlocks{fakeBlocks: fakeBlocks{manifest: twoBlocks()}}
	l.Tail = failingTail{}
	if v, err := l.OpenView(ctx, "ns", nil, 1); v != nil || err == nil || !strings.HasPrefix(err.Error(), "tail:") {
		t.Fatalf("tail refusal: view %v, err %v", v, err)
	}

	l.Tail = failingTail{headErr: errors.New("member gone")}
	if v, err := l.OpenViewForPositions(ctx, "ns", nil, 1, []int64{5}); v != nil || err == nil || !strings.HasPrefix(err.Error(), "head:") {
		t.Fatalf("head refusal: view %v, err %v", v, err)
	}
}

// TestOpenView_FailedTailLeavesNoFile: the tail file is unique to its view
// and removed on every exit. A scan that fails part-way must not leave
// its half-written JSONL behind in the namespace's cache directory.
func TestOpenView_FailedTailLeavesNoFile(t *testing.T) {
	l := newTestLayer(t, &fakeBlocks{manifest: twoBlocks()}, failingTail{})
	if _, err := l.OpenView(context.Background(), "ns", nil, 1); err == nil {
		t.Fatal("a failed tail scan built a view")
	}

	tails, _ := filepath.Glob(filepath.Join(l.Root, "ns", "tail-*.jsonl"))
	if len(tails) != 0 {
		t.Fatalf("failed tail scan left %v", tails)
	}
}

// TestView_CloseRemovesItsTail: a bound tail lives exactly as long as its
// view; the blocks stay cached for the next query.
func TestView_CloseRemovesItsTail(t *testing.T) {
	l := newTestLayer(t, &fakeBlocks{manifest: twoBlocks()}, fakeTail{head: 250})
	v, err := l.OpenView(context.Background(), "ns", nil, 1)
	if err != nil {
		t.Fatal(err)
	}

	if v.TailFile == "" || v.TailWatermark() != 200 {
		t.Fatalf("tail %q from %d; want a tail from the watermark 200", v.TailFile, v.TailWatermark())
	}

	v.Close()
	if _, err := os.Stat(v.TailFile); !os.IsNotExist(err) {
		t.Fatalf("tail file survives Close: %v", err)
	}

	for _, f := range v.BlockFiles {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("Close removed a cached block: %v", err)
		}
	}

	(&View{}).Close() // a view with nothing to release closes quietly
}

// TestOpenView_ManifestDebounce: inside the debounce window a view reuses
// the manifest it has (no round trip per query); a term change is never
// debounced, because the fork rule must see it.
func TestOpenView_ManifestDebounce(t *testing.T) {
	ctx := context.Background()
	blocks := &scriptedBlocks{fakeBlocks: fakeBlocks{manifest: twoBlocks()}}
	l := newTestLayer(t, nil, fakeTail{head: 200})
	l.Blocks = blocks
	l.RefreshDebounce = time.Hour

	for range 3 {
		v, err := l.OpenView(ctx, "ns", nil, 1)
		if err != nil {
			t.Fatal(err)
		}
		v.Close()
	}

	if blocks.manifests != 1 {
		t.Fatalf("%d manifest round trips inside the window, want 1", blocks.manifests)
	}

	v, err := l.OpenView(ctx, "ns", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	v.Close()

	if blocks.manifests != 2 {
		t.Fatalf("a new term reused the old manifest (%d round trips)", blocks.manifests)
	}
}

// TestOpenView_TruncationDropsCachedBlocks: a manifest whose watermark went
// BACKWARDS (the namespace was truncated, or a fork was rolled back) drops
// every cached block, under the same term: the next view re-fetches
// rather than binding rows the member no longer holds.
func TestOpenView_TruncationDropsCachedBlocks(t *testing.T) {
	ctx := context.Background()
	blocks := &fakeBlocks{manifest: twoBlocks()}
	l := newTestLayer(t, blocks, fakeTail{head: 200})

	v, err := l.OpenView(ctx, "ns", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	v.Close()

	// Same term, a shorter history: b1 is gone, b0 must be fetched again.
	blocks.manifest = Manifest{Blocks: []BlockRef{{ID: "b0", RowStart: 0, RowEnd: 99}}, Watermark: 100}
	v, err = l.OpenView(ctx, "ns", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	if blocks.fetches["b0"] != 2 {
		t.Fatalf("b0 fetched %d times; truncation must drop the cache", blocks.fetches["b0"])
	}

	if _, err := os.Stat(filepath.Join(l.Root, "ns", "b1.parquet")); !os.IsNotExist(err) {
		t.Fatalf("the truncated block's file survives: %v", err)
	}

	// A longer history under the same term keeps what is cached.
	blocks.manifest = twoBlocks()
	v2, err := l.OpenView(ctx, "ns", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer v2.Close()

	if blocks.fetches["b0"] != 2 || blocks.fetches["b1"] != 2 {
		t.Fatalf("growth re-fetched cached blocks: %v", blocks.fetches)
	}
}

func TestBlockHoldsAnyAndTailCouldHold(t *testing.T) {
	sorted := []int64{5, 100, 250}
	for _, c := range []struct {
		low, high int64
		want      bool
	}{
		{0, 4, false}, {0, 5, true}, {6, 99, false}, {100, 100, true}, {251, 999, false}, {200, 250, true},
	} {
		if got := blockHoldsAny(sorted, c.low, c.high); got != c.want {
			t.Fatalf("blockHoldsAny(%v, %d, %d) = %v", sorted, c.low, c.high, got)
		}
	}

	if blockHoldsAny(nil, 0, 1<<62) {
		t.Fatal("no positions held a block")
	}

	for wm, want := range map[int64]bool{0: true, 250: true, 251: false} {
		if got := tailCouldHold(sorted, wm); got != want {
			t.Fatalf("tailCouldHold(%v, %d) = %v", sorted, wm, got)
		}
	}
}
