// updates_bench_test.go — the acceptance bar's cost question for
// per-namespace updates (D4-14 / RFC-0024), isolated from engine I/O:
// "the cost of a beat with 10,000 namespaces matters; measure it; bound
// it".
//
//	BenchmarkAppendedSince_10000  the UNCHANGED mechanism (Appended) —
//	                              the "before" baseline for the dirty/tier/
//	                              cap arithmetic itself, which this change
//	                              never touched (appendedSince/takeRises).
//	BenchmarkUpdatesSince_10000   the NEW mechanism (Updates) alone,
//	                              including one IndexStates-shaped call per
//	                              namespace every beat (updatesSince's own
//	                              doc comment on why that is safe).
//
// Both run against a synthetic sizes/held map with no real engine
// underneath (appended_test.go's own large-scale tests use the same
// no-engine style), so what is measured is the SCAN cost alone. The
// end-to-end cost through a real engine (real NamespaceSize/IndexStates
// calls, MarksCap detail loop on vs. off) is loops_bench_test.go's
// BenchmarkBuildHeartbeat_LegacyDetail / _UpdatesOnly — see that file for
// the full-beat before/after numbers this brief also asks for.
//
// Run: go test ./node/ -run '^$' -bench 'AppendedSince_10000|UpdatesSince_10000' -benchmem
package node

import (
	"fmt"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// tenThousandNamespaceSizes builds a synthetic `sizes`/`held` pair — no
// real engine underneath, exactly like appended_test.go's own large-scale
// tests (BenchmarkAppendedSince_10000/BenchmarkUpdatesSince_10000 want the
// dirty/tier/cap arithmetic's own cost, not real WAL/manifest I/O, which
// pkg/engine's own benchmarks already cover).
func tenThousandNamespaceSizes(n int) ([]string, map[string]cluster.NamespaceSize) {
	held := make([]string, 0, n)
	sizes := make(map[string]cluster.NamespaceSize, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("ns-%05d", i)
		held = append(held, name)
		sizes[name] = cluster.NamespaceSize{Rows: int64(1000 + i), TotalBytes: int64(1_000_000 + i)}
	}

	return held, sizes
}

// BenchmarkAppendedSince_10000 is the "before" baseline: appendedSince and
// takeRises are byte-for-byte what shipped before this change (see
// loops.go's own comment above the call site in buildHeartbeat) — the
// number here is what a beat with 10,000 namespaces has always cost for
// the Appended half of the report.
func BenchmarkAppendedSince_10000(b *testing.B) {
	n := baselineNode(512)
	held, sizes := tenThousandNamespaceSizes(10000)

	// Prime the baseline once, same as a real member's steady state (every
	// namespace already reported), so the benchmark measures the STEADY
	// beat — mostly-unchanged, a few movers — not a cold-start drain.
	n.appendedSince(held, sizes)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		sizes["ns-00000"] = cluster.NamespaceSize{Rows: sizes["ns-00000"].Rows + 1}
		n.appendedSince(held, sizes)
	}
}

// BenchmarkUpdatesSince_10000 is the NEW cost: the same 10,000 namespaces,
// but with an indexesFor closure that mimics n.indexStatesFor's real
// shape — called for EVERY namespace, every beat (updatesSince's own doc
// comment) — a sync.Map-style lookup that answers nil immediately for
// the namespaces without an index (9,900 of them) and a small map for the
// rest (100), which is exactly pkg/engine/index.go IndexStates's own cost
// profile (one sync.Map.Load, nothing for a namespace with nothing open).
func BenchmarkUpdatesSince_10000(b *testing.B) {
	n := updatesBaselineNode(512)
	held, sizes := tenThousandNamespaceSizes(10000)

	indexed := make(map[string]map[string]cluster.IndexState, 100)
	for i := 0; i < 100; i++ {
		indexed[fmt.Sprintf("ns-%05d", i)] = map[string]cluster.IndexState{"by_id": {State: "ready", BuiltThrough: int64(1000 + i), Epoch: 1}}
	}

	indexesFor := func(ns string) map[string]cluster.IndexState { return indexed[ns] } // nil for 9,900 of 10,000

	n.updatesSince(held, sizes, indexesFor)
	n.commitPendingUpdates()

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		sizes["ns-00000"] = cluster.NamespaceSize{Rows: sizes["ns-00000"].Rows + 1}
		n.updatesSince(held, sizes, indexesFor)
		n.commitPendingUpdates()
	}
}
