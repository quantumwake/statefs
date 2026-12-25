package upstream

import (
	"context"
	"errors"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// fakeMember is a namespace as the proxy sees it: rows appended by the test,
// a Tail that ships them as they land (counting how many tails were opened),
// and a Page over what has landed.
type fakeMember struct {
	mu    sync.Mutex
	rows  []types.Record
	waits []chan struct{}
	tails atomic.Int32
	live  atomic.Int32
	// pageGate, when set, holds every Page until the test releases it, so
	// rows can land while a backfill is provably in progress.
	pageGate chan struct{}
	// refuse, when set, is the member refusing every tail before it opens.
	refuse error
	// opens and pages record which subject's ticket signed each tail and page.
	opens, pages []string
	// honourExp makes a tail end cleanly at its credential's expiry, as the
	// member's own `expired` does; refuseSubject is the member out of slots
	// for that subject (events_cap); movedAfter, when set, ends a tail with
	// moved once it has shipped that many rows.
	honourExp     bool
	refuseSubject string
	refuseCode    string
	movedHead     *int64
	// raws records the raw ticket of each tail; refuseRaw is the member
	// refusing one ticket with 401 (it no longer verifies there).
	raws      []string
	refuseRaw string
}

func cred(subject string, ttl time.Duration) Credential {
	return Credential{Raw: "t-" + subject, Exp: time.Now().Add(ttl), Subject: subject}
}

func (f *fakeMember) openedRaw() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.raws...)
}

func (f *fakeMember) opened() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.opens...)
}

// alice is the default viewer credential: an hour of life, subject alice.
var alice = Credential{Raw: "t-alice", Exp: time.Now().Add(time.Hour), Subject: "alice"}

func (f *fakeMember) append(n int) {
	f.mu.Lock()
	for i := 0; i < n; i++ {
		f.rows = append(f.rows, types.Record{"i": len(f.rows)})
	}
	ws := f.waits
	f.waits = nil
	f.mu.Unlock()
	for _, w := range ws {
		close(w)
	}
}

func (f *fakeMember) Tail(ctx context.Context, _, _ string, from int64, cred Credential, opened func(), fn func(int64, []types.Record) error) (int64, error) {
	f.mu.Lock()
	f.opens = append(f.opens, cred.Subject)
	f.raws = append(f.raws, cred.Raw)
	f.mu.Unlock()
	f.tails.Add(1)
	if f.refuse != nil {
		return from, f.refuse // the member's status line was not 200
	}
	if f.refuseRaw != "" && cred.Raw == f.refuseRaw {
		return from, &RefusedError{Status: 401}
	}
	if f.refuseSubject != "" && cred.Subject == f.refuseSubject {
		code := f.refuseCode
		if code == "" {
			code = "events_cap"
		}

		return from, &RefusedError{Status: 503, Code: code}
	}
	f.live.Add(1)
	defer f.live.Add(-1)
	opened()
	if f.movedHead != nil {
		return from, &MovedError{Head: f.movedHead}
	}
	expired := make(<-chan time.Time)
	if f.honourExp {
		expired = time.After(time.Until(cred.Exp))
	}
	at := from
	for {
		f.mu.Lock()
		if int64(len(f.rows)) > at {
			batch := append([]types.Record(nil), f.rows[at:]...) // a member hands out fresh slices; so must the fake
			f.mu.Unlock()
			if err := fn(at, batch); err != nil {
				return at, err
			}
			at += int64(len(batch))
			continue
		}
		w := make(chan struct{})
		f.waits = append(f.waits, w)
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return at, nil // cancelled: a clean end
		case <-expired:
			return at, nil // the member's own expired
		case <-w:
		}
	}
}

func (f *fakeMember) Page(_ context.Context, _, _ string, from, end int64, cred Credential, fn func(int64, []types.Record) error) error {
	f.mu.Lock()
	f.pages = append(f.pages, cred.Subject)
	f.mu.Unlock()
	if f.pageGate != nil {
		<-f.pageGate
	}
	f.mu.Lock()
	rows := append([]types.Record(nil), f.rows...)
	f.mu.Unlock()
	if end > int64(len(rows)) {
		end = int64(len(rows))
	}
	const page = 3
	for p := from; p < end; p += page {
		q := p + page
		if q > end {
			q = end
		}
		if err := fn(p, rows[p:q]); err != nil {
			return err
		}
	}
	return nil
}

// collect reads a viewer until it ends or the test stops, recording every
// position seen and how many times.
func collect(v *Viewer) (*sync.Map, chan End) {
	seen := &sync.Map{}
	ended := make(chan End, 1)
	go func() {
		for b := range v.C {
			for i := range b.Records {
				p := b.Offset + int64(i)
				n, _ := seen.LoadOrStore(p, new(int32))
				atomic.AddInt32(n.(*int32), 1)
			}
		}
		ended <- <-v.Done
	}()
	return seen, ended
}

func count(seen *sync.Map, upTo int64) (missing, dup int) {
	for p := int64(0); p < upTo; p++ {
		n, ok := seen.Load(p)
		switch {
		case !ok:
			missing++
		case atomic.LoadInt32(n.(*int32)) > 1:
			dup++
		}
	}
	return
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTwoViewersOfOneNamespaceShareOneUpstream(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8, Window: 64}, m)
	v1, err := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	if err != nil {
		t.Fatal(err)
	}
	s1, _ := collect(v1)
	s2, _ := collect(v2)
	m.append(5)
	waitFor(t, func() bool { a, _ := count(s1, 5); b, _ := count(s2, 5); return a == 0 && b == 0 }, "both viewers to see 5 rows")
	if got := m.tails.Load(); got != 1 {
		t.Fatalf("tails opened = %d, want 1: viewers did not share the upstream", got)
	}
	if mgr.Open() != 1 {
		t.Fatalf("open upstreams = %d, want 1", mgr.Open())
	}
	v1.Close()
	v2.Close()
}

func TestALateJoinerIsBackfilledThenLiveWithoutGapOrDuplicate(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8, Window: 4, ViewerBuffer: 64}, m)
	first, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	sFirst, _ := collect(first)
	for i := 0; i < 5; i++ { // 20 rows in five batches; the window keeps only the last 4 rows
		m.append(4)
		n := int64(4 * (i + 1))
		waitFor(t, func() bool { a, _ := count(sFirst, n); return a == 0 }, "the first viewer to catch up")
	}

	m.pageGate = make(chan struct{})                                               // the backfill will not start until the test says so
	late, err := mgr.Attach(context.Background(), "http://member", "ns", 0, alice) // behind the window: a late joiner
	if err != nil {
		t.Fatal(err)
	}
	sLate, _ := collect(late)
	m.append(7) // rows land while the backfill is provably still to run
	waitFor(t, func() bool { a, _ := count(sFirst, 27); return a == 0 }, "the first viewer to see the 7 live rows")
	close(m.pageGate) // now the backfill pages [0, 20)
	waitFor(t, func() bool { a, _ := count(sLate, 27); return a == 0 }, "the late joiner to reach 27: 20 by backfill, 7 collected live meanwhile")
	if missing, dup := count(sLate, 27); missing != 0 || dup != 0 {
		t.Fatalf("late joiner: missing=%d dup=%d across the backfill and live", missing, dup)
	}
	if got := m.tails.Load(); got != 1 {
		t.Fatalf("tails opened = %d, want 1: the late joiner must not reopen or rewind the upstream", got)
	}
	first.Close()
	late.Close()
}

func TestAJoinerWithinTheWindowIsReplayedFromIt(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8, Window: 64}, m)
	first, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	sFirst, _ := collect(first)
	m.append(10)
	waitFor(t, func() bool { a, _ := count(sFirst, 10); return a == 0 }, "10 rows")
	v, _ := mgr.Attach(context.Background(), "http://member", "ns", 6, alice)
	s, _ := collect(v)
	waitFor(t, func() bool { _, ok := s.Load(int64(9)); return ok }, "the replay to reach 9")
	if _, ok := s.Load(int64(5)); ok {
		t.Fatal("a joiner at 6 was handed row 5")
	}
	if missing, dup := count(s, 10); missing != 6 || dup != 0 { // rows 0..5 correctly absent
		t.Fatalf("replay from 6: missing=%d (want 6, the rows before it) dup=%d", missing, dup)
	}
	first.Close()
	v.Close()
}

func TestASlowViewerIsDroppedAloneAndTheUpstreamKeepsReading(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8, Window: 64, ViewerBuffer: 1}, m)
	slow, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	good, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	sGood, _ := collect(good)
	// slow never reads slow.C. One delivery per row: wait for the good viewer
	// to see each row before the next lands, so six batches reach a buffer
	// that holds one.
	for i := 0; i < 6; i++ {
		m.append(1)
		n := int64(i + 1)
		waitFor(t, func() bool { a, _ := count(sGood, n); return a == 0 }, "the good viewer to see the next row")
	}
	select {
	case end := <-slow.Done:
		if end.Reason != "slow" || !errors.Is(end.Err, ErrSlowViewer) {
			t.Fatalf("slow viewer ended with %+v, want slow/ErrSlowViewer", end)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the slow viewer was buffered for instead of dropped")
	}
	if m.live.Load() != 1 || mgr.Open() != 1 {
		t.Fatalf("the upstream did not keep reading: live tails %d, open %d", m.live.Load(), mgr.Open())
	}
	good.Close()
}

func TestTheUpstreamEndsWhenItsLastViewerLeaves(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8}, m)
	v, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	waitFor(t, func() bool { return m.live.Load() == 1 }, "the tail to open")
	v.Close()
	waitFor(t, func() bool { return m.live.Load() == 0 && mgr.Open() == 0 }, "the tail to close")
}

func TestOffAndAtCapacityRefuseNewUpstreamsOnly(t *testing.T) {
	m := &fakeMember{}
	if _, err := New(Config{}, m).Attach(context.Background(), "http://member", "ns", 0, alice); !errors.Is(err, ErrDisabled) {
		t.Fatalf("off switch: %v, want ErrDisabled", err)
	}
	mgr := New(Config{MaxUpstreams: 1}, m)
	v, err := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Attach(context.Background(), "http://member", "other", 0, alice); !errors.Is(err, ErrAtCapacity) {
		t.Fatalf("second namespace at capacity: %v, want ErrAtCapacity", err)
	}
	if _, err := mgr.Attach(context.Background(), "http://member", "ns", 0, alice); err != nil {
		t.Fatalf("a second viewer of an OPEN namespace must not be refused: %v", err)
	}
	v.Close()
}

func TestAnUpstreamEndIsRelayedToEveryViewer(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8}, m)
	v1, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	v2, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	_, e1 := collect(v1)
	_, e2 := collect(v2)
	m.append(3)
	waitFor(t, func() bool { return m.live.Load() == 1 }, "the tail")
	// the member ends the tail (expired): the manager cancels nothing itself,
	// so end it from the member's side by cancelling the upstream context.
	mgr.mu.Lock()
	for _, up := range mgr.ups {
		up.cancel()
	}
	mgr.mu.Unlock()
	for _, ch := range []chan End{e1, e2} {
		select {
		case end := <-ch:
			if end.Reason != "upstream" || end.At != 3 {
				t.Fatalf("viewer ended with %+v, want upstream at 3", end)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a viewer never heard that the upstream ended")
		}
	}
	waitFor(t, func() bool { return mgr.Open() == 0 }, "the upstream to be forgotten")
	// and a viewer can come back: a fresh upstream is opened
	v3, err := mgr.Attach(context.Background(), "http://member", "ns", 3, alice)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return m.tails.Load() == 2 }, "a fresh tail after the end")
	v3.Close()
}

// A backfill paces itself to the viewer: a joiner far behind, reading
// slowly through a one-batch buffer, gets every row and is never dropped as
// slow. The page is the viewer's own read, so waiting on the viewer is
// backpressure, not a stall of the upstream (which keeps flowing to the
// other viewer).
func TestABackfillWaitsForTheViewerInsteadOfDroppingIt(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8, Window: 4, ViewerBuffer: 1}, m)
	first, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	sFirst, _ := collect(first)
	m.append(100)
	waitFor(t, func() bool { a, _ := count(sFirst, 100); return a == 0 }, "the first viewer to see 100 rows")
	late, err := mgr.Attach(context.Background(), "http://member", "ns", 0, alice) // 34 pages into a buffer of 1
	if err != nil {
		t.Fatal(err)
	}
	seen := &sync.Map{}
	ended := make(chan End, 1)
	go func() {
		for b := range late.C {
			time.Sleep(2 * time.Millisecond) // a slow reader
			for i := range b.Records {
				seen.Store(b.Offset+int64(i), true)
			}
		}
		ended <- <-late.Done
	}()
	m.append(10) // and the upstream keeps flowing meanwhile
	waitFor(t, func() bool { a, _ := count(sFirst, 110); return a == 0 }, "the first viewer to see the live rows")
	waitFor(t, func() bool { _, ok := seen.Load(int64(109)); return ok }, "the slow late joiner to reach 110")
	for p := int64(0); p < 110; p++ {
		if _, ok := seen.Load(p); !ok {
			t.Fatalf("slow late joiner missed row %d", p)
		}
	}
	late.Close()
	if end := <-ended; end.Reason != "closed" {
		t.Fatalf("slow late joiner ended with %+v, want closed (it was never dropped)", end)
	}
	first.Close()
}

// Attach and append hammer each other. Every viewer, whichever path it took
// (live, replay from the window, backfill) and whatever the timing, sees
// rows contiguous from its own position; nobody ends with a gap. This is
// RFC-0027 I-4 as the cursor guarantees it.
func TestConcurrentJoinersAlwaysSeeContiguousRowsFromTheirPosition(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8, Window: 8, ViewerBuffer: 256}, m)
	anchor, err := mgr.Attach(context.Background(), "http://member", "ns", 0, alice) // keeps the upstream open
	if err != nil {
		t.Fatal(err)
	}
	_, anchorEnded := collect(anchor)
	stop := make(chan struct{})
	var feeder sync.WaitGroup
	feeder.Add(1)
	go func() {
		defer feeder.Done()
		for {
			select {
			case <-stop:
				return
			default:
				m.append(1 + rand.IntN(3))
				runtime.Gosched()
			}
		}
	}()
	const viewers = 400
	var wg sync.WaitGroup
	var gaps, slow, upstreamEnds atomic.Int32
	for i := 0; i < viewers; i++ {
		m.mu.Lock()
		n := int64(len(m.rows))
		m.mu.Unlock()
		from := rand.Int64N(n + 6) // behind the window, inside it, at live, or ahead of it
		v, err := mgr.Attach(context.Background(), "http://member", "ns", from, alice)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(from int64, v *Viewer) {
			defer wg.Done()
			next, target := from, n+10
			for b := range v.C {
				if b.Offset != next {
					t.Errorf("viewer from %d: got a batch at %d, wanted %d (%s)", from, b.Offset, next, map[bool]string{true: "gap", false: "duplicate"}[b.Offset > next])
					v.Close()
					continue
				}
				next = b.Offset + int64(len(b.Records))
				if next >= target {
					v.Close()
				}
			}
			switch end := <-v.Done; end.Reason {
			case "closed":
				if next < target {
					t.Errorf("viewer from %d stopped at %d before reaching %d", from, next, target)
				}
			case "gap":
				gaps.Add(1)
				t.Errorf("viewer from %d ended with a gap at %d", from, end.At)
			case "slow": // legitimate under this load: its rows were contiguous up to the drop
				slow.Add(1)
			case "upstream": // only legitimate if the anchor itself was dropped and the upstream went with it
				upstreamEnds.Add(1)
			default:
				t.Errorf("viewer from %d ended with %+v", from, end)
			}
		}(from, v)
		runtime.Gosched()
	}
	wg.Wait()
	close(stop)
	feeder.Wait()
	if g := gaps.Load(); g != 0 {
		t.Fatalf("%d viewers ended with a gap; the page always covers [from, live) here, so a gap is the proxy's fault", g)
	}
	if s := slow.Load(); s != 0 {
		t.Logf("%d viewers were dropped as slow (their rows were contiguous up to the drop)", s)
	}
	anchorDropped := false
	select {
	case <-anchorEnded:
		anchorDropped = true
	default:
	}
	if u := upstreamEnds.Load(); u != 0 && !anchorDropped {
		t.Fatalf("%d viewers saw the upstream end while the anchor held it open", u)
	}
	anchor.Close()
}

// A member that refuses the tail is relayed before the viewer's first byte:
// WaitOpen answers the member's own error, and the upstream is forgotten
// so the next attach tries again.
func TestWaitOpenRelaysTheMembersRefusal(t *testing.T) {
	refusal := errors.New("member answered HTTP 503: events_cap")
	m := &fakeMember{refuse: refusal}
	mgr := New(Config{MaxUpstreams: 8}, m)
	v, err := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.WaitOpen(context.Background()); !errors.Is(err, refusal) {
		t.Fatalf("WaitOpen = %v, want the member's refusal", err)
	}
	waitFor(t, func() bool { return mgr.Open() == 0 }, "the refused upstream to be forgotten")

	m.refuse = nil // the member has a slot now
	v2, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, alice)
	if err := v2.WaitOpen(context.Background()); err != nil {
		t.Fatalf("WaitOpen after the member accepted = %v", err)
	}
	v3, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, alice) // shares an open upstream: at once
	if err := v3.WaitOpen(context.Background()); err != nil {
		t.Fatal(err)
	}
	v2.Close()
	v3.Close()
}

// §6.3.1 / Q3: before the ticket the tail runs under expires, the upstream
// reopens from its own position under an attached viewer's fresher ticket.
// Neither viewer sees a gap, a duplicate or an end; the member saw two
// opens, alice's then bob's.
func TestTheUpstreamRotatesOntoAnAttachedViewersTicketBeforeItExpires(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8, Rotation: 200 * time.Millisecond}, m)
	a, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("alice", 700*time.Millisecond))
	b, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("bob", time.Hour))
	sa, ea := collect(a)
	sb, _ := collect(b)
	m.append(3)
	waitFor(t, func() bool { x, _ := count(sa, 3); y, _ := count(sb, 3); return x == 0 && y == 0 }, "3 rows to both")
	waitFor(t, func() bool { return len(m.opened()) == 2 }, "the tail to be reopened under bob before alice's ticket expires")
	if got := m.opened(); got[0] != "alice" || got[1] != "bob" {
		t.Fatalf("opens = %v, want [alice bob]", got)
	}
	m.append(2) // after the rotation: still flowing, from the position reached
	waitFor(t, func() bool { x, _ := count(sa, 5); y, _ := count(sb, 5); return x == 0 && y == 0 }, "rows after the rotation")
	for _, s := range []*sync.Map{sa, sb} {
		if missing, dup := count(s, 5); missing != 0 || dup != 0 {
			t.Fatalf("across the rotation: missing=%d dup=%d", missing, dup)
		}
	}
	select {
	case end := <-ea:
		t.Fatalf("alice's viewer ended across the rotation: %+v", end)
	default:
	}
	if mgr.Reopened() != 1 || mgr.Open() != 1 {
		t.Fatalf("reopened=%d open=%d, want 1 and 1", mgr.Reopened(), mgr.Open())
	}
	a.Close()
	b.Close()
}

// A ticket already inside its last window is not rotated away from by the
// clock, and nothing fresher is attached: the tail runs to the member's own
// expiry, then ends cleanly, and the viewer reconnects under its own ticket.
func TestALoneTicketRunsToItsExpiryThenTheViewerReconnects(t *testing.T) {
	m := &fakeMember{honourExp: true}
	mgr := New(Config{MaxUpstreams: 8, Rotation: 5 * time.Second}, m)
	v, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("alice", 300*time.Millisecond))
	_, ended := collect(v)
	select {
	case end := <-ended:
		if end.Reason != "upstream" || end.Err != nil {
			t.Fatalf("ended with %+v, want a clean upstream end", end)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the tail did not end at the ticket's expiry")
	}
	if got := m.opened(); len(got) != 1 {
		t.Fatalf("opens = %v, want alice once: nothing fresher to rotate onto, and no reopen under a ticket in its last window", got)
	}
	waitFor(t, func() bool { return mgr.Open() == 0 }, "the upstream to be forgotten")
}

// §6.3.1 condition 2: when the viewer whose ticket the tail runs under
// leaves, the ticket is used for at most the rotation window more, then
// the tail reopens under a viewer still attached.
func TestAnOrphanedTicketIsLetGoWithinTheWindow(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8, Rotation: 200 * time.Millisecond}, m)
	a, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("alice", time.Hour))
	b, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("bob", time.Hour))
	sb, eb := collect(b)
	a.Close()
	waitFor(t, func() bool { return len(m.opened()) == 2 }, "the tail to be reopened under bob after alice left")
	if got := m.opened(); got[1] != "bob" {
		t.Fatalf("opens = %v, want the second under bob", got)
	}
	m.append(2)
	waitFor(t, func() bool { x, _ := count(sb, 2); return x == 0 }, "bob still receiving")
	select {
	case end := <-eb:
		t.Fatalf("bob's viewer ended: %+v", end)
	default:
	}
	b.Close()
}

func TestATenantCapRefusalRotatesToTheNextSubject(t *testing.T) {
	m := &fakeMember{refuseSubject: "alice", refuseCode: "events_cap_tenant"}
	mgr := New(Config{MaxUpstreams: 8, Rotation: 200 * time.Millisecond}, m)
	a, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("alice", time.Hour))
	b, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("bob", time.Hour))
	defer a.Close()
	defer b.Close()
	waitFor(t, func() bool { return len(m.opened()) >= 2 }, "the tenant-cap refusal to rotate onto bob")
	got := m.opened()
	if got[0] != "alice" || got[1] != "bob" {
		t.Fatalf("opens = %v, want alice then bob", got)
	}
}

// §6.3.5 edge 1: the rotation prefers the subject fronting the fewest
// upstreams on this replica; and a member out of slots for that subject
// (events_cap) is retried under the next.
func TestARotationPrefersTheLeastLoadedSubjectAndSkipsOneTheMemberRefuses(t *testing.T) {
	m := &fakeMember{refuseSubject: "bob"}
	mgr := New(Config{MaxUpstreams: 8, Rotation: 200 * time.Millisecond}, m)
	// carol already fronts another namespace's upstream
	other, _ := mgr.Attach(context.Background(), "http://member", "other", 0, cred("carol", time.Hour))
	defer other.Close()
	a, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("alice", 600*time.Millisecond))
	b, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("bob", 30*time.Minute))
	c, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("carol", time.Hour)) // later expiry than bob, but loaded
	sc, ec := collect(c)
	collect(a)
	collect(b)
	waitFor(t, func() bool { return len(m.opened()) == 4 }, "the rotation to try bob (refused) then carol")
	got := m.opened()
	if got[2] != "bob" || got[3] != "carol" {
		t.Fatalf("opens = %v, want [... alice bob carol]: bob (0 upstreams) preferred over carol (1), then carol after the member refused bob", got)
	}
	m.append(1)
	waitFor(t, func() bool { x, _ := count(sc, 1); return x == 0 }, "rows under carol's ticket")
	select {
	case end := <-ec:
		t.Fatalf("carol's viewer ended: %+v", end)
	default:
	}
	a.Close()
	b.Close()
	c.Close()
}

// A late joiner's backfill is signed with its own ticket, never another
// viewer's.
func TestABackfillIsSignedWithTheJoinersOwnTicket(t *testing.T) {
	m := &fakeMember{}
	mgr := New(Config{MaxUpstreams: 8, Window: 2}, m)
	first, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("alice", time.Hour))
	s1, _ := collect(first)
	m.append(10)
	waitFor(t, func() bool { x, _ := count(s1, 10); return x == 0 }, "10 rows")
	late, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, cred("bob", time.Hour))
	s2, _ := collect(late)
	waitFor(t, func() bool { x, _ := count(s2, 10); return x == 0 }, "the backfill")
	m.mu.Lock()
	pages := append([]string(nil), m.pages...)
	m.mu.Unlock()
	if len(pages) == 0 || pages[0] != "bob" {
		t.Fatalf("pages signed by %v, want bob", pages)
	}
	first.Close()
	late.Close()
}

// S5: a member's moved ends every viewer with reason moved and the head the
// member gave, so the listener relays the identical frame.
func TestAMovedEndIsTypedForTheListener(t *testing.T) {
	head := int64(7)
	m := &fakeMember{movedHead: &head}
	mgr := New(Config{MaxUpstreams: 8}, m)
	v, _ := mgr.Attach(context.Background(), "http://member", "ns", 9, cred("alice", time.Hour))
	_, ended := collect(v)
	select {
	case end := <-ended:
		var moved *MovedError
		if end.Reason != "moved" || !errors.As(end.Err, &moved) || moved.Head == nil || *moved.Head != 7 {
			t.Fatalf("ended with %+v, want moved with head 7", end)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no end")
	}
}
