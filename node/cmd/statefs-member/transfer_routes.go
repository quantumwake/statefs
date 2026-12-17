package main

// transfer_routes.go — the member side of moving a namespace to another
// group (RFC-0036 §5.2, step 2: move only; a clone import is a later step).
//
// Three admin routes, all behind the cluster token. Prepare and import are for
// the group LEADER only. Release is for any member and is idempotent:
//
//	POST /admin/transfer/prepare/{ns}  seal the WAL tail, answer the head
//	POST /admin/transfer/import/{ns}   copy the sealed blocks from a source
//	POST /admin/transfer/release/{ns}  lift the freeze and the importing mark
//
// The directory drives them (step 3). Prepare runs on the SOURCE leader after
// the directory has cordoned the namespace; import runs on the TARGET leader
// with the head that prepare answered. The target group's followers need
// nothing here: they get the blocks through their normal bootstrap from their
// own leader.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

// transferImportTimeout bounds one import. It is generous, like the
// switchover's: a large namespace is many block files. The directory's
// client timeout must sit above it.
const transferImportTimeout = 10 * time.Minute

// transferDeps is what the transfer routes need from the member. It is a
// struct of small funcs so a test can drive the routes without a started
// Node.
type transferDeps struct {
	Engine *engine.Engine

	// IsLeader answers whether this member leads its group now.
	IsLeader func() bool

	// Cordoned answers whether writes to the namespace are stopped here.
	Cordoned func(namespace string) bool

	// Import copies the namespace from the source feed address and answers
	// the new head (node.Node.ImportNamespace).
	Import func(ctx context.Context, source, namespace string, head int64) (int64, error)

	// Blocks lists the sealed blocks a target could fetch (Engine.SealedBlocks).
	// A seam, so a test can give a list with a gap.
	Blocks func(ctx context.Context, namespace string) ([]*types.Block, error)
}

// newTransferDeps wires the deps to a real member.
func newTransferDeps(member *node.Node, eng *engine.Engine) transferDeps {
	return transferDeps{
		Engine:   eng,
		IsLeader: func() bool { return member.Role() == node.RolePrimary },
		Cordoned: member.Cordoned,
		Import:   member.ImportNamespace,
		Blocks:   eng.SealedBlocks,
	}
}

// registerTransferRoutes adds the transfer routes (prepare, import, release)
// to mux.
func registerTransferRoutes(mux *http.ServeMux, deps transferDeps, adminToken string) {
	admin := clustercred.NewStatic(adminToken)
	adminOK := func(w http.ResponseWriter, r *http.Request) bool {
		if admin.Verify(r) {
			return true
		}

		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid cluster token"})
		return false
	}

	mux.HandleFunc("POST /admin/transfer/prepare/{ns}", func(w http.ResponseWriter, r *http.Request) {
		if !adminOK(w, r) {
			return
		}

		deps.prepare(w, r)
	})
	// Release: the directory calls it when a transfer is cancelled or fails.
	// Any member, leader or not; idempotent.
	mux.HandleFunc("POST /admin/transfer/release/{ns}", func(w http.ResponseWriter, r *http.Request) {
		if !adminOK(w, r) {
			return
		}

		ns := r.PathValue("ns")
		if err := engine.ValidateNamespace(ns); err != nil {
			writeEngineError(w, err)
			return
		}

		deps.Engine.ReleaseTransfer(ns)
		writeJSON(w, http.StatusOK, map[string]any{"namespace": ns, "frozen": false})
	})
	mux.HandleFunc("POST /admin/transfer/import/{ns}", func(w http.ResponseWriter, r *http.Request) {
		if !adminOK(w, r) {
			return
		}

		deps.importNamespace(w, r)
	})
}

// prepare seals the namespace's tail and answers where its history ends.
//
// For a move the directory has already cordoned the namespace on this
// member; prepare checks that, and refuses if not. The cordon alone does not
// stop a write that passed the member's cordon check just before it and is
// still waiting. So a move also freezes the namespace in the engine, under
// the namespace lock, in the same step as the seal (Engine.SealTail): after
// the answer, no append lands, and head is final. Only the release route
// and a delete lift the freeze, never the cordon. A clone needs no cordon and no freeze; it copies the rows that
// are sealed at this moment.
func (d transferDeps) prepare(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("ns")
	if err := engine.ValidateNamespace(ns); err != nil {
		writeEngineError(w, err)
		return
	}

	if !d.IsLeader() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "not the leader"})
		return
	}

	var req struct {
		Kind string `json:"kind"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil || (req.Kind != "move" && req.Kind != "clone") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `body must be {"kind":"move"|"clone"}`})
		return
	}

	if req.Kind == "move" && !d.Cordoned(ns) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a move needs the namespace cordoned on this member first"})
		return
	}

	head, err := d.Engine.SealTail(r.Context(), ns, req.Kind == "move")
	if err != nil {
		writeEngineError(w, err)
		return
	}

	blocks, err := d.Blocks(r.Context(), ns)
	if err != nil {
		writeEngineError(w, err)
		return
	}

	var watermark int64
	for _, b := range blocks {
		watermark = max(watermark, b.RowEnd+1)
	}

	// After a seal under the write lock the watermark equals the head, and
	// the blocks run from row 0 to it with no gap. If not, a sealed block is
	// missing from the list a target can fetch (for example a tiered block
	// this member cannot serve), and a move would lose rows.
	if req.Kind == "move" && head != watermark {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": fmt.Sprintf("the sealed blocks end at row %d but the head is %d; the target could not copy every row", watermark, head)})
		return
	}

	if err := engine.CheckContiguous(blocks, watermark); err != nil && req.Kind == "move" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"namespace": ns, "kind": req.Kind, "head": head, "watermark": watermark,
	})
}

// importNamespace copies the namespace from the source leader and answers the
// new head. done is true when it is the head that prepare answered.
func (d transferDeps) importNamespace(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("ns")
	if err := engine.ValidateNamespace(ns); err != nil {
		writeEngineError(w, err)
		return
	}

	if !d.IsLeader() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "not the leader"})
		return
	}

	var req struct {
		Source string `json:"source"`
		Head   *int64 `json:"head"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil ||
		!validFeedAddr(req.Source) || req.Head == nil || *req.Head < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `body must be {"source":"host:port","head":N}`})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), transferImportTimeout)
	defer cancel()
	head, err := d.Import(ctx, req.Source, ns, *req.Head)
	if errors.Is(err, node.ErrSourceAhead) || errors.Is(err, node.ErrTargetHoldsOtherData) ||
		errors.Is(err, node.ErrImportRunning) || errors.Is(err, node.ErrSourceBlocksNotContiguous) ||
		errors.Is(err, engine.ErrNamespaceDeleted) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}

	if errors.Is(err, engine.ErrInvalidNamespace) {
		writeEngineError(w, err)
		return
	}

	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"namespace": ns, "head": head, "done": head == *req.Head,
	})
}

// validFeedAddr accepts "host:port" and nothing else: no scheme, no path, a
// numeric port. The address is dialled by this member, so its shape is
// checked before it is used.
func validFeedAddr(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}

	p, err := strconv.Atoi(port)
	return err == nil && p > 0 && p < 65536
}
