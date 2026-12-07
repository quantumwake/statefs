// Package benchwrite measures how fast one statefs namespace takes writes,
// and how slowly it answers while it does. It is the engine behind
// `statefs bench write`; the verb binds a client and prints the report.
//
// A run is a LADDER of steps. Each step holds one target rate for a fixed
// time, and the next step raises it. Two ways to load a step:
//
//   - Open loop (the default). Batches ARRIVE on a fixed schedule, whether
//     or not the server kept up. A batch's latency is measured from the
//     time it was due to start, not from the time it was sent, so a slow
//     server cannot hide its slowness by delaying the next request
//     (coordinated omission). At most Concurrency batches are in flight;
//     when all of them are busy, a due batch waits, and its wait counts.
//     A batch still waiting when its step ends is not sent: it counts as
//     missed.
//   - Closed loop. Concurrency workers send batches back to back, as fast
//     as the server answers. There is one step and no target rate.
//
// The run stops AT ONCE, and keeps what it measured, when any rule trips:
//
//   - the share of failed batches in the step is above MaxErrorPct
//     (refusals count: an overloaded member refuses, and the tool reports
//     the refusal instead of retrying it);
//   - the step's p99 batch latency is above MaxP99;
//   - MaxRows rows were sent, or MaxDuration passed;
//   - the caller cancels the context (Ctrl-C).
//
// "At once" means no new batch starts. Batches already in flight finish
// their current attempt (each batch is bounded by BatchTimeout, and no
// batch is re-sent after the stop), so every row the tool sent is
// accounted for in the report.
//
// The package writes rows and never deletes anything.
package benchwrite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// Mode is how a step is loaded.
type Mode string

const (
	// Open is a constant arrival rate (see the package comment).
	Open Mode = "open"
	// Closed is back-to-back sends from Concurrency workers.
	Closed Mode = "closed"
)

// Config is one run's plan and its stop limits.
type Config struct {
	Mode        Mode          `json:"mode"`
	Rates       []int         `json:"rates_rows_per_sec,omitempty"` // target rows/s, one per step (open loop)
	Step        time.Duration `json:"step_ns"`                      // how long each step lasts
	Batch       int           `json:"batch_rows"`                   // rows per append
	Concurrency int           `json:"concurrency"`                  // batches in flight at most
	SyncPct     int           `json:"sync_pct"`                     // share of batches that ask for sync durability, 0-100

	MaxErrorPct float64       `json:"max_error_pct"`   // stop when a step's failed share is above this (percent)
	MaxP99      time.Duration `json:"max_p99_ns"`      // stop when a step's p99 batch latency is above this
	MaxRows     int64         `json:"max_rows"`        // stop before sending more rows than this
	MaxDuration time.Duration `json:"max_duration_ns"` // stop after this much time in total

	// MinSamples is how many batches a step must finish before the error
	// and p99 rules are checked mid-step. At the step's end the rules are
	// checked on whatever finished. Zero takes 20.
	MinSamples int `json:"min_samples"`

	// CheckEvery is how often the rules are checked mid-step, and how
	// often Progress is called. Zero takes 250 ms.
	CheckEvery time.Duration `json:"-"`

	// BatchTimeout bounds one batch from send to answer, every attempt
	// and backoff included (the SDK may re-send a batch when leadership
	// moves). Zero leaves only the HTTP client's per-attempt timeout.
	BatchTimeout time.Duration `json:"batch_timeout_ns"`
}

// Validate refuses a plan that cannot run.
func (c Config) Validate() error {
	switch {
	case c.Mode != Open && c.Mode != Closed:
		return fmt.Errorf("mode must be %q or %q, not %q", Open, Closed, c.Mode)
	case c.Mode == Open && len(c.Rates) == 0:
		return errors.New("an open-loop run needs at least one rate")
	case c.Step <= 0:
		return errors.New("the step time must be above zero")
	case c.Batch <= 0:
		return errors.New("the batch size must be above zero")
	case c.Concurrency <= 0:
		return errors.New("the concurrency must be above zero")
	case c.SyncPct < 0 || c.SyncPct > 100:
		return fmt.Errorf("the sync share must be 0-100, not %d", c.SyncPct)
	case c.MaxErrorPct < 0 || c.MaxErrorPct > 100:
		return fmt.Errorf("the error limit must be 0-100, not %g", c.MaxErrorPct)
	case c.MaxP99 <= 0 || c.MaxRows <= 0 || c.MaxDuration <= 0:
		return errors.New("every stop limit (p99, rows, duration) must be above zero")
	}

	for _, r := range c.Rates {
		if r <= 0 {
			return fmt.Errorf("every rate must be above zero, not %d", r)
		}
	}

	return nil
}

// Steps answers the target rate of each step; 0 means closed loop.
func (c Config) Steps() []int {
	if c.Mode == Closed {
		return []int{0}
	}

	return c.Rates
}

// PlannedRows answers how many rows the plan sends at most: every open-loop
// step at its full rate, capped by MaxRows. A closed-loop run has no rate,
// so its plan is MaxRows.
func (c Config) PlannedRows() int64 {
	if c.Mode == Closed {
		return c.MaxRows
	}

	var total int64
	var elapsed time.Duration
	for _, r := range c.Rates {
		if elapsed >= c.MaxDuration {
			break
		}

		d := min(c.Step, c.MaxDuration-elapsed)
		total += dueBatches(r, c.Batch, d) * int64(c.Batch)
		elapsed += c.Step
	}

	return min(total, c.MaxRows)
}

// dueBatches answers how many batches an open-loop step of length d at
// rate rows/s calls for: one every batch/rate seconds, starting at 0,
// while the start time is inside the step. The plan and the run use this
// one formula, so the run never sends more than the plan prints.
func dueBatches(rate, batch int, d time.Duration) int64 {
	exact := d.Seconds() * float64(rate) / float64(batch)
	return int64(math.Ceil(exact - 1e-9))
}

// dueAt answers when batch i of a step is due, measured from the step's
// start.
func dueAt(i int64, rate, batch int) time.Duration {
	return time.Duration(float64(i) * float64(batch) / float64(rate) * float64(time.Second))
}

// Writer sends one batch and says how it went. One Writer per worker: the
// engine never calls one Writer from two goroutines at once.
type Writer interface {
	Write(ctx context.Context, rows []types.Record, sync bool) Outcome
}

// Stop reasons. A run that finished its ladder has none.
var (
	ErrErrorRate   = errors.New("error rate above the limit")
	ErrP99         = errors.New("p99 latency above the limit")
	ErrMaxRows     = errors.New("row limit reached")
	ErrMaxDuration = errors.New("time limit reached")
	ErrInterrupted = errors.New("interrupted")
)

// Runner runs one ladder.
type Runner struct {
	Config  Config
	Writers []Writer // len == Config.Concurrency
	Rows    *RowMaker

	// Progress, when set, is called every CheckEvery with the running
	// step (for a live display). It must return quickly.
	Progress func(Snapshot)
}

// Run executes the ladder. stop ends the run gracefully: no new batch
// starts and in-flight batches finish. Requests run under reqCtx, so
// cancelling reqCtx too abandons in-flight batches (a second Ctrl-C).
func (r *Runner) Run(stop, reqCtx context.Context) Report {
	cfg := r.Config
	if cfg.MinSamples <= 0 {
		cfg.MinSamples = 20
	}

	if cfg.CheckEvery <= 0 {
		cfg.CheckEvery = 250 * time.Millisecond
	}

	run, cancel := context.WithCancelCause(stop)
	defer cancel(nil)
	limit := time.AfterFunc(cfg.MaxDuration, func() { cancel(ErrMaxDuration) })
	defer limit.Stop()

	rep := Report{Started: time.Now()}
	e := &engine{cfg: cfg, writers: r.Writers, rows: r.Rows, run: run, cancel: cancel, req: reqCtx, progress: r.Progress}
	for i, rate := range cfg.Steps() {
		if run.Err() != nil {
			break
		}

		st := e.step(i, rate)
		rep.Steps = append(rep.Steps, st)
	}

	rep.Finished = time.Now()
	rep.RowsSent = e.sent.Load()
	rep.StoppedBy, rep.StopDetail = stopReason(run, e.detail())
	for _, st := range rep.Steps {
		rep.RowsWritten += st.Total.RowsWritten
		rep.Bytes += st.Total.Bytes
	}

	return rep
}

// stopReason names why the run ended ("" = it finished the ladder). The
// first cause wins: a rule that fired before a Ctrl-C is still the reason.
// A cancelled parent (the caller's stop) carries context.Canceled.
func stopReason(run context.Context, detail string) (string, string) {
	if run.Err() == nil {
		return "", ""
	}

	cause := context.Cause(run)
	if errors.Is(cause, context.Canceled) {
		cause = ErrInterrupted
	}

	return cause.Error(), detail
}

// engine is one run's moving parts.
type engine struct {
	cfg      Config
	writers  []Writer
	rows     *RowMaker
	run      context.Context
	cancel   context.CancelCauseFunc
	req      context.Context
	progress func(Snapshot)

	sent    atomic.Int64 // rows handed to a writer
	batches atomic.Int64 // batches handed to a writer (sync spread)

	mu         sync.Mutex
	stopDetail string
}

func (e *engine) detail() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stopDetail
}

// trip stops the run for a rule, keeping the first reason given.
func (e *engine) trip(cause error, detail string) {
	e.mu.Lock()
	if e.stopDetail == "" && e.run.Err() == nil {
		e.stopDetail = detail
	}
	e.mu.Unlock()
	e.cancel(cause)
}

// claim reserves one batch's rows against MaxRows; false trips the limit.
func (e *engine) claim() bool {
	n := int64(e.cfg.Batch)
	if e.sent.Add(n) <= e.cfg.MaxRows {
		return true
	}

	e.sent.Add(-n)
	e.trip(ErrMaxRows, fmt.Sprintf("%d rows sent; one more batch would pass --max-rows %d", e.sent.Load(), e.cfg.MaxRows))
	return false
}

// wantSync spreads the sync share evenly over the batches: batch i asks
// for sync when floor((i+1)·p/100) > floor(i·p/100).
func wantSync(i int64, pct int) bool {
	return (i+1)*int64(pct)/100 > i*int64(pct)/100
}

// step runs one step and answers its result.
func (e *engine) step(index, rate int) StepResult {
	rec := newRecorder(index, rate)
	done := make(chan struct{})
	watch := sync.WaitGroup{}
	watch.Go(func() { e.watch(rec, done) })

	if rate == 0 {
		e.closedLoop(rec)
	} else {
		e.openLoop(rec, rate)
	}

	close(done)
	watch.Wait()
	res := rec.result(time.Now())
	if e.run.Err() == nil {
		e.checkRules(res, 1)
	}

	return res
}

// watch checks the rules and reports progress while a step runs.
func (e *engine) watch(rec *recorder, done <-chan struct{}) {
	t := time.NewTicker(e.cfg.CheckEvery)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}

		snap := rec.snapshot(time.Now())
		if e.progress != nil {
			e.progress(snap)
		}

		if e.run.Err() == nil {
			e.checkRules(snap.StepResult, e.cfg.MinSamples)
		}
	}
}

// checkRules trips the run when the step broke the error or p99 limit,
// given at least minSamples finished batches.
func (e *engine) checkRules(s StepResult, minSamples int) {
	n := s.Total.Batches()
	if n == 0 || n < int64(minSamples) {
		return
	}

	if pct := s.Total.FailedPct(); pct > e.cfg.MaxErrorPct {
		e.trip(ErrErrorRate, fmt.Sprintf("step %d: %.1f%% of %d batches failed (limit %g%%)", s.Index+1, pct, n, e.cfg.MaxErrorPct))
		return
	}

	if p99 := s.Total.Latency.P99; p99 > e.cfg.MaxP99 {
		e.trip(ErrP99, fmt.Sprintf("step %d: p99 %s (limit %s)", s.Index+1, fmtDur(p99), e.cfg.MaxP99))
	}
}

// openLoop sends batches on a fixed schedule for one step.
func (e *engine) openLoop(rec *recorder, rate int) {
	start := time.Now()
	end := start.Add(e.cfg.Step)
	due := dueBatches(rate, e.cfg.Batch, e.cfg.Step)
	rec.begin(start, due)

	free := make(chan Writer, len(e.writers))
	for _, w := range e.writers {
		free <- w
	}

	stepEnd := time.NewTimer(e.cfg.Step)
	defer stepEnd.Stop()
	var inflight sync.WaitGroup
	defer inflight.Wait()

	for i := int64(0); i < due; i++ {
		intended := start.Add(dueAt(i, rate, e.cfg.Batch))
		if !intended.Before(end) {
			rec.miss(due - i)
			return
		}

		if !e.sleepUntil(intended) {
			return
		}

		var w Writer
		select {
		case w = <-free:
		case <-e.run.Done():
			return
		case <-stepEnd.C:
			rec.miss(due - i) // due in this step, never sent
			return
		}

		// select chooses at random among ready cases: a free writer does
		// not outrank a stop or the step's end.
		if e.run.Err() != nil {
			return
		}

		if !time.Now().Before(end) {
			rec.miss(due - i)
			return
		}

		if !e.claim() {
			return
		}

		rec.dispatched()
		inflight.Go(func() {
			defer func() { free <- w }()
			e.send(rec, w, intended)
		})
	}

	// Every arrival is out; the step still lasts its full time, so its
	// rate is measured over the schedule's window, not a shorter one.
	e.sleepUntil(end)
}

// sleepUntil waits for t; false when the run stopped first.
func (e *engine) sleepUntil(t time.Time) bool {
	d := time.Until(t)
	if d <= 0 {
		return e.run.Err() == nil
	}

	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-e.run.Done():
		return false
	}
}

// closedLoop runs Concurrency workers back to back for one step.
func (e *engine) closedLoop(rec *recorder) {
	start := time.Now()
	rec.begin(start, 0)
	step, cancel := context.WithDeadline(e.run, start.Add(e.cfg.Step))
	defer cancel()

	var workers sync.WaitGroup
	for _, w := range e.writers {
		workers.Go(func() {
			for step.Err() == nil && e.claim() {
				rec.dispatched()
				e.send(rec, w, time.Now())
			}
		})
	}

	workers.Wait()
}

// send writes one batch and records it. intended is when the batch was due
// (open loop) or sent (closed loop); latency is measured from it.
func (e *engine) send(rec *recorder, w Writer, intended time.Time) {
	seq := e.batches.Add(1) - 1
	sync := wantSync(seq, e.cfg.SyncPct)
	rows := e.rows.Batch(e.cfg.Batch)
	ctx := withHalt(e.req, e.run.Done())
	if e.cfg.BatchTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.cfg.BatchTimeout)
		defer cancel()
	}

	began := time.Now()
	out := w.Write(ctx, rows, sync)
	now := time.Now()
	rec.record(sync, len(rows), out, now.Sub(intended), now.Sub(began))
}
