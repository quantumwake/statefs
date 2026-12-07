// schema_route.go — GET /admin/schema/{ns}: a namespace's columns, for the
// directory's GET /api/v1/cluster/namespaces/{ns}/columns (the home
// portal's add-index dialog and `statefs index add`). It is gated by the
// cluster credential, like POST /admin/indexes/{ns}: the directory asks,
// after its own read wall has passed.
//
// The columns come from the newest sealed block's Parquet footer
// (engine.Schema). A namespace whose rows are all still in the unsealed
// tail has no block yet, so the route reads the newest rows instead and
// names the top-level fields they carry, with the type of the first
// non-null value seen. The answer says which source it used.
package main

import (
	"encoding/json"
	"net/http"
	"sort"

	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

// schemaSampleRows is how many of the newest rows a tail-only namespace's
// columns are read from.
const schemaSampleRows = 200

// schemaColumn is one column of the answer.
type schemaColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// registerSchemaRoute attaches GET /admin/schema/{ns} to mux.
func registerSchemaRoute(mux *http.ServeMux, eng *engine.Engine, adminToken string) {
	admin := clustercred.NewStatic(adminToken)
	mux.HandleFunc("GET /admin/schema/{ns}", schemaHandler(eng, admin))
}

func schemaHandler(eng *engine.Engine, admin clustercred.Static) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !admin.Verify(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid cluster token"})
			return
		}

		ns := r.PathValue("ns")
		schema, err := eng.Schema(r.Context(), ns)
		if err != nil {
			writeEngineError(w, err)
			return
		}

		if len(schema.Columns) > 0 {
			columns := make([]schemaColumn, 0, len(schema.Columns))
			for _, column := range schema.Columns {
				columns = append(columns, schemaColumn{Name: column.Name, Type: string(column.Type)})
			}

			writeJSON(w, http.StatusOK, map[string]any{"source": "block", "columns": columns})
			return
		}

		columns, err := sampleColumns(r, eng, ns)
		if err != nil {
			writeEngineError(w, err)
			return
		}

		source := "sample"
		if len(columns) == 0 {
			source = "none"
		}

		writeJSON(w, http.StatusOK, map[string]any{"source": source, "columns": columns})
	}
}

// sampleColumns names the top-level fields of the newest rows, sorted by
// name.
func sampleColumns(r *http.Request, eng *engine.Engine, ns string) ([]schemaColumn, error) {
	head, err := eng.Head(r.Context(), ns)
	if err != nil {
		return nil, err
	}

	page, err := eng.Read(r.Context(), ns, max(0, head-schemaSampleRows), schemaSampleRows)
	if err != nil {
		return nil, err
	}

	seen := map[string]string{}
	for _, record := range page.Records {
		for name, value := range record {
			if seen[name] == "" {
				seen[name] = sampleType(value)
			}
		}
	}

	columns := make([]schemaColumn, 0, len(seen))
	for name, kind := range seen {
		columns = append(columns, schemaColumn{Name: name, Type: kind})
	}

	sort.Slice(columns, func(i, j int) bool { return columns[i].Name < columns[j].Name })
	return columns, nil
}

// sampleType names a decoded value's type in the schema's own words
// (types.ColumnType). A null answers "" so a later row can name it.
func sampleType(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return string(types.ColumnTypeString)
	case bool:
		return string(types.ColumnTypeBool)
	case json.Number:
		if _, err := v.Int64(); err == nil {
			return string(types.ColumnTypeInt64)
		}

		return string(types.ColumnTypeFloat64)
	case int, int32, int64:
		return string(types.ColumnTypeInt64)
	case float32, float64:
		return string(types.ColumnTypeFloat64)
	case []float32:
		return string(types.ColumnTypeVector)
	}

	return string(types.ColumnTypeJSON)
}
