package buildinfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

func TestStatefsIsEmptyWithoutAStamp(t *testing.T) {
	oldVersion, oldStamp := Version, StatefsVersion
	Version = "v0.7.11"
	StatefsVersion = ""
	t.Cleanup(func() {
		Version = oldVersion
		StatefsVersion = oldStamp
	})

	if got := Statefs(); got != "" {
		t.Fatalf("statefs %q, want empty", got)
	}

	if got := Current(); got.Version != "v0.7.11" || got.Statefs != "" {
		t.Fatalf("current %+v, want version v0.7.11 and an empty statefs", got)
	}

	StatefsVersion = "v0.7.11"
	if got := Statefs(); got != "v0.7.11" {
		t.Fatalf("stamped statefs %q, want v0.7.11", got)
	}
}

func TestStatefsOfAComposedRelease(t *testing.T) {
	composed := &debug.BuildInfo{
		Main: debug.Module{Path: "github.com/example/composition", Version: "v1.4.0"},
		Deps: []*debug.Module{{Path: modulePath, Version: "v0.7.11"}},
	}
	if got := statefsOf(composed, "v1.4.0", ""); got != "v0.7.11" {
		t.Fatalf("composed statefs %q, want v0.7.11", got)
	}

	if got := statefsOf(composed, "v1.4.0", "v0.7.12"); got != "v0.7.12" {
		t.Fatalf("a stamp over a dependency %q, want v0.7.12", got)
	}

	replaced := &debug.BuildInfo{
		Main: debug.Module{Path: "github.com/example/composition"},
		Deps: []*debug.Module{{
			Path:    modulePath,
			Version: "v0.7.10",
			Replace: &debug.Module{Path: modulePath, Version: "v0.7.12"},
		}},
	}
	if got := statefsOf(replaced, "v1.4.0", ""); got != "v0.7.12" {
		t.Fatalf("replaced statefs %q, want v0.7.12", got)
	}

	missing := &debug.BuildInfo{Main: debug.Module{Path: "github.com/example/composition"}}
	if got := statefsOf(missing, "v1.4.0", ""); got != "" {
		t.Fatalf("a build with no statefs module %q, want empty", got)
	}

	own := &debug.BuildInfo{Main: debug.Module{Path: modulePath + "/cluster", Version: "(devel)"}}
	if got := statefsOf(own, "v0.7.11", ""); got != "" {
		t.Fatalf("no stamp %q, want empty", got)
	}

	if got := statefsOf(own, "v1.4.0", "v0.7.11"); got != "v0.7.11" {
		t.Fatalf("a stamp on this repository %q, want v0.7.11", got)
	}

	// The dependency wins over version, including when the main module
	// is this repository.
	child := &debug.BuildInfo{
		Main: debug.Module{Path: modulePath + "/query"},
		Deps: []*debug.Module{{Path: modulePath, Version: "v0.7.11"}},
	}
	if got := statefsOf(child, "v1.4.0", ""); got != "v0.7.11" {
		t.Fatalf("dependency %q, want v0.7.11", got)
	}

	root := &debug.BuildInfo{
		Main: debug.Module{Path: modulePath},
		Deps: []*debug.Module{{Path: modulePath, Version: "v0.7.11"}},
	}
	if got := statefsOf(root, "v1.4.0", ""); got != "v0.7.11" {
		t.Fatalf("dependency of this module %q, want v0.7.11", got)
	}

	// The query module requires statefs and replaces it with this
	// repository. The build information then says "(devel)". That is
	// not a release, so the answer is empty.
	query := &debug.BuildInfo{
		Main: debug.Module{Path: modulePath + "/query", Version: "(devel)"},
		Deps: []*debug.Module{{Path: modulePath, Version: "(devel)"}},
	}
	if got := statefsOf(query, "v0.7.11", ""); got != "" {
		t.Fatalf("query module %q, want empty", got)
	}

	replacedDevel := &debug.BuildInfo{
		Main: debug.Module{Path: modulePath + "/query", Version: "(devel)"},
		Deps: []*debug.Module{{
			Path:    modulePath,
			Version: "v0.2.0",
			Replace: &debug.Module{Path: "../", Version: "(devel)"},
		}},
	}
	if got := statefsOf(replacedDevel, "v0.7.11", ""); got != "" {
		t.Fatalf("a local replace %q, want empty", got)
	}

	unknown := &debug.BuildInfo{
		Main: debug.Module{Path: "github.com/example/composition"},
		Deps: []*debug.Module{{
			Path:    modulePath,
			Version: "v0.2.0",
			Replace: &debug.Module{Path: "../", Version: "(devel)"},
		}},
	}
	if got := statefsOf(unknown, "v1.4.0", ""); got != "" {
		t.Fatalf("a local replace in another module %q, want empty", got)
	}

	if got := statefsOf(nil, "v0.7.11", ""); got != "" {
		t.Fatalf("no build information %q, want empty", got)
	}
}

// TestTwoStampsOnARealBuild builds a binary with both stamps different
// and runs it. version is the composition. statefs is STATEFS_VERSION.
func TestTwoStampsOnARealBuild(t *testing.T) {
	root := moduleRoot(t)
	bin := filepath.Join(t.TempDir(), "stampreport")
	build := exec.Command("go", "build", "-o", bin,
		"-ldflags", "-X github.com/quantumwake/statefs/pkg/buildinfo.Version=v1.4.0 -X github.com/quantumwake/statefs/pkg/buildinfo.StatefsVersion=v0.7.11",
		"./pkg/buildinfo/stampreport")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	out, err := exec.Command(bin).CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	lines := stampLines(out)
	if len(lines) != 2 || lines[0] != "v1.4.0" || lines[1] != "v0.7.11" {
		t.Fatalf("binary answered %q, want version v1.4.0 and statefs v0.7.11", out)
	}
}

// TestNoStampOnARealBuild builds a binary with version set and
// STATEFS_VERSION unset. statefs is empty.
func TestNoStampOnARealBuild(t *testing.T) {
	root := moduleRoot(t)
	bin := filepath.Join(t.TempDir(), "stampreport")
	build := exec.Command("go", "build", "-o", bin,
		"-ldflags", "-X github.com/quantumwake/statefs/pkg/buildinfo.Version=v1.4.0",
		"./pkg/buildinfo/stampreport")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	out, err := exec.Command(bin).CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}

	lines := stampLines(out)
	if len(lines) != 2 || lines[0] != "v1.4.0" || lines[1] != "" {
		t.Fatalf("binary answered %q, want version v1.4.0 and an empty statefs", out)
	}
}

func stampLines(out []byte) []string {
	lines := strings.Split(string(out), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	return lines
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	for {
		body, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil && strings.HasPrefix(string(body), "module github.com/quantumwake/statefs\n") {
			return dir
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("module root not found")
		}

		dir = parent
	}
}
