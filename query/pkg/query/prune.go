// Pruning and the row-grain join (RFC-0018 §4): once a filter resolves to
// positions, this file narrows the block list to the blocks that hold them
// (block grain) and binds `rows` as a position-tagged union joined to a
// `postings` table (row grain), so the user's SQL sees only the filtered
// rows while its own text is unchanged.
package query

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"

	accesspkg "github.com/quantumwake/statefs/query/pkg/access"
)

// postingsInlineLimit is the longest posting list bound inline as a
// VALUES list; a longer one spills to a CSV under the query's allowed
// directory instead, because a VALUES list of that size is slow for
// DuckDB's parser to chew through.
const postingsInlineLimit = 10_000

// emptyViewSQL binds `rows` to nothing. A query whose filter leaves no
// source standing answers zero rows through this view rather than through
// a special case in the caller's SQL.
const emptyViewSQL = "CREATE VIEW rows AS SELECT NULL WHERE false"

// filteredView is everything a filtered query runs: the statements that
// build the `postings` table (preSQL, in order), the `rows` view that
// joins against it (viewSQL), and the cleanup for whatever temp file
// preSQL reads. cleanup is never nil, is safe to call twice, and MUST be
// called once the query is done — it is what removes a spilled CSV.
type filteredView struct {
	viewSQL string
	preSQL  []string
	cleanup func()

	// files is what preSQL reads from disk: the spilled posting list, when
	// there is one. The locked DuckDB may open it (execution.readable).
	files []string
}

// noCleanup is the cleanup of a filteredView that wrote no temp file, and
// of every error return (nothing is left behind to remove).
func noCleanup() {}

// bindFilteredView renders the `rows` view for a filtered query: the
// blocks that can hold one of the resolved positions plus (if it can) the
// tail, each row tagged with its absolute position, unioned and joined to
// the resolved postings so only those rows survive. The caller's SQL is
// not touched — it still reads a view named `rows`.
//
//	view      the P14 view being narrowed (its Blocks and BlockFiles pair up)
//	sorted    what the filter resolved to — ASCENDING and DEDUPLICATED
//	          (sortedUnique's output, which the caller already holds because
//	          the access layer needed it to choose which blocks to fetch;
//	          re-sorting a 2M-position list here would be a second
//	          O(n log n) pass and another copy of it). The binary searches
//	          below and the join's one-row-per-position rule both rest on it.
//	allowedDir the directory a spilled posting list is written under
//	casts     per block file, the columns read in another type (numeric.go)
func bindFilteredView(view *accesspkg.View, sorted []int64, allowedDir string, casts castPlan) (filteredView, error) {
	if err := pairedBlocks(view); err != nil {
		return filteredView{cleanup: noCleanup}, err
	}

	preSQL, cleanup, files, err := postingsSetup(sorted, allowedDir)
	if err != nil {
		return filteredView{cleanup: noCleanup}, err
	}

	holds := func(low, high int64) bool { return rangeHasPosition(sorted, low, high) }
	sources := survivingSources(view, holds, casts)
	if len(sources) == 0 {
		return filteredView{viewSQL: emptyViewSQL, preSQL: preSQL, cleanup: cleanup, files: files}, nil
	}

	// A SEMI JOIN keeps the positioned rows' own columns only, so a record
	// column named "position" is not confused with the postings' column
	// (P2); the helper column has a name no record uses.
	viewSQL := fmt.Sprintf(
		"CREATE VIEW rows AS SELECT * EXCLUDE (%s) FROM (%s) AS _positioned SEMI JOIN postings ON _positioned.%s = postings.position",
		quoteIdent(casts.positionName()), strings.Join(sources, " UNION ALL BY NAME "), quoteIdent(casts.positionName()))
	return filteredView{viewSQL: viewSQL, preSQL: preSQL, cleanup: cleanup, files: files}, nil
}

// pairedBlocks refuses a view whose block refs and block files do not pair
// up. Bad server data must not index out of range: OpenView fills the two
// slices together, and a mismatch means the view is not one whose rows can
// be given positions.
func pairedBlocks(view *accesspkg.View) error {
	if len(view.Blocks) == len(view.BlockFiles) {
		return nil
	}

	return fmt.Errorf("view carries %d block refs for %d block files", len(view.Blocks), len(view.BlockFiles))
}

// survivingSources answers one positioned SELECT per source that could
// hold a wanted position: a block whose [RowStart, RowEnd] covers one,
// and the tail when a position reaches its watermark. holds answers whether
// a position from low to high (both included) is wanted: the resolved
// positions of a filter, or the ranges of a positions query (positions.go).
// A source that can hold none is left out of the view entirely — that is
// the BLOCK GRAIN of RFC-0018 §4, and it is what keeps a selective filter
// from opening every block of a large namespace.
//
// This is the SCAN-side half of that grain. The fetch-side half runs
// earlier, in access.OpenViewForPositions, which is what actually saves the
// network; a view opened that way arrives already narrowed and this loop
// then keeps every block it holds. The test is repeated rather than
// assumed because a view is free to carry more blocks than a filter needs
// (the unfiltered OpenView does), and binding one of those would put rows
// in the union that the join would only have to throw away.
func survivingSources(view *accesspkg.View, holds func(low, high int64) bool, casts castPlan) []string {
	sources := make([]string, 0, len(view.Blocks)+1)
	for i, block := range view.Blocks {
		if !holds(block.RowStart, block.RowEnd) {
			continue
		}

		file := view.BlockFiles[i]
		sources = append(sources, blockSourceSQL(file, block.RowStart, castReplace(casts.castsOf(file)), casts.rowNumbered[file], casts.positionName()))
	}

	watermark := view.TailWatermark()
	if view.TailFile != "" && holds(watermark, math.MaxInt64) {
		sources = append(sources, tailSourceSQL(view.TailFile, watermark, casts.positionName()))
	}

	return sources
}

// positionColumn is the helper column a positioned source tags each row
// with. A record column may be named "position", so the helper's name is
// one no record carries by accident; a namespace whose records do carry it
// gets the name with underscores added (castPlan.positionName).
const positionColumn = "__statefs_position"

// blockSourceSQL tags every row of one sealed Parquet block with its
// absolute position. DuckDB's file_row_number is the row's ordinal WITHIN
// THE FILE, and a block holds exactly [RowStart, RowEnd] in position
// order, so RowStart + file_row_number IS the position (RFC-0018 §4). The
// helper column is excluded again, so the view's columns stay the
// record's own. replace is castReplace's clause for the file, or "".
//
// A block that holds a record column named file_row_number cannot have
// read_parquet's own added beside it (P2). Its rows are numbered the way
// the tail's are (tailSourceSQL): row_number() over the scan, in file
// order, which preserve_insertion_order (on for a filtered plan) keeps.
func blockSourceSQL(file string, rowStart int64, replace string, ownRowNumber bool, position string) string {
	if ownRowNumber {
		return fmt.Sprintf(
			"SELECT %d + row_number() OVER () - 1 AS %s, *%s FROM read_parquet('%s')",
			rowStart, quoteIdent(position), replace, escapeLit(file))
	}

	return fmt.Sprintf(
		"SELECT %d + file_row_number AS %s, * EXCLUDE (file_row_number)%s FROM read_parquet('%s', file_row_number=true)",
		rowStart, quoteIdent(position), replace, escapeLit(file))
}

// tailSourceSQL tags every row of the WAL tail with its absolute
// position. The tail is JSONL written one line per row from the watermark
// upward (access.Layer.OpenView through SDKTail), so line N holds
// position watermark+N and row_number() numbers the scan.
//
// THE ASSUMPTION, stated because DuckDB's JSON reader is parallel and its
// scan order is therefore not free: an empty OVER () numbers rows in the
// order they reach the window operator, which follows the file only while
// `preserve_insertion_order` is on. That is DuckDB's default, and
// lockDown SETs it explicitly and then locks the configuration, so
// neither a changed default nor the caller's SQL can move it. Measured on
// DuckDB 1.3.2 (the version this module pins): 800k tail rows at eight
// threads, zero rows misnumbered, with the setting both on and off.
//
// There is no cheaper binding to check it against. Unlike the Parquet
// reader, DuckDB 1.3.2's JSON reader exposes no file_row_number — neither
// as a named parameter nor as a virtual column — and the tail's records
// are the caller's own, so they carry no position of their own to read.
func tailSourceSQL(file string, watermark int64, position string) string {
	return fmt.Sprintf(
		"SELECT %d + row_number() OVER () - 1 AS %s, * FROM read_json_auto('%s')",
		watermark, quoteIdent(position), escapeLit(file))
}

// postingsSetup answers the statements that create and fill the
// `postings` table the filtered view joins against, the cleanup for
// whatever they read, and the files they read. A short list is bound
// inline; a long one spills to a CSV under allowedDir, and that CSV is
// the one file answered, which the locked DuckDB is then allowed to open
// (execution.readable). cleanup removes it, and is a no-op when nothing
// was written.
func postingsSetup(sorted []int64, allowedDir string) ([]string, func(), []string, error) {
	create := "CREATE TABLE postings(position BIGINT)"

	// No positions: the table stays empty and the view's join answers
	// zero rows — the same shape as any other filter that matched nothing.
	if len(sorted) == 0 {
		return []string{create}, noCleanup, nil, nil
	}

	if len(sorted) <= postingsInlineLimit {
		return []string{create, insertPostingsSQL(sorted)}, noCleanup, nil, nil
	}

	path, err := writePostingsCSV(sorted, allowedDir)
	if err != nil {
		return nil, noCleanup, nil, fmt.Errorf("spill %d postings: %w", len(sorted), err)
	}

	load := fmt.Sprintf(
		"INSERT INTO postings SELECT * FROM read_csv('%s', header=false, columns={'position':'BIGINT'})",
		escapeLit(path))
	return []string{create, load}, func() { _ = os.Remove(path) }, []string{path}, nil
}

// insertPostingsSQL renders a posting list as one INSERT ... VALUES.
// Positions are int64s rendered by strconv through Fprintf, so no caller
// text reaches this statement.
func insertPostingsSQL(sorted []int64) string {
	var values strings.Builder
	values.Grow(len(sorted) * 8)
	values.WriteString("INSERT INTO postings VALUES ")
	for i, position := range sorted {
		if i > 0 {
			values.WriteByte(',')
		}

		fmt.Fprintf(&values, "(%d)", position)
	}

	return values.String()
}

// writePostingsCSV writes one position per line to a temp file under dir
// and answers its path, which the locked DuckDB is then allowed to open
// (postingsSetup answers it). A write that fails leaves nothing behind: the partial
// file is removed before the error is answered.
//
// Every error below names the spill file's path in its %w cause — useful
// in a server log, and exactly the cache-path reconnaissance S2 closes off
// from the caller — so each is wrapped in a callerError, which keeps the
// path in Error()'s full text while giving handleQuery a safe public
// message to answer with instead.
func writePostingsCSV(sorted []int64, dir string) (string, error) {
	file, err := os.CreateTemp(dir, "statefs-postings-*.csv")
	if err != nil {
		return "", &callerError{public: "could not prepare filter positions", cause: fmt.Errorf("create postings file in %s: %w", dir, err)}
	}

	path := file.Name()
	writer := bufio.NewWriter(file)
	for _, position := range sorted {
		if _, err := fmt.Fprintln(writer, position); err != nil {
			return "", discardPostingsCSV(file, fmt.Errorf("write %s: %w", path, err))
		}
	}

	if err := writer.Flush(); err != nil {
		return "", discardPostingsCSV(file, fmt.Errorf("flush %s: %w", path, err))
	}

	// Close is checked: a deferred close would swallow the one error that
	// says the file DuckDB is about to read is short.
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", &callerError{public: "could not prepare filter positions", cause: fmt.Errorf("close %s: %w", path, err)}
	}

	return path, nil
}

// discardPostingsCSV closes and removes a half-written spill file and
// answers the error that caused it (wrapped caller-safe, S2), so a failed
// spill never leaves a file in the cache directory nor names its path to
// the caller.
func discardPostingsCSV(file *os.File, cause error) error {
	_ = file.Close()
	_ = os.Remove(file.Name())
	return &callerError{public: "could not prepare filter positions", cause: cause}
}

// sortedUnique answers positions in ascending order with duplicates
// dropped, so rangeHasPosition can binary-search them (and so
// the same row is never joined twice). The caller's slice is not touched.
func sortedUnique(positions []int64) []int64 {
	sorted := append([]int64(nil), positions...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	kept := 0
	for i, position := range sorted {
		if i > 0 && position == sorted[i-1] {
			continue
		}

		sorted[kept] = position
		kept++
	}

	return sorted[:kept]
}

// rangeHasPosition reports whether sorted (ascending, deduped) holds any
// value in the INCLUSIVE range [low, high] — a block's [RowStart, RowEnd].
func rangeHasPosition(sorted []int64, low, high int64) bool {
	i := sort.Search(len(sorted), func(i int) bool { return sorted[i] >= low })
	return i < len(sorted) && sorted[i] <= high
}
