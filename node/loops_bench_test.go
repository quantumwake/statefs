// loops_bench_test.go — buildHeartbeat's cost at scale (D4-14 /
// RFC-0024's own acceptance bar: "the cost of asking every namespace
// every beat matters: measure it").
//
// BenchmarkBuildHeartbeat_LegacyDetail is BEFORE: n.updatesAccepted
// false, so the beat is exactly what it was before this change — the
// footprint sort plus the MarksCap-64 capped Marks/Sizes/Indexes detail,
// and no Updates built at all.
//
// BenchmarkBuildHeartbeat_UpdatesOnly is AFTER: n.updatesAccepted true.
// The capped detail is built exactly as above (it rides every beat now,
// whatever the directory reads — RFC-0024 §6.2), and updatesSince's
// O(held) dirty scan, one IndexStates lookup per held namespace, runs on
// top of it. This is the steady state once a directory has confirmed it
// reads Updates, and the number that must not be materially worse than
// the one above: the difference between the two IS the feature's cost.
//
// Both benchmarks hold 10,000 namespaces, one row each, on a real engine
// — namespace creation happens once, outside the timed loop; every
// namespace is already ACKNOWLEDGED (both the legacy Appended baseline
// and the new Updates baseline) before b.ResetTimer, so what is measured
// is the steady-state "nothing changed, but we still have to look" cost
// the heartbeat benchmark targets, not a one-time backlog drain.
//
// Run: go test ./node/ -run '^$' -bench BuildHeartbeat -benchmem
package node

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

// benchNamespaces is how many namespaces the benchmark member holds:
// 10,000 (the acceptance bar's number) unless BENCH_NAMESPACES says
// otherwise — seeding 10,000 real namespaces costs minutes of wall time
// on a busy machine, all of it outside the timed loop.
func benchNamespaces() int {
	n, err := strconv.Atoi(os.Getenv("BENCH_NAMESPACES"))
	if err != nil || n <= 0 {
		return 10_000
	}

	return n
}

// benchHeartbeatNode builds a Node holding `namespaces` namespaces (one
// row each) on a real engine, with every namespace already acknowledged
// on both the legacy (reportedHeads) and new (ackedUpdates) baselines —
// bareNode's shape (node_test.go), generalized to *testing.B and steered
// to a steady state before the benchmark's timed loop starts.
func benchHeartbeatNode(b *testing.B, namespaces int) *Node {
	b.Helper()

	dir := b.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	// WAL left at DefaultConfig's own value (off): this benchmark measures
	// buildHeartbeat's own cost (metering + the capped-detail loop vs.
	// updatesSince), not the append/WAL path — bareNode's tests turn WAL
	// on because they exercise replication; 10,000 namespace creations
	// under a per-append fsync would make the SETUP cost (outside the
	// timed loop, but still real wall time) dominate this benchmark for
	// no benefit to what it is measuring.

	quiet := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	eng, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		b.Fatalf("engine: %v", err)
	}

	b.Cleanup(func() { _ = eng.Close() })

	ctx := context.Background()
	for i := 0; i < namespaces; i++ {
		ns := fmt.Sprintf("bench-ns-%05d", i)
		if _, err := eng.Append(ctx, ns, []types.Record{{"i": int64(0)}}); err != nil {
			b.Fatalf("seed namespace %s: %v", ns, err)
		}
	}

	n := &Node{
		// HeartbeatInterval/ResourceSampleInterval are unset: buildHeartbeat
		// never reads them itself (only heartbeatLoop's ticker and the
		// resource sampler do, neither of which runs in this benchmark).
		cfg: Config{MarksCap: 64, AppendedCap: 512, UpdatesCap: 512},
		log: quiet, eng: eng,
		reportedHeads: map[string]int64{}, sampledHeads: map[string]int64{}, roseAtBeat: map[string]uint64{},
		ackedUpdates: map[string]updateBaseline{}, pendingUpdates: map[string]updateBaseline{},
		sampledUpdateHeads: map[string]int64{}, updateWaitSince: map[string]uint64{},
	}

	// Beats until steady state: the caps are 512 against 10,000 held, so
	// the first beats are a DRAIN. The benchmark cares about the scan cost
	// at a settled baseline, not the drain, so the beats are repeated here
	// off the clock until nothing is left dirty. updatesAccepted is on for
	// the warm-up whatever the benchmark wants afterwards, because that is
	// the only mode in which Updates are built at all — without it the
	// acknowledged baseline would still be empty at b.ResetTimer.
	n.updatesAccepted = true
	for i := 0; i < (namespaces/512)+2; i++ {
		if _, err := n.buildHeartbeat(ctx); err != nil {
			b.Fatalf("warm-up buildHeartbeat: %v", err)
		}

		n.commitPendingUpdates()
	}

	n.updatesAccepted = false
	return n
}

// BenchmarkBuildHeartbeat_LegacyDetail: n.updatesAccepted stays false —
// the shape a member keeps against a directory that does not read
// Updates, at 10,000 held namespaces, nothing dirty.
func BenchmarkBuildHeartbeat_LegacyDetail(b *testing.B) {
	n := benchHeartbeatNode(b, benchNamespaces())
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := n.buildHeartbeat(ctx); err != nil {
			b.Fatalf("buildHeartbeat: %v", err)
		}

		n.commitPendingUpdates()
	}
}

// BenchmarkBuildHeartbeat_UpdatesOnly: n.updatesAccepted true — the
// steady state once a directory has confirmed AcceptsUpdates, at 10,000
// held namespaces, nothing dirty. Compare its ns/op and allocs/op against
// BenchmarkBuildHeartbeat_LegacyDetail: the gap is what the dirty scan
// adds on top of the beat the member already sent, since the capped
// detail is now built either way.
func BenchmarkBuildHeartbeat_UpdatesOnly(b *testing.B) {
	n := benchHeartbeatNode(b, benchNamespaces())
	n.updatesAccepted = true
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := n.buildHeartbeat(ctx); err != nil {
			b.Fatalf("buildHeartbeat: %v", err)
		}

		n.commitPendingUpdates()
	}
}
