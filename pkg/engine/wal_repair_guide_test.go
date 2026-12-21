package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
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
// meets no command that changes a file before the case is known. Case C, on a
// follower, runs from start to end in node/repair_guide_test.go.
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
	if len(cases) != 3 || cases["Case A"] != 1 || cases["Case B"] != 1 || cases["Case C"] != 1 {
		t.Errorf("the blocks of the cases are %v, want one for A, B and C", cases)
	}
}

// TestTheGuideStopsAnOperatorWithTheWrongCase: with files behind the damaged
// one, a repair as if it were the last file leaves a gap that nobody looks for.
// So the commands of case A say STOP. The ones of case B and C say it for a
// wrong FILE, and for a file that did not move.
func TestTheGuideStopsAnOperatorWithTheWrongCase(t *testing.T) {
	cfg := noSweepConfig(t.TempDir())
	paths := threeSegments(t, cfg)
	spoil(t, paths[1], spoilHeader)
	e, _ := openLogged(t, cfg)

	safe := filepath.Join(t.TempDir(), "damaged")
	if err := os.MkdirAll(filepath.Join(safe, "ns"), 0o755); err != nil {
		t.Fatal(err)
	}
	stops := func(move, file, want string) {
		t.Helper()
		if said := runGuide(t, move, "FILE="+file, "SAFE="+safe); !strings.Contains(said, want) || strings.Contains(said, "is gone") {
			t.Errorf("the commands say %q, want %q", said, want)
		}
		refusesNewRows(t, e, "ns", paths[1], 60)
	}
	stops(guideCommands(t, "Case A", 1)[0], paths[1], "STOP: a file with a higher number")

	move := guideCommands(t, "Case C", 1)[0]
	if move != guideCommands(t, "Case B", 1)[0] {
		t.Error("case B and case C move the same file, and their commands are not the same")
	}
	stops(move, paths[1]+"x", "STOP: FILE is wrong")
	if err := os.WriteFile(filepath.Join(safe, "ns", filepath.Base(paths[1])), []byte("older"), 0o600); err != nil {
		t.Fatal(err)
	}
	stops(move, paths[1], "STOP: the file is still there")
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

	// The next start counts the gap.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e2, _ := openLogged(t, cfg)
	if faults := e2.RowFaults(); faults != (RowFaultCounts{Missing: 1}) {
		t.Errorf("row_faults = %+v, want one namespace with missing rows", faults)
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
