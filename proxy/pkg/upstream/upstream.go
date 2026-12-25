// Package upstream is RFC-0027 stage 1: the stream proxy's upstream manager.
//
// One live tail per (namespace, member), however many viewers watch it. The
// manager finds or creates that upstream, keeps a small bounded window of
// the rows it last shipped, and fans each batch out to every attached viewer
// through the viewer's own bounded buffer. A viewer that cannot keep up is
// dropped, alone; the goroutine reading the upstream never waits on a viewer
// (RFC-0027 I-7), because the member drops a reader that stops reading
// (RFC-0025 I-5) and that reader is us.
//
// A viewer that asks for a position older than the window is a late joiner:
// it is attached first, so nothing it will need is lost, then backfilled by
// a paged read from its own position up to where the live stream was when
// it attached, and only then handed the live batches it collected meanwhile.
//
// Every viewer carries one cursor: the next position it must be handed. It
// is enforced at the one place a batch enters the viewer's channel (push):
// rows before the cursor are trimmed away, a batch starting past it is a
// gap that ends the viewer (it reconnects from End.At and misses nothing),
// and a send advances it. So no gap and no duplicate (RFC-0027 I-4) holds
// by construction, whichever path a viewer took and whatever the timing.
//
// Nothing here knows about tickets, HTTP or the member: Source is the seam
// (client.Events and client.Scan in production, a fake in the oracles), and
// stage 2 puts the listener and the ticket verifier in front of Attach.
// The whole package is off until Config.MaxUpstreams is set (PROXY_UPSTREAM_MAX).
package upstream

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// Source is the member as the proxy sees it: a live tail and a paged read,
// each signed with a viewer's own credential (RFC-0027 §6.3.1: the proxy
// holds none of its own). Tail follows client.Events: it delivers batches
// from the position asked and returns the position reached when the
// stream ends; it calls opened once the member has accepted the stream
// (its status line is 200), so a listener can refuse a viewer before its
// own first byte when the member refused the upstream. A tail the member
// ended with `moved` returns *MovedError; one it refused before opening
// returns *RefusedError. Page follows client.Scan: it delivers [from, end)
// in order and returns when done.
type Source interface {
	Tail(ctx context.Context, memberURL, namespace string, from int64, cred Credential, opened func(), fn func(offset int64, records []types.Record) error) (int64, error)
	Page(ctx context.Context, memberURL, namespace string, from, end int64, cred Credential, fn func(offset int64, records []types.Record) error) error
}

// Credential is a viewer's grant ticket as the proxy holds it: the raw
// ticket (which is also the MAC key, so the proxy signs its own upstream
// requests with it), when it expires, and whose it is. The proxy verified
// it before it ever reaches here.
type Credential struct {
	Raw     string
	Exp     time.Time
	Subject string
}

// MovedError is a tail the member ended with `moved`: the namespace is
// not (or no longer) at that member, whose head, if it said, is Head.
// WrongGroup: the member refused the ticket, which names another node group
// (RFC-0036), so either the member or the ticket is from before a move.
type MovedError struct {
	Head       *int64
	WrongGroup bool
}

func (e *MovedError) Error() string { return "upstream: the member answered moved" }

// RefusedError is a tail the member refused before its first byte, with
// the member's own status and code (events_cap, over_memory_budget, ...).
type RefusedError struct {
	Status int
	Code   string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("upstream: the member refused the tail: HTTP %d %s", e.Status, e.Code)
}

// eventsCapRefusal is a live-read count cap. The member names the cap.
// The proxy rotates on each of them, the same as events_cap.
func eventsCapRefusal(code string) bool {
	switch code {
	case "events_cap", "events_cap_identity", "events_cap_tenant":
		return true
	default:
		return false
	}
}

// Config is the manager's shape. MaxUpstreams 0 keeps the manager off.
type Config struct {
	MaxUpstreams int // distinct (namespace, member) upstreams at once; 0 = off (PROXY_UPSTREAM_MAX)
	Window       int // rows the fan-out window keeps per upstream (default 1024)
	ViewerBuffer int // batches a viewer may have in flight before it is dropped (default 4)
	// Rotation is how long before a credential's expiry the upstream is
	// reopened under another attached viewer's, and how long at most an
	// upstream keeps using the ticket of a viewer that has left (RFC-0027
	// §6.3.1 condition 2, Q3: exp − 30 s). Default 30 s.
	Rotation time.Duration
}

var (
	// ErrDisabled: the manager is off (MaxUpstreams 0); a caller falls back to the member.
	ErrDisabled = errors.New("upstream: the stream proxy is off")
	// ErrAtCapacity: no slot for a NEW (namespace, member) upstream; existing ones are unaffected.
	ErrAtCapacity = errors.New("upstream: at capacity for new upstreams")
	// ErrSlowViewer ends a viewer whose buffer was full when a batch arrived.
	ErrSlowViewer = errors.New("upstream: viewer too slow; dropped")
	// ErrGap ends a viewer that would otherwise be handed rows past its
	// cursor; it reconnects from End.At and resumes with nothing missing.
	ErrGap = errors.New("upstream: rows missing before the viewer's position; dropped")
	// ErrUpstreamClosed: the member ended the tail before accepting it, with
	// no error of its own (WaitOpen's answer when there is nothing better).
	ErrUpstreamClosed = errors.New("upstream: the member closed the tail before it opened")
)

// Batch is what a viewer receives: rows starting at Offset.
type Batch struct {
	Offset  int64
	Records []types.Record
}

// End says why a viewer's stream is over. Reason is "upstream" when the
// member ended the tail or failed the backfill read (expired, EOF, error,
// or no attached ticket to continue under — the viewer reconnects from At,
// exactly as against a member), "moved" when the member said the
// namespace is not there (Err is a *MovedError; the viewer re-resolves),
// "slow" when this viewer was dropped for not reading, "gap" when the rows
// before At could not be produced, "closed" when it closed itself. At is
// the viewer's cursor: the next position it needs, so a reconnect from At
// is exact.
type End struct {
	Reason string
	At     int64
	Err    error
}

// Viewer is one attached downstream. Read batches from C until it is
// closed, then Done for why. Close detaches.
type Viewer struct {
	C    <-chan Batch
	Done <-chan End

	ch   chan Batch
	done chan End
	up   *upstream
	cred Credential
	mu   sync.Mutex
	// quit is closed when the viewer ends, so a waiting send lets go; sendMu
	// is read-held across a waiting send and write-held to close ch.
	quit   chan struct{}
	sendMu sync.RWMutex
	// next is the cursor (see the package comment): every send goes through
	// it, so the channel only ever carries rows contiguous from the position
	// the viewer asked for.
	next int64
	// backfill: batches arriving live while the paged read runs are held
	// here (bounded) and released after it, through the cursor.
	backfilling bool
	pending     []Batch
	ended       bool
}

// Manager holds this replica's upstreams.
type Manager struct {
	cfg Config
	src Source

	mu  sync.Mutex
	ups map[key]*upstream
	// bySubject counts the upstreams open under each ticket subject right
	// now, so a rotation prefers the attached viewer whose subject fronts
	// the fewest (RFC-0027 §6.3.5 edge 1: a viewer's own member slot pays
	// for the upstream).
	bySubject map[string]int
	// reopened counts tails reopened under another ticket (proxy_upstream_reconnects_total).
	reopened atomic.Uint64
}

// Reopened answers how many times an upstream was reopened under another
// attached viewer's ticket.
func (m *Manager) Reopened() uint64 { return m.reopened.Load() }

type key struct{ member, namespace string }

// New builds a manager over src. It serves nothing until cfg.MaxUpstreams > 0.
func New(cfg Config, src Source) *Manager {
	if cfg.Window <= 0 {
		cfg.Window = 1024
	}
	if cfg.ViewerBuffer <= 0 {
		cfg.ViewerBuffer = 4
	}
	if cfg.Rotation <= 0 {
		cfg.Rotation = 30 * time.Second
	}
	return &Manager{cfg: cfg, src: src, ups: map[key]*upstream{}, bySubject: map[string]int{}}
}

// Enabled answers whether the manager serves at all (MaxUpstreams > 0).
// A nil manager is off.
func (m *Manager) Enabled() bool { return m != nil && m.cfg.MaxUpstreams > 0 }

// Open answers how many upstreams are live now.
func (m *Manager) Open() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.ups)
}

// Attach subscribes a viewer to namespace on member from position from,
// under the viewer's own verified credential: it opens the upstream if
// none is live, it signs the viewer's backfill, and it is one of the
// tickets the upstream may rotate onto while the viewer is attached. A
// late joiner is backfilled first (see the package comment). The viewer is
// dropped when its buffer is full at delivery time; the caller reads
// Viewer.C promptly or accepts that.
func (m *Manager) Attach(ctx context.Context, memberURL, namespace string, from int64, cred Credential) (*Viewer, error) {
	if m.cfg.MaxUpstreams <= 0 {
		return nil, ErrDisabled
	}

	for {
		m.mu.Lock()
		k := key{memberURL, namespace}
		up, ok := m.ups[k]
		if !ok {
			if len(m.ups) >= m.cfg.MaxUpstreams {
				m.mu.Unlock()
				return nil, ErrAtCapacity
			}
			up = m.newUpstream(k, from, cred)
			m.ups[k] = up
		}
		v := &Viewer{ch: make(chan Batch, m.cfg.ViewerBuffer), done: make(chan End, 1), quit: make(chan struct{}), up: up, cred: cred}
		v.C, v.Done = v.ch, v.done
		m.mu.Unlock()

		// The upstream found may be on its way out: its last viewer left
		// between the lookup and here. It refuses, and the next lookup
		// finds none and opens a fresh one.
		if up.attach(ctx, v, from, m.src) {
			return v, nil
		}
	}
}

// Subjects answers how many upstreams are open under each subject now.
func (m *Manager) Subjects() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]int, len(m.bySubject))
	for k, v := range m.bySubject {
		out[k] = v
	}
	return out
}

func (m *Manager) charge(subject string, delta int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bySubject[subject] += delta
	if m.bySubject[subject] <= 0 {
		delete(m.bySubject, subject)
	}
}

// Close detaches the viewer; the upstream ends when its last viewer leaves.
func (v *Viewer) Close() {
	v.up.detach(v, End{Reason: "closed"})
}

// WaitOpen waits until the member has accepted the upstream this viewer
// shares (nil), or ended it first (the member's own error, else
// ErrUpstreamClosed), or ctx is done. A viewer attached to an upstream that
// is already open returns at once. A listener calls this before it writes
// its own status line, so a member's refusal is relayed as a refusal.
func (v *Viewer) WaitOpen(ctx context.Context) error {
	select {
	case <-v.up.ready:
		return v.up.readyErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// upstream is one live tail and the viewers sharing it.
type upstream struct {
	m   *Manager
	key key

	cancel context.CancelFunc

	// ready closes once the member accepted the tail, or ended it first;
	// readyErr is set before the close and read only after it.
	ready    chan struct{}
	readyErr error

	mu      sync.Mutex
	viewers map[*Viewer]struct{}
	window  ring  // the rows last shipped, for a joiner within reach
	live    int64 // the position after the last row shipped (the fan-out's own position)
	ended   *End
	// cred is the ticket the current tail was opened with; rotate is the
	// channel run waits on to reopen under another (closed by whoever
	// decides: the expiry timer, or a detach of cred's viewer).
	gone     bool // forgotten: no viewer may attach any more
	cred     Credential
	rotate   chan struct{}
	stopTail context.CancelFunc // cancels the current tail (set by run for each open)
	// orphanedAt is when cred's viewer left, zero while it is attached; the
	// tail may go on under that ticket for at most Config.Rotation more.
	orphanedAt time.Time
}

func (m *Manager) newUpstream(k key, from int64, cred Credential) *upstream {
	ctx, cancel := context.WithCancel(context.Background())
	up := &upstream{m: m, key: k, cancel: cancel, ready: make(chan struct{}), viewers: map[*Viewer]struct{}{},
		window: newRing(m.cfg.Window), live: from, cred: cred, rotate: make(chan struct{})}
	m.bySubject[cred.Subject]++
	go up.run(ctx, m.src, from)
	return up
}

// run reads the tail and fans out, reopening the tail under another
// attached viewer's ticket before the current one expires (RFC-0027
// §6.3.1, Q3), from the fan-out's own position, so viewers see no gap and
// no reopen. It never blocks on a viewer: a viewer whose buffer is full at
// delivery time is dropped, and the rest go on. It ends when the member
// ends the tail with something other than expiry, when the member refuses
// a reopen under every candidate, or when no attached ticket is fresh
// enough to continue under.
func (u *upstream) run(ctx context.Context, src Source, from int64) {
	var openOnce sync.Once
	opened := func() { openOnce.Do(func() { close(u.ready) }) }
	deliver := func(offset int64, records []types.Record) error {
		opened() // a batch is proof enough for a Source that forgot to say so
		b := Batch{Offset: offset, Records: records}
		u.mu.Lock()
		u.window.push(b)
		u.live = offset + int64(len(records))
		vs := make([]*Viewer, 0, len(u.viewers))
		for v := range u.viewers {
			vs = append(vs, v)
		}
		u.mu.Unlock()
		for _, v := range vs {
			if err := v.deliver(b); err != nil {
				u.detach(v, v.end(err))
			}
		}
		return nil
	}

	at := from
	var err error
	// tried holds the tickets (by raw value) used since the last tail that
	// opened, and capped the subjects the member refused with events_cap
	// since then. A clean end rules out only the ticket it ran under, so a
	// fresher ticket of the SAME subject is still a candidate: when every
	// viewer is one user or one application, that is the only ticket to
	// rotate onto. An events_cap refusal is about the subject's slots at the
	// member, so it rules out every ticket of that subject (§6.3.5 edge 1).
	tried := map[string]bool{}
	capped := map[string]bool{}
	var backoff time.Duration // the pause before the next reopen; 0 after a tail that lived normally
	for {
		u.mu.Lock()
		cred := u.cred
		u.mu.Unlock()
		tried[cred.Raw] = true
		var openedThis atomic.Bool
		openedHere := func() { openedThis.Store(true); opened() }
		deliverHere := func(offset int64, records []types.Record) error {
			openedThis.Store(true)
			return deliver(offset, records)
		}
		tailCtx, stop := context.WithCancel(ctx)
		u.mu.Lock()
		u.stopTail = stop
		u.mu.Unlock()
		timer := u.armRotation(cred)
		started := time.Now()
		at, err = src.Tail(tailCtx, u.key.member, u.key.namespace, at, cred, openedHere, deliverHere)
		timer.Stop()
		rotated := tailCtx.Err() != nil // our own rotation (or forget) ended it, not the member
		stop()
		u.m.charge(cred.Subject, -1)
		if openedThis.Load() { // a tail that opened resets the candidates
			tried = map[string]bool{cred.Raw: true}
			capped = map[string]bool{}
			// A member that accepts a tail and ends it at once would
			// otherwise be reopened in a tight loop: the candidates reset on
			// every open, so two tickets alternate forever. A short-lived
			// tail makes the next reopen wait, longer each time up to a cap;
			// a tail that lived normally, or that our own rotation ended,
			// clears the wait.
			if !rotated && time.Since(started) < shortTail {
				backoff = nextBackoff(backoff)
			} else {
				backoff = 0
			}
		}

		// What next. A clean end (the member's expiry, its max life, or our
		// own rotation cancel) continues under a fresher attached ticket if
		// there is one, else ends cleanly and the viewers reconnect (Q3). A
		// member out of slots for this subject tries the next subject
		// (§6.3.5 edge 1). Anything else — moved, a fault, another refusal —
		// stands as the end.
		var refused *RefusedError
		switch {
		case ctx.Err() != nil:
			err = nil // forgotten: the last viewer left
		case err == nil:
		case errors.As(err, &refused) && eventsCapRefusal(refused.Code):
			capped[cred.Subject] = true
		default:
			goto ended
		}
		if ctx.Err() != nil {
			break
		}
		// No tail runs while it waits, so no ticket is used meanwhile; the
		// next ticket is chosen after the wait, against the clock then.
		if backoff > 0 && !pause(ctx, jitter(backoff)) {
			err = nil // forgotten while it waited: the last viewer left
			break
		}
		next, ok := u.freshest(tried, capped)
		if !ok {
			break // err is nil, or the member's refusal: the viewers reconnect under their own tickets
		}
		u.mu.Lock()
		u.cred, u.orphanedAt, u.rotate = next, time.Time{}, make(chan struct{})
		u.mu.Unlock()
		u.m.charge(next.Subject, 1)
		u.m.reopened.Add(1)
	}
ended:

	openOnce.Do(func() { // ended before it opened: WaitOpen answers with the reason
		u.readyErr = err
		if u.readyErr == nil {
			u.readyErr = ErrUpstreamClosed
		}
		close(u.ready)
	})
	reason := "upstream"
	var moved *MovedError
	if errors.As(err, &moved) {
		reason = "moved"
	}
	end := End{Reason: reason, At: at, Err: err}
	u.mu.Lock()
	u.ended = &end
	vs := make([]*Viewer, 0, len(u.viewers))
	for v := range u.viewers {
		vs = append(vs, v)
	}
	u.mu.Unlock()
	for _, v := range vs {
		u.detach(v, End{Reason: reason, At: v.cursor(), Err: err})
	}
	u.m.forget(u)
}

// The reopen backoff. A tail that ends within shortTail of its start is
// short; each short tail in a row doubles the pause before the next reopen,
// from minReopenBackoff up to maxReopenBackoff, so a member that ends
// every tail at once costs at most a few opens a second per upstream.
const (
	shortTail        = time.Second
	minReopenBackoff = 100 * time.Millisecond
	maxReopenBackoff = 5 * time.Second
)

// nextBackoff answers the pause after one more short tail.
func nextBackoff(d time.Duration) time.Duration {
	if d < minReopenBackoff {
		return minReopenBackoff
	}
	return min(2*d, maxReopenBackoff)
}

// jitter answers a pause in [d/2, d], so the upstreams of many namespaces
// that a member ended together do not reopen together.
func jitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	return d/2 + rand.N(d/2+1)
}

// pause waits d, or answers false when ctx ends first.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// fireRotation ends the current tail so run reopens or ends — once per
// rotate channel: the expiry timer and the orphan timer may both fire for
// the same tail, and a stale one (its channel already replaced by a
// reopen) must not cancel the tail that came after.
func (u *upstream) fireRotation(rotate chan struct{}) {
	u.mu.Lock()
	if u.rotate != rotate {
		u.mu.Unlock()
		return
	}
	close(rotate)
	u.rotate = nil
	stop := u.stopTail
	u.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// armRotation returns a timer that ends the current tail at cred's expiry
// minus the rotation window, so run reopens under the freshest attached
// ticket while this one is still good; or at the orphan deadline if cred's
// viewer has already left. A ticket already inside its last window is not
// rotated away from by the clock (there is no earlier moment to do it, and
// nothing fresher is guaranteed): the member ends it at exp, and run then
// continues under a fresher ticket if one is attached.
func (u *upstream) armRotation(cred Credential) *time.Timer {
	u.mu.Lock()
	rotate := u.rotate
	when := cred.Exp.Add(-u.m.cfg.Rotation)
	if when.Before(time.Now()) {
		when = time.Time{}
	}
	if !u.orphanedAt.IsZero() {
		if o := u.orphanedAt.Add(u.m.cfg.Rotation); when.IsZero() || o.Before(when) {
			when = o
		}
	}
	u.mu.Unlock()
	if when.IsZero() {
		t := time.NewTimer(time.Hour)
		t.Stop()
		return t
	}
	return time.AfterFunc(time.Until(when), func() { u.fireRotation(rotate) })
}

// freshest picks the attached viewer's credential to continue under: the
// subject fronting the fewest upstreams on this replica, then the latest
// expiry; never a ticket already tried in this rotation, never a subject
// the member refused with events_cap, never a ticket inside the rotation
// window of its own expiry (so no upstream runs under a ticket past it).
func (u *upstream) freshest(tried, capped map[string]bool) (Credential, bool) {
	counts := u.m.Subjects()
	cutoff := time.Now().Add(u.m.cfg.Rotation)
	u.mu.Lock()
	defer u.mu.Unlock()
	var best Credential
	found := false
	for v := range u.viewers {
		c := v.cred
		if tried[c.Raw] || capped[c.Subject] || !c.Exp.After(cutoff) {
			continue
		}
		if !found || counts[c.Subject] < counts[best.Subject] || (counts[c.Subject] == counts[best.Subject] && c.Exp.After(best.Exp)) {
			best, found = c, true
		}
	}
	return best, found
}

func (m *Manager) forget(u *upstream) {
	m.mu.Lock()
	if m.ups[u.key] == u {
		delete(m.ups, u.key)
	}
	m.mu.Unlock()
	u.mu.Lock()
	u.gone = true
	u.mu.Unlock()
	u.cancel()
}

// attach subscribes v at from, or answers false when the upstream is
// already forgotten. Three cases, decided under u.mu so no live batch can
// slip in between the decision and the subscription:
//   - from at or past live: live from here; the cursor trims the first batch
//     to from, so a viewer ahead of this replica is handed nothing before
//     its position;
//   - from inside the window: the window's rows [from, live) are pushed as
//     one batch while u.mu is still held (lock order u→v, as everywhere),
//     so the replay lands before any live batch;
//   - from behind the window (or the window is empty): a late joiner —
//     subscribed now, so its live batches collect in pending, and backfilled
//     by a paged read of [from, live) on its own goroutine.
func (u *upstream) attach(ctx context.Context, v *Viewer, from int64, src Source) bool {
	u.mu.Lock()
	if u.gone {
		u.mu.Unlock()
		return false
	}
	if u.ended != nil {
		end := *u.ended
		end.At = from
		u.mu.Unlock()
		v.finish(end)
		return true
	}
	live := u.live
	behind := from < live && !u.window.covers(from)
	v.mu.Lock()
	v.next = from
	v.backfilling = behind
	v.mu.Unlock()
	u.viewers[v] = struct{}{}
	if !behind && from < live {
		if err := v.push(u.window.since(from)); err != nil {
			u.mu.Unlock()
			u.detach(v, v.end(err))
			return true
		}
	}
	u.mu.Unlock()
	if !behind {
		return true
	}
	go u.backfill(ctx, v, from, live, src)
	return true
}

// backfill pages [from, live) into v, then releases what collected live
// meanwhile. Both wait for room in the viewer's buffer rather than dropping
// it: this is the viewer's own goroutine, so waiting here is backpressure on
// its own paged read, and the upstream's reader still never waits (I-7).
// backfilling stays set until pending is empty, and flips under v.mu with
// that check, so no live batch reaches the channel ahead of a held one.
// The cursor drops the rows the page already delivered and names a page
// that came up short as a gap.
func (u *upstream) backfill(ctx context.Context, v *Viewer, from, live int64, src Source) {
	err := src.Page(ctx, u.key.member, u.key.namespace, from, live, v.cred, func(offset int64, records []types.Record) error {
		return v.pushWait(ctx, Batch{Offset: offset, Records: records})
	})
	if err != nil {
		u.detach(v, v.end(err))
		return
	}
	for {
		v.mu.Lock()
		if len(v.pending) == 0 {
			v.backfilling = false
			v.mu.Unlock()
			return
		}
		b := v.pending[0]
		v.pending = v.pending[1:]
		v.mu.Unlock()
		if err := v.pushWait(ctx, b); err != nil {
			u.detach(v, v.end(err))
			return
		}
	}
}

// detach removes v and tells it why; the upstream ends with its last viewer.
func (u *upstream) detach(v *Viewer, end End) {
	u.mu.Lock()
	if _, ok := u.viewers[v]; !ok {
		u.mu.Unlock()
		return
	}
	delete(u.viewers, v)
	last := len(u.viewers) == 0 && u.ended == nil
	// The tail runs under this viewer's ticket and the viewer is gone: it
	// may go on for at most the rotation window (§6.3.1 condition 2), then
	// it rotates onto a viewer still attached, or ends. A ticket that
	// another attached viewer also presented still has a viewer behind it.
	if !last && u.ended == nil && v.cred.Raw == u.cred.Raw && u.orphanedAt.IsZero() && !u.heldLocked(v.cred.Raw) {
		u.orphanedAt = time.Now()
		rotate := u.rotate
		time.AfterFunc(u.m.cfg.Rotation, func() { u.fireRotation(rotate) })
	}
	u.mu.Unlock()
	v.finish(end)
	if last {
		u.m.forget(u)
	}
}

// heldLocked answers whether an attached viewer presented the ticket raw.
// The caller holds u.mu.
func (u *upstream) heldLocked(raw string) bool {
	for v := range u.viewers {
		if v.cred.Raw == raw {
			return true
		}
	}
	return false
}

// deliver hands a live batch to the viewer without ever blocking: while it
// is backfilling the batch waits in pending (bounded like the buffer);
// otherwise it goes through the cursor into the buffer.
func (v *Viewer) deliver(b Batch) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.ended {
		return nil
	}
	if v.backfilling {
		if len(v.pending) >= cap(v.ch) {
			return ErrSlowViewer
		}
		v.pending = append(v.pending, b)
		return nil
	}
	return v.pushLocked(b)
}

// push offers a batch to the viewer's buffer through the cursor, without
// blocking. It holds the viewer's mutex so a send never races the close in
// finish; a viewer that has already ended takes anything (nothing left to
// drop it for).
func (v *Viewer) push(b Batch) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.pushLocked(b)
}

// pushLocked is the one place a batch enters the channel. Rows before the
// cursor are trimmed away; a batch that starts past it is ErrGap; a full
// buffer is ErrSlowViewer; a send advances the cursor.
func (v *Viewer) pushLocked(b Batch) error {
	if v.ended {
		return nil
	}
	b = trim(b, v.next)
	if len(b.Records) == 0 {
		return nil
	}
	if b.Offset > v.next {
		return ErrGap
	}
	select {
	case v.ch <- b:
		v.next = b.Offset + int64(len(b.Records))
		return nil
	default:
		return ErrSlowViewer
	}
}

// pushWait is push for the viewer's own goroutine (the backfill): the same
// cursor, but a full buffer is waited on, until there is room, the viewer
// ends, or ctx is done. Nothing else sends while it waits: the viewer is
// backfilling, so live batches go to pending.
func (v *Viewer) pushWait(ctx context.Context, b Batch) error {
	v.mu.Lock()
	if v.ended {
		v.mu.Unlock()
		return nil
	}
	b = trim(b, v.next)
	if len(b.Records) == 0 {
		v.mu.Unlock()
		return nil
	}
	if b.Offset > v.next {
		v.mu.Unlock()
		return ErrGap
	}
	v.sendMu.RLock() // taken under v.mu: finish sets ended there before it ever waits for this lock
	v.mu.Unlock()
	defer v.sendMu.RUnlock()
	select {
	case v.ch <- b:
	case <-v.quit:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	v.mu.Lock()
	v.next = b.Offset + int64(len(b.Records))
	v.mu.Unlock()
	return nil
}

// cursor answers the next position the viewer needs.
func (v *Viewer) cursor() int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.next
}

// end builds the End for err at the viewer's cursor.
func (v *Viewer) end(err error) End {
	return End{Reason: reasonFor(err), At: v.cursor(), Err: err}
}

// reasonFor names an End: this viewer's fault (slow), the proxy's (gap), or
// the member's (upstream: the tail ended or the backfill read failed).
func reasonFor(err error) string {
	var moved *MovedError
	switch {
	case errors.As(err, &moved): // the backfill's member no longer has the namespace
		return "moved"
	case errors.Is(err, ErrSlowViewer):
		return "slow"
	case errors.Is(err, ErrGap):
		return "gap"
	default:
		return "upstream"
	}
}

// finish ends the viewer once. ended is set under v.mu, so a non-blocking
// send (which checks it under the same mutex) never meets a closed channel;
// quit wakes a waiting send, and the write lock waits for it to let go
// before the channel closes.
func (v *Viewer) finish(end End) {
	v.mu.Lock()
	if v.ended {
		v.mu.Unlock()
		return
	}
	v.ended = true
	close(v.quit)
	v.mu.Unlock()
	v.sendMu.Lock()
	close(v.ch)
	v.sendMu.Unlock()
	v.done <- end
	close(v.done)
}

// trim drops the rows of b before position at.
func trim(b Batch, at int64) Batch {
	if at <= b.Offset {
		return b
	}
	skip := at - b.Offset
	if skip >= int64(len(b.Records)) {
		return Batch{Offset: at}
	}
	return Batch{Offset: at, Records: b.Records[skip:]}
}

// ring is the fan-out window: the last N rows shipped, as batches.
type ring struct {
	cap     int
	batches []Batch
	rows    int
}

func newRing(n int) ring { return ring{cap: n} }

// push keeps the window at most cap ROWS: whole old batches go first, and
// the oldest remaining batch is trimmed from its front if it still overflows,
// so a single large batch never widens the window past its cap.
func (r *ring) push(b Batch) {
	r.batches = append(r.batches, b)
	r.rows += len(b.Records)
	for r.rows > r.cap && len(r.batches) > 0 {
		excess := r.rows - r.cap
		first := r.batches[0]
		if len(first.Records) <= excess {
			r.rows -= len(first.Records)
			r.batches = r.batches[1:]
			continue
		}
		r.batches[0] = trim(first, first.Offset+int64(excess))
		r.rows -= excess
	}
}

// covers answers whether the window reaches back to from. An empty window
// covers nothing: a joiner behind live is then backfilled, never handed
// live rows with a hole in front of them.
func (r *ring) covers(from int64) bool {
	return len(r.batches) > 0 && from >= r.batches[0].Offset
}

// since answers the window's rows from position from as one batch, so a
// replay takes one slot of the viewer's buffer however many batches the
// window holds.
func (r *ring) since(from int64) Batch {
	out := Batch{Offset: from}
	for _, b := range r.batches {
		b = trim(b, from)
		if len(b.Records) == 0 {
			continue
		}
		if len(out.Records) == 0 {
			out.Offset = b.Offset
		}
		out.Records = append(out.Records, b.Records...)
	}
	return out
}
