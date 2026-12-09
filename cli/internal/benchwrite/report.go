package benchwrite

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"text/tabwriter"
	"time"
)

// Report is a whole run.
type Report struct {
	Started     time.Time    `json:"started"`
	Finished    time.Time    `json:"finished"`
	Steps       []StepResult `json:"steps"`
	RowsSent    int64        `json:"rows_sent"`    // rows handed to a writer
	RowsWritten int64        `json:"rows_written"` // rows in 200 and 202 answers
	Bytes       int64        `json:"bytes"`        // request bytes of those answers
	StoppedBy   string       `json:"stopped_by,omitempty"`
	StopDetail  string       `json:"stop_detail,omitempty"`
}

// SafetyStop reports whether a rule on the server's answers (error rate
// or p99) ended the run, as opposed to a budget limit or Ctrl-C.
func (r Report) SafetyStop() bool {
	return r.StoppedBy == ErrErrorRate.Error() || r.StoppedBy == ErrP99.Error()
}

// WriteTable prints one line per step and kind of batch: async, sync, and
// their total when a step had both.
func WriteTable(w io.Writer, steps []StepResult) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "step\ttarget/s\tkind\tbatches\trows/s\tMB/s\tok\t202\t307\t413\trefused\t5xx\t4xx\ttimeout\tother\tmissed\tp50\tp90\tp99\tmax\t")
	for _, s := range steps {
		kinds := []struct {
			name string
			k    KindStats
		}{{"async", s.Async}, {"sync", s.Sync}}
		shown := 0
		for _, kind := range kinds {
			if kind.k.Batches() == 0 {
				continue
			}

			shown++
			writeRow(tw, s, kind.name, kind.k)
		}

		if shown == 0 || shown == 2 {
			writeRow(tw, s, "total", s.Total)
		}
	}

	tw.Flush()
}

func writeRow(w io.Writer, s StepResult, kind string, k KindStats) {
	target := "max"
	if s.TargetRate > 0 {
		target = strconv.Itoa(s.TargetRate)
	}

	c := k.Counts
	fmt.Fprintf(w, "%d\t%s\t%s\t%d\t%.0f\t%.2f\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t\n",
		s.Index+1, target, kind, k.Batches(), k.RowsPerSec, k.MBPerSec,
		c.OK, c.Unconfirmed, c.Redirects, c.TooLarge, c.Refused, c.Server, c.Client, c.Timeout, c.Other, s.Missed,
		fmtDur(k.Latency.P50), fmtDur(k.Latency.P90), fmtDur(k.Latency.P99), fmtDur(k.Latency.Max))
}

// WriteSummary prints the run's totals and why it stopped.
func WriteSummary(w io.Writer, r Report, namespace string) {
	elapsed := r.Finished.Sub(r.Started)
	fmt.Fprintf(w, "namespace     %s (kept: this tool deletes nothing)\n", namespace)
	fmt.Fprintf(w, "rows          %d written of %d sent, %.1f MB, in %s\n", r.RowsWritten, r.RowsSent, float64(r.Bytes)/1e6, elapsed.Round(time.Second))
	switch {
	case r.StoppedBy == "":
		fmt.Fprintln(w, "stopped       no: every step ran")
	case r.StopDetail == "":
		fmt.Fprintf(w, "stopped       %s\n", r.StoppedBy)
	default:
		fmt.Fprintf(w, "stopped       %s: %s\n", r.StoppedBy, r.StopDetail)
	}

	for _, s := range r.Steps {
		for _, class := range slices.Sorted(maps.Keys(s.FirstErrors)) {
			fmt.Fprintf(w, "  step %d first %s: %s\n", s.Index+1, class, s.FirstErrors[class])
		}
	}
}

// ProgressLine is one short line on a running step.
func ProgressLine(s Snapshot, steps int) string {
	target := "closed loop"
	if s.TargetRate > 0 {
		target = fmt.Sprintf("target %d rows/s", s.TargetRate)
	}

	t := s.Total
	return fmt.Sprintf("step %d/%d  %s  %s  achieved %.0f rows/s  ok %d  failed %d  p99 %s  in flight %d",
		s.Index+1, steps, s.Elapsed.Round(time.Second), target, t.RowsPerSec,
		t.Counts.OK+t.Counts.Unconfirmed, t.Counts.Failed(), fmtDur(t.Latency.P99), s.InFlight)
}

// fmtDur prints a latency short: 0.8ms, 12ms, 1.25s.
func fmtDur(d time.Duration) string {
	switch {
	case d == 0:
		return "-"
	case d < 10*time.Millisecond:
		return fmt.Sprintf("%.1fms", float64(d)/float64(time.Millisecond))
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	}

	return fmt.Sprintf("%.2fs", d.Seconds())
}
