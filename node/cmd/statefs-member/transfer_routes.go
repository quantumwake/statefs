package main

// transfer_routes.go — the member side of moving a namespace to another
// group (RFC-0036 §5.2, step 2: move only; a clone import is a later step).
//
// Two admin routes, both behind the cluster token and both for the group
// LEADER only:
//
//	POST /admin/transfer/prepare/{ns}  seal the WAL tail, answer the last row
//	POST /admin/transfer/import/{ns}   copy the sealed blocks from a source
//
// The directory drives them (step 3). Prepare runs on the SOURCE leader after
// the directory has cordoned the namespace; import runs on the TARGET leader
// with the last row that prepare answered. The target group's followers need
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
	Import func(ctx context.Context, source, namespace string, lastRow int64) (int64, error)
}

// newTransferDeps wires the deps to a real member.
func newTransferDeps(member *node.Node, eng *engine.Engine) transferDeps {
	return transferDeps{
		Engine:   eng,
		IsLeader: func() bool { return member.Role() == node.RolePrimary },
		Cordoned: member.Cordoned,
		Import:   member.ImportNamespace,
	}
}

// registerTransferRoutes adds the two routes to mux.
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
	mux.HandleFunc("POST /admin/transfer/import/{ns}", func(w http.ResponseWriter, r *http.Request) {
		if !adminOK(w, r) {
			return
		}

		deps.importNamespace(w, r)
	})
}

// prepare seals the namespace's tail and answers where its history ends.
//
// For a move the directory has already stopped writes (cordon), so the answer
// cannot change. Prepare checks that on this member and refuses if it does
// not hold: a move on a namespace that still takes writes would lose rows.
// A clone needs no cordon; it copies the rows that are sealed at this moment.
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

	head, err := d.Engine.SealTail(r.Context(), ns)
	if err != nil {
		writeEngineError(w, err)
		return
	}

	watermark, err := d.sealedWatermark(r.Context(), ns)
	if err != nil {
		writeEngineError(w, err)
		return
	}

	// After a seal under the write lock the two are equal. If they are not,
	// a sealed block is missing from the list a target can fetch (for
	// example a tiered block this member cannot serve), and a move would
	// lose rows.
	if req.Kind == "move" && head != watermark {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": fmt.Sprintf("the sealed blocks end at row %d but the head is %d; the target could not copy every row", watermark, head)})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"namespace": ns, "kind": req.Kind, "last_row": head, "watermark": watermark,
	})
}

// sealedWatermark is the row after the last row that a sealed block holds,
// as the feed's manifest answers it.
func (d transferDeps) sealedWatermark(ctx context.Context, ns string) (int64, error) {
	blocks, err := d.Engine.SealedBlocks(ctx, ns)
	if err != nil {
		return 0, err
	}

	var watermark int64
	for _, b := range blocks {
		watermark = max(watermark, b.RowEnd+1)
	}

	return watermark, nil
}

// importNamespace copies the namespace from the source leader and answers the
// new head. done is true when the head is the last row prepare answered.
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
		Source  string `json:"source"`
		LastRow *int64 `json:"last_row"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil ||
		!validFeedAddr(req.Source) || req.LastRow == nil || *req.LastRow < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `body must be {"source":"host:port","last_row":N}`})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), transferImportTimeout)
	defer cancel()
	head, err := d.Import(ctx, req.Source, ns, *req.LastRow)
	if errors.Is(err, node.ErrSourceAhead) {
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
		"namespace": ns, "head": head, "last_row": *req.LastRow, "done": head == *req.LastRow,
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
