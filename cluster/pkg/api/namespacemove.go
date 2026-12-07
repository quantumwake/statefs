// namespacemove.go — RFC-0023: an operator's bulk move of namespaces
// between tenants. Three routes, all gated by authorizeConsole
// (server.go) — the operator console's own credential, and nothing
// else; see that function's doc comment for why
// this is required. A dry run and a real run share ONE planner
// (postgres.Store.MoveNamespaces — see its doc comment for how the two
// stay byte-for-byte in agreement, I-3), plus a reversal by batch id and
// a history list for the console.
package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// maxMoveRequestBytes bounds the move/reverse request body (RFC-0023
// §6.3, item 2): a batch of a few thousand namespace ids and an owners
// map is small; 1 MiB is generous and keeps this route on the same
// bound every other mutating route already uses.
const maxMoveRequestBytes = 1 << 20

// maxMoveNoteLen bounds the free-text operator note a move or reversal
// may carry: there is one shared console
// login rather than per-person identities, so "who/why" is written down
// as a short note on the audit row instead of read off an acting
// identity — never logged beyond its length, since it is free text an
// operator typed.
const maxMoveNoteLen = 200

// consoleActor is the literal moved_by/reversed_by name (and log
// "actor" field) for every namespace move: the console's login is one
// shared operator credential, not individual accounts, so there is no
// per-person name to record.
const consoleActor = "console"

// namespaceMoveRequest is the wire shape of POST .../namespaces/move.
type namespaceMoveRequest struct {
	FromTenant   string            `json:"from_tenant"`
	ToTenant     string            `json:"to_tenant"`
	Namespaces   []string          `json:"namespaces"`
	All          bool              `json:"all"`
	Owners       map[string]string `json:"owners"`
	DefaultOwner string            `json:"default_owner"`
	Grants       string            `json:"grants"`
	// DryRun is a pointer so an ABSENT key is distinguishable from an
	// explicit false — RFC-0023 §6.3: "dry_run MUST default to true. A
	// body that omits it plans and writes nothing."
	DryRun *bool  `json:"dry_run"`
	Note   string `json:"note"`
}

// namespaceMoveReverseRequest is the wire shape of the reverse route's
// (optional) body — a note only; everything else names the batch by id.
type namespaceMoveReverseRequest struct {
	Note string `json:"note"`
}

// handleNamespaceMove: POST /api/v1/cluster/namespaces/move — the dry
// run (default) and the real run, sharing the one planner
// (postgres.Store.MoveNamespaces).
func (s *Server) handleNamespaceMove(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeConsole(w, r) || !s.identityEnabled(w) {
		return
	}

	var req namespaceMoveRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMoveRequestBytes)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if len(req.Note) > maxMoveNoteLen {
		writeError(w, http.StatusBadRequest, "note must be at most 200 characters")
		return
	}

	storeReq, code, msg := moveRequestFromWire(req)
	if code != 0 {
		writeError(w, code, msg)
		return
	}

	plan, err := s.identity.MoveNamespaces(r.Context(), storeReq)
	s.answerMovePlan(w, r, plan, err)
}

// moveRequestFromWire validates the wire request into the store's shape.
// code is 0 on success; otherwise it (and msg) is the response to write.
func moveRequestFromWire(req namespaceMoveRequest) (postgres.NamespaceMoveRequest, int, string) {
	if req.FromTenant == "" || req.ToTenant == "" {
		return postgres.NamespaceMoveRequest{}, http.StatusBadRequest, "from_tenant and to_tenant are required"
	}

	if req.All == (len(req.Namespaces) > 0) {
		return postgres.NamespaceMoveRequest{}, http.StatusBadRequest, "exactly one of namespaces or all must be given"
	}

	if len(req.Namespaces) > postgres.MaxMoveBatch {
		return postgres.NamespaceMoveRequest{}, http.StatusBadRequest, "refuses more than 5,000 namespaces in one call"
	}

	if req.Grants == "" {
		req.Grants = "map"
	}

	if req.Grants != "map" && req.Grants != "drop" {
		return postgres.NamespaceMoveRequest{}, http.StatusBadRequest, `grants must be "map" or "drop"`
	}

	dryRun := true // RFC-0023 §6.3: absent dry_run plans and writes nothing.
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}

	return postgres.NamespaceMoveRequest{
		FromTenant: req.FromTenant, ToTenant: req.ToTenant, Namespaces: req.Namespaces, All: req.All,
		Owners: req.Owners, DefaultOwner: req.DefaultOwner, GrantsMode: req.Grants, DryRun: dryRun,
		MovedBy: consoleActor, Note: req.Note,
	}, 0, ""
}

// answerMovePlan writes a plan's HTTP answer: 200 always for a dry run
// (RFC-0023 §6.3); for a real run, 200 on success or 409 with the plan
// when the batch refused (I-4 — nothing was written); any other error is
// an internal failure. One Info line per EXECUTED batch (never a dry
// run, never a refused one) names the actor, the batch id, the two
// tenants and the counts (RFC-0023 §6.3's logging requirement) — never
// the note, which is free text an operator typed.
func (s *Server) answerMovePlan(w http.ResponseWriter, r *http.Request, plan postgres.NamespaceMovePlan, err error) {
	switch {
	case err == nil:
		if !plan.DryRun {
			s.log.Info("namespace move executed", "actor", consoleActor, "batch_id", plan.BatchID,
				"from_tenant", plan.FromTenant, "to_tenant", plan.ToTenant,
				"namespaces", plan.Totals.Namespaces, "grants_mapped", plan.Totals.GrantsMapped,
				"grants_dropped", plan.Totals.GrantsDropped)
		}

		writeJSON(w, http.StatusOK, plan)
	case errors.Is(err, postgres.ErrNamespaceMoveRefused):
		writeJSON(w, http.StatusConflict, plan)
	case errors.Is(err, postgres.ErrUnknownTenant):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, postgres.ErrTooManyNamespaces):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.writeInternal(w, r, err)
	}
}

// handleNamespaceMoveReverse: POST
// /api/v1/cluster/namespaces/move/{id}/reverse — {id} is the batch id.
// A body is optional; when present it may carry {"note": "..."}.
func (s *Server) handleNamespaceMoveReverse(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeConsole(w, r) || !s.identityEnabled(w) {
		return
	}

	var req namespaceMoveReverseRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMoveRequestBytes)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}

	if len(req.Note) > maxMoveNoteLen {
		writeError(w, http.StatusBadRequest, "note must be at most 200 characters")
		return
	}

	batchID := r.PathValue("id")
	result, err := s.identity.ReverseNamespaceMove(r.Context(), batchID, consoleActor, req.Note)
	switch {
	case err == nil:
		s.log.Info("namespace move reversed", "actor", consoleActor, "batch_id", batchID,
			"namespaces", len(result.Namespaces))
		writeJSON(w, http.StatusOK, result)
	case errors.Is(err, postgres.ErrNamespaceMoveBatchNotFound):
		writeError(w, http.StatusNotFound, "unknown batch")
	case errors.Is(err, postgres.ErrNamespaceMoveReversalRefused):
		writeJSON(w, http.StatusConflict, result)
	default:
		s.writeInternal(w, r, err)
	}
}

// handleNamespaceMoveList: GET /api/v1/cluster/namespaces/moves?limit= —
// the audit history for the console, newest first.
func (s *Server) handleNamespaceMoveList(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeConsole(w, r) || !s.identityEnabled(w) {
		return
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	moves, err := s.identity.ListNamespaceMoves(r.Context(), limit)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if moves == nil {
		moves = []postgres.NamespaceMoveAudit{}
	}

	writeJSON(w, http.StatusOK, map[string]any{"count": len(moves), "moves": moves})
}
