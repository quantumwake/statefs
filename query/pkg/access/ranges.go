package access

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
)

// Range is a run of positions, From and To both INCLUDED.
type Range struct {
	From int64
	To   int64
}

// Ranges is a set of positions kept as runs. A run can cover millions of
// rows, so the set is never written out as single positions. The methods
// need the form MergeRanges answers: ascending, no run touching another.
type Ranges []Range

// MergeRanges answers the same positions as ranges, in ascending runs that
// do not overlap or touch. A row in two of the caller's ranges is then in
// one run, so nothing downstream can count it twice. Each range must have
// 0 <= From <= To. The caller's slice is not changed.
func MergeRanges(ranges []Range) Ranges {
	sorted := slices.Clone(ranges)
	slices.SortFunc(sorted, func(a, b Range) int { return cmp.Compare(a.From, b.From) })

	merged := make(Ranges, 0, len(sorted))
	for _, next := range sorted {
		last := len(merged) - 1
		// From-1, not To+1: To can be the largest int64.
		if last < 0 || next.From-1 > merged[last].To {
			merged = append(merged, next)
			continue
		}

		merged[last].To = max(merged[last].To, next.To)
	}

	return merged
}

// Touches reports whether the set holds a position from low to high, both
// included.
func (r Ranges) Touches(low, high int64) bool {
	i := sort.Search(len(r), func(i int) bool { return r[i].To >= low })
	return i < len(r) && r[i].From <= high
}

// PastHeadError refuses ranges that name a position the namespace does not
// have. Head is the NEXT position (View.AsOfHead), so the last row is at
// Head-1 and a namespace with Head 0 has no rows.
type PastHeadError struct {
	Range Range
	Head  int64
}

func (e *PastHeadError) Error() string {
	if e.Head <= 0 {
		return fmt.Sprintf("the range [%d, %d] ends after the last row: the namespace has no rows", e.Range.From, e.Range.To)
	}

	return fmt.Sprintf("the range [%d, %d] ends after the last row: the last position is %d", e.Range.From, e.Range.To, e.Head-1)
}

// within answers a PastHeadError when a position of the set is at or past
// head. The runs ascend, so the last one has the highest position.
func (r Ranges) within(head int64) error {
	if len(r) == 0 {
		return nil
	}

	last := r[len(r)-1]
	if last.To < head {
		return nil
	}

	return &PastHeadError{Range: last, Head: head}
}

// OpenViewForRanges is OpenViewForPositions for a set of ranges: it fetches
// and pins only the blocks a range touches, and reads the tail only when a
// range reaches the watermark. ranges must come from MergeRanges.
//
// A range that ends after the last row is refused with a PastHeadError. The
// check runs two times:
//
//   - BEFORE any block is fetched, against the head the member answers now.
//     Without it, a range such as [0, 1e12] would first fetch the whole
//     namespace, and a cold namespace would answer "being cached, retry" to
//     a request that no retry can make right.
//   - on the finished view, whose AsOfHead is the snapshot's own. A tail
//     that came back shorter than the member's head moves it.
//
// When no range reaches the watermark, every position is below it and so
// below the head: there is nothing to check.
func (l *Layer) OpenViewForRanges(ctx context.Context, ns string, members []Member, term uint64, ranges Ranges) (*View, error) {
	m, manifest, nsDir, err := l.resolveManifest(ctx, ns, members, term)
	if err != nil {
		return nil, err
	}

	withTail := ranges.Touches(manifest.Watermark, math.MaxInt64)
	if withTail {
		if err := l.rangesWithinHead(ctx, m, ns, ranges); err != nil {
			return nil, err
		}
	}

	view, err := l.assemble(ctx, viewRequest{
		member:    m,
		ns:        ns,
		nsDir:     nsDir,
		blocks:    touchedBlockRefs(manifest.Blocks, ranges),
		sealed:    len(manifest.Blocks),
		watermark: manifest.Watermark,
		term:      term,
		withTail:  withTail,
	})
	if err != nil {
		return nil, err
	}

	if err := ranges.within(view.AsOfHead); err != nil {
		view.Close()
		return nil, err
	}

	return view, nil
}

// rangesWithinHead asks the member for its head and checks ranges against it.
func (l *Layer) rangesWithinHead(ctx context.Context, m Member, ns string, ranges Ranges) error {
	head, err := l.Tail.Head(ctx, m, ns)
	if err != nil {
		return fmt.Errorf("head: %w", err)
	}

	return ranges.within(head)
}

// touchedBlockRefs answers the blocks that a range touches.
func touchedBlockRefs(blocks []BlockRef, ranges Ranges) []BlockRef {
	touched := make([]BlockRef, 0, len(blocks))
	for _, block := range blocks {
		if ranges.Touches(block.RowStart, block.RowEnd) {
			touched = append(touched, block)
		}
	}

	return touched
}
