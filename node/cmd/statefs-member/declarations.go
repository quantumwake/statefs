// declarations.go — the index declarations surface (P15 §1). The
// directory fans a namespace's declared indexes out to every member of
// its group with POST /admin/indexes/{ns}, gated by the same cluster
// token as the other control-plane pushes in main.go (durability,
// cordon): see adminOK in apiHandler.
//
// The body replaces the declaration wholesale — an empty list drops
// every index, a non-empty one supersedes whatever was declared before.
// There is no merge: the directory always sends the namespace's full,
// current set.

package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/index"
)

// maxDeclarationBodyBytes bounds a declaration body. A namespace with a
// few dozen indexes, vector fields included, fits comfortably inside it;
// anything past it is a caller that has lost its way, refused before it
// is read into memory.
const maxDeclarationBodyBytes = 1 << 16

// registerDeclarationRoutes attaches POST /admin/indexes/{ns} to mux.
func registerDeclarationRoutes(mux *http.ServeMux, eng *engine.Engine, logger *slog.Logger, adminToken string) {
	admin := clustercred.NewStatic(adminToken)
	mux.HandleFunc("POST /admin/indexes/{ns}", declarationsHandler(eng, logger, admin))
}

// declarationsHandler decodes a namespace's index declaration and applies
// it through engine.SetIndexes. SetIndexes opens the new declaration
// before it persists anything, so a refused declaration (an unsupported
// type, a vector index missing its dimensions, a name that collides with
// the engine's own reserved entries — see pkg/engine/index.go SetIndexes
// and pkg/index/index.go validateDefinition) leaves the previous one
// exactly as it was; that refusal answers 400. Only a failure that has
// nothing to do with the declaration itself — the engine shutting down —
// answers 500.
func declarationsHandler(eng *engine.Engine, logger *slog.Logger, admin clustercred.Static) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !admin.Verify(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid cluster token"})
			return
		}

		var body struct {
			Indexes []index.Definition `json:"indexes"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDeclarationBodyBytes)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be {indexes: [...]}"})
			return
		}

		ns := r.PathValue("ns")
		if err := eng.SetIndexes(r.Context(), ns, body.Indexes); err != nil {
			if errors.Is(err, engine.ErrInvalidNamespace) {
				writeEngineError(w, err)
				return
			}

			if errors.Is(err, engine.ErrClosed) {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}

			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		logger.Info("indexes declared", "namespace", ns, "count", len(body.Indexes))
		writeJSON(w, http.StatusOK, map[string]any{"namespace": ns, "indexes": len(body.Indexes)})
	}
}
