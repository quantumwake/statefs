package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/wal"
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

// runGuide runs one command block of the guide and answers what it says.
func runGuide(t *testing.T, command string, set ...string) string {
	t.Helper()
	sh := exec.Command("sh", "-e", "-c", command)
	sh.Env = append(os.Environ(), set...)
	out, err := sh.CombinedOutput()
	if err != nil {
		t.Fatalf("%s\n%v\n%s", command, err, out)
	}

	return string(out)
}

// TestTheRepairGuide does what docs/guides/damaged-wal-file.md says, with the
// commands that stand there, on a member that runs.
func TestTheRepairGuide(t *testing.T) {
	commands := guideCommands(t)
	if len(commands) != 3 {
		t.Fatalf("the guide has %d command blocks, want 3: find, look, move", len(commands))
	}
	find, look, move := commands[0], commands[1], commands[2]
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
	safe := filepath.Join(work, "damaged")
	logFile := filepath.Join(work, "member.log")
	if err := os.WriteFile(logFile, log.buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	// Find the file: one line, with its path. No later file stands there.
	found := regexp.MustCompile(` path=(\S+) `).FindStringSubmatch(runGuide(t, find, "LOG="+logFile))
	if found == nil || found[1] != paths[2] {
		t.Fatalf("the log line names %v, want %s", found, paths[2])
	}
	names := strings.Fields(runGuide(t, look, "FILE="+found[1]))
	name := filepath.Base(paths[2])
	if len(names) == 0 || names[len(names)-1] != name {
		t.Fatalf("the files are %v, want the damaged one to be the last", names)
	}

	// A file with that name is in the way, and the commands say so.
	taken := filepath.Join(work, "taken")
	if err := os.MkdirAll(filepath.Join(taken, "ns"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taken, "ns", name), []byte("older"), 0o600); err != nil {
		t.Fatal(err)
	}
	if said := runGuide(t, move, "FILE="+found[1], "SAFE="+taken); !strings.Contains(said, "STOP") {
		t.Fatalf("nothing moved, and the commands say %q", said)
	}

	if said := runGuide(t, move, "FILE="+found[1], "SAFE="+safe); !strings.Contains(said, "the file is gone") {
		t.Fatalf("the commands say %q", said)
	}
	if kept, err := os.ReadFile(filepath.Join(safe, "ns", name)); err != nil || string(kept) != string(damaged) {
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

// TestTheRepairGuideOnAFollower: files with a higher number stand behind the
// damaged one. The guide moves those first, restarts, and then moves the
// damaged one. The follower then takes the rows from the first lost one on,
// and each file is still there to read.
func TestTheRepairGuideOnAFollower(t *testing.T) {
	move := guideCommands(t)[2]
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	spoil(t, paths[1], spoilHeader)
	e, _ := openLogged(t, cfg)
	refusesNewRows(t, e, "ns", paths[1], 60)

	safe := filepath.Join(t.TempDir(), "damaged")
	runGuide(t, move, "FILE="+paths[2], "SAFE="+safe)
	refusesNewRows(t, e, "ns", paths[1], 60)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e2, _ := openLogged(t, cfg)
	if rows := readFrom(t, e2, "ns", 0); len(rows) != 20 {
		t.Fatalf("%d rows after the restart, want the 20 in front of the damage", len(rows))
	}
	runGuide(t, move, "FILE="+paths[1], "SAFE="+safe)
	applyAndRead(t, e2, "ns", 20, 45)
	if later, err := wal.Replay(filepath.Join(safe, "ns", filepath.Base(paths[2]))); err != nil || len(later.Records) != 20 {
		t.Fatalf("the later file in the safe place replays %+v, %v, want its 20 rows", later, err)
	}
}
