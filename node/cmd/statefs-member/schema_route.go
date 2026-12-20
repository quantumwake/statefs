// schema_route.go — GET /admin/schema/{ns}: a namespace's columns, for the
// directory's GET /api/v1/cluster/namespaces/{ns}/columns (the home
// portal's add-index dialog and `statefs index add`). It is gated by the
// cluster credential, like POST /admin/indexes/{ns}: the directory asks,
// after its own read wall has passed.
//
// The columns come from the newest sealed block's Parquet footer
// (engine.Schema). A namespace whose rows are all still in the unsealed
// tail has no block yet, so the route reads the newest rows instead and
// names the top-level fields they carry, each with the type a seal would
// give it. The answer says which source it used.
package main

import (
	"net/http"
	"sort"

	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/parquet"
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

	// Each column's type is the one a seal would give it (pkg/parquet's
	// column rule) over every sampled value, not the first value's: a column
	// of 10 and 10.5 is float64, a column of a string and a number is json.
	kinds := map[string]map[string]bool{}
	values := map[string][]types.Record{}
	for _, record := range page.Records {
		for name, value := range record {
			if kinds[name] == nil {
				kinds[name] = map[string]bool{}
			}

			if kind := sampleType(value); kind != "" {
				kinds[name][kind] = true
				values[name] = append(values[name], types.Record{name: value})
			}
		}
	}

	seen := make(map[string]string, len(kinds))
	for name, set := range kinds {
		seen[name] = resolveSampleType(set, values[name])
	}

	columns := make([]schemaColumn, 0, len(seen))
	for name, kind := range seen {
		columns = append(columns, schemaColumn{Name: name, Type: kind})
	}

	sort.Slice(columns, func(i, j int) bool { return columns[i].Name < columns[j].Name })
	return columns, nil
}

// resolveSampleType answers one column's type from the set of its values'
// types: none is "" (only nulls), one is that type, any string is string,
// int64 with float64 is what a seal would store (parquet.DiscoverColumns
// over the values), and any other mix is json.
func resolveSampleType(set map[string]bool, values []types.Record) string {
	switch {
	case len(set) == 0:
		return ""
	case len(set) == 1:
		for kind := range set {
			return kind
		}
	case set[string(types.ColumnTypeString)]:
		return string(types.ColumnTypeString) // any string: a string column
	case len(set) == 2 && set[string(types.ColumnTypeInt64)] && set[string(types.ColumnTypeFloat64)]:
		return string(parquet.DiscoverColumns(values)[0].Type)
	}

	return string(types.ColumnTypeJSON)
}

// sampleType names a read value's type in the schema's own words
// (types.ColumnType). A null answers "" so a later row can name it. A
// structured value (a map, a slice) is json.
func sampleType(value any) string {
	switch value.(type) {
	case nil:
		return ""
	case string:
		return string(types.ColumnTypeString)
	case bool:
		return string(types.ColumnTypeBool)
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return string(types.ColumnTypeInt64)
	case float32, float64:
		return string(types.ColumnTypeFloat64)
	case []float32:
		return string(types.ColumnTypeVector)
	}

	return string(types.ColumnTypeJSON)
}
