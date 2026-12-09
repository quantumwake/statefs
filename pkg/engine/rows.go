// rows.go — Engine.Rows, positions to records. It exists for the member's
// GET /api/v1/state/{ns}/rows endpoint (RFC-0018 §2): an index answers a
// list of positions, and this is how the member turns that list into rows
// without asking the caller to know anything about blocks. It goes through
// the engine's ordinary positional Read, so a row past the namespace's
// head, or in a tier this member cannot reach, is answered honestly by
// being left out rather than by an error.
package engine

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// coalesceGap is how far apart two groups of positions may lie and still
// be served by one Read. RFC-0018 §2 asks for positions "grouped by block
// so one block is read once", and postings from a single index key cluster
// rather than being adjacent: positions 4112 and 4118 sit in the same
// block, and reading the five rows between them is far cheaper than a
// second Read that resolves the view, lists the manifest, and parses that
// same block again. A Read parses a whole block regardless, so the rows in
// a gap cost almost nothing; the constant stays small anyway, because a
// gap wide enough to cross into a block holding nothing wanted would not.
const coalesceGap = 64

// rowsReadRetries bounds how many times a run asks again after a Read came
// back empty with rows still below the head. Read can answer short while a
// seal retires the segment it was about to serve from — the same transient
// rowScanner.ScanFrom handles (see index.go's scanRetries). Without the
// retry those rows would be omitted from the answer, which the endpoint's
// contract reads as "past the head": a silent lie.
const rowsReadRetries = 20

// rowsReadRetryPause is how long a stalled run waits before asking again.
const rowsReadRetryPause = 10 * time.Millisecond

// PositionedRecord is one row and the position it lives at — the answer
// shape for a list of positions (RFC-0018 §2 rows).
type PositionedRecord struct {
	Position int64        `json:"position"`
	Record   types.Record `json:"record"`
}

// positionRun is one span of positions read together, inclusive of both
// ends. Not every position in it was asked for; see coalesceGap.
type positionRun struct {
	start, end int64
}

// Rows answers a list of positions with their records, in the order asked.
// A position past the namespace's head is omitted from the answer, not an
// error — the caller sees which of its positions existed by what comes
// back. A repeated position answers once per occurrence, in place.
//
// The positions are sorted and deduplicated first, then grouped into runs
// that one Read each can serve, so a block is parsed once however many of
// its rows were asked for. The caller's original order, and any repeats,
// are restored from a position -> record map filled while the runs are
// read.
//
//	namespace the log the positions belong to.
//	positions what to fetch, in any order, repeats allowed.
func (e *Engine) Rows(ctx context.Context, namespace string, positions []int64) ([]PositionedRecord, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}

	if len(positions) == 0 {
		return nil, nil
	}

	wanted := sortedUniquePositions(positions)
	found := make(map[int64]types.Record, len(wanted))
	for _, run := range coalescedRuns(wanted) {
		if err := e.fillRun(ctx, namespace, run, wanted, found); err != nil {
			return nil, fmt.Errorf("rows of %s: %w", namespace, err)
		}
	}

	out := make([]PositionedRecord, 0, len(positions))
	for _, position := range positions {
		record, ok := found[position]
		if !ok {
			continue
		}

		out = append(out, PositionedRecord{Position: position, Record: record})
	}

	return out, nil
}

// fillRun reads one run of positions and records into found every row of
// it the caller actually asked for, keyed by position. One Read serves the
// whole run in the ordinary case; the loop exists for the two ways a Read
// answers short:
//
//   - the run reaches past the namespace's head, which ends the run and is
//     how a past-the-head position ends up omitted from Rows' answer;
//   - a concurrent seal retired the segment mid-read, which is transient
//     and is asked again, bounded by rowsReadRetries.
func (e *Engine) fillRun(
	ctx context.Context,
	namespace string,
	run positionRun,
	wanted []int64,
	// --
	found map[int64]types.Record) error {
	stalls := 0
	for position := run.start; position <= run.end; {
		result, err := e.Read(ctx, namespace, position, run.end-position+1)
		if err != nil {
			return fmt.Errorf("read positions %d..%d: %w", position, run.end, err)
		}

		if len(result.Records) == 0 {
			if position >= result.TotalRows {
				return nil
			}

			stalls++
			if stalls > rowsReadRetries {
				return fmt.Errorf("read stalled at position %d with %d rows in the namespace", position, result.TotalRows)
			}

			time.Sleep(rowsReadRetryPause)
			continue
		}

		stalls = 0
		for offset, record := range result.Records {
			at := position + int64(offset)
			if isWanted(wanted, at) {
				found[at] = record
			}
		}

		position += int64(len(result.Records))
	}

	return nil
}

// isWanted answers whether position is one the caller asked for, by binary
// search over the sorted, deduplicated request. A run may span positions
// nobody asked about (coalesceGap), and those rows are read and dropped
// rather than held in memory.
func isWanted(wanted []int64, position int64) bool {
	at := sort.Search(len(wanted), func(i int) bool { return wanted[i] >= position })
	return at < len(wanted) && wanted[at] == position
}

// sortedUniquePositions answers positions ascending and without
// duplicates, leaving the caller's own slice untouched.
func sortedUniquePositions(positions []int64) []int64 {
	sorted := append([]int64(nil), positions...)
	sort.Slice(sorted, func(left, right int) bool { return sorted[left] < sorted[right] })

	unique := sorted[:0:0]
	for at, position := range sorted {
		if at == 0 || position != sorted[at-1] {
			unique = append(unique, position)
		}
	}

	return unique
}

// coalescedRuns groups sorted, deduplicated positions into the runs one
// Read each will serve: consecutive positions always, and positions no
// more than coalesceGap apart as well, because re-reading the block they
// share costs more than the rows skipped between them.
func coalescedRuns(sorted []int64) []positionRun {
	if len(sorted) == 0 {
		return nil
	}

	runs := []positionRun{{start: sorted[0], end: sorted[0]}}
	for _, position := range sorted[1:] {
		last := &runs[len(runs)-1]
		if position-last.end <= coalesceGap {
			last.end = position
			continue
		}

		runs = append(runs, positionRun{start: position, end: position})
	}

	return runs
}
