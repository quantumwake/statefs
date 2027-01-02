// Package query is the statefs-query service: server-side DuckDB over a
// namespace's rows, scope-gated by the caller's claims. It holds NO data
// of record — it pages rows from the owning group (via the client SDK's
// Scan), materializes them into an ephemeral DuckDB, and runs the
// caller's SQL against that snapshot.
//
// Isolation model (demo-honest, hardening noted):
//   - a caller may only query a namespace whose stored scope CONTAINS
//     the caller's claims (the same containment the directory's find
//     uses) — you cannot query outside your scope,
//   - the user SQL runs in a FRESH in-memory DuckDB holding only this
//     namespace's snapshot, with external access DISABLED after load, a
//     statement timeout, a byte cap on the result (the primary limit) and
//     a row cap behind it,
//   - a result is COPYed to a file and read back row by row (stream.go),
//     so memory does not grow with it; an export (export.go) sends that
//     file as Parquet,
//   - the snapshot is point-in-time (head at query start); the scale
//     path (parquet pushdown over the cold tier) is recorded, not built.
package query

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	_ "github.com/marcboeker/go-duckdb/v2"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/pkg/buildinfo"
	"github.com/quantumwake/statefs/pkg/types"
	accesspkg "github.com/quantumwake/statefs/query/pkg/access"
)

// callerError is an error whose full text must stay server-side (S2): a
// caller answer built from err.Error() alone can quote a cache path or a
// temp-file name, which is exactly the reconnaissance a table-function
// bypass like S1 would otherwise need. Wrap a path-bearing cause at the
// point it is created — Error() renders the full detail (for %w chains
// and server logs), and public is the ONLY text a caller may see.
type callerError struct {
	public string
	cause  error
}

func (e *callerError) Error() string { return fmt.Sprintf("%s: %s", e.public, e.cause) }
func (e *callerError) Unwrap() error { return e.cause }

// viewAssemblyRefusal is the public half of every failure to assemble the
// namespace's local file set. The causes below it (cache directory,
// fetched-block stat, reserved tail file) all quote absolute cache paths.
const viewAssemblyRefusal = "the namespace's data could not be assembled for this query"

// cacheRootPlaceholder stands in for the cache root wherever an error the
// caller must still be able to read (DuckDB's own bind/execute message)
// would otherwise quote it.
const cacheRootPlaceholder = "<cache>"

// redactDir answers err with every mention of dir removed from the text a
// CALLER sees, while the log keeps the original. It is the S2 answer for
// the one class of error whose detail the caller genuinely needs — DuckDB's
// message about the caller's own SQL, which quotes the absolute Parquet
// path of the view it was raised inside. An error that does not name dir
// is passed through untouched. With several dirs, the longest is replaced
// first, so a dir inside another is not left half-replaced.
func redactDir(err error, dirs ...string) error {
	sorted := append([]string(nil), dirs...)
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	public := err.Error()
	for _, dir := range sorted {
		if dir != "" {
			public = strings.ReplaceAll(public, dir, cacheRootPlaceholder)
		}
	}

	if public == err.Error() {
		return err
	}

	return &callerError{public: public, cause: err}
}

// publicMessage answers what an HTTP caller may see for err: a wrapped
// callerError's safe text, or err's own text when it carries none — every
// other error on this path (gate refusals, filter validation, the
// statement allowlist, DuckDB's own bind/parse errors) is caller-safe
// already and unchanged.
func publicMessage(err error) string {
	var ce *callerError
	if errors.As(err, &ce) {
		return ce.public
	}

	return err.Error()
}

// Service answers scope-gated SQL over namespaces.
type Service struct {
	// Directory client for routing + namespace-scope lookups.
	sdk *client.Client

	// Access, when set, serves queries through the P14 access layer
	// (cached Parquet blocks + WAL tail) instead of the per-query scan.
	Access *accesspkg.Layer

	// introspect validates a bearer by asking the directory (the service
	// itself holds NO auth secret — a breakout finds nothing to steal).
	introspect func(ctx context.Context, token string) (auth.Claims, bool)

	// MaxRows caps a query result's rows (default 1M; QUERY_MAX_ROWS). It
	// is a guard behind MaxResultBytes, which is the limit a wide result
	// meets first. RowScanCap caps how many rows the legacy scan
	// materializes into DuckDB (default 1M — the demo bound).
	MaxRows    int
	RowScanCap int64

	// Timeout bounds a single query (default 30s).
	Timeout time.Duration

	// MaxConcurrent bounds how many queries run at once (default 1). Each
	// query is a fresh DuckDB under its own memory_limit (lockDown), so
	// N of them together is N times that against one pod limit; the
	// semaphore is what makes the pod's limit mean something. A caller
	// past it is refused at once with 503, never queued (the rule from a
	// member OOM on 2026-09-18: overload is refused; RFC-0022 D-M8 is
	// the member's form of it), with a 50 ms tolerance for two queries
	// that merely touch.
	MaxConcurrent int

	// MaxResultBytes bounds the bytes a result may carry (default 16 MiB;
	// QUERY_MAX_RESULT_BYTES). It is the PRIMARY limit of a query answer:
	// a data statement's rows are COPYed to a file whose size is watched
	// while DuckDB writes it, and the COPY stops at this many bytes
	// (stream.go). DESCRIBE/SHOW/SUMMARIZE answers are counted while they
	// are read (collectRows). MaxRows caps rows, not bytes: one row of
	// repeat('x', 300000000) names no table and passes every gate (SR-42,
	// security review 2026-09-25).
	MaxResultBytes int64

	// MaxExportBytes bounds the Parquet file an export writes (default
	// 1 GiB; QUERY_MAX_EXPORT_BYTES, where 0 = only the disk's headroom).
	// The disk's headroom bounds it too: an export starts only with
	// exportMinHeadroom free above the cache's watermark, and stops at the
	// headroom it started with (export.go).
	MaxExportBytes int64

	// ExportTimeout bounds one export (default 10 minutes;
	// QUERY_EXPORT_TIMEOUT). Timeout bounds every other query.
	ExportTimeout time.Duration

	// DuckDBMemoryLimit is the memory_limit, in bytes, each query's DuckDB
	// runs under (default 512 MiB). DuckDB counts its buffers and the
	// materialized result against it and answers "Out of Memory Error"
	// when a query passes it. It does NOT count every allocation (a large
	// top-N sort of wide text was killed by the container with this limit
	// set, 2026-12-06 reproduction), so it must leave headroom under the
	// pod limit: statefs-query sets it as a fraction of the cgroup limit.
	DuckDBMemoryLimit int64

	slotsOnce sync.Once
	slots     chan struct{}

	// diskHeadroom, when set, replaces the export's measurement of free
	// disk (tests).
	diskHeadroom func() (uint64, error)

	// Tenant, when set, pins this service to ONE tenant: a bearer whose
	// tenant claim differs is refused before any data is touched
	// (deployment-level isolation — one query service per tenant, so a
	// breakout/runaway query cannot cross tenants). Empty = shared
	// multi-tenant (the per-namespace scope gate still applies).
	Tenant string

	// TenantClaim is the claim key identifying the tenant (default
	// "tenant"; a deployment may key off "firm", "org", etc.).
	TenantClaim string
}

// New builds the service.
//
//	sdk       directory client (routing + namespace meta).
//	validator the bearer→claims validator (shared auth chain).
func New(
	sdk *client.Client,
	// --
	introspect func(ctx context.Context, token string) (auth.Claims, bool)) *Service {
	return &Service{
		sdk: sdk, introspect: introspect,
		MaxRows: defaultMaxRows, RowScanCap: 1_000_000, Timeout: 30 * time.Second,
		MaxExportBytes: defaultMaxExportBytes, ExportTimeout: defaultExportTimeout,
	}
}

// Handler mounts the query API.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/v1/version", versionHandler)

	mux.HandleFunc("POST /api/v1/query", s.handleQuery)
	mux.HandleFunc("POST /api/v1/query/export", s.handleExport)
	return mux
}

// QueryResult is the wire shape: ordered columns + row arrays.
type QueryResult struct {
	Columns []string `json:"columns"`
	Rows    [][]any  `json:"rows"`
	Scanned int64    `json:"scanned"` // rows the view covers (access path: the as_of head)
	// ViewRows is how many rows `rows` held for a query with positions,
	// counted from the data. It is set on every such answer, 0 included: an
	// earlier service ignores the unknown request field and answers over all
	// rows, and a missing view_rows is how a client can tell. Every other
	// answer leaves it out.
	ViewRows *int64 `json:"view_rows,omitempty"`
	Elapsed  string `json:"elapsed"`
	// AsOf is the honesty contract (P14): the head/term this result
	// represents. Present only on the access-layer path.
	AsOf *AsOf `json:"as_of,omitempty"`
	// FilteredBy is set when the request carried a filter: which index it
	// resolved through, so a reader can compare its horizon to AsOf.Head.
	FilteredBy *FilteredBy `json:"filtered_by,omitempty"`
	// Truncated is true when the service's row cap (MaxRows, appended as
	// the statement's LIMIT because the caller gave none) stopped the
	// result: more rows may exist. A LIMIT the caller wrote is the
	// caller's own and never sets it.
	Truncated bool `json:"truncated,omitempty"`
	// ColumnsFrom is set on a DESCRIBE rows answer: how many of the
	// namespace's sealed blocks its column list was read from (their
	// Parquet footers, never their rows). Complete is false while the
	// namespace is not all cached; a column that only the unread blocks
	// carry is then missing from the list.
	ColumnsFrom *ColumnsFrom `json:"columns_from,omitempty"`
	// TypesFromSample is true when the tail has more columns than the type
	// pass allows. The reader then types the tail from a sample, and a
	// later column can be missing from the answer.
	TypesFromSample bool `json:"types_from_sample,omitempty"`

	// Not on the wire: a COPYed result's rows wait in spill (stream.go)
	// until the answer is written; rowCount is how many COPY wrote;
	// started dates the answer's elapsed.
	rowCount int64
	spill    *spillFile
	started  time.Time
}

// ColumnsFrom names the blocks a DESCRIBE rows column list was read from.
type ColumnsFrom struct {
	Blocks       int  `json:"blocks"`
	SealedBlocks int  `json:"sealed_blocks"`
	Complete     bool `json:"complete"`
}

// AsOf names the snapshot a result was computed at.
type AsOf struct {
	Head int64  `json:"head"`
	Term uint64 `json:"term"`
}

// FilteredBy names the index a query's filter resolved through, and the
// position it is built through when that state is available.
type FilteredBy struct {
	Index        string `json:"index"`
	BuiltThrough *int64 `json:"built_through,omitempty"`
}

// maxRequestBytes bounds the POST body — a query is a few lines of SQL
// plus, at most, a vector.
const maxRequestBytes = 1 << 20

// queryRequest is the POST body: the namespace to read, the SQL to run
// over it, the optional index filter (RFC-0018 §4) or position ranges
// (positions.go), and the optional answer format ("json", the default, or
// "ndjson"; answer.go).
type queryRequest struct {
	Namespace string  `json:"namespace"`
	SQL       string  `json:"sql"`
	Filter    *Filter `json:"filter,omitempty"`
	Format    string  `json:"format,omitempty"`

	// Positions is kept as it came, so that decodePositions can refuse what
	// encoding/json would quietly bend into a range. ranges is its answer.
	Positions json.RawMessage `json:"positions,omitempty"`
	ranges    accesspkg.Ranges
}

// narrowing answers how the request narrows `rows`.
func (r queryRequest) narrowing() narrowing {
	return narrowing{filter: r.Filter, ranges: r.ranges}
}

// decodeQueryRequest reads the body and settles the faults that are the
// REQUEST's own — a malformed body, filter or positions — before any member
// is called. Its error is always a 400 with a caller-safe reason.
func decodeQueryRequest(w http.ResponseWriter, r *http.Request) (queryRequest, error) {
	var req queryRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&req); err != nil || req.Namespace == "" || req.SQL == "" {
		return req, fmt.Errorf("body must be {namespace, sql, filter?, positions?, format?}")
	}

	ranges, err := decodePositions(req.Positions)
	if err != nil {
		return req, err
	}

	req.ranges = ranges
	if req.Filter == nil {
		return req, nil
	}

	if ranges != nil {
		return req, errors.New("name filter or positions, not both")
	}

	if err := req.Filter.validate(); err != nil {
		return req, err
	}

	return req, nil
}

func (s *Service) handleQuery(w http.ResponseWriter, r *http.Request) {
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

	format, err := answerFormatOf(req.Format, r.Header.Get("Accept"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if code, err := s.gate(r.Context(), claims, req.Namespace, req.SQL); err != nil {
		writeError(w, code, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.Timeout)
	defer cancel()

	// The statement gate runs BEFORE any block is fetched: a refused
	// statement costs nothing, and its kind picks the view.
	checked, err := s.preflight(ctx, req.SQL, s.maxRows())
	if err != nil {
		writeError(w, http.StatusBadRequest, publicMessage(err))
		return
	}

	release, ok := s.acquire(ctx)
	if !ok {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "the query service is busy; retry shortly")
		return
	}

	defer release()
	// The start is logged BEFORE any work, so a query that takes the
	// process down (an OOM kill logs nothing) is still on record: the last
	// "query start" with no "query answered" or "query failed" after it.
	logger := slog.With("query", newQueryID(), "namespace", req.Namespace)
	logger.Info("query start", statementAttrs(req.SQL, req.narrowing())...)
	result, err := s.run(withLogger(ctx, logger), req.Namespace, req.SQL, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), req.narrowing(), checked.kind)
	if err != nil {
		// The FULL error (which may name a cache path or temp file, S2) is
		// logged here and nowhere the caller can read it; the response
		// carries only the sanitized half.
		logger.Error("query failed", "error", err)
		code := refusalStatus(err)
		if code == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", warmingRetryAfter)
		}

		writeError(w, code, publicMessage(err))
		return
	}

	// The semaphore slot (release, deferred above) is held until the
	// answer is written: reading the result back is part of the query.
	defer result.release()
	if err := writeAnswer(ctx, w, format, result, s.resultBudget()); err != nil {
		s.answerFailed(w, logger, err)
		return
	}

	logger.Info("query answered", "rows", result.rowsAnswered(), "truncated", result.Truncated, "elapsed", result.elapsedNow())
}

// answerFailed reports a failure while the answer was being written: an
// error status when none was sent yet, else a cut connection (the status
// line already said 200, so only a broken response tells the truth).
func (s *Service) answerFailed(w http.ResponseWriter, logger *slog.Logger, err error) {
	logger.Error("query failed", "error", err)
	if errors.Is(err, errAnswerCut) {
		panic(http.ErrAbortHandler)
	}

	writeError(w, refusalStatus(err), publicMessage(err))
}

// refusalStatus answers the HTTP status a failed query carries.
func refusalStatus(err error) int {
	var warming *accesspkg.WarmingError
	switch {
	case errors.As(err, &warming):
		return http.StatusServiceUnavailable
	case errors.Is(err, accesspkg.ErrCacheTooSmall), errors.Is(err, errLowDisk):
		return http.StatusInsufficientStorage
	case errors.Is(err, errResultTooLarge), errors.Is(err, errQueryOutOfMemory):
		return http.StatusRequestEntityTooLarge
	default:
		return http.StatusBadRequest
	}
}

// gate is every wall standing between a well-formed request and the
// data, in refusal order: the tenant pin, the credential's read
// capability, the namespace scope, and the read-only statement
// allowlist. It answers the HTTP status a refusal carries plus its
// reason; a nil error (status 0) means the request may run.
func (s *Service) gate(ctx context.Context, claims auth.Claims, namespace, userSQL string) (int, error) {
	// Tenant pin: a single-tenant service serves only its tenant.
	if s.Tenant != "" && fmt.Sprint(claims[s.tenantClaim()]) != s.Tenant {
		return http.StatusForbidden, fmt.Errorf("this query service serves a different tenant")
	}

	// Capability gate (RFC-0011 v2): a credential narrowed below read
	// cannot query, whatever its seat allows.
	if id, ok := auth.IdentityFromClaims(claims); ok && id.Caps != nil && !id.Can(auth.CapRead) {
		return http.StatusForbidden, fmt.Errorf("this credential lacks the read capability")
	}

	// Scope gate: the namespace's stored scope must CONTAIN the caller's
	// claims (minus identity bookkeeping) — you can only query your own.
	if !s.permitted(ctx, namespace, claims) {
		return http.StatusForbidden, fmt.Errorf("namespace not in your scope")
	}

	// Statement allowlist — the PRIMARY read-only gate (baseline model).
	if err := ValidateReadOnly(userSQL); err != nil {
		return http.StatusBadRequest, err
	}

	return 0, nil
}

// bearerKey carries the caller's credential through the access layer to
// data-plane ports (the port signatures stay credential-free).
type bearerKey struct{}

// CallerBearer answers the bearer stamped on ctx ("" = none).
func CallerBearer(ctx context.Context) string {
	b, _ := ctx.Value(bearerKey{}).(string)
	return b
}

// sdkAs answers the SDK client acting as the caller: with a bearer, a
// per-query copy that fetches data-plane grant tickets on the caller's
// behalf; without one (open deployments), the shared client as before.
func (s *Service) sdkAs(bearer string) *client.Client {
	return SDKAs(s.sdk, bearer)
}

// SDKAs is the package-level half (shared with SDKTail).
func SDKAs(base *client.Client, bearer string) *client.Client {
	if bearer == "" {
		return base
	}

	return &client.Client{Directory: base.Directory, Token: base.Token, Bearer: bearer, HTTP: base.HTTP, InCluster: base.InCluster}
}

// permitted checks the namespace's scope ⊇ the caller's SCOPING claims
// (auth.ScopeOf: identity-backed bearers scope by their nested scope
// object — the tenant wall; legacy claims by every non-bookkeeping key).
func (s *Service) permitted(ctx context.Context, namespace string, claims auth.Claims) bool {
	meta, err := s.sdk.NamespaceMetaOf(ctx, namespace)
	if err != nil {
		return false
	}

	for k, v := range auth.ScopeOf(claims) {
		if fmt.Sprint(meta.Scope[k]) != fmt.Sprint(v) {
			return false
		}
	}

	return true
}

// run executes the caller's SQL: through the P14 access layer when
// configured, else the legacy per-query scan (deleted at P14 S6).
func (s *Service) run(ctx context.Context, namespace, userSQL, bearer string, narrow narrowing, kind statementKind) (*QueryResult, error) {
	started := time.Now()
	// The caller's bearer rides the context to whichever port ends up
	// touching a member's ticket-enforced HTTP API (today: SDKTail).
	ctx = context.WithValue(ctx, bearerKey{}, bearer)

	// SHOW TABLES reads no rows: it is answered over an empty `rows`, on
	// either path, and a filter or positions have nothing to narrow.
	if kind == kindShowTables {
		return s.runShowTables(ctx, userSQL, narrow, started)
	}

	if s.Access != nil {
		return s.runAccess(ctx, namespace, userSQL, narrow, kind, started)
	}

	// A filter positions rows by each block's RowStart (RFC-0018 §4) and
	// the legacy scan assembles no block manifest at all — so it is
	// refused with a reason rather than quietly dropped. Positions need the
	// same manifest.
	if narrow.filter != nil {
		return nil, fmt.Errorf("a filtered query needs the access layer, which this service does not run")
	}

	if narrow.ranges != nil {
		return nil, fmt.Errorf("a query with positions needs the access layer, which this service does not run")
	}

	return s.runLegacyScan(ctx, namespace, userSQL, bearer, kind, started)
}

// runLegacyScan is the pre-P14 path: page the whole namespace into a
// JSONL temp file and bind `rows` over it, then execute inside the same
// locked config. The file is removed however the query ends.
func (s *Service) runLegacyScan(ctx context.Context, namespace, userSQL, bearer string, kind statementKind, started time.Time) (*QueryResult, error) {
	target, err := s.sdk.Route(ctx, namespace)
	if err != nil {
		return nil, fmt.Errorf("route: %w", err)
	}

	// Members enforce data-plane tickets (RFC-0011): the legacy scan acts
	// AS THE CALLER — a per-query client with the caller's bearer fetches
	// its grant tickets, so this service holds no data authority of its
	// own. The P14 access path rides the gRPC feed instead.
	sdk := s.sdkAs(bearer)

	// Page rows to a JSONL file — DuckDB infers the schema (incl. nested).
	// The file sits in a directory of this query's own, so the directory
	// the locked DuckDB works in holds no other query's snapshot.
	dir, err := os.MkdirTemp("", "statefs-query-*")
	if err != nil {
		return nil, &callerError{public: "could not prepare the query snapshot", cause: fmt.Errorf("snapshot directory: %w", err)}
	}

	defer os.RemoveAll(dir)
	snapshot, err := os.CreateTemp(dir, "snapshot-*.jsonl")
	if err != nil {
		return nil, &callerError{public: "could not prepare the query snapshot", cause: fmt.Errorf("snapshot file: %w", err)}
	}

	scanned, err := s.scanToJSONL(ctx, sdk, snapshot, target.InClusterReadURL(), namespace)
	if err != nil {
		_ = snapshot.Close()
		return nil, err
	}

	// Checked, not deferred: a close error says the file DuckDB is about
	// to read is short, which would answer a silently truncated result.
	// The path stays server-side (S2) — a caller learns only that its
	// snapshot could not be finished.
	if err := snapshot.Close(); err != nil {
		return nil, &callerError{public: "could not finalize the query snapshot", cause: fmt.Errorf("close snapshot %s: %w", snapshot.Name(), err)}
	}

	viewSQL, readable := emptyViewSQL, []string(nil)
	casts := castPlan{}
	if scanned > 0 {
		viewSQL = fmt.Sprintf("CREATE VIEW rows AS SELECT * FROM read_json_auto('%s')", escapeLit(snapshot.Name()))
		readable = []string{snapshot.Name()}
		// The snapshot is one JSON file. planCasts reads the kinds
		// scanToJSONL recorded and pins each column, the same way a tail is
		// pinned. A sample of the first rows cannot round a later fraction
		// or drop a later column.
		casts = viewCastPlan(ctx, &accesspkg.View{TailFile: snapshot.Name()})
	}

	return s.executeLocked(ctx, execution{
		allowedDir:  dir,
		readable:    readable,
		resultsIn:   os.TempDir(),
		viewSQL:     viewSQL,
		tailTypes:   casts.tailTypes,
		tailColumns: casts.tailColumns,
		tailNames:   casts.tailNames,
		userSQL:     userSQL,
		kind:        kind,
		scanned:     scanned,
		started:     started,
	})
}

// scanToJSONL pages the namespace through the member's read API, writing
// one JSON record per line to dest, and answers how many rows it wrote.
// The row cap is enforced as it pages, so an oversized namespace is
// refused before it is all on disk rather than after.
//
// The cap's refusal is the CALLER's to read (it says what to do about it);
// the write failure below it names the temp file and is wrapped so only
// the log sees the path (S2).
func (s *Service) scanToJSONL(
	ctx context.Context,
	sdk *client.Client,
	dest *os.File,
	// --
	memberURL, namespace string) (int64, error) {
	encoder := json.NewEncoder(dest)
	kinds := tailKindSet{}
	var scanned int64
	_, err := sdk.Scan(ctx, memberURL, namespace, client.ScanOptions{}, func(_ int64, page []types.Record) error {
		for _, record := range page {
			if scanned >= s.RowScanCap {
				return fmt.Errorf("row scan cap (%d) exceeded — narrow the range", s.RowScanCap)
			}

			kinds.observe(record)
			if err := encoder.Encode(tailRecord(record)); err != nil {
				return &callerError{
					public: "could not write the query snapshot",
					cause:  fmt.Errorf("write row %d to %s: %w", scanned, dest.Name(), err),
				}
			}

			scanned++
		}

		return nil
	})
	if err != nil {
		return 0, err
	}

	if scanned > 0 {
		rememberTailKinds(dest.Name(), kinds)
	}

	return scanned, nil
}

// runAccess is the P14 path: bind a view over the namespace's cached
// Parquet blocks + WAL tail and execute inside the same locked config. A
// filter (RFC-0018 §4, P1) resolves to positions on the routed member
// BEFORE any view opens, so the view that follows fetches and pins only
// the blocks a resolved position can land in — an unfiltered query is
// unchanged. Position ranges need no resolving: they go to the view as they
// are.
func (s *Service) runAccess(ctx context.Context, namespace, userSQL string, narrow narrowing, kind statementKind, started time.Time) (*QueryResult, error) {
	target, err := s.sdk.Route(ctx, namespace)
	if err != nil {
		return nil, fmt.Errorf("route: %w", err)
	}

	group, err := s.sdk.GroupInstances(ctx, target.NodeID)
	if err != nil {
		return nil, fmt.Errorf("group roster: %w", err)
	}

	members, term := groupMembers(group), uint64(group.Term)
	if narrow.ranges != nil {
		return s.runRangesAccess(ctx, namespace, userSQL, kind, narrow.ranges, members, term, started)
	}

	if narrow.filter == nil {
		return s.runUnfilteredAccess(ctx, namespace, userSQL, kind, members, term, started)
	}

	return s.runFilteredAccess(ctx, namespace, userSQL, kind, narrow.filter, members, term, started)
}

// runShowTables answers SHOW TABLES over an empty `rows` in an empty
// directory of its own: the statement lists the one table a query sees
// and reads no rows, so no block is fetched and no file is reachable. With
// positions it still counts its view (0 rows): every positions answer has
// view_rows.
func (s *Service) runShowTables(ctx context.Context, userSQL string, narrow narrowing, started time.Time) (*QueryResult, error) {
	dir, err := os.MkdirTemp("", "statefs-query-show-*")
	if err != nil {
		return nil, &callerError{public: "could not prepare the query", cause: fmt.Errorf("show tables directory: %w", err)}
	}

	defer os.RemoveAll(dir)
	return s.executeLocked(ctx, execution{
		allowedDir: dir,
		viewSQL:    emptyViewSQL,
		userSQL:    userSQL,
		kind:       kindShowTables,
		countView:  narrow.ranges != nil,
		started:    started,
	})
}

// viewRefusal is the caller's half of a failure to open a view: a cold
// namespace still being cached (with its progress), positions after the last
// row, a namespace the cache cannot hold, or the general assembly refusal. The cause stays in the
// log (S2: it can quote cache paths).
func viewRefusal(err error) error {
	var warming *accesspkg.WarmingError
	if errors.As(err, &warming) {
		return &callerError{
			public: fmt.Sprintf("the namespace is being cached for queries (%d of %d blocks ready); retry shortly", warming.Ready, warming.Total),
			cause:  fmt.Errorf("access view: %w", err),
		}
	}

	var past *accesspkg.PastHeadError
	if errors.As(err, &past) {
		return &callerError{public: "positions: " + past.Error(), cause: fmt.Errorf("access view: %w", err)}
	}

	if errors.Is(err, accesspkg.ErrCacheTooSmall) {
		return &callerError{
			public: "the namespace is larger than the query service's block cache can hold; use a filter, or ask the operator for a larger query cache",
			cause:  fmt.Errorf("access view: %w", err),
		}
	}

	return &callerError{public: viewAssemblyRefusal, cause: fmt.Errorf("access view: %w", err)}
}

// warmingRetryAfter is the Retry-After a caller gets while the namespace
// is being cached: the fill goes on meanwhile.
const warmingRetryAfter = "5"

// runUnfilteredAccess opens a view over every sealed block plus the tail
// and binds `rows` to all of it — the RFC-0018 §4 block grain has nothing
// to prune without a filter, so this path fetches everything exactly as
// it always has.
//
// DESCRIBE rows is the exception: it needs the column list, not the rows,
// so it binds the schema view (the newest sealed block, the blocks already
// cached, and the tail) instead of every block — on a cold namespace, one
// fetch instead of all. ColumnsFrom tells the caller how complete it is.
func (s *Service) runUnfilteredAccess(
	ctx context.Context,
	namespace, userSQL string,
	kind statementKind,
	// --
	members []accesspkg.Member, term uint64, started time.Time) (*QueryResult, error) {
	open := s.Access.OpenView
	if kind == kindDescribeRows {
		open = s.Access.OpenSchemaView
	}

	view, err := open(ctx, namespace, members, term)
	if err != nil {
		return nil, viewRefusal(err)
	}

	defer view.Close()
	logView(ctx, view)
	casts := viewCastPlan(ctx, view)
	plan := execution{
		allowedDir:  s.Access.Root,
		readable:    viewFiles(view),
		viewSQL:     bindViewSQL(view, casts),
		tailTypes:   casts.tailTypes,
		tailColumns: casts.tailColumns,
		tailNames:   casts.tailNames,
		userSQL:     userSQL,
		kind:        kind,
		scanned:     view.AsOfHead,
		asOf:        &AsOf{Head: view.AsOfHead, Term: view.AsOfTerm},
		started:     started,
	}
	if kind == kindDescribeRows {
		plan.columnsFrom = &ColumnsFrom{Blocks: len(view.Blocks), SealedBlocks: view.SealedBlocks, Complete: len(view.Blocks) == view.SealedBlocks}
	}

	return s.executeLocked(ctx, plan)
}

// runFilteredAccess resolves the filter to positions FIRST — riding the
// CALLER's bearer, never this service's, so a filter can never read
// postings the caller could not read for itself (RFC-0011) — and only
// then opens a view narrowed to those positions (P1): a selective filter's
// cold-cache cost becomes O(matching blocks) instead of O(namespace
// blocks), because access.OpenViewForPositions never fetches or pins a
// block this query cannot use.
func (s *Service) runFilteredAccess(
	ctx context.Context,
	namespace, userSQL string,
	kind statementKind,
	filter *Filter,
	// --
	members []accesspkg.Member, term uint64, started time.Time) (*QueryResult, error) {
	sdk := s.sdkAs(CallerBearer(ctx))
	positions, err := filter.resolve(ctx, sdk, namespace)
	if err != nil {
		return nil, fmt.Errorf("filter: %w", err)
	}

	sorted := sortedUnique(positions)
	view, err := s.Access.OpenViewForPositions(ctx, namespace, members, term, sorted)
	if err != nil {
		return nil, viewRefusal(err)
	}

	defer view.Close()
	logView(ctx, view)
	casts := viewCastPlan(ctx, view)
	filtered, err := bindFilteredView(view, sorted, s.Access.Root, casts)
	if err != nil {
		return nil, fmt.Errorf("bind filtered view: %w", err)
	}

	// The spilled posting list is removed whichever way the query ends.
	defer filtered.cleanup()
	return s.executeLocked(ctx, execution{
		allowedDir:    s.Access.Root,
		readable:      append(viewFiles(view), filtered.files...),
		preSQL:        filtered.preSQL,
		keepScanOrder: true,
		viewSQL:       filtered.viewSQL,
		tailTypes:     casts.tailTypes,
		tailColumns:   casts.tailColumns,
		tailNames:     casts.tailNames,
		userSQL:       userSQL,
		kind:          kind,
		scanned:       view.AsOfHead,
		asOf:          &AsOf{Head: view.AsOfHead, Term: view.AsOfTerm},
		filteredBy:    &FilteredBy{Index: filter.Index, BuiltThrough: builtThrough(ctx, sdk, namespace, filter.Index)},
		started:       started,
	})
}

// groupMembers turns the directory's roster into the access layer's
// member view: each member's lag measured against the furthest-written
// member of the group, and its control URL (where the tail scan goes)
// falling back to its base URL.
func groupMembers(group client.GroupInstancesView) []accesspkg.Member {
	var maxWritten int64
	for _, instance := range group.Instances {
		if instance.WrittenTotal > maxWritten {
			maxWritten = instance.WrittenTotal
		}
	}

	members := make([]accesspkg.Member, 0, len(group.Instances))
	for _, instance := range group.Instances {
		scanURL := instance.ControlURL
		if scanURL == "" {
			scanURL = instance.BaseURL
		}

		members = append(members, accesspkg.Member{
			ID: instance.ID, Role: instance.Role, Status: instance.Status,
			Lag: maxWritten - instance.WrittenTotal, GRPCAddr: instance.GRPCAddr, ScanURL: scanURL,
		})
	}

	return members
}

// builtThrough answers how far the named index is built, or nil when the
// member does not say. The state is ADVISORY — it lets a reader tell an
// empty answer from an index that is behind (RFC-0018 §4) — so a member
// that cannot answer it must not fail a query whose postings already
// resolved. That is the one error here deliberately not propagated.
func builtThrough(ctx context.Context, sdk *client.Client, namespace, index string) *int64 {
	states, err := sdk.Indexes(ctx, namespace)
	if err != nil {
		return nil
	}

	state, ok := states[index]
	if !ok {
		return nil
	}

	return &state.BuiltThrough
}

// viewFiles answers every local file a P14 view binds: its blocks and,
// when it has one, its tail. These are the ONLY files the locked DuckDB
// may open (execution.readable).
func viewFiles(v *accesspkg.View) []string {
	files := append([]string(nil), v.BlockFiles...)
	if v.TailFile == "" {
		return files
	}

	return append(files, v.TailFile)
}

// viewCastPlan answers planCasts for a view's block files and tail (see
// numeric.go). A file it cannot read leaves every column as DuckDB's own
// union types it, as before: the casts keep digits, no other column needs
// them, so the failure is logged and does not fail the query. A query whose
// context ended fails on its own a moment later.
func viewCastPlan(ctx context.Context, view *accesspkg.View) castPlan {
	plan, err := planCasts(ctx, view.BlockFiles, view.TailFile)
	if err != nil {
		queryLogger(ctx).Warn("number columns: the cast plan failed; the view keeps DuckDB's union types", "error", err)
		return castPlan{}
	}

	return plan
}

// bindViewSQL renders the `rows` view over a P14 view's local files. plan
// names, per block file, the columns read in another type (numeric.go). A
// file with a cast is read on its own with a REPLACE; each run of files
// without one is read in one read_parquet, as before, and the sources keep
// the files' position order.
func bindViewSQL(v *accesspkg.View, plan castPlan) string {
	var sources, run []string
	flush := func() {
		if len(run) > 0 {
			sources = append(sources, fmt.Sprintf("SELECT * FROM read_parquet([%s], union_by_name=true)", strings.Join(run, ", ")))
			run = nil
		}
	}

	for _, f := range v.BlockFiles {
		replace := castReplace(plan.castsOf(f))
		if replace == "" {
			run = append(run, "'"+escapeLit(f)+"'")
			continue
		}

		flush()
		sources = append(sources, fmt.Sprintf("SELECT *%s FROM read_parquet('%s')", replace, escapeLit(f)))
	}

	flush()
	blocks := strings.Join(sources, " UNION ALL BY NAME ")

	tail := ""
	if v.TailFile != "" {
		tail = fmt.Sprintf("SELECT * FROM read_json_auto('%s')", escapeLit(v.TailFile))
	}

	switch {
	case blocks != "" && tail != "":
		return "CREATE VIEW rows AS " + blocks + " UNION ALL BY NAME " + tail
	case blocks != "":
		return "CREATE VIEW rows AS " + blocks
	case tail != "":
		return "CREATE VIEW rows AS " + tail
	default:
		return emptyViewSQL
	}
}

// execution is one locked DuckDB run: the world the caller's SQL may see,
// the statements that build it, and the bookkeeping the answer carries.
type execution struct {
	// allowedDir is the directory the query's files live under: the cache
	// root, or the legacy scan's snapshot directory. Its path is redacted
	// from every error a caller sees, and the query's spill directory is
	// made inside it. It is NOT readable as a whole: the cache root holds
	// every namespace's blocks.
	allowedDir string

	// readable is every file the locked DuckDB may open (allowed_paths):
	// exactly the files preSQL and viewSQL read. A name in the caller's
	// SQL that DuckDB would open as a file (a replacement scan) can reach
	// nothing else, whatever the statement gate let through.
	readable []string

	// spillDir is this query's own directory inside allowedDir: DuckDB's
	// temp_directory, which DuckDB opens whatever the allowed lists say.
	// executeLocked makes it and removes it.
	spillDir string

	// preSQL runs after the locked config and before viewSQL; a filtered
	// query uses it to create and fill the `postings` table the view joins.
	preSQL []string

	// tailTypes names (folded) the tail columns read as a given type
	// (numeric.go). tailColumns names a type for a column the JSON reader
	// did not return. tailNames is that column's first written spelling.
	tailTypes   map[string]string
	tailColumns map[string]string
	tailNames   map[string]string

	// viewSQL binds `rows`; userSQL is the caller's text. The gate may
	// append the row cap to it (checkStatement) and never changes it
	// otherwise.
	viewSQL string
	userSQL string

	// kind is the statement kind the view was built for (preflight).
	kind statementKind

	// countView makes executeLocked count the rows of the `rows` view and
	// put the number on the answer (view_rows). A plan with positions sets
	// it; the count costs a scan, so no other plan does.
	countView bool

	// keepScanOrder sets preserve_insertion_order: on only for a plan that
	// numbers rows by scan order (see lockDown): a filtered one, and one
	// with positions that reach the tail (numbersByScan).
	keepScanOrder bool

	// resultFile is the ONE file this query's answer is COPYed to
	// (stream.go's result.parquet, or export.go's export.parquet), in a
	// result directory of this query's own inside allowedDir.
	// executeLocked makes the directory before the lock, and lockDown adds
	// this exact file to allowed_paths — the file, never its directory —
	// so the COPY may write it and nothing else is opened for it.
	resultFile string

	// resultsIn is where executeLocked makes the result directory:
	// allowedDir when empty. The legacy scan sets the system temp
	// directory, because its own directory is removed when run returns,
	// before the answer is read back from the result file.
	resultsIn string

	// memoryLimit is the DuckDB memory_limit in bytes (executeLocked
	// fills it from Service.DuckDBMemoryLimit).
	memoryLimit int64

	scanned     int64
	asOf        *AsOf
	filteredBy  *FilteredBy
	columnsFrom *ColumnsFrom
	started     time.Time
}

// executeLocked runs the plan's user SQL against a FRESH DuckDB whose
// world is exactly the plan's allowed directory plus its `rows` view
// (walls 1-3 unchanged).
func (s *Service) executeLocked(ctx context.Context, plan execution) (*QueryResult, error) {
	// Spill files go to a directory of this query's own, removed when the
	// query ends — deferred FIRST, so it runs after the DuckDB that wrote
	// into it has closed. DuckDB may open its temp_directory whatever the
	// allowed lists say, so it must never be a directory shared with
	// another query or namespace. A process killed mid-spill leaves it
	// behind; RemoveLeftoverSpill clears those at start.
	spill, err := os.MkdirTemp(plan.allowedDir, spillDirPrefix+"*")
	if err != nil {
		return nil, &callerError{public: "the query engine could not be configured", cause: fmt.Errorf("spill directory: %w", err)}
	}

	defer os.RemoveAll(spill)
	plan.spillDir = spill
	plan.memoryLimit = s.duckDBMemoryLimit()

	// The answer's file is named BEFORE the lock, because allowed_paths
	// cannot change after it. Its directory is removed when the query
	// ends, unless the answer still has to be read back from it
	// (spillRows hands it to the result, whose release removes it).
	how := deliveryOf(ctx, s)
	resultsIn := plan.resultsIn
	if resultsIn == "" {
		resultsIn = plan.allowedDir
	}

	results, err := os.MkdirTemp(resultsIn, resultDirPrefix+"*")
	if err != nil {
		return nil, &callerError{public: "the query's result could not be prepared", cause: fmt.Errorf("result directory: %w", err)}
	}

	handedOff := false
	defer func() {
		if !handedOff {
			_ = os.RemoveAll(results)
		}
	}()

	plan.resultFile = filepath.Join(results, how.fileName())

	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, fmt.Errorf("open duckdb: %w", err)
	}

	defer db.Close()
	db.SetMaxOpenConns(1) // one conn so the locked config persists

	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("duckdb connection: %w", err)
	}

	defer conn.Close()
	sampled, err := lockDown(ctx, conn, plan)
	if err != nil {
		return nil, err
	}

	if how.export != nil {
		how.export.typesFromSample = sampled
	}

	// SEMANTIC GATE (single-namespace rule + row cap): parse the SQL with
	// DuckDB's own parser ON THIS CONNECTION and verify it references
	// ONLY the `rows` view and no file/network table functions, and that
	// its outermost LIMIT is within the row cap. One query = one
	// namespace: a cross-namespace join is refused here (not merely
	// unresolved), and no amount of subquery/join nesting can widen what
	// it touches. It also keeps the `postings` table a filtered query
	// builds out of reach: it is not `rows`. The text it answers is the
	// text that executes. The preflight ran the same gate before the view
	// was built; a statement whose kind differs now picked the wrong view
	// and is refused.
	checked, err := checkStatement(ctx, conn, plan.userSQL, how.rowCap)
	if err != nil {
		return nil, err
	}

	if checked.kind != plan.kind {
		return nil, fmt.Errorf("this query could not be checked the same way twice, so it is refused")
	}

	// Counted BEFORE the answer is made, because an export sends its
	// headers with the first row group.
	var viewRows *int64
	if plan.countView {
		n, err := countViewRows(ctx, conn)
		if err != nil {
			return nil, outOfMemory(redactDir(err, plan.allowedDir, resultsIn))
		}

		viewRows = &n
	}

	if how.export != nil {
		how.export.viewRows = viewRows
	}

	out, err := s.deliver(ctx, conn, checked, plan, how)
	if err != nil {
		// DuckDB's own message is the caller's best guide to what its SQL
		// got wrong, so it is kept — minus the cache root, which an error
		// raised inside the `rows` view quotes in full (S2).
		return nil, outOfMemory(redactDir(err, plan.allowedDir, resultsIn))
	}

	handedOff = out.spill != nil
	out.Scanned, out.AsOf, out.FilteredBy, out.ColumnsFrom = plan.scanned, plan.asOf, plan.filteredBy, plan.columnsFrom
	out.TypesFromSample = sampled
	out.ViewRows = viewRows
	out.Elapsed = time.Since(plan.started).Round(time.Millisecond).String()
	out.started = plan.started
	return out, nil
}

// deliver answers a checked statement the way its request wants it: an
// export streams the COPY (export.go); a DESCRIBE, SHOW or SUMMARIZE
// (one row per column) is read directly; every other statement is COPYed
// to its result file and read back when the answer is written.
func (s *Service) deliver(ctx context.Context, conn *sql.Conn, checked checkedStatement, plan execution, how delivery) (*QueryResult, error) {
	if how.export != nil {
		return s.exportRows(ctx, conn, checked, plan, how.export)
	}

	if checked.show {
		return s.collectRows(ctx, conn, checked)
	}

	return s.spillRows(ctx, conn, checked, plan)
}

// delivery is how a request wants its checked statement answered: its row
// cap (uncapped for an export) and, for an export, the stream the file is
// sent through. It rides the context from the handler to executeLocked,
// past the view-building code between them, the way the bearer does.
type delivery struct {
	rowCap int
	export *exportStream
}

type deliveryKey struct{}

// withDelivery stamps how on ctx.
func withDelivery(ctx context.Context, how delivery) context.Context {
	return context.WithValue(ctx, deliveryKey{}, how)
}

// fileName answers the name of the file the answer is COPYed to.
func (how delivery) fileName() string {
	if how.export != nil {
		return exportFileName
	}

	return resultFileName
}

// deliveryOf answers the delivery stamped on ctx; a query answer under the
// service's row cap when none is.
func deliveryOf(ctx context.Context, s *Service) delivery {
	if how, ok := ctx.Value(deliveryKey{}).(delivery); ok {
		return how
	}

	return delivery{rowCap: s.maxRows()}
}

// duckDBThreads is the threads setting of every query's DuckDB. It is one,
// not two, because of COPY (stream.go): with two threads and
// preserve_insertion_order (which the filtered path needs), DuckDB lets
// the threads finish row groups out of order and holds them until their
// turn, and it writes what it holds when the COPY ends without checking
// for an interrupt. A COPY stopped at its size cap then went on to write
// the whole result: 2.9 GB past a 32 MiB cap, in a test. With one thread
// the row groups are written in order as they are made, the stop takes
// effect within one row group, and rows leave in scan order whatever
// preserve_insertion_order says. The pod has one CPU, so a second thread
// bought little.
const duckDBThreads = 1

// lockDown walks the LOCKED-CONFIG SEQUENCE (baseline model) on conn:
// allow ONLY the files the view binds, spill to the query's own
// directory, turn off extension autoloading, cap memory/threads, pin the
// row order the tail's numbering depends on, disable external access
// LAST — then build the world the caller's SQL will see (the postings
// table, then `rows`) and lock the configuration so that SQL can relax
// none of it. The order is the wall: every statement that needs a
// relaxed setting runs before the lock, and nothing the caller wrote
// does.
//
// The allowed lists are the second wall behind the statement gate. A
// view is re-bound each time a statement reads it, so the files it names
// must stay readable after the lock; allowed_paths names exactly those.
// allowed_directories is EMPTY. It was the cache root, which holds every
// namespace's blocks and every other query's tail and posting files.
//
// The wall has one known gap, in DuckDB 1.3.2 itself: a directory DuckDB
// may open is checked by path prefix, and a path that starts with it and
// then climbs out through "/./.." passes the check. DuckDB always may
// open its temp_directory, so a caller who could both get past the gate
// and name this query's spill directory (a random name, made per query,
// readable only through the settings functions the gate refuses) could
// climb out of it. An exact allowed_paths entry is not open to this.
// Turning spilling off (temp_directory ”) closes the gap at the cost of
// refusing a query that does not fit in memory_limit.
//
// Extension autoloading is off because the default lets a plain function
// call (stem(), a cast to INET) download and load an extension from the
// network, which no statement-level rule sees.
// The answer's result file (stream.go, export.go) is the one file the
// caller's statement makes DuckDB WRITE. It is allowed as that exact path
// (allowedPaths), in a directory made for this query, so a statement
// that names a file can still reach none but the view's own and its own
// answer's.
//
// maxSpillSize is the most one query may write to its spill directory.
const maxSpillSize = "1GiB"

func lockDown(ctx context.Context, conn *sql.Conn, plan execution) (bool, error) {
	setup := []string{
		"SET allowed_directories=[]",
		fmt.Sprintf("SET allowed_paths=[%s]", quotedList(allowedPaths(plan))),
		fmt.Sprintf("SET temp_directory='%s'", escapeLit(plan.spillDir)),
		// A cap on the spill directory. Without it one query can fill the
		// pod's disk (a sort over wide rows wrote 1.47 GB in 9 s); with
		// it the query fails with an out-of-disk error and the pod stays up.
		fmt.Sprintf("SET max_temp_directory_size='%s'", maxSpillSize),
		fmt.Sprintf("SET memory_limit='%dB'", memoryLimitOf(plan)),
		fmt.Sprintf("SET threads=%d", duckDBThreads),
		// A filtered query numbers the WAL tail's rows by their scan
		// order (prune.go's tailSourceSQL); that follows the file only
		// while insertion order is preserved, so a filtered plan keeps
		// it (keepScanOrder). Every other plan turns it off: with it on,
		// DuckDB answers a LIMIT by collecting the rows first (2 GB and
		// 15 s before the first byte of a COPY of SELECT * … LIMIT 1000000
		// over wide text, against 250 ms with it off). An ORDER BY is
		// kept either way, and with one thread rows leave in scan order.
		// Set explicitly, so nothing rests on a default, and the lock
		// below puts it out of the caller's reach.
		fmt.Sprintf("SET preserve_insertion_order=%t", plan.keepScanOrder),
		"SET autoinstall_known_extensions=false",
		"SET autoload_known_extensions=false",
		"SET enable_external_access=false",
	}
	for _, stmt := range setup {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			// The failing statement carries the cache root and the caller
			// can do nothing about it either way (S2).
			return false, &callerError{public: "the query engine could not be configured", cause: fmt.Errorf("configure duckdb (%s): %w", stmt, err)}
		}
	}

	// The postings table is filled from inside the allowed directory (a
	// spilled list is written there) and BEFORE the view that joins it.
	for _, stmt := range plan.preSQL {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			// DuckDB quotes the spilled posting list's path in its own
			// message here (S2), so the caller gets the reason only.
			return false, &callerError{public: "the query's filter positions could not be loaded", cause: fmt.Errorf("build postings: %w", err)}
		}
	}

	// A JSON string the reader would type as UUID, DATE, … is read as the
	// string it is (jsontypes.go), so the tail unions with the blocks.
	viewSQL, sampled, err := pinJSONStrings(ctx, conn, plan.viewSQL, plan.tailTypes, plan.tailColumns, plan.tailNames)
	if err != nil {
		return false, &callerError{public: "the query's data view could not be bound", cause: fmt.Errorf("type view json: %w", err)}
	}

	if _, err := conn.ExecContext(ctx, viewSQL); err != nil {
		// DuckDB's own message quotes the full read_parquet/read_json_auto
		// path (S2) — kept for the server log, dropped from the caller's
		// answer.
		return false, &callerError{public: "the query's data view could not be bound", cause: fmt.Errorf("register view: %w", err)}
	}

	if _, err := conn.ExecContext(ctx, "SET lock_configuration=true"); err != nil {
		return false, fmt.Errorf("lock config: %w", err)
	}

	return sampled, nil
}

// errResultTooLarge is the sentinel under the MaxResultBytes refusal.
var errResultTooLarge = errors.New("result over the byte budget")

// acquireTolerance is how long a caller may wait for a slot before it is
// refused: enough for two queries that merely touch, never a queue.
const acquireTolerance = 50 * time.Millisecond

// acquire takes one of the MaxConcurrent slots without queueing: at once,
// or within acquireTolerance, or not at all. It answers the release and
// true, or false when no slot came free in time (or ctx ended).
func (s *Service) acquire(ctx context.Context) (func(), bool) {
	s.slotsOnce.Do(func() {
		n := s.MaxConcurrent
		if n <= 0 {
			n = 1
		}

		s.slots = make(chan struct{}, n)
	})

	release := func() { <-s.slots }
	select {
	case s.slots <- struct{}{}:
		return release, true
	default:
	}

	wait := time.NewTimer(acquireTolerance)
	defer wait.Stop()
	select {
	case s.slots <- struct{}{}:
		return release, true
	case <-wait.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

// defaultDuckDBMemoryLimit is the memory_limit a service without a
// configured one runs DuckDB under (the value before it was configurable).
const defaultDuckDBMemoryLimit = 512 << 20

// memoryLimitOf answers the memory_limit lockDown sets: the plan's, or
// the default when the plan carries none (a plan built outside
// executeLocked). A zero memory_limit would refuse every allocation.
func memoryLimitOf(plan execution) int64 {
	if plan.memoryLimit > 0 {
		return plan.memoryLimit
	}

	return defaultDuckDBMemoryLimit
}

// duckDBMemoryLimit answers the memory_limit, in bytes, of one query's
// DuckDB.
func (s *Service) duckDBMemoryLimit() int64 {
	if s.DuckDBMemoryLimit > 0 {
		return s.DuckDBMemoryLimit
	}

	return defaultDuckDBMemoryLimit
}

// spillDirPrefix names each query's DuckDB spill directory (its
// temp_directory), created inside allowedDir. It is the ONE definition:
// executeLocked makes the directory and RemoveLeftoverSpill clears what a
// killed process left.
//
// The leading "~" is load-bearing twice. It is not a character
// access.safeName produces, so no namespace directory is named like a
// spill one. And DuckDB 1.3.2 adds temp_directory to the allowed
// directories and checks a path against the NEAREST allowed directory
// that sorts at or before it: a spill directory that sorted between the
// cache root and a namespace's directory made every block of that
// namespace unreadable ("file system operations are disabled by
// configuration" — seen with ".duckdb-spill-" and "duckdb+spill-" in
// front of "ns-1/"). "~" sorts after every character access.safeName
// produces, so the spill directory is never the nearest entry for a cache
// path.
const spillDirPrefix = "~duckdb-spill-"

// RemoveLeftoverSpill removes the spill and result directories a killed
// process left under root (a query's own removes them when it ends). Run
// it once at start, before any query.
func RemoveLeftoverSpill(root string) {
	for _, prefix := range []string{spillDirPrefix, resultDirPrefix} {
		leftovers, err := filepath.Glob(filepath.Join(root, prefix+"*"))
		if err != nil {
			continue
		}

		for _, dir := range leftovers {
			if err := os.RemoveAll(dir); err != nil {
				slog.Warn("could not remove a leftover query directory", "dir", dir, "error", err)
			}
		}
	}
}

// resultBudget answers the byte budget a result may carry.
func (s *Service) resultBudget() int64 {
	if s.MaxResultBytes > 0 {
		return s.MaxResultBytes
	}

	return 16 << 20
}

// cellBytes is what a cell costs against the budget: its length for
// text and bytes, a word for everything else.
func cellBytes(v any) int64 {
	switch c := v.(type) {
	case string:
		return int64(len(c))
	case []byte:
		return int64(len(c))
	default:
		return 8
	}
}

// collectRows runs the checked statement and reads the answer out under
// the byte budget. It answers DESCRIBE, SHOW and SUMMARIZE, whose results
// are one row per column; every other statement goes through spillRows,
// because go-duckdb builds the WHOLE result before the first row is read
// and a budget applied while reading would bound nothing DuckDB had not
// already allocated. The byte budget is still enforced here, on what Go
// holds.
func (s *Service) collectRows(ctx context.Context, conn *sql.Conn, checked checkedStatement) (*QueryResult, error) {
	dbRows, err := conn.QueryContext(ctx, checked.sql)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}

	defer dbRows.Close()
	cols, err := dbRows.Columns()
	if err != nil {
		return nil, fmt.Errorf("result columns: %w", err)
	}

	out := &QueryResult{Columns: cols, Rows: [][]any{}}
	budget := s.resultBudget()
	var held int64
	for dbRows.Next() {
		cells := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range cells {
			ptrs[i] = &cells[i]
		}

		if err := dbRows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("read row %d: %w", len(out.Rows), err)
		}

		for _, c := range cells {
			held += cellBytes(c)
		}

		if held > budget {
			return nil, &callerError{
				public: fmt.Sprintf("the result exceeds %d bytes; narrow the query or add a LIMIT", budget),
				cause:  fmt.Errorf("%w: %d bytes by row %d", errResultTooLarge, held, len(out.Rows)+1),
			}
		}

		out.Rows = append(out.Rows, normalizeCells(cells))
	}

	// A streamed result can fail PAST the first row; without this the
	// answer would be silently short.
	if err := dbRows.Err(); err != nil {
		return nil, fmt.Errorf("read rows: %w", err)
	}

	out.Truncated = checked.capped && len(out.Rows) >= s.maxRows()
	return out, nil
}

// errQueryOutOfMemory is the sentinel under the refusal of a query that
// passed DuckDB's memory_limit.
var errQueryOutOfMemory = errors.New("query over the memory limit")

// outOfMemory turns DuckDB's "Out of Memory Error" into a refusal that
// says what to do. DuckDB raises it when a query passes memory_limit —
// which is the outcome the limit is sized for: a clean refusal, where the
// alternative is the container's OOM kill of every query in flight.
func outOfMemory(err error) error {
	if !strings.Contains(err.Error(), "Out of Memory Error") {
		return err
	}

	return &callerError{
		public: "the query needs more memory than the query service allows; select fewer columns, filter the rows, or add a smaller LIMIT",
		cause:  fmt.Errorf("%w: %w", errQueryOutOfMemory, err),
	}
}

// defaultMaxRows is the row cap of a query answer. It was 100,000 while it
// was the only bound on a result; MaxResultBytes now bounds the size, so
// the row cap only stops a result of very many very small rows.
const defaultMaxRows = 1_000_000

// maxRows answers the row cap (default 1M).
func (s *Service) maxRows() int {
	if s.MaxRows > 0 {
		return s.MaxRows
	}

	return defaultMaxRows
}

// oneStatement trims the caller's SQL to the single statement the
// allowlist already admitted: surrounding space, and the one trailing
// semicolon ValidateReadOnly tolerates.
func oneStatement(userSQL string) string {
	return strings.TrimRight(strings.TrimSpace(userSQL), ";")
}

// tenantClaim returns the configured tenant claim key (default "tenant").
func (s *Service) tenantClaim() string {
	if s.TenantClaim != "" {
		return s.TenantClaim
	}

	return "tenant"
}

// escapeLit escapes a single-quoted SQL literal.
func escapeLit(s string) string { return strings.ReplaceAll(s, "'", "''") }

// allowedPaths answers the locked DuckDB's allowed_paths: the files the
// view reads (readable) and, when the plan has one, the one result file
// the answer is COPYed to.
func allowedPaths(plan execution) []string {
	paths := append([]string(nil), plan.readable...)
	if plan.resultFile == "" {
		return paths
	}

	return append(paths, plan.resultFile)
}

// quotedList renders values as the items of a SQL list of string literals.
func quotedList(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, v := range values {
		quoted = append(quoted, "'"+escapeLit(v)+"'")
	}

	return strings.Join(quoted, ", ")
}

// normalizeCells makes DuckDB values JSON-friendly ([]byte → string).
func normalizeCells(cells []any) []any {
	for i, c := range cells {
		if b, ok := c.([]byte); ok {
			cells[i] = string(b)
		}
	}

	return cells
}

// boundViewName is the ONE table name user SQL may read: the view the
// service itself binds over this namespace's own rows.
const boundViewName = "rows"

// plainName is what a WITH name must look like. A name that could be a
// file (a dot, a slash, a glob, a URL) is exactly what DuckDB's replacement
// scan opens wherever the name is not bound, so such names are refused
// outright rather than trusted to scope.
var plainName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// deniedScalarFuncs are the scalar functions and macros user SQL may not
// call. Each answers something about the SERVER rather than about the
// namespace's rows: a setting (current_setting answers the cache root),
// the statement text, a variable, a log write, or a catalog read through
// a table function wrapped in a macro (pg_get_viewdef answers the `rows`
// view's definition, with every block path). A macro expands at bind
// time, after this gate, so the table function inside it never reaches
// allowedTableFuncs; TestDeniedScalarFuncs_CoverCatalogMacros checks that
// every built-in macro that wraps one is listed here.
var deniedScalarFuncs = map[string]bool{
	"current_setting":      true,
	"current_query":        true,
	"getvariable":          true,
	"pg_get_viewdef":       true,
	"pg_get_constraintdef": true,
	"format_type":          true,
	"get_block_size":       true,
	"write_log":            true,
	// json_serialize_plan binds and plans SQL passed as a STRING, which
	// this gate never parses: it answered block paths, settings, globbed
	// file lists and other namespaces' column names.
	"json_serialize_plan": true,
}

// serializedStatement answers the ONE statement of userSQL as DuckDB's
// parser sees it, and FAILS CLOSED — which is the whole point.
//
// json_serialize_sql does not fail on a statement it cannot serialize: it
// ANSWERS {"error": true, "error_message": …}. The pinned build (DuckDB
// 1.3.2) serializes SELECT statements only, so anything carrying a PIVOT
// or an EXPLAIN — including a plain SELECT that merely CONTAINS one, e.g.
// `SELECT * FROM (PIVOT read_parquet('…') ON k USING count(*)) x` — takes
// that path. Walking that error object finds no tables and no functions,
// so a gate that treated it as a parsed statement would wave through every
// file-reading function inside it; verified against this build, that exact
// query executed and returned the file's contents. A statement this gate
// cannot read is a statement it cannot vouch for.
func serializedStatement(ctx context.Context, conn rowQuerier, statement string) (any, error) {
	var astJSON string
	row := conn.QueryRowContext(ctx, "SELECT CAST(json_serialize_sql(?::VARCHAR) AS VARCHAR)", statement)
	if err := row.Scan(&astJSON); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}

	var parsed struct {
		Error        bool              `json:"error"`
		ErrorMessage string            `json:"error_message"`
		Statements   []json.RawMessage `json:"statements"`
	}
	if err := json.Unmarshal([]byte(astJSON), &parsed); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}

	if parsed.Error {
		return nil, fmt.Errorf("this query cannot be checked against the single-namespace rule, so it is refused: %s", parsed.ErrorMessage)
	}

	if len(parsed.Statements) != 1 {
		return nil, fmt.Errorf("exactly one statement may be run, this one parsed as %d", len(parsed.Statements))
	}

	// Numbers stay json.Number, so a LIMIT constant is read exactly
	// (checkRowLimit), never through a float.
	var node any
	decoder := json.NewDecoder(bytes.NewReader(parsed.Statements[0]))
	decoder.UseNumber()
	if err := decoder.Decode(&node); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}

	return node, nil
}

// astScan is what one walk of a serialized statement learns: the tables
// it names that no CTE binds where they are named, the table functions
// and the scalar functions it invokes, and the names its WITH clauses
// bind.
type astScan struct {
	tables     map[string]bool
	tableFuncs map[string]bool
	funcs      map[string]bool
	cteNames   map[string]bool
}

func newASTScan() *astScan {
	return &astScan{tables: map[string]bool{}, tableFuncs: map[string]bool{}, funcs: map[string]bool{}, cteNames: map[string]bool{}}
}

// walk visits node carrying the CTE names bound by its ENCLOSING scopes.
//
// Scope is load-bearing. A walk that collected every CTE name in the
// statement into one flat set, and then allowed any table sharing one of
// those names, let a CTE declared where it CANNOT be referenced launder an
// arbitrary path past the tables check: on the pinned build,
// `WITH t AS (WITH "<path>" AS (SELECT 1) SELECT 1) SELECT * FROM "<path>"`
// bound the inner name only inside t, left the outer reference to DuckDB's
// replacement scan, and read the file. A name is honoured only where it is
// actually in scope.
//
// That includes the CTE's OWN body. DuckDB does not bind a CTE's name
// inside its own definition (nor in the first arm of a recursive one): a
// reference there falls to the replacement scan, so
// `WITH "<path>" AS (SELECT * FROM "<path>") SELECT * FROM "<path>"` read
// any file under the cache root, another namespace's blocks included.
// walkCTEs gives each body the enclosing scope plus the names declared
// BEFORE it, and its own name only in a recursive arm.
func (s *astScan) walk(node any, scope map[string]bool) {
	switch n := node.(type) {
	case map[string]any:
		s.walkNode(n, scope)
	case []any:
		for _, child := range n {
			s.walk(child, scope)
		}
	}
}

// walkNode records what one AST object names and walks its children. Its
// CTE bodies are walked by walkCTEs under their own scope; every other
// child (the FROM clause, the select list, the modifiers) sees the node's
// CTEs.
func (s *astScan) walkNode(n map[string]any, scope map[string]bool) {
	s.walkCTEs(n, scope)
	inner := extendScope(scope, cteNames(n))
	if table, ok := baseTableName(n); ok && !bindsToCTE(n, table, inner) {
		s.tables[table] = true
	}

	if name, ok := tableFunctionName(n); ok {
		s.tableFuncs[name] = true
	}

	if name, ok := scalarFunctionName(n); ok {
		s.funcs[name] = true
	}

	for key, child := range n {
		if key == "cte_map" {
			continue
		}

		s.walk(child, inner)
	}
}

// walkCTEs walks the bodies of the CTEs n declares, in declaration order:
// each body sees the enclosing scope and the CTEs declared before it,
// never itself or a later one. Every name is recorded for the plainName
// rule.
func (s *astScan) walkCTEs(n map[string]any, scope map[string]bool) {
	earlier := scope
	for _, entry := range cteEntries(n) {
		fields, _ := entry.(map[string]any)
		key, _ := fields["key"].(string)
		s.cteNames[key] = true
		name := strings.ToLower(key)
		value, _ := fields["value"].(map[string]any)
		s.walkCTEBody(value, name, earlier)
		earlier = extendScope(earlier, []string{name})
	}
}

// walkCTEBody walks one CTE definition under scope. A recursive CTE (its
// query is a RECURSIVE_CTE_NODE named for it) is the one case whose body
// may see its own name, and only in its recursive arm (walkRecursive).
func (s *astScan) walkCTEBody(value map[string]any, name string, scope map[string]bool) {
	query, _ := value["query"].(map[string]any)
	body, _ := query["node"].(map[string]any)
	recursive := body["type"] == "RECURSIVE_CTE_NODE" && strings.EqualFold(fmt.Sprint(body["cte_name"]), name)
	for key, child := range value {
		if key != "query" || !recursive {
			s.walk(child, scope)
			continue
		}

		for queryKey, queryChild := range query {
			if queryKey != "node" {
				s.walk(queryChild, scope)
			}
		}

		s.walkRecursive(body, name, scope)
	}
}

// walkRecursive walks a recursive CTE's node: its own name is in scope in
// the recursive arm ("right") only, never in the anchor ("left").
func (s *astScan) walkRecursive(body map[string]any, name string, scope map[string]bool) {
	s.walkCTEs(body, scope)
	inner := extendScope(scope, cteNames(body))
	for key, child := range body {
		switch key {
		case "cte_map":
		case "right":
			s.walk(child, extendScope(inner, []string{name}))
		default:
			s.walk(child, inner)
		}
	}
}

// bindsToCTE answers whether DuckDB binds the table n names to a CTE in
// scope. A SHOW/DESCRIBE/SUMMARIZE node (SHOW_REF) never does: its fixed
// names (SHOW ALL TABLES serializes as __show_tables_expanded, SHOW TIME
// ZONE as timezone) are bound by the binder without looking at CTEs, so a
// CTE of the same name must not excuse them.
func bindsToCTE(n map[string]any, table string, scope map[string]bool) bool {
	if n["type"] == "SHOW_REF" {
		return false
	}

	return scope[strings.ToLower(table)]
}

// scalarFunctionName answers the name of a scalar, aggregate or window
// function call node, lower-cased, whatever schema qualifies it. A window
// call is checked too, so a denied function stays denied with OVER ().
func scalarFunctionName(n map[string]any) (string, bool) {
	if n["class"] != "FUNCTION" && n["class"] != "WINDOW" {
		return "", false
	}

	name, _ := n["function_name"].(string)
	if name == "" {
		return "", false
	}

	return strings.ToLower(name), true
}

// baseTableName answers the table a node names, QUALIFIED by its catalog
// and schema when it carries them. The qualification travels with the name
// so that only the bare `rows` the service binds can satisfy the
// single-namespace rule — a `somecatalog.main.rows` is a different table
// and is refused as one.
func baseTableName(n map[string]any) (string, bool) {
	name, _ := n["table_name"].(string)
	if name == "" {
		return "", false
	}

	qualified := name
	for _, key := range []string{"schema_name", "catalog_name"} {
		if part, _ := n[key].(string); part != "" {
			qualified = part + "." + qualified
		}
	}

	return qualified, true
}

// cteEntries answers the entries of the WITH clause a node carries.
func cteEntries(n map[string]any) []any {
	cteMap, ok := n["cte_map"].(map[string]any)
	if !ok {
		return nil
	}

	entries, _ := cteMap["map"].([]any)
	return entries
}

// cteNames answers the WITH x AS (…) names a node binds, lowercased.
func cteNames(n map[string]any) []string {
	entries := cteEntries(n)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		fields, ok := entry.(map[string]any)
		if !ok {
			continue
		}

		key, ok := fields["key"].(string)
		if !ok || key == "" {
			continue
		}

		names = append(names, strings.ToLower(key))
	}

	return names
}

// extendScope answers the scope a node's children see: the enclosing one
// when the node binds nothing (shared, never mutated), else a copy holding
// both. The copy is what keeps a nested WITH from leaking outward.
func extendScope(scope map[string]bool, names []string) map[string]bool {
	if len(names) == 0 {
		return scope
	}

	extended := make(map[string]bool, len(scope)+len(names))
	for name := range scope {
		extended[name] = true
	}

	for _, name := range names {
		extended[name] = true
	}

	return extended
}

// sortedNames answers a name set in a stable order, so a query naming
// several offenders is refused with the same reason every time.
func sortedNames(set map[string]bool) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}

	sort.Strings(names)
	return names
}

// allowedTableFuncs is the ALLOWLIST — never a denylist — of table
// functions permitted inside USER SQL. It is empty on purpose: every row
// the caller's SQL can see arrives through the `rows` view the SERVICE
// itself binds (read_parquet/read_json_auto/read_csv run in the service's
// own preSQL/viewSQL, built outside userSQL and never re-parsed by this
// gate), so no table function belongs in user SQL at all.
//
// A denylist would need to name every one of DuckDB's file-reading and
// metadata functions — read_parquet, read_csv, read_json*, read_text,
// read_blob, glob, sniff_csv, parquet_scan, and the parquet_metadata/
// parquet_schema/parquet_file_metadata/parquet_kv_metadata family that let
// a caller read another cached block's column statistics straight off disk
// (S1) — and re-chase that list on every DuckDB upgrade. The allowlist
// needs nothing added unless the service itself starts asking user SQL to
// name one.
//
// The list gates TABLE functions only, and no SCALAR counterpart escapes
// it: checked against the pinned build, duckdb_functions() reports no
// scalar function that opens a file (read_text and read_blob are table
// functions, and DuckDB's binder refuses them in scalar position —
// "is a table function but it was used as a scalar function"), and the
// path-shaped scalars it does have (parse_path, parse_filename,
// parse_dirname, parse_dirpath) only take strings apart. So there is no
// scalar denylist to keep here.
var allowedTableFuncs = map[string]bool{}

// tableFunctionName answers the function name when n is a TABLE_FUNCTION
// node — the AST shape an actual table-function invocation takes — and
// false otherwise. It never fires for a scalar call: that carries the same
// "function_name" key one level deeper, inside a "FUNCTION"-typed node
// that is not itself a TABLE_FUNCTION.
//
// Verified against the pinned build across the forms a call can hide in —
// a CTE body, a derived table, an IN-subquery, a scalar subquery, a JOIN
// (inner, ANTI) or comma source, LATERAL, UNPIVOT, WITH RECURSIVE, a
// UNION arm, DESCRIBE/SUMMARIZE of a select, and DuckDB's FROM-first
// shorthand: each one puts the call in a TABLE_FUNCTION node this walk
// reaches. Two neighbouring forms are refused elsewhere and named here so
// nobody re-tests them looking for a hole: a bare function name with no
// arguments (`FROM read_csv`) serializes as a base TABLE named read_csv
// and dies on the tables check, as does a string source (`FROM 'x.parquet'`,
// serialized as a table named x.parquet); and a form DuckDB will not
// serialize at all is refused wholesale by serializedStatement.
func tableFunctionName(n map[string]any) (string, bool) {
	if t, _ := n["type"].(string); t != "TABLE_FUNCTION" {
		return "", false
	}

	fn, ok := n["function"].(map[string]any)
	if !ok {
		return "", false
	}

	name, ok := fn["function_name"].(string)
	if !ok || name == "" {
		return "", false
	}

	return name, true
}

// bearerClaims validates the Authorization bearer into claims.
func (s *Service) bearerClaims(r *http.Request) auth.Claims {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return nil
	}

	claims, ok := s.introspect(r.Context(), strings.TrimPrefix(h, "Bearer "))
	if !ok {
		return nil
	}

	return claims
}

// writeJSON no longer sets any Access-Control-* header (SR-20): CORS is
// the caller's concern now, applied once by withCORS in main.go against
// an allowlist, not stamped wide open on every response here.
func versionHandler(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, buildinfo.Current())
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
