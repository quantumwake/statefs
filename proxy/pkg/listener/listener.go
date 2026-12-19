// Package listener is RFC-0027 stage 2: the stream proxy's downstream side.
//
// A viewer dials the proxy exactly as it would dial a member:
// GET /api/v1/state/{ns}/events with a grant ticket, and gets back the
// identical text/event-stream RFC-0025 §6.2 defines (rows, head, expired,
// error; id is a position; a refusal is a status and a code before the
// first byte). Nothing in the response tells a viewer, or client.Events,
// that a proxy answered.
//
// What the listener does, in order, for each viewer:
//   - verifies the ticket with pkg/ticket's Verifier, the same check a
//     member makes (namespace, verb, exp, MAC, replay) — there is no open
//     mode here: a listener without a verifier does not construct (§6.3.1
//     condition 3, I-1);
//   - refuses 403 a browser origin that is not allowed for the ticket's
//     own tenant, as a member does (cors.go, I-1);
//   - takes a downstream slot, or refuses 503 events_proxy_at_capacity
//     (§6.3.5, I-3);
//   - resolves the member for the namespace and attaches to the shared
//     upstream (pkg/upstream), waiting for the member to accept it, or
//     refuses 503 events_upstream_unavailable (§6.2);
//   - then ships the viewer's batches under a write deadline, a head
//     heartbeat when idle, and ends at the viewer's OWN ticket expiry
//     (I-2) with `expired`, whatever the upstream is doing.
//
// A viewer whose buffer fills, or that could not be given every row in
// order, is disconnected without a frame; its client resumes from the last
// id it holds, which the cursor in pkg/upstream guarantees is exact (I-4).
// No lock is held across a write. The proxy holds no credential of its
// own; the upstream's ticket is stage 3's subject.
package listener

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/proxy/pkg/upstream"
)

// Config is the listener's shape. Knobs mirror the member's own
// (MEMBER_EVENTS_*) under the PROXY_ prefix RFC-0027 §6.3.5 names.
type Config struct {
	MaxDownstream   int // PROXY_DOWNSTREAM_MAX: viewer connections this replica holds; 0 = the route is not served
	MaxPerNamespace int // PROXY_DOWNSTREAM_MAX_PER_NAMESPACE (default 32)
	// MaxPerIdentity bounds what one verified ticket subject may hold here,
	// for the reason the member has it: a stream is one request that
	// then lives for minutes, and one subject must not take every slot. An
	// addition to §6.3.5's table, in the member's own shape and with the
	// member's own zero: 0 = no per-identity bound. The binary's knob reader
	// applies DefaultMaxPerIdentity when the variable is unset; New does not.
	MaxPerIdentity int           // PROXY_DOWNSTREAM_MAX_PER_IDENTITY
	WriteTimeout   time.Duration // PROXY_EVENTS_WRITE_TIMEOUT: a reader slower than this is dropped (default 10s)
	Heartbeat      time.Duration // PROXY_EVENTS_HEARTBEAT: idle head cadence (default 15s)
	MaxLife        time.Duration // PROXY_EVENTS_MAX_LIFE: the longest a stream lives; the ticket is shorter and wins (default 5m)
	// SendBuffer is SO_SNDBUF for a viewer's connection, set when the stream
	// opens (PROXY_EVENTS_SNDBUF; 0 leaves the kernel's own). The write
	// deadline can only fire once the kernel's send buffer is full, and Linux
	// autotunes it to megabytes: this is the member's own lesson (RFC-0025 I-5) applied one tier out, so a dead viewer costs 64 KiB of
	// kernel memory, not 4 MiB. The server must install TailConnContext for
	// it to take effect.
	SendBuffer int
	// Origins narrows a browser origin to the ticket's own tenant once the
	// ticket has verified (I-1; see cors.go). The zero value refuses no
	// origin.
	Origins Origins
}

// DefaultMaxPerIdentity is the member's own default for the per-identity
// bound, for the binary to apply when PROXY_DOWNSTREAM_MAX_PER_IDENTITY is
// unset (a quarter of a 256-stream replica).
const DefaultMaxPerIdentity = 64

const (
	defaultMaxPerNamespace = 32
	defaultWriteTimeout    = 10 * time.Second
	defaultHeartbeat       = 15 * time.Second
	defaultMaxLife         = 5 * time.Minute
	defaultSendBuffer      = 64 << 10
	retryAfterSeconds      = "5"
)

// ErrNoVerifier: a listener is never built without a ticket verifier. The
// proxy fetches the verify key as a member does and refuses to start on a
// 404 (RFC-0027 §6.3.1 condition 3); this is that wall at the package.
var ErrNoVerifier = errors.New("listener: a ticket verifier is required; there is no open mode")

// Resolver answers which member serves a namespace, asked with the
// viewer's own verified credential (the directory's route accepts a grant
// ticket for that namespace; the proxy has no credential of its own). A
// Resolver that also implements Forgetter is told when a member answered
// `moved`, so its next answer is fresh (RFC-0027 S5).
type Resolver interface {
	Resolve(ctx context.Context, namespace string, cred upstream.Credential) (memberURL string, err error)
}

// Forgetter is the optional half of a caching Resolver.
type Forgetter interface {
	Forget(namespace string)
}

// ResolverFunc adapts a function to Resolver.
type ResolverFunc func(ctx context.Context, namespace string, cred upstream.Credential) (string, error)

// Resolve implements Resolver.
func (f ResolverFunc) Resolve(ctx context.Context, namespace string, cred upstream.Credential) (string, error) {
	return f(ctx, namespace, cred)
}

// Stats are the listener's counters (RFC-0027 §8's proxy_downstream_*).
// A refusal is counted once under its class and once in the total, so an
// operator can tell a ticket storm from a member outage.
type Stats struct {
	Open            int    // downstream streams open now
	RefusedTotal    uint64 // refused before the first byte, for any reason
	RefusedTicket   uint64 // the ticket did not verify (401)
	RefusedOrigin   uint64 // the browser origin is not allowed for the ticket's tenant (403)
	RefusedCap      uint64 // no downstream slot (503 events_proxy_at_capacity)
	RefusedPosition uint64 // a bad from / Last-Event-ID (400)
	RefusedUpstream uint64 // the upstream could not be opened (503 events_upstream_unavailable)
	SlowTotal       uint64 // dropped by the fan-out for not reading (its buffer was full)
	DeadlineTotal   uint64 // dropped at the write deadline (its socket would not take a frame in time)
	GapTotal        uint64 // disconnected because a row could not be produced in order
	ExpiredTotal    uint64 // ended at the viewer's own ticket expiry
	DrainedTotal    uint64 // ended with `expired` because this replica is shutting down
}

// Handler serves the events route in front of an upstream.Manager.
type Handler struct {
	cfg      Config
	verifier *ticket.Verifier
	mgr      *upstream.Manager
	resolve  Resolver
	slots    *slots

	refused, slow, deadline, gaps, expired                atomic.Uint64
	refusedTicket, refusedCap, refusedPosition, refusedUp atomic.Uint64
	refusedOrigin, drained                                atomic.Uint64

	// drain is cancelled once, by Drain, when the replica shuts down.
	drain     context.Context
	drainStop context.CancelFunc
}

// New builds the listener. verifier must be non-nil; mgr and resolve are
// the upstream side. Defaults fill any zero knob but MaxDownstream.
func New(cfg Config, verifier *ticket.Verifier, mgr *upstream.Manager, resolve Resolver) (*Handler, error) {
	if verifier == nil {
		return nil, ErrNoVerifier
	}
	if cfg.MaxPerNamespace <= 0 {
		cfg.MaxPerNamespace = defaultMaxPerNamespace
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = defaultWriteTimeout
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = defaultHeartbeat
	}
	if cfg.MaxLife <= 0 {
		cfg.MaxLife = defaultMaxLife
	}
	if cfg.SendBuffer == 0 {
		cfg.SendBuffer = defaultSendBuffer
	}
	drain, drainStop := context.WithCancel(context.Background())
	return &Handler{cfg: cfg, verifier: verifier, mgr: mgr, resolve: resolve, slots: newSlots(cfg), drain: drain, drainStop: drainStop}, nil
}

// Drain ends every open stream with `expired`, the clean end RFC-0025
// defines: the client reconnects from its last id, to another replica or
// to a member, and misses nothing. A viewer that arrives after Drain is
// refused 503 events_proxy_at_capacity with Retry-After. Install it with
// http.Server.RegisterOnShutdown: http.Server.Shutdown does not cancel a
// request's context, so without Drain a stream holds Shutdown until its
// deadline. Drain is safe to call more than once.
func (h *Handler) Drain() { h.drainStop() }

// Register serves the route on mux when both sides are on: MaxDownstream
// is set and the upstream manager is enabled (PROXY_UPSTREAM_MAX > 0, the
// off switch of RFC-0027 §10 step 1). With either at 0 the route is not
// served at all, and a client's 404 means "go to a member"
// (client.ErrEventsUnsupported), the same fallback the member's own off
// switch gives. A served route with the upstream side off would answer
// every viewer 503, which a client retries here instead of going direct.
func (h *Handler) Register(mux *http.ServeMux) bool {
	if h.cfg.MaxDownstream <= 0 || !h.mgr.Enabled() {
		return false
	}
	mux.Handle("GET /api/v1/state/{ns}/events", h)
	return true
}

// Stats answers the counters.
func (h *Handler) Stats() Stats {
	return Stats{
		Open:            h.slots.open(),
		RefusedTotal:    h.refused.Load(),
		RefusedTicket:   h.refusedTicket.Load(),
		RefusedOrigin:   h.refusedOrigin.Load(),
		RefusedCap:      h.refusedCap.Load(),
		RefusedPosition: h.refusedPosition.Load(),
		RefusedUpstream: h.refusedUp.Load(),
		SlowTotal:       h.slow.Load(),
		DeadlineTotal:   h.deadline.Load(),
		GapTotal:        h.gaps.Load(),
		ExpiredTotal:    h.expired.Load(),
		DrainedTotal:    h.drained.Load(),
	}
}

// ServeHTTP answers one viewer. Everything that can refuse does so before
// the first byte, in the member's own words; after it, a fault is a frame
// or the end of the body.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.drain.Err() != nil {
		h.refused.Add(1)
		h.refusedCap.Add(1)
		w.Header().Set("Retry-After", retryAfterSeconds)
		writeCapError(w, http.StatusServiceUnavailable,
			"this proxy is shutting down; retry shortly, dial another replica, or a member", "events_proxy_at_capacity")
		return
	}

	// ctx ends with the request or when the replica drains, so a viewer
	// still waiting for its upstream to open is let go at shutdown too.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stopDrain := context.AfterFunc(h.drain, cancel)
	defer stopDrain()

	namespace := r.PathValue("ns")
	tk, err := h.verifier.VerifyRequest(r, namespace, ticket.VerbRead, nil, time.Now())
	if err != nil {
		h.refused.Add(1)
		h.refusedTicket.Add(1)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "valid grant ticket required"})
		return
	}

	// The member's second question (ticketgate.go): the tenant claim is
	// trustworthy only now, after the signature check, so the origin is
	// narrowed to that tenant here and not in the CORS middleware.
	if !h.cfg.Origins.AllowedForTenant(tk.Tenant, r.Header.Get("Origin")) {
		h.refused.Add(1)
		h.refusedOrigin.Add(1)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "origin not permitted for this tenant"})
		return
	}

	release, ok := h.slots.acquire(namespace, tk.User)
	if !ok {
		h.refused.Add(1)
		h.refusedCap.Add(1)
		w.Header().Set("Retry-After", retryAfterSeconds)
		writeCapError(w, http.StatusServiceUnavailable,
			"this proxy has no free stream slot; retry shortly, dial another replica, or a member", "events_proxy_at_capacity")
		return
	}
	defer release()

	from, ok := position(w, r)
	if !ok {
		h.refused.Add(1)
		h.refusedPosition.Add(1)
		return
	}

	cred := upstream.Credential{Raw: r.Header.Get(ticket.HeaderTicket), Exp: time.Unix(tk.Exp, 0), Subject: tk.User}
	v, step, err := h.open(ctx, namespace, from, cred)
	var moved *upstream.MovedError
	if errors.As(err, &moved) {
		// The remembered member no longer has the namespace (RFC-0036):
		// forget it, ask the directory, and try one more time.
		h.forget(namespace)
		v, step, err = h.open(ctx, namespace, from, cred)
	}
	if errors.As(err, &moved) {
		// The directory's member refuses too: this viewer's ticket names the
		// group that the namespace left. The member's own answer tells the
		// client to take a new ticket; a 503 would make it send this one again.
		h.refused.Add(1)
		h.refusedUp.Add(1)
		writeCapError(w, http.StatusMisdirectedRequest,
			"this namespace belongs to another node group; take a new ticket and connect again", ticket.CodeWrongGroup)
		return
	}
	if err != nil {
		h.refuseUpstream(w, namespace, step, err)
		return
	}
	defer v.Close()

	// The viewer's own ticket ends the stream (I-2); MaxLife is the wall
	// behind it.
	exp := time.Now().Add(h.cfg.MaxLife)
	if tk.Exp > 0 {
		if e := time.Unix(tk.Exp, 0); e.Before(exp) {
			exp = e
		}
	}

	boundSendBuffer(r.Context(), h.cfg.SendBuffer)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "close") // a stream is terminal, as at the member
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	s := &stream{w: w, rc: rc, h: h, v: v, at: from, exp: exp, namespace: namespace}
	s.run(ctx)
}

// open attaches a viewer to the namespace's upstream and waits until the
// member accepted it. step names what failed: resolve, attach or open.
func (h *Handler) open(ctx context.Context, namespace string, from int64, cred upstream.Credential) (v *upstream.Viewer, step string, err error) {
	member, err := h.resolve.Resolve(ctx, namespace, cred)
	if err != nil {
		return nil, "resolve", err
	}
	v, err = h.mgr.Attach(ctx, member, namespace, from, cred)
	if err != nil {
		return nil, "attach", err
	}
	if err := v.WaitOpen(ctx); err != nil {
		v.Close()
		return nil, "open", err
	}
	return v, "", nil
}

// forget tells a caching resolver that its member no longer has a namespace.
func (h *Handler) forget(namespace string) {
	if f, ok := h.resolve.(Forgetter); ok {
		f.Forget(namespace)
	}
}

// refuseUpstream answers a member or manager the proxy could not open a
// stream through: 503 events_upstream_unavailable with Retry-After, never a
// bare 500 (§6.2). The viewer gets the class; the operator gets the reason
// in the log, with the namespace and which step refused (resolve, attach,
// open).
func (h *Handler) refuseUpstream(w http.ResponseWriter, namespace, step string, err error) {
	h.refused.Add(1)
	h.refusedUp.Add(1)
	slog.Warn("stream proxy: upstream unavailable", "namespace", namespace, "step", step, "err", err)
	w.Header().Set("Retry-After", retryAfterSeconds)
	writeCapError(w, http.StatusServiceUnavailable,
		"this proxy could not open the upstream for the namespace; retry shortly or dial a member", "events_upstream_unavailable")
}

// position reads from / Last-Event-ID exactly as the member does.
func position(w http.ResponseWriter, r *http.Request) (int64, bool) {
	from := int64(0)
	if s := r.URL.Query().Get("from"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			writeCapError(w, http.StatusBadRequest, "from must be a position", "bad_from")
			return 0, false
		}
		from = n
	}
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n < 0 {
			writeCapError(w, http.StatusBadRequest, "Last-Event-ID must be a position", "bad_last_event_id")
			return 0, false
		}
		from = n
	}
	if from < 0 {
		writeCapError(w, http.StatusBadRequest, "from must be a position", "bad_from")
		return 0, false
	}
	return from, true
}

// stream is one open downstream: one goroutine, one frame at a time, no
// lock held across a write.
type stream struct {
	w         http.ResponseWriter
	rc        *http.ResponseController
	h         *Handler
	v         *upstream.Viewer
	at        int64 // the position after the last row shipped
	exp       time.Time
	namespace string
}

// run ships until the viewer goes, its ticket expires, the upstream ends,
// the viewer was dropped, or the replica drains. A drain wins over any
// other end: the viewer gets `expired` and reconnects from its last id.
func (s *stream) run(ctx context.Context) {
	expiry := time.NewTimer(time.Until(s.exp))
	defer expiry.Stop()
	beat := time.NewTicker(s.h.cfg.Heartbeat)
	defer beat.Stop()
	for {
		select {
		case <-ctx.Done():
			s.drained()
			return
		case <-expiry.C:
			s.h.expired.Add(1)
			_ = s.emit("expired", "", map[string]any{"exp": s.exp.Unix()})
			return
		case <-beat.C:
			if err := s.emit("head", "", map[string]any{"head": s.at}); err != nil {
				s.dropped(err)
				return
			}
		case b, ok := <-s.v.C:
			if !ok {
				end := <-s.v.Done
				if s.drained() {
					return
				}
				s.end(end)
				return
			}
			if err := s.rows(b); err != nil {
				s.dropped(err) // a slow or gone reader is dropped, never buffered for
				return
			}
			beat.Reset(s.h.cfg.Heartbeat)
		}
	}
}

// drained sends `expired` when the replica is draining, and answers
// whether it did. A viewer that went away itself gets nothing (its
// connection is gone).
func (s *stream) drained() bool {
	if s.h.drain.Err() == nil {
		return false
	}
	s.h.drained.Add(1)
	_ = s.emit("expired", "", map[string]any{"exp": time.Now().Unix()})
	return true
}

// dropped counts a frame the viewer's socket would not take in time: the
// write deadline fired because the viewer stopped reading. Any other write
// error is the viewer going away (reset, closed), which is nobody's fault
// and not counted. The request context cannot tell the two apart: net/http
// cancels it once the connection is in error, deadline or not.
func (s *stream) dropped(err error) {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		s.h.deadline.Add(1)
	}
}

// end acts on why the upstream side ended this viewer. A clean upstream
// end is the viewer's clean end too (`expired`: its client resumes from the
// last id); `moved` is relayed as the member sent it and the resolver
// forgets the member (S5); a member fault is an `error` in the proxy's own
// class; slow and gap are a bare close, and the client resumes from its
// last id.
func (s *stream) end(e upstream.End) {
	switch e.Reason {
	case "slow":
		s.h.slow.Add(1)
	case "gap":
		s.h.gaps.Add(1)
	case "moved":
		s.h.forget(s.namespace)
		data := map[string]any{"reason": "not_here"}
		var moved *upstream.MovedError
		if errors.As(e.Err, &moved) {
			if moved.Head != nil {
				data["head"] = *moved.Head
			}
			// The viewer's own ticket names the old group. Its client must
			// ask for a new one, or each reconnect ends here again.
			if moved.WrongGroup {
				data["reason"] = ticket.CodeWrongGroup
			}
		}
		_ = s.emit("moved", "", data)
	case "upstream":
		if e.Err == nil {
			_ = s.emit("expired", "", map[string]any{"exp": time.Now().Unix()})
			return
		}
		_ = s.emit("error", "", map[string]any{"code": "events_upstream_unavailable",
			"message": "the upstream for this namespace ended; reconnect from your last id"})
	}
}

func (s *stream) rows(b upstream.Batch) error {
	body, err := json.Marshal(map[string]any{"offset": b.Offset, "records": b.Records})
	if err != nil {
		return err
	}
	next := b.Offset + int64(len(b.Records))
	if err := s.writeFrame("rows", strconv.FormatInt(next, 10), body); err != nil {
		return err
	}
	s.at = next
	return nil
}

func (s *stream) emit(event, id string, data any) error {
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return s.writeFrame(event, id, body)
}

// writeFrame writes one SSE frame under the write deadline and flushes it —
// the member's own discipline (events.go writeFrame).
func (s *stream) writeFrame(event, id string, body []byte) error {
	_ = s.rc.SetWriteDeadline(time.Now().Add(s.h.cfg.WriteTimeout))
	if id != "" {
		if _, err := fmt.Fprintf(s.w, "event: %s\nid: %s\ndata: %s\n\n", event, id, body); err != nil {
			return err
		}
	} else if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, body); err != nil {
		return err
	}
	return s.rc.Flush()
}

type tailConnKey struct{}

// TailConnContext is the http.Server ConnContext that makes the connection
// reachable from the handler, so the send buffer can be bounded. Install
// it on the server that serves the route: srv.ConnContext = listener.TailConnContext.
func TailConnContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, tailConnKey{}, c)
}

// boundSendBuffer sets SO_SNDBUF on the viewer's connection to size. A TLS
// connection is unwrapped; anything else is left alone (a failure is not a
// refusal: the stream still runs, bounded by the ticket and the caps).
func boundSendBuffer(ctx context.Context, size int) {
	if size <= 0 {
		return
	}
	c, _ := ctx.Value(tailConnKey{}).(net.Conn)
	if u, ok := c.(interface{ NetConn() net.Conn }); ok {
		c = u.NetConn()
	}
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetWriteBuffer(size)
	}
}

// slots are the downstream admission: member-wide, per namespace, and per
// verified subject, refused at the cap and never queued.
type slots struct {
	cfg   Config
	mu    sync.Mutex
	total int
	byNS  map[string]int
	byWho map[string]int
}

func newSlots(cfg Config) *slots {
	return &slots{cfg: cfg, byNS: map[string]int{}, byWho: map[string]int{}}
}

func (s *slots) acquire(namespace, who string) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total >= s.cfg.MaxDownstream || s.byNS[namespace] >= s.cfg.MaxPerNamespace {
		return nil, false
	}
	if s.cfg.MaxPerIdentity > 0 && s.byWho[who] >= s.cfg.MaxPerIdentity {
		return nil, false
	}
	s.total++
	s.byNS[namespace]++
	s.byWho[who]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.total--
			s.byNS[namespace]--
			if s.byNS[namespace] == 0 {
				delete(s.byNS, namespace)
			}
			s.byWho[who]--
			if s.byWho[who] == 0 {
				delete(s.byWho, who)
			}
		})
	}, true
}

func (s *slots) open() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// writeCapError is the member's refusal shape: {"error": ..., "code": ...}.
func writeCapError(w http.ResponseWriter, status int, message, code string) {
	writeJSON(w, status, map[string]string{"error": message, "code": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
