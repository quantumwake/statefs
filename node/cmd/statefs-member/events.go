// events.go is RFC-0025's live tail: GET /api/v1/state/{ns}/events answers
// a text/event-stream that ships new rows as they land, so a reader that
// wants to know "is there anything new" stops asking every two seconds
// with a full authenticated read (the shape of an earlier failure) and holds one
// stream instead. The route is registered beside the paged read through
// the same ticket gate, so the ticket, the per-tenant origin narrowing and
// the read ceiling are inherited. Nothing changes in the engine: the
// stream is a goroutine polling the read path it already had, whose idle
// cost is one in-memory counter read (logicalRowCount, PERF-3).
//
// The rules the loop keeps (RFC-0025 §6.2, §7):
//   - a rows event is a contiguous run from `from`, and its id is the
//     position a reconnect resumes from (Last-Event-ID needs no arithmetic);
//   - no byte is written after the opening ticket's Exp;
//   - one batch is held at a time, charged to the engine's read budget for
//     as long as it is held;
//   - a slow reader is dropped at the write deadline, never buffered for;
//   - at the stream cap a new stream is refused, never queued;
//   - every refusal before the first byte is the paged read's own answer.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// eventsCaps are the stream knobs (main.go header). MaxStreams 0 means the
// route is not registered at all: a client gets 404 and falls back to
// polling (RFC-0025 I-6).
type eventsCaps struct {
	MaxStreams      int // MEMBER_EVENTS_MAX_STREAMS, member-wide; 0 disables the route
	MaxPerNamespace int // MEMBER_EVENTS_MAX_PER_NAMESPACE
	// MaxPerIdentity bounds what ONE verified ticket subject may hold at
	// once. Without it a single identity with one valid grant can take
	// every slot on the member and starve readers of OTHER tenants'
	// namespaces: the per-identity ceiling in the gate limits the RATE of
	// requests, and a stream is one request that then lives for minutes.
	// 0 = no per-identity bound (an open data plane has no subject).
	MaxPerIdentity int // MEMBER_EVENTS_MAX_PER_IDENTITY
	// MaxPerTenant bounds the open tails of one tenant. 0 means no tenant
	// cap. An empty tenant (an open data plane) is not counted.
	MaxPerTenant int           // MEMBER_EVENTS_MAX_PER_TENANT
	WriteTimeout time.Duration // MEMBER_EVENTS_WRITE_TIMEOUT: a reader slower than this is dropped
	Heartbeat    time.Duration // MEMBER_EVENTS_HEARTBEAT: idle `head` cadence, the proxy defence
	Batch        int64         // rows per event at most (clamped to READ_MAX_ROWS)
	// BatchBytes is the most bytes one tail batch may gather, apart from
	// READ_MAX_BYTES. The page still returns at least one row. 0 in a
	// test means no extra cap. The member process does not leave it at 0.
	BatchBytes int64
	// MaxLife is the longest a stream may live where there is no ticket
	// expiry to honour — an OPEN data plane, i.e. a member with no
	// directory and so no verifier. With a ticket, the ticket is shorter
	// and wins. A stream with no end at all is the one thing this must not
	// have: it is a held connection, a goroutine and a slot, kept on
	// authority that was never checked.
	MaxLife time.Duration // MEMBER_EVENTS_MAX_LIFE
	// SendBuffer is SO_SNDBUF for a tail's connection, set member-side when
	// the stream opens (MEMBER_EVENTS_SNDBUF; 0 leaves the kernel's own). The
	// write deadline (I-5) can only fire once the kernel's send buffer is
	// full, and Linux autotunes that buffer to megabytes: MAX_STREAMS dead
	// readers × 4 MiB is the member's whole cgroup, carried by the kernel.
	// 64 KiB bounds it at ~16 MiB for 256 streams.
	SendBuffer   int           // MEMBER_EVENTS_SNDBUF
	PollInterval time.Duration // first idle wait; doubles to IdleMax
	IdleMax      time.Duration // longest idle wait
}

// viaHeader is what a stream proxy sends on every upstream request
// (RFC-0027 §6.3.1): audit only, never authority.
const viaHeader = "X-Statefs-Via"

const (
	defaultEventsMaxStreams      = 256
	defaultEventsMaxPerNamespace = 32
	// A quarter of the member-wide cap: enough for a busy seat's own
	// conversations, far short of the whole member.
	defaultEventsMaxPerIdentity = 64
	// Three quarters of the standard member cap. eventsTailCaps replaces
	// this from the configured member cap when the tenant env is unset.
	defaultEventsMaxPerTenant = defaultEventsMaxStreams - defaultEventsMaxStreams/4
	defaultEventsWriteTimeout = 10 * time.Second
	defaultEventsHeartbeat    = 15 * time.Second
	defaultEventsBatch        = 256
	defaultEventsBatchBytes   = 1 << 20
	defaultEventsPollInterval = 25 * time.Millisecond
	defaultEventsIdleMax      = time.Second
	defaultEventsMaxLife      = 5 * time.Minute // the grant ticket's own TTL
	defaultEventsSendBuffer   = 64 << 10
	eventsRetryAfterSeconds   = "5"
	// An open tail that cannot take its charge waits this long and tries
	// again. One second is the Retry-After a new tail is given for the
	// same refusal. The idle poll is shorter, and using it here would
	// send a head many times a second for as long as the budget is busy.
	eventsBudgetRetry = time.Second
)

// eventsCapError is the 503 a new tail gets when a count cap is hit.
// The proxy retries events_cap and the two names below.
func eventsCapError(refusal string) (message, code string) {
	switch refusal {
	case "identity":
		return "this identity holds its live-read cap; retry shortly or poll", "events_cap_identity"
	case "tenant":
		return "this tenant holds its live-read cap; retry shortly or poll", "events_cap_tenant"
	default:
		return "this member has no free stream slot; retry shortly or poll", "events_cap"
	}
}

// maxLife is MaxLife with its default, so a zero value is a bound and not
// an unbounded stream.
func (e eventsCaps) maxLife() time.Duration {
	if e.MaxLife > 0 {
		return e.MaxLife
	}

	return defaultEventsMaxLife
}

func defaultEventsCaps() eventsCaps {
	return eventsCaps{
		MaxLife:    defaultEventsMaxLife,
		SendBuffer: defaultEventsSendBuffer,
		MaxStreams: defaultEventsMaxStreams, MaxPerNamespace: defaultEventsMaxPerNamespace,
		MaxPerIdentity: defaultEventsMaxPerIdentity, MaxPerTenant: defaultEventsMaxPerTenant,
		WriteTimeout: defaultEventsWriteTimeout, Heartbeat: defaultEventsHeartbeat,
		Batch: defaultEventsBatch, BatchBytes: defaultEventsBatchBytes,
		PollInterval: defaultEventsPollInterval, IdleMax: defaultEventsIdleMax,
	}
}

// streamSlots counts open streams, member-wide and per namespace. A refused
// stream never counts; a finished one always releases (deferred).
type streamSlots struct {
	mu       sync.Mutex
	total    int
	byNS     map[string]int
	byWho    map[string]int
	byTenant map[string]int
	refused  map[string]int64
	caps     eventsCaps
}

func newStreamSlots(caps eventsCaps) *streamSlots {
	return &streamSlots{
		byNS: map[string]int{}, byWho: map[string]int{}, byTenant: map[string]int{},
		refused: map[string]int64{}, caps: caps,
	}
}

// acquire takes a slot for namespace on behalf of who (the VERIFIED ticket
// subject; empty on an open data plane, which has no subject to bound).
// tenant is the ticket's tenant; empty is not counted. A refusal names the
// cap: member, namespace, identity, or tenant.
func (s *streamSlots) acquire(namespace, who, tenant string) (release func(), refusal string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total >= s.caps.MaxStreams {
		s.refused["member"]++
		return nil, "member"
	}

	if s.caps.MaxPerNamespace > 0 && s.byNS[namespace] >= s.caps.MaxPerNamespace {
		s.refused["namespace"]++
		return nil, "namespace"
	}

	// One identity may not take the member. The gate's fair-share ceiling
	// bounds the RATE of a caller's requests, which a minutes-long stream
	// barely registers on, so the bound that matters here is how many it
	// HOLDS — and without it a caller with one legitimate grant can starve
	// readers of every other tenant on this member.
	if who != "" && s.caps.MaxPerIdentity > 0 && s.byWho[who] >= s.caps.MaxPerIdentity {
		s.refused["identity"]++
		return nil, "identity"
	}

	if tenant != "" && s.caps.MaxPerTenant > 0 && s.byTenant[tenant] >= s.caps.MaxPerTenant {
		s.refused["tenant"]++
		return nil, "tenant"
	}

	s.total++
	s.byNS[namespace]++
	if who != "" {
		s.byWho[who]++
	}

	if tenant != "" {
		s.byTenant[tenant]++
	}

	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.total--
		s.byNS[namespace]--
		if s.byNS[namespace] == 0 {
			delete(s.byNS, namespace)
		}

		if who != "" {
			s.byWho[who]--
			if s.byWho[who] == 0 {
				delete(s.byWho, who)
			}
		}

		if tenant == "" {
			return
		}

		s.byTenant[tenant]--
		if s.byTenant[tenant] == 0 {
			delete(s.byTenant, tenant)
		}
	}, ""
}

// refusals counts each live-read cap that refused a new tail.
func (s *streamSlots) refusals() map[string]int64 {
	out := map[string]int64{"member": 0, "namespace": 0, "identity": 0, "tenant": 0}
	if s == nil {
		return out
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for key, n := range s.refused {
		out[key] = n
	}

	return out
}

// open answers how many streams are open (telemetry and tests).
func (s *streamSlots) open() int {
	if s == nil {
		return 0
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// registerEventsRoute adds the live tail beside the paged read. It is a
// separate registration so registerStateRoutes keeps its shape; with
// MaxStreams 0 nothing is registered and the path answers Go's 404.
// primary says whether this member currently leads its group: only a
// primary's head is authoritative, so only a primary may tell a client
// `moved`; a follower whose head is below the client's position is merely
// behind the feed and waits for it (RFC-0025 S3).
func registerEventsRoute(mux *http.ServeMux, eng *engine.Engine, gate ticketGate, caps memberCaps, ev eventsCaps, reads *node.ReadMeter, primary func() bool) *streamSlots {
	if ev.MaxStreams <= 0 {
		return nil
	}

	slots := newStreamSlots(ev)
	mux.HandleFunc("GET /api/v1/state/{ns}/events", eventsHandler(eng, gate, caps, ev, slots, reads, primary))
	return slots
}

// eventsHandler answers GET /api/v1/state/{ns}/events. Everything that can
// refuse does so before the first byte, in the paged read's own words.
// After the first byte a fault is an `error` event and the end of the body,
// except a block-load budget refusal: an open tail sends `head` and tries
// again. A block that can never fit still ends the stream.
func eventsHandler(eng *engine.Engine, gate ticketGate, caps memberCaps, ev eventsCaps, slots *streamSlots, reads *node.ReadMeter, primary func() bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		namespace := r.PathValue("ns")
		tk, ok := gate.allowWithTicket(w, r, namespace, ticket.VerbRead, nil)
		if !ok {
			return
		}

		release, refusal := slots.acquire(namespace, tk.User, tk.Tenant)
		if refusal != "" {
			w.Header().Set("Retry-After", eventsRetryAfterSeconds)
			message, code := eventsCapError(refusal)
			writeCapError(w, http.StatusServiceUnavailable, message, code)
			return
		}
		defer release()

		// A stream proxy opens its upstream with a viewer's own ticket and
		// says so (RFC-0027 §6.3.1 condition 1): the header grants nothing,
		// and is logged beside the subject so the audit trail shows the hop.
		if via := r.Header.Get(viaHeader); via != "" {
			slog.Info("live tail opened through a proxy", "namespace", namespace, "subject", tk.Sub, "via", via)
		}

		from := queryInt(r, "from", 0)
		if last := r.Header.Get("Last-Event-ID"); last != "" {
			n, err := strconv.ParseInt(last, 10, 64)
			if err != nil || n < 0 {
				writeCapError(w, http.StatusBadRequest, "Last-Event-ID must be a position", "bad_last_event_id")
				return
			}
			from = n
		}
		if from < 0 {
			writeCapError(w, http.StatusBadRequest, "from must be a position", "bad_from")
			return
		}

		batch := queryInt(r, "batch", ev.Batch)
		if batch <= 0 || batch > ev.Batch {
			batch = ev.Batch
		}
		if caps.ReadMaxRows > 0 && batch > caps.ReadMaxRows {
			batch = caps.ReadMaxRows
		}

		// The ticket ends the stream; where there is none to end it (an
		// open data plane), MaxLife does.
		exp := time.Now().Add(ev.maxLife())
		if tk.Exp > 0 {
			if e := time.Unix(tk.Exp, 0); e.Before(exp) {
				exp = e
			}
		}

		// The first batch is read BEFORE the headers go out, so a refusal
		// (a bad name, an unavailable range, an exhausted budget) is the
		// paged read's own status and body, not an event. An open tail
		// waits. This first read does not.
		readMax := tailReadMax(caps.ReadMaxBytes, ev.BatchBytes)
		identity, tenant := budgetIdentity(tk)
		first, firstBody, releaseFirst, err := readBatch(r.Context(), eng, namespace, from, batch, readMax, identity, tenant)
		if err != nil {
			writeEngineError(w, err)
			return
		}

		boundSendBuffer(r.Context(), ev.SendBuffer)

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		// A stream is terminal: when it ends the connection closes rather than
		// going back to the keep-alive pool, so the socket whose send buffer
		// was bounded for this tail never carries anyone else's request
		// (nginx pools upstream connections across clients).
		w.Header().Set("Connection", "close")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		_ = rc.Flush()

		st := &stream{w: w, rc: rc, eng: eng, ns: namespace, from: from, batch: batch, exp: exp, caps: caps, ev: ev, reads: reads, primary: primary, readMax: readMax, identity: identity, tenant: tenant}
		st.run(r.Context(), first, firstBody, releaseFirst)
	}
}

// readBatch reads one batch and charges the marshalled body to the
// block-load budget, and to the identity and tenant shares, until the
// caller releases it after the flush. readMax is the page cap (the tail
// batch cap and READ_MAX_BYTES, whichever is smaller) and it counts the
// marshalled body. A page still returns at least one row. An empty batch
// is not charged.
//
// When the namespace is already caught up, this does not touch the share.
// When rows are waiting and the share would refuse even one byte, this
// returns ErrOverMemoryBudget without reading or marshalling them.
func readBatch(ctx context.Context, eng *engine.Engine, namespace string, from, batch, readMax int64, identity, tenant string) (*types.ReadResult, []byte, func(), error) {
	head, err := eng.Head(ctx, namespace)
	if err != nil {
		return nil, nil, nil, err
	}

	if head <= from {
		return &types.ReadResult{TotalRows: head, HasMore: false, NextOffset: head}, nil, func() {}, nil
	}

	if !eng.TailShareAllows(1, identity, tenant) {
		return nil, nil, nil, engine.ErrOverMemoryBudget
	}

	res, err := eng.ReadWithOptions(ctx, namespace, from, batch, engine.ReadOptions{MaxBytes: readMax})
	if err != nil {
		return nil, nil, nil, err
	}

	if len(res.Records) == 0 {
		return res, nil, func() {}, nil
	}

	kept, body, err := fitTailBatch(from, res.Records, readMax)
	if err != nil {
		return nil, nil, nil, err
	}

	res.Records = kept
	release, err := eng.AcquireTailBytes(int64(len(body)), identity, tenant)
	if err != nil {
		return nil, nil, nil, err
	}

	return res, body, release, nil
}

// fitTailBatch marshals records as one tail page. max is the cap on the
// marshalled body. 0 means no cap. The page keeps at least one row, even
// when that row alone is over the cap. HTML is not escaped, so a row of
// "<" is not stored as six bytes per character.
func fitTailBatch(from int64, records []types.Record, max int64) ([]types.Record, []byte, error) {
	if len(records) == 0 {
		return records, nil, nil
	}

	body, err := marshalTailBatch(from, records)
	if err != nil {
		return nil, nil, err
	}

	if max <= 0 || int64(len(body)) <= max || len(records) == 1 {
		return records, body, nil
	}

	best, err := marshalTailBatch(from, records[:1])
	if err != nil {
		return nil, nil, err
	}

	bestN := 1
	lo, hi := 1, len(records)-1
	for lo <= hi {
		mid := (lo + hi) / 2
		page, err := marshalTailBatch(from, records[:mid])
		if err != nil {
			return nil, nil, err
		}

		if int64(len(page)) <= max {
			bestN = mid
			best = page
			lo = mid + 1
			continue
		}

		hi = mid - 1
	}

	return records[:bestN], best, nil
}

// marshalTailBatch encodes one tail page. json.Marshal escapes '<', '>'
// and '&'. This encoder does not, so the charge stays near the stored size.
func marshalTailBatch(from int64, records []types.Record) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{"offset": from, "records": records}); err != nil {
		return nil, err
	}

	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// tailReadMax is the page cap for one tail batch. batchBytes 0 means no
// extra cap. Otherwise the smaller of the two caps wins.
func tailReadMax(readMax, batchBytes int64) int64 {
	if batchBytes <= 0 {
		return readMax
	}

	if readMax <= 0 || batchBytes < readMax {
		return batchBytes
	}

	return readMax
}

// budgetIdentity is the share key for a verified ticket. The user id is
// the same key the stream cap and the rate limit use. A ticket with no
// user id uses the subject. An open data plane has neither, and its tails
// are not in a share.
func budgetIdentity(tk ticket.Payload) (identity, tenant string) {
	identity = tk.User
	if identity == "" {
		identity = tk.Sub
	}

	return identity, tk.Tenant
}

// stream is one open tail: one goroutine, one batch at a time, no lock held
// across a write.
type stream struct {
	w        http.ResponseWriter
	rc       *http.ResponseController
	eng      *engine.Engine
	ns       string
	from     int64
	batch    int64
	exp      time.Time
	caps     memberCaps
	ev       eventsCaps
	reads    *node.ReadMeter
	primary  func() bool
	readMax  int64
	identity string
	tenant   string
}

// run ships until the client goes, the ticket expires, the namespace stops
// being here, a reader is too slow, or a read fails.
func (s *stream) run(ctx context.Context, first *types.ReadResult, firstBody []byte, releaseFirst func()) {
	wait := s.ev.PollInterval
	beat := time.Now()
	res, body, release := first, firstBody, releaseFirst
	for {
		if ctx.Err() != nil {
			release()
			return
		}

		if !s.exp.IsZero() && !time.Now().Before(s.exp) {
			release()
			_ = s.emit("expired", "", map[string]any{"exp": s.exp.Unix()})
			return
		}

		// The head is below the position the client holds: the namespace
		// was truncated, or this member is not the one that has those
		// rows. The client re-resolves and reconnects; nothing here is a
		// retry.
		//
		// It carries the HEAD, and that is not decoration. Without it a
		// client resumes at the same impossible position, re-resolves to
		// the same member, and is told `moved` again — a reconnect loop at
		// whatever backoff it happens to have, against a member that is
		// answering correctly every time. With the head, a client that
		// wants to keep reading knows the only position that can work.
		// The head is below the position the client holds. On a PRIMARY that
		// is the truth: the namespace was truncated, rebuilt or is not here,
		// and the client re-resolves. On a follower it only means the feed
		// has not caught up yet, and the honest answer is to wait and say so
		// in the heartbeat (a `head` below the client's position).
		if res.TotalRows < s.from && s.primary() {
			release()
			_ = s.emit("moved", "", map[string]any{"reason": "not_here", "head": res.TotalRows})
			return
		}

		if n := len(res.Records); n > 0 {
			err := s.emitRows(res, body)
			release() // the batch is no longer held once it is flushed (or the reader is gone)
			if err != nil {
				return // a slow or gone reader is dropped, never buffered for
			}

			s.reads.Record(n)
			s.from += int64(n)
			wait, beat = s.ev.PollInterval, time.Now()
		} else {
			if time.Since(beat) >= s.ev.Heartbeat {
				head := s.from
				if res.TotalRows < head {
					head = res.TotalRows // a follower behind the client says so
				}
				if err := s.emit("head", "", map[string]any{"head": head}); err != nil {
					return
				}
				beat = time.Now()
			}

			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			if wait *= 2; wait > s.ev.IdleMax {
				wait = s.ev.IdleMax
			}
		}

		var err error
		for {
			res, body, release, err = readBatch(ctx, s.eng, s.ns, s.from, s.batch, s.readMax, s.identity, s.tenant)
			if !errors.Is(err, engine.ErrOverMemoryBudget) {
				break
			}

			// The charge was refused. The stream stays open. A block that
			// can never fit is a different error and still ends it.
			// The ticket expiry and the max life are the same deadline.
			if ctx.Err() != nil {
				return
			}

			if !s.exp.IsZero() && !time.Now().Before(s.exp) {
				_ = s.emit("expired", "", map[string]any{"exp": s.exp.Unix()})
				return
			}

			live, herr := s.eng.Head(ctx, s.ns)
			if herr != nil {
				code, message := classifyEventsError(herr)
				_ = s.emit("error", "", map[string]any{"code": code, "message": message})
				return
			}

			if herr = s.emit("head", "", map[string]any{"head": live}); herr != nil {
				return
			}

			timer := time.NewTimer(eventsBudgetRetry)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case <-timer.C:
			}

			if !s.exp.IsZero() && !time.Now().Before(s.exp) {
				_ = s.emit("expired", "", map[string]any{"exp": s.exp.Unix()})
				return
			}
		}
		if err != nil {
			code, message := classifyEventsError(err)
			_ = s.emit("error", "", map[string]any{"code": code, "message": message})
			return
		}
	}
}

// emitRows writes the rows event. readBatch already marshalled and charged
// the body. The caller releases the charge after this returns.
func (s *stream) emitRows(res *types.ReadResult, body []byte) error {
	next := s.from + int64(len(res.Records))
	return s.writeFrame("rows", strconv.FormatInt(next, 10), body)
}

// emit writes one SSE event under the write deadline and flushes it.
func (s *stream) emit(event, id string, data any) error {
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}

	return s.writeFrame(event, id, body)
}

// writeFrame writes one SSE frame under the write deadline and flushes it.
func (s *stream) writeFrame(event, id string, body []byte) error {
	if s.ev.WriteTimeout > 0 {
		_ = s.rc.SetWriteDeadline(time.Now().Add(s.ev.WriteTimeout))
	}

	if id != "" {
		if _, err := fmt.Fprintf(s.w, "event: %s\nid: %s\ndata: %s\n\n", event, id, body); err != nil {
			return err
		}
	} else if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, body); err != nil {
		return err
	}

	return s.rc.Flush()
}

// classifyEventsError is writeEngineError's classification for a fault
// after the status line is spent: the same codes, carried in an event.
func classifyEventsError(err error) (code, message string) {
	switch {
	case errors.Is(err, engine.ErrInvalidNamespace):
		return "invalid_namespace", "the namespace name is not valid"
	case errors.Is(err, engine.ErrOverMemoryBudget):
		return "over_memory_budget", "the member's block-load memory budget is in use; retry shortly"
	case errors.Is(err, engine.ErrRowsUnavailable):
		return "rows_unavailable", "the namespace counts rows at this offset that cannot be served right now"
	case errors.Is(err, engine.ErrBlockExceedsBudget):
		return "block_exceeds_budget", "a block this read needs exceeds the member's budget"
	default:
		return "read_failed", err.Error()
	}
}

// envDurationOr reads a duration knob; unset or unparseable takes def (a
// warning names the value), so a typo never silently disables a bound.
func envDurationOr(logger *slog.Logger, key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}

	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		logger.Warn("invalid duration; using default", "key", key, "value", v, "default", def)
		return def
	}

	return d
}

// tailConnKey carries the accepted net.Conn in the request context, put
// there by the server's ConnContext (main.go), so a tail can bound its own
// socket send buffer.
type tailConnKey struct{}

// TailConnContext is the http.Server ConnContext that makes the connection
// reachable from a handler.
func TailConnContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, tailConnKey{}, c)
}

// boundSendBuffer sets SO_SNDBUF on the tail's connection to size, so the
// kernel holds at most that much on behalf of a reader that has stopped
// reading and the write deadline fires once it is full. A TLS connection
// is unwrapped; anything else is left alone (a failure is not a refusal:
// the tail still streams, bounded by the ticket and the caps).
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
