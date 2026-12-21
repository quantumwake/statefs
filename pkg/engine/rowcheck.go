// rowcheck.go looks for rows that a member's blocks do not have, have two
// times, or have at another position. Nothing else sees this: the head and the
// sealed count come from the last block, so a member with a gap answers the
// same head as a member with every row.
//
// The check runs for all namespaces when the engine opens and for one after a
// bootstrap. It reports. It refuses nothing: a member that stopped, or a feed
// that refused, would also stop the namespaces that are whole.
package engine

import (
	"context"
	"fmt"
	"reflect"
	"sort"

	"github.com/quantumwake/statefs/pkg/types"
)

// RowFaults is what CheckRows found in one namespace. The zero value is a
// namespace with nothing wrong.
type RowFaults struct {
	Missing   []RowRange // below the head, and in no block and no WAL segment
	Doubled   []RowRange // in more than one block; reads by position are right, a query counts them again
	Displaced []RowRange // blocks without one row for each position: reads there can answer other rows
}

// RowFaultCounts is how many namespaces have each fault, for a status page.
type RowFaultCounts struct {
	Missing   int `json:"namespaces_missing_rows"`
	Doubled   int `json:"namespaces_doubled_rows"`
	Displaced int `json:"namespaces_displaced_rows"`
}

// Overlaps says if one of the ranges has a position in first to last, both
// included.
func Overlaps(ranges []RowRange, first, last int64) bool {
	for _, r := range ranges {
		if first < r.End && r.Start <= last {
			return true
		}
	}

	return false
}

// RowsWanted answers what a bootstrap must bring for the rows below end. It
// is nothing when blocks and the unsealed tail have all of them. Otherwise it
// is every row that no block has. The rows that are only in the tail are then
// wanted too: the leader's block takes their place, so the blocks stay in row
// order and the leader's copy counts.
func (e *Engine) RowsWanted(ctx context.Context, namespace string, end int64) ([]RowRange, error) {
	tail, blocks, err := e.heldRows(ctx, namespace)
	if err != nil {
		return nil, err
	}

	if len(uncovered(inOrder(tail, blockRanges(blocks)), 0, end)) == 0 {
		return nil, nil
	}

	return uncovered(blockRanges(blocks), 0, end), nil
}

// heldRows reads the tail before the blocks: a seal between the two moves rows
// from the first to the second, so no row is missed.
func (e *Engine) heldRows(ctx context.Context, namespace string) ([]RowRange, []*types.Block, error) {
	tail := e.tailRanges(namespace)
	blocks, err := e.manifest.ListBlocks(ctx, namespace)
	if err != nil {
		return nil, nil, fmt.Errorf("list blocks of %s: %w", namespace, err)
	}

	return tail, blocks, nil
}

// tailRanges is the rows of each unsealed segment, in row order.
func (e *Engine) tailRanges(namespace string) []RowRange {
	var tail []RowRange
	for _, s := range e.loadView(namespace).allSegments() {
		tail = append(tail, RowRange{s.startRow(), s.nextRow()})
	}

	return tail
}

func inOrder(a, b []RowRange) []RowRange {
	all := append(append([]RowRange{}, a...), b...)
	sort.Slice(all, func(i, j int) bool { return all[i].Start < all[j].Start })
	return all
}

// CheckRows looks at the positions of the namespace's blocks and tail, stores
// what is wrong for RowFaults, and logs it when it is not what the last check
// found.
func (e *Engine) CheckRows(ctx context.Context, namespace string) (RowFaults, error) {
	tail, blocks, err := e.heldRows(ctx, namespace)
	if err != nil {
		return RowFaults{}, err
	}

	var faults RowFaults
	held := inOrder(tail, blockRanges(blocks))
	head := int64(0)
	for _, r := range held {
		head = max(head, r.End)
	}

	faults.Missing = uncovered(held, 0, head)
	next := int64(0)
	for _, b := range blocks {
		if b.RowStart < next {
			faults.Doubled = append(faults.Doubled, RowRange{b.RowStart, min(next, b.RowEnd+1)})
		}

		if !rowsPerPosition(b) {
			faults.Displaced = append(faults.Displaced, RowRange{b.RowStart, b.RowEnd + 1})
		}

		next = max(next, b.RowEnd+1)
	}

	e.storeFaults(namespace, faults)
	return faults, nil
}

func (e *Engine) storeFaults(namespace string, faults RowFaults) {
	before, marked := e.rowFaults.Load(namespace)
	if reflect.DeepEqual(faults, RowFaults{}) {
		if marked {
			e.rowFaults.Delete(namespace)
			e.logger.Info("the namespace has each row one time again", "namespace", namespace)
		}
		return
	}

	e.rowFaults.Store(namespace, faults)
	if marked && reflect.DeepEqual(before, faults) {
		return
	}

	if len(faults.Missing)+len(faults.Displaced) == 0 {
		e.logger.Warn("the namespace has rows in two blocks; reads by position are right, a query counts them two times",
			"namespace", namespace, "rows", faults.Doubled)
		return
	}

	e.logger.Error("the blocks of the namespace do not have each row at its position on this member; another member of the group can have them",
		"namespace", namespace, "missing", faults.Missing, "displaced_in", faults.Displaced, "doubled", faults.Doubled)
}

func (e *Engine) logCheck(namespace string, err error) {
	if err != nil {
		e.logger.Warn("the check for missing rows failed", "namespace", namespace, "error", err)
	}
}

// checkAllRows runs CheckRows for each namespace whose blocks do not follow
// each other from row 0. One query finds them.
func (e *Engine) checkAllRows(ctx context.Context) error {
	names, err := e.manifest.NamespacesOutOfRow(ctx)
	if err != nil {
		return err
	}

	for _, name := range names {
		if _, err := e.CheckRows(ctx, name); err != nil {
			return err
		}
	}

	return nil
}

// NamespacesMissingRows names the namespaces with rows that this member lacks
// below their head, in name order.
func (e *Engine) NamespacesMissingRows() []string {
	return e.namespacesWith(func(f RowFaults) []RowRange { return f.Missing })
}

// NamespacesDisplacedRows names the namespaces with a block that has not one
// row for each position, in name order. A read there can answer other rows.
func (e *Engine) NamespacesDisplacedRows() []string {
	return e.namespacesWith(func(f RowFaults) []RowRange { return f.Displaced })
}

func (e *Engine) namespacesWith(fault func(RowFaults) []RowRange) []string {
	var names []string
	e.rowFaults.Range(func(name, faults any) bool {
		if len(fault(faults.(RowFaults))) > 0 {
			names = append(names, name.(string))
		}
		return true
	})

	sort.Strings(names)
	return names
}

// RowFaults counts the namespaces with a fault.
func (e *Engine) RowFaults() RowFaultCounts {
	var out RowFaultCounts
	e.rowFaults.Range(func(_, stored any) bool {
		faults := stored.(RowFaults)
		out.Missing += min(len(faults.Missing), 1)
		out.Doubled += min(len(faults.Doubled), 1)
		out.Displaced += min(len(faults.Displaced), 1)
		return true
	})

	return out
}
