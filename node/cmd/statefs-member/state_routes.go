// state_routes.go — GET/POST /api/v1/state/{ns}, the member's core
// read/append surface, plus the request caps that bound what a single call
// may make the member allocate.
//
// 2026-09-18 incident: a client polling a one-row read once a second drove
// a member from 34% to 100% of its 2 GiB memory limit in 50 seconds,
// because nothing bounded a read's or an append's cost to the request —
// readBlockData loaded a namespace's entire 117 MB sealed block per call.
// The rule is to REFUSE, never queue: a request over a cap
// answers a fast, cheap HTTP error instead of growing memory or blocking a
// goroutine. These are FIXED member-wide limits (identical on every member,
// env with defaults); a future per-namespace limit is out of scope.
//
// Extracted out of apiHandler (where these two routes used to be declared
// inline) so the caps can be exercised directly against a bare mux, the
// same way registerIndexRoutes/registerDeclarationRoutes already are — see
// index_routes_test.go and declarations_test.go for why a full replicated
// *node.Node is a heavier rig than a handler test needs; a Node built with
// node.New but never Started is cheap and sufficient here because both
// cap refusals below fire BEFORE the append route ever asks the door
// anything (cordon and the ticket gate are the only member/gate state
// either route touches, and Cordoned reads a sync.Map whose zero value is
// exactly "not cordoned").

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/node/door"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// memberCaps bounds one member's read/append requests. Every field is an
// env-configurable default (see main.go's envInt64/envInt) and never a
// production values change — deploy/charts/statefs-group's values.yaml
// renders the corresponding env vars only when an operator sets them,
// leaving the member's own defaults (below) in force otherwise.
type memberCaps struct {
	// ReadMaxRows clamps a state read's limit (READ_MAX_ROWS). The Go and
	// Python clients page at 4096 rows today, so the default must not
	// shrink their pages: a clamp is not an error (the API already pages
	// via HasMore/NextOffset), it just answers fewer rows with
	// HasMore: true. 0 disables the clamp.
	ReadMaxRows int64
	// ReadMaxBytes (READ_MAX_BYTES) stops a read from adding further rows
	// once the records gathered so far are ESTIMATED (engine.ReadOptions,
	// not JSON-encoded) to exceed it, always returning at least one row.
	// 0 disables the budget.
	ReadMaxBytes int64
	// AppendMaxBytes (APPEND_MAX_BYTES) is the append body's byte cap,
	// enforced by http.MaxBytesReader; exceeding it answers 413, not the
	// generic 400 "body read failed" the pre-cap code answered.
	AppendMaxBytes int64
	// AppendMaxRows (APPEND_MAX_ROWS) is the append body's row-count cap,
	// checked AFTER the ticket gate and AFTER JSON decoding — the
	// ticket's MAC binds the raw body bytes, so the gate must run over
	// them before anything decodes, and the row count is only knowable
	// once decoded. 0 disables the cap.
	AppendMaxRows int
	// AppendMaxRowBytes (APPEND_MAX_ROW_BYTES, RFC-0022 D-M9) caps a SINGLE
	// record's JSON-encoded size within the body; the first record over it
	// answers 413 "row_too_large" naming that record's index, before any
	// record is unmarshaled into a types.Record or appended. Checked
	// alongside AppendMaxRows, after the ticket gate. 0 disables the cap.
	AppendMaxRowBytes int64
}

// Defaults for memberCaps' fields — see main.go's env wiring.
const (
	readMaxRowsDefault       = 4096
	readMaxBytesDefault      = 8 << 20
	appendMaxBytesDefault    = 8 << 20
	appendMaxRowsDefault     = 10000
	appendMaxRowBytesDefault = 1 << 20
)

// registerStateRoutes attaches GET and POST /api/v1/state/{ns} to mux.
// reads is the read-rate meter (nil = this member does not count
// reads); main.go builds one and hands it both to node.Config and here, so
// the heartbeat and this route record off the SAME counters.
func registerStateRoutes(mux *http.ServeMux, member *node.Node, eng *engine.Engine, gate ticketGate, caps memberCaps, reads *node.ReadMeter) {
	mux.HandleFunc("POST /api/v1/state/{ns}", appendHandler(member, gate, caps))
	mux.HandleFunc("GET /api/v1/state/{ns}", readHandler(eng, gate, caps, reads))
}

// appendHandler answers POST /api/v1/state/{ns}: the door decides whether
// this member may accept the append; a refusal becomes an honest HTTP
// answer. Cordon and the durability floor are node.Node state (RFC-0018
// §10); the ticket's MAC binds the exact body, so the body is read whole —
// bounded by caps.AppendMaxBytes — before the ticket check, and decoded
// from the same bytes after it. The row-count cap (AppendMaxRows) and the
// per-row byte cap (AppendMaxRowBytes, RFC-0022 D-M9) both run after that,
// against the decoded []json.RawMessage — before any record becomes a
// types.Record or reaches the engine.
func appendHandler(member *node.Node, gate ticketGate, caps memberCaps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		namespace := r.PathValue("ns")
		records, payload, ok := prepareAppend(w, r, member, gate, caps, namespace)
		if !ok {
			return
		}

		identity, tenant := budgetIdentity(payload)
		ctx := engine.WithWriteHolder(r.Context(), identity, tenant)

		// Effective durability = max(namespace floor, per-call header).
		wantSync := member.SyncFloor(namespace) || strings.EqualFold(r.Header.Get("X-Durability"), "sync")

		var (
			result *types.AppendResult
			err    error
		)
		if wantSync {
			result, err = member.AppendDurable(ctx, namespace, records)
			if errors.Is(err, node.ErrDurabilityTimeout) {
				// Honest: rows are leader-durable and replicating, but the
				// quorum did not confirm in time. 202 tells the caller
				// exactly that — never a silent downgrade to a 200.
				writeJSON(w, http.StatusAccepted, map[string]any{
					"error": err.Error(), "result": result, "durability": "leader-only",
				})
				return
			}
		} else {
			result, err = member.Append(ctx, namespace, records)
		}
		if err == nil {
			writeJSON(w, http.StatusOK, result)
			return
		}

		writeAppendError(w, r, err)
	}
}

// prepareAppend is everything before the engine sees an append: the body
// read whole under its byte cap, the ticket verified over those bytes, the
// cordon checked, the records decoded, held to the row caps and to the kinds that the ticket
// allows (RFC-0035), and the writer stamp set from the verified ticket
// (SR-45). It writes its own refusal; false means the handler is done.
func prepareAppend(w http.ResponseWriter, r *http.Request, member *node.Node, gate ticketGate, caps memberCaps, namespace string) ([]types.Record, ticket.Payload, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, caps.AppendMaxBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeCapError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("append body exceeds the %d-byte limit", caps.AppendMaxBytes), "append_too_large")
			return nil, ticket.Payload{}, false
		}

		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body read failed"})
		return nil, ticket.Payload{}, false
	}

	payload, ok := gate.allowWithTicket(w, r, namespace, ticket.VerbWrite, body)
	if !ok {
		return nil, ticket.Payload{}, false
	}

	// After the ticket, not before: a member of the group that a namespace
	// left can still hold the cordon of the move, and its answer must be
	// "wrong group" (RFC-0036). Nor does a caller with no ticket learn that
	// a namespace is cordoned.
	if member.Cordoned(namespace) {
		writeJSON(w, http.StatusLocked, map[string]string{"error": "namespace is cordoned (writes frozen)"})
		return nil, ticket.Payload{}, false
	}

	// Decode into []json.RawMessage first (RFC-0022 D-M9): this measures
	// each record's JSON-encoded size straight off the body's own bytes
	// — no re-encoding, no risk of the measured size drifting from what
	// the client actually sent — before a single record is unmarshaled
	// into a types.Record. A non-array body answers the same "bad_body"
	// this route has always answered.
	var raw []json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		// RFC-0022 §6.3: 400 with code "bad_body". The sentence is the
		// same one this route has always answered; the code is what a
		// client branches on, and it is what tells a malformed body
		// apart from a body that was merely too large (413 above).
		writeCapError(w, http.StatusBadRequest, "body must be a JSON array of records", "bad_body")
		return nil, ticket.Payload{}, false
	}

	if caps.AppendMaxRows > 0 && len(raw) > caps.AppendMaxRows {
		writeCapError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("append has %d records, more than the %d-row limit", len(raw), caps.AppendMaxRows),
			"append_too_many_rows")
		return nil, ticket.Payload{}, false
	}

	if caps.AppendMaxRowBytes > 0 {
		for i, r := range raw {
			if int64(len(r)) > caps.AppendMaxRowBytes {
				writeCapError(w, http.StatusRequestEntityTooLarge,
					fmt.Sprintf("record %d is %d bytes, more than the %d-byte row limit", i, len(r), caps.AppendMaxRowBytes),
					"row_too_large")
				return nil, ticket.Payload{}, false
			}
		}
	}

	// types.DecodeRecords keeps every number exact: an integer is an
	// int64, so one beyond 2^53 is not rounded to a float64. A number with
	// no exact int64 or float64 form is refused, not rounded (400
	// bad_number). It decodes the same bytes the caps above measured.
	records, index, err := types.DecodeRecords(body, len(raw))
	if errors.Is(err, types.ErrNumberOutOfRange) {
		writeCapError(w, http.StatusBadRequest,
			fmt.Sprintf("record %d: %v; send it as a string", index, err), "bad_number")
		return nil, ticket.Payload{}, false
	}

	if err != nil {
		writeCapError(w, http.StatusBadRequest, "body must be a JSON array of records", "bad_body")
		return nil, ticket.Payload{}, false
	}

	// The allowed kinds (RFC-0035, kinds.go): one refused row refuses the
	// full append, so nothing reaches the engine.
	if refusal := refuseKinds(records, payload); refusal != nil {
		writeKindRefusal(w, refusal)
		return nil, ticket.Payload{}, false
	}

	// The writer stamp (SR-45, stamp.go): the member, not the client,
	// says who wrote each row.
	stampWriter(records, payload)

	return records, payload, true
}

// writeAppendError answers an error from member.Append/AppendDurable: the
// write budget refusal (RFC-0022 D-M8), a door refusal (redirect to the
// leader, or leader-unknown re-resolve), or the generic 500 every other
// error keeps. Split out of appendHandler so the write-budget mapping can
// be exercised directly (state_routes_test.go) without a *node.Node whose
// door has actually settled leadership — every other case here already
// needs one, but this one error can be constructed and passed in bare.
func writeAppendError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, engine.ErrInvalidNamespace) {
		writeCapError(w, http.StatusBadRequest,
			"the namespace name is not valid: one path component, no separators or control characters, not . or ..", "invalid_namespace")
		return
	}

	if errors.Is(err, engine.ErrNamespaceFrozen) {
		// A transfer froze the namespace after this write passed the
		// cordon check: the same answer a cordoned write gets.
		writeJSON(w, http.StatusLocked, map[string]string{"error": "namespace is cordoned (writes frozen)"})
		return
	}

	if errors.Is(err, engine.ErrWALDamaged) {
		// Not transient, and nothing the client can do. The path in the
		// error is for the operator: the member logs it at its start.
		writeCapError(w, http.StatusInternalServerError,
			"the namespace takes no new rows: one of its files on the member is damaged, and an operator must repair it", "wal_damaged")
		return
	}

	if errors.Is(err, engine.ErrIndexOpenBusy) {
		// Transient: every index-store opener slot is taken by other
		// namespaces' first touches (PERF-4). Refused, never queued — the
		// same fixed-sentence + Retry-After contract as the budgets, so a
		// client branches on "code" the same way.
		w.Header().Set("Retry-After", "1")
		writeCapError(w, http.StatusServiceUnavailable,
			"the member is opening other namespaces' index stores; retry shortly", "index_open_busy")
		return
	}

	if errors.Is(err, engine.ErrOverWriteBudget) {
		// Transient: retrying once enough unsealed segments seal and
		// retire can succeed. Same fixed-sentence + Retry-After contract
		// as over_memory_budget (writeEngineError below), so a client
		// branches on "code" the same way for both.
		w.Header().Set("Retry-After", "1")
		writeCapError(w, http.StatusServiceUnavailable,
			"the member's write memory budget is in use; retry shortly", "over_write_budget")
		return
	}

	var refusal *node.RefusalError
	if errors.As(err, &refusal) {
		if t := refusal.Refusal.Target; t != nil && refusal.Refusal.Kind == door.KindRedirect {
			// The door knows who leads: send the client there.
			w.Header().Set("Location", t.BaseURL+r.URL.Path)
			writeJSON(w, http.StatusTemporaryRedirect, map[string]any{
				"error": "not the leader", "leader": t.Instance, "leader_url": t.BaseURL, "term": t.Term,
			})
			return
		}

		// Leader unknown (self-fenced / young follower): re-resolve.
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "leader unknown — re-resolve via the directory and retry",
		})
		return
	}

	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

// readHandler answers GET /api/v1/state/{ns}: any member serves reads at
// its own head, bounded by caps.ReadMaxRows (a clamp, not an error — the
// API already pages via HasMore/NextOffset) and caps.ReadMaxBytes (an
// estimated response-size budget; see engine.ReadOptions). reads
// records one request plus the rows actually returned on every SUCCESSFUL
// answer — a limit=0 head probe (TestReadHandlerLimitZeroKeepsTotalRowsContract)
// still counts as one request, with zero rows: it reached the engine and
// got an honest answer, just not any rows. A refused/errored read (gate
// refusal, writeEngineError below) records nothing.
func readHandler(eng *engine.Engine, gate ticketGate, caps memberCaps, reads *node.ReadMeter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		namespace := r.PathValue("ns")
		if !gate.allow(w, r, namespace, ticket.VerbRead, nil) {
			return
		}

		offset := queryInt(r, "offset", 0)
		limit := queryInt(r, "limit", 1000)
		if caps.ReadMaxRows > 0 && limit > caps.ReadMaxRows {
			limit = caps.ReadMaxRows
		}

		result, err := eng.ReadWithOptions(r.Context(), namespace, offset, limit, engine.ReadOptions{MaxBytes: caps.ReadMaxBytes})
		if err != nil {
			writeEngineError(w, err)
			return
		}

		reads.Record(len(result.Records))
		writeJSON(w, http.StatusOK, result)
	}
}

// writeCapError answers one of the new request-cap or budget refusals in
// the shape every route on this member otherwise uses ({"error": "..."}),
// with an added "code" field a client can match on without parsing the
// sentence — client.IsTooLarge/IsOverBudget/IsNotServable (client/named.go)
// read exactly this.
func writeCapError(w http.ResponseWriter, status int, message, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message, "code": code})
}

// writeEngineError answers an error from a call that reads block data
// through the engine (Read, Rows, Schema, ...). The two block-load budget
// refusals (pkg/engine's ErrOverMemoryBudget/ErrBlockExceedsBudget) get
// their own status/code/header per the 2026-09-18 incident's contract;
// everything else keeps the generic 500 + err.Error() body every route on
// this member already answers. Every route that can surface these two
// errors funnels through here so neither can slip into a bare 500.
func writeEngineError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, engine.ErrInvalidNamespace):
		// The caller's name, not the member's state (SR-36): a 400 that
		// says what a name may be, and no Retry-After.
		writeCapError(w, http.StatusBadRequest,
			"the namespace name is not valid: one path component, no separators or control characters, not . or ..", "invalid_namespace")
		return
	case errors.Is(err, engine.ErrOverMemoryBudget):
		// Transient: retrying shortly, once another in-flight load has
		// released, can succeed — Retry-After says so honestly rather
		// than leaving the caller to guess a backoff.
		//
		// The engine's own message is NOT echoed: it names the block and
		// the bytes it wanted, and RFC-0022 I-4 requires a refusal to
		// disclose nothing about the member's internal state — this one is
		// caused by OTHER callers' traffic, so saying anything quantitative
		// is a reading on them. A fixed sentence also keeps the body small
		// enough that a client reading a bounded prefix of it still finds
		// the code.
		w.Header().Set("Retry-After", "1")
		writeCapError(w, http.StatusServiceUnavailable,
			"the member's block-load memory budget is in use; retry shortly", "over_memory_budget")
	case errors.Is(err, engine.ErrRowsUnavailable):
		w.Header().Set("Retry-After", "1")
		writeCapError(w, http.StatusServiceUnavailable,
			"the namespace counts rows at this offset that cannot be served right now", "rows_unavailable")
	case errors.Is(err, engine.ErrBlockExceedsBudget):
		// Not retryable: this block's own size exceeds the whole budget,
		// so no amount of waiting changes the answer on this member. Same
		// fixed-sentence reasoning as above.
		writeCapError(w, http.StatusInsufficientStorage,
			"a block this read needs is larger than the member's whole block-load memory budget",
			"block_exceeds_budget")
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}
