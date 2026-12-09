package benchwrite

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/types"
)

// fakeMember is a directory and a member in one httptest server: it routes
// every namespace to itself and answers state writes with answer.
type fakeMember struct {
	srv *httptest.Server

	answer func(w http.ResponseWriter, r *http.Request, n int64) // n = state write number, from 0

	writes      atomic.Int64 // state write requests
	rows        atomic.Int64 // rows in 200/202 answers
	syncWrites  atomic.Int64 // requests carrying X-Durability: sync
	inflight    atomic.Int64
	maxInflight atomic.Int64
}

func newFakeMember(t *testing.T, answer func(w http.ResponseWriter, r *http.Request, n int64)) *fakeMember {
	t.Helper()
	f := &fakeMember{answer: answer}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeMember) serve(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/v1/cluster/route/") {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"namespace":%q,"node_id":"group-a","primary":{"base_url":%q}}`,
			strings.TrimPrefix(r.URL.Path, "/api/v1/cluster/route/"), f.srv.URL)
		return
	}

	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/api/v1/state/") {
		http.NotFound(w, r)
		return
	}

	cur := f.inflight.Add(1)
	defer f.inflight.Add(-1)
	for {
		peak := f.maxInflight.Load()
		if cur <= peak || f.maxInflight.CompareAndSwap(peak, cur) {
			break
		}
	}

	var rows []types.Record
	if err := json.NewDecoder(r.Body).Decode(&rows); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}

	if r.Header.Get("X-Durability") == "sync" {
		f.syncWrites.Add(1)
	}

	n := f.writes.Add(1) - 1
	rec := &statusRecorder{ResponseWriter: w}
	f.answer(rec, r, n)
	if rec.status == 0 || rec.status == http.StatusOK || rec.status == http.StatusAccepted {
		f.rows.Add(int64(len(rows)))
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// ok answers a plain 200 append result.
func ok(w http.ResponseWriter, _ *http.Request, _ int64) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"position":0}`)
}

// slow answers 200 after d.
func slow(d time.Duration) func(http.ResponseWriter, *http.Request, int64) {
	return func(w http.ResponseWriter, r *http.Request, n int64) {
		time.Sleep(d)
		ok(w, r, n)
	}
}

// refuse answers a write-budget refusal, the way an overloaded member does.
func refuse(w http.ResponseWriter, _ *http.Request, _ int64) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "1")
	w.WriteHeader(http.StatusServiceUnavailable)
	fmt.Fprint(w, `{"error":"over write budget","code":"over_write_budget"}`)
}

// runner builds a Runner of conc ClientWriters against f.
func runner(t *testing.T, f *fakeMember, cfg Config) *Runner {
	t.Helper()
	c := client.New(f.srv.URL, "", &http.Client{Timeout: 5 * time.Second})
	Instrument(c, cfg.Concurrency)
	writers := make([]Writer, cfg.Concurrency)
	for i := range writers {
		w, err := NewClientWriter(context.Background(), c, "bench-test", cfg.SyncPct)
		if err != nil {
			t.Fatal(err)
		}

		writers[i] = w
	}

	if cfg.CheckEvery == 0 {
		cfg.CheckEvery = 20 * time.Millisecond
	}

	return &Runner{Config: cfg, Writers: writers, Rows: NewRowMaker("test", 256)}
}

// base is a plan with roomy limits; tests narrow what they test.
func base() Config {
	return Config{
		Mode: Open, Rates: []int{100}, Step: 500 * time.Millisecond, Batch: 10, Concurrency: 4,
		MaxErrorPct: 5, MaxP99: 5 * time.Second, MaxRows: 1_000_000, MaxDuration: time.Minute,
	}
}

func run(r *Runner) Report {
	return r.Run(context.Background(), context.Background())
}

func TestLadderRunsEachStepAtItsRate(t *testing.T) {
	f := newFakeMember(t, ok)
	cfg := base()
	cfg.Rates = []int{200, 400}
	rep := run(runner(t, f, cfg))

	if rep.StoppedBy != "" {
		t.Fatalf("stopped by %q (%s), want a full ladder", rep.StoppedBy, rep.StopDetail)
	}

	if len(rep.Steps) != 2 {
		t.Fatalf("%d steps, want 2", len(rep.Steps))
	}

	// 200 rows/s × 0.5 s / 10 rows = 10 batches; 400 rows/s = 20.
	for i, want := range []int64{10, 20} {
		s := rep.Steps[i]
		if s.TargetRate != cfg.Rates[i] || s.Due != want || s.Sent != want || s.Total.Counts.OK != want || s.Missed != 0 {
			t.Errorf("step %d: target %d due %d sent %d ok %d missed %d, want %d batches all ok",
				i+1, s.TargetRate, s.Due, s.Sent, s.Total.Counts.OK, s.Missed, want)
		}

		// The rate is measured over the step's whole window, so it matches
		// the target when the member keeps up.
		if r := s.Total.RowsPerSec / float64(s.TargetRate); s.Elapsed < cfg.Step || r < 0.85 || r > 1.02 {
			t.Errorf("step %d: %.0f rows/s over %s, want about %d", i+1, s.Total.RowsPerSec, s.Elapsed, s.TargetRate)
		}

		if s.Total.RowsWritten != want*10 || s.Total.Bytes <= 0 {
			t.Errorf("step %d: rows %d bytes %d", i+1, s.Total.RowsWritten, s.Total.Bytes)
		}
	}

	if got := f.rows.Load(); got != 300 || rep.RowsWritten != 300 || rep.RowsSent != 300 {
		t.Errorf("member got %d rows, report wrote %d sent %d; want 300", got, rep.RowsWritten, rep.RowsSent)
	}
}

// A slow member must not slow the schedule: batches keep coming due, wait
// for a free writer, and their wait counts in the latency.
func TestOpenLoopMeasuresFromWhenTheBatchWasDue(t *testing.T) {
	f := newFakeMember(t, slow(100*time.Millisecond))
	cfg := base()
	cfg.Concurrency, cfg.Batch, cfg.Rates, cfg.Step = 1, 1, []int{50}, 600*time.Millisecond // due every 20 ms
	rep := run(runner(t, f, cfg))

	s := rep.Steps[0]
	if s.Due != 30 {
		t.Fatalf("due %d, want 30", s.Due)
	}

	if s.Sent > 8 || s.Missed == 0 || s.Sent+s.Missed != s.Due {
		t.Errorf("sent %d missed %d of %d due: one writer at 100 ms cannot send them all", s.Sent, s.Missed, s.Due)
	}

	if f.maxInflight.Load() != 1 {
		t.Errorf("%d batches in flight at once, want at most 1", f.maxInflight.Load())
	}

	lat, svc := s.Total.Latency, s.Total.Service
	if svc.P50 < 100*time.Millisecond || lat.Max < 300*time.Millisecond || lat.P99 <= svc.P99 {
		t.Errorf("latency %+v, service %+v: latency must grow with the queue, service must not", lat, svc)
	}
}

func TestOpenLoopNeverPassesConcurrency(t *testing.T) {
	f := newFakeMember(t, slow(40*time.Millisecond))
	cfg := base()
	cfg.Concurrency, cfg.Batch, cfg.Rates = 3, 1, []int{500}
	rep := run(runner(t, f, cfg))

	if got := f.maxInflight.Load(); got > 3 || got < 2 {
		t.Errorf("peak in flight %d, want 2-3 (the cap is 3)", got)
	}

	if rep.Steps[0].Missed == 0 {
		t.Error("3 writers at 40 ms cannot carry 500 batches/s; want missed batches")
	}
}

func TestClosedLoopSendsBackToBack(t *testing.T) {
	f := newFakeMember(t, slow(10*time.Millisecond))
	cfg := base()
	cfg.Mode, cfg.Rates, cfg.Concurrency, cfg.Step = Closed, nil, 2, 300*time.Millisecond
	rep := run(runner(t, f, cfg))

	s := rep.Steps[0]
	if len(rep.Steps) != 1 || s.TargetRate != 0 || s.Due != 0 {
		t.Fatalf("steps %d target %d due %d: closed loop is one step with no schedule", len(rep.Steps), s.TargetRate, s.Due)
	}

	// 2 workers × 300 ms / ~10 ms ≈ 60 batches; allow for a slow runner.
	if ok := s.Total.Counts.OK; ok < 20 || ok > 70 {
		t.Errorf("%d batches ok, want about 60", ok)
	}
}

// Refusals stop the run at once, and each refused batch is ONE request:
// the tool reports a refusal, it does not retry it.
func TestRefusalsStopTheRunAndAreNotRetried(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(http.ResponseWriter, *http.Request, int64)
	}{
		{"503 over budget", refuse},
		{"429", func(w http.ResponseWriter, _ *http.Request, _ int64) {
			http.Error(w, "slow down", http.StatusTooManyRequests)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeMember(t, tc.answer)
			cfg := base()
			cfg.Rates, cfg.Step, cfg.MinSamples = []int{1000, 1000}, 2*time.Second, 5
			started := time.Now()
			rep := run(runner(t, f, cfg))

			if rep.StoppedBy != ErrErrorRate.Error() || !rep.SafetyStop() {
				t.Fatalf("stopped by %q, want %q", rep.StoppedBy, ErrErrorRate)
			}

			if len(rep.Steps) != 1 || time.Since(started) > time.Second {
				t.Errorf("%d steps in %s: the stop must come within the first step", len(rep.Steps), time.Since(started))
			}

			c := rep.Steps[0].Total.Counts
			if c.Refused == 0 || c.Refused != c.Batches() || f.writes.Load() != c.Batches() {
				t.Errorf("refused %d of %d batches in %d requests; want every batch refused once", c.Refused, c.Batches(), f.writes.Load())
			}

			if rep.Steps[0].FirstErrors["refused_429_503"] == "" {
				t.Error("the report keeps no text for the refusal")
			}
		})
	}
}

func TestP99RuleStopsTheRun(t *testing.T) {
	f := newFakeMember(t, slow(60*time.Millisecond))
	cfg := base()
	cfg.Rates, cfg.MaxP99, cfg.MinSamples = []int{1000, 2000}, 20*time.Millisecond, 3
	rep := run(runner(t, f, cfg))

	if rep.StoppedBy != ErrP99.Error() || len(rep.Steps) != 1 {
		t.Fatalf("stopped by %q after %d steps, want %q in step 1", rep.StoppedBy, len(rep.Steps), ErrP99)
	}

	if !strings.Contains(rep.StopDetail, "p99") {
		t.Errorf("detail %q does not name the p99", rep.StopDetail)
	}
}

// One bad batch out of a few at a step's end still counts: the end-of-step
// check needs no minimum sample.
func TestErrorRuleAtStepEndNeedsNoMinimum(t *testing.T) {
	f := newFakeMember(t, func(w http.ResponseWriter, r *http.Request, n int64) {
		if n == 0 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}

		ok(w, r, n)
	})
	cfg := base()
	cfg.Rates, cfg.Step = []int{40, 40}, 500*time.Millisecond // 2 batches a step
	rep := run(runner(t, f, cfg))

	if rep.StoppedBy != ErrErrorRate.Error() || len(rep.Steps) != 1 || rep.Steps[0].Total.Counts.Server != 1 {
		t.Fatalf("stopped by %q after %d steps (%+v), want the error rule in step 1", rep.StoppedBy, len(rep.Steps), rep.Steps[0].Total.Counts)
	}
}

func TestMaxRowsStopsBeforeTheLimit(t *testing.T) {
	f := newFakeMember(t, ok)
	cfg := base()
	cfg.Rates, cfg.MaxRows = []int{1000}, 55
	rep := run(runner(t, f, cfg))

	if rep.StoppedBy != ErrMaxRows.Error() || rep.SafetyStop() {
		t.Fatalf("stopped by %q, want %q", rep.StoppedBy, ErrMaxRows)
	}

	if rep.RowsSent != 50 || f.rows.Load() != 50 {
		t.Errorf("sent %d, member got %d; want 50 (one more batch of 10 would pass 55)", rep.RowsSent, f.rows.Load())
	}
}

func TestMaxDurationStopsTheRun(t *testing.T) {
	f := newFakeMember(t, ok)
	cfg := base()
	cfg.Rates, cfg.Step, cfg.MaxDuration = []int{100, 100}, 2*time.Second, 300*time.Millisecond
	started := time.Now()
	rep := run(runner(t, f, cfg))

	if rep.StoppedBy != ErrMaxDuration.Error() || len(rep.Steps) != 1 || time.Since(started) > time.Second {
		t.Fatalf("stopped by %q after %d steps in %s, want %q at 300 ms", rep.StoppedBy, len(rep.Steps), time.Since(started), ErrMaxDuration)
	}
}

// Ctrl-C: no new batch starts, the ones in flight finish and are counted.
func TestInterruptFinishesInFlightBatches(t *testing.T) {
	f := newFakeMember(t, slow(150*time.Millisecond))
	cfg := base()
	cfg.Rates, cfg.Step, cfg.Batch = []int{200}, 5*time.Second, 10
	stop, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	rep := runner(t, f, cfg).Run(stop, context.Background())

	if rep.StoppedBy != ErrInterrupted.Error() {
		t.Fatalf("stopped by %q, want %q", rep.StoppedBy, ErrInterrupted)
	}

	s := rep.Steps[0]
	if s.Sent == 0 || s.Total.Batches() != s.Sent || s.Total.Counts.OK != s.Sent || f.writes.Load() != s.Sent {
		t.Errorf("sent %d, finished %d, ok %d, member saw %d: every sent batch must finish and be counted",
			s.Sent, s.Total.Batches(), s.Total.Counts.OK, f.writes.Load())
	}
}

func TestSyncShareIsSpreadAndReportedApart(t *testing.T) {
	f := newFakeMember(t, func(w http.ResponseWriter, r *http.Request, n int64) {
		if r.Header.Get("X-Durability") == "sync" {
			w.WriteHeader(http.StatusAccepted) // quorum not confirmed in time
			return
		}

		ok(w, r, n)
	})
	cfg := base()
	cfg.Rates, cfg.Step, cfg.SyncPct, cfg.MaxErrorPct = []int{800}, 500*time.Millisecond, 25, 0
	rep := run(runner(t, f, cfg))

	s := rep.Steps[0]
	if rep.StoppedBy != "" || s.Sent != 40 {
		t.Fatalf("stopped by %q with %d sent; a 202 is not a failure", rep.StoppedBy, s.Sent)
	}

	if f.syncWrites.Load() != 10 || s.Sync.Counts.Unconfirmed != 10 || s.Async.Counts.OK != 30 || s.Sync.Counts.OK != 0 {
		t.Errorf("sync requests %d, sync %+v, async %+v; want 10 sync (all 202) and 30 async", f.syncWrites.Load(), s.Sync.Counts, s.Async.Counts)
	}

	if s.Sync.RowsWritten != 100 || s.Total.RowsWritten != 400 {
		t.Errorf("rows written sync %d total %d: a 202's rows exist (leader-durable)", s.Sync.RowsWritten, s.Total.RowsWritten)
	}
}

func TestWantSyncSpreadsEvenly(t *testing.T) {
	for _, pct := range []int{0, 1, 25, 33, 50, 99, 100} {
		got := 0
		for i := range int64(1000) {
			if wantSync(i, pct) {
				got++
			}
		}

		if got != pct*10 {
			t.Errorf("pct %d: %d of 1000 sync, want %d", pct, got, pct*10)
		}
	}
}

// Each answer lands in its class; a followed 307 is counted and the batch
// is still ok.
func TestClassifyAnswers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		answer    func(w http.ResponseWriter, r *http.Request, n int64, self string)
		sync      bool
		class     Class
		redirects int
	}{
		{"200", func(w http.ResponseWriter, r *http.Request, n int64, _ string) { ok(w, r, n) }, false, ClassOK, 0},
		{"307 then 200", func(w http.ResponseWriter, r *http.Request, n int64, self string) {
			if n == 0 {
				w.WriteHeader(http.StatusTemporaryRedirect)
				fmt.Fprintf(w, `{"leader_url":%q}`, self)
				return
			}
			ok(w, r, n)
		}, false, ClassOK, 1},
		{"202 sync", func(w http.ResponseWriter, _ *http.Request, _ int64, _ string) { w.WriteHeader(http.StatusAccepted) }, true, ClassUnconfirmed, 0},
		{"413", func(w http.ResponseWriter, _ *http.Request, _ int64, _ string) {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		}, false, ClassTooLarge, 0},
		{"503 budget", func(w http.ResponseWriter, r *http.Request, n int64, _ string) { refuse(w, r, n) }, false, ClassRefused, 0},
		{"500", func(w http.ResponseWriter, _ *http.Request, _ int64, _ string) { http.Error(w, "x", 500) }, false, ClassServer, 0},
		{"423", func(w http.ResponseWriter, _ *http.Request, _ int64, _ string) { http.Error(w, "cordoned", 423) }, false, ClassClient, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var self string
			f := newFakeMember(t, func(w http.ResponseWriter, r *http.Request, n int64) { tc.answer(w, r, n, self) })
			self = f.srv.URL
			c := client.New(f.srv.URL, "", &http.Client{Timeout: 5 * time.Second})
			Instrument(c, 1)
			pct := 0
			if tc.sync {
				pct = 100
			}

			w, err := NewClientWriter(context.Background(), c, "bench-test", pct)
			if err != nil {
				t.Fatal(err)
			}

			o := w.Write(context.Background(), NewRowMaker("t", 100).Batch(3), tc.sync)
			if o.Class != tc.class || o.Redirects != tc.redirects {
				t.Errorf("class %s redirects %d (err %v), want %s and %d", o.Class, o.Redirects, o.Err, tc.class, tc.redirects)
			}

			if (o.Class == ClassOK || o.Class == ClassUnconfirmed) && o.Bytes <= 0 {
				t.Errorf("an accepted batch reports %d bytes", o.Bytes)
			}
		})
	}
}

func TestClassifyTimeout(t *testing.T) {
	f := newFakeMember(t, slow(300*time.Millisecond))
	c := client.New(f.srv.URL, "", &http.Client{Timeout: 50 * time.Millisecond})
	Instrument(c, 1)
	w, err := NewClientWriter(context.Background(), c, "bench-test", 0)
	if err != nil {
		t.Fatal(err)
	}

	if o := w.Write(context.Background(), NewRowMaker("t", 100).Batch(1), false); o.Class != ClassTimeout {
		t.Errorf("class %s (err %v), want timeout", o.Class, o.Err)
	}
}

func TestPercentileNearestRank(t *testing.T) {
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	hundred := make([]time.Duration, 100)
	for i := range hundred {
		hundred[len(hundred)-1-i] = ms(i + 1) // reversed: Summarize must sort
	}

	for _, tc := range []struct {
		name string
		in   []time.Duration
		want Summary
	}{
		{"none", nil, Summary{}},
		{"one", []time.Duration{ms(7)}, Summary{N: 1, P50: ms(7), P90: ms(7), P99: ms(7), Max: ms(7)}},
		{"1..100", hundred, Summary{N: 100, P50: ms(50), P90: ms(90), P99: ms(99), Max: ms(100)}},
		{"ten", []time.Duration{ms(1), ms(2), ms(3), ms(4), ms(5), ms(6), ms(7), ms(8), ms(9), ms(1000)},
			Summary{N: 10, P50: ms(5), P90: ms(9), P99: ms(1000), Max: ms(1000)}},
	} {
		if got := Summarize(tc.in); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}

	if hundred[0] != ms(100) {
		t.Error("Summarize sorted the caller's slice")
	}
}

func TestRowMakerSizesRows(t *testing.T) {
	for _, size := range []int{512, 2048} {
		m := NewRowMaker("run-1", size)
		for range 50 {
			row := m.Row()
			b, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}

			if d := len(b) - size; d < -2 || d > 2 {
				t.Errorf("row-bytes %d: a row is %d bytes", size, len(b))
			}

			if row["run"] != "run-1" || row["meta"] == nil || row["tags"] == nil {
				t.Errorf("row %v lacks its fixed fields", row)
			}
		}
	}

	if _, padded := NewRowMaker("r", 10).Row()["payload"]; padded {
		t.Error("a row-bytes under the fixed fields still got a payload")
	}
}

func TestConfigValidateAndPlan(t *testing.T) {
	good := base()
	if err := good.Validate(); err != nil {
		t.Fatalf("base plan refused: %v", err)
	}

	for name, mut := range map[string]func(*Config){
		"mode":     func(c *Config) { c.Mode = "x" },
		"no rates": func(c *Config) { c.Rates = nil },
		"rate 0":   func(c *Config) { c.Rates = []int{0} },
		"batch":    func(c *Config) { c.Batch = 0 },
		"conc":     func(c *Config) { c.Concurrency = 0 },
		"sync":     func(c *Config) { c.SyncPct = 101 },
		"p99":      func(c *Config) { c.MaxP99 = 0 },
		"rows":     func(c *Config) { c.MaxRows = 0 },
	} {
		c := base()
		mut(&c)
		if c.Validate() == nil {
			t.Errorf("%s: an invalid plan was accepted", name)
		}
	}

	c := base()
	c.Rates, c.Step, c.MaxDuration = []int{100, 500, 1000}, 30*time.Second, 5*time.Minute
	if got := c.PlannedRows(); got != 48000 {
		t.Errorf("planned %d rows, want 48000", got)
	}

	c.MaxDuration = 45 * time.Second // the second step is cut to 15 s
	if got := c.PlannedRows(); got != 3000+7500 {
		t.Errorf("planned %d rows under a 45 s limit, want 10500", got)
	}

	c.MaxRows = 1000
	if got := c.PlannedRows(); got != 1000 {
		t.Errorf("planned %d rows under --max-rows 1000", got)
	}
}

func TestStopReasonKeepsTheFirstCause(t *testing.T) {
	stop, cancelStop := context.WithCancel(context.Background())
	run, cancel := context.WithCancelCause(stop)
	cancel(ErrP99)
	cancelStop()
	if got, _ := stopReason(run, ""); got != ErrP99.Error() {
		t.Errorf("rule then Ctrl-C: stop reason %q, want %q", got, ErrP99)
	}

	stop, cancelStop = context.WithCancel(context.Background())
	run, cancel = context.WithCancelCause(stop)
	defer cancel(nil)
	cancelStop()
	if got, _ := stopReason(run, ""); got != ErrInterrupted.Error() {
		t.Errorf("Ctrl-C: stop reason %q, want %q", got, ErrInterrupted)
	}

	if got, _ := stopReason(context.Background(), ""); got != "" {
		t.Errorf("a finished run has stop reason %q", got)
	}
}

// The plan and the run share one schedule: the run never sends more
// batches than the plan prints (a truncated interval once added one).
func TestPlanMatchesSchedule(t *testing.T) {
	for _, tc := range []struct {
		rate, batch int
		step        time.Duration
		want        int64
	}{
		{3000, 100, 30 * time.Second, 900},
		{100, 1000, 30 * time.Second, 3},
		{150, 100, time.Second, 2},
		{10000, 100, 30 * time.Second, 3000},
		{7, 3, 10 * time.Second, 24},
	} {
		if got := dueBatches(tc.rate, tc.batch, tc.step); got != tc.want {
			t.Errorf("dueBatches(%d, %d, %s) = %d, want %d", tc.rate, tc.batch, tc.step, got, tc.want)
		}

		last := dueAt(tc.want-1, tc.rate, tc.batch)
		if last >= tc.step || dueAt(tc.want, tc.rate, tc.batch) < tc.step {
			t.Errorf("rate %d batch %d: batch %d due at %s, batch %d at %s; step %s",
				tc.rate, tc.batch, tc.want-1, last, tc.want, dueAt(tc.want, tc.rate, tc.batch), tc.step)
		}

		c := base()
		c.Rates, c.Batch, c.Step = []int{tc.rate}, tc.batch, tc.step
		if got := c.PlannedRows(); got != tc.want*int64(tc.batch) {
			t.Errorf("rate %d batch %d: plan %d rows, schedule %d", tc.rate, tc.batch, got, tc.want*int64(tc.batch))
		}
	}
}

// leaderMoving answers a plain 503 (no budget code): the SDK reads it as
// leadership in motion and re-sends after a backoff.
func leaderMoving(w http.ResponseWriter, _ *http.Request, _ int64) {
	http.Error(w, "no leader", http.StatusServiceUnavailable)
}

// After a stop, a batch's attempt in flight finishes but the SDK's re-send
// is not sent: the member sees one request per batch.
func TestNoResendAfterStop(t *testing.T) {
	f := newFakeMember(t, leaderMoving)
	cfg := base()
	cfg.Concurrency, cfg.Batch, cfg.Rates, cfg.Step = 1, 10, []int{10}, 5*time.Second // one batch at t=0
	stop, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel) // during the SDK's first 300 ms backoff
	started := time.Now()
	rep := runner(t, f, cfg).Run(stop, context.Background())

	if f.writes.Load() != 1 || time.Since(started) > 2*time.Second {
		t.Fatalf("%d requests in %s; want 1, the re-send dropped after the stop", f.writes.Load(), time.Since(started))
	}

	c := rep.Steps[0].Total.Counts
	if c.Refused != 1 || c.Batches() != 1 {
		t.Errorf("counts %+v; want the one batch classed refused (its 503)", c)
	}
}

// BatchTimeout bounds a whole batch, re-sends included.
func TestBatchTimeoutBoundsResends(t *testing.T) {
	f := newFakeMember(t, leaderMoving)
	cfg := base()
	cfg.Concurrency, cfg.Batch, cfg.Rates, cfg.Step, cfg.BatchTimeout = 1, 10, []int{10}, time.Second, 400*time.Millisecond
	started := time.Now()
	rep := run(runner(t, f, cfg))

	c := rep.Steps[0].Total.Counts
	if c.Timeout != 1 || f.writes.Load() > 2 || time.Since(started) > 2*time.Second {
		t.Errorf("counts %+v, %d requests in %s; want one timeout within 400 ms", c, f.writes.Load(), time.Since(started))
	}
}
