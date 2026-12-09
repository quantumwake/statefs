//go:build integration

package engine

import (
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// benchSample is one measurement window: N rows took D time.
type benchSample struct {
	Test           string
	Phase          string
	Namespace      string
	Window         int
	WindowRows     int
	CumulativeRows int
	DurationMs     float64
	RowsPerSec     float64
}

// benchReport accumulates per-window samples and writes raw CSV
// with running average and stddev columns.
type benchReport struct {
	samples []benchSample
}

func newBenchReport() *benchReport {
	return &benchReport{}
}

// Record adds a sample: windowRows processed in elapsed time.
func (r *benchReport) Record(test, phase, ns string, window, windowRows, cumulativeRows int, elapsed time.Duration) {
	ms := float64(elapsed.Microseconds()) / 1000.0
	rate := float64(windowRows) / elapsed.Seconds()
	r.samples = append(r.samples, benchSample{
		Test:           test,
		Phase:          phase,
		Namespace:      ns,
		Window:         window,
		WindowRows:     windowRows,
		CumulativeRows: cumulativeRows,
		DurationMs:     ms,
		RowsPerSec:     rate,
	})
}

// WriteCSV writes all raw samples with running avg/stddev of duration.
func (r *benchReport) WriteCSV(t *testing.T, path string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for CSV: %v", err)
	}

	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create CSV: %v", err)
	}
	defer f.Close()

	w := csv.NewWriter(f)
	defer w.Flush()

	w.Write([]string{
		"timestamp", "test", "phase", "namespace",
		"window", "window_rows", "cumulative_rows",
		"duration_ms", "rows_per_sec",
		"running_avg_ms", "running_stddev_ms",
	})

	ts := time.Now().Format("2006-01-02T15:04:05")

	// Running stats per test/phase/namespace.
	type statsKey struct{ test, phase, ns string }
	type running struct {
		n    int
		sum  float64
		sum2 float64
	}
	stats := map[statsKey]*running{}

	for _, s := range r.samples {
		k := statsKey{s.Test, s.Phase, s.Namespace}
		st, ok := stats[k]
		if !ok {
			st = &running{}
			stats[k] = st
		}
		st.n++
		st.sum += s.DurationMs
		st.sum2 += s.DurationMs * s.DurationMs

		avg := st.sum / float64(st.n)
		var sd float64
		if st.n > 1 {
			variance := st.sum2/float64(st.n) - avg*avg
			if variance < 0 {
				variance = 0
			}
			sd = math.Sqrt(variance)
		}

		w.Write([]string{
			ts, s.Test, s.Phase, s.Namespace,
			fmt.Sprintf("%d", s.Window),
			fmt.Sprintf("%d", s.WindowRows),
			fmt.Sprintf("%d", s.CumulativeRows),
			fmt.Sprintf("%.3f", s.DurationMs),
			fmt.Sprintf("%.0f", s.RowsPerSec),
			fmt.Sprintf("%.3f", avg),
			fmt.Sprintf("%.3f", sd),
		})
	}

	t.Logf("CSV written to %s", path)
}
