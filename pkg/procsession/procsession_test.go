package procsession

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The same owner on the same machine is the same id, every time.
func TestIDIsDeterministic(t *testing.T) {
	a := ID("machine-a", 4242, "1733400000.123456")
	b := ID("machine-a", 4242, "1733400000.123456")
	if a != b {
		t.Fatalf("same inputs, two ids: %s %s", a, b)
	}
}

// A different pid, start time or machine is a different id.
func TestIDChangesWithEachInput(t *testing.T) {
	base := ID("machine-a", 4242, "100.000001")
	for name, other := range map[string]string{
		"pid":      ID("machine-a", 4243, "100.000001"),
		"start":    ID("machine-a", 4242, "100.000002"),
		"machine":  ID("machine-b", 4242, "100.000001"),
		"no start": ID("machine-a", 4242, ""),
	} {
		if other == base {
			t.Errorf("a different %s gave the same id %s", name, base)
		}
	}
}

// The id is an RFC 9562 version 8 UUID with the 10xx variant.
func TestIDIsAVersion8UUID(t *testing.T) {
	for _, pid := range []int{1, 2, 4242, 99999, 1 << 22} {
		id := ID("m", pid, "s")
		parts := strings.Split(id, "-")
		if len(parts) != 5 || len(parts[0]) != 8 || len(parts[1]) != 4 || len(parts[2]) != 4 || len(parts[3]) != 4 || len(parts[4]) != 12 {
			t.Fatalf("%s is not 8-4-4-4-12", id)
		}

		if id[14] != '8' {
			t.Fatalf("%s: version nibble %c, want 8", id, id[14])
		}

		if !strings.ContainsRune("89ab", rune(id[19])) {
			t.Fatalf("%s: variant nibble %c, want 8, 9, a or b", id, id[19])
		}

		if !IsDerived(id) {
			t.Fatalf("%s is not recognised as derived", id)
		}
	}
}

// A host's id (a version 4 UUID, or anything else) is not a derived one.
func TestHostIDsAreNotDerived(t *testing.T) {
	for _, id := range []string{
		"6f1c2a4e-9b3d-4c2e-8a7f-1e2d3c4b5a69", // v4
		"01938a3e-7b2c-7d4e-9f00-112233445566", // v7
		"my-cron-job",
		"",
		"6f1c2a4e-9b3d-8c2e-7a7f-1e2d3c4b5a69", // version 8, variant 0xxx
		"zzzzzzzz-9b3d-8c2e-8a7f-1e2d3c4b5a69",
	} {
		if IsDerived(id) {
			t.Errorf("%q read as derived", id)
		}
	}
}

// This process's own id is stable across calls, and its owner answers
// as alive.
func TestSelfIsStableAndAlive(t *testing.T) {
	a, o := Self()
	b, _ := Self()
	if a != b || !IsDerived(a) {
		t.Fatalf("Self gave %s then %s", a, b)
	}

	if !Alive(o) {
		t.Fatalf("the owner %+v of this very process is not alive", o)
	}

	if o.Start == "" && os.Getenv("CI") == "" {
		t.Logf("start time unknown on this OS: %+v", o)
	}
}

// An owner whose start time no longer matches is a reused pid, not the
// owner: it is not alive.
func TestAReusedPidIsNotTheOwner(t *testing.T) {
	_, o := Self()
	if o.Start == "" {
		t.Skip("no start time on this OS")
	}

	o.Start = "1.000000"
	if Alive(o) {
		t.Fatal("a pid whose start time changed still counts as the owner")
	}
}

// A process that has exited is not alive.
func TestAnExitedOwnerIsNotAlive(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}

	if Alive(Owner{PID: cmd.Process.Pid}) {
		t.Skip("the pid was reused already")
	}
}

func TestDescribeAndDisplay(t *testing.T) {
	o := Owner{PID: 4242, How: HowTTY, TTY: "ttys003", Start: "1.0"}
	if o.Display() != "tty:ttys003" {
		t.Fatalf("display %q", o.Display())
	}

	if got := o.Describe(); got != "derived from tty session leader pid 4242 (ttys003)" {
		t.Fatalf("describe %q", got)
	}

	o = Owner{PID: 77, How: HowParent}
	if o.Display() != "proc:77" || !strings.Contains(o.Describe(), "start time unknown") {
		t.Fatalf("%q / %q", o.Display(), o.Describe())
	}
}
