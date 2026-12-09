// posting_page_test.go pins PERF-5: a lookup pages
// INSIDE the store's iterator — one page held whatever the list's length —
// and a range is capped and refused past the cap rather than materialized
// without bound.
package index

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// sameKeyRows are n rows all carrying id "k" (one posting list of n
// positions) plus one stray row with another id.
func sameKeyRows(n int) rows {
	out := make(rows, 0, n+1)
	for i := 0; i < n; i++ {
		out = append(out, types.Record{"id": "k", "seq": int64(i)})
	}
	return append(out, types.Record{"id": "other", "seq": int64(n)})
}

// TestLookupPageSeeksPastAfterAndStopsAtLimit: every page LookupPage
// answers is exactly the slice Lookup's full list would give, and the
// pages chain to the end.
func TestLookupPageSeeksPastAfterAndStopsAtLimit(t *testing.T) {
	records := sameKeyRows(1000)
	m := open(t, t.TempDir(), records, byID)
	records.appendThrough(t, m, 0)
	ctx := context.Background()
	point := mustPoint(t, m, "by_id")

	full, err := point.Lookup(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != 1000 {
		t.Fatalf("Lookup answers %d positions, want 1000", len(full))
	}

	// The first page, then the page past position 499, then one past the end.
	page, err := point.LookupPage(ctx, "k", nil, 10)
	if err != nil || !reflect.DeepEqual(page, full[:10]) {
		t.Fatalf("first page = %v (err %v), want %v", page, err, full[:10])
	}
	after := int64(499)
	page, err = point.LookupPage(ctx, "k", &after, 7)
	if err != nil || !reflect.DeepEqual(page, full[500:507]) {
		t.Fatalf("page after 499 = %v (err %v), want %v", page, err, full[500:507])
	}
	after = 999
	page, err = point.LookupPage(ctx, "k", &after, 7)
	if err != nil || len(page) != 0 {
		t.Fatalf("page past the end = %v (err %v), want empty", page, err)
	}

	// Chaining pages by the last position walks the whole list, in order,
	// never crossing into another key's postings.
	var walked []int64
	var cursor *int64
	for {
		page, err := point.LookupPage(ctx, "k", cursor, 64)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		walked = append(walked, page...)
		last := page[len(page)-1]
		cursor = &last
	}
	if !reflect.DeepEqual(walked, full) {
		t.Fatalf("chained pages differ from the full list: got %d positions, want %d", len(walked), len(full))
	}

	if page, _ := point.LookupPage(ctx, "k", nil, 0); len(page) != 0 {
		t.Fatalf("a limit of zero answers nothing, got %v", page)
	}
}

// TestRangeOverTheCapIsRefused: a range matching more positions than
// MaxRangePostings is refused with ErrRangeTooWide; one within it answers
// in full.
func TestRangeOverTheCapIsRefused(t *testing.T) {
	records := sameKeyRows(150)
	dir := t.TempDir()
	m, err := Open(context.Background(), dir, []Definition{bySeq}, records, Options{MaxRangePostings: 100})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	records.appendThrough(t, m, 0)
	ctx := context.Background()
	found, ok := m.Index("by_seq")
	if !ok {
		t.Fatal("no by_seq")
	}
	ranger := found.(RangeIndex)

	if _, err := ranger.Range(ctx, nil, nil); !errors.Is(err, ErrRangeTooWide) {
		t.Fatalf("a range over 151 positions with a cap of 100: err = %v, want ErrRangeTooWide", err)
	}

	low, high := int64(0), int64(49)
	positions, err := ranger.Range(ctx, low, high)
	if err != nil || len(positions) != 50 {
		t.Fatalf("a range of 50 within the cap: %d positions, err %v", len(positions), err)
	}
}

func mustPoint(t *testing.T, m Maintainer, name string) PointIndex {
	t.Helper()
	found, ok := m.Index(name)
	if !ok {
		t.Fatalf("no index %q", name)
	}
	return found.(PointIndex)
}

// BenchmarkPageOfLongPostingList: one 10-position page out of a 200,000
// position posting list — Lookup then a slice, versus LookupPage. The
// first holds the whole list every call; the second, one page.
func BenchmarkPageOfLongPostingList(b *testing.B) {
	records := sameKeyRows(200000)
	m, err := Open(context.Background(), b.TempDir(), []Definition{byID}, records, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer m.Close()
	for position := int64(0); position < int64(len(records)); position += 1000 {
		end := position + 1000
		if end > int64(len(records)) {
			end = int64(len(records))
		}
		if err := m.OnAppend(position, []types.Record(records[position:end])); err != nil {
			b.Fatal(err)
		}
	}
	if err := m.(*maintainer).settle(); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	point, ok := m.Index("by_id")
	if !ok {
		b.Fatal("no by_id")
	}
	pi := point.(PointIndex)
	after := int64(100000)

	b.Run("Lookup then slice", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			all, err := pi.Lookup(ctx, "k")
			if err != nil {
				b.Fatal(err)
			}
			_ = all[100001:100011]
		}
	})
	b.Run("LookupPage", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := pi.LookupPage(ctx, "k", &after, 10); err != nil {
				b.Fatal(err)
			}
		}
	})
}
