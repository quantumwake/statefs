package query

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The answer to POST /api/v1/query, in the format the caller asked for.
//
// JSON (the default) is the shape callers have always read:
//
//	{"columns":[…],"rows":[[…],…],"scanned":…,"elapsed":"…",…}
//
// It is now written one row at a time, from memory or from the result
// file, and the bytes are the bytes json.Encoder wrote for the whole
// QueryResult before (answer_test.go holds the two side by side).
//
// NDJSON (opt in: "format":"ndjson" in the body, or Accept:
// application/x-ndjson) is one JSON object per row, keys in column order,
// so a client can handle each row as it arrives. The facts the JSON shape
// carries beside the rows travel in Statefs-* response headers.
//
// A refusal found before the first byte is sent (the size cap, a DuckDB
// error) is an ordinary error status. Nothing is sent until 64 KiB of the
// answer is ready or the answer is complete; a failure after that point
// cannot change the status, so the connection is cut instead (the client
// sees a broken response, never a short one that looks whole).

// answerFormat is the format of a query's answer.
type answerFormat int

const (
	formatJSON answerFormat = iota
	formatNDJSON
)

// ndjsonType is the media type of the NDJSON answer.
const ndjsonType = "application/x-ndjson"

// answerFlushBytes is how much of an answer is held before the status is
// sent and the bytes start to flow.
const answerFlushBytes = 64 << 10

// errAnswerCut marks a failure after the answer's first byte was sent.
var errAnswerCut = errors.New("the answer failed after it started")

// answerFormatOf answers the format a request asks for: the body's
// "format" field when set, else the Accept header, else JSON.
func answerFormatOf(field, accept string) (answerFormat, error) {
	switch strings.ToLower(field) {
	case "json":
		return formatJSON, nil
	case "ndjson":
		return formatNDJSON, nil
	case "":
	default:
		return formatJSON, fmt.Errorf("format must be json or ndjson (got %q)", field)
	}

	for _, part := range strings.Split(accept, ",") {
		media, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(media), ndjsonType) {
			return formatNDJSON, nil
		}
	}

	return formatJSON, nil
}

// lazyAnswer holds the answer's first bytes so a failure before
// answerFlushBytes can still be answered with an error status. It sends
// the status (200) and its headers on the first flush.
type lazyAnswer struct {
	w           http.ResponseWriter
	contentType string
	headers     func(http.Header)
	buf         bytes.Buffer
	committed   bool

	// limit bounds the bytes written (0 = none): a backstop behind the
	// size measured before the answer started (checkAnswerSize), which
	// counts values as DuckDB writes them and can differ from Go's JSON.
	limit   int64
	written int64
}

func (a *lazyAnswer) Write(p []byte) (int, error) {
	a.written += int64(len(p))
	if a.limit > 0 && a.written > a.limit {
		return 0, fmt.Errorf("%w: the answer passed %d bytes as it was written", errOverLimit, a.limit)
	}

	a.buf.Write(p)
	if a.buf.Len() < answerFlushBytes {
		return len(p), nil
	}

	return len(p), a.flush()
}

// flush sends the status on first use, then what is held.
func (a *lazyAnswer) flush() error {
	if !a.committed {
		h := a.w.Header()
		h.Set("Content-Type", a.contentType)
		if a.headers != nil {
			a.headers(h)
		}

		a.w.WriteHeader(http.StatusOK)
		a.committed = true
	}

	_, err := a.w.Write(a.buf.Bytes())
	a.buf.Reset()
	return err
}

// writeAnswer writes result in format, under budget (the answer's byte
// limit). Its error is errAnswerCut (wrapped) when the status had already
// been sent: the caller then cuts the connection instead of answering an
// error.
func writeAnswer(ctx context.Context, w http.ResponseWriter, format answerFormat, result *QueryResult, budget int64) error {
	out := &lazyAnswer{w: w, contentType: "application/json", limit: 2*budget + answerFlushBytes}
	var err error
	switch format {
	case formatNDJSON:
		out.contentType = ndjsonType
		out.headers = func(h http.Header) { answerHeaders(h, result) }
		err = writeNDJSON(ctx, out, result, budget)
	default:
		err = writeJSONAnswer(ctx, out, result)
	}

	if errors.Is(err, errOverLimit) {
		err = resultRefusal(err, budget)
	}

	if err == nil {
		err = out.flush()
	}

	if err != nil && out.committed {
		return fmt.Errorf("%w: %w", errAnswerCut, err)
	}

	return err
}

// answerTail is the part of QueryResult that follows its rows, in the same
// field order and with the same tags. writeJSONAnswer encodes it after the
// last row; TestJSONAnswer_SameBytesAsEncoder keeps it in step.
type answerTail struct {
	Scanned         int64        `json:"scanned"`
	ViewRows        *int64       `json:"view_rows,omitempty"`
	Elapsed         string       `json:"elapsed"`
	AsOf            *AsOf        `json:"as_of,omitempty"`
	FilteredBy      *FilteredBy  `json:"filtered_by,omitempty"`
	Truncated       bool         `json:"truncated,omitempty"`
	ColumnsFrom     *ColumnsFrom `json:"columns_from,omitempty"`
	TypesFromSample bool         `json:"types_from_sample,omitempty"`
}

// writeJSONAnswer writes the JSON shape one row at a time: the bytes
// json.NewEncoder(w).Encode(result) wrote when the rows were all in memory.
func writeJSONAnswer(ctx context.Context, out *lazyAnswer, result *QueryResult) error {
	columns, err := json.Marshal(result.Columns)
	if err != nil {
		return err
	}

	out.WriteString(`{"columns":`)
	out.Write(columns)
	out.WriteString(`,"rows":[`)
	first := true
	err = result.eachRow(ctx, func(row []any) error {
		cells, err := json.Marshal(row)
		if err != nil {
			return err
		}

		if !first {
			out.WriteString(",")
		}

		first = false
		_, err = out.Write(cells)
		return err
	})
	if err != nil {
		return err
	}

	tail, err := json.Marshal(answerTail{
		Scanned: result.Scanned, ViewRows: result.ViewRows, Elapsed: result.elapsedNow(), AsOf: result.AsOf,
		FilteredBy: result.FilteredBy, Truncated: result.Truncated, ColumnsFrom: result.ColumnsFrom,
		TypesFromSample: result.TypesFromSample,
	})
	if err != nil {
		return err
	}

	// tail is {"scanned":…}: its fields continue the object after "rows".
	out.WriteString("],")
	out.Write(tail[1:])
	out.WriteString("\n")
	return nil
}

// WriteString lets lazyAnswer take string pieces.
func (a *lazyAnswer) WriteString(s string) {
	_, _ = a.Write([]byte(s))
}

// writeNDJSON writes one object per row, keys in column order. A column
// name the result repeats appears twice in each object. Each line repeats
// the names, which the measured size did not count: they are counted
// here, before the first byte.
func writeNDJSON(ctx context.Context, out *lazyAnswer, result *QueryResult, budget int64) error {
	keys := make([][]byte, len(result.Columns))
	perRow := int64(3)
	for i, name := range result.Columns {
		key, err := json.Marshal(name)
		if err != nil {
			return err
		}

		keys[i] = key
		perRow += int64(len(key)) + 2
	}

	if names := perRow * result.rowsAnswered(); names > budget {
		return fmt.Errorf("%w: the NDJSON column names alone are %d bytes", errOverLimit, names)
	}

	return result.eachRow(ctx, func(row []any) error {
		out.WriteString("{")
		for i, cell := range row {
			value, err := json.Marshal(cell)
			if err != nil {
				return err
			}

			if i > 0 {
				out.WriteString(",")
			}

			if i < len(keys) {
				out.Write(keys[i])
			}

			out.WriteString(":")
			out.Write(value)
		}

		_, err := out.Write([]byte("}\n"))
		return err
	})
}

// answerHeaders carries the facts beside the rows on an NDJSON answer.
func answerHeaders(h http.Header, result *QueryResult) {
	h.Set("Statefs-Rows", strconv.FormatInt(result.rowsAnswered(), 10))
	h.Set("Statefs-Scanned", strconv.FormatInt(result.Scanned, 10))
	h.Set("Statefs-Elapsed", result.elapsedNow())
	viewRowsHeader(h, result.ViewRows)
	if result.Truncated {
		h.Set("Statefs-Truncated", "true")
	}

	if result.AsOf != nil {
		h.Set("Statefs-As-Of-Head", strconv.FormatInt(result.AsOf.Head, 10))
		h.Set("Statefs-As-Of-Term", strconv.FormatUint(result.AsOf.Term, 10))
	}

	if result.FilteredBy != nil {
		h.Set("Statefs-Filtered-By", result.FilteredBy.Index)
	}

	if result.TypesFromSample {
		h.Set("Statefs-Types-From-Sample", "true")
	}
}

// viewRowsHeader carries view_rows on an answer whose body has no room for
// it (NDJSON, an export). nil, on a query without positions, sets nothing.
func viewRowsHeader(h http.Header, viewRows *int64) {
	if viewRows == nil {
		return
	}

	h.Set("Statefs-View-Rows", strconv.FormatInt(*viewRows, 10))
}

// elapsedNow answers the time since the query started, as the answer
// reports it: measured when the answer's last fact is written.
func (r *QueryResult) elapsedNow() string {
	if r.started.IsZero() {
		return r.Elapsed
	}

	return time.Since(r.started).Round(time.Millisecond).String()
}
