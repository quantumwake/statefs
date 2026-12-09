//go:build rigbench

// rig_bench_test.go is a MEASUREMENT HARNESS, not a regression test: it
// reproduces the kind-rig shape from RFC-0022 D-M10 (a 1 GiB member holding
// a namespace of 12 blocks of ~72 MiB each, 3,360 rows of ~250 KiB, no
// ingest running) and reports peak HeapInuse for one Compact pass, sampled
// every 2ms. It is gated behind the "rigbench" build tag (never runs in
// `go test ./...` or CI) because it writes ~850 MB of parquet fixtures to
// disk and is intentionally slow. Run explicitly:
//
//	go test -tags=rigbench -run TestRigCompactionHeapLocal -v ./pkg/compaction/ -timeout 300s
//	go test -tags=rigbench -run TestRigCompactionHeapS3Sink -v ./pkg/compaction/ -timeout 300s
package compaction

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/cache"
	"github.com/quantumwake/statefs/pkg/manifest"
	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"
)

const (
	rigBlocks       = 12
	rigRowsPerBlock = 280       // 12 * 280 = 3,360 rows, matching the rig's total.
	rigRowBytes     = 260 << 10 // ~260 KiB/row -> ~71 MiB/block, matching "~72 MiB".
	rigRuns         = 3
)

// buildRigNamespace writes rigBlocks blocks of rigRowsPerBlock rows each to
// ls/m, matching the rig's shape. Returns the namespace name.
func buildRigNamespace(t *testing.T, ctx context.Context, m types.Manifest, ls types.TierStorage) string {
	t.Helper()
	payload := strings.Repeat("v", rigRowBytes)
	ns := "rig"
	var rowStart int64
	for b := 0; b < rigBlocks; b++ {
		records := make([]types.Record, rigRowsPerBlock)
		for i := range records {
			records[i] = types.Record{"i": int64(i), "payload": payload}
		}
		writeBlock(t, ctx, m, ls, ns, records, rowStart)
		rowStart += int64(rigRowsPerBlock)
	}
	return ns
}

// samplePeakHeapInuse runs fn while sampling runtime.MemStats.HeapInuse every
// 2ms on a background goroutine, and returns the peak observed (including a
// pre-fn baseline sample so the caller can report a delta too).
func samplePeakHeapInuse(fn func()) (baseline, peak uint64) {
	debug.FreeOSMemory()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	baseline = ms.HeapInuse
	peak = baseline

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak {
				peak = m.HeapInuse
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	fn()

	close(stop)
	<-done
	return baseline, peak
}

// TestRigCompactionHeapLocal reproduces the rig against the LOCAL tier only
// (no S3 offload) — the upload side is separate, see TestRigCompactionHeapS3Sink.
func TestRigCompactionHeapLocal(t *testing.T) {
	for run := 1; run <= rigRuns; run++ {
		func() {
			ctx := context.Background()
			m, err := manifest.NewSQLiteManifest(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			dir := t.TempDir()
			ls, err := tier.NewLocalStorage(dir)
			if err != nil {
				t.Fatal(err)
			}

			ns := buildRigNamespace(t, ctx, m, ls)

			cfg := DefaultConfig()
			cfg.MinBlocksToCompact = 2
			// Isolate the READ-path fix from the byte-target batching (D-M10's
			// other half): a high MaxBytesPerFile keeps all 12 blocks in ONE
			// merge, exactly the rig's shape ("source_blocks=12").
			cfg.MaxBytesPerFile = 2 << 30
			c := newCompactor(m, ls, cfg)

			baseline, peak := samplePeakHeapInuse(func() {
				if err := c.Compact(ctx, ns); err != nil {
					t.Fatalf("compact: %v", err)
				}
			})
			fmt.Printf("RIG local run=%d baseline_heap=%d peak_heap=%d delta=%d (%.2f MiB)\n",
				run, baseline, peak, peak-baseline, float64(peak-baseline)/(1<<20))
		}()
	}
}

// TestRigCompactionHeapDefaultConfig is TestRigCompactionHeapLocal at the
// DEFAULT Config (MaxBytesPerFile 256 MiB, so planMerge splits the rig's 12
// blocks into several smaller merges instead of one 853 MiB merge) — the
// number an actual member hits with no tuning.
func TestRigCompactionHeapDefaultConfig(t *testing.T) {
	for run := 1; run <= rigRuns; run++ {
		func() {
			ctx := context.Background()
			m, err := manifest.NewSQLiteManifest(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			dir := t.TempDir()
			ls, err := tier.NewLocalStorage(dir)
			if err != nil {
				t.Fatal(err)
			}

			ns := buildRigNamespace(t, ctx, m, ls)

			cfg := DefaultConfig()
			cfg.MinBlocksToCompact = 2
			c := newCompactor(m, ls, cfg)

			baseline, peak := samplePeakHeapInuse(func() {
				if err := c.Compact(ctx, ns); err != nil {
					t.Fatalf("compact: %v", err)
				}
			})
			blocks, _ := m.ListBlocks(ctx, ns)
			fmt.Printf("RIG default-config run=%d baseline_heap=%d peak_heap=%d delta=%d (%.2f MiB) blocks_after=%d\n",
				run, baseline, peak, peak-baseline, float64(peak-baseline)/(1<<20), len(blocks))
		}()
	}
}

// TestRigCompactionHeapS3Sink is TestRigCompactionHeapLocal with the merged
// block offloaded to a fake S3 tier that discards bytes as it reads them
// (rather than a real AWS uploader, which this branch must not depend on
// network/credentials for) — this brings the upload/consumer side of the
// pipe into the measurement, the way the real S3 tier's multipart Write
// does (pkg/tier/s3.go): it drains the reader in bounded chunks, never
// buffering the whole object.
type discardingS3Tier struct{}

func (discardingS3Tier) Write(ctx context.Context, path string, data io.Reader) (int64, error) {
	n, err := io.Copy(io.Discard, data)
	return n, err
}
func (discardingS3Tier) Read(ctx context.Context, path string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("not implemented")
}
func (discardingS3Tier) Delete(ctx context.Context, path string) error         { return nil }
func (discardingS3Tier) Exists(ctx context.Context, path string) (bool, error) { return false, nil }
func (discardingS3Tier) Size(ctx context.Context, path string) (int64, error) {
	return 0, fmt.Errorf("not implemented")
}

func TestRigCompactionHeapS3Sink(t *testing.T) {
	for run := 1; run <= rigRuns; run++ {
		func() {
			ctx := context.Background()
			m, err := manifest.NewSQLiteManifest(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			dir := t.TempDir()
			ls, err := tier.NewLocalStorage(dir)
			if err != nil {
				t.Fatal(err)
			}

			ns := buildRigNamespace(t, ctx, m, ls)

			cfg := DefaultConfig()
			cfg.MinBlocksToCompact = 2
			cfg.MaxBytesPerFile = 2 << 30
			cfg.OffloadToS3 = true
			c := NewCompactor(m, ls, discardingS3Tier{}, cache.NewLRU(100, time.Minute), testIDGen, cfg, testLogger())

			baseline, peak := samplePeakHeapInuse(func() {
				if err := c.Compact(ctx, ns); err != nil {
					t.Fatalf("compact: %v", err)
				}
			})
			fmt.Printf("RIG s3sink run=%d baseline_heap=%d peak_heap=%d delta=%d (%.2f MiB)\n",
				run, baseline, peak, peak-baseline, float64(peak-baseline)/(1<<20))
		}()
	}
}
