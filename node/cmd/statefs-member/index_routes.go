// index_routes.go — the index read surface (RFC-0018 §2): per-namespace
// index state, postings, range, vector search, and positions-to-rows.
// Every route here is gated by the exact mechanism GET /api/v1/state/{ns}
// already uses — the ticket that admits a scan admits these, because they
// answer the same data through a narrower door.
//
// Three things are worth knowing before reading further:
//
//   - The ticket's MAC binds the request body (pkg/ticket.SignRequest
//     hashes it), so the one route here with a body — search — reads it
//     whole BEFORE the gate and hands the same bytes to both the verifier
//     and the decoder, exactly as POST /api/v1/state/{ns} does.
//   - A refusal is 400 when the caller's argument is wrong (a bad kind, a
//     key that is not a number, an index that cannot answer this shape of
//     question), 404 when the namespace declares no such index, 409 when
//     the index is not ready, and 500 only when the store itself failed.
//     An error that came from the disk never reads as the caller's fault.
//   - Every collection answers as an empty JSON array or object, never
//     null, so a caller can iterate the answer without a nil check.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// defaultPostingsLimit is how many positions one page of postings or range
// answers when the caller does not say (RFC-0018 §2).
const defaultPostingsLimit = 10000

// maxSearchBodyBytes bounds a search body. A vector of a few thousand
// float64s plus a filter of positions fits far inside it; anything past it
// is a caller that has lost its way, refused before it is read into memory.
const maxSearchBodyBytes = 4 << 20

// registerIndexRoutes attaches the index read surface and the rows
// endpoint to mux. readMaxRows is the same row cap GET /api/v1/state/{ns}
// clamps its limit to (memberCaps.ReadMaxRows, state_routes.go) — 0
// disables it, exactly as there. reads is the read-rate meter (nil =
// this member does not count reads); postings, range and rows all record
// through it, exactly as state_routes.go's readHandler does. search and
// index-state are NOT counted — RFC-0018 §2 index reads other than these
// three (postings, range, rows) are out of scope for this meter.
func registerIndexRoutes(mux *http.ServeMux, eng *engine.Engine, gate ticketGate, readMaxRows int64, reads *node.ReadMeter) {
	mux.HandleFunc("GET /api/v1/index/{ns}", indexStatesHandler(eng, gate))
	mux.HandleFunc("GET /api/v1/index/{ns}/{name}/postings", postingsHandler(eng, gate, readMaxRows, reads))
	mux.HandleFunc("GET /api/v1/index/{ns}/{name}/range", rangeHandler(eng, gate, readMaxRows, reads))
	mux.HandleFunc("POST /api/v1/index/{ns}/{name}/search", searchHandler(eng, gate, readMaxRows))
	mux.HandleFunc("GET /api/v1/state/{ns}/rows", rowsHandler(eng, gate, readMaxRows, reads))
}

// writeError answers one refusal in the shape every route on this member
// uses: {"error": "<reason>"}. The reason carries what was being done, so
// a caller reading a 500 knows which call failed and on what.
func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// requireReadTicket is the gate for a route whose request carries no body
// — every GET here. See requireReadTicketOverBody for why the body matters.
func requireReadTicket(w http.ResponseWriter, r *http.Request, namespace string, gate ticketGate) bool {
	return requireReadTicketOverBody(w, r, namespace, gate, nil)
}

// requireReadTicketOverBody is the gate every route in this file shares:
// exactly what GET /api/v1/state/{ns} and POST /api/v1/state/{ns} already
// do — the SAME ticketGate value, so the ticket check and D-A9's
// per-tenant origin narrowing arrive here together and an index read from
// a foreign application's origin is refused exactly as a scan is
// (RFC-0019 §15.5, amended; this closes the gap the first build of D-A9
// disclosed). body must be the exact bytes the caller sent, because the
// ticket's MAC is computed over their SHA-256 — handing nil to a request
// that has a body refuses every correctly signed caller. It writes the
// refusal itself; a handler that gets false back is done.
func requireReadTicketOverBody(
	w http.ResponseWriter,
	r *http.Request,
	namespace string,
	gate ticketGate,
	// --
	body []byte) bool {
	return gate.allow(w, r, namespace, ticket.VerbRead, body)
}

// indexStatesHandler answers GET /api/v1/index/{ns}: what the heartbeat
// already reports for this namespace's open indexes, for a caller that
// does not want to wait for one. An empty map, never null, when nothing
// is open.
func indexStatesHandler(eng *engine.Engine, gate ticketGate) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		namespace := r.PathValue("ns")
		if !requireReadTicket(w, r, namespace, gate) {
			return
		}

		states, err := eng.IndexStates(r.Context(), namespace)
		if err != nil {
			writeEngineError(w, fmt.Errorf("index states of %s: %w", namespace, err))
			return
		}

		if states == nil {
			states = map[string]index.State{}
		}

		writeJSON(w, http.StatusOK, states)
	}
}

// postingsHandler answers GET /api/v1/index/{ns}/{name}/postings: every
// position an equality lookup finds, paged. readMaxRows clamps a
// caller-supplied "limit" the same way GET /api/v1/state/{ns} clamps its
// own (a clamp, not an error — the page's own "next" cursor already tells
// a caller there is more). reads records through writePage, once
// the page actually returned is known — never for a refusal above it.
func postingsHandler(eng *engine.Engine, gate ticketGate, readMaxRows int64, reads *node.ReadMeter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		namespace, name := r.PathValue("ns"), r.PathValue("name")
		if !requireReadTicket(w, r, namespace, gate) {
			return
		}

		query := r.URL.Query()
		key, err := parsePostingsKey(query)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}

		after, limit, err := parsePaging(query)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		limit = clampRows(limit, readMaxRows)

		found, release, ok := resolveReadyIndex(r.Context(), w, eng, namespace, name)
		if !ok {
			return
		}

		defer release()
		point, ok := found.(index.PointIndex)
		if !ok {
			writeError(w, http.StatusBadRequest, fmt.Errorf("index %q does not answer a key lookup", name))
			return
		}

		// Paged inside the store's iterator: one page held, whatever the
		// posting list's length (PERF-5). writePage then only shapes the
		// answer — the page is already cut.
		positions, err := point.LookupPage(r.Context(), key, after, int(limit))
		if err != nil {
			writeEngineError(w, fmt.Errorf("lookup on %s.%s: %w", namespace, name, err))
			return
		}

		writePage(w, positions, nil, limit, reads)
	}
}

// rangeHandler answers GET /api/v1/index/{ns}/{name}/range: every
// position whose value lies in [low, high], either bound open when
// absent, paged the same way postings is (see postingsHandler on
// readMaxRows and reads).
func rangeHandler(eng *engine.Engine, gate ticketGate, readMaxRows int64, reads *node.ReadMeter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		namespace, name := r.PathValue("ns"), r.PathValue("name")
		if !requireReadTicket(w, r, namespace, gate) {
			return
		}

		query := r.URL.Query()
		low, high, err := parseRangeBounds(query)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}

		after, limit, err := parsePaging(query)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		limit = clampRows(limit, readMaxRows)

		found, release, ok := resolveReadyIndex(r.Context(), w, eng, namespace, name)
		if !ok {
			return
		}

		defer release()
		ranger, ok := found.(index.RangeIndex)
		if !ok {
			writeError(w, http.StatusBadRequest, fmt.Errorf("index %q does not answer a range", name))
			return
		}

		// A range walks the store in value order and must sort before it
		// answers, so it cannot page inside the iterator; it is CAPPED
		// (IndexMaxRangePostings) and its bytes are charged against the
		// block-load budget BEFORE it runs — the refusal, when there is
		// one, comes before the allocation, and a burst of wide ranges is
		// refused the way a burst of block loads is (PERF-5).
		releaseBytes, err := eng.AcquireReadBytes("index range "+namespace+"."+name, int64(eng.IndexRangeCap())*8)
		if err != nil {
			writeEngineError(w, fmt.Errorf("range on %s.%s: %w", namespace, name, err))
			return
		}

		defer releaseBytes()
		positions, err := ranger.Range(r.Context(), low, high)
		if err != nil {
			writeIndexReadError(w, fmt.Errorf("range on %s.%s: %w", namespace, name, err))
			return
		}

		writePage(w, positions, after, limit, reads)
	}
}

// clampRows bounds limit to cap when cap > 0; cap <= 0 disables the clamp
// (the "0 disables" convention every cap in this package shares).
func clampRows(limit, cap int64) int64 {
	if cap > 0 && limit > cap {
		return cap
	}

	return limit
}

// searchFilter narrows a vector search to a set of positions — typically
// the answer of a prior postings or range call (RFC-0018 §2).
type searchFilter struct {
	Positions []int64 `json:"positions"`
}

// searchRequest is the body of POST /api/v1/index/{ns}/{name}/search
// (RFC-0018 §2). Two fields are optional and a pointer says so:
//
//	Filter absent means every row is a candidate; named but empty means
//	       none of them.
//	Model  absent means the caller states no model, and the index's own
//	       declared model is used — both SDKs send the smaller body
//	       against a single-model index. Named, it must match exactly:
//	       that is the check that keeps one model's vectors out of
//	       another's index, and the RFC's "wrong model" refusal.
type searchRequest struct {
	Model  *string       `json:"model"`
	Vector []float64     `json:"vector"`
	K      int           `json:"k"`
	Filter *searchFilter `json:"filter"`
}

// statedModel answers the model the search claims its vector came from,
// and whether the caller named one at all.
func (request searchRequest) statedModel() (string, bool) {
	if request.Model == nil {
		return "", false
	}

	return *request.Model, true
}

// searchPlan is a search that has passed every check: the index that will
// answer it, and its arguments already narrowed to what the port takes.
type searchPlan struct {
	index  index.VectorIndex
	model  string
	vector []float32
	k      int
	filter []int64
}

// searchHandler answers POST /api/v1/index/{ns}/{name}/search: the k
// nearest rows to a query vector, best first. The body is read before the
// gate because the ticket's MAC binds it. readMaxRows clamps k the same
// way postingsHandler clamps limit — a caller naming an enormous k gets
// the clamp's worth of hits rather than however many the index holds.
func searchHandler(eng *engine.Engine, gate ticketGate, readMaxRows int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		namespace, name := r.PathValue("ns"), r.PathValue("name")
		body, ok := readSearchBody(w, r)
		if !ok {
			return
		}

		if !requireReadTicketOverBody(w, r, namespace, gate, body) {
			return
		}

		plan, release, ok := planSearch(r.Context(), w, eng, namespace, name, body, readMaxRows)
		if !ok {
			return
		}

		defer release()
		hits, err := plan.index.Nearest(r.Context(), plan.model, plan.vector, plan.k, plan.filter)
		if err != nil {
			writeEngineError(w, fmt.Errorf("search on %s.%s: %w", namespace, name, err))
			return
		}

		if hits == nil {
			hits = []index.Hit{}
		}

		writeJSON(w, http.StatusOK, map[string]any{"hits": hits})
	}
}

// planSearch decodes a search body, finds the index it names, and checks
// its arguments against that index's own declaration — or writes the
// refusal and answers ok=false: 400 for a body that will not decode or an
// index that is not a vector index, plus whatever resolveReadyIndex
// refuses (404 unknown, 409 not ready). The returned release must run
// once searchHandler is done calling plan.index.Nearest; ok=false always
// pairs with noopRelease, since every failure path here that took a real
// release calls it itself before returning.
func planSearch(
	ctx context.Context,
	w http.ResponseWriter,
	eng *engine.Engine,
	namespace, name string,
	// --
	body []byte,
	readMaxRows int64) (searchPlan, func(), bool) {
	var request searchRequest
	if err := json.Unmarshal(body, &request); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("body must be {model, vector, k, filter}: %w", err))
		return searchPlan{}, noopRelease, false
	}

	found, release, ok := resolveReadyIndex(ctx, w, eng, namespace, name)
	if !ok {
		return searchPlan{}, noopRelease, false
	}

	nearest, ok := found.(index.VectorIndex)
	if !ok {
		release()
		writeError(w, http.StatusBadRequest, fmt.Errorf("index %q is not a vector index", name))
		return searchPlan{}, noopRelease, false
	}

	vector := toFloat32s(request.Vector)
	if err := validateSearchRequest(found.Definition(), request, vector); err != nil {
		release()
		writeError(w, http.StatusBadRequest, err)
		return searchPlan{}, noopRelease, false
	}

	request.K = int(clampRows(int64(request.K), readMaxRows))

	// The declared model is what Nearest is given: a caller that named one
	// has just been checked against it, and a caller that named none is
	// asking the index on its own terms.
	return searchPlan{
		index:  nearest,
		model:  found.Definition().Model,
		vector: vector,
		k:      request.K,
		filter: request.Filter.sortedPositions(),
	}, release, true
}

// readSearchBody reads a search body whole and bounded, before anything
// looks at it: the ticket MAC binds these exact bytes, so the gate and the
// decoder must work from one copy of them.
func readSearchBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSearchBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("search body: %w", err))
		return nil, false
	}

	return body, true
}

// validateSearchRequest refuses, as the caller's fault, exactly what
// RFC-0018 §2 enumerates: the wrong model, the wrong number of dimensions,
// a k that is not positive. The vector index checks all of this again
// (pkg/index refuses the same things), but it answers one error type for
// both a bad argument and a failed disk read, and only the first of those
// is a 400 — so the argument check happens here, against the index's own
// declaration, and anything left over from Nearest is a 500.
//
// vector is the narrowed query, not the decoded float64s: narrowing is
// where a value too large for a float32 becomes an infinity.
func validateSearchRequest(definition index.Definition, request searchRequest, vector []float32) error {
	if model, stated := request.statedModel(); stated && model != definition.Model {
		return fmt.Errorf("query is from model %q, index %q holds %q", model, definition.Name, definition.Model)
	}

	if len(vector) != definition.Dimensions {
		return fmt.Errorf("query has %d dimensions, index %q has %d", len(vector), definition.Name, definition.Dimensions)
	}

	if request.K <= 0 {
		return fmt.Errorf("k must be positive, got %d", request.K)
	}

	for at, element := range vector {
		if math.IsNaN(float64(element)) || math.IsInf(float64(element), 0) {
			return fmt.Errorf("vector element %d is not a finite number", at)
		}
	}

	return nil
}

// sortedPositions answers the filter the way VectorIndex.Nearest wants it:
// ascending, because Nearest tests membership by binary search. A filter
// that was named but empty answers a non-nil empty slice — it restricts
// the search to nothing, which is not the same as naming no filter at all
// (nil), where every row is a candidate.
func (filter *searchFilter) sortedPositions() []int64 {
	if filter == nil {
		return nil
	}

	sorted := make([]int64, len(filter.Positions))
	copy(sorted, filter.Positions)
	sort.Slice(sorted, func(left, right int) bool { return sorted[left] < sorted[right] })
	return sorted
}

// rowsHandler answers GET /api/v1/state/{ns}/rows: positions to records,
// in the order asked, a position past the head simply missing from the
// answer. Unlike a "limit" (a COUNT of results, which postingsHandler and
// rangeHandler clamp), "positions" names SPECIFIC rows a caller asked for
// by identity — silently dropping some to fit under readMaxRows would
// answer a caller's later positions as "missing" indistinguishably from
// "past the head", so an over-cap request is refused outright instead.
// reads records one request plus the rows actually answered, only
// once eng.Rows has actually succeeded — a refusal above it records nothing.
func rowsHandler(eng *engine.Engine, gate ticketGate, readMaxRows int64, reads *node.ReadMeter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		namespace := r.PathValue("ns")
		if !requireReadTicket(w, r, namespace, gate) {
			return
		}

		positions, err := parsePositionsParam(r.URL.Query().Get("positions"))
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}

		if readMaxRows > 0 && int64(len(positions)) > readMaxRows {
			// Named, like every other refusal this member answers
			// (RFC-0022 §6.3: a client branches on `code`, never on the
			// sentence; `too_many_positions` is that table's row for this
			// route).
			writeCapError(w, http.StatusBadRequest,
				fmt.Sprintf("positions: %d requested, more than the %d-row limit", len(positions), readMaxRows),
				"too_many_positions")
			return
		}

		rows, err := eng.Rows(r.Context(), namespace, positions)
		if err != nil {
			writeEngineError(w, fmt.Errorf("rows of %s: %w", namespace, err))
			return
		}

		if rows == nil {
			rows = []engine.PositionedRecord{}
		}

		reads.Record(len(rows))
		writeJSON(w, http.StatusOK, map[string]any{"rows": rows})
	}
}

// noopRelease is what resolveIndex/resolveReadyIndex/planSearch answer
// whenever ok is false: nothing was acquired from the engine, or a real
// release already ran before the refusal, so there is nothing left for
// the caller to release.
func noopRelease() {}

// resolveIndex answers the namespace's named index and the release the
// caller MUST run once it is done using the answer (a lookup, a range, or
// a search all run AFTER this returns) — see engine.Engine.IndexOf's own
// doc comment for why the release exists at all. Writes the refusal and
// answers ok=false on a failure: 404 when the namespace declares no such
// index (engine.ErrNoIndex), 503 + Retry-After when every opener slot is
// taken (engine.ErrIndexOpenBusy), 500 for anything else that went wrong
// opening it. Every ok=false answer pairs with noopRelease.
func resolveIndex(ctx context.Context, w http.ResponseWriter, eng *engine.Engine, namespace, name string) (index.Index, func(), bool) {
	found, release, err := eng.IndexOf(ctx, namespace, name)
	if errors.Is(err, engine.ErrNoIndex) {
		writeError(w, http.StatusNotFound, err)
		return nil, noopRelease, false
	}

	if err != nil {
		writeIndexOpenError(w, fmt.Errorf("open index %s.%s: %w", namespace, name, err))
		return nil, noopRelease, false
	}

	return found, release, true
}

// writeIndexOpenError answers a failure to open a namespace's index store
// for a read. Every opener slot being taken (engine.ErrIndexOpenBusy,
// PERF-4) is the same transient refusal a write gets — 503 + Retry-After,
// code index_open_busy — so a first-touch lookup during a stampede
// retries like an append does instead of reading a 500.
// Anything else stays the 500 it was.
func writeIndexOpenError(w http.ResponseWriter, err error) {
	if errors.Is(err, engine.ErrInvalidNamespace) {
		writeEngineError(w, err)
		return
	}

	if errors.Is(err, engine.ErrIndexOpenBusy) {
		w.Header().Set("Retry-After", "1")
		writeCapError(w, http.StatusServiceUnavailable,
			"the member is opening other namespaces' index stores; retry shortly", "index_open_busy")
		return
	}

	writeError(w, http.StatusInternalServerError, err)
}

// requireReady refuses with 409 and the index's own state when it is not
// ready, so a caller can tell an empty answer from an index that is
// behind. The body IS the state (the same shape GET /api/v1/index/{ns}
// answers per index), not wrapped in an error envelope.
func requireReady(w http.ResponseWriter, found index.Index) bool {
	state := found.State()
	if state.State == index.StateReady {
		return true
	}

	writeJSON(w, http.StatusConflict, state)
	return false
}

// resolveReadyIndex is resolveIndex followed by requireReady: the common
// prelude postings, range, and search all share once their own arguments
// are parsed. On a not-ready refusal it releases before answering false —
// there is nothing further for the caller to do with this index, so it
// must not hold the namespace's use lock waiting to be told that.
func resolveReadyIndex(ctx context.Context, w http.ResponseWriter, eng *engine.Engine, namespace, name string) (index.Index, func(), bool) {
	found, release, ok := resolveIndex(ctx, w, eng, namespace, name)
	if !ok {
		return nil, noopRelease, false
	}

	if !requireReady(w, found) {
		release()
		return nil, noopRelease, false
	}

	return found, release, true
}

// parsePostingsKey reads the "key" and "kind" a postings lookup takes;
// unlike a range bound, key is required.
func parsePostingsKey(query url.Values) (any, error) {
	raw := query.Get("key")
	if raw == "" {
		return nil, fmt.Errorf("key is required")
	}

	return parseKeyKind(raw, query.Get("kind"))
}

// parseRangeBounds reads "low", "high", and "kind" from the query, either
// bound nil (open) when its value is absent, both open when neither is
// named. kind is checked even when no bound uses it, so a typo in it is
// never quietly answered as the whole index.
func parseRangeBounds(query url.Values) (low, high any, err error) {
	kind := query.Get("kind")
	if err := validateKind(kind); err != nil {
		return nil, nil, err
	}

	if low, err = parseOptionalBound(query.Get("low"), kind); err != nil {
		return nil, nil, err
	}

	high, err = parseOptionalBound(query.Get("high"), kind)
	return low, high, err
}

// validateKind refuses a kind that is not one of the three RFC-0018 §2
// names. An empty kind is "string", the documented default.
func validateKind(kind string) error {
	switch kind {
	case "", "string", "number", "bool":
		return nil
	}

	return fmt.Errorf("kind %q is not string, number, or bool", kind)
}

// parseKeyKind decodes a query-string key using kind ("string" default,
// "number", "bool"), so "007" or "true" resolves to the same kind of Go
// value a record's own column would have carried. A number is a float64
// because the index keys every number as a float64 (pkg/index/encoding.go):
// an int64 column value and this key round the same way.
func parseKeyKind(raw, kind string) (any, error) {
	if err := validateKind(kind); err != nil {
		return nil, err
	}

	switch kind {
	case "number":
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, fmt.Errorf("key %q is not a number", raw)
		}

		return value, nil
	case "bool":
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("key %q is not a bool", raw)
		}

		return value, nil
	}

	return raw, nil
}

// parseOptionalBound is parseKeyKind for a range bound that may be
// entirely absent: an empty query value is an open bound, not an empty
// string key.
func parseOptionalBound(raw, kind string) (any, error) {
	if raw == "" {
		return nil, nil
	}

	return parseKeyKind(raw, kind)
}

// parsePaging reads the two paging arguments a posting list takes: "limit"
// (how many positions at most, default 10,000) and "next" (the cursor, the
// last position of the previous page). Either being present but unreadable
// is a refusal, never a silent fall back to the default — a caller whose
// cursor was ignored would be served the head of the list forever.
func parsePaging(query url.Values) (after *int64, limit int64, err error) {
	if limit, err = parsePageLimit(query); err != nil {
		return nil, 0, err
	}

	after, err = parsePageCursor(query)
	return after, limit, err
}

// parsePageLimit reads "limit": absent is the default, anything present
// must be a positive integer.
func parsePageLimit(query url.Values) (int64, error) {
	raw := query.Get("limit")
	if raw == "" {
		return defaultPostingsLimit, nil
	}

	limit, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("limit %q is not an integer", raw)
	}

	if limit <= 0 {
		return 0, fmt.Errorf("limit must be positive, got %d", limit)
	}

	return limit, nil
}

// parsePageCursor reads "next": absent is no lower bound (the first page),
// anything present must be an integer.
func parsePageCursor(query url.Values) (*int64, error) {
	raw := query.Get("next")
	if raw == "" {
		return nil, nil
	}

	cursor, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("next %q is not an integer", raw)
	}

	return &cursor, nil
}

// writePage answers one page of a posting list (RFC-0018 §2). reads
// records the PAGE actually returned, not the full positions list
// a lookup or range found — that page is what the caller's response body
// carries, and pageOfPositions' own cap is what a "rows returned" count
// means here.
// writeIndexReadError answers an error from an index read. A range that
// matches more positions than one call may hold is the caller's to narrow
// — 400 with code range_too_wide, not a retry — while everything else
// keeps writeEngineError's mapping (the budget's 503s included).
func writeIndexReadError(w http.ResponseWriter, err error) {
	if errors.Is(err, index.ErrRangeTooWide) {
		writeCapError(w, http.StatusBadRequest,
			"the range matches more positions than one call may hold; narrow it or page by value", "range_too_wide")
		return
	}

	writeEngineError(w, err)
}

func writePage(w http.ResponseWriter, positions []int64, after *int64, limit int64, reads *node.ReadMeter) {
	page, next := pageOfPositions(positions, after, limit)
	reads.Record(len(page))
	writeJSON(w, http.StatusOK, map[string]any{"positions": page, "next": next})
}

// pageOfPositions cuts one page out of an ascending posting list: at most
// limit positions strictly greater than after (no lower bound when after
// is nil), and the cursor for the page after it — the last position on
// this page, or nil once the page comes back empty, which is how a caller
// walking the list learns it is exhausted.
//
// The start of the page is found by binary search, and the page is sized
// to what is actually there rather than to limit, so a caller naming an
// enormous limit costs an enormous answer only if the list is that long.
func pageOfPositions(positions []int64, after *int64, limit int64) (page []int64, next *int64) {
	start := 0
	if after != nil {
		start = sort.Search(len(positions), func(i int) bool { return positions[i] > *after })
	}

	end := len(positions)
	if int64(end-start) > limit {
		end = start + int(limit)
	}

	page = append(make([]int64, 0, end-start), positions[start:end]...)
	if len(page) == 0 {
		return page, nil
	}

	last := page[len(page)-1]
	return page, &last
}

// toFloat32s narrows a JSON-decoded vector to what the index ports want.
func toFloat32s(vector []float64) []float32 {
	out := make([]float32, len(vector))
	for at, element := range vector {
		out[at] = float32(element)
	}

	return out
}

// parsePositionsParam decodes "4112,7,913" into positions in the order
// given; Engine.Rows sorts and dedupes internally and answers back in
// this same order. A value that is not a non-negative integer is a bad
// request; an absent parameter asks for no rows, which is not an error.
func parsePositionsParam(raw string) ([]int64, error) {
	if raw == "" {
		return nil, nil
	}

	parts := strings.Split(raw, ",")
	positions := make([]int64, len(parts))
	for at, part := range parts {
		position, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("positions: %q is not an integer", part)
		}

		if position < 0 {
			return nil, fmt.Errorf("positions: %d is negative", position)
		}

		positions[at] = position
	}

	return positions, nil
}
