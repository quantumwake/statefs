package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestReapHoldsJudgementAfterADirectoryOutage pins STAB-REP-6 (code review
// 2026-09-21): the first sweep after the DIRECTORY was away must not judge
// instances on heartbeats they had nobody to send to. Before the fix that
// sweep took every instance ACTIVE -> SUSPECT -> DEAD in one pass — the
// primary included — and re-elected the fleet for nothing.
//
// Real elapsed time with small TTLs, so the same steps prove the defect on
// the unfixed tree: sweep, be away for longer than the suspect TTL, sweep
// again with every heartbeat stale (as an outage leaves them).
func TestReapHoldsJudgementAfterADirectoryOutage(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := seedGroup(t, s, t.Name()+time.Now().Format("150405.000"))
	prefix := nodeID[:len(nodeID)-6]
	// The gap between the grace sweep and the next one must stay well under
	// deadTTL, or that sweep reads as another outage and holds again; with
	// the race detector on a slow runner the calls in between take hundreds
	// of milliseconds, so the margin is seconds, not a hair.
	const suspectTTL, deadTTL = 500 * time.Millisecond, 3 * time.Second

	statusOf := func(id string) cluster.InstanceStatus {
		t.Helper()
		members, err := s.InstancesByGroup(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if m.ID == id {
				return m.Status
			}
		}
		t.Fatalf("instance %s not in group", id)
		return ""
	}
	primaryIs := func(id string) bool {
		p, ok, _ := s.PrimaryOf(ctx, nodeID)
		return ok && p.ID == id
	}

	// A normal sweep while everyone is fresh: nothing changes, and the
	// referee's watermark is stamped.
	if _, _, err := s.ReapInstances(ctx, suspectTTL, deadTTL); err != nil {
		t.Fatal(err)
	}

	// The directory goes away for longer than the DEAD TTL — the outage
	// past which the old sweep would declare everyone dead. While it is
	// away nobody can heartbeat, so every last_heartbeat goes stale — for
	// the healthy members exactly as for a dead one.
	time.Sleep(deadTTL + 100*time.Millisecond)
	if _, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_node_instance SET last_heartbeat = now() - interval '1 hour'
		  WHERE node_id = $1`, nodeID); err != nil {
		t.Fatal(err)
	}

	// The first sweep back: it must HOLD. Nothing is judged, the primary
	// keeps its role, nothing is promoted.
	promoted, _, err := s.ReapInstances(ctx, suspectTTL, deadTTL)
	if err != nil {
		t.Fatal(err)
	}
	if len(promoted) != 0 {
		t.Fatalf("the first sweep after the directory's own outage promoted %v: a healthy primary was deposed for the referee's absence", promoted)
	}
	for _, id := range []string{prefix + "-p", prefix + "-r1", prefix + "-r2"} {
		if st := statusOf(id); st != cluster.InstanceActive {
			t.Fatalf("%s is %s after the first sweep back, want ACTIVE (judged on heartbeats it had nobody to send to)", id, st)
		}
	}
	if !primaryIs(prefix + "-p") {
		t.Fatal("the primary lost its role on the first sweep after the directory's outage")
	}
	if until, open, err := s.SweepGrace(ctx); err != nil || !open || time.Until(until) > suspectTTL {
		t.Fatalf("a grace window of one suspect TTL must be open: until=%v open=%v err=%v", until, open, err)
	}

	// During the grace the live members are heard again; r2 is truly gone
	// and stays silent.
	for _, id := range []string{prefix + "-p", prefix + "-r1"} {
		if _, _, err := s.HeartbeatInstance(ctx, id, cluster.Heartbeat{Seq: 1, SentAt: time.Now().UTC()}); err != nil {
			t.Fatalf("heartbeat %s: %v", id, err)
		}
	}

	// The window closes (one suspect TTL; well inside the dead TTL, so this
	// gap is a normal one, not another outage); the next sweep judges again
	// — on fresh evidence.
	// The silent member is judged (its heartbeat is an hour old: SUSPECT,
	// then DEAD past the dead TTL, in one pass); the ones that were heard
	// are not; the primary still leads.
	time.Sleep(suspectTTL + 100*time.Millisecond)
	// Real members beat every few seconds, so the live ones are heard
	// again just before the sweep too — one beat at the start of a grace
	// window would itself be stale by its end.
	for _, id := range []string{prefix + "-p", prefix + "-r1"} {
		if _, _, err := s.HeartbeatInstance(ctx, id, cluster.Heartbeat{Seq: 2, SentAt: time.Now().UTC()}); err != nil {
			t.Fatalf("heartbeat %s: %v", id, err)
		}
	}
	if _, _, err := s.ReapInstances(ctx, suspectTTL, deadTTL); err != nil {
		t.Fatal(err)
	}
	if st := statusOf(prefix + "-r2"); st != cluster.InstanceDead {
		t.Fatalf("the member that stayed silent through the grace is %s, want DEAD (the grace is a hold, not an amnesty)", st)
	}
	for _, id := range []string{prefix + "-p", prefix + "-r1"} {
		if st := statusOf(id); st != cluster.InstanceActive {
			t.Fatalf("%s is %s after the grace, want ACTIVE (it was heard)", id, st)
		}
	}
	if !primaryIs(prefix + "-p") {
		t.Fatal("the primary lost its role after the grace although it was heard")
	}
	if _, open, _ := s.SweepGrace(ctx); open {
		t.Fatal("the grace window is still reported open after it closed")
	}
}
