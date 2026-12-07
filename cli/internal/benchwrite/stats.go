package benchwrite

import (
	"math"
	"slices"
	"sync"
	"time"
)

// Class is how one batch ended.
type Class int

const (
	ClassOK          Class = iota // 200: written
	ClassUnconfirmed              // 202: sync asked; leader-durable, the replica quorum did not confirm in time
	ClassTooLarge                 // 413: the batch is over the member's body limit
	ClassRefused                  // 429 or 503: the member refused (overload, budget, leadership not settled)
	ClassServer                   // any other 5xx
	ClassClient                   // any other 4xx (401, 403, 404, 423 cordoned, ...)
	ClassTimeout                  // no answer within the client timeout
	ClassOther                    // a transport error, or an answer the tool does not know
)

var classNames = [...]string{"ok", "unconfirmed_202", "too_large_413", "refused_429_503", "server_5xx", "client_4xx", "timeout", "other"}

func (c Class) String() string {
	if c < 0 || int(c) >= len(classNames) {
		return "other"
	}

	return classNames[c]
}

// Outcome is one batch's answer, as a Writer reports it.
type Outcome struct {
	Class     Class
	Status    int   // the final HTTP status (0 = no answer)
	Redirects int   // 307s answered (and followed) on the way
	Bytes     int64 // request body bytes of the accepted attempt
	Err       error
}

// Counts are a step's batches by how they ended, plus the 307s seen.
type Counts struct {
	OK          int64 `json:"ok"`
	Unconfirmed int64 `json:"unconfirmed_202"`
	TooLarge    int64 `json:"too_large_413"`
	Refused     int64 `json:"refused_429_503"`
	Server      int64 `json:"server_5xx"`
	Client      int64 `json:"client_4xx"`
	Timeout     int64 `json:"timeout"`
	Other       int64 `json:"other"`
	Redirects   int64 `json:"redirects_307"` // responses, not batches: a batch that followed one is still counted by its end
}

// Batches answers how many batches finished.
func (c Counts) Batches() int64 {
	return c.OK + c.Unconfirmed + c.Failed()
}

// Failed answers the batches that wrote nothing.
func (c Counts) Failed() int64 {
	return c.TooLarge + c.Refused + c.Server + c.Client + c.Timeout + c.Other
}

// FailedPct answers Failed as a share of Batches, in percent.
func (c Counts) FailedPct() float64 {
	n := c.Batches()
	if n == 0 {
		return 0
	}

	return 100 * float64(c.Failed()) / float64(n)
}

func (c *Counts) add(o Outcome) {
	c.Redirects += int64(o.Redirects)
	switch o.Class {
	case ClassOK:
		c.OK++
	case ClassUnconfirmed:
		c.Unconfirmed++
	case ClassTooLarge:
		c.TooLarge++
	case ClassRefused:
		c.Refused++
	case ClassServer:
		c.Server++
	case ClassClient:
		c.Client++
	case ClassTimeout:
		c.Timeout++
	default:
		c.Other++
	}
}

// Summary is a latency distribution.
type Summary struct {
	N   int           `json:"n"`
	P50 time.Duration `json:"p50_ns"`
	P90 time.Duration `json:"p90_ns"`
	P99 time.Duration `json:"p99_ns"`
	Max time.Duration `json:"max_ns"`
}

// Summarize answers the nearest-rank percentiles of samples. It sorts a
// copy; the caller's slice is left as it was.
func Summarize(samples []time.Duration) Summary {
	if len(samples) == 0 {
		return Summary{}
	}

	s := slices.Clone(samples)
	slices.Sort(s)
	return Summary{N: len(s), P50: Percentile(s, 50), P90: Percentile(s, 90), P99: Percentile(s, 99), Max: s[len(s)-1]}
}

// Percentile answers the nearest-rank p-th percentile of SORTED samples:
// the smallest sample with at least p percent of the samples at or below
// it. Zero for no samples.
func Percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}

	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	rank = max(1, min(rank, len(sorted)))
	return sorted[rank-1]
}

// KindStats are one kind of batch (async, sync, or both) in one step.
type KindStats struct {
	Counts      Counts  `json:"counts"`
	RowsWritten int64   `json:"rows_written"` // rows in 200 and 202 batches
	Bytes       int64   `json:"bytes"`        // request bytes of those batches
	RowsPerSec  float64 `json:"rows_per_sec"`
	MBPerSec    float64 `json:"mb_per_sec"`
	// Latency is from when the batch was due (open loop) or sent (closed
	// loop) to its answer: the latency a caller on that schedule saw.
	Latency Summary `json:"latency"`
	// Service is from the send to the answer: the server's share alone.
	Service Summary `json:"service"`
}

// Batches answers how many batches of this kind finished.
func (k KindStats) Batches() int64 { return k.Counts.Batches() }

// FailedPct answers the failed share of this kind, in percent.
func (k KindStats) FailedPct() float64 { return k.Counts.FailedPct() }

// StepResult is one step's measurements.
type StepResult struct {
	Index      int           `json:"index"`
	TargetRate int           `json:"target_rows_per_sec"` // 0 = closed loop
	Started    time.Time     `json:"started"`
	Elapsed    time.Duration `json:"elapsed_ns"`
	Due        int64         `json:"due_batches"`    // open loop: batches the schedule called for
	Sent       int64         `json:"sent_batches"`   // batches handed to a writer
	Missed     int64         `json:"missed_batches"` // open loop: due in the step, never sent (every writer busy)
	InFlight   int64         `json:"-"`
	Async      KindStats     `json:"async"`
	Sync       KindStats     `json:"sync"`
	Total      KindStats     `json:"total"`
	// FirstErrors keeps the first error text of each failed class, so a
	// report says WHY batches failed, not only how many.
	FirstErrors map[string]string `json:"first_errors,omitempty"`
}

// Snapshot is a running step, for a live display.
type Snapshot struct {
	StepResult
}

// kindRec gathers one kind's raw samples.
type kindRec struct {
	counts  Counts
	rows    int64
	bytes   int64
	latency []time.Duration
	service []time.Duration
}

func (k *kindRec) add(rows int, o Outcome, latency, service time.Duration) {
	k.counts.add(o)
	k.latency = append(k.latency, latency)
	k.service = append(k.service, service)
	if o.Class == ClassOK || o.Class == ClassUnconfirmed {
		k.rows += int64(rows)
		k.bytes += o.Bytes
	}
}

func (k *kindRec) stats(elapsed time.Duration) KindStats {
	s := KindStats{Counts: k.counts, RowsWritten: k.rows, Bytes: k.bytes, Latency: Summarize(k.latency), Service: Summarize(k.service)}
	if secs := elapsed.Seconds(); secs > 0 {
		s.RowsPerSec = float64(k.rows) / secs
		s.MBPerSec = float64(k.bytes) / 1e6 / secs
	}

	return s
}

// recorder gathers one step's samples from many goroutines.
type recorder struct {
	mu       sync.Mutex
	index    int
	rate     int
	start    time.Time
	due      int64
	sent     int64
	missed   int64
	done     int64
	async    kindRec
	sync     kindRec
	firstErr map[string]string
}

func newRecorder(index, rate int) *recorder {
	return &recorder{index: index, rate: rate, firstErr: map[string]string{}}
}

func (r *recorder) begin(start time.Time, due int64) {
	r.mu.Lock()
	r.start, r.due = start, due
	r.mu.Unlock()
}

func (r *recorder) dispatched() {
	r.mu.Lock()
	r.sent++
	r.mu.Unlock()
}

func (r *recorder) miss(n int64) {
	r.mu.Lock()
	r.missed += n
	r.mu.Unlock()
}

func (r *recorder) record(sync bool, rows int, o Outcome, latency, service time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done++
	k := &r.async
	if sync {
		k = &r.sync
	}

	k.add(rows, o, latency, service)
	if o.Err == nil || o.Class == ClassOK || o.Class == ClassUnconfirmed {
		return
	}

	if _, seen := r.firstErr[o.Class.String()]; !seen {
		r.firstErr[o.Class.String()] = truncate(o.Err.Error(), 240)
	}
}

// snapshot answers the step so far, measured up to now.
func (r *recorder) snapshot(now time.Time) Snapshot {
	return Snapshot{StepResult: r.result(now)}
}

// result answers the step's measurements, with rates over the time from
// the step's start to now.
func (r *recorder) result(now time.Time) StepResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	elapsed := now.Sub(r.start)
	both := kindRec{
		counts:  sumCounts(r.async.counts, r.sync.counts),
		rows:    r.async.rows + r.sync.rows,
		bytes:   r.async.bytes + r.sync.bytes,
		latency: append(slices.Clone(r.async.latency), r.sync.latency...),
		service: append(slices.Clone(r.async.service), r.sync.service...),
	}

	res := StepResult{
		Index: r.index, TargetRate: r.rate, Started: r.start, Elapsed: elapsed,
		Due: r.due, Sent: r.sent, Missed: r.missed, InFlight: r.sent - r.done,
		Async: r.async.stats(elapsed), Sync: r.sync.stats(elapsed), Total: both.stats(elapsed),
	}

	if len(r.firstErr) > 0 {
		res.FirstErrors = make(map[string]string, len(r.firstErr))
		for k, v := range r.firstErr {
			res.FirstErrors[k] = v
		}
	}

	return res
}

func sumCounts(a, b Counts) Counts {
	return Counts{
		OK: a.OK + b.OK, Unconfirmed: a.Unconfirmed + b.Unconfirmed, TooLarge: a.TooLarge + b.TooLarge,
		Refused: a.Refused + b.Refused, Server: a.Server + b.Server, Client: a.Client + b.Client,
		Timeout: a.Timeout + b.Timeout, Other: a.Other + b.Other, Redirects: a.Redirects + b.Redirects,
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "…"
}
