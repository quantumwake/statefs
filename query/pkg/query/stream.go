package query

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Results stream through COPY.
//
// go-duckdb (v2.3.3, and every release through duckdb-go v2.20001.0)
// builds a WHOLE result inside DuckDB before Go reads its first row. A
// size cap that Go applies while it reads therefore comes too late: a
// SELECT * over a wide-text namespace has passed DuckDB's memory_limit (a
// refusal) or the pod's limit (a kill) before Go counts one byte.
//
// COPY does not build the result. DuckDB writes it to a file one chunk at
// a time, so its memory does not grow with the result. A data statement
// (one that reads rows; DESCRIBE, SHOW and SUMMARIZE keep collectRows) is
// answered in two steps, and neither step holds the result in memory:
//
//  1. spillRows COPYs the checked statement to result.parquet, in a result
//     directory of this query's own inside allowedDir. A
//     watcher reads the file's size while COPY runs and interrupts it when
//     the file passes MaxResultBytes: the query is refused with the size
//     error, and nothing past the cap was built. When COPY ends under the
//     cap, DuckDB measures the answer's JSON size from the file
//     (checkAnswerSize) before Go reads a row: a file of NULLs or repeated
//     values is small and its answer need not be.
//  2. The handler reads the file back, in a second DuckDB that can reach
//     only that directory, and writes the rows one at a time: as the JSON
//     answer (byte for byte the shape collectRows produced) or as NDJSON.
//
// An export (export.go) runs step 1 with Parquet compression and a far
// larger cap, and sends the file while COPY writes it.
//
// The caller's SQL is placed inside server-built SQL here (COPY, DESCRIBE).
// That is sound because of what the gate already proved: the text parsed
// on its own as exactly one statement, so it opens no string, quoted
// name or comment that runs past its end (DuckDB refuses an unterminated
// one), and a trailing line comment ends at the newline the server puts
// after it. checkEmbedding proves the same thing again, directly: DuckDB
// must parse the text inside parentheses as the statement the gate
// checked, or the query is refused.

// resultDirPrefix names each query's result directory, created inside
// allowedDir before the lock (executeLocked) and removed when the answer
// is written. The directory is never allowed; its one result file is, by
// exact path (allowedPaths).
//
// It must sort BEFORE spillDirPrefix. DuckDB 1.3.2 checks a path against
// the nearest allowed directory that sorts at or before it, and the spill
// directory is an allowed directory of its own (DuckDB adds
// temp_directory). A result file that sorted after the spill directory
// would be checked against the spill directory and refused.
// "~duckdb-result-" < "~duckdb-spill-", so the spill directory is never
// its nearest entry.
const resultDirPrefix = "~duckdb-result-"

// resultFileName is the file a query's rows are COPYed to.
const resultFileName = "result.parquet"

// spillCopyOptions write the answer's rows as plain values: no
// compression, no string dictionary, so the file's size follows the
// values' size and the watcher stops a wide result early. (It does not
// bound NULLs and repeated values; checkAnswerSize does.) A row group is 2048 rows: COPY holds a
// row group in memory before it writes it, and DuckDB's default (122,880
// rows) of 20 KB rows was killed in a 768Mi pod (see the pull request).
const spillCopyOptions = "FORMAT parquet, COMPRESSION uncompressed, STRING_DICTIONARY_PAGE_SIZE_LIMIT 1, ROW_GROUP_SIZE 2048"

// resultPoll is how often the result file's size is read while COPY runs.
const resultPoll = 20 * time.Millisecond

// errOverLimit is the sentinel under a COPY that passed its size limit.
var errOverLimit = errors.New("the result file passed its size limit")

// resultColumn is one column of a statement's result, as DESCRIBE names it.
type resultColumn struct {
	name string
	typ  string
}

// spillFile is a result COPYed to disk, waiting to be read back. Its
// directory is removed by close.
type spillFile struct {
	dir  string
	file string

	// read is the select list that reads the file back: "*", or one item
	// per column when a column was COPYed as text (see spillSource).
	read string

	// rawJSON marks, by position, the JSON columns: COPYed as their text and
	// answered as raw JSON (json.RawMessage), so a number in a JSON cell
	// keeps its digits. go-duckdb decodes a JSON value with encoding/json,
	// which turns every number into a float64 (an integer beyond 2^53
	// rounds).
	rawJSON []bool

	memoryLimit int64
}

// close removes the result directory.
func (f *spillFile) close() {
	if f == nil {
		return
	}

	if err := os.RemoveAll(f.dir); err != nil {
		slog.Warn("could not remove a result directory", "dir", f.dir, "error", err)
	}
}

// spillRows answers a checked data statement through COPY (step 1 above).
// The returned result carries the columns and the bookkeeping; its rows
// are read from the file when the answer is written (eachRow).
func (s *Service) spillRows(ctx context.Context, conn *sql.Conn, checked checkedStatement, plan execution) (*QueryResult, error) {
	if err := checkEmbedding(ctx, conn, checked.sql); err != nil {
		return nil, err
	}

	columns, err := describeResult(ctx, conn, checked.sql)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}

	source, read, rawJSON, err := spillSource(checked.sql, columns)
	if err != nil {
		return nil, err
	}

	// The result directory and file were named before the lock
	// (executeLocked): the file is in allowed_paths, the directory is not.
	spill := &spillFile{dir: filepath.Dir(plan.resultFile), file: plan.resultFile, read: read, rawJSON: rawJSON, memoryLimit: plan.memoryLimit}
	budget := s.resultBudget()
	rows, err := copyBounded(ctx, conn, copyStatement(source, spill.file, spillCopyOptions), spill.file, budget)
	if err == nil {
		err = checkAnswerSize(ctx, conn, spill, columns, budget)
	}

	if err != nil {
		spill.close()
		return nil, resultRefusal(err, budget)
	}

	names := make([]string, len(columns))
	for i, c := range columns {
		names[i] = c.name
	}

	return &QueryResult{
		Columns:   names,
		Rows:      [][]any{},
		Truncated: checked.capped && rows >= int64(s.maxRows()),
		rowCount:  rows,
		spill:     spill,
	}, nil
}

// resultRefusal turns a failed result COPY into the caller's answer: the
// size refusal, or DuckDB's own error as collectRows would have reported
// it.
func resultRefusal(err error, budget int64) error {
	if !errors.Is(err, errOverLimit) {
		return fmt.Errorf("query: %w", err)
	}

	return &callerError{
		public: fmt.Sprintf("the result is larger than %d bytes, the most a query answers; narrow the query, select fewer columns, or use export", budget),
		cause:  fmt.Errorf("%w: %w", errResultTooLarge, err),
	}
}

// checkAnswerSize measures, in DuckDB, what the answer read from the file
// will cost before Go reads a row of it, and answers errOverLimit past
// budget. The file's size does not bound it: a list of 30 million NULLs is
// 241 bytes of Parquet and 150 MB of JSON, and go-duckdb builds a row's
// value in Go memory before one byte of it can be counted (security
// review, 2026-12-06). The cost of a value is the length of its JSON
// text, plus 5 bytes for each of < > & (the JSON encoder writes each as 6
// bytes), plus, for a nested value, 64 bytes for each element it holds
// (counted as the , : [ { in its JSON): go-duckdb builds a Go value per
// element, and a list of two million {'a': 1} structs was 16 MB of JSON
// and 874 MiB of Go heap (second round). A NULL costs 4.
func checkAnswerSize(ctx context.Context, conn *sql.Conn, spill *spillFile, columns []resultColumn, budget int64) error {
	if len(columns) == 0 {
		return nil
	}

	texts := make([]string, len(columns))
	aliases := make([]string, len(columns))
	costs := make([]string, len(columns))
	for i, c := range columns {
		x, j := "x"+strconv.Itoa(i), "j"+strconv.Itoa(i)
		aliases[i] = x
		texts[i] = "CAST(to_json(" + x + ") AS VARCHAR) AS " + j
		cost := "strlen(" + j + ") + 5 * " + countOf(j, `[<>&]`)
		if nestedType(c.typ) {
			cost += " + 64 * " + countOf(j, `[,:\[{]`)
		}

		costs[i] = "sum(coalesce(" + cost + ", 4))"
	}

	query := "SELECT " + strings.Join(costs, ", ") + " FROM (SELECT " + strings.Join(texts, ", ") +
		" FROM read_parquet('" + escapeLit(spill.file) + "') AS f(" + strings.Join(aliases, ", ") + "))"
	sums := make([]sql.NullInt64, len(columns))
	ptrs := make([]any, len(columns))
	for i := range sums {
		ptrs[i] = &sums[i]
	}

	if err := conn.QueryRowContext(ctx, query).Scan(ptrs...); err != nil {
		// DuckDB's message quotes the result file's path (S2).
		return &callerError{public: "the query's result could not be measured", cause: fmt.Errorf("measure the answer: %w", err)}
	}

	var total int64
	for _, sum := range sums {
		total += sum.Int64
	}

	if total > budget {
		return fmt.Errorf("%w: the answer costs %d bytes", errOverLimit, total)
	}

	return nil
}

// countOf renders the SQL for how many characters of column j match the
// one-character class.
func countOf(j, class string) string {
	return "(strlen(" + j + ") - strlen(regexp_replace(" + j + ", '" + class + "', '', 'g')))"
}

// nestedType reports whether a value of type typ becomes a nested Go value
// (a list, an array, a struct, a map, or parsed JSON).
func nestedType(typ string) bool {
	words := typeWords(typ)
	return strings.Contains(words, "[") || strings.HasPrefix(words, "STRUCT(") || strings.HasPrefix(words, "MAP(") || words == "JSON"
}

// copyStatement renders the COPY of source (a statement, or a projection
// over one) to file. source starts and ends with a newline when it is the
// caller's text, so a trailing line comment ends before the ")".
func copyStatement(source, file, options string) string {
	return "COPY (" + source + ") TO '" + escapeLit(file) + "' (" + options + ")"
}

// copyBounded runs copySQL on conn while a watcher reads the size of the
// file it writes. When the file passes limit (0 = no limit) the COPY is
// interrupted and errOverLimit is answered. It answers the rows COPY wrote.
func copyBounded(ctx context.Context, conn *sql.Conn, copySQL, file string, limit int64) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var over atomic.Bool
	stop := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		watchSize(file, limit, stop, func() {
			over.Store(true)
			cancel()
		})
	}()

	res, err := conn.ExecContext(ctx, copySQL)
	close(stop)
	<-watched
	if over.Load() || (limit > 0 && fileSize(file) > limit) {
		return 0, errOverLimit
	}

	if err != nil {
		return 0, err
	}

	rows, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows written: %w", err)
	}

	return rows, nil
}

// watchSize calls over once when file grows past limit, and returns then
// or when stop closes. A zero limit watches nothing.
func watchSize(file string, limit int64, stop <-chan struct{}, over func()) {
	if limit <= 0 {
		return
	}

	tick := time.NewTicker(resultPoll)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}

		if fileSize(file) > limit {
			over()
			return
		}
	}
}

// fileSize answers the size of file, or 0 when it does not exist yet.
func fileSize(file string) int64 {
	info, err := os.Stat(file)
	if err != nil {
		return 0
	}

	return info.Size()
}

// checkEmbedding proves that text, placed between "(\n" and "\n)", is
// parsed by DuckDB as exactly the statement the gate checked: the
// subquery of SELECT * FROM (\n<text>\n) must equal text's own parse
// (source positions aside), and nothing else may sit around it. Every
// place this file puts the caller's text inside server SQL uses that same
// framing, so a text that could close the parenthesis early, or reach
// past it, is refused here before any COPY runs.
func checkEmbedding(ctx context.Context, q rowQuerier, text string) error {
	refusal := fmt.Errorf("this query could not be checked inside the service's own SQL, so it is refused")
	alone, err := serializedStatement(ctx, q, text)
	if err != nil {
		return err
	}

	framed, err := serializedStatement(ctx, q, "SELECT * FROM (\n"+text+"\n) AS statefs_result")
	if err != nil {
		return refusal
	}

	if err := singleNamespace(framed, kindData); err != nil {
		return err
	}

	inner, ok := framedSubquery(framed)
	if !ok {
		return refusal
	}

	root, _ := alone.(map[string]any)
	want, err := normalizedForm(root["node"])
	if err != nil {
		return refusal
	}

	got, err := normalizedForm(inner)
	if err != nil || got != want {
		return refusal
	}

	return nil
}

// framedSubquery answers the subquery node of SELECT * FROM (…) AS
// statefs_result, and false when the parse has any other shape: more than
// the one star, any clause besides FROM, or a FROM that is not that one
// subquery.
func framedSubquery(statement any) (any, bool) {
	root, _ := statement.(map[string]any)
	node, _ := root["node"].(map[string]any)
	if node["type"] != "SELECT_NODE" || node["where_clause"] != nil || node["having"] != nil || node["qualify"] != nil {
		return nil, false
	}

	list, _ := node["select_list"].([]any)
	modifiers, _ := node["modifiers"].([]any)
	groups, _ := node["group_expressions"].([]any)
	if len(list) != 1 || len(modifiers) != 0 || len(groups) != 0 || len(cteNames(node)) != 0 {
		return nil, false
	}

	star, _ := list[0].(map[string]any)
	from, _ := node["from_table"].(map[string]any)
	if star["class"] != "STAR" || from["type"] != "SUBQUERY" || from["alias"] != "statefs_result" {
		return nil, false
	}

	subquery, _ := from["subquery"].(map[string]any)
	inner, ok := subquery["node"]
	return inner, ok
}

// describeResult answers the result columns of text (DESCRIBE binds the
// statement and runs none of it).
func describeResult(ctx context.Context, conn *sql.Conn, text string) ([]resultColumn, error) {
	rows, err := conn.QueryContext(ctx, "DESCRIBE\n"+text+"\n")
	if err != nil {
		return nil, err
	}

	defer rows.Close()
	width, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	var columns []resultColumn
	for rows.Next() {
		cells := make([]any, len(width))
		ptrs := make([]any, len(width))
		for i := range cells {
			ptrs[i] = &cells[i]
		}

		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}

		name, _ := cells[0].(string)
		typ, _ := cells[1].(string)
		columns = append(columns, resultColumn{name: name, typ: typ})
	}

	return columns, rows.Err()
}

// textTypes are the column types whose values do not come back from a
// Parquet file as they went in (checked against DuckDB 1.3.2): HUGEINT
// and UHUGEINT are written as DOUBLE, VARINT and BIT as VARCHAR, and a TIME
// WITH TIME ZONE loses its offset. A column of exactly one of these types
// is COPYed as VARCHAR and cast back to it on reading, which is exact. The
// cast-back type is this map's constant, never text DESCRIBE printed.
var textTypes = map[string]string{
	"HUGEINT":             "HUGEINT",
	"UHUGEINT":            "UHUGEINT",
	"VARINT":              "VARINT",
	"BIT":                 "BIT",
	"TIME WITH TIME ZONE": "TIME WITH TIME ZONE",
}

// unanswerableTypes match a type that cannot be COPYed and read back as it
// was: one of textTypes NESTED in a list, struct, map or array (a VARCHAR
// round trip of a nested value breaks on strings holding ] or }), and a
// UNION (it comes back as a STRUCT). A result with such a column is
// refused with a hint to cast it; it is not read directly, because the
// direct read holds the whole result in memory.
//
// A word counts as a type only where a type ends: before a comma, a
// closing parenthesis, an array bracket or the end. An unquoted struct
// field may be named like a type (STRUCT(HUGEINT INTEGER) has a field
// named HUGEINT), and a field name is always followed by a space.
var unanswerableTypes = regexp.MustCompile(`(\b(U?HUGEINT|VARINT|BIT)|TIME WITH TIME ZONE)($|[,)\[])|\bUNION\(`)

// typeWords answers typ with every quoted part (a "field name" or an
// 'enum value', each with its doubled-quote escapes) replaced by _, so
// only the type's own words are left to match. It reads left to right,
// so a quote character inside the other kind of quotes is not mistaken
// for an opening one.
func typeWords(typ string) string {
	var out strings.Builder
	for i := 0; i < len(typ); i++ {
		quote := typ[i]
		if quote != '"' && quote != '\'' {
			out.WriteByte(quote)
			continue
		}

		i = closingQuote(typ, i+1, quote)
		out.WriteByte('_')
	}

	return out.String()
}

// closingQuote answers the index of the quote that closes a quoted part
// starting at from (a doubled quote is an escape), or the end of typ.
func closingQuote(typ string, from int, quote byte) int {
	for j := from; j < len(typ); j++ {
		if typ[j] != quote {
			continue
		}

		if j+1 < len(typ) && typ[j+1] == quote {
			j++
			continue
		}

		return j
	}

	return len(typ)
}

// spillSource answers what COPY reads and the select list that reads the
// file back. When every column survives Parquet it is the statement
// itself and "*". Otherwise each column is renamed by position (c0, c1,
// ...; a result may repeat a name), a column of one of textTypes is
// COPYed as VARCHAR, and the read list casts it back. A column that holds
// one of unanswerableTypes in any other way is refused.
func spillSource(text string, columns []resultColumn) (string, string, []bool, error) {
	framed := "\n" + text + "\n"
	cast := false
	var rawJSON []bool
	for i, c := range columns {
		if c.typ == "JSON" {
			if rawJSON == nil {
				rawJSON = make([]bool, len(columns))
			}
			rawJSON[i] = true
			cast = true
			continue
		}

		if _, ok := textTypes[c.typ]; ok {
			cast = true
			continue
		}

		if unanswerableTypes.MatchString(typeWords(c.typ)) {
			return "", "", nil, fmt.Errorf("column %q has type %s, which the query service cannot answer exactly; cast it, for example to VARCHAR, DOUBLE or a member type", c.name, c.typ)
		}
	}

	if !cast {
		return framed, "*", nil, nil
	}

	aliases := make([]string, len(columns))
	project := make([]string, len(columns))
	read := make([]string, len(columns))
	for i, c := range columns {
		alias := "c" + strconv.Itoa(i)
		aliases[i], project[i], read[i] = alias, alias, alias
		if c.typ == "JSON" {
			// Its text, read back as text; each() answers it as raw JSON.
			project[i] = "CAST(" + alias + " AS VARCHAR) AS " + alias
			continue
		}

		back, ok := textTypes[c.typ]
		if !ok {
			continue
		}

		project[i] = "CAST(" + alias + " AS VARCHAR) AS " + alias
		read[i] = "CAST(" + alias + " AS " + back + ") AS " + alias
	}

	source := "SELECT " + strings.Join(project, ", ") + " FROM (" + framed + ") AS statefs_result(" + strings.Join(aliases, ", ") + ")"
	return source, strings.Join(read, ", "), rawJSON, nil
}

// eachRow calls fn with every row of the result, in order: from memory
// (collectRows) or from the result file (spillRows). The cells passed are
// fn's to keep.
func (r *QueryResult) eachRow(ctx context.Context, fn func([]any) error) error {
	if r.spill == nil {
		for _, row := range r.Rows {
			if err := fn(row); err != nil {
				return err
			}
		}

		return nil
	}

	return r.spill.each(ctx, fn)
}

// each reads the result file back in a FRESH DuckDB that may open that one
// file (allowed_paths) and no directory: the statement it runs is the
// server's own, and the file it reads holds only this query's rows. Its
// temp_directory is the result directory, which holds nothing else.
func (f *spillFile) each(ctx context.Context, fn func([]any) error) error {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return fmt.Errorf("open duckdb: %w", err)
	}

	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("duckdb connection: %w", err)
	}

	defer conn.Close()
	setup := []string{
		"SET allowed_directories=[]",
		fmt.Sprintf("SET allowed_paths=['%s']", escapeLit(f.file)),
		fmt.Sprintf("SET temp_directory='%s'", escapeLit(f.dir)),
		fmt.Sprintf("SET max_temp_directory_size='%s'", maxSpillSize),
		fmt.Sprintf("SET memory_limit='%dB'", f.memoryLimit),
		fmt.Sprintf("SET threads=%d", duckDBThreads),
		"SET preserve_insertion_order=true",
		"SET autoinstall_known_extensions=false",
		"SET autoload_known_extensions=false",
		"SET enable_external_access=false",
		"SET lock_configuration=true",
	}
	for _, stmt := range setup {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return &callerError{public: "the query's result could not be read", cause: fmt.Errorf("configure read-back (%s): %w", stmt, err)}
		}
	}

	rows, err := conn.QueryContext(ctx, "SELECT "+f.read+" FROM read_parquet('"+escapeLit(f.file)+"')")
	if err != nil {
		return &callerError{public: "the query's result could not be read", cause: fmt.Errorf("read back %s: %w", f.file, err)}
	}

	defer rows.Close()
	width, err := rows.Columns()
	if err != nil {
		return fmt.Errorf("result columns: %w", err)
	}

	for rows.Next() {
		cells := make([]any, len(width))
		ptrs := make([]any, len(width))
		for i := range cells {
			ptrs[i] = &cells[i]
		}

		if err := rows.Scan(ptrs...); err != nil {
			return fmt.Errorf("read row: %w", err)
		}

		for i, raw := range f.rawJSON {
			if text, ok := cells[i].(string); raw && ok {
				cells[i] = json.RawMessage(text)
			}
		}

		if err := fn(normalizeCells(cells)); err != nil {
			return err
		}
	}

	return rows.Err()
}

// rowsAnswered answers how many rows the result holds.
func (r *QueryResult) rowsAnswered() int64 {
	if r.spill == nil {
		return int64(len(r.Rows))
	}

	return r.rowCount
}

// release removes what the result keeps on disk. It is safe on nil and
// more than once.
func (r *QueryResult) release() {
	if r == nil || r.spill == nil {
		return
	}

	r.spill.close()
	r.spill = nil
}
