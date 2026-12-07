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

// TestValidateNamespaceRefusesWhatCannotBeOnePathComponent pins SR-36's
// rule: a name is exactly one path component under the data root.
func TestValidateNamespaceRefusesWhatCannotBeOnePathComponent(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "a/b", "a\\b", "../escape", "x\x00y", "tab\there", "*", "a?b", "a[b", "a]b", strings.Repeat("a", MaxNamespaceNameBytes+1)} {
		if err := ValidateNamespace(bad); !errors.Is(err, ErrInvalidNamespace) {
			t.Fatalf("ValidateNamespace(%q) = %v, want ErrInvalidNamespace", bad, err)
		}
	}
	for _, ok := range []string{"users", "uuid-1234", "tenant.ns", "a.b.c", "with space", "über", strings.Repeat("a", MaxNamespaceNameBytes)} {
		if err := ValidateNamespace(ok); err != nil {
			t.Fatalf("ValidateNamespace(%q) = %v, want nil", ok, err)
		}
	}
}

// TestAppendRefusesAnEscapingNamespace: the review's reproduction — an
// append to "../escape" used to write outside the data root. Now it is
// refused and nothing appears beside the root.
func TestAppendRefusesAnEscapingNamespace(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(root, "blocks")
	cfg.ManifestPath = filepath.Join(root, "statefs.db")
	e, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()

	_, err = e.Append(ctx, "../escape", []types.Record{{"i": int64(1)}})
	if !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("append to ../escape: err = %v, want ErrInvalidNamespace", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "escape")); !os.IsNotExist(statErr) {
		t.Fatalf("something was created beside the data root: stat err = %v", statErr)
	}

	// Every other entry point refuses the same name the same way.
	if _, err := e.Head(ctx, "../escape"); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("Head: %v", err)
	}
	if err := e.SetIndexes(ctx, "../escape", nil); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("SetIndexes: %v", err)
	}
	if err := e.DeleteNamespace(ctx, "../escape"); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("DeleteNamespace: %v", err)
	}
	if err := e.InstallBlock(ctx, &types.Block{ID: "b", Namespace: "../escape", Path: "../escape/blocks/b.parquet"}, nil); !errors.Is(err, ErrInvalidNamespace) {
		t.Fatalf("InstallBlock: %v", err)
	}
}
