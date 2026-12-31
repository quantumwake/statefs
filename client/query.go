package client

// The query service (RFC-0008): server-side, read-only SQL over one
// namespace, on the caller's tenant's query service. The directory
// resolves that service's URL (QueryEndpoint); the SQL goes to it
// directly, with the caller's acting token.
//
// Three calls, by result size:
//
//   - Query answers the JSON shape in one piece, at most the service's
//     result size (QUERY_MAX_RESULT_BYTES, 16 MiB by default).
//   - QueryRows asks for NDJSON and calls a function for each row as it
//     arrives, so the rows are never all in memory.
//   - Export writes the rows of the same SQL as one Parquet file, with no
//     row cap and a far larger size cap (QUERY_MAX_EXPORT_BYTES). The
//     service sends the file while it writes it.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// QueryRequest is one query: the namespace, the SQL over its `rows`, and
// optionally the index filter (RFC-0018 §4) and the query service's URL
// ("" = ask the directory, QueryEndpoint).
type QueryRequest struct {
	Namespace string
	SQL       string
	Filter    map[string]any
	QueryURL  string

	// Positions narrows `rows` to these ranges of positions, [from, to]
	// with both ends included: at most 1000, in any order; a row in two of
	// them counts once. nil reads every row. The service refuses an empty
	// list, a range that ends after the last row, and Positions together
	// with Filter. A service that does not know positions gives
	// ErrPositionsUnsupported.
	Positions [][2]int64
}

// QueryResult is the JSON answer of the query service.
type QueryResult struct {
	Columns   []string   `json:"columns"`
	Rows      [][]any    `json:"rows"`
	Scanned   int64      `json:"scanned"`
	Elapsed   string     `json:"elapsed"`
	AsOf      *QueryAsOf `json:"as_of,omitempty"`
	Truncated bool       `json:"truncated,omitempty"`

	// ViewRows is how many rows the SQL read from, on a query with
	// Positions; nil on every other query. It is below the size of the
	// ranges when the namespace has lost rows inside them.
	ViewRows *int64 `json:"view_rows,omitempty"`

	// TypesFromSample is true when the newest rows have so many columns
	// that the service typed them from a sample. A later column can then be
	// missing from the answer.
	TypesFromSample bool `json:"types_from_sample,omitempty"`
}

// QueryAsOf names the head and term a result was computed at.
type QueryAsOf struct {
	Head int64  `json:"head"`
	Term uint64 `json:"term"`
}

// ExportResult is what Export wrote.
type ExportResult struct {
	// Bytes is the size of the Parquet file written.
	Bytes int64

	// Rows is the row count the service reported, or -1 when the response
	// did not carry it (a proxy may drop the trailer that holds it).
	Rows int64

	// ViewRows and TypesFromSample are as in QueryResult.
	ViewRows        *int64
	TypesFromSample bool
}

// ErrPositionsUnsupported is the error of a query with Positions whose
// answer does not say how many rows its view had. An earlier service ignores
// the field and answers over EVERY row, with nothing else to show it, so the
// client gives this error and never those rows.
var ErrPositionsUnsupported = errors.New("the query service is too old for positions: its answer has no view_rows, so it can cover every row; upgrade the query service")

// viewRowsHeader carries view_rows on an answer without a JSON envelope.
const viewRowsHeader = "Statefs-View-Rows"

// ErrExportCut is the error of an export whose response ended before the
// file was complete. What was written is not a Parquet file.
var ErrExportCut = errors.New("the export ended before its file was complete")

// parquetMagic is the four bytes a Parquet file starts and ends with.
const parquetMagic = "PAR1"

// QueryEndpoint answers the URL of the caller's tenant's query service.
func (c *Client) QueryEndpoint(ctx context.Context) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if err := c.getJSON(ctx, c.Directory+"/api/v1/query/endpoint", &out); err != nil {
		return "", err
	}

	if out.URL == "" {
		return "", fmt.Errorf("the directory answered no query service URL")
	}

	return strings.TrimRight(out.URL, "/"), nil
}

// Query runs read-only SQL server-side and answers the JSON result.
func (c *Client) Query(ctx context.Context, req QueryRequest) (*QueryResult, error) {
	resp, err := c.postQuery(ctx, req, "/api/v1/query", "", "application/json")
	if err != nil {
		return nil, err
	}

	defer resp.Body.Close()
	var out QueryResult
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber() // exact int64s
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("decode the query answer: %w", err)
	}

	if req.Positions != nil && out.ViewRows == nil {
		return nil, ErrPositionsUnsupported
	}

	return &out, nil
}

// QueryRows runs read-only SQL server-side and calls each with every row,
// in order, as the NDJSON answer arrives. A row is a JSON object whose
// keys are the column names; numbers are json.Number. An error from each
// stops the read and is answered.
func (c *Client) QueryRows(ctx context.Context, req QueryRequest, each func(row map[string]any) error) error {
	resp, err := c.postQuery(ctx, req, "/api/v1/query", "ndjson", "application/x-ndjson")
	if err != nil {
		return err
	}

	defer resp.Body.Close()
	if _, err := viewRowsOf(req, resp); err != nil {
		return err
	}

	lines := bufio.NewReader(resp.Body)
	for {
		line, err := lines.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if decodeErr := decodeRow(line, each); decodeErr != nil {
				return decodeErr
			}
		}

		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("read the query answer: %w", err)
		}
	}
}

// viewRowsOf reads view_rows from the headers of a streamed answer: nil when
// the header is not there. For a query with Positions that is
// ErrPositionsUnsupported, found before the first row or byte is passed on.
func viewRowsOf(req QueryRequest, resp *http.Response) (*int64, error) {
	rows, err := strconv.ParseInt(resp.Header.Get(viewRowsHeader), 10, 64)
	if err == nil {
		return &rows, nil
	}

	if req.Positions != nil {
		return nil, ErrPositionsUnsupported
	}

	return nil, nil
}

// decodeRow decodes one NDJSON line and passes it to each.
func decodeRow(line []byte, each func(map[string]any) error) error {
	var row map[string]any
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	if err := dec.Decode(&row); err != nil {
		return fmt.Errorf("decode a row: %w", err)
	}

	return each(row)
}

// Export runs read-only SQL server-side and writes its rows to w as one
// Parquet file. progress, when set, is called with the bytes written so
// far. The call has no time limit of its own (the HTTP client's timeout
// does not apply); bound it with ctx. The service reads the rows with the
// sign-in token of the call, and nothing can renew that token during the
// export: call DropToken first when the export can be long. A response that ends early is
// ErrExportCut: w then holds a partial file, which the caller discards
// (statefs export writes to a temporary file and renames it).
func (c *Client) Export(ctx context.Context, req QueryRequest, w io.Writer, progress func(written int64)) (ExportResult, error) {
	resp, err := c.postQuery(ctx, req, "/api/v1/query/export", "", "application/vnd.apache.parquet")
	if err != nil {
		return ExportResult{}, err
	}

	defer resp.Body.Close()
	viewRows, err := viewRowsOf(req, resp)
	if err != nil {
		return ExportResult{}, err
	}

	out := &tailWriter{w: w, progress: progress}
	if _, err := io.Copy(out, resp.Body); err != nil {
		return ExportResult{Bytes: out.n}, fmt.Errorf("%w after %d bytes: %v", ErrExportCut, out.n, err)
	}

	result, err := exportOutcome(resp, out)
	result.ViewRows = viewRows
	result.TypesFromSample = resp.Header.Get("Statefs-Types-From-Sample") == "true"
	return result, err
}

// exportOutcome checks a fully read export: the trailer, when present,
// must say complete, and the file must end with the Parquet footer.
func exportOutcome(resp *http.Response, out *tailWriter) (ExportResult, error) {
	result := ExportResult{Bytes: out.n, Rows: -1}
	if status := resp.Trailer.Get("Statefs-Export-Status"); status != "" && status != "complete" {
		return result, fmt.Errorf("%w: the service reported %q", ErrExportCut, status)
	}

	if out.n < 2*int64(len(parquetMagic)) || string(out.tail) != parquetMagic {
		return result, fmt.Errorf("%w: %d bytes without the Parquet footer", ErrExportCut, out.n)
	}

	if rows, err := strconv.ParseInt(resp.Trailer.Get("Statefs-Export-Rows"), 10, 64); err == nil {
		result.Rows = rows
	}

	return result, nil
}

// tailWriter passes bytes to w, counts them, keeps the last four, and
// reports progress.
type tailWriter struct {
	w        io.Writer
	n        int64
	tail     []byte
	progress func(int64)
}

func (t *tailWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	t.n += int64(n)
	t.tail = append(t.tail, p[:n]...)
	if len(t.tail) > len(parquetMagic) {
		t.tail = t.tail[len(t.tail)-len(parquetMagic):]
	}

	if t.progress != nil {
		t.progress(t.n)
	}

	return n, err
}

// postQuery posts req to the query service at path and answers the 200
// response, or the service's refusal as an error. A body is built for
// each attempt (an acting token refreshed after a 401 resends it). The
// HTTP client's own timeout is not used: an export streams for longer.
func (c *Client) postQuery(ctx context.Context, req QueryRequest, path, format, accept string) (*http.Response, error) {
	base := req.QueryURL
	if base == "" {
		resolved, err := c.QueryEndpoint(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolve the query service: %w", err)
		}

		base = resolved
	}

	body := map[string]any{"namespace": req.Namespace, "sql": req.SQL}
	if req.Filter != nil {
		body["filter"] = req.Filter
	}

	if req.Positions != nil {
		body["positions"] = req.Positions
	}

	if format != "" {
		body["format"] = format
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	hc := *c.HTTP
	hc.Timeout = 0
	resp, err := c.sendAuthorizedWith(ctx, &hc, func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+path, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}

		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", accept)
		return r, nil
	})
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}

	defer resp.Body.Close()
	return nil, queryRefusal(resp)
}

// queryRefusal turns a non-200 answer into an error carrying the
// service's own reason.
func queryRefusal(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var body struct {
		Error string `json:"error"`
	}
	reason := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &body) == nil && body.Error != "" {
		reason = body.Error
	}

	return &QueryError{Status: resp.StatusCode, Reason: reason}
}

// QueryError is a refusal from the query service: its HTTP status and its
// reason. A 413 is a result over the size limit; a 503 is a busy service
// or a namespace still being cached (retry).
type QueryError struct {
	Status int
	Reason string
}

func (e *QueryError) Error() string {
	return fmt.Sprintf("query service answered HTTP %d: %s", e.Status, e.Reason)
}

// sendAuthorizedWith is sendAuthorized on a given transport: the acting
// token is stamped, and a 401 is retried once after a refresh when the
// credential can be exchanged again.
func (c *Client) sendAuthorizedWith(ctx context.Context, hc *http.Client, build func() (*http.Request, error)) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		req, err := build()
		if err != nil {
			return nil, err
		}

		if err := c.authorize(ctx, req); err != nil {
			return nil, err
		}

		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode != http.StatusUnauthorized || attempt > 0 || !c.canRefreshBearer() {
			return resp, nil
		}

		resp.Body.Close()
		c.dropBearer()
	}
}
