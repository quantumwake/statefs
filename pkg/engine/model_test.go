package engine

// model_test.go runs the engine against a model: random writers on many small
// namespaces, with the write-budget relief and the age sweep at full speed
// beside them. After each round the engine stops, clean or not, opens again,
// and must hold exactly the rows the model holds.
//
// The default run is short. A longer one, or one with a known seed:
//
//	STATEFS_MODEL_ROUNDS=20 STATEFS_MODEL_SEED=7 go test ./pkg/engine -run TestModel -v
//
// crash_test.go uses the same rows and the same checks across a killed
// process.

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// envNumber is an option of a long test run.
func envNumber(t *testing.T, name string, fallback int64) int64 {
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

// modelNamespace is what the model knows of one namespace: the rows 0 to
// count-1 of generation gen. A delete starts the next generation, so a row
// that comes back from before it is seen.
type modelNamespace struct {
	name       string
	count, gen int
}

// rows are n rows from the position first. Each value says where it belongs.
func (m *modelNamespace) rows(first, n int) []types.Record {
	out := make([]types.Record, n)
	for k := range out {
		out[k] = types.Record{"i": int64(first + k), "g": int64(m.gen), "ns": m.name, "p": m.padding(first + k)}
	}

	return out
}

func (m *modelNamespace) padding(i int) string { return strings.Repeat("x", (i*37+m.gen*11)%180) }

// checkRows compares rows read from the position first with the model.
func (m *modelNamespace) checkRows(rows []types.Record, first int) error {
	for k, row := range rows {
		want := first + k
		if row["i"] != int64(want) || row["g"] != int64(m.gen) || row["ns"] != m.name || row["p"] != m.padding(want) {
			return fmt.Errorf("%s: row %d is i=%v g=%v ns=%v, want generation %d of this row", m.name, want, row["i"], row["g"], row["ns"], m.gen)
		}
	}

	return nil
}

// checkFrom reads the namespace from first to its end and compares it.
func (m *modelNamespace) checkFrom(e *Engine, first int) error {
	res, err := e.Read(context.Background(), m.name, int64(first), int64(m.count-first+50))
	if err != nil && m.count == 0 {
		return nil // a namespace nobody wrote yet
	}
	if err != nil {
		return fmt.Errorf("%s: read: %w", m.name, err)
	}
	if len(res.Records) != m.count-first {
		return fmt.Errorf("%s from %d: %d rows, want %d", m.name, first, len(res.Records), m.count-first)
	}

	return m.checkRows(res.Records, first)
}

// modelConfig draws the settings that change how a segment is rotated,
// synced, sealed and kept.
func modelConfig(dir string, rng *rand.Rand) Config {
	cfg := reliefConfig(dir, 160<<10)
	cfg.SegmentMaxAge = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, time.Hour}[rng.Intn(3)]
	cfg.MaxRowsPerFile = 150 + rng.Intn(200)
	cfg.FlushThreshold = []int{0, 40, 1000}[rng.Intn(3)]
	cfg.WALSync = []string{"off", "always", "interval", "rotate"}[rng.Intn(4)]
	cfg.WALRetainUnacked = rng.Intn(2) == 0
	cfg.SealWorkers = []int{0, 3}[rng.Intn(2)]
	if rng.Intn(3) == 0 {
		cfg.MemtableMode = "wal-floor"
		cfg.InMemTailMaxBytes = 2 << 10
	}

	return cfg
}

// fastRelief runs checks one after the other, with no pause after failures,
// until stop closes.
func fastRelief(e *Engine, stop <-chan struct{}) {
	relief := &budgetRelief{e: e}
	for {
		select {
		case <-stop:
			return
		case <-time.After(3 * time.Millisecond):
			relief.notBefore = time.Time{}
			relief.check(context.Background(), time.Now())
		}
	}
}

// modelOps is one writer's view of the engine: one random operation at a
// time on one of its own namespaces, and the model after it.
type modelOps struct {
	e       *Engine
	rng     *rand.Rand
	refused *atomic.Int64
}

// step runs one operation. pinned namespaces are followed by a cursor, so
// they are never deleted or cut.
func (o modelOps) step(m *modelNamespace, pinned bool) error {
	switch op := o.rng.Intn(100); {
	case op < 60:
		return o.appendRows(m)
	case op < 70:
		return o.applyRows(m)
	case op < 74:
		return o.sealTail(m)
	case op < 77:
		return o.e.Compact(context.Background(), m.name)
	case op < 80 && !pinned:
		return o.deleteAll(m)
	case op < 83 && !pinned:
		return o.truncate(m)
	case op < 92:
		return m.checkFrom(o.e, max(0, m.count-40))
	default:
		return m.checkFrom(o.e, 0)
	}
}

func (o modelOps) appendRows(m *modelNamespace) error {
	n := 1 + o.rng.Intn(25)
	_, err := o.e.Append(context.Background(), m.name, m.rows(m.count, n))
	if errors.Is(err, ErrOverWriteBudget) {
		o.refused.Add(1)
		time.Sleep(time.Millisecond)
		return nil
	}
	if err != nil {
		return fmt.Errorf("append to %s at %d: %w", m.name, m.count, err)
	}

	m.count += n
	return nil
}

// applyRows is a replica apply, half of the time with rows it has already.
func (o modelOps) applyRows(m *modelNamespace) error {
	n, back := 1+o.rng.Intn(10), 0
	if m.count > 0 && o.rng.Intn(2) == 0 {
		back = 1 + o.rng.Intn(min(m.count, 5))
	}

	first := m.count - back
	if _, err := o.e.AppendAt(context.Background(), m.name, m.rows(first, back+n), int64(first)); err != nil {
		return fmt.Errorf("apply to %s at %d: %w", m.name, first, err)
	}

	m.count += n
	return nil
}

func (o modelOps) sealTail(m *modelNamespace) error {
	head, err := o.e.SealTail(context.Background(), m.name, false)
	if err != nil || head != int64(m.count) {
		return fmt.Errorf("SealTail of %s = %d, %v, want %d", m.name, head, err, m.count)
	}

	return nil
}

func (o modelOps) deleteAll(m *modelNamespace) error {
	if err := o.e.DeleteNamespace(context.Background(), m.name); err != nil {
		return fmt.Errorf("delete %s: %w", m.name, err)
	}

	m.count, m.gen = 0, m.gen+1
	return nil
}

func (o modelOps) truncate(m *modelNamespace) error {
	if m.count == 0 {
		return nil
	}

	fork := o.rng.Intn(m.count)
	report, err := o.e.TruncateToFork(context.Background(), m.name, int64(fork), fmt.Sprintf("cut-%d", o.rng.Int63()))
	if err != nil {
		return fmt.Errorf("truncate %s to %d: %w", m.name, fork, err)
	}

	m.count = fork
	if report.Mode == "namespace" {
		m.count, m.gen = 0, m.gen+1
	}

	return nil
}

// reservedTotal sums what the live segments hold of the budget.
func reservedTotal(e *Engine) (held int64, pending int) {
	e.segments.Range(func(_, v any) bool {
		view := v.(*nsHandle).view.Load()
		for _, s := range view.allSegments() {
			held += s.writeBudgetReserved()
		}
		if view != nil {
			pending += len(view.pending)
		}
		return true
	})

	return held, pending
}

// settle waits until no segment is pending. The budget then holds exactly
// what the live segments reserved.
func settle(t *testing.T, e *Engine) {
	t.Helper()
	deadline := time.Now().Add(testPatience)
	for {
		held, pending := reservedTotal(e)
		if pending == 0 && held == budgetHeld(e) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the budget holds %d, the segments reserve %d, and %d segments are pending", budgetHeld(e), held, pending)
		}
		e.sweepAgedSegments(context.Background())
		time.Sleep(5 * time.Millisecond)
	}
}

// follow reads a namespace as a replica does, from the head it starts at,
// until stop closes and it has reached done.
func follow(e *Engine, m modelNamespace, at *atomic.Int64, stop <-chan struct{}) error {
	cursor := e.OpenReplicaCursor(m.name, at.Load())
	for {
		records, err := cursor.Next(64)
		if err != nil {
			return fmt.Errorf("cursor on %s at %d: %w", m.name, cursor.Position(), err)
		}
		if err := m.checkRows(records, int(cursor.Position())-len(records)); err != nil {
			return fmt.Errorf("cursor: %w", err)
		}

		at.Store(cursor.Position())
		if len(records) > 0 {
			continue
		}

		select {
		case <-stop:
			return nil
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// TestModel: see the comment of this file.
func TestModel(t *testing.T) {
	seed := envNumber(t, "STATEFS_MODEL_SEED", time.Now().UnixNano())
	rounds := envNumber(t, "STATEFS_MODEL_ROUNDS", 2)
	rng := rand.New(rand.NewSource(seed))
	cfg := modelConfig(t.TempDir(), rng)
	t.Logf("STATEFS_MODEL_SEED=%d: age=%s rows=%d flush=%d sync=%s retain=%v sealers=%d memory=%s", seed, cfg.SegmentMaxAge,
		cfg.MaxRowsPerFile, cfg.FlushThreshold, cfg.WALSync, cfg.WALRetainUnacked, cfg.SealWorkers, cfg.MemtableMode)

	const writers, perWriter = 6, 12
	model := make([][]modelNamespace, writers)
	for w := range model {
		for i := range perWriter {
			model[w] = append(model[w], modelNamespace{name: fmt.Sprintf("m%d-%02d", w, i)})
		}
	}
	checkAll := func(e *Engine, when string) {
		t.Helper()
		for w := range model {
			for i := range model[w] {
				if err := model[w][i].checkFrom(e, 0); err != nil {
					t.Fatalf("%s: %v", when, err)
				}
			}
		}
	}

	e := openEngine(t, cfg)
	for round := range rounds {
		modelRound(t, e, model, cfg.WALRetainUnacked, rng)
		checkAll(e, fmt.Sprintf("round %d, before the stop", round))
		settle(t, e)
		clean := rng.Intn(2) == 0
		if clean {
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if held := budgetHeld(e); clean && held != 0 {
			t.Fatalf("round %d: the budget holds %d after a clean stop, want 0", round, held)
		}
		if !clean {
			e.stopSealer()
			crash(e)
		}

		e = openEngine(t, cfg)
		if held, _ := reservedTotal(e); held != budgetHeld(e) {
			t.Fatalf("round %d: the budget holds %d after the start, and the segments reserve %d", round, budgetHeld(e), held)
		}
		checkAll(e, fmt.Sprintf("round %d, after a stop (clean: %v) and a start", round, clean))
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

// modelRound runs the writers, one per row of the model, until each did its
// part and the relief sealed something.
func modelRound(t *testing.T, e *Engine, model [][]modelNamespace, retained bool, rng *rand.Rand) {
	t.Helper()
	stop := make(chan struct{})
	// reliefTurn stops the age sweep when a writer did its part and the
	// relief sealed nothing yet. The sweep rotates every old segment, and a
	// sealer that keeps up with it leaves nothing for the relief: the writers
	// then waited for it until the deadline, in an engine that was well.
	var reliefTurn atomic.Bool
	var background, writers sync.WaitGroup
	background.Go(func() { fastRelief(e, stop) })
	background.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(40 * time.Millisecond):
				if !reliefTurn.Load() {
					e.sweepAgedSegments(context.Background())
				}
			}
		}
	})

	var failed atomic.Bool
	report := func(err error) {
		if err != nil {
			failed.Store(true)
			t.Error(err)
		}
	}

	const pinned = 2 // per writer, each with a cursor. Retention does not survive a restart, so they start at the head.
	positions := make([][pinned]atomic.Int64, len(model))
	for w := range model {
		for i := range pinned {
			if !retained {
				break
			}
			m := model[w][i]
			positions[w][i].Store(int64(m.count))
			background.Go(func() { report(follow(e, m, &positions[w][i], stop)) })
		}
	}

	var refused atomic.Int64
	deadline := time.Now().Add(testPatience)
	for w := range model {
		ops := modelOps{e: e, rng: rand.New(rand.NewSource(rng.Int63())), refused: &refused}
		writers.Go(func() {
			for i := 0; i < 100 || e.WriteBudgetStats().PressureSeals == 0; i++ {
				if failed.Load() || time.Now().After(deadline) {
					return
				}
				if i >= 100 {
					reliefTurn.Store(true)
				}
				slot := ops.rng.Intn(len(model[w]))
				report(ops.step(&model[w][slot], slot < pinned))
			}
		})
	}
	writers.Wait()

	for w := range model {
		for i := range pinned {
			for retained && positions[w][i].Load() < int64(model[w][i].count) && !failed.Load() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if got := positions[w][i].Load(); retained && !failed.Load() && got != int64(model[w][i].count) {
				t.Errorf("the cursor on %s stopped at %d, want %d", model[w][i].name, got, model[w][i].count)
			}
		}
	}
	close(stop)
	background.Wait()
	stats := e.WriteBudgetStats()
	t.Logf("refused=%d early seals=%d", refused.Load(), stats.PressureSeals)
	if stats.PressureSeals == 0 {
		t.Error("the relief sealed nothing: the test proves nothing")
	}
	if t.Failed() {
		t.FailNow()
	}
}
