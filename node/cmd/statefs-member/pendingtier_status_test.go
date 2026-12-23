package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/engine"
)

// GET /status carries pending_tier_deletes, the engine's count of failed
// S3 deletes still owed a retry (RFC-0029 C3 step 8), so the console and
// an operator can see an S3 outage's backlog. A seeded file is a restart
// with one entry owed.
func TestStatusJSONReportsPendingTierDeletes(t *testing.T) {
	root := t.TempDir()
	list := filepath.Join(root, "pending-tier-deletes")
	if err := os.WriteFile(list, []byte(`{"ns":"gone","path":"gone/blocks/a.parquet","gen":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(root, "blocks")
	cfg.ManifestPath = filepath.Join(root, "statefs.db")
	cfg.PendingTierDeletesPath = list
	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	handler := apiHandler(newCapsTestMember(t, eng), eng, slog.Default(), "", nil, defaultTestCaps(), admission{counter: &admissionCounter{}}, &node.ReadMeter{}, defaultEventsCaps())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status = %d %s", rec.Code, rec.Body.String())
	}

	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}

	if got, ok := out["pending_tier_deletes"].(float64); !ok || got != 1 {
		t.Fatalf("pending_tier_deletes = %v, want 1", out["pending_tier_deletes"])
	}

	// The counts of namespaces whose blocks lack rows, or have them two times.
	faults, _ := out["row_faults"].(map[string]any)
	for _, name := range []string{"namespaces_missing_rows", "namespaces_doubled_rows", "namespaces_displaced_rows"} {
		if got, ok := faults[name].(float64); !ok || got != 0 {
			t.Fatalf("row_faults = %v, want %s 0", out["row_faults"], name)
		}
	}
}
