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
	"strings"
)

// readJSONAuto matches the read_json_auto('<path>') calls this service
// builds itself (bindViewSQL, tailSourceSQL, the legacy snapshot), with
// the path escaped by escapeLit. It is applied only to that SQL, never to
// the caller's.
var readJSONAuto = regexp.MustCompile(`read_json_auto\('((?:[^']|'')*)'\)`)

// stringBorn are the column types read_json_auto can only have guessed
// from a JSON string.
var stringBorn = map[string]bool{
	"UUID":                     true,
	"DATE":                     true,
	"TIME":                     true,
	"TIME WITH TIME ZONE":      true,
	"TIMESTAMP":                true,
	"TIMESTAMP WITH TIME ZONE": true,
	"TIMESTAMP_S":              true,
	"TIMESTAMP_MS":             true,
	"TIMESTAMP_NS":             true,
	"INTERVAL":                 true,
}

type describer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// pinJSONStrings answers stmt with every read_json_auto('<path>') whose
// detected columns include a string-born type replaced by a read_json with
// explicit columns. A read with no such column is left as it is.
func pinJSONStrings(ctx context.Context, conn describer, stmt string) (string, error) {
	var firstErr error
	out := readJSONAuto.ReplaceAllStringFunc(stmt, func(call string) string {
		if firstErr != nil {
			return call
		}
		lit := readJSONAuto.FindStringSubmatch(call)[1]
		columns, changed, err := jsonColumns(ctx, conn, lit)
		if err != nil {
			firstErr = err
			return call
		}
		if !changed {
			return call
		}
		return fmt.Sprintf("read_json('%s', columns=%s)", lit, columns)
	})
	if firstErr != nil {
		return "", firstErr
	}
	return out, nil
}

// jsonColumns DESCRIBEs one file as read_json_auto reads it, and answers
// the columns struct literal with each string-born type read as VARCHAR,
// and whether any was.
func jsonColumns(ctx context.Context, conn describer, lit string) (string, bool, error) {
	rows, err := conn.QueryContext(ctx, "DESCRIBE SELECT * FROM read_json_auto('"+lit+"')")
	if err != nil {
		return "", false, fmt.Errorf("describe json: %w", err)
	}
	defer rows.Close()

	names, err := rows.Columns()
	if err != nil {
		return "", false, err
	}

	var parts []string
	changed := false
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
		if stringBorn[typ] {
			typ, changed = "VARCHAR", true
		}
		parts = append(parts, fmt.Sprintf("'%s': '%s'", escapeLit(name), escapeLit(typ)))
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}

	return "{" + strings.Join(parts, ", ") + "}", changed, nil
}
