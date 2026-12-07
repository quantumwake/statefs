package coord

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

func TestBoardFloorSemantics(t *testing.T) {
	b := NewBoard()

	// Empty board → no floor.
	if _, ok := b.Floor(); ok {
		t.Fatal("empty board must have no floor")
	}

	// Registration at start positions holds the floor at the minimum.
	b.Report("ace", 0)
	if f, ok := b.Report("aba", 0); !ok || f != 0 {
		t.Fatalf("want floor 0, got %d ok=%v", f, ok)
	}

	// Floor = min(written).
	b.Report("ace", 100)
	if f, _ := b.Report("aba", 40); f != 40 {
		t.Fatalf("want floor 40 (min), got %d", f)
	}

	// Per-member monotonic: a stale lower mark is ignored.
	if f, _ := b.Report("ace", 90); f != 40 {
		t.Fatalf("stale mark must not regress: want 40, got %d", f)
	}
	if m, _ := b.Mark("ace"); m != 100 {
		t.Fatalf("ace mark regressed: want 100, got %d", m)
	}

	// Evicting the slowest member un-sticks the floor.
	if f, ok := b.Evict("aba"); !ok || f != 100 {
		t.Fatalf("after evict want floor 100, got %d ok=%v", f, ok)
	}
	// Evicting the last member → no floor.
	if _, ok := b.Evict("ace"); ok {
		t.Fatal("empty board after evictions must have no floor")
	}
}

// LEAF RULE: coord must import the standard library ONLY — never the engine
// (duckdb/CGO), never gRPC — so lean consumers (the cluster directory) can
// import it without inheriting heavy dependencies.
func TestCoordImportsStdlibOnly(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue // tests may use stdlib-only too, but the rule guards the package proper
		}
		af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, imp := range af.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			// Stdlib import paths have no domain in the first segment.
			if strings.Contains(strings.SplitN(path, "/", 2)[0], ".") {
				t.Errorf("%s imports non-stdlib %q — coord is a LEAF package", f, path)
			}
		}
	}
}
