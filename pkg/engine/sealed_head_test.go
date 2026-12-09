// sealed_head_test.go pins PERF-3: a namespace
// with no unsealed tail answers Head from memory — seeded for every
// namespace in one manifest query at startup, advanced at every seal —
// never with a manifest query per namespace per heartbeat or digest.
package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// blockEngine is an engine in block-per-append mode (no WAL): every append
// is a sealed block at once, so a reopened engine holds only cold
// namespaces — the shape after a rolling update.
func blockEngine(tb testing.TB, dir string) *Engine {
	tb.Helper()
	cfg := DefaultConfig()
	cfg.WALEnabled = false
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	e, err := NewEngine(cfg, nil)
	if err != nil {
		tb.Fatal(err)
	}
	return e
}

// TestHeadOfAColdNamespaceCostsNoManifestQueryAfterRestart: three
// namespaces sealed, the engine restarted; every Head is right and the
// per-namespace manifest read count stays at zero. An unknown namespace
// (not in the batch) costs exactly one, which is what the seam counts.
func TestHeadOfAColdNamespaceCostsNoManifestQueryAfterRestart(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	e := blockEngine(t, dir)
	want := map[string]int64{}
	for i, ns := range []string{"alpha", "beta", "gamma"} {
		n := 3 + i
		recs := make([]types.Record, n)
		for j := range recs {
			recs[j] = types.Record{"i": int64(j)}
		}
		if _, err := e.Append(ctx, ns, recs); err != nil {
			t.Fatal(err)
		}
		want[ns] = int64(n)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e = blockEngine(t, dir)
	defer e.Close()
	for ns, w := range want {
		got, err := e.Head(ctx, ns)
		if err != nil {
			t.Fatal(err)
		}
		if got != w {
			t.Fatalf("Head(%s) after restart = %d, want %d", ns, got, w)
		}
	}
	if n := e.manifestHeadReads.Load(); n != 0 {
		t.Fatalf("%d per-namespace manifest reads for cold namespaces after a restart; want 0 (seeded in one batch)", n)
	}

	// A namespace the batch never saw is read once, then remembered.
	if got, _ := e.Head(ctx, "never"); got != 0 {
		t.Fatalf("Head of an unknown namespace = %d, want 0", got)
	}
	_, _ = e.Head(ctx, "never")
	if n := e.manifestHeadReads.Load(); n != 1 {
		t.Fatalf("an unknown namespace costs one manifest read, then none: got %d", n)
	}
}

// TestSealedHeadAdvancesWithSealsOnly: a seal or install past the head
// moves it; one at or below it (a resumed bootstrap re-installing a block)
// does not; an unseeded head is left for the manifest.
func TestSealedHeadAdvancesWithSealsOnly(t *testing.T) {
	e := blockEngine(t, t.TempDir())
	defer e.Close()

	c := e.sizeCounterFor("ns")
	e.addSealedBlock("ns", 9, 100) // unseeded: nothing to advance
	if c.headSeeded {
		t.Fatal("a seal must not invent a head the manifest has not been asked for")
	}

	c.mu.Lock()
	c.head, c.headSeeded = 10, true
	c.mu.Unlock()
	e.addSealedBlock("ns", 14, 100)
	if h, _ := e.sealedHead(context.Background(), "ns"); h != 15 {
		t.Fatalf("head after sealing rows through 14 = %d, want 15", h)
	}
	e.addSealedBlock("ns", 5, 100)
	if h, _ := e.sealedHead(context.Background(), "ns"); h != 15 {
		t.Fatalf("a block at or below the head must not move it back: got %d, want 15", h)
	}
	if n := e.manifestHeadReads.Load(); n != 0 {
		t.Fatalf("a seeded head must never read the manifest: %d reads", n)
	}

	e.invalidateSizes("ns")
	if c.headSeeded {
		t.Fatal("invalidate must drop the head so the next read re-seeds it")
	}
}

// BenchmarkColdDigest_5kNamespaces is one feed-digest / heartbeat pass —
// Head for every namespace — on a restarted engine holding 5,000 sealed,
// cold namespaces (no WAL views). On the unfixed tree every pass is one
// manifest query per namespace; here every pass is a memory walk after
// the one batch query the restart made. The restart is outside the timer.
func BenchmarkColdDigest_5kNamespaces(b *testing.B) {
	dir, err := os.MkdirTemp("", "statefs-colddigest-*")
	if err != nil {
		b.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ctx := context.Background()
	e := blockEngine(b, dir)
	const n = 5000
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("ns-%05d", i)
		if _, err := e.Append(ctx, names[i], []types.Record{{"i": int64(i)}}); err != nil {
			b.Fatal(err)
		}
	}
	if err := e.Close(); err != nil {
		b.Fatal(err)
	}
	e = blockEngine(b, dir) // the cold restart
	defer e.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, ns := range names {
			if _, err := e.Head(ctx, ns); err != nil {
				b.Fatal(err)
			}
		}
	}
	// The deferred Close runs before this function returns — inside the
	// timer unless it is stopped here — and closing 5,000 namespaces
	// costs more than the passes being measured.
	b.StopTimer()
}
