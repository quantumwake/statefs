package query

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// The statement gate: what one caller statement may be, decided from
// DuckDB's own parse of it (json_serialize_sql — parse only, no I/O).
//
// checkStatement is the single-namespace rule (singleNamespace: the AST
// walk and every rule of the statement gate) plus two decisions the parse
// makes possible:
//
//   - its KIND. Two catalog statements need no rows at all, and the
//     service answers them without fetching the namespace's blocks:
//     DESCRIBE rows (the newest sealed block and the tail give the column
//     list) and SHOW TABLES (the locked DuckDB holds one table, rows).
//   - its ROW CAP. The outermost statement's LIMIT bounds the rows DuckDB
//     builds. go-duckdb (v2.3.3 and every later release, checked
//     2026-12-06) MATERIALIZES a whole result before the first row is
//     read, so the cap must be in the statement: a cap applied while
//     reading would come too late.
//
// The gate runs TWICE with the same code: once before any block is
// fetched (preflight, on a shared parse-only DuckDB, so a refused
// statement costs no fetch and the kind can pick the view), and again on
// the connection that executes it, against the exact text it executes.

// statementKind is what a checked statement needs from the namespace.
type statementKind int

const (
	// kindData reads rows: the full view (or a filtered one).
	kindData statementKind = iota

	// kindDescribeRows is exactly DESCRIBE rows (also DESC rows, SHOW
	// rows, DESCRIBE TABLE rows): the column list, from the schema view.
	kindDescribeRows

	// kindShowTables is exactly SHOW TABLES: the one table name, no data.
	kindShowTables
)

// checkedStatement is a statement the gate admitted: its kind, the text
// that executes, whether the service appended the row cap to it, and
// whether it is a DESCRIBE, SHOW or SUMMARIZE (show), which answers one
// row per column and keeps the direct read path (no COPY).
type checkedStatement struct {
	kind   statementKind
	sql    string
	capped bool
	show   bool
}

// uncapped is the row cap of an export: no LIMIT is appended or checked,
// because an export is bounded by the size of the file it writes
// (MaxExportBytes and the disk's headroom), not by its row count.
const uncapped = 0

// rowQuerier is what the gate parses through: the executing *sql.Conn, or
// the shared parser *sql.DB.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// catalogHint names what DESCRIBE and SHOW support, for a refusal of a
// statement that starts with one of them.
const catalogHint = "a query sees one table, rows: use DESCRIBE rows for its columns or SHOW TABLES to list it"

// checkStatement is the gate. It answers the statement to execute or the
// refusal, and never answers a statement it did not parse in full.
// maxRows is the row cap; uncapped (an export) skips the LIMIT rule only.
func checkStatement(ctx context.Context, q rowQuerier, userSQL string, maxRows int) (checkedStatement, error) {
	text := oneStatement(userSQL)
	statement, err := serializedStatement(ctx, q, text)
	if err != nil {
		return checkedStatement{}, withCatalogHint(userSQL, err)
	}

	kind, err := classify(ctx, q, statement)
	if err != nil {
		return checkedStatement{}, err
	}

	// Every kind goes through the whole gate. SHOW TABLES is no exception:
	// its SHOW_REF names DuckDB's fixed catalog listing, and that one name
	// is admitted only for the exact statement (singleNamespace), which
	// runs over a view that holds nothing but `rows`.
	if err := singleNamespace(statement, kind); err != nil {
		return checkedStatement{}, withCatalogHint(userSQL, err)
	}

	// DESCRIBE, SHOW and SUMMARIZE answer one row per column: no cap.
	if kind == kindShowTables || isShowStatement(statement) {
		return checkedStatement{kind: kind, sql: text, show: true}, nil
	}

	if maxRows == uncapped {
		return checkedStatement{kind: kind, sql: text}, nil
	}

	appendCap, err := checkRowLimit(statement, maxRows)
	if err != nil {
		return checkedStatement{}, err
	}

	if !appendCap {
		return checkedStatement{kind: kind, sql: text}, nil
	}

	return capStatement(ctx, q, text, maxRows)
}

// capStatement appends the row cap to text and checks the RESULT again:
// it must still parse as one statement, pass the single-namespace rule,
// and carry the cap as its outermost LIMIT. The cap goes on its own line,
// so a trailing line comment ends before it. A trick that hides the cap
// (an unterminated block comment, a second statement) fails this check,
// and the statement is refused rather than run without its cap.
func capStatement(ctx context.Context, q rowQuerier, text string, maxRows int) (checkedStatement, error) {
	capped := text + "\nLIMIT " + strconv.Itoa(maxRows)
	refusal := fmt.Errorf("the service could not add its row cap (%d) to this query, so it is refused: end it without a trailing comment, or add LIMIT n (n at most %d)", maxRows, maxRows)

	statement, err := serializedStatement(ctx, q, capped)
	if err != nil {
		return checkedStatement{}, refusal
	}

	if err := singleNamespace(statement, kindData); err != nil {
		return checkedStatement{}, err
	}

	limit, ok := outermostLimit(statement)
	if !ok || limit != int64(maxRows) {
		return checkedStatement{}, refusal
	}

	return checkedStatement{kind: kindData, sql: capped, capped: true}, nil
}

// withCatalogHint adds catalogHint to a refusal of a statement that starts
// with DESCRIBE, DESC or SHOW — DuckDB's own "syntax error at or near
// LIKE" does not tell a caller what to type instead.
func withCatalogHint(userSQL string, err error) error {
	switch leadingKeyword(userSQL) {
	case "DESCRIBE", "DESC", "SHOW":
		return fmt.Errorf("%w; %s", err, catalogHint)
	default:
		return err
	}
}

// leadingKeyword answers the statement's first word, upper-cased, with
// comments removed (ValidateReadOnly's reading of it).
func leadingKeyword(userSQL string) string {
	stripped := blockComment.ReplaceAllString(userSQL, " ")
	stripped = lineComment.ReplaceAllString(stripped, " ")
	m := firstWordRe.FindStringSubmatch(strings.TrimSpace(stripped))
	if m == nil {
		return ""
	}

	return strings.ToUpper(m[1])
}

// singleNamespace enforces the SINGLE-NAMESPACE RULE with DuckDB's own
// parser rather than a pattern match: on the statement as
// json_serialize_sql serialized it (parse only, no I/O),
//
//   - every table it names must be `rows` or a CTE in scope where it is
//     named (walk has the scope rules, which follow DuckDB's binder),
//   - every WITH name must be a plain identifier (plainName),
//   - every TABLE FUNCTION it invokes must be in allowedTableFuncs (which
//     is empty), and
//   - no scalar function may be one of deniedScalarFuncs.
//
// A cross-namespace join, a file-reading table function, and the
// `postings` table a filtered query builds are all refused here however
// deeply they are nested.
//
// The first two rules are what keep a FILE from being named as a table.
// DuckDB opens any table name it cannot bind that looks like a file path
// (a replacement scan), and the cache root holds every namespace's blocks.
// So a table name is admitted only when DuckDB will certainly bind it to
// `rows` or to a CTE, and a plain identifier can never be a path. Behind
// the gate, the locked DuckDB may open only the view's own files and its
// spill directory (lockDown, which also records DuckDB's one known gap).
//
// The one other name admitted is the fixed catalog listing SHOW TABLES
// names, and only when kind is kindShowTables — which classify answers
// only for a statement STRUCTURALLY identical to the canonical SHOW
// TABLES, so nothing else can ride it. The name is taken from DuckDB's
// own parse of the canonical statement (catalogForms), not written here.
//
// checkStatement runs it on the text that executes, so the statement that
// is CHECKED is the statement that EXECUTES (with the row cap appended, it
// runs again on the capped text).
func singleNamespace(statement any, kind statementKind) error {
	scan := newASTScan()
	scan.walk(statement, nil)
	for _, table := range sortedNames(scan.tables) {
		if strings.ToLower(table) == boundViewName {
			continue
		}

		if kind == kindShowTables && showTablesNames()[table] {
			continue
		}

		return fmt.Errorf("query references table %q — one query may only read its own namespace (rows)", table)
	}

	for _, name := range sortedNames(scan.cteNames) {
		if !plainName.MatchString(name) {
			return fmt.Errorf("WITH name %q is not allowed: use letters, digits and underscores", name)
		}
	}

	for _, function := range sortedNames(scan.tableFuncs) {
		if !allowedTableFuncs[strings.ToLower(function)] {
			return fmt.Errorf("function %q is not allowed", function)
		}
	}

	for _, function := range sortedNames(scan.funcs) {
		if deniedScalarFuncs[function] {
			return fmt.Errorf("function %q is not allowed: it answers about the service, not about rows", function)
		}
	}

	return nil
}

// ─── kind ───────────────────────────────────────────────────────────────

// canonicalForms holds the normalized parse of each catalog statement,
// computed once from the same DuckDB build the gate parses with. A failed
// computation is not kept, so the next statement tries again.
var canonicalForms struct {
	mu       sync.Mutex
	ready    bool
	describe string
	show     string

	// showNames is what the canonical SHOW TABLES names as a table (its
	// SHOW_REF): the one name singleNamespace admits besides `rows`, and
	// only for kindShowTables.
	showNames map[string]bool
}

// showTablesNames answers the table names the canonical SHOW TABLES
// names. It is empty until catalogForms has succeeded — which classify
// needs before it can answer kindShowTables at all.
func showTablesNames() map[string]bool {
	canonicalForms.mu.Lock()
	defer canonicalForms.mu.Unlock()
	return canonicalForms.showNames
}

// classify answers the statement's kind: a catalog statement only when it
// is STRUCTURALLY the canonical one (same parse, ignoring source
// positions and the case of the table name), else kindData.
func classify(ctx context.Context, q rowQuerier, statement any) (statementKind, error) {
	describe, show, err := catalogForms(ctx, q)
	if err != nil {
		return kindData, fmt.Errorf("parse: %w", err)
	}

	form, err := normalizedForm(statement)
	if err != nil {
		return kindData, err
	}

	switch form {
	case describe:
		return kindDescribeRows, nil
	case show:
		return kindShowTables, nil
	default:
		return kindData, nil
	}
}

// catalogForms answers the canonical DESCRIBE rows and SHOW TABLES forms.
func catalogForms(ctx context.Context, q rowQuerier) (string, string, error) {
	canonicalForms.mu.Lock()
	defer canonicalForms.mu.Unlock()
	if canonicalForms.ready {
		return canonicalForms.describe, canonicalForms.show, nil
	}

	describe, err := canonicalForm(ctx, q, "DESCRIBE rows")
	if err != nil {
		return "", "", err
	}

	showStatement, err := serializedStatement(ctx, q, "SHOW TABLES")
	if err != nil {
		return "", "", err
	}

	show, err := normalizedForm(showStatement)
	if err != nil {
		return "", "", err
	}

	scan := newASTScan()
	scan.walk(showStatement, nil)
	canonicalForms.showNames = scan.tables
	canonicalForms.describe, canonicalForms.show, canonicalForms.ready = describe, show, true
	return describe, show, nil
}

// canonicalForm parses text and answers its normalized form.
func canonicalForm(ctx context.Context, q rowQuerier, text string) (string, error) {
	statement, err := serializedStatement(ctx, q, text)
	if err != nil {
		return "", err
	}

	return normalizedForm(statement)
}

// normalizedForm renders a parsed statement for comparison: without its
// source positions (query_location), with every table_name lower-cased
// (DuckDB resolves identifiers without regard to case, and the
// single-namespace rule compares `rows` the same way). encoding/json
// sorts map keys, so equal trees render equal.
func normalizedForm(statement any) (string, error) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(normalize(statement)); err != nil {
		return "", fmt.Errorf("parse: %w", err)
	}

	return buf.String(), nil
}

func normalize(node any) any {
	switch n := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(n))
		for key, value := range n {
			switch key {
			case "query_location":
				continue
			case "table_name":
				if name, ok := value.(string); ok {
					out[key] = strings.ToLower(name)
					continue
				}
			}

			out[key] = normalize(value)
		}

		return out
	case []any:
		out := make([]any, len(n))
		for i, child := range n {
			out[i] = normalize(child)
		}

		return out
	default:
		return n
	}
}

// ─── row cap ────────────────────────────────────────────────────────────

// isShowStatement reports whether the outermost node reads FROM a SHOW_REF
// directly — DESCRIBE, SHOW and SUMMARIZE, which answer one row per
// column of what they describe, and which DuckDB will not take a LIMIT
// appended to.
func isShowStatement(statement any) bool {
	node := outermostNode(statement)
	from, _ := node["from_table"].(map[string]any)
	kind, _ := from["type"].(string)
	return kind == "SHOW_REF"
}

// outermostNode answers the statement's top query node (a SELECT_NODE, a
// SET_OPERATION_NODE for UNION/EXCEPT/INTERSECT, ...). Its modifiers are
// the outermost ORDER BY / LIMIT / OFFSET; a LIMIT inside a subquery or a
// CTE sits on a different node and does not bound the result.
//
// A MATERIALIZED CTE serializes differently: the outermost node is a
// CTE_NODE whose own modifiers are always empty, and the main query —
// with the real LIMIT — is its "child". The walk follows child through
// any number of them.
func outermostNode(statement any) map[string]any {
	root, _ := statement.(map[string]any)
	node, _ := root["node"].(map[string]any)
	for node != nil && node["type"] == "CTE_NODE" {
		node, _ = node["child"].(map[string]any)
	}

	return node
}

// checkRowLimit applies the row-cap rule to the outermost LIMIT:
//   - none (or an OFFSET alone): the service appends LIMIT maxRows (true);
//   - a constant integer from 0 to maxRows: the statement runs as written;
//   - anything else (over the cap, LIMIT ALL, a percentage, an
//     expression, a parameter): refused, naming the cap.
func checkRowLimit(statement any, maxRows int) (bool, error) {
	node := outermostNode(statement)
	if node == nil {
		return false, fmt.Errorf("parse: the statement has no query node")
	}

	modifiers, _ := node["modifiers"].([]any)
	appendCap := true
	for _, m := range modifiers {
		modifier, _ := m.(map[string]any)
		switch modifier["type"] {
		case "LIMIT_PERCENT_MODIFIER":
			return false, rowCapRefusal(maxRows, "a LIMIT given as a percentage")
		case "LIMIT_MODIFIER":
			if modifier["limit"] == nil {
				continue // OFFSET without LIMIT
			}

			n, ok := constantInteger(modifier["limit"])
			if !ok {
				return false, rowCapRefusal(maxRows, "a LIMIT that is not a whole number written out")
			}

			if n < 0 || n > int64(maxRows) {
				return false, rowCapRefusal(maxRows, fmt.Sprintf("LIMIT %d", n))
			}

			appendCap = false
		}
	}

	return appendCap, nil
}

// outermostLimit answers the constant LIMIT on the outermost node, if it
// carries exactly one.
func outermostLimit(statement any) (int64, bool) {
	node := outermostNode(statement)
	modifiers, _ := node["modifiers"].([]any)
	found, limit := 0, int64(0)
	for _, m := range modifiers {
		modifier, _ := m.(map[string]any)
		if modifier["type"] != "LIMIT_MODIFIER" || modifier["limit"] == nil {
			continue
		}

		n, ok := constantInteger(modifier["limit"])
		if !ok {
			return 0, false
		}

		found, limit = found+1, n
	}

	return limit, found == 1
}

// integerTypes are the DuckDB type ids a LIMIT constant may carry.
var integerTypes = map[string]bool{
	"TINYINT": true, "SMALLINT": true, "INTEGER": true, "BIGINT": true,
	"UTINYINT": true, "USMALLINT": true, "UINTEGER": true, "UBIGINT": true,
}

// constantInteger answers a VALUE_CONSTANT expression's integer, and false
// for anything else: NULL (LIMIT ALL), a string, a cast, an expression, a
// parameter.
func constantInteger(expr any) (int64, bool) {
	e, _ := expr.(map[string]any)
	if e["type"] != "VALUE_CONSTANT" {
		return 0, false
	}

	value, _ := e["value"].(map[string]any)
	if isNull, _ := value["is_null"].(bool); isNull {
		return 0, false
	}

	typ, _ := value["type"].(map[string]any)
	if id, _ := typ["id"].(string); !integerTypes[id] {
		return 0, false
	}

	n, ok := value["value"].(json.Number)
	if !ok {
		return 0, false
	}

	i, err := n.Int64()
	if err != nil {
		return 0, false
	}

	return i, true
}

// errRowCap marks a refusal of the outermost LIMIT.
var errRowCap = errors.New("row cap")

func rowCapRefusal(maxRows int, what string) error {
	return fmt.Errorf("%w: a query answers at most %d rows, and %s is not accepted: use LIMIT n with n from 0 to %d, or no LIMIT (the service then applies LIMIT %d)", errRowCap, maxRows, what, maxRows, maxRows)
}

// ─── preflight parser ───────────────────────────────────────────────────

// parser is the shared parse-only DuckDB the preflight gate uses. It never
// executes caller text: the statement reaches it only as the bound
// argument of json_serialize_sql. It is locked anyway (no external
// access, configuration locked), and one connection serves every parse.
var parser struct {
	once sync.Once
	db   *sql.DB
	err  error
}

func parserDB() (*sql.DB, error) {
	parser.once.Do(func() {
		db, err := sql.Open("duckdb", "")
		if err != nil {
			parser.err = err
			return
		}

		db.SetMaxOpenConns(1)
		for _, stmt := range []string{"SET enable_external_access=false", "SET lock_configuration=true"} {
			if _, err := db.Exec(stmt); err != nil {
				db.Close()
				parser.err = err
				return
			}
		}

		parser.db = db
	})

	return parser.db, parser.err
}

// preflight runs the statement gate before any block is fetched: a
// refused statement costs nothing, and the kind picks the view. The
// executing connection runs the same gate again (executeLocked), with the
// same row cap: s.maxRows() for a query, uncapped for an export.
func (s *Service) preflight(ctx context.Context, userSQL string, rowCap int) (checkedStatement, error) {
	db, err := parserDB()
	if err != nil {
		return checkedStatement{}, &callerError{public: "the query could not be checked", cause: fmt.Errorf("parser: %w", err)}
	}

	return checkStatement(ctx, db, userSQL, rowCap)
}
