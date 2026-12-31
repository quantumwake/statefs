package query

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"unicode/utf8"

	accesspkg "github.com/quantumwake/statefs/query/pkg/access"
)

// The query log: one line when a query starts, one when its view is open,
// and one when it ends. They share a query id. A process that is killed
// (an OOM kill logs nothing) leaves its last "query start" without an end,
// which names the query that was running.

// sqlHeadRunes is how much of the statement the start line quotes.
const sqlHeadRunes = 120

// loggerKey carries the query's logger through the context.
type loggerKey struct{}

func withLogger(ctx context.Context, logger *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerKey{}, logger)
}

// queryLogger answers the query's logger, or the default one.
func queryLogger(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok {
		return logger
	}

	return slog.Default()
}

// newQueryID answers a short random id that ties one query's lines.
func newQueryID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "unknown"
	}

	return hex.EncodeToString(b[:])
}

// statementAttrs answers the start line's attributes: the statement's
// length, a hash that identifies it across lines and retries, its first
// sqlHeadRunes characters, and how the request narrows the rows. ranges (the
// number of merged position ranges) is there only for a query with
// positions.
func statementAttrs(userSQL string, narrow narrowing) []any {
	sum := sha256.Sum256([]byte(userSQL))
	attrs := []any{
		"sql_len", len(userSQL),
		"sql_sha256", hex.EncodeToString(sum[:6]),
		"sql_head", sqlHead(userSQL),
		"filtered", narrow.filter != nil,
	}
	if narrow.ranges == nil {
		return attrs
	}

	return append(attrs, "ranges", len(narrow.ranges))
}

// sqlHead answers the first sqlHeadRunes characters of userSQL, cut on a
// character boundary.
func sqlHead(userSQL string) string {
	if utf8.RuneCountInString(userSQL) <= sqlHeadRunes {
		return userSQL
	}

	runes := []rune(userSQL)
	return string(runes[:sqlHeadRunes]) + "…"
}

// logView records what the query's view binds: the block count is the
// main input to how much memory a scan of it can need.
func logView(ctx context.Context, view *accesspkg.View) {
	queryLogger(ctx).Info("query view", "blocks", len(view.BlockFiles), "tail", view.TailFile != "", "head", view.AsOfHead)
}
