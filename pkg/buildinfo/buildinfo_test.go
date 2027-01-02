package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestStatefsMatchesTheStampInThisRepository(t *testing.T) {
	old := Version
	Version = "v0.7.11"
	t.Cleanup(func() { Version = old })

	if got := Statefs(); got != "v0.7.11" {
		t.Fatalf("statefs %q, want the stamp v0.7.11", got)
	}

	if got := Current(); got.Version != "v0.7.11" || got.Statefs != "v0.7.11" {
		t.Fatalf("current %+v, want both fields v0.7.11", got)
	}
}

func TestStatefsOfAComposedRelease(t *testing.T) {
	composed := &debug.BuildInfo{
		Main: debug.Module{Path: "github.com/example/composition", Version: "v1.4.0"},
		Deps: []*debug.Module{{Path: modulePath, Version: "v0.7.11"}},
	}
	if got := statefsOf(composed, "v1.4.0"); got != "v0.7.11" {
		t.Fatalf("composed statefs %q, want v0.7.11", got)
	}

	replaced := &debug.BuildInfo{
		Main: debug.Module{Path: "github.com/example/composition"},
		Deps: []*debug.Module{{
			Path:    modulePath,
			Version: "v0.7.10",
			Replace: &debug.Module{Path: modulePath, Version: "v0.7.12"},
		}},
	}
	if got := statefsOf(replaced, "v1.4.0"); got != "v0.7.12" {
		t.Fatalf("replaced statefs %q, want v0.7.12", got)
	}

	missing := &debug.BuildInfo{Main: debug.Module{Path: "github.com/example/composition"}}
	if got := statefsOf(missing, "v1.4.0"); got != "v1.4.0" {
		t.Fatalf("a build with no statefs module %q, want the stamp", got)
	}

	own := &debug.BuildInfo{Main: debug.Module{Path: modulePath + "/cluster", Version: "(devel)"}}
	if got := statefsOf(own, "v0.7.11"); got != "v0.7.11" {
		t.Fatalf("this repository %q, want the stamp", got)
	}

	if got := statefsOf(nil, "v0.7.11"); got != "v0.7.11" {
		t.Fatalf("no build information %q, want the stamp", got)
	}
}
