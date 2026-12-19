# RFC-0026 — A namespace socket: a row in and the tail out, over one connection

- **Decision:** Draft 2026-09-25. The socket is **wanted and additive**: it sits beside the SSE tail, and neither replaces the other. What is open is the shape, which is §3 and §6.2. The engine review takes authority and fencing first.
- **Build:** ⬜ not started.
- **Series:** cluster. A new client-facing surface on the member; no engine change is proposed.
- **Depends on:** `pkg/ticket` (the per-request MAC this has to replace with something per frame); [RFC-0022](../engine/RFC-0022-member-request-caps.md) (refuse, never queue, and the append caps a frame is still bound by); [RFC-0025](RFC-0025-live-tail-over-server-sent-events.md) (the read tail this sits beside, and whose Q3 this answers the same way).
- **Related:** [RFC-0004](RFC-0004-replica-feed-protocol.md) / [RFC-0006](RFC-0006-replicafeed-grpc-protocol.md) (the replication feed, whose fencing and ack shape this borrows and whose endpoint it must NOT reuse — see §3 option D). [RFC-0043](RFC-0043-multiplexed-streams-between-proxy-and-member.md) (2026-12-19: multiplexed subscriptions between the stream proxy and a member; it takes the multiplexing question for that hop only and does not supersede this RFC, see its §6.6).
- **Verified against:** `pkg/ticket/ticket.go:127-159` (MACKey, ComputeMAC, CheckMAC), `pkg/ticket/verifier.go:37-90` (the replay window), `cluster/pkg/api/identity.go:134` (the 5-minute ticket), `node/cmd/statefs-member/state_routes.go:29-160` (the append path and its caps), `node/cmd/statefs-member/events.go` (the tail), `node/node.go:591` (the feed's gRPC server), `deploy/charts/statefs-group/templates/ingress.yaml` (what is public) — read on `main` at `7d2f96c9`.

## Summary

A client that wants to write a row and see the log move has three round trips and two protocols today: mint a ticket, POST the row, and poll or tail for what arrives. This proposes one connection that carries both directions for one namespace, **beside** everything that exists — the paged read, the batch append and the SSE tail all stay exactly as they are, and none of them is deprecated by this.

The whole design is the **authority model**, because statefs authorizes a request, not a caller: the ticket's MAC binds one method, one path and one body hash inside a replay window (`ticket.go:149`). A socket that appends has no such request, so this proposes a **per-frame MAC chained to the same ticket key, with a monotonic sequence in place of the nonce**, a socket whose life ends with the ticket that opened it, and a term carried at open so a leadership change ends the socket instead of silently writing into a member that is no longer the leader.

The recommendation for producers is a **gRPC bidirectional stream** on a new authenticated member endpoint, because the fencing, batching and ack machinery it needs is the machinery the replication feed has run since v0.2.0. The recommendation for **browsers is not to speak it at all**: neither `EventSource` nor the browser `WebSocket` API can set a request header, so a browser socket can only carry its ticket in a URL or a subprotocol — outside the MAC and into every log and history — and the honest answer is that the application terminates the browser's socket and speaks the member's, which is also the answer RFC-0025 Q3 has been waiting for.

## 1. Context

**Problem.** Writes reach a namespace only as POSTed batches; nothing streams writes over one connection. **Decision.** A namespace socket carries reads and writes. It and the SSE tail (read only) are both new paths beside the existing ones, not alternatives to each other.

The constraint that bounds every option here: range reads, writes and batch writes keep working as they do today. None of them is disabled.

**As found in code (2026-09-25).**

- **A write is one POST.** `POST /api/v1/state/{ns}` takes a JSON array of records (`state_routes.go`), bounded by `APPEND_MAX_BYTES` (8 MiB), `APPEND_MAX_ROWS` (10,000) and `APPEND_MAX_ROW_BYTES` (1 MiB), each refused 413 with a stable code. A non-leader answers **307** with the leader's URL, and the Go client adopts it.
- **Authority is per request.** `ComputeMAC(key, method, path, sha256(body), ts, nonce)` (`ticket.go:149`), verified with a ±30s freshness window and a replay cache keyed by the MAC (`verifier.go:37-90`). The key is derived from the ticket's own signature (`MACKey`, `ticket.go:127`), so possession of the ticket is possession of the key. The ticket lives **5 minutes** (`identity.go:134`).
- **The read tail exists and is bounded the same way.** `GET /api/v1/state/{ns}/events` (RFC-0025): one HTTP request, one MAC, a stream that ends when the ticket does, capped by concurrency and charged to the read budget.
- **The replication feed is gRPC, and it is NOT a client surface.** `node.go:591` serves it with `replication.GRPCServerOptions()`. The replication feed port is not authenticated; isolate it on a trusted network (see SECURITY.md). The group ingress publishes only `/api/v1/state` and health. Its **shape** is worth copying; its **endpoint** cannot be opened to clients (§3 option D).
- **What is slow in practice**, measured: a browser viewer polls every 2s and posts with a separate ticketed POST; an agent client's `wait` polls every 2s. The tail removes the poll. It does not remove the mint, the POST or quorum — and no transport does.

**Vocabulary.**

- **Frame** — one message on the socket: an append, an ack, a batch of rows, or a control event.
- **Frame MAC** — the per-frame authority that replaces the per-request MAC.
- **Socket term** — the leadership term the member held when the socket opened; a change ends it.

## 2. Goals and non-goals

**Goals**

- One connection per namespace carrying appends up and rows down, with the same access decision the paged read and the batch append already make.
- **Additive**: no existing route, cap, client call or default changes; a member with the socket turned off behaves exactly as it does today.
- Authority per **frame**, not per socket: holding a socket open must not become a way to write on authority that has lapsed.
- A leadership change ends the socket, as the 307 ends a request.
- Refuse, never queue — per frame, with the codes clients already branch on.
- Every append is acknowledged with its position, in order.

**Non-goals**

- Replacing the batch append. Bulk stays bulk: one POST of 10,000 rows is fewer syscalls, fewer MACs and fewer acks than 10,000 frames, and this RFC does not make it slower or deprecated.
- Making a single append **faster**. The write ticket, the append and quorum confirmation are the same three steps on any transport (§5).
- A browser speaking this protocol to a member directly (§6.5).
- Cross-namespace multiplexing. One socket, one namespace, one ticket — the same bound the ticket already has.

## 3. Options considered

### Option A — a gRPC bidirectional stream on a new member endpoint (recommended for producers)

`ReadWrite(stream)` on a new, **authenticated** gRPC service, separate from the replication feed's, served on the member's data-plane port with TLS. Open carries the ticket and a MAC over the open; each append frame carries its own MAC and sequence; the server streams rows and acks back.

- **For:** the fencing, batching, ack and backpressure machinery is the feed's, which has run since v0.2.0; flow control is the transport's rather than something we invent; proto gives both ends a typed contract; a Go or Python producer gets a generated client.
- **Against:** a second gRPC service to secure and expose, which the ingress does not publish today; not reachable from a browser.
- **Cost:** medium. A proto, a service, an authenticator, and the ingress/chart work to publish it.

### Option B — a WebSocket on the member's existing HTTP port

The same protocol over `Upgrade: websocket` on `/api/v1/state/{ns}/socket`.

- **For:** one port, already published; the transport first proposed; reachable from a browser (with the caveat that sinks it, §6.5).
- **Against:** framing, heartbeats, backpressure and reconnection are ours to write, where gRPC has them; nginx needs upgrade handling; and the browser reachability it buys is illusory, because a browser cannot set the ticket header on it either.
- **Cost:** medium, and more of it is code we would own forever.

### Option C — a streaming HTTP request body (NDJSON over one POST) — rejected

One `POST` whose body never ends, a row per line.

**Why not:** the MAC binds `sha256(body)` (`ticket.go:149`), and a body that has not finished has no hash. It would need the per-frame model of §6.2 anyway, and then it is option B with worse tooling and no ack channel.

### Option D — let clients subscribe to the replication feed — rejected

**Why not:** it is a cluster-internal port (§1), and a subscriber moves the member's retention floor — a wandering client would pin the WAL. RFC-0025 rejected it for reads for the same reasons; nothing about writes improves the case.

### Option E — the app terminates the socket (recommended for browsers)

The application holds the browser's session, mints the ticket, and speaks option A to the member on the browser's behalf.

- **For:** the browser never holds a ticket, so nothing has to smuggle one past an API that cannot set headers; one place to rate-limit and to audit; it is already how the application's web front end gets everything else.
- **Against:** the app is on the data path for these connections, which the platform otherwise avoids; it must not become the path for bulk.
- **Cost:** small on the member, real on the app.

### Comparison

| | A gRPC | B WebSocket | E app-terminated |
|---|---|---|---|
| Fencing, acks, flow control | the feed's, proven | ours to write | A's, once |
| Browser can use it | no | only by leaking the ticket | yes, and safely |
| New public surface | a port and a chart change | none | none on the member |
| Where the complexity lands | the member, once | the member, forever | the app |

### Prior art

- **Our own feed** (`replication/server.go`): term fencing, adaptive batches, heartbeats, idle eviction. Every mechanism §6 needs is there, tested, and already reasoned about in RFC-0004 and RFC-0006.
- **Kafka's produce/fetch over one connection, NATS, and etcd's watch+put** all separate the *authorization of a session* from the *authorization of a message*; the ones that got it wrong (a long-lived grant with no per-message check) are the ones with the CVEs.

## 4. Recommendation

**Option A for producers, Option E for browsers, both behind a member switch that defaults off.** The protocol is written once, in proto; the app speaks it for the browser; nothing existing changes. A raw WebSocket (option B) is not recommended even though it is the word that was used, for the reason in §6.5: it does not actually solve the browser case, and it costs us the machinery we already have.

## 5. Rationale

**Why the authority model IS the design.** statefs does not authenticate callers, it authorizes requests: every data-plane request carries a MAC over its own method, path and body, checked against a replay window. That is why a stolen ticket is bounded and why a member needs no session table. A socket has one open and many messages, so either every message is authorized (this RFC) or the open is, which converts a 5-minute request grant into an unbounded one. Everything else here — sequences, terms, caps — is bookkeeping around that single choice.

**Why a sequence replaces the nonce.** The replay cache exists because two requests can be identical. On a socket, a monotonic per-socket sequence makes every frame unique by construction and makes a replay detectable without remembering anything: the server holds one integer per socket, and a frame at or below it is refused. This is strictly cheaper than the map the HTTP path keeps.

**Why the socket still dies at five minutes.** It is the same argument as the tail's: the ticket TTL is what bounds revocation, and a connection that outlives it re-opens the hole the TTL exists to close. A reconnect every five minutes is also where a client re-resolves leadership, which it needs to do anyway.

**Why this does not make a post faster, and what does.** A post is a mint, an append and a durability wait. The socket removes the mint from the steady state (the ticket is already presented) and the connection setup, and it removes the *poll* from seeing the result — but the append and the confirmation are the same. If a post still feels slow with the tail on, the next thing to measure is the durability path, not the transport.

**What would change the answer.** A producer measured as limited by per-request overhead rather than by durability. That measurement does not exist yet, which is why this is Draft and why §10 starts with it.

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** One connection. Rows go up, rows come down, and every row going up is signed on its way.

```mermaid
flowchart LR
  client["a producer"] -->|"append frames, each signed"| member["member"]
  member -->|"acks and rows, as they land"| client
```

**C1 — context.** Who holds what. Omits: replication between members, the directory's other routes.

```mermaid
flowchart TB
  agent["a producer (Go, Python)"] -->|"GET /auth/ticket"| dir["directory"]
  dir -->|"5-minute ticket"| agent
  agent -->|"gRPC ReadWrite, ticket at open, MAC per frame"| member["member (leader)"]
  browser["a web front end in a browser"] -->|"session cookie"| app["the application"]
  app -->|"the same gRPC, on the browser's behalf"| member
  member --- disk[("WAL and blocks")]
```

**C2 — containers.** What is added. Omits: the paged read and the SSE tail, which are untouched.

```mermaid
flowchart TB
  producer["client SDK: Socket()"] --> svc["member: ReadWrite service [proposed]"]
  svc --> auth["frame authenticator: ticket key, seq, term"]
  svc --> caps["append caps + read budget [built]"]
  svc --> append["engine Append [built]"]
  svc --> tail["the same ship loop as the tail [built]"]
```

**C3 — components.** Inside one socket. Omits: metrics.

```mermaid
flowchart TB
  open["open: verify ticket + open MAC, record term, take a slot"] --> up["up: verify frame MAC and seq, charge caps, Append"]
  open --> down["down: ship rows from the position asked for"]
  up -->|"position"| ack["ack frame"]
  up -->|"over a cap"| refuse["refuse frame: code, socket stays"]
  down -->|"rows"| rows["rows frame"]
  open -->|"ticket exp"| close["expired, close"]
  open -->|"term changed"| moved["moved, close"]
```

**C4 — code.** The frame check, which is the invariant everything else rests on.

```go
// the member's frame authenticator (sketch)
func (s *socket) admit(f *pb.AppendFrame) error {
    if !time.Now().Before(s.exp) {          // I-2: never past the ticket
        return errExpired
    }

    if f.Seq <= s.seq {                     // I-3: a replay cannot be replayed
        return errReplay
    }

    sum := sha256.Sum256(f.Body)
    // The SAME key the HTTP path derives from the ticket (ticket.MACKey),
    // over the frame's own fields instead of a request's: the socket's id
    // and the sequence take the place of path and nonce.
    if !ticket.CheckFrameMAC(s.key, s.id, f.Seq, sum[:], f.Mac) {
        return errUnauthorized
    }

    if s.term != s.member.Term() {           // I-4: fencing, as the 307 does
        return errMoved
    }

    s.seq = f.Seq
    return nil
}
```

### 6.2 The authority model (normative)

1. **Open.** The socket opens with the ticket and a MAC over the open, computed exactly as an HTTP request's is today, with the method `SOCKET` and the path of the endpoint. The member verifies it through the existing `ticketGate`, so the ticket, its verbs, the tenant wall and the origin narrowing are decided by the code that already decides them.
2. **Verbs.** A socket that only reads needs `read`; a socket that appends MUST present a ticket carrying `write`. The verbs are fixed at open and are not re-negotiated.
3. **Per frame.** Every append frame carries `{seq, body, mac}` where `mac = HMAC(MACKey(ticket), socket_id || seq || sha256(body))`. The server MUST refuse a frame whose `seq` is not strictly greater than the last accepted one, and MUST NOT keep a replay cache — the sequence is the replay defence.
4. **Expiry.** No frame is accepted, and no row is shipped, at or after the opening ticket's `exp`. The socket closes with `expired`. Frames in flight at expiry are refused, never held.
5. **Fencing.** The member records its term at open. A term change MUST close the socket with `moved`; the client re-resolves and re-opens, which is what the 307 makes it do per request today.
6. **Caps.** A frame is charged the same `APPEND_MAX_*` caps as a POST body, and a refusal carries the same `code`. A cap refusal is per frame and does not close the socket; a protocol violation (a bad MAC, a sequence that goes backwards) does close it.
7. **Acks.** Every accepted append is acknowledged with `{seq, position}` in sequence order. A client that needs durability sets `sync` on the frame and the ack is withheld until the append is confirmed, exactly as `X-Durability: sync` behaves today.

### 6.3 Ports and contracts

New proto (`replication/` is the feed's; this lives beside it as its own service so the two are never confused):

```proto
service NamespaceSocket {
  rpc ReadWrite(stream ClientFrame) returns (stream ServerFrame);
}
```

`ClientFrame` is `Open{namespace, ticket, mac, from, verbs}` | `Append{seq, body, mac, sync}` | `Ping`.
`ServerFrame` is `Opened{term, head}` | `Ack{seq, position}` | `Rows{from, records}` | `Refused{seq, code, message}` | `Moved{reason}` | `Expired{exp}` | `Pong`.

Knobs, in the shape RFC-0025's already are: `MEMBER_SOCKET_MAX` (0 disables the service entirely — the rollback), `MEMBER_SOCKET_MAX_PER_NAMESPACE`, `MEMBER_SOCKET_MAX_LIFE`, `MEMBER_SOCKET_WRITE_TIMEOUT`.

### 6.4 State and concurrency

One goroutine pair per socket, the down side being the tail's ship loop unchanged. The up side holds `{seq, term, exp, key}` and nothing shared. A slot is taken at open from the same kind of counter the tail uses, and both counts appear on `/status`.

### 6.5 The browser, and RFC-0025 Q3 (normative)

**A browser cannot set a header on either transport.** `EventSource` accepts no headers at all; the `WebSocket` constructor accepts only a subprotocol string. So a browser talking to a member directly must put the ticket in the URL or in `Sec-WebSocket-Protocol`:

- **in the URL** — it is outside the MAC (which covers the path, not the query), and it lands in the browser's history, in every proxy log and in the member's own access log;
- **in the subprotocol** — outside the MAC as well, and the value is echoed back in the handshake response.

Neither is acceptable for a credential that is also the MAC key (`MACKey` derives from the ticket's signature — a leaked ticket is a leaked signing key).

**So: the application terminates the browser's connection.** The browser holds its session cookie; the app holds the ticket and speaks the member's socket. The member's authority model stays strict, the browser gets one live path for reads and writes, and **RFC-0025 Q3 is answered the same way for the tail** — which is the point: one answer, not two.

## 7. Invariants and failure modes

**Invariants**

- **I-1 — every write is authorized by the same decision as a POST.** Same ticket, same verbs, same tenant wall, same caps.
- **I-2 — nothing crosses the ticket's expiry.** No frame accepted, no row shipped, at or after `exp`.
- **I-3 — a frame cannot be replayed.** Sequences are strictly increasing per socket; a repeat is refused without any server-side memory beyond one integer.
- **I-4 — a socket cannot outlive its leader.** A term change closes it.
- **I-5 — refuse, never queue.** Over a cap or at the socket limit, the answer is a refusal with a code, not a wait.
- **I-6 — nothing existing changes.** The paged read, the batch append, their caps and both clients are untouched; `MEMBER_SOCKET_MAX=0` removes the service.

**Scenarios**

- **S1 — the ticket expires mid-socket.** At `exp` the member sends `expired` and closes; frames in flight are refused. The client mints a fresh ticket, re-opens from its last acked position and replays anything unacked. **I-2**.
- **S2 — leadership moves.** The member sends `moved`; the client re-resolves and re-opens against the new leader, replaying from the last ack. No frame is accepted after the term changed. **I-4**.
- **S3 — a frame is replayed by a proxy or a retry.** `seq` is not greater than the last accepted; refused. **I-3**.
- **S4 — the client floods.** Frames are charged the append caps; over them each frame is refused with its code while the socket stays open. Past the member's socket limit, a new socket is refused at open. **I-5**.
- **S5 — a slow reader on the down side.** Identical to the tail's: the write deadline closes the socket rather than buffering for it.
- **S6 — the app (option E) dies with browser sockets open.** The member sees the connections drop and frees the slots; browsers reconnect through the app, which re-opens member sockets. No member state is kept.

## 8. Cross-cutting considerations

- **Durability and recovery:** unchanged. A frame is an append; `sync` withholds the ack until confirmed, as the header does today. An unacked frame after a reconnect is the client's to replay, and replay is safe because the append path is already at-least-once with client-side event ids.
- **Replication and consistency:** unchanged. The socket writes through the same engine path; the feed is untouched and is NOT exposed (§3 D).
- **Compatibility:** purely additive. No route, cap, client call or default changes. `MEMBER_SOCKET_MAX=0` is the rollback, and a member without the service is invisible to a client that never dials it.
- **Security and tenancy:** the new surface is the per-frame MAC, and §6.2 is the whole of it. The browser question is answered by not letting a browser hold a ticket at all (§6.5). A new port needs the ingress and the chart to publish it deliberately, unlike the feed's port which must stay internal.
- **Operability:** `/status` carries sockets open, refused, frames accepted and refused by code. A member at its socket cap refuses opens while every existing route keeps working, which is the behaviour an operator should be able to see at a glance.
- **Performance and resources:** one connection and two goroutines per producer per namespace, against one request per append today. The saving is the per-request mint, MAC verify and replay-cache insert; the cost is a held connection, bounded by the cap. **The measurement that decides whether this is worth building is in §10 step 0.**

## 9. Test plan

- **Oracles:** `TestAFrameWithoutAValidMACIsRefused`; `TestASequenceThatDoesNotAdvanceIsRefused`; `TestNothingIsAcceptedAfterTheTicketExpires`; `TestATermChangeClosesTheSocket`; `TestACapRefusalDoesNotCloseTheSocket`; `TestSyncWithholdsTheAckUntilConfirmed`; `TestTheServiceIsAbsentWhenDisabled`; and the cross-half test RFC-0025 earned — the real client against the real service.
- **Drills:** a kind rig with a producer writing through a switchover, asserting no frame is accepted after the term changed and no acked position is lost.
- **Gate:** none; it is additive and not a phase exit.

## 10. Delivery

0. **Measure first.** A producer through the batch endpoint against the same producer through a prototype socket: rows/second, where the time goes, and what the member pays per row. If the difference is durability rather than transport, this RFC stops here and says so.
1. The proto, the frame authenticator and its oracles, behind `MEMBER_SOCKET_MAX=0`.
2. The service wired to the engine append and the tail's ship loop; the kind drill of §9.
3. The Go client (`client.Socket`), with reconnect and replay-from-last-ack.
4. The application terminating browser sockets (option E), which also closes RFC-0025 Q3.
5. A browser viewer and an agent client on it, if the measurement in step 0 says it is worth it for them.

## 11. Consequences

- A producer gets one connection instead of a request per row, and the member stops paying a mint and a replay-cache insert per append.
- statefs gains a second authorization model to keep correct. It is the same key and the same ticket, but "authorized per frame" is a sentence that now has to stay true in two places.
- The app becomes a data path for browser sockets. That is a deliberate exception and it must not creep into bulk.
- A new port to publish, secure and watch.
- The batch endpoint stays the right answer for bulk, and this RFC does not let anyone claim otherwise.

## 12. Open questions

- **Q1 (product).** Step 0 is a measurement. If it comes back "the difference is durability, not transport", is the socket still wanted for the shape of it — one connection, both directions — or does it stop there?
- **Q2 (engine).** gRPC (option A) or the WebSocket first proposed (option B)? The recommendation is A with E for browsers; B is defensible if we would rather own the framing than add a port.
- **Q3 (engine).** Does a read-only socket earn its place beside the SSE tail, or should a reader that does not write keep using the tail? The recommendation is that the tail stays the read path and the socket is for callers that do both.
- **Q4 (security).** The frame MAC reuses `MACKey(ticket)`. Is a distinct derivation for socket frames worth the extra label, so a captured frame MAC can never be replayed against the HTTP path? The recommendation is yes, with a `statefs-socket-mac-v1` label.
