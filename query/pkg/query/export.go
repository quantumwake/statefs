package query

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/quantumwake/statefs/pkg/diskcache"
)

// Export: POST /api/v1/query/export runs the same checked SQL as a query
// and answers its rows as one compressed Parquet file, for results too
// large for a query answer.
//
// It is the COPY of stream.go with three differences:
//
//   - no row cap: the bound is the file's size, MaxExportBytes (default
//     1 GiB) or the disk's headroom when that is smaller. An export starts
//     only when the cache's filesystem has exportMinHeadroom free above its
//     eviction watermark, and it is refused before any block is fetched
//     when it has not;
//   - Parquet with zstd compression, 2048-row groups;
//   - the file is sent WHILE COPY writes it. DuckDB's Parquet writer only
//     appends (header, row groups, footer; checked by reading a file as it
//     was written and comparing it with the finished one), so the bytes
//     read from the growing file are the file. Sending as it is written
//     keeps the connection busy during a long export, so a proxy's idle
//     timeout does not end it.
//
// The status is sent with the first row group. A failure before it is an
// ordinary error status. A failure after it (the size limit, a DuckDB
// error, the timeout) cuts the connection, and the file the client holds
// has no Parquet footer, so no reader accepts it. A complete export ends
// with the Statefs-Export-Status: complete trailer (where the path carries
// trailers) and always with the footer's "PAR1".
//
// An export takes one of the MaxConcurrent slots, as a query does: an
// export past them is refused at once (503), never queued.

// exportCopyOptions write the export: compressed, and in row groups small
// enough that COPY holds one in memory (see spillCopyOptions).
const exportCopyOptions = "FORMAT parquet, COMPRESSION zstd, ROW_GROUP_SIZE 2048"

// exportFileName is the file an export is COPYed to.
const exportFileName = "export.parquet"

// exportMinHeadroom is the free space above the cache's watermark an
// export needs before it starts.
const exportMinHeadroom = 256 << 20

// defaultMaxExportBytes and defaultExportTimeout are an export's limits
// when the deployment sets none.
const (
	defaultMaxExportBytes = 1 << 30
	defaultExportTimeout  = 10 * time.Minute
)

// parquetMagic is the four bytes a Parquet file starts and ends with.
const parquetMagic = "PAR1"

// exportChunk is how much of the growing file is read per send.
const exportChunk = 256 << 10

// errLowDisk is the sentinel under the refusal of an export that would
// not fit on the cache's disk.
var errLowDisk = errors.New("not enough disk headroom for an export")

// exportStream sends an export's file to its HTTP response.
type exportStream struct {
	w        http.ResponseWriter
	limit    int64
	filename string

	// diskBound is true when limit is the disk's headroom rather than
	// MaxExportBytes (the refusal then says so).
	diskBound bool

	asOf            *AsOf
	typesFromSample bool
	viewRows        *int64
	held            []byte
	sent            int64
	committed       bool
}

func (s *Service) handleExport(w http.ResponseWriter, r *http.Request) {
	claims := s.bearerClaims(r)
	if claims == nil {
		writeError(w, http.StatusUnauthorized, "valid bearer required")
		return
	}

	req, err := decodeQueryRequest(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.Format != "" && req.Format != "parquet" {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("an export is written as parquet (got format %q)", req.Format))
		return
	}

	if code, err := s.gate(r.Context(), claims, req.Namespace, req.SQL); err != nil {
		writeError(w, code, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.exportTimeout())
	defer cancel()
	checked, err := s.preflight(ctx, req.SQL, uncapped)
	if err != nil {
		writeError(w, http.StatusBadRequest, publicMessage(err))
		return
	}

	if checked.show {
		writeError(w, http.StatusBadRequest, errExportShow.Error())
		return
	}

	release, ok := s.acquire(ctx)
	if !ok {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "the query service is busy; retry shortly")
		return
	}

	defer release()
	stream, err := s.newExportStream(w, req.Namespace)
	if err != nil {
		slog.Error("export refused", "namespace", req.Namespace, "error", err)
		writeError(w, refusalStatus(err), publicMessage(err))
		return
	}

	logger := slog.With("query", newQueryID(), "namespace", req.Namespace)
	logger.Info("export start", append(statementAttrs(req.SQL, req.narrowing()), "limit_bytes", stream.limit)...)
	ctx = withDelivery(withLogger(ctx, logger), delivery{rowCap: uncapped, export: stream})
	result, err := s.run(ctx, req.Namespace, req.SQL, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), req.narrowing(), checked.kind)
	if err != nil {
		s.exportFailed(w, logger, stream, err)
		return
	}

	logger.Info("export answered", "rows", result.rowCount, "bytes", stream.sent, "elapsed", result.elapsedNow())
}

// exportFailed reports a failed export: an error status before the first
// byte, a cut connection after it.
func (s *Service) exportFailed(w http.ResponseWriter, logger *slog.Logger, stream *exportStream, err error) {
	logger.Error("export failed", "error", err, "bytes_sent", stream.sent)
	if stream.committed {
		panic(http.ErrAbortHandler)
	}

	code := refusalStatus(err)
	if code == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", warmingRetryAfter)
	}

	writeError(w, code, publicMessage(err))
}

// errExportShow refuses a DESCRIBE, SHOW or SUMMARIZE sent to export.
var errExportShow = errors.New("an export writes the rows a query reads; send DESCRIBE, SHOW and SUMMARIZE to /api/v1/query")

// exportTimeout answers the time one export may take.
func (s *Service) exportTimeout() time.Duration {
	if s.ExportTimeout > 0 {
		return s.ExportTimeout
	}

	return defaultExportTimeout
}

// newExportStream sizes an export against the disk: refused when the
// cache's filesystem has less than exportMinHeadroom above its watermark,
// else limited to MaxExportBytes or that headroom, whichever is smaller.
func (s *Service) newExportStream(w http.ResponseWriter, namespace string) (*exportStream, error) {
	headroom, err := s.exportHeadroom()
	if err != nil {
		return nil, &callerError{public: "the query service could not measure its free disk space", cause: fmt.Errorf("headroom: %w", err)}
	}

	if headroom < exportMinHeadroom {
		return nil, &callerError{
			public: "the query service does not have the free disk space an export needs; retry later",
			cause:  fmt.Errorf("%w: %d bytes free above the watermark, %d needed", errLowDisk, headroom, exportMinHeadroom),
		}
	}

	stream := &exportStream{w: w, limit: s.MaxExportBytes, filename: exportName(namespace)}
	if stream.limit <= 0 || headroom < stream.limit {
		stream.limit, stream.diskBound = headroom, true
	}

	return stream, nil
}

// exportHeadroom answers the bytes an export may write on the disk its
// file goes to: the block cache's free space above its watermark, or, on
// the legacy scan path, the temp directory's free space above 10%.
func (s *Service) exportHeadroom() (int64, error) {
	var headroom uint64
	var err error
	switch {
	case s.diskHeadroom != nil:
		headroom, err = s.diskHeadroom()
	case s.Access != nil:
		headroom, err = s.Access.Headroom()
	default:
		headroom, err = diskcache.New(diskcache.Config{Root: os.TempDir()}).Headroom()
	}

	if err != nil {
		return 0, err
	}

	if headroom > uint64(1<<62) {
		return 1 << 62, nil
	}

	return int64(headroom), nil
}

// exportName answers the download name of a namespace's export.
func exportName(namespace string) string {
	name := []rune(namespace)
	for i, r := range name {
		if r == '"' || r == '\\' || r == '/' || r < 0x20 || r > 0x7e {
			name[i] = '_'
		}
	}

	return string(name) + ".parquet"
}

// exportRows COPYs the checked statement to the export file in a result
// directory of its own and sends the file while it is written. The
// directory is removed however the export ends.
func (s *Service) exportRows(ctx context.Context, conn *sql.Conn, checked checkedStatement, plan execution, out *exportStream) (*QueryResult, error) {
	if checked.show {
		return nil, errExportShow
	}

	if err := checkEmbedding(ctx, conn, checked.sql); err != nil {
		return nil, err
	}

	// The export file was named before the lock (executeLocked), which
	// allows that exact path and removes its directory when the query
	// ends.
	out.asOf = plan.asOf
	file := plan.resultFile
	rows, err := out.copyAndSend(ctx, conn, copyStatement("\n"+checked.sql+"\n", file, exportCopyOptions), file)
	if err != nil {
		return nil, out.refusal(err)
	}

	return &QueryResult{Columns: []string{}, Rows: [][]any{}, rowCount: rows}, nil
}

// copyOutcome is how a COPY ended.
type copyOutcome struct {
	rows int64
	err  error
}

// copyAndSend runs the COPY on conn in the background and sends the file
// as it grows, until the COPY has ended and the file is drained. A failed
// send (the client went away) interrupts the COPY. It always waits for
// the COPY to end before it returns, so conn is idle when it does.
func (e *exportStream) copyAndSend(ctx context.Context, conn *sql.Conn, copySQL, file string) (int64, error) {
	copyCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan copyOutcome, 1)
	go func() {
		rows, err := copyBounded(copyCtx, conn, copySQL, file, e.limit)
		done <- copyOutcome{rows: rows, err: err}
	}()

	ended, err := e.follow(ctx, file, done)
	if err != nil {
		cancel()
		if ended == nil {
			<-done
		}

		return 0, err
	}

	if err := e.finish(ended.rows); err != nil {
		return 0, err
	}

	return ended.rows, nil
}

// follow sends file while it grows. It answers the COPY's outcome once
// the COPY has ended and every byte it wrote was sent, or the first error
// (with the outcome when the COPY had already ended).
func (e *exportStream) follow(ctx context.Context, file string, done <-chan copyOutcome) (*copyOutcome, error) {
	var f *os.File
	defer func() {
		if f != nil {
			f.Close()
		}
	}()

	buf := make([]byte, exportChunk)
	var ended *copyOutcome
	for {
		if f == nil {
			f, _ = os.Open(file) // the file appears when the COPY starts writing
		}

		if f != nil {
			n, err := f.Read(buf)
			if n > 0 {
				if err := e.send(buf[:n]); err != nil {
					return ended, err
				}

				continue
			}

			if err != nil && !errors.Is(err, io.EOF) {
				return ended, fmt.Errorf("read the export file: %w", err)
			}
		}

		if ended != nil {
			return ended, nil
		}

		select {
		case outcome := <-done:
			ended = &outcome
			if outcome.err != nil {
				return ended, outcome.err
			}
		case <-time.After(resultPoll):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// send passes p to the client. The status is held until the file holds
// more than its leading magic, so a COPY that fails at bind time is still
// answered with an error status.
func (e *exportStream) send(p []byte) error {
	if !e.committed {
		e.held = append(e.held, p...)
		if len(e.held) <= len(parquetMagic) {
			return nil
		}

		e.commit()
		p, e.held = e.held, nil
	}

	// The COPY's watcher stops the file at the limit; this is the same
	// limit, kept on what is sent, in case the COPY stops late.
	if e.limit > 0 && e.sent+int64(len(p)) > e.limit {
		return errOverLimit
	}

	if _, err := e.w.Write(p); err != nil {
		return fmt.Errorf("send the export: %w", err)
	}

	e.sent += int64(len(p))
	return http.NewResponseController(e.w).Flush()
}

// commit sends the status and the headers.
func (e *exportStream) commit() {
	h := e.w.Header()
	h.Set("Content-Type", "application/vnd.apache.parquet")
	h.Set("Content-Disposition", `attachment; filename="`+e.filename+`"`)
	h.Set("Trailer", "Statefs-Export-Status, Statefs-Export-Rows")
	if e.asOf != nil {
		h.Set("Statefs-As-Of-Head", strconv.FormatInt(e.asOf.Head, 10))
		h.Set("Statefs-As-Of-Term", strconv.FormatUint(e.asOf.Term, 10))
	}

	if e.typesFromSample {
		h.Set("Statefs-Types-From-Sample", "true")
	}

	viewRowsHeader(h, e.viewRows)
	e.w.WriteHeader(http.StatusOK)
	e.committed = true
}

// finish sends what is still held and the trailers of a complete export.
func (e *exportStream) finish(rows int64) error {
	if !e.committed {
		e.commit()
		held := e.held
		e.held = nil
		if _, err := e.w.Write(held); err != nil {
			return fmt.Errorf("send the export: %w", err)
		}

		e.sent += int64(len(held))
	}

	e.w.Header().Set("Statefs-Export-Status", "complete")
	e.w.Header().Set("Statefs-Export-Rows", strconv.FormatInt(rows, 10))
	return nil
}

// refusal turns a failed export into the caller's answer.
func (e *exportStream) refusal(err error) error {
	if !errors.Is(err, errOverLimit) {
		return fmt.Errorf("export: %w", err)
	}

	if e.diskBound {
		return &callerError{
			public: fmt.Sprintf("the export is larger than the %d bytes of disk the query service has free for it; narrow the query or select fewer columns", e.limit),
			cause:  fmt.Errorf("%w: %w", errLowDisk, err),
		}
	}

	return &callerError{
		public: fmt.Sprintf("the export is larger than %d bytes, the most an export writes; narrow the query or select fewer columns", e.limit),
		cause:  fmt.Errorf("%w: %w", errResultTooLarge, err),
	}
}
