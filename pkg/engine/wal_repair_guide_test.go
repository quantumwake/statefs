package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// guideCommands answers the shell blocks of the repair guide, in order.
func guideCommands(t *testing.T) []string {
	t.Helper()
	guide, err := os.ReadFile("../../docs/guides/damaged-wal-file.md")
	if err != nil {
		t.Fatal(err)
	}
	var commands []string
	for _, block := range regexp.MustCompile("(?s)```sh\n(.*?)```").FindAllStringSubmatch(string(guide), -1) {
		commands = append(commands, block[1])
	}

	return commands
}

// TestTheRepairGuide does what docs/guides/damaged-wal-file.md says, with the
// commands that stand there, on a member that runs.
func TestTheRepairGuide(t *testing.T) {
	commands := guideCommands(t)
	if len(commands) != 3 {
		t.Fatalf("the guide has %d command blocks, want 3: find, move, look", len(commands))
	}
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	spoil(t, paths[2], spoilHeader)
	damaged, err := os.ReadFile(paths[2])
	if err != nil {
		t.Fatal(err)
	}
	e, log := openLogged(t, cfg)
	refusesNewRows(t, e, "ns", paths[2], 40)

	work := t.TempDir()
	env := append(os.Environ(), "LOG="+filepath.Join(work, "member.log"), "SAFE="+filepath.Join(work, "damaged"))
	if err := os.WriteFile(filepath.Join(work, "member.log"), log.buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(command string) string {
		t.Helper()
		sh := exec.Command("sh", "-e", "-c", command)
		sh.Env = env
		out, err := sh.CombinedOutput()
		if err != nil {
			t.Fatalf("%s\n%v\n%s", command, err, out)
		}
		return string(out)
	}

	// Find the file: one line, with its path.
	found := regexp.MustCompile(` path=(\S+) `).FindStringSubmatch(run(commands[0]))
	if found == nil || found[1] != paths[2] {
		t.Fatalf("the log line names %v, want %s", found, paths[2])
	}

	// Repair: move it, and see that no later file stands there.
	env = append(env, "FILE="+found[1])
	run(commands[1])
	if left := run(commands[2]); strings.Contains(left, filepath.Base(paths[2])) {
		t.Fatalf("the file is still there:\n%s", left)
	}
	if kept, err := os.ReadFile(filepath.Join(work, "damaged", "ns", filepath.Base(paths[2]))); err != nil || string(kept) != string(damaged) {
		t.Fatalf("the moved file is not the damaged one: %v", err)
	}

	// Check: appends, the log line, the count.
	applyAndRead(t, e, "ns", 40, 1)
	if _, ok := log.line("INFO", "it takes rows again", "namespace=ns"); !ok {
		t.Error("the log does not say that the namespace takes rows again")
	}
	if n := e.DamagedWALFiles(); n != 0 {
		t.Errorf("damaged_wal_files = %d, want 0", n)
	}
}
