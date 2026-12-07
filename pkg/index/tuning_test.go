package index

// The sweep behind the Pebble options openStore sets. It appends two
// million rows through the tap under one Pebble configuration and prints
// the rate, the latency, and what the store did about it, so a proposed
// option can be shown to be worth its cost rather than argued for.
//
// It is a test rather than a benchmark because each case takes seconds and
// nothing should run it by accident; it is skipped unless TUNE names a
// case (or "all"):
//
//	TUNE=all go test -count=1 ./pkg/index/ -run TestStoreTuning -v
//	TUNE=pebble-defaults go test -count=1 ./pkg/index/ -run TestStoreTuning -v
//
// Always pass -count=1: the cases read the environment, so Go's test cache
// will happily replay a previous run's numbers.
//
// TUNE_ASCENDING makes every indexed column ascend with the position,
// which is the control for how much of what is left is the memtable
// skiplist descending for a key that jumps rather than following on from
// the last one.

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/quantumwake/statefs/pkg/types"
)

var tuneAscending = os.Getenv("TUNE_ASCENDING") != ""

// tuneRecords is one batch of the rows demos/index-bench generates, minus
// the vector: a unique id, one of users users, and the position.
func tuneRecords(first, count, users int) []types.Record {
	records := make([]types.Record, count)
	for offset := range records {
		position := first + offset
		identifier := "id-" + strconv.Itoa(position)
		user := "user-" + strconv.Itoa(position%users)
		if tuneAscending {
			identifier = fmt.Sprintf("id-%012d", position)
			user = fmt.Sprintf("user-%012d", position/users)
		}

		records[offset] = types.Record{"id": identifier, "user": user, "seq": int64(position)}
	}

	return records
}

// tuneRun appends rows through the tap under options and prints one row of
// the table: the rate, the batch latency, and the store's own counters.
func tuneRun(t *testing.T, name string, rows, batch int, options Options) {
	t.Helper()
	maintainer, err := Open(context.Background(), t.TempDir(), benchDefinitions(), emptyScanner{}, options)
	if err != nil {
		t.Fatal(err)
	}

	defer maintainer.Close()
	latencies := make([]time.Duration, 0, rows/batch+1)
	started := time.Now()
	for first := 0; first < rows; first += batch {
		records := tuneRecords(first, min(batch, rows-first), 1000)
		at := time.Now()
		if err := maintainer.OnAppend(int64(first), records); err != nil {
			t.Fatal(err)
		}

		latencies = append(latencies, time.Since(at))
	}

	elapsed := time.Since(started)
	metrics := maintainer.StoreMetrics()
	sort.Slice(latencies, func(left, right int) bool { return latencies[left] < latencies[right] })
	fmt.Printf("%-24s %8.0f rows/s  p50 %8s  p99 %8s  stalls %2d/%7s  flush %3d/%6.1fMB  compact %3d/%7.1fMB/%7s  disk %6.1fMB\n",
		name, float64(rows)/elapsed.Seconds(),
		latencies[len(latencies)/2].Round(time.Microsecond),
		latencies[len(latencies)*99/100].Round(time.Microsecond),
		metrics.WriteStalls, metrics.WriteStallDuration.Round(time.Millisecond),
		metrics.Flushes, float64(metrics.FlushedBytes)/1e6,
		metrics.Compactions, float64(metrics.CompactedBytes)/1e6, metrics.CompactionDuration.Round(time.Millisecond),
		float64(metrics.DiskBytes)/1e6)
}

// tuningCases are the configurations the sweep compares. "shipped" is what
// openStore does today; every other case differs from it in one thing, so
// the table reads as one column of consequences.
func tuningCases() map[string]Options {
	return map[string]Options{
		"shipped": {},
		"pebble-defaults": {tune: func(options *pebble.Options) {
			options.L0CompactionThreshold, options.L0StopWritesThreshold = 4, 12
			options.CompactionConcurrencyRange = func() (int, int) { return 1, 1 }
		}},

		"l0-8": {tune: func(options *pebble.Options) {
			options.L0CompactionThreshold, options.L0StopWritesThreshold = 8, 24
		}},
		"l0-32": {tune: func(options *pebble.Options) {
			options.L0CompactionThreshold, options.L0StopWritesThreshold = 32, 96
		}},
		"l0-file-threshold-1500": {tune: func(options *pebble.Options) {
			options.L0CompactionFileThreshold = 1500
		}},

		"memtable-16MiB": {MemTableBytes: 16 << 20},
		"memtable-32MiB": {MemTableBytes: 32 << 20},
		"memtable-64MiB": {MemTableBytes: 64 << 20},
		"memtable-stop-8": {tune: func(options *pebble.Options) {
			options.MemTableStopWritesThreshold = 8
		}},

		"compactions-1": {tune: func(options *pebble.Options) {
			options.CompactionConcurrencyRange = func() (int, int) { return 1, 1 }
		}},
		"compactions-2-4": {tune: func(options *pebble.Options) {
			options.CompactionConcurrencyRange = func() (int, int) { return 2, 4 }
		}},

		"no-compression": {tune: func(options *pebble.Options) {
			options.ApplyCompressionSettings(func() pebble.DBCompressionSettings { return pebble.DBCompressionNone })
		}},
		"block-size-16k": {tune: func(options *pebble.Options) {
			for level := range options.Levels {
				options.Levels[level].BlockSize = 16 << 10
			}
		}},
		"target-file-16MiB": {tune: func(options *pebble.Options) {
			for level := range options.TargetFileSizes {
				options.TargetFileSizes[level] = 16 << 20
			}
		}},
		"lbase-8MiB":   {tune: func(options *pebble.Options) { options.LBaseMaxBytes = 8 << 20 }},
		"lbase-256MiB": {tune: func(options *pebble.Options) { options.LBaseMaxBytes = 256 << 20 }},

		"bytes-per-sync-off": {tune: func(options *pebble.Options) { options.BytesPerSync = 0 }},
		"no-block-cache":     {tune: func(options *pebble.Options) { options.CacheSize = 1 << 20 }},
	}
}

func TestStoreTuning(t *testing.T) {
	wanted := os.Getenv("TUNE")
	if wanted == "" {
		t.Skip("set TUNE to a case name, or all, to sweep the store's Pebble options")
	}

	const rows, batch = 2_000_000, 1000
	cases := tuningCases()
	names := make([]string, 0, len(cases))
	for name := range cases {
		if wanted != "all" && name != wanted {
			continue
		}

		names = append(names, name)
	}

	if len(names) == 0 {
		t.Fatalf("no tuning case named %q", wanted)
	}

	sort.Strings(names)
	for _, name := range names {
		tuneRun(t, name, rows, batch, cases[name])
	}
}
