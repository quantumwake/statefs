package index

import (
	"context"
	"fmt"
	"sort"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"github.com/quantumwake/statefs/pkg/types"
)

// pointIndex serves the hash and btree types: one row per posting, keyed by
// value then position, in the store its namespace owns. Both types are the
// same structure because the value encoding is order-preserving, so an
// index declared as hash answers ranges too; the declared type records
// what the declarer meant.
//
// It is store-backed: its entries ride in the Maintainer's batches and its
// mark advances with every one of them.
type pointIndex struct {
	definition Definition
	store      *store

	// mark is the position this index is built through, as last committed
	// to the store. Read by the heartbeat while the tap writes.
	mark atomic.Int64

	// settle is the Maintainer's: applied before every read.
	settle func() error

	// buildStatus says whether a background build still owns this index.
	buildStatus
}

func newPointIndex(definition Definition, store *store) (*pointIndex, error) {
	mark, err := store.mark(definition.Name)
	if err != nil {
		return nil, err
	}

	index := &pointIndex{definition: definition, store: store}
	index.mark.Store(mark)
	return index, nil
}

func (index *pointIndex) Definition() Definition {
	return index.definition
}

func (index *pointIndex) State() State {
	return index.buildStatus.state(index.definition, index.mark.Load())
}

// validate refuses nothing: a schemaless row may carry anything, and a
// value that cannot be indexed is skipped.
func (index *pointIndex) validate(record types.Record) error {
	return nil
}

func (index *pointIndex) onRow(batch *pebble.Batch, position int64, record types.Record) error {
	encoded, indexable := encodeValue(indexPrefix(index.definition.Name), record[index.definition.Column])
	if !indexable {
		return nil
	}

	return batch.Set(appendPosition(encoded, position), nil, nil)
}

// expectsNext is one past the mark: a store-backed index has seen exactly
// what it has committed.
func (index *pointIndex) expectsNext() int64 {
	return index.mark.Load() + 1
}

// markAfterRows is the batch's last position, unless the index is already
// past it: a replay for another index's sake must not move this one back.
func (index *pointIndex) markAfterRows(lastPosition int64) int64 {
	return max(index.mark.Load(), lastPosition)
}

// onSeal has nothing to do: the store flushes on its own schedule and a
// block boundary means nothing to it.
func (index *pointIndex) onSeal(ctx context.Context, rowStart, rowEnd int64) (int64, error) {
	return index.mark.Load(), nil
}

// onTruncate deletes every posting at or above fork, exactly, and stands
// built through fork-1, or where it was if that is lower.
func (index *pointIndex) onTruncate(ctx context.Context, batch *pebble.Batch, fork int64) (int64, error) {
	mark := index.mark.Load()
	if mark < fork {
		return mark, nil
	}

	if err := index.store.deletePositionsFrom(batch, index.definition.Name, fork); err != nil {
		return 0, err
	}

	return fork - 1, nil
}

// drop holds nothing outside the store.
func (index *pointIndex) drop() error {
	return nil
}

func (index *pointIndex) setSettle(settle func() error) {
	index.settle = settle
}

func (index *pointIndex) builtThrough() int64 {
	return index.mark.Load()
}

func (index *pointIndex) setBuiltThrough(position int64) {
	index.mark.Store(position)
}

// close holds nothing in memory.
func (index *pointIndex) close() error {
	return nil
}

// Lookup answers every position carrying key, ascending. A key of a kind
// the index cannot hold answers nothing, which is not an error: no row can
// carry it either.
func (index *pointIndex) Lookup(ctx context.Context, key any) ([]int64, error) {
	if index.settle != nil {
		if err := index.settle(); err != nil {
			return nil, err
		}
	}

	encoded, indexable := encodeValue(indexPrefix(index.definition.Name), key)
	if !indexable {
		return nil, nil
	}

	return index.store.positions(encoded, upperBound(encoded))
}

// LookupPage is Lookup paged inside the iterator: see PointIndex.
func (index *pointIndex) LookupPage(ctx context.Context, key any, after *int64, limit int) ([]int64, error) {
	if index.settle != nil {
		if err := index.settle(); err != nil {
			return nil, err
		}
	}

	encoded, indexable := encodeValue(indexPrefix(index.definition.Name), key)
	if !indexable {
		return nil, nil
	}

	return index.store.positionsPage(encoded, upperBound(encoded), after, limit)
}

// Range answers every position whose value lies in [low, high], ascending
// by position. A nil bound is open on that side, within the kind of the
// other bound: a range from 9 upward means numbers from 9, not the strings
// that sort after every number. Both nil answers the whole index. The
// store yields postings in value order, so they are sorted before they are
// answered.
func (index *pointIndex) Range(ctx context.Context, low, high any) ([]int64, error) {
	if index.settle != nil {
		if err := index.settle(); err != nil {
			return nil, err
		}
	}

	prefix := indexPrefix(index.definition.Name)
	lower, upper := prefix, upperBound(prefix)

	if low != nil {
		encoded, indexable := encodeValue(prefix, low)
		if !indexable {
			return nil, fmt.Errorf("index %q: range low bound %T is not an indexable value", index.definition.Name, low)
		}

		lower = encoded
		if high == nil {
			upper = upperBound(kindPrefix(prefix, encoded))
		}
	}

	if high != nil {
		encoded, indexable := encodeValue(prefix, high)
		if !indexable {
			return nil, fmt.Errorf("index %q: range high bound %T is not an indexable value", index.definition.Name, high)
		}

		upper = upperBound(encoded)
		if low == nil {
			lower = kindPrefix(prefix, encoded)
		}
	}

	positions, err := index.store.positionsCapped(lower, upper, index.store.maxRangePostings)
	if err != nil {
		return nil, err
	}

	sort.Slice(positions, func(left, right int) bool { return positions[left] < positions[right] })
	return positions, nil
}

// kindPrefix is the prefix shared by every posting of one kind: the index
// prefix plus the kind byte that encodeValue placed right after it.
func kindPrefix(prefix, encoded []byte) []byte {
	return append(append([]byte(nil), prefix...), encoded[len(prefix)])
}
