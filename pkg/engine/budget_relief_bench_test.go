package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// BenchmarkBudgetRelief measures one whole relief on a member with 10,000
// quiet namespaces of 20 rows, about 11 KiB each, that hold 80% of the write
// budget: how long the choice takes, how fast the segments seal, and what
// the appends of a busy namespace and the first append of a new one cost
// while it runs. It fsyncs like a member (interval), so the numbers depend
// on the disk. Run it alone:
//
//	go test ./pkg/engine -run '^$' -bench BudgetRelief -benchtime 1x
func BenchmarkBudgetRelief(b *testing.B) {
	const namespaces, rows = 10_000, 20
	for range b.N {
		b.StopTimer()
		cfg := reliefConfig(b.TempDir(), 1<<30)
		cfg.WALSync, cfg.WALSyncInterval = "interval", 100*time.Millisecond
		e, err := NewEngine(cfg, testLogger())
		if err != nil {
			b.Fatal(err)
		}
		e.stopWALSweeper()
		e.stopBudgetRelief()
		ctx := context.Background()
		for i := range namespaces {
			if _, err := e.Append(ctx, fmt.Sprintf("quiet-%05d", i), bigRecs(0, rows, 540)); err != nil {
				b.Fatal(err)
			}
		}
		ageSegments(e, time.Hour)
		held := budgetHeld(e)
		setBudget(e, held*5/4)

		busyBefore, newBefore := probeAppends(b, e, "before", time.After(3*time.Second))

		start := time.Now()
		use := e.writeBudget.takeUse()
		picks := e.choosePressureSeals(use, use.lowMark(), time.Now(), time.Time{})
		b.ReportMetric(float64(time.Since(start).Microseconds())/1000, "choose-ms")
		if len(picks) != reliefRoundSegments {
			b.Fatalf("picks = %d, want a full round", len(picks))
		}

		done := make(chan time.Time)
		var busyDuring, newDuring []time.Duration
		var probe sync.WaitGroup
		probe.Add(1)
		go func() {
			defer probe.Done()
			busyDuring, newDuring = probeAppends(b, e, "during", done)
		}()

		b.StartTimer()
		start = time.Now()
		relief := &budgetRelief{e: e}
		relief.check(ctx, time.Now())
		for relief.running {
			relief.check(ctx, time.Now())
		}
		took := time.Since(start)
		b.StopTimer()
		close(done)
		probe.Wait()

		sealed := e.WriteBudgetStats().PressureSeals
		b.ReportMetric(float64(sealed), "seals")
		b.ReportMetric(float64(sealed)/took.Seconds(), "seals/s")
		b.ReportMetric(float64(held-budgetHeld(e))/(1<<20)/took.Seconds(), "MiB-freed/s")
		b.ReportMetric(ms(busyBefore, 50), "busy-p50-before-ms")
		b.ReportMetric(ms(busyBefore, 99), "busy-p99-before-ms")
		b.ReportMetric(ms(busyDuring, 50), "busy-p50-during-ms")
		b.ReportMetric(ms(busyDuring, 99), "busy-p99-during-ms")
		b.ReportMetric(ms(newBefore, 99), "new-p99-before-ms")
		b.ReportMetric(ms(newDuring, 99), "new-p99-during-ms")
		b.ReportMetric(blockBytesPerSeal(b, cfg.LocalPath), "block-bytes")
		if err := e.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

// probeAppends appends 10 rows to one busy namespace, and every tenth time
// one row to a new namespace, until done; it answers both latencies.
func probeAppends(b *testing.B, e *Engine, prefix string, done <-chan time.Time) (busy, fresh []time.Duration) {
	timed := func(namespace string, n int) time.Duration {
		start := time.Now()
		if _, err := e.Append(context.Background(), namespace, makeRecs(0, n)); err != nil {
			b.Error(err)
		}
		return time.Since(start)
	}
	for i := 0; ; i++ {
		select {
		case <-done:
			return busy, fresh
		default:
		}

		busy = append(busy, timed("busy", 10))
		if i%10 == 0 {
			fresh = append(fresh, timed(fmt.Sprintf("%s-%06d", prefix, i), 1))
		}
		time.Sleep(time.Millisecond)
	}
}

// ms is the p-th percentile in milliseconds.
func ms(samples []time.Duration, p int) float64 {
	if len(samples) == 0 {
		return 0
	}

	slices.Sort(samples)
	return float64(samples[(len(samples)-1)*p/100].Microseconds()) / 1000
}

// blockBytesPerSeal is the mean size of the block files under root.
func blockBytesPerSeal(b *testing.B, root string) float64 {
	files, err := filepath.Glob(filepath.Join(root, "quiet-*", "blocks", "*.parquet"))
	if err != nil || len(files) == 0 {
		b.Fatalf("no block files under %s: %v", root, err)
	}

	var total int64
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			b.Fatal(err)
		}
		total += info.Size()
	}

	return float64(total) / float64(len(files))
}
