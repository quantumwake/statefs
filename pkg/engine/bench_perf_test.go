package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// Append-throughput knobs: a realistic batched ingest of state-sized records, so
// the byte throughput (MB/s → GB/s) is meaningful, not an artifact of tiny rows.
const (
	throughputBatch    = 100 // rows per Append call
	throughputRowBytes = 512 // representative per-row payload (a "v" string)
)

// makeSizedRecs builds n records each carrying a fixed ~payloadBytes value so
// logical input bytes (for SetBytes/MB-per-s) are predictable.
func makeSizedRecs(n, payloadBytes int) []types.Record {
	v := strings.Repeat("x", payloadBytes)
	out := make([]types.Record, n)
	for i := range out {
		out[i] = types.Record{"i": int64(i), "v": v}
	}
	return out
}

// BenchmarkAppendThroughput is the sustained SINGLE-namespace WAL ingest ceiling
// (append → memtable → rotate → background seal). One namespace is one writer
// (per-state serialization), so this is the per-state-id ceiling. Swept across the
// WALSync durability modes — the dominant throughput lever. SetBytes makes the
// framework report MB/s (logical input bytes); rows/s is the write rate ("wps").
func BenchmarkAppendThroughput(b *testing.B) {
	recs := makeSizedRecs(throughputBatch, throughputRowBytes)
	for _, syncMode := range []string{"always", "interval", "off"} {
		b.Run("walsync="+syncMode, func(b *testing.B) {
			cfg := walConfig(b.TempDir())
			cfg.WALSync = syncMode
			cfg.MaxRowsPerFile = 10_000
			cfg.MaxPendingSegments = 64
			e, err := NewEngine(cfg, testLogger())
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			ctx := context.Background()
			b.SetBytes(int64(throughputBatch * throughputRowBytes))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := e.Append(ctx, "ns", recs); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if secs := b.Elapsed().Seconds(); secs > 0 {
				b.ReportMetric(float64(b.N)*float64(throughputBatch)/secs, "rows/s")
			}
		})
	}
}

// BenchmarkAppendConcurrency is the headline measure: TOTAL WAL ingest under high
// concurrency across MANY namespaces — the real production pattern (many processors
// / state-ids appending at once, each serialized independently). It sweeps the
// number of concurrent writers W, each on its OWN namespace, distributing b.N
// appends across them, so the aggregate rows/s + MB/s reveal the scaling curve AND
// the bottleneck: per-namespace appends are independent, but every rotation funnels
// through the SINGLE engine-wide sealer, so throughput climbs with W and then
// plateaus once that shared stage saturates. Swept under WALSync off (the ceiling)
// and always (durable); SetBytes ⇒ aggregate MB/s, plus rows/s ("wps").
func BenchmarkAppendConcurrency(b *testing.B) {
	recs := makeSizedRecs(throughputBatch, throughputRowBytes)
	for _, syncMode := range []string{"off", "always"} {
		for _, w := range []int{1, 8, 32, 64} {
			b.Run(fmt.Sprintf("walsync=%s/namespaces=%d", syncMode, w), func(b *testing.B) {
				cfg := walConfig(b.TempDir())
				cfg.WALSync = syncMode
				cfg.MaxRowsPerFile = 5_000
				cfg.MaxPendingSegments = 16
				e, err := NewEngine(cfg, testLogger())
				if err != nil {
					b.Fatal(err)
				}
				defer e.Close()
				ctx := context.Background()
				b.SetBytes(int64(throughputBatch * throughputRowBytes))
				b.ResetTimer()

				// Distribute b.N appends across W concurrent writers, one namespace each.
				var wg sync.WaitGroup
				base, rem := b.N/w, b.N%w
				for g := 0; g < w; g++ {
					n := base
					if g < rem {
						n++
					}
					if n == 0 {
						continue
					}
					wg.Add(1)
					go func(gid, count int) {
						defer wg.Done()
						ns := fmt.Sprintf("ns-%d", gid)
						for i := 0; i < count; i++ {
							if _, err := e.Append(ctx, ns, recs); err != nil {
								b.Error(err)
								return
							}
						}
					}(g, n)
				}
				wg.Wait()
				b.StopTimer()
				if secs := b.Elapsed().Seconds(); secs > 0 {
					b.ReportMetric(float64(b.N)*float64(throughputBatch)/secs, "rows/s")
				}
			})
		}
	}
}

// BenchmarkCompaction measures local (CPU + disk bound) compaction throughput as
// a function of the QUANTITY and SIZE of the chunks being merged: a high rate of
// appends builds N blocks of R rows each, then one Compact merges them. Reports
// rows/s and blocks/s so the cost can be read relative to chunk count and size.
// WAL is off here (one block per Append) so the block count is exactly N.
func BenchmarkCompaction(b *testing.B) {
	cases := []struct{ blocks, rows int }{
		{10, 1_000},  // few small chunks
		{50, 1_000},  // more small chunks (quantity sweep)
		{100, 1_000}, // many small chunks (at maxBlocksPerBatch)
		{10, 10_000}, // few large chunks (size sweep)
	}
	for _, tc := range cases {
		b.Run(fmt.Sprintf("blocks=%d_rows=%d", tc.blocks, tc.rows), func(b *testing.B) {
			dir := b.TempDir()
			cfg := DefaultConfig()
			cfg.LocalPath = dir + "/blocks"
			cfg.ManifestPath = dir + "/statefs.db"
			merged := tc.blocks*tc.rows + 1 // let all source blocks merge into one file
			cfg.MaxRowsPerFile = merged
			cfg.Compaction.MaxRowsPerFile = merged
			cfg.Compaction.MinBlocksToCompact = 2
			e, err := NewEngine(cfg, testLogger())
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			ctx := context.Background()
			rowsPerOp := tc.blocks * tc.rows

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				ns := fmt.Sprintf("ns%d", i) // fresh namespace each op so every Compact has N blocks
				for k := 0; k < tc.blocks; k++ {
					if _, err := e.Append(ctx, ns, makeRecs(k*tc.rows, tc.rows)); err != nil {
						b.Fatal(err)
					}
				}
				b.StartTimer()
				if err := e.Compact(ctx, ns); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()

			secs := b.Elapsed().Seconds()
			if secs > 0 {
				b.ReportMetric(float64(rowsPerOp)*float64(b.N)/secs, "rows/s")
				b.ReportMetric(float64(tc.blocks)*float64(b.N)/secs, "blocks/s")
			}
		})
	}
}

// BenchmarkMaterializePrefetchModel models the NETWORK-bound materialize path
// without a real backend: an in-process tier with a fixed per-read delay stands in
// for S3 latency, the disk cache is disabled so every call re-stages all blocks
// (always cold), and the only variable is MaterializePrefetchConcurrency. It
// isolates the algorithmic win of bounded-parallel prefetch (serial pays the sum
// of the per-block delays; parallel pays ~one delay) independent of any real
// network. Real S3/MinIO numbers come from BenchmarkS3* (make perftest-s3).
func BenchmarkMaterializePrefetchModel(b *testing.B) {
	const nBlocks = 8
	const perBlockDelay = 2 * time.Millisecond
	for _, c := range []struct {
		name string
		conc int
	}{
		{"serial", 1},
		{"parallel", nBlocks},
	} {
		b.Run(c.name, func(b *testing.B) {
			s3 := newLatencyTier(perBlockDelay)
			dir := b.TempDir()
			cfg := DefaultConfig()
			cfg.LocalPath = dir + "/blocks"
			cfg.ManifestPath = dir + "/statefs.db"
			cfg.DiskCacheDisabled = true // force every materialize to re-stage (cold)
			cfg.MaterializePrefetchConcurrency = c.conc
			e, err := NewEngine(cfg, testLogger())
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			e.WithS3(s3)
			ctx := context.Background()
			for k := 0; k < nBlocks; k++ {
				seedS3Block(b, e, s3, "ns", fmt.Sprintf("blk%02d", k), k, []byte("payload"))
			}

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, cleanup, err := e.MaterializeLocal(ctx, "ns")
				if err != nil {
					b.Fatal(err)
				}
				_ = cleanup()
			}
			b.StopTimer()
			b.ReportMetric(nBlocks, "blocks/op")
		})
	}
}
