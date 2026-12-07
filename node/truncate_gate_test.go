package node

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/quantumwake/statefs/node/door"
	"github.com/quantumwake/statefs/pkg/types"
)

// TestRejoinGateArchivesForkedSuffix is the RFC-0003 discard=archive
// oracle at the NODE level: the same manufactured fork as the discard
// test, but with the DEFAULT reconciler (Config.Reconcile nil ->
// ArchiveTruncate). The gate must fire, the member must converge onto
// the new timeline, and the orphaned suffix must sit QUARANTINED in
// <ns>/forked/term-<t>/ on disk — archived, not destroyed.
func TestRejoinGateArchivesForkedSuffix(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	recA := &countingReconciler{}
	var aData string
	a := r.member("a", func(cfg *Config) {
		cfg.HeartbeatInterval = 200 * time.Millisecond // widen the fork window
		recA.inner = ArchiveTruncate{Engine: cfg.Engine}
		cfg.Reconcile = recA // counting wrapper around the DEFAULT policy
		aData = cfg.Engine.Config().LocalPath
	})

	b := r.member("b")

	// A timeout below says only WHICH wait expired. On failure, say where
	// the two members and the ledger stood, so a CI-only failure names its
	// cause (2026-09-20: "timed out awaiting gate fired on A", not
	// reproducible in 80 local runs).
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}

		ha, _ := a.eng.Head(ctx, ns)
		hb, _ := b.eng.Head(ctx, ns)
		t.Logf("on failure: A role=%v door=%v head=%d reconciles=%d; B role=%v door=%v head=%d",
			a.Role(), a.Door(), ha, recA.calls.Load(), b.Role(), b.Door(), hb)

		view, err := r.cli.Group(ctx, r.group)
		if err != nil {
			t.Logf("on failure: group view: %v", err)
			return
		}

		rec, err := r.cli.TermRecord(ctx, r.group, view.Term)
		t.Logf("on failure: term %d record=%+v err=%v", view.Term, rec, err)
	})

	if _, err := r.cli.Promote(ctx, r.group, a.cfg.InstanceID, "test: seed leader", nil); err != nil {
		t.Fatalf("seed promote: %v", err)
	}

	await(t, "A leads", 5*time.Second, func() bool { return a.Role() == RolePrimary })

	var produced int64
	appendN := func(n *Node, count int) int64 {
		var ok int64
		for j := 0; j < count; j++ {
			if _, err := n.Append(ctx, ns, []types.Record{{"i": produced + int64(j)}}); err != nil {
				break
			}

			ok++
		}

		produced += ok
		return ok
	}

	appendN(a, 100)
	await(t, "B converges pre-fork", 10*time.Second, func() bool {
		h, _ := b.eng.Head(ctx, ns)
		return h == produced
	})

	r.awaitPositionOnFile(t, b.cfg.InstanceID, ns)

	// Failover-style promotion (no drain) while A's door is open.
	if _, err := r.cli.Promote(ctx, r.group, b.cfg.InstanceID, "test: failover, no drain", nil); err != nil {
		t.Fatalf("failover promote: %v", err)
	}

	var forked int64
	for i := 0; i < 10_000; i++ {
		if n := appendN(a, 1); n == 0 {
			break
		}

		forked++
	}

	if forked == 0 {
		t.Fatal("no forked rows manufactured")
	}

	await(t, "B leads", 5*time.Second, func() bool { return b.Role() == RolePrimary && b.Door() == door.Open })
	appendN(b, 50)

	// The gate fires with the ARCHIVE policy; both members converge onto
	// B's timeline.
	await(t, "gate fired on A", 10*time.Second, func() bool { return recA.calls.Load() > 0 })
	await(t, "A converges onto the new timeline", 20*time.Second, func() bool {
		ha, _ := a.eng.Head(ctx, ns)
		hb, _ := b.eng.Head(ctx, ns)
		return ha == hb && ha > 0
	})

	// THE archive assertion: the quarantine exists under A's data dir and
	// holds the suffix (descriptor + at least one archived file).
	matches, err := filepath.Glob(filepath.Join(aData, ns, "forked", "term-*", "ARCHIVE.json"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("no fork archive found under %s (err=%v)", aData, err)
	}

	entries, _ := os.ReadDir(filepath.Dir(matches[0]))
	if len(entries) < 2 {
		t.Fatalf("archive holds %d entries, want descriptor + archived files", len(entries))
	}

	t.Logf("forked suffix quarantined: %s (%d entries)", filepath.Dir(matches[0]), len(entries))
}
