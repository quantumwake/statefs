package query

// numeric.go: one column, several types across a namespace's sources.
//
// The member types each block's columns by pkg/parquet's column rule, so a
// column can be BIGINT in one block, DOUBLE in another, VARCHAR or JSON in
// a third, and the WAL tail (JSON lines) holds the newest rows. DuckDB's
// read_parquet(union_by_name) and UNION ALL BY NAME pick a type of their
// own: BIGINT with DOUBLE is DOUBLE (an integer beyond 2^53 rounds), and
// VARCHAR with JSON parses every string as JSON (a string "str" fails the
// query, a string "7" becomes the number 7).
//
// planCasts applies the member's rule to the blocks AND the tail, per
// column, so a query answers what a read of the same rows answers:
//
//	any string (a non-null VARCHAR block, a     VARCHAR: every other block
//	string, object or array in the tail)        read as each value's JSON
//	                                            text; the tail column as
//	                                            VARCHAR (nothing to do when
//	                                            every source is a string)
//	a mix with no string (a number beside a     every non-JSON block read
//	bool; or a JSON block)                      with to_json; the tail
//	                                            column read as JSON
//	numbers only, a real int64 among them, and  DOUBLE blocks read as BIGINT
//	every value a whole number inside int64
//	numbers only, otherwise                     nothing: DuckDB's own union
//	                                            (DOUBLE; a wide integer
//	                                            rounds, and is logged)
//
// A block stores an object or an array as its JSON text in a VARCHAR
// column, so a tail object counts with the strings: an object column keeps
// DuckDB's own union, and JSON paths work on every row.
//
// A "real int64" is a BIGINT block, or a tail integer whose float64 prints
// other digits. The member writes a float64 such as 1.785086675490693e18 as
// the literal 1785086675490693000, and the Go client reads that literal as
// an int64; that value is a float64's value, so it does not make the plan
// BIGINT, and a DOUBLE column stays DOUBLE while its tail holds rows.
//
// A block that holds a VARCHAR column with only nulls (a block types an
// all-null column as a string) does not count as a string; it is cast to
// the column's number or bool type, and so is a tail column whose rows hold
// only nulls (DuckDB types it JSON).
//
// Names are folded as DuckDB folds them (ASCII lower case). A file that
// holds two columns of one folded name ("ID" and "id") leaves that name
// alone: DuckDB itself renames one of them, and a cast list naming both is
// a bind error.
//
// Cost: a block written from this release on carries its number answers
// in its footer (parquet.NumberColumnsKey); only an older block's column is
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
	"sync/atomic"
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

// probeOpens counts the block files probeFile has opened (a cache miss),
// so a test can hold the plan's cost (Q-M1).
var probeOpens atomic.Int64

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
	// tailTypes names (folded) the tail columns to read as a given type:
	// JSON or VARCHAR for a mixed column, a number for a column whose
	// blocks have another type, or a number or BOOLEAN for a column whose
	// tail rows hold only nulls (DuckDB would type those JSON). A tail of
	// whole numbers is not pinned: the read samples every row, so a
	// fraction becomes DOUBLE on its own and whole numbers stay BIGINT.
	tailTypes map[string]string
	// nestedKeys is the most different keys one tail column holds inside an
	// object or a list. Past maxTypedJSONColumns the type pass keeps the
	// sampled read: describing that value holds the only query slot.
	nestedKeys int
	// tailColumns names (folded) a type for every tail column that holds a
	// value. pinJSONStrings uses it only for a column the JSON reader did
	// not return. It does not replace a type the reader did return.
	tailColumns map[string]string
	// tailNames is the first spelling written for a folded tail column.
	// A column the reader did not return is added under this spelling.
	tailNames map[string]string
	// rowNumbered names the block files that hold a column named
	// file_row_number, which read_parquet's own file_row_number cannot be
	// added beside (P2): a filtered view numbers their rows another way.
	rowNumbered map[string]bool
	// position is the helper column a filtered view tags rows with: a name
	// no source column folds to (R-L1). "" means positionColumn.
	position string
}

// positionName answers the plan's helper column name.
func (p castPlan) positionName() string {
	if p.position == "" {
		return positionColumn
	}

	return p.position
}

// columnCast is one column read as another type: "BIGINT", "DOUBLE" or
// "BOOLEAN" (a CAST), "JSON" (to_json), or "VARCHAR" (the value's JSON
// text, through to_json).
type columnCast struct {
	name string
	to   string
	from types.ColumnType // the block's own type of the column
}

// castsOf answers the casts for file (nil when none).
func (p castPlan) castsOf(file string) []columnCast { return p.files[file] }

// sourceKind is what the tail holds in one column.
type sourceKind struct {
	// seen: the tail holds the column, even if only as nulls.
	seen    bool
	numbers bool
	// realInts: an integer whose float64 prints other digits; only an int64
	// writes it (see the file comment).
	realInts bool
	// inexact: an integer with no exact float64 (it rounds in DOUBLE).
	inexact bool
	// fractional: a number that is not a whole number inside int64.
	fractional bool
	// strings: a string, or an object or array. A block stores an object
	// or an array as its JSON text in a VARCHAR column, so in the tail it
	// counts with the strings (T-B1). texts and objects tell the two apart:
	// a tail column that holds both is pinned VARCHAR (Q-D2).
	strings        bool
	texts, objects bool
	bools          bool
	// written is the first spelling of this column in the tail. The map
	// key is the folded name. The JSON reader looks up a key by its exact
	// spelling, so a missed column is added under this name.
	written string
	// nested is how many different keys this column holds inside an object
	// or a list. nestedNames is that set. The type pass stops at
	// maxTypedJSONColumns, so the set stops there too.
	nested      int
	nestedNames map[string]struct{}
}

// values reports whether the tail holds a value in the column.
func (k sourceKind) values() bool { return k.numbers || k.strings || k.bools }

// planCasts answers the cast plan for a view's block files and tail (see
// the file comment).
func planCasts(ctx context.Context, files []string, tailFile string) (castPlan, error) {
	plan := castPlan{
		files:       map[string][]columnCast{},
		tailTypes:   map[string]string{},
		tailColumns: map[string]string{},
		tailNames:   map[string]string{},
		rowNumbered: map[string]bool{},
	}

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

	plan.position = positionColumn
	for columns[parquet.FoldName(plan.position)] != nil {
		plan.position += "_"
	}

	for _, kind := range tail {
		if kind.nested > plan.nestedKeys {
			plan.nestedKeys = kind.nested
		}
	}

	return plan, nil
}

// blockKinds sorts one folded column's block files by type.
type blockKinds struct {
	doubles, bigints, varchars, bools, jsons, vectors []int
}

// planColumn decides one folded column's casts (the table in the file
// comment).
func planColumn(ctx context.Context, plan *castPlan, folded string, byFile map[int][]types.ColumnInfo, tail sourceKind, files []string, keys []fileKey) error {
	var blocks blockKinds
	for i, cols := range byFile {
		if len(cols) > 1 || !castableName(cols[0].Name) {
			return nil // see the file comment: DuckDB renames, a cast would fail
		}

		switch cols[0].Type {
		case types.ColumnTypeFloat64:
			blocks.doubles = append(blocks.doubles, i)
		case types.ColumnTypeInt64:
			blocks.bigints = append(blocks.bigints, i)
		case types.ColumnTypeBool:
			blocks.bools = append(blocks.bools, i)
		case types.ColumnTypeJSON:
			blocks.jsons = append(blocks.jsons, i)
		case types.ColumnTypeVector:
			blocks.vectors = append(blocks.vectors, i)
		default:
			blocks.varchars = append(blocks.varchars, i)
		}
	}

	if len(blocks.vectors) > 0 {
		return nil // a vector column is not planned
	}

	numbers := len(blocks.doubles) > 0 || len(blocks.bigints) > 0 || tail.numbers
	bools := len(blocks.bools) > 0 || tail.bools
	// Strings, objects and arrays only, or nothing: no plan, and no probe
	// (Q-M1: the probe below opens a block file; for such a column its
	// answer is never used). A tail that holds the column only as nulls
	// still needs the plan (Q-D1).
	if !numbers && !bools && len(blocks.jsons) == 0 && (!tail.seen || tail.strings) {
		if tail.texts && tail.objects {
			plan.tailTypes[folded] = "VARCHAR" // Q-D2: a string and an object in the tail
		}
		plan.noteTail(folded, tail, "")
		return nil
	}

	// A VARCHAR block that holds only nulls is not a string source.
	var strs, nulls []int
	for _, i := range blocks.varchars {
		empty, err := probeFile(ctx, keys[i], byFile[i][0].Name, "allnull")
		if err != nil {
			return err
		}

		if empty {
			nulls = append(nulls, i)
			continue
		}

		strs = append(strs, i)
	}

	nonString := append(append(append([]int{}, blocks.doubles...), blocks.bigints...), blocks.bools...)
	nonString = append(nonString, blocks.jsons...)

	switch {
	case len(strs) > 0 || tail.strings:
		// Any string: VARCHAR, every other value as its JSON text.
		if len(nonString) == 0 && !tail.numbers && !tail.bools {
			// Strings, objects and arrays only: DuckDB's own union. A tail
			// that holds the column only as nulls is read as VARCHAR
			// (DuckDB would type it JSON and parse every string, Q-D1).
			if tail.seen && !tail.values() {
				plan.tailTypes[folded] = "VARCHAR"
				plan.tailColumns[folded] = "VARCHAR"
			}
			plan.noteTail(folded, tail, "")
			return nil
		}
		addCasts(plan, nonString, byFile, files, "VARCHAR")
		if tail.seen {
			plan.tailTypes[folded] = "VARCHAR"
		}
		plan.noteTail(folded, tail, "")
		// A numbers-only tail has no type of its own here. A wide tail is
		// one map, so a column the reader does not list is absent, and the
		// number is lost. The block's type is the column's type.
		if tail.values() && plan.tailColumns[folded] == "" {
			plan.tailColumns[folded] = "VARCHAR"
		}
	case len(blocks.jsons) > 0 || numbers && bools:
		// A mix with no string: JSON.
		jsonCasts := append(append(append(append([]int{}, blocks.doubles...), blocks.bigints...), blocks.bools...), nulls...)
		addCasts(plan, jsonCasts, byFile, files, "JSON")
		if tail.values() {
			plan.tailTypes[folded] = "JSON"
		}
		plan.noteTail(folded, tail, "")
		if tail.values() && plan.tailColumns[folded] == "" {
			plan.tailColumns[folded] = "JSON"
		}
	case numbers:
		return planNumbers(ctx, plan, folded, blocks, nulls, tail, byFile, files, keys)
	case bools:
		addCasts(plan, nulls, byFile, files, "BOOLEAN")
		if tail.seen && !tail.values() {
			plan.tailTypes[folded] = "BOOLEAN"
			plan.tailColumns[folded] = "BOOLEAN"
		}
		plan.noteTail(folded, tail, "")
	}

	return nil
}

// planNumbers is planColumn for a column of numbers only: the DOUBLE
// blocks read as BIGINT when the column is BIGINT, an all-null VARCHAR
// block and an all-null tail read as the column's type. A DOUBLE column
// that rounds an integer is logged, as the seal and compaction log it.
func planNumbers(ctx context.Context, plan *castPlan, folded string, blocks blockKinds, nulls []int, tail sourceKind, byFile map[int][]types.ColumnInfo, files []string, keys []fileKey) error {
	target, err := numberTarget(ctx, blocks, tail, byFile, keys)
	if err != nil {
		return err
	}

	if target == "BIGINT" {
		addCasts(plan, blocks.doubles, byFile, files, "BIGINT")
	}

	addCasts(plan, nulls, byFile, files, target)
	// The read samples every row. A fraction is DOUBLE. Whole numbers are
	// BIGINT. Pinning those whole numbers to DOUBLE breaks integer SQL
	// (k & 1, a cast to text, a sum of large integers).
	//
	// Two tails still need a pin. An all-null tail would be read as JSON.
	// A tail of whole numbers beside a DOUBLE block would be read as
	// BIGINT, and the block's type is the column's type.
	if tail.seen && !tail.values() {
		plan.tailTypes[folded] = target
		plan.tailColumns[folded] = target
	} else if tail.numbers && !tail.fractional && len(blocks.doubles) > 0 && target == "DOUBLE" {
		plan.tailTypes[folded] = target
	}

	number := target
	if tail.numbers && !tail.fractional && len(blocks.doubles) == 0 {
		number = "BIGINT"
	}

	plan.noteTail(folded, tail, number)

	if target != "DOUBLE" || len(blocks.bigints) == 0 && !tail.inexact {
		return nil
	}

	narrow, err := allFiles(ctx, blocks.bigints, byFile, keys, "narrow")
	if err != nil {
		return err
	}

	if !narrow || tail.inexact {
		queryLogger(ctx).Warn("query: a column holds fractions and integers beyond 2^53; DuckDB reads it as DOUBLE and rounds those integers",
			"column", folded)
	}

	return nil
}

// numberTarget answers the type a numbers-only column is read as: BIGINT
// when a real int64 is among its values and every value is a whole number
// inside int64; else DOUBLE when a DOUBLE source exists; else BIGINT.
func numberTarget(ctx context.Context, blocks blockKinds, tail sourceKind, byFile map[int][]types.ColumnInfo, keys []fileKey) (string, error) {
	hasDouble := len(blocks.doubles) > 0 || tail.fractional
	realInts := len(blocks.bigints) > 0 || tail.realInts
	if !realInts {
		if hasDouble || tail.numbers {
			return "DOUBLE", nil
		}
		return "BIGINT", nil
	}

	if tail.fractional {
		return "DOUBLE", nil
	}

	whole, err := allFiles(ctx, blocks.doubles, byFile, keys, "whole")
	if err != nil {
		return "", err
	}

	if whole {
		return "BIGINT", nil
	}

	return "DOUBLE", nil
}

// noteTail records the type of a tail column that holds a value, so a
// column the JSON sample missed can still be read. number is the number
// type from numberTarget, or "" when the column is not numbers only.
func (plan *castPlan) noteTail(folded string, tail sourceKind, number string) {
	if tail.written != "" {
		plan.tailNames[folded] = tail.written
	}

	typ := tailColumnType(tail, number)
	if typ == "" {
		return
	}

	plan.tailColumns[folded] = typ
}

// tailColumnType answers the type for a tail column the sample did not
// return. An all-null column has no type here. The caller records that
// pin itself.
func tailColumnType(tail sourceKind, number string) string {
	switch {
	case !tail.values():
		return ""
	case tail.strings && (tail.numbers || tail.bools || tail.texts && tail.objects):
		return "VARCHAR"
	case tail.objects && !tail.texts:
		return "JSON"
	case tail.texts:
		return "VARCHAR"
	case tail.numbers && tail.bools:
		return "JSON"
	case tail.bools:
		return "BOOLEAN"
	case tail.numbers && number != "":
		return number
	default:
		return ""
	}
}

// addCasts casts the column in each of the files to to.
func addCasts(plan *castPlan, indexes []int, byFile map[int][]types.ColumnInfo, files []string, to string) {
	for _, i := range indexes {
		plan.files[files[i]] = append(plan.files[files[i]], columnCast{name: byFile[i][0].Name, to: to, from: byFile[i][0].Type})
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
		switch cast.to {
		case "JSON":
			parts[i] = fmt.Sprintf("to_json(%s) AS %s", quoted, quoted)
			continue
		case "VARCHAR":
			// Each value's text as the member's writer stores a non-string
			// in a string column (7, 2.5, true, {"a":1}; see textExpr).
			parts[i] = fmt.Sprintf("%s AS %s", textExpr(quoted, cast.from), quoted)
			continue
		}
		parts[i] = fmt.Sprintf("CAST(%s AS %s) AS %s", quoted, cast.to, quoted)
	}

	return " REPLACE (" + strings.Join(parts, ", ") + ")"
}

// textExpr answers the SQL that reads column (quoted) of a block of type
// from as the text the member's writer stores for each value in a string
// column (pkg/parquet textOf): Go's JSON form of a number (7, not 7.0;
// 1e+21; 0.000001), true or false, an object's or array's JSON text, and
// NaN, +Inf, -Inf. A vector in a JSON block reads as its "vector:" cell
// text, where the seal writes its array; vectors beside other kinds are
// rare and stay so.
func textExpr(quoted string, from types.ColumnType) string {
	switch from {
	case types.ColumnTypeFloat64:
		return doubleText(quoted)
	case types.ColumnTypeJSON:
		return fmt.Sprintf("CASE WHEN json_type(%[1]s) = 'VARCHAR' THEN %[1]s->>'$' WHEN json_type(%[1]s) = 'DOUBLE' THEN %[2]s ELSE CAST(%[1]s AS VARCHAR) END",
			quoted, doubleText("CAST("+quoted+" AS DOUBLE)"))
	}

	return "CAST(" + quoted + " AS VARCHAR)"
}

// doubleText is textExpr for a DOUBLE expression: DuckDB's JSON text of
// the double, without a trailing .0 and with a signed exponent, which is
// encoding/json's form (checked value by value in numeric_test.go).
func doubleText(expr string) string {
	return fmt.Sprintf("CASE WHEN isnan(%[1]s) THEN 'NaN' WHEN isinf(%[1]s) AND %[1]s > 0 THEN '+Inf' WHEN isinf(%[1]s) THEN '-Inf' "+
		`ELSE regexp_replace(regexp_replace(CAST(to_json(%[1]s) AS VARCHAR), '\.0$', ''), 'e([0-9])', 'e+\1') END`, expr)
}

// tailKindSet is, per folded column, what a tail holds.
type tailKindSet map[string]sourceKind

// observe records one tail record, as SDKTail writes it: each value is
// classified from its Go type, so the tail is never parsed again.
func (s tailKindSet) observe(rec types.Record) {
	for name, value := range rec {
		folded := parquet.FoldName(name)
		kind := s[folded]
		if kind.written == "" {
			kind.written = name
		}
		kind.observe(value)
		s[folded] = kind
	}
}

// observe records one tail value from its Go type (the Go client's read:
// an integer literal is an int64, a fraction a float64).
func (k *sourceKind) observe(value any) {
	k.seen = true
	switch v := value.(type) {
	case nil:
	case int64:
		k.numbers = true
		k.realInts = k.realInts || !floatSpelled(v)
		k.inexact = k.inexact || float64(v) >= 1<<63 || int64(float64(v)) != v
	case float64:
		k.numbers = true
		k.fractional = k.fractional || !parquet.IntegralFloat(v)
	case bool:
		k.bools = true
	case string:
		k.strings, k.texts = true, true
	case map[string]any:
		k.strings, k.objects = true, true
		k.noteObject(v)
	case types.Record:
		k.strings, k.objects = true, true
		k.noteObject(map[string]any(v))
	case []any:
		k.strings, k.objects = true, true
		for _, item := range v {
			k.walkNested(item)
		}
	default:
		k.strings, k.objects = true, true // an object or an array
	}
}

// noteObject counts the different keys inside one object. The count stops
// just past the type-pass limit.
func (k *sourceKind) noteObject(obj map[string]any) {
	if k.nested > maxTypedJSONColumns {
		return
	}

	if k.nestedNames == nil {
		k.nestedNames = map[string]struct{}{}
	}

	for name, val := range obj {
		if _, seen := k.nestedNames[name]; !seen {
			if k.nested > maxTypedJSONColumns {
				return
			}

			k.nestedNames[name] = struct{}{}
			k.nested++
		}

		k.walkNested(val)
	}
}

// walkNested counts keys inside a nested object or list. A scalar adds none.
func (k *sourceKind) walkNested(value any) {
	switch v := value.(type) {
	case map[string]any:
		k.noteObject(v)
	case types.Record:
		k.noteObject(map[string]any(v))
	case []any:
		for _, item := range v {
			k.walkNested(item)
		}
	}
}

// floatSpelled reports whether i's float64 prints i's own digits, so the
// literal may be a float64's (see the file comment).
func floatSpelled(i int64) bool {
	return strconv.FormatFloat(float64(i), 'f', -1, 64) == strconv.FormatInt(i, 10)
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
			if kind.written == "" {
				kind.written = name
			}
			kind.add(value)
			kinds[folded] = kind
		}
	}

	return kinds, nil
}

// add records one tail value read back from the file, by its literal the
// way the Go client reads it (types.ReadNumber).
func (k *sourceKind) add(value any) {
	if number, ok := value.(json.Number); ok {
		k.observe(types.ReadNumber(number))
		return
	}

	k.observe(value)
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
// "narrow": parquet.IntColumnNarrow, "allnull": parquet.ColumnAllNull) for
// one column of one file, through
// the cache. A scan stops when ctx ends; its answer is then not cached.
func probeFile(ctx context.Context, key fileKey, column, question string) (bool, error) {
	cacheKey := probeKey{file: key, column: column, question: question}
	numericCache.Lock()
	answer, ok := numericCache.answers[cacheKey]
	numericCache.Unlock()
	if ok {
		return answer, nil
	}

	probeOpens.Add(1)
	f, err := os.Open(key.path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	ask := parquet.FloatColumnIntegral
	switch question {
	case "narrow":
		ask = parquet.IntColumnNarrow
	case "allnull":
		ask = parquet.ColumnAllNull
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
