package query

// jsontypes.go: the WAL tail and the legacy snapshot reach DuckDB as JSON
// lines, and read_json_auto guesses each column's type from the values.
// For a JSON string it may guess UUID, DATE, TIME, TIMESTAMP or INTERVAL.
// The engine never stores those types: a string is a string (a Parquet
// block's column is VARCHAR). A guessed type then breaks the union with the
// blocks: a block with "everyone" in `to` and a tail whose only `to` is a
// session UUID bind `to` as UUID, and the query fails with "Could not
// convert string 'everyone' to INT128" (UUID is stored as INT128). It also
// changes a value's text (an upper-case UUID comes back lower-case).
//
// pinJSONStrings re-reads such a file with explicit columns: each
// string-born type is read as VARCHAR, so the text stays as it was
// written; every other column keeps the type DuckDB detected, so a query
// over data with no such column binds exactly as before.

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/quantumwake/statefs/pkg/parquet"
)

// readJSONAuto matches the read_json_auto('<path>') calls this service
// builds itself (bindViewSQL, tailSourceSQL, the legacy snapshot), with
// the path escaped by escapeLit. It is applied only to that SQL, never to
// the caller's.
var readJSONAuto = regexp.MustCompile(`read_json_auto\('((?:[^']|'')*)'\)`)

// maxTypedJSONColumns is how many tail columns, or how many keys inside one
// nested value, the type pass will list. Past this, listing each one holds
// the only query slot, so the read stays the sampled one and a log line says so.
const maxTypedJSONColumns = 10000

// stringBorn are the type names read_json_auto can only have guessed from
// a JSON string, longest first, so TIMESTAMP WITH TIME ZONE is matched
// before TIMESTAMP.
var stringBorn = []string{
	"TIMESTAMP WITH TIME ZONE",
	"TIME WITH TIME ZONE",
	"TIMESTAMP_NS",
	"TIMESTAMP_MS",
	"TIMESTAMP_S",
	"TIMESTAMP",
	"INTERVAL",
	"DATE",
	"TIME",
	"UUID",
}

// renamedDuplicate: read_json_auto's name for a second key that differs
// from an earlier one only by case ("A" and "a" become A and a_1).
var renamedDuplicate = regexp.MustCompile(`^(.+)_[0-9]+$`)

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

// stringTyped answers a DESCRIBE type with each string-born type name read
// as VARCHAR, at any depth (STRUCT("to" UUID), UUID[], STRUCT(…)[]), and
// whether any was. Double-quoted field names ("" escapes a quote) are
// copied as they are; a type name counts only as a whole word.
func stringTyped(typ string) (string, bool) {
	var b strings.Builder
	changed := false
	for i := 0; i < len(typ); {
		if typ[i] == '"' {
			j := i + 1
			for j < len(typ) {
				if typ[j] == '"' {
					if j+1 < len(typ) && typ[j+1] == '"' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			end := min(j+1, len(typ))
			b.WriteString(typ[i:end])
			i = end
			continue
		}
		if i == 0 || !isWordByte(typ[i-1]) {
			matched := ""
			for _, name := range stringBorn {
				if strings.HasPrefix(typ[i:], name) && (i+len(name) == len(typ) || !isWordByte(typ[i+len(name)])) {
					matched = name
					break
				}
			}
			if matched != "" {
				b.WriteString("VARCHAR")
				i += len(matched)
				changed = true
				continue
			}
		}
		b.WriteByte(typ[i])
		i++
	}
	return b.String(), changed
}

type describer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// pinJSONStrings answers stmt with every read_json_auto('<path>') read
// from the whole file. A sample of the first rows drops a later field, a
// later fraction inside an object or a list, and a column that starts
// after the sample. sample_size=-1 types every row.
//
// A string-born type is then read as VARCHAR. A tail type that the file's
// own type did not choose replaces that type. A tail column the file did
// not return is added under the spelling first written in the tail
// (tailNames). Two keys that differ only by case keep the auto read, still
// over the whole file: an explicit column list would null one of them.
//
// tailTypes names (folded as DuckDB folds, parquet.FoldName) the tail
// columns to read as a given type whatever DuckDB detects (numeric.go): a
// mixed column read as JSON or VARCHAR, a number whose blocks have another
// type, or an all-null tail column read as its blocks' type. A tail of
// whole numbers is not named here. The read samples every row, so a
// fraction is DOUBLE and whole numbers stay BIGINT.
//
// tailColumns names a type for each tail column that holds a value. A
// column the file did not return is appended. A column the file did return
// keeps the file's type, unless tailTypes names it.
func pinJSONStrings(ctx context.Context, conn describer, stmt string, tailTypes, tailColumns, tailNames map[string]string, nestedKeys int) (string, bool, error) {
	var firstErr error
	sampled := false
	out := readJSONAuto.ReplaceAllStringFunc(stmt, func(call string) string {
		if firstErr != nil {
			return call
		}
		lit := readJSONAuto.FindStringSubmatch(call)[1]
		if len(tailColumns) > maxTypedJSONColumns || nestedKeys > maxTypedJSONColumns {
			sampled = true
			queryLogger(ctx).Warn("query: the tail has more keys than the type pass allows, so its types come from a sample",
				"columns", len(tailColumns), "nested_keys", nestedKeys, "limit", maxTypedJSONColumns)
			return call
		}
		columns, changed, err := jsonColumns(ctx, conn, lit, tailTypes, tailColumns, tailNames)
		if err != nil {
			firstErr = err
			return call
		}
		if !changed {
			return fmt.Sprintf("read_json_auto('%s', sample_size=-1)", lit)
		}
		return fmt.Sprintf("read_json('%s', sample_size=-1, columns=%s)", lit, columns)
	})
	if firstErr != nil {
		return "", false, firstErr
	}
	return out, sampled, nil
}

// jsonColumns DESCRIBEs one file from every row, and answers the columns
// struct literal with each string-born type read as VARCHAR, and whether
// the read must name its columns.
func jsonColumns(ctx context.Context, conn describer, lit string, tailTypes, tailColumns, tailNames map[string]string) (string, bool, error) {
	rows, err := conn.QueryContext(ctx, "DESCRIBE SELECT * FROM read_json_auto('"+lit+"', sample_size=-1)")
	if err != nil {
		return "", false, fmt.Errorf("describe json: %w", err)
	}
	defer rows.Close()

	names, err := rows.Columns()
	if err != nil {
		return "", false, err
	}

	var parts []string
	var seen []string
	seenFold := map[string]bool{}
	changed, renamed := false, false
	for rows.Next() {
		vals := make([]sql.NullString, len(names))
		ptrs := make([]any, len(names))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return "", false, err
		}
		name, typ := vals[0].String, vals[1].String
		if m := renamedDuplicate.FindStringSubmatch(name); m != nil {
			for _, s := range seen {
				if strings.EqualFold(s, m[1]) {
					renamed = true
				}
			}
		}
		seen = append(seen, name)
		seenFold[parquet.FoldName(name)] = true
		typ, pinned := stringTyped(typ)
		// A pin that names the type the sample already chose does not by
		// itself rewrite the read. A rewrite lists every column, and a
		// column the sample typed as a struct must keep that read.
		if pin, ok := tailTypes[parquet.FoldName(name)]; ok && pin != typ {
			typ, pinned = pin, true
		}
		changed = changed || pinned
		parts = append(parts, fmt.Sprintf("'%s': '%s'", escapeLit(name), escapeLit(typ)))
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}

	// Two keys that differ only by case: the reader renamed the second
	// (a_1), and no key of that name exists, so explicit columns would read
	// it as NULL. Keep the auto read. The caller still samples every row.
	if renamed {
		return "", false, nil
	}

	// A column the file did not return. Append it under the spelling first
	// written in the tail. The folded name is not a JSON key: NewText would
	// be read as NULL.
	extra := make([]string, 0, len(tailColumns))
	for folded, typ := range tailColumns {
		if typ == "" || seenFold[folded] {
			continue
		}
		extra = append(extra, folded)
	}
	sort.Strings(extra)
	for _, folded := range extra {
		name := folded
		if written := tailNames[folded]; written != "" {
			name = written
		}
		// DuckDB names an empty key C0. Adding '' is not a column, and the
		// read then fails to bind.
		if !castableName(name) {
			continue
		}
		parts = append(parts, fmt.Sprintf("'%s': '%s'", escapeLit(name), escapeLit(tailColumns[folded])))
		changed = true
	}

	return "{" + strings.Join(parts, ", ") + "}", changed, nil
}
