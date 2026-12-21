package engine

// Attribution harness for RFC-0002 (docs/rfcs/engine/RFC-0002-throughput-architecture.md,
// Appendix B). The production benchmarks tangle two costs in the multi-namespace
// append degradation: the single-connection SQLite manifest (ceiling #2) and the
// sealed-Parquet small-file I/O (ceiling #3). This file injects in-memory / discard
// doubles through the newEngineWithDeps seam so a 2x2 sweep can attribute the
// degradation to one or the other before any fix (R1/R2/R5) is built.

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/manifest"
	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"
)

// --- nullManifest: an in-memory, per-namespace-sharded types.Manifest ---
//
// Removes SQLite, fsync, and the single-connection serialization entirely. A run
// with it isolates the manifest's contribution: (real-manifest - nullManifest) at
// a fixed workload is what the manifest costs. Concurrency is per-namespace (each
// namespace its own mutex via sync.Map), so the double itself is never the
// bottleneck — exactly the "ideal manifest" the RFC's R1/R2 aim toward.
type nullManifest struct {
	ns sync.Map // namespace(string) -> *nullNS
}

type nullNS struct {
	mu     sync.Mutex
	blocks []*types.Block // active + tombstoned; queries filter by status
}

func newNullManifest() *nullManifest { return &nullManifest{} }

func (m *nullManifest) get(namespace string) *nullNS {
	v, _ := m.ns.LoadOrStore(namespace, &nullNS{})
	return v.(*nullNS)
}

func (m *nullManifest) InsertBlock(_ context.Context, b *types.Block) error {
	n := m.get(b.Namespace)
	cp := *b
	n.mu.Lock()
	n.blocks = append(n.blocks, &cp)
	n.mu.Unlock()
	return nil
}

func (m *nullManifest) activeSorted(namespace string) []*types.Block {
	n := m.get(namespace)
	n.mu.Lock()
	out := make([]*types.Block, 0, len(n.blocks))
	for _, b := range n.blocks {
		if b.Status == types.BlockStatusActive {
			cp := *b
			out = append(out, &cp)
		}
	}
	n.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].RowStart < out[j].RowStart })
	return out
}

func (m *nullManifest) ListBlocks(_ context.Context, namespace string) ([]*types.Block, error) {
	return m.activeSorted(namespace), nil
}

func (m *nullManifest) ListBlocksInRange(_ context.Context, namespace string, rowStart, rowEnd int64) ([]*types.Block, error) {
	var out []*types.Block
	for _, b := range m.activeSorted(namespace) {
		if b.RowEnd >= rowStart && b.RowStart <= rowEnd {
			out = append(out, b)
		}
	}
	return out, nil
}

// GetNamespaceRowCount mirrors the SQLite manifest: MAX(row_end)+1 over ACTIVE
// blocks (row_end is the inclusive last row index), or 0 when there are none.
func (m *nullManifest) GetNamespaceRowCount(_ context.Context, namespace string) (int64, error) {
	n := m.get(namespace)
	n.mu.Lock()
	defer n.mu.Unlock()
	max := int64(-1)
	for _, b := range n.blocks {
		if b.Status == types.BlockStatusActive && b.RowEnd > max {
			max = b.RowEnd
		}
	}
	if max < 0 {
		return 0, nil
	}
	return max + 1, nil
}
func (m *nullManifest) NamespacesOutOfRow(context.Context) ([]string, error) { return nil, nil }

func (m *nullManifest) NamespaceHeads(context.Context) (map[string]int64, error) {
	return map[string]int64{}, nil
}

func (m *nullManifest) TombstoneBlocks(_ context.Context, ids []string) error {
	idset := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		idset[id] = struct{}{}
	}
	now := time.Now().UTC()
	m.ns.Range(func(_, v any) bool {
		n := v.(*nullNS)
		n.mu.Lock()
		for _, b := range n.blocks {
			if _, ok := idset[b.ID]; ok {
				b.Status = types.BlockStatusTombstoned
				t := now
				b.TombstonedAt = &t
			}
		}
		n.mu.Unlock()
		return true
	})
	return nil
}

func (m *nullManifest) ReplaceBlocks(ctx context.Context, newBlock *types.Block, tombstoneIDs []string) error {
	if err := m.InsertBlock(ctx, newBlock); err != nil {
		return err
	}
	return m.TombstoneBlocks(ctx, tombstoneIDs)
}

func (m *nullManifest) DeleteTombstoned(_ context.Context, before time.Time) ([]*types.Block, error) {
	before = before.UTC()
	var deleted []*types.Block
	m.ns.Range(func(_, v any) bool {
		n := v.(*nullNS)
		n.mu.Lock()
		kept := n.blocks[:0:0]
		for _, b := range n.blocks {
			if b.Status == types.BlockStatusTombstoned && b.TombstonedAt != nil && b.TombstonedAt.Before(before) {
				cp := *b
				deleted = append(deleted, &cp)
			} else {
				kept = append(kept, b)
			}
		}
		n.blocks = kept
		n.mu.Unlock()
		return true
	})
	return deleted, nil
}

func (m *nullManifest) ListNamespaces(_ context.Context) ([]string, error) {
	var out []string
	m.ns.Range(func(k, v any) bool {
		n := v.(*nullNS)
		n.mu.Lock()
		for _, b := range n.blocks {
			if b.Status == types.BlockStatusActive {
				out = append(out, k.(string))
				break
			}
		}
		n.mu.Unlock()
		return true
	})
	sort.Strings(out)
	return out, nil
}

func (m *nullManifest) DeleteNamespace(_ context.Context, namespace string) ([]*types.Block, error) {
	n := m.get(namespace)
	n.mu.Lock()
	out := make([]*types.Block, len(n.blocks))
	for i, b := range n.blocks {
		cp := *b
		out[i] = &cp
	}
	n.blocks = nil
	n.mu.Unlock()
	return out, nil
}

func (m *nullManifest) UpsertProfile(_ context.Context, _ string, _ string) error { return nil }

func (m *nullManifest) GetProfile(_ context.Context, _ string) (string, time.Time, error) {
	return "", time.Time{}, nil
}

func (m *nullManifest) Close() error { return nil }

// --- nullTier: a discard types.TierStorage ---
//
// Writes are drained to io.Discard (no create/write/fsync/stat), so a run with it
// removes the sealed-Parquet small-file I/O while manifest, WAL, and memtable paths
// run unchanged. NOTE: per-namespace WAL files are written by pkg/wal directly to
// the real local dir (openSegment MkdirAll's it), NOT through this tier — so nullTier
// isolates the *sealed block* file I/O specifically; the WAL append/fsync stays in
// every cell (intrinsic to the durability path under test).
type nullTier struct{}

func (nullTier) Write(_ context.Context, _ string, data io.Reader) (int64, error) {
	return io.Copy(io.Discard, data)
}

func (nullTier) Read(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("nullTier: read unsupported (append-only attribution harness)")
}

func (nullTier) Delete(_ context.Context, _ string) error         { return nil }
func (nullTier) Exists(_ context.Context, _ string) (bool, error) { return false, nil }
func (nullTier) Size(_ context.Context, _ string) (int64, error)  { return 0, nil }

// buildAttribEngine constructs an Engine with the chosen manifest/tier doubles,
// using cfg's already-set LocalPath (real, for WAL files) and ManifestPath.
func buildAttribEngine(b *testing.B, cfg Config, realMf, realTier bool) *Engine {
	b.Helper()
	if err := cfg.Validate(); err != nil {
		b.Fatal(err)
	}
	var (
		m     types.Manifest
		local types.TierStorage
		err   error
	)
	if realMf {
		if m, err = manifest.NewSQLiteManifest(cfg.ManifestPath); err != nil {
			b.Fatal(err)
		}
	} else {
		m = newNullManifest()
	}
	if realTier {
		if local, err = tier.NewLocalStorage(cfg.LocalPath); err != nil {
			b.Fatal(err)
		}
	} else {
		local = nullTier{}
	}
	e, err := newEngineWithDeps(cfg, testLogger(), m, local)
	if err != nil {
		b.Fatal(err)
	}
	return e
}

// BenchmarkManifestAttribution is the RFC-0002 Appendix-B 2x2: the same
// multi-namespace WAL append workload as BenchmarkAppendConcurrency, run across
// {real,null} manifest x {real,null} tier x N namespaces. Reading the four curves
// attributes the 32->64-namespace degradation:
//
//	manifest cost  ~= (mf=real/tier=null) - (mf=null/tier=null)
//	smallfile cost ~= (mf=null/tier=real) - (mf=null/tier=null)
//
// If null-manifest/real-tier removes the cliff, #3 dominates (R5 is the lever);
// if real-manifest/null-tier shows it, #2 dominates (R1/R2). WALSync=off is the
// ceiling mode (no append-fsync), so the residual I/O is the sealed-block writes
// that nullTier removes.
func BenchmarkManifestAttribution(b *testing.B) {
	recs := makeSizedRecs(throughputBatch, throughputRowBytes)
	variants := []struct {
		name             string
		realMf, realTier bool
	}{
		{"mf=null/tier=null", false, false},
		{"mf=real/tier=null", true, false},
		{"mf=null/tier=real", false, true},
		{"mf=real/tier=real", true, true},
	}
	for _, syncMode := range []string{"off", "always"} {
		for _, v := range variants {
			for _, w := range []int{1, 8, 32, 64} {
				b.Run(fmt.Sprintf("walsync=%s/%s/namespaces=%d", syncMode, v.name, w), func(b *testing.B) {
					cfg := walConfig(b.TempDir())
					cfg.WALSync = syncMode
					cfg.MaxRowsPerFile = 5_000
					cfg.MaxPendingSegments = 16
					e := buildAttribEngine(b, cfg, v.realMf, v.realTier)
					defer e.Close()
					ctx := context.Background()
					b.SetBytes(int64(throughputBatch * throughputRowBytes))
					b.ResetTimer()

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
}

// BenchmarkAttribScaling traces the null/null scaling curve to locate the knee.
// Rotation cost is removed (rotateRows huge ⇒ ~no seals), serial sealer, so this
// is the pure per-namespace append hot path. If the knee sits near GOMAXPROCS
// (= cores), the multi-namespace cliff is goroutine-oversubscription / scheduler
// saturation, not any I/O subsystem. Reports aggregate rows/s vs writer count.
func BenchmarkAttribScaling(b *testing.B) {
	recs := makeSizedRecs(throughputBatch, throughputRowBytes)
	for _, w := range []int{1, 2, 4, 8, 16, 32, 64, 128} {
		b.Run(fmt.Sprintf("namespaces=%d", w), func(b *testing.B) {
			cfg := walConfig(b.TempDir())
			cfg.WALSync = "off"
			cfg.MaxRowsPerFile = 5_000_000 // effectively no rotation within the run
			cfg.SegmentMaxBytes = 0
			cfg.MemtableMaxBytes = 0
			cfg.MaxPendingSegments = 64
			e := buildAttribEngine(b, cfg, false, false) // null/null
			defer e.Close()
			ctx := context.Background()
			b.SetBytes(int64(throughputBatch * throughputRowBytes))
			b.ResetTimer()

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

// BenchmarkAttribCliff isolates the CAUSE of the multi-namespace cliff that
// BenchmarkManifestAttribution showed persists even with a null manifest AND a
// null tier. It runs null/null only (manifest + sealed-block I/O removed) and
// varies two axes:
//
//	rotateRows  — MaxRowsPerFile: how often a segment rotates (→ WAL file create +
//	              header fsync + a seal). Larger ⇒ far fewer rotations/seals.
//	sealWorkers — serial sealer (1) vs pool (16): whether the single sealer
//	              goroutine's parquet-encode is the funnel.
//
// Reading it: if larger rotateRows flattens the cliff, it's rotation-driven
// (WAL-segment create/header-fsync and/or seal frequency); if sealWorkers=16
// flattens it, the serial sealer's encode is the funnel; if neither, it's raw
// append-path / scheduler contention at >cores goroutines.
func BenchmarkAttribCliff(b *testing.B) {
	recs := makeSizedRecs(throughputBatch, throughputRowBytes)
	for _, rotateRows := range []int{5_000, 50_000} {
		for _, sealWorkers := range []int{1, 16} {
			for _, w := range []int{8, 64} {
				b.Run(fmt.Sprintf("rotateRows=%d/sealWorkers=%d/namespaces=%d", rotateRows, sealWorkers, w), func(b *testing.B) {
					cfg := walConfig(b.TempDir())
					cfg.WALSync = "off"
					cfg.MaxRowsPerFile = rotateRows
					cfg.MaxPendingSegments = 16
					cfg.SealWorkers = sealWorkers
					e := buildAttribEngine(b, cfg, false, false) // null/null
					defer e.Close()
					ctx := context.Background()
					b.SetBytes(int64(throughputBatch * throughputRowBytes))
					b.ResetTimer()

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
}
