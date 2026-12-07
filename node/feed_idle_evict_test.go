package node

// feed_idle_evict_test.go proves Config.FeedIdleEvict actually reaches the
// feed server (node.go's Start, wiring replication.ServerOptions.IdleEvict)
// end to end: a real replica's Subscribe stream is closed after idleness,
// with no operator action, and a later write resurrects it through
// FollowAll's own digest poll — the mechanism replication_test.go's
// TestFollowAllDiscoveryAndIdleEvict already proves in isolation; this test
// is the proof that node.Node actually turns the knob on, that Status
// reports it, and that a sync append still gets its replica ack across an
// eviction.

import (
	"context"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// evictRig starts two members with a short FeedIdleEvict and answers the
// settled (primary, follower) pair. The TTL is long next to the rig's own
// FollowPoll and its 100ms heartbeat, so nothing here depends on a poll
// landing inside a narrow window; it is short enough that waiting one out
// costs about a second. Extra opts are applied to both members.
func evictRig(t *testing.T, idleEvict time.Duration, opts ...func(*Config)) (*rig, *Node, *Node) {
	t.Helper()

	r := newRig(t)
	all := append([]func(*Config){func(cfg *Config) { cfg.FeedIdleEvict = idleEvict }}, opts...)

	a := r.member("a", all...)
	b := r.member("b", all...)

	if _, _, err := r.store.ReapInstances(context.Background(), time.Minute, 2*time.Minute); err != nil {
		t.Fatalf("reap: %v", err)
	}

	var p, f *Node
	await(t, "a primary via ack", 5*time.Second, func() bool {
		switch {
		case a.Role() == RolePrimary:
			p, f = a, b
			return true
		case b.Role() == RolePrimary:
			p, f = b, a
			return true
		default:
			return false
		}
	})

	return r, p, f
}

// TestFeedIdleEvictClosesIdleStreamsAndResumes elects a primary, converges
// one small batch over a live Subscribe stream, waits out FeedIdleEvict and
// observes the primary's Status().FeedStreams (the operator-visible count,
// fed by replication.FeedServer.ActiveStreams) fall to zero on its own,
// then appends again and confirms the replica converges WITHOUT anything
// re-opening the stream by hand, ending exactly contiguous.
func TestFeedIdleEvictClosesIdleStreamsAndResumes(t *testing.T) {
	ctx := context.Background()
	_, p, f := evictRig(t, time.Second)

	// First batch: the replica converges over a live stream. The stream's
	// openness is sampled in the SAME poll loop that watches the rows
	// arrive — asserting it afterwards would be a race against the TTL.
	if _, err := p.Append(ctx, ns, []types.Record{{"i": int64(0)}, {"i": int64(1)}, {"i": int64(2)}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	sawOpen := false
	await(t, "follower converges on the first batch", 5*time.Second, func() bool {
		if p.Status().FeedStreams > 0 {
			sawOpen = true
		}

		h, _ := f.eng.Head(ctx, ns)
		return h == 3
	})

	if !sawOpen {
		t.Fatal("Status().FeedStreams never rose above zero while rows were shipping")
	}

	// Idle past FeedIdleEvict with nothing written: the primary's feed
	// server must close the stream on its own — no operator action, no new
	// write, nothing on the follower side asked for it. Nothing re-opens
	// it either, because FollowAll subscribes only where the primary's
	// head is ABOVE the follower's, and here the two are equal.
	await(t, "idle stream evicted", 10*time.Second, func() bool {
		return p.Status().FeedStreams == 0
	})

	// A NEW append must reach the replica again with nobody re-opening
	// anything: FollowAll's digest poll (node/loops.go's followLoop already
	// runs it) notices the primary is ahead and re-subscribes by itself.
	if _, err := p.Append(ctx, ns, []types.Record{{"i": int64(3)}, {"i": int64(4)}}); err != nil {
		t.Fatalf("append after evict: %v", err)
	}

	await(t, "follower converges after eviction", 10*time.Second, func() bool {
		h, _ := f.eng.Head(ctx, ns)
		return h == 5
	})

	// Rows stay exactly contiguous across the evict/resume cycle — no gap,
	// no duplicate — on both the primary and the follower.
	for _, m := range []*Node{p, f} {
		rr, err := m.eng.Read(ctx, ns, 0, 5)
		if err != nil || int64(len(rr.Records)) != 5 {
			t.Fatalf("%s rows = %d (%v), want 5", m.cfg.InstanceID, len(rr.Records), err)
		}

		for i := range rr.Records {
			if rr.Records[i]["i"] != int64(i) {
				t.Fatalf("%s row %d = %v, want %d (gap or duplicate across the evict/resume cycle)",
					m.cfg.InstanceID, i, rr.Records[i]["i"], i)
			}
		}
	}
}

// TestFeedIdleEvictSyncAppendStillGetsItsReplicaAck is the durability
// question the eviction raises: AppendDurable parks in
// FeedServer.AwaitQuorum until SyncQuorum replicas' WRITTEN marks cover
// the batch, and those marks ride the ReportMarks stream that followOnce
// opens ALONGSIDE the Subscribe — so an idle eviction closes the mark
// stream too. Nothing is left to report the mark until the follower comes
// back, and it comes back only through FollowAll's digest poll noticing
// the primary is ahead. The contract this pins: the first sync append
// after an idle eviction still completes, paying at most one FollowPoll
// plus a subscribe, which is orders below SyncTimeout (5s) at the 250ms
// production FollowPoll default, which is what this test runs at (the
// rig's own 10ms would flatter the number).
func TestFeedIdleEvictSyncAppendStillGetsItsReplicaAck(t *testing.T) {
	ctx := context.Background()

	// Config.withDefaults' own FollowPoll default — the rig overrides it
	// to 10ms for speed, and the cost being measured here IS a poll, so
	// the measurement has to be taken at the figure production runs.
	productionPoll := func(cfg *Config) { cfg.FollowPoll = 250 * time.Millisecond }
	_, p, f := evictRig(t, time.Second, productionPoll)

	// Prime the pair over a live stream, so the eviction that follows is
	// an eviction of a converged stream and not a never-started one.
	if _, err := p.AppendDurable(ctx, ns, []types.Record{{"i": int64(0)}}); err != nil {
		t.Fatalf("first sync append: %v", err)
	}

	await(t, "follower converges on the primer", 5*time.Second, func() bool {
		h, _ := f.eng.Head(ctx, ns)
		return h == 1
	})

	await(t, "idle stream evicted", 10*time.Second, func() bool {
		return p.Status().FeedStreams == 0
	})

	// The measurement: a sync append to a namespace whose Subscribe (and
	// therefore mark) stream has been evicted.
	start := time.Now()
	res, err := p.AppendDurable(ctx, ns, []types.Record{{"i": int64(1)}})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("sync append after an idle eviction did NOT get its replica ack in %v: %v", elapsed, err)
	}

	if res.RowEnd+1 != 2 {
		t.Fatalf("sync append landed at %d, want row end 1", res.RowEnd)
	}

	t.Logf("sync append after an idle eviction completed in %v (FollowPoll=%v, SyncTimeout=%v)",
		elapsed, p.cfg.FollowPoll, p.cfg.SyncTimeout)

	// The ack must come from the replica's real durable mark, not from the
	// primary's own fsync: the follower is genuinely holding the row.
	await(t, "follower holds the sync-appended row", 5*time.Second, func() bool {
		h, _ := f.eng.Head(ctx, ns)
		return h == 2
	})

	// Headroom, not a stopwatch: the whole point is that the re-subscribe
	// cost sits far under SyncTimeout, so the eviction can never turn a
	// sync append into ErrDurabilityTimeout.
	if elapsed > p.cfg.SyncTimeout/2 {
		t.Errorf("sync append took %v, more than half of SyncTimeout %v — the re-subscribe cost is not comfortably under the durability deadline",
			elapsed, p.cfg.SyncTimeout)
	}
}
