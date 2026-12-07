//go:build !windows

package local

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// run executes `local <args>` under a bare root, with stdin.
func run(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("STATEFS_LOCAL_PATH", "")
	t.Setenv("STATEFS_MANIFEST_PATH", "")
	root := &cobra.Command{Use: "statefs", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(NewCmd())
	var out bytes.Buffer
	root.SetArgs(append([]string{"local"}, args...))
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	err := root.Execute()
	return out.String(), err
}

// Help, a bad argument count and a bad number are answered before the
// engine opens: a fresh folder stays empty.
func TestCommandParsedBeforeTheEngineOpens(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"--help"}, {"append", "--help"}, {"read"}, {"read", "ns", "x", "y", "z"}, {"schema"}} {
		_, _ = run(t, "", args...)
		if _, err := os.Stat(DefaultDir); !os.IsNotExist(err) {
			t.Fatalf("local %v touched the disk: %s exists", args, DefaultDir)
		}
	}
}

// With no --data-dir the engine uses ./data, created in a fresh folder
// (the old tool failed there until ./data existed).
func TestDefaultDataDirIsCreated(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if _, err := run(t, `[{"sym":"AAPL","px":191.2},{"sym":"MSFT","px":415.0}]`, "append", "trades"); err != nil {
		t.Fatalf("append: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "data", "statefs.db")); err != nil {
		t.Fatalf("default dir: %v", err)
	}

	out, err := run(t, "", "read", "trades", "0", "10")
	if err != nil || !strings.Contains(out, `"total_rows":2`) || !strings.Contains(out, "MSFT") {
		t.Fatalf("read: %s %v", out, err)
	}
}

// --data-dir names any directory; missing parents are created.
func TestNamedDataDirIsCreated(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b", "c")
	if _, err := run(t, `[{"k":1}]`, "append", "-d", dir, "t"); err != nil {
		t.Fatalf("append: %v", err)
	}

	out, err := run(t, "", "--data-dir", dir, "schema", "t")
	if err != nil || !strings.Contains(out, `"name":"k"`) {
		t.Fatalf("schema: %s %v", out, err)
	}
}

// A directory that cannot be created is refused in plain words, naming it.
func TestUncreatableDataDirIsRefusedPlainly(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := run(t, "", "read", "--data-dir", filepath.Join(file, "data"), "t")
	if err == nil || !strings.Contains(err.Error(), "cannot be created") || !strings.Contains(err.Error(), "--data-dir") {
		t.Fatalf("got %v", err)
	}
}
