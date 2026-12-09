package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// A joining member writes a bootstrapped block where the ENGINE says, never
// where the feed's manifest says: a manifest path of "../../escaped.parquet"
// lands at <ns>/blocks/<id>.parquet and nothing is written outside the root.
func TestInstallBlockChoosesItsOwnPath(t *testing.T) {
	// The engine's root is one level down, so an honoured
	// "../../escaped.parquet" (relative to <root>/blocks/<ns>) would land in
	// the temp dir itself, where the test looks.
	tmp := t.TempDir()
	root := filepath.Join(tmp, "engine")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(root, "blocks")
	cfg.ManifestPath = filepath.Join(root, "statefs.db")
	e, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()

	meta := &types.Block{ID: "0f6d9a2e-1b3c-4d5e-8f90-abcdef123456", Namespace: "ns1", Path: "../../escaped.parquet", RowStart: 0, RowEnd: 0, RowCount: 1}
	if err := e.InstallBlock(ctx, meta, []byte("PAR1")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{tmp, root, cfg.LocalPath} {
		if _, err := os.Stat(filepath.Join(dir, "escaped.parquet")); !os.IsNotExist(err) {
			t.Fatalf("the feed's path was written under %s: stat err = %v", dir, err)
		}
	}
	if _, err := os.Stat(filepath.Join(tmp, "escaped.parquet")); !os.IsNotExist(err) {
		t.Fatalf("the feed's path was written: stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.LocalPath, "ns1", "blocks", meta.ID+".parquet")); err != nil {
		t.Fatalf("the engine's own path was not written: %v", err)
	}
	if meta.Path != "ns1/blocks/"+meta.ID+".parquet" {
		t.Fatalf("manifest path %q", meta.Path)
	}

	for _, bad := range []string{"", "../x", "a/b", "x.parquet", "with space", strings.Repeat("a", 65)} {
		err := e.InstallBlock(ctx, &types.Block{ID: bad, Namespace: "ns1"}, []byte("PAR1"))
		if !errors.Is(err, ErrInvalidBlockID) {
			t.Errorf("id %q: err = %v, want ErrInvalidBlockID", bad, err)
		}
	}

	longest := strings.Repeat("a", 64)
	if err := e.InstallBlock(ctx, &types.Block{ID: longest, Namespace: "ns1", RowCount: 1}, []byte("PAR1")); err != nil {
		t.Fatalf("a 64-byte id was refused: %v", err)
	}
}
