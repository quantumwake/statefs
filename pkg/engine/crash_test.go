//go:build unix

package engine

// crash_test.go kills a real process. TestCrash starts a child, the child
// writes rows and notes each acknowledged one in a log, and SIGKILL stops it
// at a named step of a seal or of a new WAL file, or at any time. The next
// child opens the same directory, compares it with the log, and goes on.
//
// The default run is short. A longer one, or one with a known seed:
//
//	STATEFS_CRASH_ROUNDS=60 STATEFS_CRASH_SEED=7 go test ./pkg/engine -run 'TestCrash$' -v
//
// It proves what survives the end of the process. It says nothing about a
// power loss: the operating system keeps its page cache here.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/internal/killpoint"
	"github.com/quantumwake/statefs/pkg/types"
)

// The steps at which a child dies, beside the ones in killpoint.
const (
	dieBeforeSeal = "before-seal"
	dieSnapshot   = "seal-has-rows"
	dieBlock      = "block-written"   // not in the manifest yet
	dieCommitted  = "block-committed" // its WAL file still there
	dieAnyTime    = "any-time"
	dieAtTheEnd   = "at-the-end"
	stopClean     = "clean-stop"
)

var crashSteps = []string{
	killpoint.WALStaged, killpoint.WALHeader, killpoint.WALLinked, killpoint.WALPublished,
	dieBeforeSeal, dieSnapshot, dieBlock, dieCommitted,
	dieAnyTime, dieAnyTime, dieAtTheEnd, stopClean,
}

// crashSpec is what the parent tells a child.
type crashSpec struct {
	dir               string
	step              string
	nth               int // die the nth time the step is reached
	seed, settingSeed int64
}

const crashSpecEnv = "STATEFS_CRASH_CHILD"

func (c crashSpec) String() string {
	return fmt.Sprintf("%s %d %d %d %s", c.step, c.nth, c.seed, c.settingSeed, c.dir)
}

func parseCrashSpec(s string) (c crashSpec, err error) {
	_, err = fmt.Sscanf(s, "%s %d %d %d %s", &c.step, &c.nth, &c.seed, &c.settingSeed, &c.dir)
	return c, err
}

func TestCrash(t *testing.T) {
	seed := envNumber(t, "STATEFS_CRASH_SEED", time.Now().UnixNano())
	rounds := int(envNumber(t, "STATEFS_CRASH_ROUNDS", 8))
	rng := rand.New(rand.NewSource(seed))
	dir := t.TempDir()
	settingSeed := rng.Int63()
	t.Logf("STATEFS_CRASH_SEED=%d", seed)

	reached := map[string]int{}
	planted := 0
	order := rng.Perm(len(crashSteps))
	for round := range rounds {
		spec := crashSpec{dir: dir, step: crashSteps[order[round%len(order)]], nth: 1 + rng.Intn(12), seed: rng.Int63(), settingSeed: settingSeed}
		planted += plantOldCrashes(t, dir, rng)
		out, err := runCrashChild(spec)
		var exit *exec.ExitError
		killed := errors.As(err, &exit) && exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL
		if spec.step == stopClean && err != nil || spec.step != stopClean && !killed {
			t.Fatalf("round %d, %s: the child ended with %v\n%s", round, spec, err, out)
		}
		if strings.Contains(out, "reached "+spec.step) {
			reached[spec.step]++
		}
	}
	t.Logf("%d rounds, %d files with no header planted, steps reached: %v", rounds, planted, reached)

	// The last child died too: look at what it left.
	if out, err := runCrashChild(crashSpec{dir: dir, step: stopClean, nth: 1, seed: rng.Int63(), settingSeed: settingSeed}); err != nil {
		t.Fatalf("after the last round: %v\n%s", err, out)
	}
}

func runCrashChild(spec crashSpec) (string, error) {
	cmd := exec.Command(os.Args[0], "-test.run", "^TestCrashChild$", "-test.count=1", "-test.timeout=10m")
	cmd.Env = append(os.Environ(), crashSpecEnv+"="+spec.String())
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// plantOldCrashes leaves what v0.7.5 and before could leave: a WAL file
// with no bytes, where the next segment of a namespace starts. It answers how
// many it planted.
func plantOldCrashes(t *testing.T, dir string, rng *rand.Rand) int {
	t.Helper()
	acks, err := readAckLog(ackLogPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	planted := 0
	for _, a := range acks {
		path := filepath.Join(dir, "blocks", a.name, "wal", fmt.Sprintf("%020d.wal", a.count))
		if a.inFlight > 0 || a.deleting || rng.Intn(4) > 0 {
			continue
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrNotExist) {
			continue // a segment stands there, or the namespace has no WAL directory
		}
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		planted++
	}

	return planted
}

// ackLog is the child's record of what the engine acknowledged. A line is one
// write call, so a kill loses at most the last one.
type ackLog struct {
	mu sync.Mutex
	f  *os.File
}

func ackLogPath(dir string) string { return filepath.Join(dir, "acks.log") }

func (l *ackLog) line(verb string, a *ackedNamespace, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.f, "%s %s %d %d %d\n", verb, a.name, a.gen, a.count, n)
}

// ackedNamespace is the model of one namespace plus what was under way.
type ackedNamespace struct {
	modelNamespace
	inFlight int  // an append of this many rows was started and not answered
	deleting bool // a delete was started and not answered
}

// The verbs of the log. Each line carries the generation and the row count
// that are true if the operation did not happen.
const (
	ackAppend = "append" // n rows are on their way
	ackDelete = "delete" // a delete is on its way
	ackIs     = "is"     // this is acknowledged, and nothing is on its way
)

func readAckLog(path string) (map[string]*ackedNamespace, error) {
	acks := map[string]*ackedNamespace{}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return acks, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	lines := bufio.NewScanner(f)
	for lines.Scan() {
		var verb, name string
		var gen, count, n int
		if _, err := fmt.Sscanf(lines.Text(), "%s %s %d %d %d", &verb, &name, &gen, &count, &n); err != nil {
			continue // cut by the kill
		}
		acks[name] = &ackedNamespace{
			modelNamespace: modelNamespace{name: name, gen: gen, count: count},
			inFlight:       n, deleting: verb == ackDelete,
		}
	}

	return acks, lines.Err()
}

// TestCrashChild is one child of TestCrash.
func TestCrashChild(t *testing.T) {
	value := os.Getenv(crashSpecEnv)
	if value == "" {
		t.Skip("a child of TestCrash")
	}
	spec, err := parseCrashSpec(value)
	if err != nil {
		t.Fatal(err)
	}
	acks, err := readAckLog(ackLogPath(spec.dir))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(ackLogPath(spec.dir), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	log := &ackLog{f: f}
	if _, err := f.WriteString("\n"); err != nil { // end a line the kill cut
		t.Fatal(err)
	}

	e := openEngine(t, modelConfig(spec.dir, rand.New(rand.NewSource(spec.settingSeed))))
	checkNoEmptyWAL(t, spec.dir)
	for _, a := range acks {
		if err := resolve(e, a, log); err != nil {
			t.Fatalf("after the kill: %v", err)
		}
	}
	if held, _ := reservedTotal(e); held != budgetHeld(e) {
		t.Fatalf("the budget holds %d after the start, and the segments reserve %d", budgetHeld(e), held)
	}

	// The hooks below are plain fields, so nothing may run while they are set.
	e.stopWALSweeper()
	e.stopBudgetRelief()
	settle(t, e)
	armCrash(e, spec)
	stop := make(chan struct{})
	var background sync.WaitGroup
	background.Go(func() { fastRelief(e, stop) })
	crashWriters(t, e, acks, log, spec.seed)
	close(stop)
	background.Wait()
	if spec.step != stopClean {
		die(spec.step)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if held := budgetHeld(e); held != 0 {
		t.Fatalf("the budget holds %d after a clean stop, want 0", held)
	}
}

// checkNoEmptyWAL: recovery leaves no WAL file with no bytes. Such a file
// would refuse the appends of its namespace.
func checkNoEmptyWAL(t *testing.T, dir string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "blocks", "*", "wal", "*.wal"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if info, err := os.Stat(path); err == nil && info.Size() == 0 {
			t.Fatalf("%s has no bytes after the start", path)
		}
	}
}

// resolve compares one namespace with the log and settles what was under way
// when the process died: rows in flight are there or not, but whole and in
// their place, and no acknowledged row is missing.
func resolve(e *Engine, a *ackedNamespace, log *ackLog) error {
	if a.deleting {
		if err := e.DeleteNamespace(context.Background(), a.name); err != nil {
			return fmt.Errorf("finish the delete of %s: %w", a.name, err)
		}
		a.gen, a.count, a.deleting, a.inFlight = a.gen+1, 0, false, 0
		log.line(ackIs, a, 0)
		return nil
	}

	head, err := e.Head(context.Background(), a.name)
	if err != nil {
		return err
	}
	if head < int64(a.count) || head > int64(a.count+a.inFlight) {
		return fmt.Errorf("%s has %d rows, but %d were acknowledged and %d in flight", a.name, head, a.count, a.inFlight)
	}

	a.count, a.inFlight = int(head), 0
	log.line(ackIs, a, 0)
	return a.checkFrom(e, 0)
}

// die ends the process with no chance to clean up.
func die(step string) {
	fmt.Println("reached", step)
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	select {}
}

// armCrash makes the process die at the spec's step.
func armCrash(e *Engine, spec crashSpec) {
	var left atomic.Int64
	left.Store(int64(spec.nth))
	at := func(step string) {
		if step == spec.step && left.Add(-1) == 0 {
			die(step)
		}
	}

	killpoint.Hook = at
	e.beforeSeal = func() { at(dieBeforeSeal) }
	e.sealErr = func() error { at(dieSnapshot); return nil }
	e.manifest = &crashManifest{Manifest: e.manifest, at: at}
	if spec.step == dieAnyTime {
		time.AfterFunc(time.Duration(spec.nth)*100*time.Millisecond, func() { die(dieAnyTime) })
	}
}

// crashManifest marks the two sides of a seal's commit point.
type crashManifest struct {
	types.Manifest
	at func(step string)
}

func (m *crashManifest) InsertBlock(ctx context.Context, block *types.Block) error {
	m.at(dieBlock)
	err := m.Manifest.InsertBlock(ctx, block)
	m.at(dieCommitted)
	return err
}

// crashWriters runs the writers until each did its part.
func crashWriters(t *testing.T, e *Engine, acks map[string]*ackedNamespace, log *ackLog, seed int64) {
	t.Helper()
	const writers, perWriter = 4, 10
	rng := rand.New(rand.NewSource(seed))
	var wg sync.WaitGroup
	for w := range writers {
		own := make([]*ackedNamespace, perWriter)
		for i := range own {
			name := "k" + strconv.Itoa(w) + "-" + strconv.Itoa(i)
			own[i] = acks[name]
			if own[i] == nil {
				own[i] = &ackedNamespace{modelNamespace: modelNamespace{name: name}}
			}
		}
		ops := modelOps{e: e, rng: rand.New(rand.NewSource(rng.Int63())), refused: new(atomic.Int64)}
		wg.Go(func() {
			for range 150 {
				if err := crashStep(ops, own[ops.rng.Intn(perWriter)], log); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
}

// crashStep runs one operation between two lines of the log.
func crashStep(ops modelOps, a *ackedNamespace, log *ackLog) error {
	switch op := ops.rng.Intn(100); {
	case op < 88:
		log.line(ackAppend, a, 25) // the most rows one append has
		err := ops.appendRows(&a.modelNamespace)
		log.line(ackIs, a, 0)
		return err
	case op < 91:
		log.line(ackDelete, a, 0)
		err := ops.deleteAll(&a.modelNamespace)
		log.line(ackIs, a, 0)
		return err
	case op < 94:
		return ops.sealTail(&a.modelNamespace)
	case op < 96:
		return ops.e.Compact(context.Background(), a.name)
	default:
		return a.checkFrom(ops.e, 0)
	}
}
