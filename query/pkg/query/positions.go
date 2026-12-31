// The positions of a query request: ranges of rows the caller names by
// position. They narrow `rows` the way an index filter does (prune.go), with
// one difference: a range can cover millions of rows, so it stays a range
// from the request to the WHERE clause and is never written out as single
// positions.
package query

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	accesspkg "github.com/quantumwake/statefs/query/pkg/access"
)

// maxPositionRanges is the most ranges one request may name.
const maxPositionRanges = 1000

// narrowing is how a request narrows `rows`: by an index filter, by
// position ranges, or (the zero value) not at all. The two together are
// refused when the request is decoded.
type narrowing struct {
	filter *Filter
	ranges accesspkg.Ranges
}

// decodePositions answers the merged ranges of a request's `positions`, or
// nil when the field is absent or null. Its error is a caller-safe 400.
//
// The elements are checked one by one, because encoding/json alone is too
// lenient: into a [2]int64 it reads [5] as [5, 0], [5, 9, 12] as [5, 9] and
// [null, 9] as [0, 9], and each would answer other rows than the ones asked
// for.
func decodePositions(raw json.RawMessage) (accesspkg.Ranges, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}

	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errors.New("positions must be a list of [from, to] ranges")
	}

	if len(items) == 0 {
		return nil, errors.New("positions is an empty list: name at least one [from, to] range, or leave the field out to read every row")
	}

	if len(items) > maxPositionRanges {
		return nil, fmt.Errorf("positions has %d ranges; the most is %d", len(items), maxPositionRanges)
	}

	ranges := make([]accesspkg.Range, len(items))
	for i, item := range items {
		r, err := decodeRange(item)
		if err != nil {
			return nil, fmt.Errorf("positions[%d]: %w", i, err)
		}

		ranges[i] = r
	}

	return accesspkg.MergeRanges(ranges), nil
}

// decodeRange reads one [from, to] element, both ends included.
func decodeRange(raw json.RawMessage) (accesspkg.Range, error) {
	var ends []*int64
	if err := json.Unmarshal(raw, &ends); err != nil || len(ends) != 2 || ends[0] == nil || ends[1] == nil {
		return accesspkg.Range{}, errors.New("a range is exactly two integers, [from, to]")
	}

	from, to := *ends[0], *ends[1]
	if from < 0 || to < 0 {
		return accesspkg.Range{}, fmt.Errorf("the range [%d, %d] has a negative position; the first row is at 0", from, to)
	}

	if from > to {
		return accesspkg.Range{}, fmt.Errorf("the range [%d, %d] starts after it ends", from, to)
	}

	return accesspkg.Range{From: from, To: to}, nil
}

// runRangesAccess answers a query over the rows of ranges only. It opens a
// view that fetched no block outside them, and binds `rows` to the rows
// inside them.
func (s *Service) runRangesAccess(
	ctx context.Context,
	namespace, userSQL string,
	kind statementKind,
	ranges accesspkg.Ranges,
	// --
	members []accesspkg.Member, term uint64, started time.Time) (*QueryResult, error) {
	view, err := s.Access.OpenViewForRanges(ctx, namespace, members, term, ranges)
	if err != nil {
		return nil, viewRefusal(err)
	}

	defer view.Close()
	logView(ctx, view)
	casts := viewCastPlan(ctx, view)
	viewSQL, err := bindRangesView(view, ranges, casts)
	if err != nil {
		return nil, fmt.Errorf("bind the view of the positions: %w", err)
	}

	return s.executeLocked(ctx, execution{
		allowedDir:    s.Access.Root,
		readable:      viewFiles(view),
		keepScanOrder: numbersByScan(view, casts),
		viewSQL:       viewSQL,
		countView:     true,
		tailTypes:     casts.tailTypes,
		tailColumns:   casts.tailColumns,
		tailNames:     casts.tailNames,
		userSQL:       userSQL,
		kind:          kind,
		scanned:       view.AsOfHead,
		asOf:          &AsOf{Head: view.AsOfHead, Term: view.AsOfTerm},
		started:       started,
	})
}

// numbersByScan reports whether a source of the view is numbered by scan
// order (tailSourceSQL, or a block with its own file_row_number column).
// Only that numbering needs preserve_insertion_order. A view of plain
// blocks runs without it, as an unfiltered query does, because with it a
// LIMIT collects the rows in memory first (lockDown) and a range can hold
// as many rows as the namespace.
func numbersByScan(view *accesspkg.View, casts castPlan) bool {
	return view.TailFile != "" || len(casts.rowNumbered) > 0
}

// bindRangesView renders the `rows` view for position ranges: the sources a
// range touches, each row tagged with its position, and only the rows
// inside a range kept. There is no helper table, and the helper column is
// excluded again, so the caller's SQL can see neither.
func bindRangesView(view *accesspkg.View, ranges accesspkg.Ranges, casts castPlan) (string, error) {
	if err := pairedBlocks(view); err != nil {
		return "", err
	}

	sources := survivingSources(view, ranges.Touches, casts)
	if len(sources) == 0 {
		return emptyViewSQL, nil
	}

	position := quoteIdent(casts.positionName())
	return fmt.Sprintf("CREATE VIEW rows AS SELECT * EXCLUDE (%s) FROM (%s) AS _positioned WHERE %s",
		position, strings.Join(sources, " UNION ALL BY NAME "), rangesPredicate("_positioned."+position, ranges)), nil
}

// rangesPredicate renders "column is inside one of ranges" as a binary
// search: each CASE halves the ranges left. A chain of ORs would compare
// every row with up to maxPositionRanges ranges; this compares it with
// about ten bounds. The bounds are int64s this service renders, so no
// caller text reaches the SQL. ranges ascend and are not empty.
func rangesPredicate(column string, ranges accesspkg.Ranges) string {
	if len(ranges) == 1 {
		return fmt.Sprintf("%s BETWEEN %d AND %d", column, ranges[0].From, ranges[0].To)
	}

	half := len(ranges) / 2
	return fmt.Sprintf("CASE WHEN %s < %d THEN %s ELSE %s END",
		column, ranges[half].From, rangesPredicate(column, ranges[:half]), rangesPredicate(column, ranges[half:]))
}

// countViewRows counts the rows of the bound `rows` view. DuckDB counts
// them from the files. The number is not computed from the ranges, because a
// range can cover positions that no block and no tail line holds (a member
// that lost rows; docs/guides/missing-rows.md). The count reads no record
// column from a block. It does parse the tail once more.
func countViewRows(ctx context.Context, conn *sql.Conn) (int64, error) {
	var rows int64
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM "+boundViewName).Scan(&rows); err != nil {
		return 0, fmt.Errorf("count the rows of the view: %w", err)
	}

	return rows, nil
}
