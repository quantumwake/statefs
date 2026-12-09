package query

import (
	"fmt"
	"regexp"
	"strings"
)

// allowedLeadingKeywords are the statement kinds the SQL endpoint accepts. The
// statement must begin with one of these — this is the primary read-only gate.
// DDL/DML (CREATE/INSERT/UPDATE/DELETE/DROP/ATTACH/COPY/INSTALL/LOAD/SET/…) is
// rejected because it cannot begin a valid query of these forms.
var allowedLeadingKeywords = map[string]struct{}{
	"SELECT":    {},
	"WITH":      {},
	"FROM":      {}, // DuckDB FROM-first shorthand
	"VALUES":    {},
	"TABLE":     {}, // TABLE name; (read-only display)
	"DESCRIBE":  {},
	"DESC":      {},
	"SHOW":      {},
	"EXPLAIN":   {},
	"SUMMARIZE": {},
	"PIVOT":     {},
	"UNPIVOT":   {},
}

var (
	lineComment  = regexp.MustCompile(`--[^\n]*`)
	blockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	firstWordRe  = regexp.MustCompile(`^[(\s]*([a-zA-Z]+)`)
)

// ValidateReadOnly rejects anything that is not a single read-only statement.
// It is intentionally conservative: a single statement that begins with an
// allowed query keyword. Combined with the DuckDB sandbox in Run (directory
// allowlist, disabled extension autoload, locked configuration), this prevents
// writes, multi-statement chaining, and filesystem/network access.
func ValidateReadOnly(sql string) error {
	stripped := blockComment.ReplaceAllString(sql, " ")
	stripped = lineComment.ReplaceAllString(stripped, " ")
	stripped = strings.TrimSpace(stripped)
	if stripped == "" {
		return fmt.Errorf("empty query")
	}

	// Single statement only: tolerate a single trailing ';', reject any other.
	trimmed := strings.TrimRight(stripped, "; \t\r\n")
	if strings.Contains(trimmed, ";") {
		return fmt.Errorf("only a single statement is allowed")
	}

	m := firstWordRe.FindStringSubmatch(trimmed)
	if m == nil {
		return fmt.Errorf("could not parse a leading SQL keyword")
	}
	keyword := strings.ToUpper(m[1])
	if _, ok := allowedLeadingKeywords[keyword]; !ok {
		return fmt.Errorf("only read-only queries are allowed (got %q)", keyword)
	}
	return nil
}
