package node

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/engine"
)

// RFC-0029 C3 step 8: Status carries the engine's count of failed S3
// deletes still waiting for a retry. The engine reads the list from its
// file at start, so a seeded file is a restart with one entry owed.
func TestStatusReportsPendingTierDeletes(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "pending-tier-deletes")
	if err := os.WriteFile(list, []byte(`{"ns":"gone","path":"gone/blocks/a.parquet","gen":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.PendingTierDeletesPath = list
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	eng, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = eng.Close() })
	member, err := New(Config{
		GroupID: "group", InstanceID: "instance", BaseURL: "http://127.0.0.1:1",
		Engine: eng, Directory: directory.New("http://127.0.0.1:1", "", nil), Logger: quiet,
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := member.Status().PendingTierDeletes; got != 1 {
		t.Fatalf("Status.PendingTierDeletes = %d, want 1", got)
	}
}
