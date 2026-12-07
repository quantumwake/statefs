// Package procsession gives every process a session id, including a
// plain terminal, a cron job or a script that runs under no agent host.
// statefs and parley share it, so both tools give one terminal tab or one
// agent session the same id.
//
// An agent host (Claude Code, Grok, Codex, Cursor, Antigravity) exports
// its own session id, and Current uses it (host.go names the variables).
// With none set, Self derives one from the process that owns this run:
//
//   - With a controlling terminal, the owner is the terminal's session
//     leader (getsid), the tab's shell. Every command typed in that tab,
//     including pipelines, $(...) subshells and scripts started from it,
//     gets the same id.
//   - With no controlling terminal (cron, launchd, a systemd timer, CI, a
//     detached script), the owner is the direct parent: for cron, the
//     per-job `/bin/sh -c` (or the per-job cron process when the shell
//     execs the tool). Each run gets its own id, and the calls inside one
//     run share it. It never walks further up: unrelated jobs sharing a
//     daemon's id would hide each other's posts as "mine". A parent that
//     is pid 1 (launchd runs its jobs as its own children, and an orphan
//     is reparented there) is everyone's parent, so this process owns
//     itself instead.
//   - On Windows, the owner is the parent process.
//
// The id is a UUID (RFC 9562 version 8) over SHA-256 of a fixed, versioned
// input: this machine's id, the owner's pid and the owner's start time.
// The start time keeps a reused pid from colliding with an earlier
// owner, and the machine id keeps two machines apart. The same owner gives
// the same id on every call. The machine id never leaves the process
// except inside the hash.
//
// The hash domain is "parley-session-v1". The package moved here from
// parley, and the domain stays: a new one would change every live
// session id and orphan the cursors and pins keyed by it
// (docs/design/identity-home.md, ruling 3).
//
// A recurring job that wants one sticky session across runs, with its own
// cursor, sets STATEFS_SESSION (or PARLEY_SESSION) to a fixed UUID instead.
//
// This package is Apache-2.0 (LICENSE in this directory), like the Go
// client: any application may import it.
package procsession

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

// hashDomain versions the hash input. Changing what goes in means a new
// domain, so old and new ids never collide. It keeps parley's name on
// purpose (package doc).
const hashDomain = "parley-session-v1"

// Owner is the process a derived session belongs to.
type Owner struct {
	// PID is the owning process.
	PID int `json:"pid"`
	// Start is its start time in the finest unit the OS gives, as text
	// (it is only ever compared and hashed). Empty: it could not be read,
	// and the pid alone stands for the owner.
	Start string `json:"start,omitempty"`
	// How says why this process owns the run, for a whoami line.
	How string `json:"how"`
	// TTY is the owner's terminal device name (ttys003, pts/4), when it
	// has one. Display only.
	TTY string `json:"tty,omitempty"`
}

// The reasons How names.
const (
	HowTTY    = "tty session leader"
	HowParent = "parent process"
	HowSelf   = "this process"
)

// Display is a short name for the seat: tty:ttys003, or proc:<pid>.
func (o Owner) Display() string {
	if o.TTY != "" {
		return "tty:" + o.TTY
	}

	return "proc:" + strconv.Itoa(o.PID)
}

// Describe is how a whoami or status line says where the id
// came from: "derived from tty session leader pid 4242 (ttys003)".
func (o Owner) Describe() string {
	s := fmt.Sprintf("derived from %s pid %d", o.How, o.PID)
	if o.TTY != "" {
		s += " (" + o.TTY + ")"
	}

	if o.Start == "" {
		s += ", start time unknown"
	}

	return s
}

// ID is the session id for an owner on a machine: a UUIDv8 (RFC 9562,
// the name-based SHA-256 example) over the versioned input.
func ID(machine string, pid int, start string) string {
	sum := sha256.Sum256([]byte(hashDomain + "\x00" + machine + "\x00" + strconv.Itoa(pid) + "\x00" + start))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x80 // version 8
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10xx

	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// IsDerived says id has the shape ID gives: a version 8, variant 10 UUID.
// Agent hosts export version 4 or 7 ids; this is how any process
// tells a derived (viewer) seat from an agent's without asking its owner.
func IsDerived(id string) bool {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		return false
	}

	if _, err := hex.DecodeString(strings.ReplaceAll(id, "-", "")); err != nil {
		return false
	}

	return id[14] == '8' && strings.ContainsRune("89abAB", rune(id[19]))
}

var (
	selfOnce  sync.Once
	selfID    string
	selfOwner Owner
)

// Self is this process's derived session and its owner, worked out once.
// It never fails: what cannot be read is left out (see Owner.Start).
func Self() (string, Owner) {
	selfOnce.Do(func() {
		selfOwner = owner()
		selfID = ID(machineID(), selfOwner.PID, selfOwner.Start)
	})

	return selfID, selfOwner
}

// Alive says the owner still runs: its pid answers and, when its start
// time was known, the process at that pid started then (not a reuse).
func Alive(o Owner) bool {
	if o.PID <= 0 || !pidAlive(o.PID) {
		return false
	}

	if o.Start == "" {
		return true
	}

	now, ok := startTime(o.PID)
	return !ok || now == o.Start
}

// machineID is a stable id for this machine, or the hostname where none
// can be read. Only its hash leaves the process.
func machineID() string {
	if id := platformMachineID(); id != "" {
		return id
	}

	host, _ := os.Hostname()
	return "host:" + host
}
