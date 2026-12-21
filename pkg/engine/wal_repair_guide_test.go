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

// guideBlock is one shell block of the repair guide, and the heading it is under.
type guideBlock struct {
	heading, command string
}

// guideBlocks answers the shell blocks of the repair guide, in order.
func guideBlocks(t *testing.T) []guideBlock {
	t.Helper()
	guide, err := os.ReadFile("../../docs/guides/damaged-wal-file.md")
	if err != nil {
		t.Fatal(err)
	}
	var blocks []guideBlock
	heading := ""
	for _, part := range regexp.MustCompile("(?ms)^```sh\n(.*?)^```|^##+ ([^\n]*)").FindAllStringSubmatch(string(guide), -1) {
		if part[2] != "" {
			heading = part[2]
			continue
		}
		blocks = append(blocks, guideBlock{heading: heading, command: part[1]})
	}

	return blocks
}

// guideCommands answers the blocks under the heading that starts with start,
// and fails if there are not want of them.
func guideCommands(t *testing.T, start string, want int) []string {
	t.Helper()
	var commands []string
	for _, block := range guideBlocks(t) {
		if strings.HasPrefix(block.heading, start) {
			commands = append(commands, block.command)
		}
	}
	if len(commands) != want {
		t.Fatalf("%q has %d command blocks, want %d", start, len(commands), want)
	}

	return commands
}

// TestTheGuideMovesFilesOnlyUnderACase: an operator who reads from the top
// meets no command that changes a file before the case is known.
func TestTheGuideMovesFilesOnlyUnderACase(t *testing.T) {
	reads := regexp.MustCompile(`^(grep|ls) [^;&|>]*\n$`)
	cases := map[string]int{}
	for _, block := range guideBlocks(t) {
		if strings.HasPrefix(block.heading, "Case ") {
			cases[block.heading[:6]]++
			continue
		}
		if !reads.MatchString(block.command) {
			t.Errorf("under %q, before a case, stands a command that can change files:\n%s", block.heading, block.command)
		}
	}
	if len(cases) != 3 || cases["Case A"] != 1 || cases["Case B"] != 1 || cases["Case C"] != 2 {
		t.Errorf("the blocks of the cases are %v, want one for A, one for B and two for C", cases)
	}
}

// TestTheGuideStopsAnOperatorWithTheWrongCase: the damaged file must not go
// away while files behind it stand there, or a follower goes on behind a gap.
// The commands of case A and the last ones of case C say STOP, and the
// namespace refuses rows as before.
func TestTheGuideStopsAnOperatorWithTheWrongCase(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	spoil(t, paths[1], spoilHeader)
	e, _ := openLogged(t, cfg)

	safe := filepath.Join(t.TempDir(), "damaged")
	later, last := guideCommands(t, "Case C", 2)[0], guideCommands(t, "Case C", 2)[1]
	for _, move := range []string{guideCommands(t, "Case A", 1)[0], last} {
		if said := runGuide(t, move, "FILE="+paths[1], "SAFE="+safe); !strings.Contains(said, "STOP") {
			t.Errorf("a later file stands there, and the commands say %q", said)
		}
		refusesNewRows(t, e, "ns", paths[1], 60)
	}

	// A wrong FILE moves nothing.
	if said := runGuide(t, later, "FILE="+paths[1]+"x", "SAFE="+safe); !strings.Contains(said, "STOP") {
		t.Errorf("FILE is wrong, and the commands say %q", said)
	}
	// A file that the safe place has already stays, and the commands say so.
	if err := os.MkdirAll(filepath.Join(safe, "ns"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(safe, "ns", filepath.Base(paths[2])), []byte("older"), 0o600); err != nil {
		t.Fatal(err)
	}
	if said := runGuide(t, later, "FILE="+paths[1], "SAFE="+safe); !strings.Contains(said, "STOP: 1 files") {
		t.Errorf("a later file did not move, and the commands say %q", said)
	}
	for _, path := range paths[1:] { // the rows of the first one can be in a block now
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}

// TestTheRepairGuideOnAPrimary: case B moves only the damaged file. The rows
// behind it stay, and the next row goes behind them.
func TestTheRepairGuideOnAPrimary(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	spoil(t, paths[1], spoilHeader)
	e, _ := openLogged(t, cfg)
	refusesNewRows(t, e, "ns", paths[1], 60)

	safe := filepath.Join(t.TempDir(), "damaged")
	move := guideCommands(t, "Case B", 1)[0]
	if said := runGuide(t, move, "FILE="+paths[1], "SAFE="+safe); !strings.Contains(said, "the file is gone") {
		t.Fatalf("the commands say %q", said)
	}
	if _, err := os.Stat(paths[2]); err != nil {
		t.Errorf("the later file: %v", err)
	}
	mustAppend(t, e, "ns", makeRecs(60, 1))
	if rows := readFrom(t, e, "ns", 40); len(rows) != 21 {
		t.Errorf("%d rows from row 40 on, want the 20 behind the damage and the new one", len(rows))
	}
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
	commands := guideCommands(t, "3. Find the file", 2)
	find, look, move := commands[0], commands[1], guideCommands(t, "Case A", 1)[0]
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
// damaged one. Case C moves those first, restarts, and then moves the
// damaged one. The follower then takes the rows from the first lost one on,
// and each file is still there to read.
func TestTheRepairGuideOnAFollower(t *testing.T) {
	commands := guideCommands(t, "Case C", 2)
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	spoil(t, paths[1], spoilHeader)
	e, _ := openLogged(t, cfg)
	refusesNewRows(t, e, "ns", paths[1], 60)

	safe := filepath.Join(t.TempDir(), "damaged")
	if said := runGuide(t, commands[0], "FILE="+paths[1], "SAFE="+safe); !strings.Contains(said, "only the damaged file is left") {
		t.Fatalf("the commands say %q", said)
	}
	refusesNewRows(t, e, "ns", paths[1], 60)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e2, _ := openLogged(t, cfg)
	if rows := readFrom(t, e2, "ns", 0); len(rows) != 20 {
		t.Fatalf("%d rows after the restart, want the 20 in front of the damage", len(rows))
	}
	if said := runGuide(t, commands[1], "FILE="+paths[1], "SAFE="+safe); !strings.Contains(said, "the file is gone") {
		t.Fatalf("the commands say %q", said)
	}
	applyAndRead(t, e2, "ns", 20, 45)
	if later, err := wal.Replay(filepath.Join(safe, "ns", filepath.Base(paths[2]))); err != nil || len(later.Records) != 20 {
		t.Fatalf("the later file in the safe place replays %+v, %v, want its 20 rows", later, err)
	}
}
