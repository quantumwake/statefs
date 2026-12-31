package access

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMergeRanges(t *testing.T) {
	for name, c := range map[string]struct {
		in   []Range
		want Ranges
	}{
		"none":              {nil, Ranges{}},
		"unsorted":          {[]Range{{20, 29}, {0, 9}}, Ranges{{0, 9}, {20, 29}}},
		"overlapping":       {[]Range{{0, 9}, {5, 14}}, Ranges{{0, 14}}},
		"touching":          {[]Range{{0, 9}, {10, 14}}, Ranges{{0, 14}}},
		"one row between":   {[]Range{{0, 9}, {11, 14}}, Ranges{{0, 9}, {11, 14}}},
		"one inside":        {[]Range{{0, 99}, {5, 6}}, Ranges{{0, 99}}},
		"the same twice":    {[]Range{{7, 7}, {7, 7}}, Ranges{{7, 7}}},
		"the largest int64": {[]Range{{0, math.MaxInt64}, {5, 6}, {math.MaxInt64, math.MaxInt64}}, Ranges{{0, math.MaxInt64}}},
	} {
		in := append([]Range(nil), c.in...)
		if got := MergeRanges(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: MergeRanges = %v, want %v", name, got, c.want)
		}

		if !reflect.DeepEqual(c.in, in) {
			t.Errorf("%s: the caller's slice changed to %v", name, c.in)
		}
	}
}

func TestRangesTouches(t *testing.T) {
	ranges := Ranges{{10, 19}, {30, 30}}
	for _, c := range []struct {
		low, high int64
		want      bool
	}{
		{0, 9, false}, {0, 10, true}, {19, 25, true}, {12, 13, true}, {20, 29, false}, {20, 30, true}, {31, math.MaxInt64, false},
	} {
		if got := ranges.Touches(c.low, c.high); got != c.want {
			t.Errorf("Touches(%d, %d) = %v, want %v", c.low, c.high, got, c.want)
		}
	}

	if (Ranges{}).Touches(0, math.MaxInt64) {
		t.Error("an empty set touches nothing")
	}
}

// shortTail answers a head that its tail then does not reach.
type shortTail struct {
	head    int64
	written int64
}

func (s shortTail) Head(context.Context, Member, string) (int64, error) { return s.head, nil }

func (s shortTail) WriteTail(ctx context.Context, m Member, ns string, from int64, dest string) (int64, error) {
	return fakeTail{head: s.written}.WriteTail(ctx, m, ns, from, dest)
}

func rangeBlocks() *fakeBlocks {
	return &fakeBlocks{manifest: Manifest{
		Blocks:    []BlockRef{{ID: "b0", RowStart: 0, RowEnd: 9}, {ID: "b1", RowStart: 10, RowEnd: 19}, {ID: "b2", RowStart: 20, RowEnd: 29}},
		Watermark: 30,
	}}
}

// TestOpenViewForRanges_FetchesOnlyTouchedBlocks: a block or tail outside
// every range is not fetched, and the head stays the namespace's own.
func TestOpenViewForRanges_FetchesOnlyTouchedBlocks(t *testing.T) {
	for name, c := range map[string]struct {
		ranges Ranges
		blocks []string
		tail   bool
	}{
		"one block":       {Ranges{{12, 13}}, []string{"b1"}, false},
		"a block border":  {Ranges{{9, 10}}, []string{"b0", "b1"}, false},
		"two apart":       {Ranges{{0, 0}, {29, 29}}, []string{"b0", "b2"}, false},
		"the tail border": {Ranges{{29, 30}}, []string{"b2"}, true},
		"the tail only":   {Ranges{{30, 34}}, nil, true},
	} {
		blocks := rangeBlocks()
		v, err := newTestLayer(t, blocks, fakeTail{head: 35}).OpenViewForRanges(context.Background(), "ns", nil, 1, c.ranges)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		want := map[string]int{}
		for _, id := range c.blocks {
			want[id] = 1
		}

		if len(blocks.fetches) != len(want) || len(want) > 0 && !reflect.DeepEqual(blocks.fetches, want) {
			t.Errorf("%s: fetched %v, want %v", name, blocks.fetches, want)
		}

		if len(v.Blocks) != len(want) || v.SealedBlocks != 3 || (v.TailFile != "") != c.tail || v.AsOfHead != 35 || v.TailStart != 30 {
			t.Errorf("%s: view %+v", name, v)
		}

		v.Close()
	}
}

// TestOpenViewForRanges_PastTheHead: the head is the next position, so a
// range may end at head-1 and not at head. The refusal fetches no block.
func TestOpenViewForRanges_PastTheHead(t *testing.T) {
	ctx := context.Background()
	blocks := rangeBlocks()
	l := newTestLayer(t, blocks, fakeTail{head: 35})
	_, err := l.OpenViewForRanges(ctx, "ns", nil, 1, Ranges{{0, 4}, {20, 35}})
	var past *PastHeadError
	if !errors.As(err, &past) || past.Head != 35 || past.Range != (Range{20, 35}) {
		t.Fatalf("a range to the head: %v", err)
	}

	if len(blocks.fetches) != 0 {
		t.Fatalf("a refused range fetched %v", blocks.fetches)
	}

	// Nothing in the tail: the watermark is the head.
	if _, err := newTestLayer(t, rangeBlocks(), fakeTail{head: 30}).OpenViewForRanges(ctx, "ns", nil, 1, Ranges{{30, 30}}); !errors.As(err, &past) {
		t.Fatalf("a range past a fully sealed namespace: %v", err)
	}

	empty := newTestLayer(t, &fakeBlocks{}, fakeTail{})
	if _, err := empty.OpenViewForRanges(ctx, "ns", nil, 1, Ranges{{0, 0}}); !errors.As(err, &past) || past.Head != 0 {
		t.Fatalf("a range on an empty namespace: %v", err)
	}
}

// TestOpenViewForRanges_TailShorterThanTheHead: the snapshot's own head
// decides, and a refused view leaves no pin and no tail file.
func TestOpenViewForRanges_TailShorterThanTheHead(t *testing.T) {
	l := newTestLayer(t, rangeBlocks(), shortTail{head: 40, written: 35})
	_, err := l.OpenViewForRanges(context.Background(), "ns", nil, 1, Ranges{{25, 37}})
	var past *PastHeadError
	if !errors.As(err, &past) || past.Head != 35 {
		t.Fatalf("a range past a short tail: %v", err)
	}

	if left, _ := filepath.Glob(filepath.Join(l.Root, "ns", "tail-*")); len(left) != 0 {
		t.Fatalf("tail files left behind: %v", left)
	}
}
