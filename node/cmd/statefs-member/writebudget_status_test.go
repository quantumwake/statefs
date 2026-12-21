package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

// GET /status carries write_budget, so an operator can see how full the
// unsealed-bytes budget is before the first append is refused with
// over_write_budget.
func TestStatusJSONReportsTheWriteBudget(t *testing.T) {
	root := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(root, "blocks")
	cfg.ManifestPath = filepath.Join(root, "statefs.db")
	cfg.WALEnabled = true
	cfg.WriteBudgetBytes = 1 << 20
	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if _, err := eng.Append(context.Background(), "ns", []types.Record{{"text": "one row"}}); err != nil {
		t.Fatal(err)
	}

	handler := apiHandler(newCapsTestMember(t, eng), eng, slog.Default(), "", nil, defaultTestCaps(), admission{counter: &admissionCounter{}}, &node.ReadMeter{}, defaultEventsCaps())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status = %d %s", rec.Code, rec.Body.String())
	}

	var out struct {
		WriteBudget map[string]int64 `json:"write_budget"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}

	held := out.WriteBudget["held_bytes"]
	if out.WriteBudget["limit_bytes"] != 1<<20 || held <= 0 || held > 1<<10 {
		t.Fatalf("write_budget = %v, want the limit 1 MiB and what one row holds", out.WriteBudget)
	}
	for _, key := range []string{"refused_total", "pressure_seals"} {
		if got, ok := out.WriteBudget[key]; !ok || got != 0 {
			t.Fatalf("write_budget.%s = %d (present: %v), want 0", key, got, ok)
		}
	}
}
