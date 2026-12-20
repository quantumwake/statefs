package query

// numeric.go: one column, two number types across a namespace's sources.
//
// The member types each block's columns by pkg/parquet's column rule, so a
// column can be INT64 in one block and DOUBLE in another. Before statefs
// kept JSON integers exact, every JSON number was a float64, so every block
// sealed then holds an integer column as DOUBLE; the WAL tail (JSON lines)
// holds the new rows' integers as integers. read_parquet(union_by_name) and
// UNION ALL BY NAME give such a column DOUBLE, and an integer beyond 2^53
// comes back rounded.
//
// planCasts applies the member's own merge rule (pkg/parquet UnionSchema)
// to the blocks AND the tail, per column, so a query answers what a read
// of the same rows answers:
//
//	every integer within ±2^53                nothing: DOUBLE is exact
//	else every DOUBLE whole, within ±2^53     DOUBLE blocks read as BIGINT
//	else                                      every block read as JSON,
//	                                          the tail column read as JSON
//
// Names are folded to lower case, as DuckDB unions them. A file that holds
// two columns of one folded name ("ID" and "id") leaves that name alone:
// DuckDB itself renames one of them, and a cast list naming both is a bind
// error.
//
// Cost: a block written from this release on carries the answer in its
// footer (parquet.NumberColumnsKey); only an older block's column is
// scanned, once per block file and process, and the scan stops when the
// query's context ends. Footers are cached per file (path, size, mtime);
// a query stats each block file and opens only the ones not seen before.
// The tail's kinds are recorded while SDKTail writes it, so it is not read
// again.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
)

// numericCacheLimit bounds each cache below. A full cache is cleared, not
// evicted one entry at a time: the entries are cheap to recompute.
const numericCacheLimit = 1 << 16

// fileKey names one version of one file.
type fileKey struct {
	path  string
	size  int64
	mtime int64
}

// numericCache holds the footer schemas and the probe answers.
var numericCache = struct {
	sync.Mutex
	schemas map[fileKey][]types.ColumnInfo
	answers map[probeKey]bool
}{
	schemas: map[fileKey][]types.ColumnInfo{},
	answers: map[probeKey]bool{},
}

// probeKey names one question about one column of one file.
type probeKey struct {
	file     fileKey
	column   string
	question string
}

// castPlan is what planCasts decided for a view.
type castPlan struct {
	// files names, per block file, the columns to read in another type.
	files map[string][]columnCast
	// tailJSON names (folded) the tail columns to read as JSON.
	tailJSON map[string]bool
	// rowNumbered names the block files that hold a column named
	// file_row_number, which read_parquet's own file_row_number cannot be
	// added beside (P2): a filtered view numbers their rows another way.
	rowNumbered map[string]bool
}

// columnCast is one column read as another type ("BIGINT" or "JSON").
type columnCast struct {
	name string
	to   string
}

// castsOf answers the casts for file (nil when none).
func (p castPlan) castsOf(file string) []columnCast { return p.files[file] }

// sourceKind is what one source (a block file or the tail) holds in one
// column.
type sourceKind struct {
	ints, floats, other bool
	// fractional: a float that is not a safe whole number (SafeWhole).
	// wide: an integer that is not safe (SafeInt).
	fractional, wide bool
}

// planCasts answers the cast plan for a view's block files and tail (see
// the file comment).
func planCasts(ctx context.Context, files []string, tailFile string) (castPlan, error) {
	plan := castPlan{files: map[string][]columnCast{}, tailJSON: map[string]bool{}, rowNumbered: map[string]bool{}}

	keys := make([]fileKey, len(files))
	columns := map[string]map[int][]types.ColumnInfo{} // folded name → file → columns
	for i, file := range files {
		key, schema, err := footerSchema(file)
		if err != nil {
			return castPlan{}, err
		}

		keys[i] = key
		for _, column := range schema {
			folded := parquet.FoldName(column.Name)
			if folded == "file_row_number" {
				plan.rowNumbered[file] = true
			}

			if columns[folded] == nil {
				columns[folded] = map[int][]types.ColumnInfo{}
			}

			columns[folded][i] = append(columns[folded][i], column)
		}
	}

	tail, err := tailKinds(tailFile)
	if err != nil {
		return castPlan{}, err
	}

	for folded := range tail {
		if columns[folded] == nil {
			columns[folded] = map[int][]types.ColumnInfo{}
		}
	}

	for folded, byFile := range columns {
		if err := planColumn(ctx, &plan, folded, byFile, tail[folded], files, keys); err != nil {
			return castPlan{}, err
		}
	}

	return plan, nil
}

// planColumn decides one folded column's casts.
func planColumn(ctx context.Context, plan *castPlan, folded string, byFile map[int][]types.ColumnInfo, tail sourceKind, files []string, keys []fileKey) error {
	var doubles, bigints []int
	for i, cols := range byFile {
		if len(cols) > 1 || !castableName(cols[0].Name) {
			return nil // see the file comment: DuckDB renames, a cast would fail
		}

		switch cols[0].Type {
		case types.ColumnTypeFloat64:
			doubles = append(doubles, i)
		case types.ColumnTypeInt64:
			bigints = append(bigints, i)
		default:
			tail.other = true // a string, bool or JSON block: DuckDB's own union
		}
	}

	hasInts := len(bigints) > 0 || tail.ints
	hasFloats := len(doubles) > 0 || tail.floats
	if !hasInts || !hasFloats || tail.other {
		return nil
	}

	narrow, err := allFiles(ctx, bigints, byFile, keys, "narrow")
	if err != nil {
		return err
	}

	if narrow && !tail.wide {
		return nil
	}

	whole, err := allFiles(ctx, doubles, byFile, keys, "whole")
	if err != nil {
		return err
	}

	if whole && !tail.fractional {
		addCasts(plan, doubles, byFile, files, "BIGINT")
		return nil
	}

	addCasts(plan, append(doubles, bigints...), byFile, files, "JSON")
	if tail.ints || tail.floats {
		plan.tailJSON[folded] = true
	}

	return nil
}

// addCasts casts the column in each of the files to to.
func addCasts(plan *castPlan, indexes []int, byFile map[int][]types.ColumnInfo, files []string, to string) {
	for _, i := range indexes {
		plan.files[files[i]] = append(plan.files[files[i]], columnCast{name: byFile[i][0].Name, to: to})
	}
}

// allFiles reports whether the probe question answers true for the column
// in every file of indexes.
func allFiles(ctx context.Context, indexes []int, byFile map[int][]types.ColumnInfo, keys []fileKey, question string) (bool, error) {
	for _, i := range indexes {
		yes, err := probeFile(ctx, keys[i], byFile[i][0].Name, question)
		if err != nil || !yes {
			return false, err
		}
	}

	return true, nil
}

// castableName refuses a column name that cannot be quoted as a DuckDB
// identifier with certainty: a NUL byte or invalid UTF-8. Such a column
// keeps DuckDB's own union, as before.
func castableName(name string) bool {
	return name != "" && utf8.ValidString(name) && !strings.ContainsRune(name, 0)
}

// quoteIdent quotes name as a DuckDB identifier: double quotes, with each
// double quote inside doubled. castableName has already refused the names
// this cannot quote.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// castReplace answers the REPLACE clause for casts, or "" when there are
// none.
func castReplace(casts []columnCast) string {
	if len(casts) == 0 {
		return ""
	}

	parts := make([]string, len(casts))
	for i, cast := range casts {
		quoted := quoteIdent(cast.name)
		parts[i] = fmt.Sprintf("CAST(%s AS %s) AS %s", quoted, cast.to, quoted)
	}

	return " REPLACE (" + strings.Join(parts, ", ") + ")"
}

// tailKindSet is, per folded column, what a tail holds.
type tailKindSet map[string]sourceKind

// observe records one tail record, as SDKTail writes it: each value is
// classified from its Go type, so the tail is never parsed again.
func (s tailKindSet) observe(rec types.Record) {
	for name, value := range rec {
		folded := parquet.FoldName(name)
		kind := s[folded]
		switch v := value.(type) {
		case nil:
		case int64:
			kind.ints = true
			kind.wide = kind.wide || !parquet.SafeInt(v)
		case float64:
			kind.floats = true
			kind.fractional = kind.fractional || !parquet.SafeWhole(v)
		default:
			kind.other = true
		}
		s[folded] = kind
	}
}

// tailKindsByFile holds what SDKTail saw while it wrote each tail file, so
// the cast plan does not read the file again (reading a 50,000-row tail
// back costs about 150 ms). An entry is taken once; the map is cleared
// whole if entries pile up (a view that failed before its plan).
var tailKindsByFile = struct {
	sync.Mutex
	kinds map[string]tailKindSet
}{kinds: map[string]tailKindSet{}}

// rememberTailKinds records kinds for the tail file path.
func rememberTailKinds(path string, kinds tailKindSet) {
	tailKindsByFile.Lock()
	defer tailKindsByFile.Unlock()
	if len(tailKindsByFile.kinds) >= 1024 {
		clear(tailKindsByFile.kinds)
	}

	tailKindsByFile.kinds[path] = kinds
}

// tailKinds answers, per folded column, what the tail holds: what SDKTail
// recorded while it wrote the file, or else (another tail source) the
// file's JSON lines, read once. "" (no tail) answers nothing.
func tailKinds(tailFile string) (map[string]sourceKind, error) {
	kinds := map[string]sourceKind{}
	if tailFile == "" {
		return kinds, nil
	}

	tailKindsByFile.Lock()
	recorded, ok := tailKindsByFile.kinds[tailFile]
	delete(tailKindsByFile.kinds, tailFile)
	tailKindsByFile.Unlock()
	if ok {
		return recorded, nil
	}

	f, err := os.Open(tailFile)
	if err != nil {
		return nil, fmt.Errorf("open tail: %w", err)
	}
	defer f.Close()

	decoder := json.NewDecoder(bufio.NewReader(f))
	decoder.UseNumber()
	for decoder.More() {
		var record map[string]any
		if err := decoder.Decode(&record); err != nil {
			return nil, fmt.Errorf("read tail: %w", err)
		}

		for name, value := range record {
			folded := parquet.FoldName(name)
			kind := kinds[folded]
			kind.add(value)
			kinds[folded] = kind
		}
	}

	return kinds, nil
}

// add records one tail value.
func (k *sourceKind) add(value any) {
	switch v := value.(type) {
	case nil:
	case json.Number:
		k.addNumber(v.String())
	default:
		k.other = true
	}
}

// addNumber records one tail number by its literal, the way DuckDB's JSON
// reader types it: an integer literal inside int64 is an integer, anything
// else a float.
func (k *sourceKind) addNumber(text string) {
	if !strings.ContainsAny(text, ".eE") {
		if i, err := strconv.ParseInt(text, 10, 64); err == nil {
			k.ints = true
			k.wide = k.wide || !parquet.SafeInt(i)
			return
		}
	}

	f, _ := strconv.ParseFloat(text, 64)
	k.floats = true
	k.fractional = k.fractional || !parquet.SafeWhole(f)
}

// footerSchema reads file's Parquet footer, through the cache: a stat
// always, an open only for a file not seen before.
func footerSchema(file string) (fileKey, []types.ColumnInfo, error) {
	info, err := os.Stat(file)
	if err != nil {
		return fileKey{}, nil, err
	}

	key := fileKey{path: file, size: info.Size(), mtime: info.ModTime().UnixNano()}
	numericCache.Lock()
	schema, ok := numericCache.schemas[key]
	numericCache.Unlock()
	if ok {
		return key, schema, nil
	}

	f, err := os.Open(file)
	if err != nil {
		return fileKey{}, nil, err
	}
	defer f.Close()

	schema, err = parquet.NewReader().ReadSchemaAt(f, key.size)
	if err != nil {
		return fileKey{}, nil, fmt.Errorf("read schema: %w", err)
	}

	numericCache.Lock()
	defer numericCache.Unlock()
	if len(numericCache.schemas) >= numericCacheLimit {
		clear(numericCache.schemas)
	}

	numericCache.schemas[key] = schema
	return key, schema, nil
}

// probeFile answers one probe question ("whole": parquet.FloatColumnIntegral,
// "narrow": parquet.IntColumnNarrow) for one column of one file, through
// the cache. A scan stops when ctx ends; its answer is then not cached.
func probeFile(ctx context.Context, key fileKey, column, question string) (bool, error) {
	cacheKey := probeKey{file: key, column: column, question: question}
	numericCache.Lock()
	answer, ok := numericCache.answers[cacheKey]
	numericCache.Unlock()
	if ok {
		return answer, nil
	}

	f, err := os.Open(key.path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	ask := parquet.FloatColumnIntegral
	if question == "narrow" {
		ask = parquet.IntColumnNarrow
	}

	answer, err = ask(ctx, f, key.size, column)
	if err != nil {
		return false, err
	}

	numericCache.Lock()
	defer numericCache.Unlock()
	if len(numericCache.answers) >= numericCacheLimit {
		clear(numericCache.answers)
	}

	numericCache.answers[cacheKey] = answer
	return answer, nil
}
