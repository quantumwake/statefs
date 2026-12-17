# RFC-0025 — Live tail: a member streams new rows instead of being polled

- **Decision:** Adopted 2026-09-24. Q1 is answered: build it. Q3 (how a browser tails) stays open and blocks none of §10 steps 1-4.
- **Build:** steps 1-3 built (the member route, the ingress annotations, `client.Client.Events`). Steps 4-5 are client changes outside this repository.
- **Series:** cluster. The route lives on the member's data plane (`node/cmd/statefs-member`); no engine change, by design (§5).
- **Depends on:** [RFC-0022](../engine/RFC-0022-member-request-caps.md) (the read caps and the refuse-never-queue rule a stream must sit inside); [RFC-0009 §5](RFC-0009-query-engine-v2.md) and [RFC-0018 §2](RFC-0018-index-read-surface-and-query-path.md) (the claims-gated member read surface this extends); `pkg/ticket` (the 5-minute grant ticket that bounds a stream's life).
- **Related:** an earlier incident (a member killed by a client polling for the head — the load this removes); [RFC-0004](RFC-0004-replica-feed-protocol.md) and [RFC-0006](RFC-0006-replicafeed-grpc-protocol.md) (the replication feed, whose ship loop this copies).
- **Reviewed:** 2026-09-23, engine review, against `main` at `d2c412df`. Four text corrections taken in full: the ticket gate does not hand `exp` to a handler (§6.3), a batch must charge `Engine.AcquireReadBytes` or the per-response cap bounds nothing across streams (§6.2 rule 4, I-4, Q4), `Last-Event-ID` is a position and the read path has no below-retention class (§6.2 rule 1), and the idle round is one in-memory counter read (§6.4, Q1). The review's verdict: the shape is right for the engine.
- **Verified against:** `node/cmd/statefs-member/state_routes.go:29-91,263-341`, `node/cmd/statefs-member/ticketgate.go:29-90`, `node/cmd/statefs-member/main.go:300-340`, `pkg/engine/read.go:34`, `pkg/ticket/verifier.go:37-90`, `pkg/ticket/ticket.go:171-174`, `cluster/pkg/api/identity.go:130-138,2034`, `replication/server.go:29-141,327-420`, `client/client.go:194-240`, `deploy/charts/statefs-group/templates/ingress.yaml:23-45` — read on `origin/main` at `1b6e1951` (v0.5.34).

## Summary

statefs has no way to tell a reader that a row arrived. Every client learns it by asking again: an agent client's `wait` polls each followed namespace every 2 seconds, the console polled every 1.5 seconds until it killed a member, and `text/event-stream` appears nowhere in the tree. This RFC proposes one additive route on the member — `GET /api/v1/state/{ns}/events`, gated by the same read ticket as `GET /api/v1/state/{ns}` — that catches a reader up from a position and then holds the connection open, shipping rows as they land. The ship loop is the replication feed's, which has run this exact shape since P3: read a cursor, ship what is there, back off while idle, beat a heartbeat so both ends know the link is alive. The cost is a held connection and a goroutine per reader per namespace, which is why the stream is bounded at both ends: concurrency-capped and refused with 503 rather than queued when the cap is reached, and closed when the ticket that opened it expires, at most five minutes. Polling stays; this is a faster path, not a replacement.

## 1. Context

**The problem.** Nothing pushes. A reader's only question is "what is at offset N", so freshness is bought with repetition, and the repetition is what has hurt us:

- **Latency.** An agent client's `wait` is the agent wake path, and it polls every 2 seconds. A post therefore reaches an idle agent on average one second, worst case two, after it was durable — before any of the agent's own work starts. Slow posting is partly this and partly the token mint in front of each call (fixed separately, in the client).
- **Cost.** Each poll is a full authenticated read: ticket verify, MAC check, replay-cache insert, engine read. Multiply by every session times every followed namespace, forever, whether or not anything happened.
- **Danger.** An earlier incident is the extreme: a console asking one namespace's head every 1.5 seconds drove a member to its memory limit in under a minute and the kernel killed it, then killed the member it failed over to. RFC-0022 fixed what a single read may cost; it did not remove the reason clients read that often.

**Problem.** statefs has no live tail, and a reply posted to a followed conversation did not wake the idle agent it was for. **Decision.** statefs supports a live tail as a `text/event-stream` response.

**As found in code (2026-09-23).**

- The member's read surface is offset/limit only: `GET /api/v1/state/{ns}` (`state_routes.go:91`), whose `readHandler` (`state_routes.go:263-285`) passes `gate.allow(w, r, ns, ticket.VerbRead, nil)`, clamps `limit` to `caps.ReadMaxRows`, serves `eng.ReadWithOptions(ctx, ns, offset, limit, engine.ReadOptions{MaxBytes: caps.ReadMaxBytes})`, and records the rows on the shared `node.ReadMeter` the heartbeat reports from. Every refusal it can produce is rendered by `writeEngineError` (`state_routes.go:305-341`): `invalid_namespace` 400, `over_memory_budget` 503 + `Retry-After`, `rows_unavailable` 503, `block_exceeds_budget` 507.
- `ticketGate` (`ticketgate.go`) is the single door: the ticket verify **and** D-A9's per-tenant browser-origin narrowing, with the read/write fair-share admission (`admission`) attached to it, so anything registered through the gate inherits all three.
- `text/event-stream` occurs nowhere in the repository. Neither does any long-poll or wait parameter.
- The grant ticket is Ed25519-signed, **five minutes** by default (`cluster/pkg/api/identity.go:134`), and each request carries a MAC over method, path, body hash, timestamp and nonce, with a ±30s freshness window and a replay cache (`pkg/ticket/verifier.go:37-90`). The MAC covers `r.URL.Path`, **not** the query string — true of the existing read route as well.
- Admission is per-identity **request rate** (`MEMBER_READ_CEILING`, 429 + `Retry-After`, never queued, keyed by the verified ticket subject) plus byte and row caps (`READ_MAX_ROWS` 4096, `READ_MAX_BYTES` 8 MiB, `BLOCK_LOAD_BUDGET_BYTES`). A stream is one request that lives for minutes, so a rate ceiling barely sees it: streams need a **concurrency** cap of their own (§6.3).
- The member's `http.Server` sets `ReadHeaderTimeout` only, no `WriteTimeout` (`main.go:339`), so nothing server-side cuts a long response short.
- The group ingress publishes `/api/v1/state` as a prefix and sets only `proxy-body-size` (`deploy/charts/statefs-group/templates/ingress.yaml:30`), so the new path is already routed, but nginx's default `proxy_buffering on` and 60s read timeout would hold and then cut a stream (§8, Operability).
- The replication feed already does all of this over gRPC: `FeedServer.Subscribe` registers a retention hold, opens a cursor at `from`, ships batches, heartbeats every 1s while idle, doubles its poll from 10ms to 1s, and evicts a stream that has shipped nothing (`replication/server.go:327-420`). It is the shape to copy, not to invent.

**Already decided.**

- RFC-0022 / D-M1…D-M6: a member **refuses rather than queues** when a request would cost more than it has, with a categorical status.
- RFC-0009 §5 / RFC-0018 §2: the gated member read surface is where reads live; the directory is never a data hop.
- The engine is a library, and everything else is a composition over it (positioning). A push primitive inside the engine would invert that.

**Vocabulary.**

- **Live tail** — a read that does not end at the head: it delivers rows from a position and then keeps delivering as they are appended.
- **Event stream** — the wire form of a live tail: one HTTP response of `Content-Type: text/event-stream` carrying `id:`, `event:` and `data:` lines (W3C Server-Sent Events).
- **Stream cap** — the number of live tails a member will hold at once; beyond it new ones are refused, never queued.

## 2. Goals and non-goals

**Goals**

- A row appended to a namespace reaches an authorized reader already tailing it in **tens of milliseconds**, without that reader asking.
- A tailing reader costs the member less than the polling it replaces, and its cost is bounded and visible.
- The stream is **resumable and exact**: a reader that reconnects with the last id it saw gets every row after it, once, in order.
- A stream can never outlive the authority that opened it.
- Nothing already built changes: the paged read, its caps, its ticket, and every existing client keep working untouched.

**Non-goals**

- Replacing polling. `wait` keeps its poll as the fallback path and for members that do not serve the route.
- Cross-namespace multiplexing. A ticket names one namespace (§6.3, Q2).
- A push path for *writes*, or any notification the engine itself emits. The engine stays a library (§5).
- Fan-out to browsers directly from a member: that is the product's question, not the engine's (Q3).
- Filtering, projection or gating on the server. A tail ships rows; who cares about which row is the client's business (an agent client's gates stay client-side).

## 3. Options considered

### Option A — Server-Sent Events on the member (chosen)

One new route, `GET /api/v1/state/{ns}/events?from=<position>`, answering `text/event-stream`. The handler catches the reader up from `from` through the existing paged read, then follows the head with the feed's ship loop, emitting one `rows` event per batch with `id:` set to the next position. The connection ends at ticket expiry, at the stream cap's eviction, when the namespace moves, or when the client goes away.

- **For:** plain HTTP/1.1 and HTTP/2, through the ingress we already run; one-way, which is exactly the shape of the need; resumption is in the protocol (`Last-Event-ID`); browsers have `EventSource` natively; the Go client is an `http.Response` body and a scanner. No new port, no new credential, no new protocol to fence.
- **Against:** one held connection and one goroutine per reader per namespace; proxies must be told not to buffer; a five-minute reconnect cadence is forced by the ticket TTL.
- **Cost:** small. One handler (~150 lines) reusing `eng.Read`, one client method, one agent-client change, one ingress annotation.

### Option B — long-poll the existing read route

`GET /api/v1/state/{ns}?offset=N&wait=30s`: hold the request open until a row lands or the timeout, then answer normally.

- **For:** no new route, no new content type, no proxy questions; every client already speaks it.
- **Against:** one request per row burst, so the mint/verify/replay cost returns at exactly the moment traffic is highest; no way to ship a second batch without a round trip; a held request is indistinguishable in logs and limiters from a slow one; and it quietly changes the semantics of a route whose contract other clients rely on.
- **Cost:** small, but it buys less: latency drops to one round trip, the per-event overhead does not.

### Option C — WebSocket

- **For:** bidirectional, one connection could carry many namespaces.
- **Against:** we need one direction; it is a second protocol to authorize, fence and observe; the ticket MAC is defined over an HTTP request, so a socket carrying many namespaces needs a new authorization model (a ticket per frame, or a session concept the system does not have). **Rejected:** cost without a use.

### Option D — expose the replication feed to clients

Let readers subscribe to `ReplicaFeed.Subscribe`.

- **Against:** it is the *internal* feed: it carries fencing terms, board marks and retention holds, and a subscriber moves the member's retention floor. A client that wanders off would pin the WAL. It is also cluster-internal, not a tenant-facing surface. **Rejected:** it would make every reader a replica.

### Option E — push through the directory

The directory already sees every append through the heartbeat's `Appended`/`Updates` lists (RFC-0024), so it could notify subscribers.

- **Against:** it puts the directory on the data path, which the platform has refused since P4, and its resolution is the 2-second heartbeat — the very interval we are trying to beat. **Rejected.**

### Comparison

| | A — SSE | B — long poll | C — WebSocket | D — feed |
|---|---|---|---|---|
| Latency to a waiting reader | ~poll interval of the ship loop (25ms) | one round trip after the row | ~25ms | ~10ms |
| Per-row authentication cost | once per stream (5 min) | once per burst | once per stream | n/a |
| Work to build | one handler + client | one parameter | new protocol + authz model | none, but wrong |
| Proxy risk | buffering, timeouts | none | upgrade support | n/a |
| Blast radius if abused | bounded by the stream cap | bounded by existing limiter | unbounded until capped | pins the WAL |

### Prior art

- **Our own replication feed** (`replication/server.go`): cursor, adaptive batch, idle backoff 10ms→1s, 1s heartbeat, idle eviction. Every knob in §6 is the same knob, and the reasoning behind each is already reviewed (RFC-0004, RFC-0006).
- **Kafka consumers, Redis streams, etcd watch** all separate *catch up from a position* from *follow the head* and give the follower an explicit position to resume from. The `id:` line is that position here.
- **SSE in the wild** (Anthropic's and OpenAI's streaming APIs, GitHub's event streams): the failure modes are proxy buffering and idle timeouts, which is why §6.2 mandates a heartbeat and §8 the ingress annotations.

## 4. Decision

Build **Option A**, behind a member-side switch (`MEMBER_EVENTS_MAX_STREAMS`, 0 = route absent), and move the agent client's `wait` onto it with the 2-second poll kept as the fallback. Do not change the engine. Do not retire any existing route.

Decided 2026-09-24. The trade-off: the latency this buys an agent is at most two seconds per wake, and a client fix turned out to explain the missed wake that prompted the question — so what is bought here is the cost and the polling load behind the earlier incident, with the latency as a bonus. The decision: build it.

## 5. Rationale

**Why the member and not the engine.** The obvious implementation is a notification primitive in the engine: a channel per namespace, signalled on append. It would be a few lines, and it would be wrong here. The engine is the library the whole platform composes over; a subscriber registry inside it is state with a lifetime, a fan-out cost on the append path, and a new failure mode (a slow subscriber touching the hot path) in the one component that must stay a library. The feed server faced this exact choice and polls instead — at 10ms, against an in-memory head, which is cheap enough that the latency difference against a signal is invisible next to a network hop. Copying that keeps the append path untouched.

**Why the ticket ends the stream.** A grant ticket is five minutes because revocation is otherwise unbounded. A stream authorized once at open and then held for an hour reintroduces exactly the hole the TTL closes. Ending the stream at `exp` costs a reconnect every five minutes and keeps the security property: **authority is re-proved as often as it would be for a poller.** The reconnect is also the natural place to re-resolve the namespace's primary, which a long-lived stream would otherwise miss.

**Why catch-up goes through the existing read.** The events route could open a cursor on the WAL and be faster. It would also duplicate the block-loading, byte-capping, budget-respecting path that RFC-0022 spent an incident learning to bound. Reusing `eng.Read` means the caps apply to a tail exactly as they apply to a read, with no second implementation to keep honest.

**What would change the answer.** If tails ever needed to be many per member per namespace (thousands of browsers on one conversation), per-connection polling would become the wrong shape and a single per-namespace fan-out goroutine would be needed. The cap in §6.3 is what makes that a later decision instead of a production discovery.

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** A reader says where it got to. The member sends every row from there, and keeps sending as they arrive, until its permission runs out.

```mermaid
flowchart TB
  reader["reader: I am at position 42"] --> member["member"]
  member --> rows["rows 42, 43, 44 ... as they land"]
```

**C1 — context.** Who is involved and what they hold. Omits: replication between members, the query service, and every control-plane route.

```mermaid
flowchart TB
  agent["agent client wait (agent session)"] -->|"GET /auth/ticket"| dir["directory"]
  dir -->|"5-minute grant ticket"| agent
  agent -->|"GET /api/v1/state/ns/events (ticket + MAC)"| member["member (primary or replica)"]
  member --- disk[("WAL + sealed blocks")]
  browser["browser viewer"] -.->|"open question Q3"| member
```

**C2 — containers.** Where the new code sits. Omits: the append path, the index routes, the admin routes.

```mermaid
flowchart TB
  client["client SDK: Events()"] --> ing["nginx ingress (buffering off)"]
  ing --> handler["member: events handler [proposed]"]
  handler --> verify["ticket verifier (VerbRead)"]
  handler --> caps["stream cap + admission"]
  handler --> read["engine ReadWithOptions(ns, from, batch) [built]"]
  read --> store[("engine")]
```

**C3 — components.** Inside the events handler. Omits: error rendering and metrics wiring.

```mermaid
flowchart TB
  open["open: verify ticket, check caps, set headers, flush"] --> catchup["catch up: Read from 'from' in pages until at head"]
  catchup --> ship["ship loop: Read at head, batch or back off"]
  ship -->|"rows"| emit["emit event rows, id = next position"]
  ship -->|"idle"| beat["emit event head every 15s"]
  ship -->|"ticket exp"| close["emit event expired, close"]
  ship -->|"namespace no longer held"| moved["emit event moved, close"]
  ship -->|"write deadline missed"| drop["close: a slow reader is dropped, never buffered"]
  emit --> ship
  beat --> ship
```

**C4 — code.** The ship loop, which is where every decision in this RFC shows up. One goroutine per stream, no shared state beyond the cap counter, no lock held across a write.

```go
// node/cmd/statefs-member/events.go (sketch) — registered beside the read
// in registerStateRoutes, through the SAME ticketGate, so the ticket, the
// origin narrowing and the read ceiling are inherited, not re-implemented.
func ship(ctx context.Context, w http.ResponseWriter, eng *engine.Engine,
	ns string, from int64, exp time.Time, caps memberCaps, reads *node.ReadMeter) {
	rc := http.NewResponseController(w)
	wait := eventsPollInterval // 25ms, doubling to eventsIdleMax (1s)
	beat := time.Now()
	for {
		if ctx.Err() != nil {
			return // the client went away
		}

		if !time.Now().Before(exp) {
			_ = emit(w, rc, "expired", exp) // I-2: never outlive the ticket
			return
		}

		res, err := eng.ReadWithOptions(ctx, ns, from, caps.eventsBatch(), engine.ReadOptions{MaxBytes: caps.ReadMaxBytes})
		if err != nil {
			// After the first byte the status line is spent, so the same
			// classification writeEngineError makes is carried in the event.
			// A namespace this member has stopped holding (a move, RFC-0023)
			// is the one class the client must re-resolve on, not retry.
			_ = emit(w, rc, eventFor(err), classify(err)) // "moved" or "error"
			return
		}

		if n := len(res.Records); n > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(caps.EventsWriteTimeout)) // I-5
			if err := emitRows(w, rc, from, res); err != nil {
				return // a slow reader is dropped, never buffered
			}

			reads.Record(n) // the same meter the paged read feeds
			from += int64(n)
			wait, beat = eventsPollInterval, time.Now()
			continue
		}

		if time.Since(beat) >= caps.EventsHeartbeat { // 15s, the proxy defence
			if err := emit(w, rc, "head", from); err != nil {
				return
			}

			beat = time.Now()
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		if wait *= 2; wait > eventsIdleMax {
			wait = eventsIdleMax
		}
	}
}
```

### 6.2 Data and formats (normative)

The response is `Content-Type: text/event-stream`, `Cache-Control: no-cache`, `Connection: keep-alive`, `X-Accel-Buffering: no`. The body is a sequence of SSE events, each terminated by a blank line.

| Event | `id:` | `data:` | Meaning |
|---|---|---|---|
| `rows` | position AFTER the last row in this event | `{"offset":<first position>,"records":[…]}` — the same record JSON as `GET /api/v1/state/{ns}` | rows landed |
| `head` | (none) | `{"head":<current position>}` | nothing new; the link is alive and you are current |
| `moved` | (none) | `{"reason":"not_here","head":<position>}` | sent **only by the group's primary**, whose head is authoritative, when that head is below the client's position: a truncation, a rebuild, or the namespace is not here. Re-resolve and reconnect. A follower behind the client's position does not say `moved`; it waits for the feed, and its `head` heartbeat carries its own head, below the client's. **`head` is normative**: a client past it MUST resume there, or it asks for the same impossible position and is told `moved` again forever. **Positions before `head` belong to the log that was replaced**: resuming at `head` skips the replacement's rows `[0, head)`, which is right for a doorbell. A consumer that must see the replacement (a viewer, a copy) resumes from 0. The stream proxy can also say `"reason":"wrong_group"`: the viewer's ticket names the group from before a move (RFC-0036). Drop the ticket, get a new one, then reconnect. |
| `expired` | (none) | `{"exp":<unix>}` | the ticket that opened this stream has expired; reconnect with a fresh one |
| `error` | (none) | `{"code":"…","message":"…"}` | a fault after the response began (the status line is already sent) |

Rules:

1. `id:` MUST be the position a reconnect resumes **from**, so a client's resume is `from = Last-Event-ID` with no arithmetic. It is a position, never an opaque token, and a reconnect at it answers exactly what `GET /api/v1/state/{ns}?offset=<id>` would: the read path has **no** below-retention class (`ErrBelowWatermark` belongs to the replica cursor, `pkg/engine/replica_cursor.go:16`, not to a read — sealed history stays readable through its tier), and the one refusal that exists is `rows_unavailable` 503 for rows counted but not servable right now. A gap is therefore never silent: it is that refusal or it is the rows.
2. A `rows` event MUST carry a contiguous run: no gaps, no reordering, no row before `from`.
3. The server MUST emit a `head` event at least every `eventsHeartbeat` (default 15s) while idle, so an intermediary never sees an idle connection.
4. The server MUST NOT hold more than one batch (`eventsBatch`, default 256 rows, inside `READ_MAX_ROWS` and `READ_MAX_BYTES`) for a stream at a time, and MUST charge that batch to the engine's read budget for as long as it holds it (`Engine.AcquireReadBytes`, `pkg/engine/read.go:628`) — `READ_MAX_BYTES` bounds ONE response, and nothing today bounds the sum across streams.
5. A client MUST treat `moved`, `expired` and end-of-body as "reconnect from the last id", and MUST NOT treat them as an error.
6. Every refusal BEFORE the first byte MUST be the answer the paged read would give, through the same `writeEngineError`/`ticketGate` path: 401 (ticket), 403 (origin), 400 `invalid_namespace`, 503 `over_memory_budget` / `rows_unavailable` + `Retry-After`, 507 `block_exceeds_budget`, 429 + `Retry-After` (rate ceiling), plus this route's own 503 `events_at_capacity`. After the first byte the status line is spent, so the same classification is carried as `event: error` with that `code`, and the stream closes.

### 6.3 Ports and contracts (normative)

**Route.** `GET /api/v1/state/{ns}/events` on the member, registered beside the existing read in `apiHandler` (`node/cmd/statefs-member/main.go`).

| Parameter | Default | Meaning |
|---|---|---|
| `from` | `0` | first position to deliver; `Last-Event-ID` takes precedence when both are present |
| `batch` | 256 | maximum rows per `rows` event, clamped to `READ_MAX_ROWS` |

**Authorization.** Identical to the paged read: the route is registered in `registerStateRoutes` and goes through the same `ticketGate`, so the ticket check, D-A9's per-tenant origin narrowing and the read ceiling all apply without a second implementation.

One small member change is needed, and this RFC should not pretend otherwise: `ticketGate.allow` returns `bool` and keeps the verified `ticket.Payload` — with its `Exp` — to itself (`ticketgate.go:52`, over `Verifier.VerifyRequest`, `verifier.go:50`). I-2 ("no byte after `exp`") cannot be enforced without that value, so the gate gains an `allowWithTicket` returning the payload, and `allow` becomes a one-line wrapper over it. Every existing caller is untouched. No new verb, no new header. The MAC covers the path, not the query string — the same (already accepted) limitation as `?offset=`; a stream cannot be redirected to another namespace by query tampering because the namespace is in the path, which the MAC does cover.

**Caps.** New knobs on the member, documented in `main.go`'s header block with the rest:

| Knob | Default | Refusal |
|---|---|---|
| `MEMBER_EVENTS_MAX_STREAMS` | 256 (0 disables the route entirely) | 503 + `Retry-After: 5` |
| `MEMBER_EVENTS_MAX_PER_NAMESPACE` | 32 | 503 + `Retry-After: 5` |
| `MEMBER_EVENTS_WRITE_TIMEOUT` | 10s | connection closed |
| `MEMBER_EVENTS_HEARTBEAT` | 15s | — |

A stream also passes the existing per-identity read ceiling **once, at open**. It does not consume rate while it runs; it consumes a stream slot, which is the resource that matters.

**Client SDK.** `client.Client.Events(ctx, memberURL, namespace string, opts EventsOptions, fn func(offset int64, records []types.Record) error) error` — the same callback shape as `Scan` (`client/client.go:194`), returning when the stream ends so the caller decides whether to reconnect. Reconnection, backoff and re-resolution stay in the caller, exactly as they do for `Scan` today.

**Agent client.** Its `wait` opens a stream per followed namespace when the member advertises the route, and falls back to the 2-second poll on 404 or any transport failure. The wake semantics do not change: a row arriving ends the wait, as it does now.

### 6.4 State and concurrency

- One goroutine per stream, owned by the HTTP handler; it holds no engine lock between iterations and takes nothing but the read path already takes. **An idle round is one in-memory counter read**: `ReadWithOptions` reaches `logicalRowCount` (`pkg/engine/wal_engine.go:366`), which answers from the view's `totalRows` or the in-memory sealed head and never queries the manifest (PERF-3). That is the fact the 25ms-to-1s backoff and the stream cap rest on — a stream at the head costs no block, no manifest and no disk.
- The stream counter is one atomic pair (member-wide, per-namespace), incremented under the cap check and decremented in a `defer`. A refused stream never increments.
- No shared buffer: each stream's memory is one batch plus the response writer's.
- Cancellation is `r.Context()`: a client that goes away ends the loop at the next iteration, at most `eventsIdleMax` (1s) later.
- Shutdown: `srv.Shutdown` waits for handlers, so streams must end on context cancellation — the loop checks `ctx.Err()` first, which it does.

## 7. Invariants and failure modes

**Invariants**

- **I-1 — no gap, no duplicate.** For a stream, the concatenation of `rows` events is exactly the rows from `from` to the last `id`, in position order. A reconnect at `Last-Event-ID` continues that sequence exactly.
- **I-2 — a stream never outlives its authority.** No byte is written after the opening ticket's `exp`.
- **I-3 — refuse, never queue.** At the cap, a new stream is refused with a categorical status; no request waits for a slot (RFC-0022's rule).
- **I-4 — bounded memory, and bounded by the SAME budget.** Each in-flight batch is charged to `Engine.AcquireReadBytes` for the time it is held, so a member's streaming memory is not merely "at most `MEMBER_EVENTS_MAX_STREAMS × batch bytes`" by arithmetic — it is inside the one budget every other read already answers to, and a tail that cannot be afforded is refused with the same `over_memory_budget` the paged read answers. Without this charge, 256 streams holding an 8 MiB batch each is 2 GiB the budget never saw.
- **I-5 — a slow reader is dropped, not served.** Missing the write deadline closes the connection; the member never accumulates on behalf of a reader that will not read. **What the deadline bounds, precisely:** a write can only miss it once the kernel's send buffer for that connection is full. Until then the frames sit in the kernel — bounded per stream by the socket's send buffer (Linux autotunes it up to `net.ipv4.tcp_wmem[2]`, 4 MiB by default; macOS loopback is far smaller), counted against the member's cgroup memory, and invisible to the member. A reader that never reads therefore holds its slot and up to one send buffer of kernel memory until the write finally blocks or the stream ends at the ticket's expiry / `MEMBER_EVENTS_MAX_LIFE`, whichever is first; the per-identity cap bounds what one identity can hold this way. Found 2026-09-25 when the I-5 oracles passed on macOS and failed on Linux; the oracles now pin small socket buffers on both ends so the block is deterministic on every OS.
- **I-6 — nothing regresses.** The paged read, its caps, and every existing client are untouched; a member with the route disabled answers 404 and clients fall back.

**Scenarios**

- **S1 — the ticket expires mid-tail.** A stream opened at T ships rows until T+5m, emits `expired`, and closes. The client mints a fresh ticket, reconnects with `Last-Event-ID`, and continues. Rows appended during the gap are delivered on reconnect from the recorded position — **I-1** holds because position, not time, defines the resume point.
- **S2 — a slow reader.** A client stops reading (paused VM, wedged process). Writes land in the kernel until its send buffer is full; the next write then blocks, the deadline fires at 10s, the connection closes, the slot is freed. **I-5**: the member's own memory never grows on its behalf; the kernel's does, by at most one send buffer per stream, and the stream is bounded by the ticket / max-life regardless.
- **S3 — switchover mid-tail.** The namespace's primary moves to another member. **The tail does not end**: a tail is a read, the member that just became a replica still holds the namespace and keeps applying the feed, so rows keep arriving — a little behind the new primary, which the `head` event makes explicit. Only a client that also writes has to re-resolve, on its own path, exactly as it does today. A tail on a follower is behind by the feed's lag — the same truth a paged read on a replica already tells, and the `head` event is where the client sees it. `moved` is reserved for the member no longer holding the namespace at all. **A leader that dies mid-tail sends nothing** — there is nobody left to send `moved`: the client sees the stream end (EOF, about 10 s after a pod delete on the kind rig, the member's graceful-shutdown window), re-resolves through the directory and resumes from the last id it holds. Measured 2026-09-25 (kind, 3 members): re-resolve 10.15 s after the kill, 50 rows appended after it, 0 lost, 0 duplicated. The contract for every clean end is the same — reconnect from the last id — and `moved` with a head is for the truncate/rebuild case, where the member is alive to say so.
- **S4 — a burst of 10,000 rows.** The catch-up loop ships `batch`-sized events back to back at full speed; batch size adapts exactly as the feed's does, because `Read` returns what is available. The read caps bound each page; nothing is loaded whole. Each batch is charged to the engine's read budget for **the bytes it holds** (the marshalled event body, ~25 KB for 256 short rows), from marshal to flush — not for `READ_MAX_BYTES`; the first build charged 8 MiB per batch, which on a 256 MiB budget capped a member at 32 tail reads in flight. Measured 2026-09-25 (kind): 200 tails through nginx, 10,000 rows × 25 namespaces appended in 1.66 s, every tail at its head 2.77 s after the burst started; one tail catches up 10,000 rows in 50 ms.
- **S5 — the cap is reached.** The 257th stream on a member is refused 503 with `Retry-After: 5`. The client falls back to polling, which still works. **I-3**: the member does not hold it waiting.
- **S6 — a proxy buffers.** Without `proxy-buffering: off`, nginx holds the events until its buffer fills and the tail appears frozen. The 15-second `head` event makes this visible within seconds in a drill instead of in production (§9).
- **S8 — the engine has no unsealed tail (WAL off).** A tail polls by offset, which is the first thing in the tree to read the same namespace twice in a row, and that surfaced a defect the paged read never could: with `WALEnabled` false — `DefaultConfig`'s value, though never a member's — `Append` did not advance the cached sealed head, so `TotalRows` froze and every read past it answered empty. Found building step 1, **fixed** (`addSealedBlock` on that path, with the block's byte size) rather than worked around here. The member was never affected; an embedder on `DefaultConfig` was.

- **S7 — the member restarts.** Every stream ends with the connection. Clients reconnect at their last id against whichever member answers. No server state is lost because none is kept.

## 8. Cross-cutting considerations

- **Durability and recovery:** none affected. A tail is a read; it acknowledges nothing, holds no retention floor (unlike the replication feed, deliberately — §3 Option D), and a lost stream costs a reconnect. A row is delivered only once it is readable by the paged read, so a tail can never show a row the engine would not.
- **Replication and consistency:** unchanged. A tail on a replica sees that replica's applied position, which may lag the primary — the same rows a paged read there would return, and the `head` event makes the position explicit. No fencing term is involved because nothing is written.
- **Compatibility:** purely additive. A member without the route answers 404 and every client falls back to polling; a client that never uses it is unaffected. No on-disk or wire format changes. Rollback is deleting the route. Version skew is a non-issue in both directions.
- **Security and tenancy:** the same ticket, verb and MAC as the read it extends, and the same tenant wall. The only new property is **duration**, closed by ending the stream at the ticket's `exp` (I-2). A stream is also a held file descriptor, so the cap doubles as a resource-exhaustion bound; SR review should note that an unauthenticated open is refused before any allocation.
- **Operability:** new metrics — `events_streams_open` (gauge, by namespace), `events_streams_refused_total`, `events_rows_shipped_total`, `events_stream_seconds` (histogram), `events_slow_reader_closes_total` — on `GET /status` beside `index_stores_open`. The ingress needs `nginx.ingress.kubernetes.io/proxy-buffering: "off"` and `proxy-read-timeout: "330"` on the group chart; without them the tail silently stalls, which is why the heartbeat is mandatory, not optional. An operator whose member is at the stream cap sees `events_streams_refused_total` rising and clients still working, because polling remains.
- **Performance and resources:** the work removed is one authenticated read per client per namespace per 2 seconds; the work added is one 25ms-to-1s poll of an in-memory head per *stream* and a connection held. For a member with 60 tailing sessions, that replaces ~30 authenticated reads/second with 60 idle loops that touch no block. The measurement that will confirm it: member CPU and `read` request rate before and after an agent client moves over, on the same namespaces, plus the kind drill of §9.

## 9. Test plan

- **Oracles (member):**
  - `TestEventsShipsRowsFromThePositionAsked` — I-1 on catch-up and on live rows.
  - `TestEventsResumesExactlyFromLastEventID` — I-1 across a reconnect, with a row appended in the gap.
  - `TestEventsRefusesWithoutAReadTicket` — 401 before any byte; and a ticket for another namespace is refused.
  - `TestEventsEndsAtTicketExpiry` — I-2, with a clock the test controls.
  - `TestEventsRefusesPastTheStreamCap` — I-3, 503 + `Retry-After`, and the slot is freed when a stream ends.
  - `TestASlowReaderIsClosedNotBuffered` — I-5, with a reader that stops reading.
  - `TestAnIdleStreamHeartbeats` — rule 3, the proxy defence.
  - `TestTheRouteIsAbsentWhenDisabled` — I-6, 404 and the client falls back.
- **Oracles (client):** `TestEventsFallsBackToPollingOn404`; the agent client's existing wait oracles must pass unchanged with the stream path on.
- **Drills:** a kind rig (`make smoke-events-kind`) holding 200 streams across 3 members through the real ingress, with a 10k-row burst and a paused reader, asserting no member exceeds its memory budget and no row is lost or duplicated. The ingress is part of the drill on purpose (S6).
- **Gate:** none — not a phase exit. It joins P15's read-surface work as an additive route.

## 10. Delivery

1. The member route, caps, metrics and oracles, behind `MEMBER_EVENTS_MAX_STREAMS` (default 0 in the chart at first): lands green, changes nothing in production.
2. The ingress annotations on the group chart, and the knob turned on for one group; drill S6 and the burst against it.
3. `client.Client.Events` and its oracles.
4. The agent client's `wait` uses it with the poll as fallback; its oracles unchanged.
5. A browser viewer, if Q3 says it is member-direct.

Each step is one PR, each lands green before the next, and steps 1-3 are reversible by a knob.

## 11. Consequences

- An agent wakes in tens of milliseconds instead of up to two seconds, and a member stops being asked a question whose answer is almost always "nothing".
- The member now holds long-lived connections, which is a resource class it did not have. It is capped, measured and refused at the cap — but an operator must now look at a gauge that did not exist.
- Every client gains a second code path (stream, fall back to poll) and must handle reconnection. That is real complexity in three places (SDK, agent client, browser viewer).
- A five-minute ticket becomes a five-minute reconnect cadence. If the TTL is ever shortened, tails reconnect more often; if it is lengthened, the revocation window grows. The two are now coupled, which is worth knowing before anyone changes the TTL for another reason.
- It rules out, for now, thousands of tails per namespace: that shape needs a per-namespace fan-out, and the cap is what will tell us before production does.

## 12. Open questions

- **Q1.** *Answered 2026-09-24: build it.* Build this now, or keep polling? The latency it buys an agent is at most two seconds per wake; the load and the risk of the earlier incident's class it removes are permanent. The numbers to weigh: today each agent-client poll is a **full authenticated read** (ticket verify, MAC, replay insert, engine read) every 2s per session per followed namespace; a tail's idle cost is **one in-memory counter read** per stream per poll. If the aim is the load class rather than the two seconds, that is the comparison. If a client fix turns out to explain the missed wake entirely, does this still go in this cycle?
- **Q2 (product or engine).** One stream per namespace, or a multiplexed route taking several namespaces on one connection? Multiplexing needs an authorization model the ticket does not have today (a ticket names one namespace), so the recommendation is one per namespace until a client is holding more than ~8.
- **Q3 (product).** Do browsers tail a member directly (`EventSource` + CORS allowlist + a ticket in the page, per D-A9), or does an application proxy the stream? A browser cannot set `X-Statefs-Ticket` on an `EventSource`, which pushes a browser path toward either a query-string ticket (weaker, and outside the MAC) or an app-side proxy. This is the one part of the design that is not settled by the engine's own rules.
- **Q4 (engine).** Are 256 member-wide and 32 per namespace the right first caps? With the budget charge of §6.2 rule 4 in place this stops being a free judgement: `streams × batch bytes` must fit the read share of the member's budget, so the cap FALLS OUT of the budget and the drill in §9 confirms it rather than sets it. The open part is only whether the per-namespace 32 is the right fairness split within that.
- **Q5 (engine).** Should a tail be allowed on a cordoned namespace? A cordon stops writes (`node.Node.Cordoned`, checked in `appendHandler` only); the paged read is not cordon-gated today, so a tail should not be either. The recommendation is yes, unchanged from the read — and `moved` only when the member genuinely no longer holds the namespace.

## 13. Future work

- **Per-namespace fan-out.** One goroutine per namespace shipping to many streams, if tails per namespace ever go past the cap. Tracked here; revisit when `events_streams_open` for one namespace is regularly above 32.
- **Filtered tails.** A tail that ships only rows matching an index predicate (RFC-0018's filter grammar). Revisit when a client is discarding most of what it receives.
- **An engine-side signal.** If the 25ms poll ever shows up in a profile, a signal on the append path would remove it — but only behind the same port discipline the feed keeps.
