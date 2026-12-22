package engine

// wal_fault_model_test.go runs the engine on a disk with random faults and
// compares each row with a model. In a round, one writer for each namespace
// appends, applies, seals, syncs, cuts, compacts and reads, with a follower's
// cursor beside it, while a sweep and a sync run at full speed. After the
// round the engine stops, dies, or loses the power, and starts again.
//
// The default run is short. A longer one, or one with a known seed:
//
//	STATEFS_FAULT_ROUNDS=40 STATEFS_FAULT_SEED=7 go test ./pkg/engine -run TestFaultModel -v

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// faultStats says what a run reached. A run that reaches nothing proves
// nothing.
type faultStats struct {
	acked, refused, faults, blockFaults, kept, lost, stops, kills, powerLosses, bootstraps, readOnly atomic.Int64
}

// randomFaults fails operations at a rate, and all of them in an outage.
type randomFaults struct {
	mu     sync.Mutex
	rng    *rand.Rand
	rate   float64
	outage atomic.Bool
	stats  *faultStats
}

func (r *randomFaults) next(string, string) (float64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.outage.Load() && r.rng.Float64() >= r.rate {
		return 0, false
	}

	r.stats.faults.Add(1)
	return []float64{0, r.rng.Float64(), r.rng.Float64(), 1}[r.rng.Intn(4)], true
}

// faultTier fails block writes at the same times.
type faultTier struct {
	types.TierStorage
	faults *randomFaults
}

func (f *faultTier) Write(ctx context.Context, path string, data io.Reader) (int64, error) {
	if share, fails := f.faults.next("block", path); fails {
		f.faults.stats.blockFaults.Add(1)
		n, _ := f.TierStorage.Write(ctx, path, io.LimitReader(data, int64(share*1000)))
		return n, errDisk
	}

	return f.TierStorage.Write(ctx, path, data)
}

// faultNamespace is the model of one namespace. Each row that a writer ever
// sends has an id of its own, so a row that comes back, moves or doubles is
// seen.
type faultNamespace struct {
	name     string
	acked    []int64   // the id at each position
	refused  [][]int64 // the batches refused since the last acknowledged one
	durable  int       // rows a power loss must not take
	follower []int64   // what the follower holds
	nextID   int64
}

func (m *faultNamespace) batch(n int) ([]types.Record, []int64) {
	rows, ids := make([]types.Record, n), make([]int64, n)
	for k := range rows {
		m.nextID++
		ids[k] = m.nextID
		rows[k] = m.row(ids[k])
	}

	return rows, ids
}

func (m *faultNamespace) row(id int64) types.Record {
	return types.Record{"id": id, "ns": m.name, "p": strings.Repeat("x", int(id*37%400))}
}

// check compares rows read from the position first with want.
func (m *faultNamespace) check(rows []types.Record, first int, want []int64) error {
	for k, row := range rows {
		if first+k >= len(want) {
			return fmt.Errorf("%s: row %d (id %v) after the end at %d", m.name, first+k, row["id"], len(want))
		}
		expected := m.row(want[first+k])
		if row["id"] != expected["id"] || row["ns"] != m.name || row["p"] != expected["p"] {
			return fmt.Errorf("%s: row %d has id %v, want %v", m.name, first+k, row["id"], expected["id"])
		}
	}

	return nil
}

func (m *faultNamespace) read(e *Engine, first int) ([]types.Record, error) {
	res, err := e.Read(context.Background(), m.name, int64(first), int64(len(m.acked)-first+100))
	if err != nil && len(m.acked) == 0 {
		return nil, nil // nobody wrote it yet
	}
	if err != nil {
		return nil, fmt.Errorf("%s: read from %d: %w", m.name, first, err)
	}

	return res.Records, nil
}

// checkFrom wants the acknowledged rows from first on, and nothing else.
func (m *faultNamespace) checkFrom(e *Engine, first int) error {
	rows, err := m.read(e, first)
	if err != nil {
		return err
	}
	if len(rows) != len(m.acked)-first {
		return fmt.Errorf("%s: %d rows from %d, want %d", m.name, len(rows), first, len(m.acked)-first)
	}

	return m.check(rows, first, m.acked)
}

// afterRestart takes what the engine holds after a start. A stop or a kill
// must keep each acknowledged row. A power loss must keep the durable ones.
// Behind the last acknowledged row, and only there, the first rows of one
// append that was refused since can stand.
func (m *faultNamespace) afterRestart(e *Engine, powerLoss bool, stats *faultStats) error {
	rows, err := m.read(e, 0)
	if err != nil {
		return err
	}

	must := len(m.acked)
	if powerLoss {
		must = m.durable
	}
	if len(rows) < must {
		return fmt.Errorf("%s: %d rows after the start, %d must be there", m.name, len(rows), must)
	}

	known := m.acked[:min(len(rows), len(m.acked))]
	stats.lost.Add(int64(len(m.acked) - len(known)))
	if extra := rows[len(known):]; len(extra) > 0 {
		batch := m.batchOf(extra[0])
		if batch == nil {
			return fmt.Errorf("%s: row %d (id %v) after the last acknowledged row is not from a refused append", m.name, len(known), extra[0]["id"])
		}
		stats.kept.Add(int64(len(extra)))
		known = append(append([]int64(nil), known...), batch...)
	}
	if err := m.check(rows, 0, known); err != nil {
		return err
	}

	m.acked = append([]int64(nil), known[:len(rows)]...)
	m.refused, m.durable = nil, len(rows)
	m.follower = m.follower[:min(len(m.follower), len(rows))]
	return nil
}

func (m *faultNamespace) batchOf(row types.Record) []int64 {
	for _, batch := range m.refused {
		if batch[0] == row["id"] {
			return batch
		}
	}

	return nil
}

// faultWriter runs operations on one namespace.
type faultWriter struct {
	e      *Engine
	m      *faultNamespace
	rng    *rand.Rand
	disk   *faultDisk
	stats  *faultStats
	cursor *ReplicaCursor
	always bool
}

func (w *faultWriter) step() error {
	switch op := w.rng.Intn(100); {
	case op < 50:
		return w.append(false)
	case op < 60:
		return w.append(true)
	case op < 64:
		_, _ = w.e.SealTail(context.Background(), w.m.name, false) // can fail; the rows stay
		return nil
	case op < 70:
		return w.sync()
	case op < 73:
		w.e.rotateActive(context.Background(), w.m.name)
		return nil
	case op < 75:
		_ = w.e.Compact(context.Background(), w.m.name)
		return nil
	case op < 77:
		return w.truncate()
	case op < 90:
		return w.follow()
	case op < 97:
		return w.m.checkFrom(w.e, max(0, len(w.m.acked)-30))
	default:
		return w.m.checkFrom(w.e, 0)
	}
}

// append sends one batch, as a client or as the feed does. The feed can send
// rows again that the follower has.
func (w *faultWriter) append(replica bool) error {
	m := w.m
	rows, ids := m.batch(1 + w.rng.Intn(12))
	head := int64(len(m.acked))
	var res *types.AppendResult
	var err error
	if replica {
		again := w.rng.Intn(min(3, len(m.acked)) + 1)
		sent := make([]types.Record, 0, again+len(rows))
		for _, id := range m.acked[len(m.acked)-again:] {
			sent = append(sent, m.row(id))
		}
		res, err = w.e.AppendAt(context.Background(), m.name, append(sent, rows...), head-int64(again))
	} else {
		res, err = w.e.Append(context.Background(), m.name, rows)
	}
	if errors.Is(err, ErrPositionGap) {
		return fmt.Errorf("%s: apply at the head %d: %w", m.name, head, err)
	}
	if err != nil {
		w.stats.refused.Add(1)
		m.refused = append(m.refused, ids)
		return nil
	}

	if res.RowEnd != head+int64(len(ids))-1 || !replica && res.RowStart != head {
		return fmt.Errorf("%s: %d rows at the head %d were given %d to %d", m.name, len(ids), head, res.RowStart, res.RowEnd)
	}
	w.stats.acked.Add(int64(len(ids)))
	m.acked, m.refused = append(m.acked, ids...), nil
	if w.always {
		m.durable = len(m.acked)
	}
	return nil
}

// sync is the durability step of a sync append: no error means that each
// acknowledged row is on the disk.
func (w *faultWriter) sync() error {
	if err := w.e.SyncNamespace(context.Background(), w.m.name); err == nil {
		w.m.durable = len(w.m.acked)
	}

	return nil
}

func (w *faultWriter) truncate() error {
	m := w.m
	fork := max(0, len(m.acked)-w.rng.Intn(6))
	report, err := w.e.TruncateToFork(context.Background(), m.name, int64(fork), fmt.Sprintf("t%d", m.nextID))
	if err != nil {
		return fmt.Errorf("%s: truncate to %d of %d: %w", m.name, fork, len(m.acked), err)
	}
	if report == nil {
		return nil
	}

	if report.Mode == "namespace" {
		fork = 0
	}
	m.acked, m.refused, m.follower = m.acked[:fork:fork], nil, m.follower[:min(fork, len(m.follower))]
	m.durable = fork
	w.cursor = nil
	w.disk.forget(filepath.Join(w.e.config.LocalPath, m.name) + "/")
	w.disk.attachOpen(w.e, m.name)
	return m.checkFrom(w.e, 0)
}

// follow is a follower that asks for the next rows, and takes blocks when the
// leader sends it to them.
func (w *faultWriter) follow() error {
	m := w.m
	if w.cursor == nil {
		w.cursor = w.e.OpenReplicaCursor(m.name, int64(len(m.follower)))
	}
	rows, err := w.cursor.Next(int64(1 + w.rng.Intn(20)))
	if errors.Is(err, ErrBelowWatermark) {
		w.stats.bootstraps.Add(1)
		m.follower = append([]int64(nil), m.acked...)
		w.cursor = nil
		return m.checkFrom(w.e, 0)
	}
	if err != nil {
		return fmt.Errorf("%s: follower at %d: %w", m.name, len(m.follower), err)
	}
	if err := m.check(rows, len(m.follower), m.acked); err != nil {
		return fmt.Errorf("the follower: %w", err)
	}

	m.follower = append([]int64(nil), m.acked[:len(m.follower)+len(rows)]...)
	if w.rng.Intn(3) == 0 {
		w.e.SetReplicationFloor(m.name, int64(len(m.follower)))
	}
	return nil
}

// forget drops what the disk knows of the files under prefix.
func (d *faultDisk) forget(prefix string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for path := range d.files {
		if strings.HasPrefix(path, prefix) {
			delete(d.files, path)
		}
	}
}

// attachOpen puts the disk under the files that recovery opened.
func (d *faultDisk) attachOpen(e *Engine, namespace string) {
	for _, s := range e.loadView(namespace).allSegments() {
		s.walMu.Lock()
		if !s.walClosed && !s.failed() {
			s.w.WrapFile(d.wrap)
		}
		s.walMu.Unlock()
	}
}

// The age sweep runs beside a writer, so it can rotate between the writer's
// truncate and its attachOpen. The fresh active file came through
// e.wrapWAL and is under the disk already. attachOpen must not wrap it a
// second time (that panicked in TestFaultModel), and the disk must know the
// file again after forget.
func TestFaultDiskAttachOpenAfterASweepRotate(t *testing.T) {
	ctx := context.Background()
	e := openEngine(t, walConfig(t.TempDir()))
	defer e.Close()
	disk := newFaultDisk()
	disk.attach(e)
	for id := range 6 {
		if _, err := e.Append(ctx, "ns", []types.Record{{"id": int64(id)}}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := e.TruncateToFork(ctx, "ns", 4, "t"); err != nil {
		t.Fatal(err)
	}

	e.rotateActive(ctx, "ns") // the sweep, between the truncate and attachOpen
	disk.forget(filepath.Join(e.config.LocalPath, "ns") + "/")
	disk.attachOpen(e, "ns")

	active := e.loadView("ns").activeOrNil()
	if active == nil {
		t.Fatal("no active segment after the rotate")
	}

	disk.mu.Lock()
	_, known := disk.files[active.w.Path()]
	disk.mu.Unlock()
	if !known {
		t.Fatalf("the disk does not know the active file %s", active.w.Path())
	}
}

// losePower leaves of each WAL file what the disk holds. The remove of a
// sealed file was never synced, so some of those files are back.
func (d *faultDisk) losePower(t *testing.T, sealed map[string]int64, rng *rand.Rand) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	for path, f := range d.files {
		namespace := filepath.Base(filepath.Dir(filepath.Dir(path)))
		row, err := strconv.ParseInt(strings.TrimSuffix(filepath.Base(path), ".wal"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		_, err = os.Stat(path)
		if err != nil && (row >= sealed[namespace] || rng.Intn(2) == 0) {
			continue
		}
		_ = os.Remove(path)
		if err := os.WriteFile(path, f.afterPowerLoss(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func faultModelConfig(dir string, rng *rand.Rand) Config {
	cfg := walConfig(dir)
	cfg.WALSync = []string{"always", "always", "interval", "rotate", "off"}[rng.Intn(5)]
	cfg.WALSyncInterval = []time.Duration{time.Nanosecond, 2 * time.Millisecond, time.Hour}[rng.Intn(3)]
	cfg.MaxRowsPerFile = 20 + rng.Intn(80)
	cfg.MaxPendingSegments = 1 + rng.Intn(5)
	cfg.SegmentMaxAge = []time.Duration{time.Millisecond, time.Hour}[rng.Intn(2)]
	cfg.WALRetainUnacked = rng.Intn(2) == 0
	cfg.SealWorkers = []int{0, 3}[rng.Intn(2)]
	cfg.WriteBudgetBytes = 1 << 20
	if rng.Intn(2) == 0 {
		cfg.MemtableMode, cfg.InMemTailMaxBytes = "wal-floor", 1<<10
	}
	return cfg
}

func faultNumber(t *testing.T, name string, fallback int64) int64 {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return n
}

func TestFaultModel(t *testing.T) {
	const namespaces, steps = 4, 80
	rounds := int(faultNumber(t, "STATEFS_FAULT_ROUNDS", 3))
	seed := faultNumber(t, "STATEFS_FAULT_SEED", time.Now().UnixNano()%1_000_000)
	t.Logf("STATEFS_FAULT_SEED=%d STATEFS_FAULT_ROUNDS=%d", seed, rounds)
	rng := rand.New(rand.NewSource(seed))
	stats := &faultStats{}
	model := make([]*faultNamespace, namespaces)
	for i := range model {
		model[i] = &faultNamespace{name: fmt.Sprintf("ns-%d", i)}
	}

	dir, lastEnd := t.TempDir(), ""
	for round := range rounds {
		cfg := faultModelConfig(dir, rng)
		e := openEngine(t, cfg)
		disk := newFaultDisk()
		disk.attach(e)
		faults := &randomFaults{rng: rand.New(rand.NewSource(rng.Int63())), rate: rng.Float64() * 0.15, stats: stats}
		var writers []*faultWriter
		for _, m := range model {
			if round > 0 { // compare first, with no fault in the way
				if err := m.afterRestart(e, lastEnd == "power", stats); err != nil {
					t.Fatalf("round %d (seed %d, %s before): %v", round, seed, lastEnd, err)
				}
			}
			disk.attachOpen(e, m.name)
			writers = append(writers, &faultWriter{e: e, m: m, rng: rand.New(rand.NewSource(rng.Int63())), disk: disk, stats: stats, always: cfg.WALSync == "always"})
		}
		runFaultRound(t, e, writers, faults, steps, fmt.Sprintf("round %d (seed %d, WALSync %s, %s)", round, seed, cfg.WALSync, cfg.MemtableMode))
		lastEnd = endFaultRound(t, e, model, disk, faults, rng, stats)
	}

	e := openEngine(t, walConfig(dir))
	defer e.Close()
	for _, m := range model {
		if err := m.afterRestart(e, lastEnd == "power", stats); err != nil {
			t.Fatalf("the last start (seed %d, %s before): %v", seed, lastEnd, err)
		}
	}
	t.Logf("rows acknowledged %d, appends refused %d, faults %d (%d of block writes), rows in flight that came back %d, rows lost in the loss window %d, stops %d, kills %d, power losses %d, bootstraps %d, files that did not reopen %d",
		stats.acked.Load(), stats.refused.Load(), stats.faults.Load(), stats.blockFaults.Load(), stats.kept.Load(), stats.lost.Load(),
		stats.stops.Load(), stats.kills.Load(), stats.powerLosses.Load(), stats.bootstraps.Load(), stats.readOnly.Load())
}

// runFaultRound runs the writers, with a sweep, a sync and short outages of
// the whole disk beside them.
func runFaultRound(t *testing.T, e *Engine, writers []*faultWriter, faults *randomFaults, steps int, what string) {
	t.Helper()
	e.local = &faultTier{TierStorage: e.local, faults: faults}
	disk := writers[0].disk
	disk.mu.Lock()
	disk.next = faults.next
	disk.mu.Unlock()

	stop := make(chan struct{})
	var beside sync.WaitGroup
	every := func(d time.Duration, run func(i int)) {
		beside.Add(1)
		go func() {
			defer beside.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				case <-time.After(d):
					run(i)
				}
			}
		}()
	}
	every(3*time.Millisecond, func(int) { e.sweepAgedSegments(context.Background()) })
	every(2*time.Millisecond, func(i int) { _ = e.SyncNamespace(context.Background(), writers[i%len(writers)].m.name) })
	every(7*time.Millisecond, func(i int) { faults.outage.Store(i%6 == 5) })

	failed := make(chan error, len(writers))
	var wg sync.WaitGroup
	for _, w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for step := range steps {
				if err := w.step(); err != nil {
					failed <- fmt.Errorf("step %d: %w", step, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	beside.Wait()
	if len(failed) == 0 && writers[0].rng.Intn(2) == 0 {
		// End in the middle of a failure: the file of an append that fails
		// now is not sealed when the process dies.
		faults.outage.Store(true)
		for _, w := range writers {
			if err := w.append(false); err != nil {
				failed <- fmt.Errorf("the last append: %w", err)
				break
			}
		}
	}
	close(failed)
	for err := range failed {
		t.Fatalf("%s: %v", what, err)
	}
}

// endFaultRound stops, kills or cuts the power of the engine.
func endFaultRound(t *testing.T, e *Engine, model []*faultNamespace, disk *faultDisk, faults *randomFaults, rng *rand.Rand, stats *faultStats) string {
	t.Helper()
	end := []string{"stop", "kill", "kill", "power", "power"}[rng.Intn(5)]
	if rng.Intn(2) == 0 {
		faults.mu.Lock()
		faults.rate = 0
		faults.mu.Unlock()
		faults.outage.Store(false)
	}
	if end == "stop" {
		stats.stops.Add(1)
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		return end
	}

	e.stopWALSweeper()
	e.stopSealer()
	var reserved int64
	sealed := map[string]int64{}
	for _, m := range model {
		for _, s := range e.loadView(m.name).allSegments() {
			reserved += s.writeBudgetReserved()
		}
		n, err := e.manifest.GetNamespaceRowCount(context.Background(), m.name)
		if err != nil {
			t.Fatal(err)
		}
		sealed[m.name] = n
		m.durable = max(m.durable, int(n))
	}
	if held := budgetHeld(e); held != reserved {
		t.Fatalf("the budget holds %d bytes, the segments %d", held, reserved)
	}
	_ = e.manifest.Close()
	if end == "power" {
		stats.powerLosses.Add(1)
		disk.losePower(t, sealed, rng)
	} else {
		stats.kills.Add(1)
	}

	left, _ := filepath.Glob(filepath.Join(e.config.LocalPath, "*", "wal", "*.wal"))
	for _, path := range left {
		if os.Geteuid() != 0 && rng.Intn(8) == 0 {
			stats.readOnly.Add(1)
			if err := os.Chmod(path, 0o400); err != nil {
				t.Fatal(err)
			}
		}
	}
	return end
}
