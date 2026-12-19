package upstream

import (
	"context"
	"testing"
	"time"
)

// ticketOf is a ticket of subject with its own raw value, so one subject
// can hold several tickets at once (one user in many tabs, or an
// application identity behind every viewer).
func ticketOf(subject, raw string, ttl time.Duration) Credential {
	return Credential{Raw: raw, Exp: time.Now().Add(ttl), Subject: subject}
}

// §6.3.1 / Q3 when every viewer is one subject: before the ticket the tail
// runs under expires, the upstream reopens under a fresher ticket of the
// SAME subject. No viewer is ended and no row is missed or repeated. The
// old code skipped every ticket of a subject it had used, so the upstream
// ended at exp − rotation and every viewer reconnected.
func TestTheUpstreamRotatesOntoAFresherTicketOfTheSameSubject(t *testing.T) {
	m := &fakeMember{honourExp: true}
	mgr := New(Config{MaxUpstreams: 8, Rotation: 200 * time.Millisecond}, m)
	a, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, ticketOf("alice", "t-alice-1", 700*time.Millisecond))
	b, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, ticketOf("alice", "t-alice-2", time.Hour))
	sa, ea := collect(a)
	sb, eb := collect(b)
	m.append(3)
	waitFor(t, func() bool { x, _ := count(sa, 3); y, _ := count(sb, 3); return x == 0 && y == 0 }, "3 rows to both")
	waitFor(t, func() bool { return len(m.openedRaw()) == 2 }, "the tail to reopen under alice's fresher ticket")
	if got := m.openedRaw(); got[0] != "t-alice-1" || got[1] != "t-alice-2" {
		t.Fatalf("tails opened under %v, want [t-alice-1 t-alice-2]", got)
	}
	time.Sleep(700 * time.Millisecond) // past the first ticket's own expiry
	m.append(2)
	waitFor(t, func() bool { x, _ := count(sa, 5); y, _ := count(sb, 5); return x == 0 && y == 0 }, "rows after the rotation")
	for _, e := range []chan End{ea, eb} {
		select {
		case end := <-e:
			t.Fatalf("a viewer ended across a same-subject rotation: %+v", end)
		default:
		}
	}
	if missing, dup := count(sa, 5); missing != 0 || dup != 0 {
		t.Fatalf("across the rotation: missing=%d dup=%d", missing, dup)
	}
	if mgr.Reopened() != 1 || mgr.Open() != 1 {
		t.Fatalf("reopened=%d open=%d, want 1 and 1", mgr.Reopened(), mgr.Open())
	}
	if got := mgr.Subjects()["alice"]; got != 1 {
		t.Fatalf("alice fronts %d upstreams, want 1: the rotation must move the charge, not add one", got)
	}
	a.Close()
	b.Close()
}

// A rotation never outlives a ticket: when the only other ticket of the
// subject is inside its own rotation window, nothing is fresh enough, and
// the upstream ends at the member's expiry. The viewers reconnect under
// their own tickets.
func TestASameSubjectRotationSkipsATicketInsideItsWindow(t *testing.T) {
	m := &fakeMember{honourExp: true}
	mgr := New(Config{MaxUpstreams: 8, Rotation: 5 * time.Second}, m)
	a, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, ticketOf("alice", "t-alice-1", 300*time.Millisecond))
	b, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, ticketOf("alice", "t-alice-2", 2*time.Second))
	_, ea := collect(a)
	_, eb := collect(b)
	for _, e := range []chan End{ea, eb} {
		select {
		case end := <-e:
			if end.Reason != "upstream" || end.Err != nil {
				t.Fatalf("ended with %+v, want a clean upstream end", end)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the upstream outlived its ticket")
		}
	}
	if got := m.openedRaw(); len(got) != 1 {
		t.Fatalf("tails opened under %v, want t-alice-1 only: t-alice-2 is inside its rotation window", got)
	}
}

// A ticket the member refuses (it no longer verifies there: expired early,
// or revoked) is not retried and not skipped past: the refusal ends the
// upstream, so every viewer ends and reconnects under its own ticket, and
// the member checks each one again.
func TestAFresherTicketTheMemberRefusesEndsTheViewers(t *testing.T) {
	m := &fakeMember{refuseRaw: "t-alice-2"}
	mgr := New(Config{MaxUpstreams: 8, Rotation: 200 * time.Millisecond}, m)
	a, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, ticketOf("alice", "t-alice-1", 600*time.Millisecond))
	b, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, ticketOf("alice", "t-alice-2", time.Hour))
	c, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, ticketOf("alice", "t-alice-3", 30*time.Minute))
	_, ea := collect(a)
	_, eb := collect(b)
	_, ec := collect(c)
	for _, e := range []chan End{ea, eb, ec} {
		select {
		case end := <-e:
			if end.Reason != "upstream" || end.Err == nil {
				t.Fatalf("ended with %+v, want the member's refusal", end)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("a refused rotation did not end the viewers")
		}
	}
	if got := m.openedRaw(); len(got) != 2 || got[1] != "t-alice-2" {
		t.Fatalf("tails opened under %v, want [t-alice-1 t-alice-2]: no retry past a refusal that is not events_cap", got)
	}
}

// §6.3.1 condition 2 with one ticket in two streams: a client may open
// several streams with one ticket. When one of them leaves, the ticket
// still has a viewer behind it, so it is not orphaned and the tail goes on
// under it.
func TestATicketWithAnotherViewerStillAttachedIsNotOrphaned(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8, Rotation: 100 * time.Millisecond}, m)
	shared := ticketOf("alice", "t-alice-1", time.Hour)
	a, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, shared)
	b, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, shared)
	sb, eb := collect(b)
	a.Close()
	time.Sleep(400 * time.Millisecond) // well past the orphan window
	m.append(2)
	waitFor(t, func() bool { x, _ := count(sb, 2); return x == 0 }, "rows to the viewer still attached")
	select {
	case end := <-eb:
		t.Fatalf("the remaining viewer ended: %+v", end)
	default:
	}
	if got := m.openedRaw(); len(got) != 1 {
		t.Fatalf("tails opened under %v, want one: the ticket still had a viewer", got)
	}
	b.Close()
}
