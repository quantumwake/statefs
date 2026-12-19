# RFC-0043 — Multiplexed streams between the stream proxy and a member

- **Decision:** Draft 2026-12-19. Ruled on 2026-12-19: the transport (a gRPC bidirectional stream modelled on the replication feed), writes on the same protocol, discovery through the directory with a per-group stream mode, and a proxy service token that opens connections only (§1 "The direction", §4). Open: §12 Q1–Q12.
- **Build:** ⬜ not started.
- **Series:** cluster
- **Parent:** [RFC-0027](RFC-0027-stream-proxy.md) (the stream proxy this changes)
- **Depends on:** [RFC-0025](RFC-0025-live-tail-over-server-sent-events.md) (the live tail and its wire contract, unchanged); [RFC-0022](../engine/RFC-0022-member-request-caps.md) (refuse, never queue); [RFC-0004](RFC-0004-replica-feed-protocol.md) and [RFC-0006](RFC-0006-replicafeed-grpc-protocol.md) (the replication feed, whose gRPC patterns this reuses); [RFC-0035](RFC-0035-allowed-kinds.md) and [RFC-0036](RFC-0036-move-and-clone-a-namespace.md) (the write checks a forwarded append must pass); `pkg/ticket`.
- **Supersedes (when adopted):** RFC-0027 §6.3.1 (the upstream credential and its rotation across viewers), §6.3.3 step 2 (a backfill signed by the proxy), §6.3.5 cap edges 1 and 2, §6.3.6 for the proxy-to-member hop only, invariant I-6, scenario S3 and Q3. The rest of RFC-0027 stays.
- **Related:** [RFC-0026](RFC-0026-a-namespace-socket.md) (a namespace socket for clients; §6.6 says how the two relate; this RFC does not supersede it).
- **Verified against:** `main` at `c9edb8f`, read 2026-12-19: `node/cmd/statefs-member/events.go:45-74,80-94,134-174,207-288,340-418,442-456`; `node/cmd/statefs-member/ticketgate.go:63-117`; `node/cmd/statefs-member/state_routes.go:104-133,147-230,238-293`; `node/cmd/statefs-member/kinds.go:32,88-95`; `node/cmd/statefs-member/main.go:429-431,467-478,567`; `pkg/ticket/ticket.go:27-60,137-196,219-228`; `pkg/ticket/verifier.go:66-133`; `pkg/ticket/transport.go:17-37`; `proxy/pkg/upstream/upstream.go:41-64,89-98,138-160,163-176,182,216-245,509-570`; `proxy/pkg/listener/listener.go:242-278`; `proxy/cmd/statefs-proxy/main.go:1-40,313-335,381-396`; `replication/limits.go:44-139`; `replication/server.go:297-304,425-445,739-773`; `replication/replicafeedpb/replicafeed.proto`; `node/node.go:648-660,792-798`; `cluster/pkg/api/server.go:251,310-311,636,776-790,826`; `cluster/pkg/api/identity.go:258-262,3537-3540,4064-4067`; `SECURITY.md` "Deployment requirements".

## Summary

**Problem.** The stream proxy of RFC-0027 opens one live tail to a member for each namespace. It shares that tail between all its viewers of the namespace. To keep the tail open, it signs it with the ticket of one viewer, and it rotates to the ticket of another viewer before the first expires (`proxy/pkg/upstream/upstream.go:552-570`). So the member serves viewer B under viewer A's ticket. It charges A's caps, and it logs A's name. The member is not the authority for B. Also, the shared tail does not scale on the member: a member still runs one reader for each direct stream, and it holds at most 256 streams (`events.go:81`).

**Proposal.** Multiplexing, with the member as the only authority. Each proxy keeps a small pool of gRPC connections to each member, built like the replication feed. One connection carries many **subscriptions**, one for each viewer and namespace. Each subscription carries that viewer's own signed request, which the proxy forwards unchanged. The member verifies every subscription itself, charges it to that viewer's own caps, and ends it at that ticket's expiry. Inside the member, all subscriptions to one namespace share one tail reader. Appends travel on the same connection, each one the viewer's own signed request, checked by the member exactly as a direct write. A **proxy service token** authenticates the connection. It opens a connection and nothing more: it reads nothing and writes nothing.

**Cost.** A new authenticated gRPC port on the member, a member-side fan-out hub, a new token to issue and rotate, and client changes to follow what the directory publishes. A member failover is no longer hidden from viewers: they reconnect, with their own tickets, from their last position.

## 1. Context

**In plain words.** Today the proxy is a switchboard with one line to the member for each conversation. It keeps that line open with whichever caller's pass is still valid. The member sees one caller and believes that caller is the only one listening. This RFC changes the switchboard into a trunk. The proxy has a few trunks to each member. Each caller's own pass goes down the trunk with that caller's own request. The member checks every pass, and it can hang up one caller without touching the others.

A worked example. Ann and Bob both watch the namespace `orders`. Ann's ticket expires at 10:05; Bob's expires at 10:07.

- **Today (RFC-0027).** The proxy opens one tail to the member under Ann's ticket. At 10:04:30 it reopens the tail under Bob's ticket. From then on, the member serves Ann's rows under Bob's name, until Ann's own downstream stream ends. If Bob loses access at 10:03, the member does not know that Ann's rows ride on Bob's ticket.
- **With this RFC.** The proxy sends two subscriptions on one connection: one with Ann's signed request, one with Bob's. The member verifies each one. At 10:05 the member ends Ann's subscription only. Bob's subscription continues. Both subscriptions read from the one `orders` reader inside the member.

```mermaid
flowchart LR
  ann["Ann: own ticket"] --> proxy["stream proxy"]
  bob["Bob: own ticket"] --> proxy
  proxy -->|"one connection, two subscriptions, two tickets"| member["member: checks each ticket"]
  member --> hub["one reader for orders"]
```

**The problem.** There are two problems. They have the same fix.

1. **Authority.** RFC-0027 §6.3.1 lets the proxy keep an upstream open under any attached viewer's ticket. The code does that: `freshest` picks "the attached viewer's credential to continue under" from every viewer attached to the upstream (`upstream.go:552-570`), and the upstream key is `(member, namespace)` only (`upstream.go:182`), so viewers of different subjects share it. The member then verifies one ticket for many viewers. It charges one subject's `MEMBER_EVENTS_MAX_PER_IDENTITY` slot (`events.go:215`, `streamSlots.acquire` `:134-174`), and its audit log names one subject (`events.go:227-229`). The other viewers are verified only by the proxy.
2. **Scale.** Each direct stream on a member is its own goroutine and its own engine reader. `stream.run` calls `readBatch` for its own namespace and position on every round (`events.go:340-418`). 200 direct viewers of one namespace are 200 readers of the same rows. The member caps this at 256 streams, 32 for each namespace and 64 for each subject (`events.go:81-85`).

**The direction (decided 2026-12-19).**

- **Problem:** the proxy must not open or keep a member stream under one viewer's ticket for another viewer. **Decision:** multiplex. The member is the only authority. Every subscription carries its own viewer's ticket. The cross-viewer rotation is removed.
- **Problem:** which transport between proxy and member. **Decision:** a gRPC bidirectional stream, modelled on the replication feed (framing, flow control, keepalive, resume by position), with TLS added.
- **Problem:** writes may also go through the proxy. **Decision:** the protocol carries appends and their acks and refusals for each subscription. Each append is under that viewer's own write ticket and allowed kinds, and the member checks it exactly as a direct write. A slow reader never stalls writes or other subscriptions.
- **Problem:** clients must know where to connect, and an operator must be able to put members behind a proxy. **Decision:** the directory publishes proxy URLs if and only if the proxy is enabled. Member URLs can also be published. A control decides whether members accept direct client streams or run in multiplex mode only. Clients (Go, Python, CLI, consoles) follow what the directory publishes. The scope of the control is a recommendation (§6.5, Q4).
- **Problem:** anyone could otherwise open a multiplex connection to a member. **Decision:** a proxy service token, shared by proxies and members and distinct from the cluster token, authenticates the connection. It grants no data access. Issue, storage, rotation and leak are designed in §6.3.7.

**As found in code (2026-12-19, `c9edb8f`).**

- **The ticket.** `Payload` carries `Sub` (user name, display and audit), `User` (user id), `Tenant`, `Namespace`, `Verbs`, `Exp`, `Kinds` and `Group` (`pkg/ticket/ticket.go:27-60`). One ticket names one namespace. Tickets live 5 minutes by default (`cluster/pkg/api/identity.go:258-262`).
- **A signed request.** A client stamps four headers: `X-Statefs-Ticket`, `X-Statefs-TS`, `X-Statefs-Nonce` and `X-Statefs-MAC` (`ticket.go:219-222`; `transport.go:17-37`). The MAC is `HMAC(MACKey(ticket), method, path, sha256(body), ts, nonce)`, and the key is derived from the ticket's own signature (`ticket.go:163-196`). `VerifyRequest` checks the signature, the namespace and the verb, a ±30 s timestamp window, the MAC, and a replay cache keyed by the MAC (`verifier.go:66-133`). The replay cache belongs to one verifier, so to one member.
- **The member gate.** `allowWithTicket` verifies the request, refuses a ticket for another node group with 421 `wrong_group`, charges the read or write fair-share limiter by `User`, and narrows the browser origin to the ticket's tenant (`ticketgate.go:63-117`).
- **The member tail.** `eventsHandler` gates with `VerbRead`, takes a slot by `tk.User`, reads the first batch before the status line, ends at the ticket's `Exp`, and logs `X-Statefs-Via` beside `tk.Sub` (`events.go:207-288`). `stream.run` ends on `expired`, on `moved` (primary only), on a slow write, and on a read error (`:340-418`). A write misses the deadline only after the kernel send buffer fills, which `MEMBER_EVENTS_SNDBUF` bounds (`:65-71`, `:442-456`).
- **The member write.** `appendHandler` takes `X-Durability: sync` (`state_routes.go:104-133`). `prepareAppend` caps the body, checks the cordon (423), verifies the ticket with `VerbWrite` over the exact body, caps rows, and refuses kinds the ticket does not allow (`:147-230`; 403 `kind_not_allowed`, `kinds.go:88-95`). `writeAppendError` maps a frozen namespace to 423, budgets to 503, and a non-leader to 307 with the leader URL (`:238-293`). A namespace in the trash gets read tickets only (`identity.go:4064-4067`); a write ticket is refused at the directory.
- **Revocation today.** A member has no ticket revocation list. A grant revoked at the directory stops new tickets; "a token already minted lives to its TTL, the standing revocation lag" (`identity.go:3537-3540`). So the revocation latency of a direct stream is the rest of its ticket's life, at most 5 minutes.
- **The proxy today.** The listener verifies the viewer's ticket for `VerbRead`, narrows the origin, takes a slot by `tk.User`, and builds `Credential{Raw, Exp, Subject: tk.User}` (`listener.go:242-278`). The upstream manager keys upstreams by `(member, namespace)` (`upstream.go:182`), rotates to `freshest` (`:552-570`), and signs backfills and tails with the held credential (`:41-64`). The resolver asks the directory for the route with the viewer's ticket and caches the answer by namespace for 5 minutes (`main.go:313-335`, `:381-396`).
- **The replication feed.** A gRPC service with a handshake, a server stream of `FeedEntry`, and a client stream of marks (`replicafeed.proto`). Every entry carries the term (fencing); a stale term is `FailedPrecondition` (`server.go:297-304`); resume is by position (`SubscribeRequest.from`, `server.go:425-445`). `replication/limits.go` holds the shared options: 16 MiB message bounds, keepalive 10 s with a 5 s timeout and a 5 s server floor (`:44-139`). The feed port has no authentication and no TLS (`node/node.go:648`; `SECURITY.md`, "Deployment requirements"). This RFC copies the feed's shape, not its trust model.
- **The member's HTTP server** is plain HTTP/1.1 (`main.go:467-478`). It does not serve HTTP/2.
- **The route answer.** `GET /api/v1/cluster/route/{id}` (`server.go:251`) answers the owning node's `base_url` and the primary's public view: `instance_id`, `base_url`, `control_url`, `role`, `status` (`RouteMember`, `:776-790`; `routeAnswer`, `:826`). It publishes nothing about a proxy.

**Already decided.**

- RFC-0022 D-M1…D-M6: refuse, never queue, with a categorical code.
- RFC-0025 I-1, I-2, I-5: no gap and no duplicate; no byte after the ticket's `exp`; a slow reader is dropped.
- RFC-0027 I-1, I-3, I-4, I-5, I-7 stay: no stream wider than direct; refuse or drop; exact resume; direct stays available; the reader never waits on a viewer.
- RFC-0009 §5 and RFC-0018 §2: the directory is never a data hop.
- Paged reads, writes and batch writes stay untouched. The SSE tail and any socket are additive paths.

**Vocabulary.**

- **multiplex connection** — one authenticated gRPC connection from a proxy replica to a member. It carries many subscriptions.
- **subscription** — one logical channel on a multiplex connection: one viewer, one namespace, one subject. It has an id that the proxy picks and that means nothing outside its connection.
- **signed open** — the viewer's own signed request (method, path, the four ticket headers, and the body hash), forwarded by the proxy unchanged. The member verifies it as if the viewer had sent it directly.
- **namespace hub** — the member-side reader for one namespace. It reads each batch once and hands it to every live subscription of that namespace.
- **proxy service token** — the credential that authenticates a multiplex connection. It grants no data access.
- **stream mode** — a node group's setting: `direct`, `both`, or `multiplex`. It says whether the group's members accept direct client streams.
- **borrowed ticket** — a ticket used for a request or stream that serves anyone other than the viewer who presented it. This RFC forbids it.

## 2. Goals and non-goals

**Goals**

- G1. Every subscription is authorized by its own viewer's ticket, at the member. Checkable: for every subscription, the member's log names the viewer's own `Sub` and `User`, and the per-identity count charges that `User`.
- G2. Many viewers cost few connections and one reader for each namespace on a member. Checkable in the §9 drill: member readers equal the watched namespaces on that member, and multiplex connections equal proxy replicas × pool size.
- G3. A slow viewer is dropped alone. It never stalls the namespace hub, other subscriptions, or writes.
- G4. Appends through the proxy get the exact answers a direct write gets: the same codes, the same kinds check, the same group check, the same durability.
- G5. A subscription ends at its own ticket's `exp`, and a revocation (when a source exists) ends only the subscriptions under that ticket or subject.
- G6. Direct SSE and direct writes stay unchanged on the wire. A group in `direct` mode behaves exactly as today.
- G7. Clients find the proxy and the group's stream mode in the directory's route answer.

**Non-goals**

- **A new authorization model.** No ticket field, verb or grant changes. A ticket still names one namespace.
- **Cross-namespace downstream connections.** A viewer still opens one downstream stream for each namespace at the proxy. Multiplexing is on the proxy-to-member hop only (§6.6).
- **A browser socket.** RFC-0026 §6.5 stays: a browser does not hold a ticket on a raw socket.
- **Exposing the replication feed.** The feed port stays internal and unauthenticated; the multiplex port is a separate, authenticated service (§3 "Prior art").
- **Changing paged reads.** The late-joiner backfill moves into the member (§6.3.3). The paged read route is not changed.
- **A member-side revocation feed.** The hook is designed (§6.3.2); the source is future work (§13, Q7).

## 3. Options considered

The ruling fixes the transport. The options stay here so that the reasons are on record.

### Option A — HTTP/2 streams: one SSE request for each viewer over a shared connection

The proxy opens one HTTP/2 connection to each member and sends one ordinary `GET .../events` request for each viewer, with that viewer's own signed headers. HTTP/2 multiplexes the requests.

- **For:** the wire contract is the existing one. Each request is verified by the existing gate. HTTP/2 has flow control for each stream, so one slow stream does not block the others. No new protocol.
- **Against:** the member still runs one handler, one goroutine and one reader for each viewer, because each request is a separate stream (`events.go:340-418`). Fan-out in the member needs a dedup layer behind the handler anyway. The member serves HTTP/1.1 only today (`main.go:467-478`), so it needs h2c or TLS. Writes are ordinary POSTs, so this option adds nothing for writes. Each subscription costs an HTTP/2 stream with its own headers.
- **Cost:** small on the protocol; the member-side cost does not change unless the hub of §6.3.3 is built behind it.

### Option B — a framed multiplex protocol over one WebSocket for each connection

The proxy opens one WebSocket (or one full-duplex HTTP/2 stream) to the member. Frames carry `subscribe`, `unsubscribe`, `rows`, `end`, `append` and `ack`, each with a subscription id.

- **For:** one port, the existing HTTP listener. The member sees subscriptions, not connections, so the hub of §6.3.3 fits naturally.
- **Against:** framing, heartbeats, flow control, message limits and reconnect are ours to write and to keep. The module has no WebSocket library today. One WebSocket is one TCP flow with no flow control for each subscription. RFC-0026 §3 records the same cost ("ours to write").
- **Cost:** medium, and most of it is code that we own forever.

### Option C — a gRPC bidirectional stream, modelled on the replication feed (ruled)

A new gRPC service on a new member port with TLS and the proxy service token. Each multiplex connection carries two bidirectional RPCs: one for tails, one for appends (§6.3). The frames are typed in protobuf with a subscription id. Keepalive, message limits and resume by position come from `replication/limits.go` and the feed's patterns.

- **For:** the transport, framing, keepalive and flow control already run between members (`replication/limits.go:44-139`). A typed contract for both ends. Two RPCs on one connection give reads and writes separate HTTP/2 flow-control windows, so acks never wait behind rows. grpc-go is already a dependency of the member (`node/node.go:648`).
- **Against:** a new port to secure. The feed has no auth and no TLS, so these parts are new work, not reuse. Not reachable from a browser (not needed: the proxy is the client).
- **Cost:** medium. A proto, a member service, the hub, the token, TLS, and chart work.

### Option D — keep RFC-0027's rotation across viewers — rejected

**Why not:** it is the problem. A member stream runs under one viewer's ticket for other viewers. The member cannot end one viewer's access without ending everyone's, and the audit log names the wrong subject.

### Option E — rotate only within one subject — rejected as the end state

Key upstreams by `(member, namespace, subject)` and share a tail only between viewers of the same subject.

- **For:** no ticket is used for another subject. A small change to `proxy/pkg/upstream`.
- **Against:** no scale for many distinct viewers. 200 people watching one namespace are still 200 member streams and 200 readers. **Rejected** as the design; **kept** as the interim state of delivery step 1 (§10), so the code never borrows a ticket while the multiplex is built.

### Option F — raise the member's caps — rejected

RFC-0027 §3 Option B already rejected it: it changes the ceiling, not the cost per viewer.

### Comparison

| | A: HTTP/2 SSE | B: framed WebSocket | C: gRPC bidirectional (ruled) |
|---|---|---|---|
| Member cost for each viewer | a handler, a goroutine and a reader, unless dedup is added | a subscription record and a bounded queue | a subscription record and a bounded queue |
| Authority for each subscription | the existing gate, for each request | the signed open in the subscribe frame | the signed open in the subscribe frame |
| Slow viewer | its own HTTP/2 stream window | the member's queue drop rule; one TCP flow | the member's queue drop rule; reads and writes on separate HTTP/2 windows |
| Resume | `Last-Event-ID`, unchanged | `from` in subscribe | `from` in subscribe, as the feed's `SubscribeRequest.from` |
| Revocation latency | the ticket's life | the ticket's life, or a hook | the ticket's life, or a hook |
| Observability | per request, as today | per frame, ours to add | per frame, plus gRPC's own interceptors |
| Writes | ordinary POSTs; no change | append frames | an append RPC, separate window |
| Code we own | little | framing, keepalive, flow control | the service and the hub; transport reused |
| Direct clients | unchanged | unchanged | unchanged |

### Prior art

- **etcd watch.** `rpc Watch(stream WatchRequest) returns (stream WatchResponse)` carries many watches on one stream, each with a `watch_id`, created and cancelled by frames. etcd authorizes the stream's user and checks the key range when it creates a watch. Here each subscription carries its own ticket, because one proxy connection serves many users.
- **HTTP/2 (RFC 9113).** Flow control for each stream and for the connection. Option A relies on it; option C uses it for the read and the write RPC.
- **Kafka fetch sessions.** One connection fetches many partitions; ACLs are checked for each topic. The same split: the connection is authenticated, each resource is authorized.
- **Our replication feed.** A handshake, a stream with a term on every entry, resume by position, keepalive, bounded messages. This RFC copies those patterns. It does not copy the feed's open port.

## 4. Decision

**Option C, with writes, directory discovery and a proxy service token.** Ruled 2026-12-19 (§1 "The direction"). In detail:

1. A proxy keeps a small pool of TLS gRPC connections to each member. Each connection carries a `Tail` RPC and an `Append` RPC.
2. Each subscription carries the viewer's own signed request, forwarded unchanged. The member verifies it and charges the viewer. The proxy holds no ticket for later use and signs nothing on a member.
3. Inside the member, one namespace hub serves all subscriptions of a namespace.
4. The directory publishes proxy URLs when the proxy is enabled, and each group's stream mode. A group in `multiplex` mode refuses direct client streams with a clear code.
5. A proxy service token authenticates a connection. It grants no data access.

The recommendation for each open part is in §12. No decision ID is registered yet; see §10 and the registration note in the change that adds this RFC.

## 5. Rationale

**The member is the only place that can say no to one viewer.** A shared upstream needs one credential for many viewers, so a member that serves it cannot tell the viewers apart. It cannot charge them, log them, or end one of them. Multiplexing keeps the connection shared and makes the authority individual again. The connection becomes a carrier; the subscription becomes the unit the member checks.

**Forwarding the signed request makes the proxy a carrier, not a signer.** A viewer's request already holds everything the member checks: the ticket, the timestamp, the nonce, and the MAC over method, path and body. If the proxy forwards these bytes unchanged, the member runs the same `VerifyRequest` it runs on a direct request. The proxy needs no `MACKey`, makes no signature, and holds no ticket after the subscription opens. RFC-0027 needed the proxy to sign because the shared upstream had to outlive any one viewer. A subscription does not outlive its viewer, so the need goes away.

**Fan-out belongs where the rows are.** In RFC-0027, fan-out lived in the proxy because the member saw one stream. When the member sees every subscription, it can read each batch once and hand the same bytes to every subscription. The cost of one more viewer is a small record and a queue slot, not a reader. That is the change that makes the caps meaningful at 10,000 viewers.

**Why the feed's transport.** The proxy-to-member hop has the same needs as follower-to-leader: a long-lived stream, positions, heartbeats, dead-host detection, bounded messages. The feed has those, tested (`replication/limits.go`). What the feed does not have is authentication; §6.3.7 adds it.

**Why the proxy token grants nothing.** If the token could read, a leak of the token would be a leak of every tenant. Because every subscription and every append still needs a viewer's valid signed request, the token only decides who may open a connection. A leaked token gives connection slots, not data.

**What would change the answer.**

- If the drill shows the member CPU limited by ticket verification for each subscription, not by readers, then verification cost (Ed25519 and HMAC for each subscribe) is the bottleneck, and a verified-ticket cache keyed by the ticket signature becomes necessary (Q10).
- If a revocation source with latency below the ticket life is required, the hook of §6.3.2 needs a source, and that is a separate design (Q7).
- If proxies must run outside the cluster, the mux port must cross a public network, and TLS with a public certificate becomes required, not recommended (Q5).

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** Viewers and writers talk to a proxy. The proxy carries each one's own request to the member on a few shared connections. The member checks each request and reads each namespace once.

```mermaid
flowchart TB
  people["viewers and writers, each with own ticket"] --> proxy["stream proxy: carries, never signs"]
  proxy -->|"few connections, many subscriptions"| member["member: checks every ticket, one reader per namespace"]
```

**C1 — context.** Omits: replication between members, the query service, consoles.

```mermaid
flowchart TB
  client["client: Go, Python, CLI, console"]
  dir["directory: route answer with proxy URLs and stream mode"]
  proxy["stream proxy"]
  member["member"]
  client -->|"route"| dir
  client -->|"SSE tail or POST, own signed request"| proxy
  client -->|"direct, when the group mode allows"| member
  proxy -->|"route, for the viewer"| dir
  proxy -->|"gRPC: proxy token on the connection, viewer request on each frame"| member
```

**C2 — containers.** Omits: metrics, the engine's internals.

```mermaid
flowchart TB
  client["client [changed: follows route answer]"]
  dir["directory [changed: publishes proxy URLs and stream mode]"]
  proxy["statefs-proxy [changed: multiplex client, no signing]"]
  muxsvc["member: multiplex service on its own port [new]"]
  sse["member: SSE route [wire unchanged, refused in multiplex mode]"]
  post["member: POST append [unchanged]"]
  hub["member: namespace hubs [new]"]
  eng[("engine")]
  secret[("Kubernetes Secret: proxy service token")]
  client --> dir
  client --> proxy
  client --> sse
  client --> post
  proxy --> muxsvc
  muxsvc --> hub
  muxsvc -->|"append: same checks as POST"| eng
  hub --> eng
  sse --> eng
  secret -.-> proxy
  secret -.-> muxsvc
```

**C3 — components inside the member's multiplex service.** Omits: TLS setup, metrics.

```mermaid
flowchart TB
  conn["connection: TLS, proxy token check, Hello"] --> tailrpc["Tail RPC reader"]
  conn --> apprpc["Append RPC reader"]
  tailrpc --> gate["subscription gate: verify signed open, group, origin, fair share, mode"]
  gate --> caps["subscription caps: member, namespace, identity, connection"]
  caps --> hubs["namespace hub registry"]
  hubs --> catchup["catch-up reader: a subscription behind the hub window"]
  hubs --> queue["subscription queue: bounded"]
  catchup --> queue
  queue --> writer["connection writer: round robin, write deadline"]
  apprpc --> wgate["append gate: verify signed request, same subject and namespace as the subscription"]
  wgate --> prep["prepareAppend logic: cordon, caps, kinds"]
  prep --> appendpath["append path: door, durability"]
  appendpath --> ackwriter["ack writer"]
```

**C4 — one subscription: open, live, end.**

```mermaid
sequenceDiagram
  participant V as viewer
  participant P as proxy
  participant M as member mux service
  participant H as namespace hub
  V->>P: GET /api/v1/state/ns/events (ticket, ts, nonce, MAC, Last-Event-ID)
  P->>P: verify (early refusal only), take proxy slot
  P->>M: Subscribe{sub_id, ns, from, signed open, origin}
  M->>M: VerifyRequest on the forwarded open, group, fair share, caps by User
  alt refused
    M-->>P: Refused{sub_id, status, code}
    P-->>V: the same status and code
  else accepted
    M->>H: attach(sub_id, from)
    M-->>P: Subscribed{sub_id, exp, term}
    P-->>V: 200 text/event-stream
    loop live
      H-->>M: shared batch
      M-->>P: Rows{sub_id, next, body}
      P-->>V: event rows, id next
    end
    alt ticket exp
      M-->>P: End{sub_id, expired}
    else queue full
      M-->>P: End{sub_id, slow, at}
    else viewer left
      P->>M: Unsubscribe{sub_id}
    end
    P-->>V: the same end event, close
  end
```

Nothing below C4 changes the engine.

### 6.2 Data and formats

**Downstream wire.** Unchanged. A viewer at the proxy gets the RFC-0025 §6.2 SSE contract; a writer gets the member's POST contract. The proxy maps every member answer to the same status and `code` the member would give on HTTP.

**Proto.** New package `statefs.mux.v1`, beside `replication/replicafeedpb` and never shared with it. Field names are final only after review (Q12).

```proto
service Multiplex {
  rpc Hello (HelloRequest) returns (HelloResponse);
  rpc Tail (stream TailClientFrame) returns (stream TailServerFrame);
  rpc Append (stream AppendClientFrame) returns (stream AppendServerFrame);
}

message HelloRequest  { string proxy_replica = 1; uint32 protocol = 2; }
message HelloResponse { string member = 1; string group = 2; uint64 term = 3;
                        string stream_mode = 4; Limits limits = 5; }

// The viewer's request, forwarded byte for byte.
message SignedRequest {
  string method = 1; string path = 2;
  string ticket = 3; string ts = 4; string nonce = 5; string mac = 6;
  bytes  body   = 7;               // empty for a tail
  string origin = 8;               // the viewer's Origin header, if any
}

message TailClientFrame {
  oneof kind {
    Subscribe   subscribe   = 1;   // {sub_id, namespace, from, batch, SignedRequest open}
    Unsubscribe unsubscribe = 2;   // {sub_id}
  }
}
message TailServerFrame {
  uint64 term = 1;                 // as FeedEntry.term
  oneof kind {
    Subscribed subscribed = 2;     // {sub_id, exp}
    Refused    refused    = 3;     // {sub_id, status, code, message, retry_after}
    Rows       rows       = 4;     // {sub_id, next, body}: body is the SSE data bytes
    Head       head       = 5;     // {sub_id, head}
    End        end        = 6;     // {sub_id, reason, at, head, code, message}
  }
}

message AppendClientFrame { uint64 sub_id = 1; uint64 seq = 2; SignedRequest request = 3; }
message AppendServerFrame {
  uint64 sub_id = 1; uint64 seq = 2;
  oneof kind {
    Ack     ack     = 3;           // {status, body}: the member's 200 or 202 body
    Refused refused = 4;           // {status, code, message, retry_after, location}
  }
}
```

- `Rows.body` is the exact JSON that the SSE `data:` line carries today (`{"offset":…,"records":…}`, `events.go:309`). The hub marshals a batch once and every subscription that is at that batch's start shares the bytes. The proxy writes them into the SSE frame unchanged.
- `End.reason` is one of `expired`, `moved`, `slow`, `error`, `revoked`, `unsubscribed`, `draining`. `expired`, `moved` and `error` map to the RFC-0025 events of the same name. The others end the downstream stream with no event, and the viewer reconnects from its last id, as after a dropped connection today.
- Message bounds: `replication.MaxMessageBytes` (16 MiB) on both ends, through the same option helpers (`replication/limits.go:74-139`). One append body is at most `APPEND_MAX_BYTES` (8 MiB), so it fits.

### 6.3 Ports and contracts (normative)

#### 6.3.1 The connection

1. A member MUST serve the multiplex service on its own port (`MEMBER_MUX_PORT`; 0 = off, the default and the rollback). It MUST NOT be the feed port and MUST NOT be published by the group ingress.
2. The connection MUST use TLS. A plaintext connection MAY be allowed only under an explicit development switch, as the open data plane is today.
3. Every RPC MUST carry the proxy service token in gRPC metadata (`authorization: Bearer <token>`). The member MUST check it before it reads any frame, in constant time, against its set of valid tokens (§6.3.7). A missing or wrong token MUST end the RPC with `Unauthenticated`.
4. `Hello` comes first on a connection. It answers the member, group, term, stream mode and limits. A proxy MUST NOT send `Subscribe` on a connection whose `Hello` failed.
5. Keepalive, message bounds and dead-host detection MUST use `replication.DialOptions`, `KeepaliveClientParams`, `KeepaliveServerParams` and `KeepaliveEnforcement` (`replication/limits.go:74-139`), or a copy kept in step with them by a test.
6. A proxy SHOULD keep 1 connection to each member and MAY keep up to `PROXY_MUX_POOL` (default 2). A new connection opens only when an existing one is at its subscription cap.
7. Each server frame carries the member's term, as `FeedEntry.term` does. A change of term tells the proxy to re-resolve for new subscriptions. It is not authority: the member's own checks decide.

#### 6.3.2 A subscription's authority and its end

1. A `Subscribe` MUST carry the viewer's signed request (`SignedRequest`) for `GET /api/v1/state/{namespace}/events`, exactly as the viewer sent it to the proxy. The proxy MUST NOT change any byte of it and MUST NOT compute any MAC.
2. The member MUST verify the open with the same verifier and the same rules as a direct request: `VerifyRequest` for the namespace and `read` (`verifier.go:66-108`), the group check (421 `wrong_group`), the read fair share keyed by `User`, and the origin narrowing by tenant (`ticketgate.go:63-117`). A shared function MUST serve both paths, so that the two cannot drift (the reason `ticketGate` exists, `ticketgate.go:1-15`).
3. The member's replay cache sees the forwarded MAC once. A proxy MUST NOT send the same signed request twice, to any member, on any connection. A retry is a new request from the viewer.
4. The member MUST charge the subscription to the verified `User`: the member-wide, namespace and identity caps of §6.3.5. The member's log line for the subscription MUST name `Sub`, `User`, `Tenant`, the namespace, the subscription id and the proxy replica from `Hello`.
5. A subscription MUST end at its own ticket's `Exp` with `End{expired}`, and no frame for it may follow. Other subscriptions on the connection are not affected.
6. The member MUST keep a revocation hook: `endWhere(predicate)` on the subscription registry, which ends every subscription that matches (by `User`, by `User` and namespace, or by ticket signature) with `End{revoked}`, and only those. Expiry uses the same hook. Until a revocation source exists (Q7), the revocation latency is the ticket's remaining life, the same as a direct stream (`identity.go:3537-3540`).
7. A `Subscribe` for a subscription id already open on the connection MUST be refused. Ids are not reused on a connection.
8. In `multiplex` mode (§6.5), the member MUST accept subscriptions; in `direct` mode it MUST refuse them with `Refused{421, "multiplex_off"}`.

#### 6.3.3 The namespace hub (the member's fan-out)

1. The member keeps at most one hub for each namespace with at least one live subscription. The hub runs the read loop that `stream.run` runs today (`events.go:340-418`): poll, read one batch from its position, charge it to `AcquireReadBytes`, and hand it on. It ends when its last subscription ends.
2. The hub keeps a window of its last `MEMBER_MUX_WINDOW` batches, by reference. A batch is charged to the read budget once, and the charge is released when the batch leaves the window and no subscription queue still holds it (reference count).
3. A subscription is in one of two states:
   - **live** — its position is inside the window or at the hub's head. It gets the window's batches from its position, then each new batch. A batch that starts before its position is trimmed for it alone (one re-marshal, at join only).
   - **catching up** — its position is behind the window. It gets its own reader that reads from its position, charged to the same budget, until it reaches the window, then it becomes live. The rows that arrive meanwhile are not lost: the subscription is attached to the hub first, and its cursor removes duplicates by position. This is the rule that `proxy/pkg/upstream` already implements for its late joiners (`upstream.go:11-21`); the code moves into the member.
4. Catch-up readers are capped member-wide (`MEMBER_MUX_CATCHUP_MAX`). Past the cap, a new subscription that needs a catch-up is refused with `Refused{503, "catchup_cap", retry_after}`. It is not queued.
5. `moved` keeps its rule: only a primary says `moved`, with the head (`events.go:356-376`). A hub on a primary whose head is below a subscription's position ends that subscription with `End{moved, head}`. A follower says its head in `Head` frames.
6. The `head` heartbeat for each subscription keeps the RFC-0025 cadence (`MEMBER_EVENTS_HEARTBEAT`). The member MAY send one `Head` for each namespace and let the proxy copy it to that namespace's subscriptions on the connection (Q11).

#### 6.3.4 Back-pressure

1. **The hub never waits on a subscription.** It puts a batch into each subscription queue without blocking. A full queue (`MEMBER_MUX_SUB_BUFFER` frames) ends that subscription with `End{slow, at}`. This is RFC-0025 I-5 and RFC-0027 I-7, inside the member.
2. **The connection writer serves queues in turn** (round robin), one frame at a time. A gRPC `Send` that does not return within `MEMBER_EVENTS_WRITE_TIMEOUT` ends the whole connection: the proxy has stopped reading. The member does not hold rows for a proxy that does not read.
3. **The proxy never waits on a viewer.** It reads every frame from the connection at once and puts it into the viewer's bounded buffer. A full buffer ends that viewer and sends `Unsubscribe`. So one slow viewer cannot fill the connection's HTTP/2 window.
4. **Writes do not wait on reads.** Appends and acks use the `Append` RPC, which has its own HTTP/2 flow-control window. A slow proxy reader stalls the `Tail` RPC at worst, never the acks.
5. **Appends are refused, not queued.** At most `MEMBER_MUX_APPEND_INFLIGHT` appends may be in flight for one subscription. One more is refused with `Refused{503, "append_inflight", retry_after}`. The engine's own budgets answer as on HTTP (`over_write_budget`, `index_open_busy`, `state_routes.go:252-272`).

#### 6.3.5 Caps, re-sized for subscriptions

The direct-stream caps stay as they are, for direct streams only (`MEMBER_EVENTS_MAX_STREAMS` and its siblings, `main.go:429-431`). Subscriptions have their own counters, because their cost is different: a record, a cursor, an id and a queue of frame references, not a goroutine, a reader and a socket.

| Knob | Counts | Refusal | Starting value (to be set by the §9 drill, not measured) |
|---|---|---|---|
| `MEMBER_MUX_MAX_CONNECTIONS` | multiplex connections | `ResourceExhausted` on the RPC | 64 |
| `MEMBER_MUX_MAX_SUBSCRIPTIONS` | subscriptions, member-wide | `Refused{503, "subscription_cap"}` | 16384 |
| `MEMBER_MUX_MAX_PER_NAMESPACE` | subscriptions of one namespace | `Refused{503, "subscription_cap"}` | 4096 |
| `MEMBER_MUX_MAX_PER_IDENTITY` | subscriptions of one `User` | `Refused{503, "subscription_cap"}` | 256 |
| `MEMBER_MUX_MAX_PER_CONNECTION` | subscriptions on one connection | `Refused{503, "connection_full"}` (the proxy opens another) | 8192 |
| `MEMBER_MUX_CATCHUP_MAX` | catch-up readers | `Refused{503, "catchup_cap"}` | 32 |
| `MEMBER_MUX_WINDOW` | batches each hub keeps | — | 4 |
| `MEMBER_MUX_SUB_BUFFER` | frames a subscription may queue | `End{slow}` | 4 |
| `MEMBER_MUX_APPEND_INFLIGHT` | appends in flight for each subscription | `Refused{503, "append_inflight"}` | 4 |

**What bounds the memory.** Every live subscription is within the window of its hub, and the window holds `MEMBER_MUX_WINDOW` batches. A batch is shared by reference. So the batch memory of one namespace is at most `(MEMBER_MUX_WINDOW + MEMBER_MUX_SUB_BUFFER) × batch bytes`, however many subscriptions read it, plus one batch for each catch-up reader. All of it is charged to the read budget, as today (RFC-0025 I-4). Each subscription adds a fixed record. The drill measures that record; this RFC does not assert its size.

The per-identity cap counts subscriptions of one `User` across all connections. It is not combined with the direct-stream count (Q6).

#### 6.3.6 Appends

1. An `AppendClientFrame` MUST carry the writer's own signed request for `POST /api/v1/state/{namespace}`, with the full body, unchanged. The proxy MUST NOT compute a MAC.
2. The member MUST run the same checks as the HTTP append, through the same functions: body caps, the cordon (423), `VerifyRequest` with `write` over the exact body, the group (421 `wrong_group`), the write fair share, the origin narrowing, row caps, and the allowed kinds (403 `kind_not_allowed`) (`state_routes.go:147-230`). `X-Durability: sync` travels as a header of the signed request and is honoured the same way (`:113`). The trash needs no new check: the directory gives a trashed namespace read tickets only (`identity.go:4064-4067`).
3. The verified `User` and namespace of each append MUST equal those of its subscription. An append under another subject or namespace is refused with `Refused{403, "subscription_mismatch"}`. One subscription never mixes identities. A fresh ticket of the same `User` and namespace is accepted, so a long-lived writer can renew without a new subscription.
4. Appends of one subscription are applied in `seq` order, one at a time. Appends of different subscriptions run in parallel, bounded by a member-wide worker cap.
5. A non-leader answers `Refused{307, location: leader URL}`, as `writeAppendError` does (`:273-292`). The proxy MUST NOT resend the request to the leader: the signed request is spent. It answers the client with the same refusal, re-resolves, and the client re-signs and resends.
6. A subscription opened only to write is allowed. Its open is the first append's signed request (with `Subscribe.from` unset), so it needs no read verb.

#### 6.3.7 The proxy service token

1. **What it is.** A random secret of at least 32 bytes, encoded as text. It is not the cluster token, and nothing else accepts it. It authenticates a multiplex connection, and nothing more.
2. **What it grants.** Permission to open a multiplex connection and to send frames. It MUST NOT make any subscription or append valid. Every subscription and every append needs its own viewer's signed request (§6.3.2, §6.3.6).
3. **Issue.** The umbrella chart (`deploy/charts/statefs`) makes one Kubernetes Secret with `randAlphaNum 48` on first install and keeps it across upgrades with `lookup`, as `statefs-directory/templates/secrets.yaml` does. The group chart and the proxy chart reference it by name (`proxyTokenSecret.name`), as `clusterTokenSecret.name` works today. An operator MAY supply an existing Secret instead.
4. **Storage.** Proxies mount the token (`PROXY_MUX_TOKEN`). Members SHOULD hold only its SHA-256 (`MEMBER_MUX_TOKEN_SHA256`), so a member's environment does not hold a token that can open connections to other members.
5. **Rotation.** The Secret holds two keys, `current` and `next`. Members accept both (§6.3.1 rule 3). Proxies present `current`. To rotate: write the new value as `next`; roll the members; switch proxies to present `next`, and roll them; move `next` to `current` and remove the old value; roll the members again. At every step, every proxy presents a token that every member accepts.
6. **If it leaks.** The holder can open multiplex connections to any member that it can reach on the mux port. It cannot read or write a row without a viewer's valid signed request. The remaining risks:
   - **Connection-level denial of service.** The holder can take connection and subscription slots. `MEMBER_MUX_MAX_CONNECTIONS` and the subscription caps bound it, and each refused subscribe costs a signature check. Mitigation: a NetworkPolicy that lets only proxy pods reach the mux port (the same rule `SECURITY.md` gives for the feed port), and rotation.
   - **Replay of captured requests.** A captured signed open or append can be sent again only inside the ±30 s timestamp window (`verifier.go:81-90`), and the member's replay cache refuses the same MAC a second time within that window (`:103-133`). A different member has its own replay cache, so a capture can be accepted once on each member inside 30 s. This risk exists today for direct requests. It does not grow with the token.
   - **A captured raw ticket** is a bearer capability for one namespace and its verbs, until its `exp` (at most 5 minutes). The token does not change this; TLS on the mux port (§6.3.1 rule 2) keeps tickets off the wire in clear.

#### 6.3.8 The proxy's duties

1. The proxy MUST NOT use a ticket for any request that serves another viewer. It MUST NOT keep a ticket after its subscription ends. Static check: no package under `proxy/` calls `ticket.MACKey`, `ticket.ComputeMAC` or `ticket.SignRequest`, except the route lookup of rule 4.
2. The proxy SHOULD verify a viewer's request before it forwards it (`listener.go:242`), as an early refusal that keeps garbage off the member. Its verdict grants nothing. Its replay cache is its own and does not conflict with the member's.
3. Every log line and metric label about a subscription names the viewer's own `Sub` and `User`. The proxy has no subject of its own.
4. The route lookup stays the viewer's own directory request, made with that viewer's ticket, for that viewer's namespace (`main.go:313-335`). It returns an address, never rows. The cached address MAY serve other viewers of the namespace, because the member checks each of them. Removing this last signature is Q8.

### 6.4 State and concurrency

- **Member, for each connection:** one goroutine reads the `Tail` RPC, one reads the `Append` RPC, one writer serves the subscription queues. The subscription registry is keyed by `(connection, sub_id)`.
- **Member, for each namespace hub:** one goroutine reads the engine. It holds the hub lock only to update the window and to put references into queues. It never holds a lock across a `Send`.
- **Lock order:** hub registry → hub → subscription. The connection writer takes only the subscription lock, to pop its queue. This is the order `proxy/pkg/upstream` uses (`u` before `v`, `upstream.go:592-596`).
- **Proxy, for each member:** a pool of connections; for each viewer, one goroutine owns its HTTP response and its bounded buffer, as today.
- **Cancellation:** the end of a viewer's HTTP request sends `Unsubscribe`. The end of a connection ends every subscription on it on both sides, and each viewer reconnects from its cursor.

### 6.5 Discovery and the stream mode

**The control is set for each node group.** Recommended over cluster-wide and over per-tenant (Q4):

- A group's members share one listener configuration, and the route answer already names the group's members. So the group is the unit that both enforces and publishes.
- A rollout can move one group at a time.
- Per tenant would need a check on every ticket's tenant and a client setting for each tenant, on members that serve many tenants. Per cluster cannot be rolled out gradually.

**The modes.**

| Mode | Direct SSE on members | Multiplex subscriptions | Clients stream to |
|---|---|---|---|
| `direct` (default; today) | accepted | refused (`multiplex_off`) | the member |
| `both` | accepted | accepted | the proxy if one is published, else the member |
| `multiplex` | refused: 421 `multiplex_only`, before the first byte | accepted | the proxy |

- The mode covers long-lived client streams only: the SSE tail today, and the RFC-0026 socket if it is built. Paged reads and POST writes stay direct in every mode, because they hold no connection.
- The source of truth is the group chart value `streams.mode`, set on the members as `MEMBER_STREAMS_MODE`. Each member reports it in its heartbeat. The directory publishes the mode that the group's members report. If members disagree during a rollout, the directory publishes the least strict mode, and each member enforces its own.
- **Proxy URLs.** The directory publishes `proxy_urls` if and only if the proxy is enabled in its configuration (`DIRECTORY_PROXY_URLS`, set by the chart when `proxy.enabled`). The URLs are the proxy's Service or ingress addresses, not each replica. In-cluster callers get the in-cluster URL, as `control_url` works for members.
- **The route answer** (`routeAnswer`, `server.go:826`) gains a `streams` object: `{"mode": "both", "proxy_urls": [...], "in_cluster_proxy_urls": [...]}`. An answer with no `streams` object is a directory from before this RFC, and clients stream direct.
- **Clients.** The Go client (`client.Client.Events`), the Python client, the CLI and the consoles choose the stream URL from `streams`. On 421 `multiplex_only` from a member, a client re-resolves once and follows the proxy URL. It does not loop.

### 6.6 Relation to RFC-0026 and RFC-0027

- **RFC-0027.** The proxy stays: its downstream wire, its listener, its caps, its early verification, its drain. The sections in the header's "Supersedes" line change: the proxy no longer holds an upstream credential, no longer rotates, no longer signs backfills, and no longer hides a member failover from viewers. RFC-0027 I-6 ("the proxy holds no authority of its own") is replaced by I-1 and I-2 below, which are stricter. RFC-0027 §6.3.6 said multiplexing becomes RFC-0026's decision; this RFC takes it for the proxy-to-member hop only.
- **RFC-0026.** Not superseded. RFC-0026 is a client-facing socket: one connection, one namespace, one ticket, a MAC chained for each frame. This RFC is a proxy-facing trunk: one connection, many subscriptions, each with its own forwarded signed request. They can share a proto package and the namespace hub. If RFC-0026 is built, the proxy can terminate a client's socket and carry its frames as one subscription; that is RFC-0026's decision. RFC-0026's own Q4 (a separate MAC label for frames) does not arise here, because this RFC forwards HTTP request MACs and invents no frame MAC.

## 7. Invariants and failure modes

**Invariants**

- **I-1 — the member is the only authority.** Every subscription and every append is verified at the member against its own viewer's signed request. Nothing the proxy verifies grants anything.
- **I-2 — no borrowed ticket.** No ticket is ever used for a request, stream or subscription that serves anyone other than the viewer who presented it. The proxy signs nothing on a member and keeps no ticket after its subscription ends. Replaces RFC-0027 I-6.
- **I-3 — the proxy holds no data authority; the proxy token only opens connections.** A connection with a valid token and no valid viewer request reads nothing and writes nothing.
- **I-4 — a subscription ends alone.** Its ticket's expiry, a revocation of its ticket or subject, its slowness, or its viewer's departure ends that subscription only.
- **I-5 — a subscription sees only its own namespace.** No frame tagged with a subscription id carries rows of a namespace other than the one its own ticket names.
- **I-6 — refuse or drop, never queue.** Every cap refuses with a code; a full subscription queue drops that subscription; the hub never waits.
- **I-7 — no gap, no duplicate.** A subscription's rows are contiguous from its `from`, whichever path (window or catch-up) it took. A reconnect from its last id continues exactly.
- **I-8 — writes are independent of reads.** A slow reader never delays an ack, and an append is checked exactly as a direct POST.
- **I-9 — direct stays unchanged.** In `direct` mode, nothing a client sees changes. In every mode, paged reads and POST writes are unchanged.

**Scenarios**

- **S1 — two subjects, one connection.** Ann (namespace `orders`) and Bob (namespace `billing`) subscribe on one connection. Bob's ticket is for `billing` only. Every `Rows` frame for Bob's id carries `billing` rows. **I-1, I-5.**
- **S2 — a forged subscribe.** A proxy (or a token holder) sends a `Subscribe` for `orders` with Bob's `billing` ticket, or with a changed body hash. `VerifyRequest` fails; `Refused{401}`. **I-1, I-3.**
- **S3 — Ann's ticket expires.** At Ann's `exp` the member sends `End{expired}` for Ann's subscription only; Bob's continues. Ann's client reconnects with a fresh ticket. **I-4.**
- **S4 — a revocation.** The hook ends every subscription of `User` = Ann. Bob's subscriptions on the same connection and namespace continue. **I-4.**
- **S5 — a slow viewer.** Carol stops reading. At the proxy, her buffer fills; the proxy ends her stream and unsubscribes. If the proxy were slow instead, the member's queue for her subscription fills first, and the member ends it alone. The hub keeps reading. **I-6.**
- **S6 — a slow proxy.** A proxy stops reading the `Tail` RPC. The member's `Send` misses its deadline; the member ends the connection. Every viewer on it gets a clean end and reconnects with its own ticket, perhaps to another proxy replica. Appends on the `Append` RPC of a healthy connection are not affected. **I-6, I-8.**
- **S7 — a member failover.** The connection ends, or the new primary's term differs. Every subscription ends. Each viewer reconnects with its own ticket from its last id; the proxy re-resolves and subscribes on the new primary. The proxy does not resend the old signed opens (§6.3.2 rule 3). This replaces RFC-0027 S3: the failover is visible as one reconnect. **I-2, I-7.**
- **S8 — a reconnect storm.** A proxy restarts and 5,000 viewers reconnect at once. Most positions are inside the hub windows and attach live. The rest need catch-up; past `MEMBER_MUX_CATCHUP_MAX` they are refused with `catchup_cap` and retry after the given delay. **I-6, I-7.**
- **S9 — an append under another subject.** On Ann's subscription, the proxy sends an append signed with Dave's ticket. The member refuses `subscription_mismatch`. **I-1, I-2.**
- **S10 — an append to a cordoned namespace through the proxy.** The member answers `Refused{423}`; the proxy answers the client 423, the same body as direct. **I-8.**
- **S11 — the token leaks.** An attacker opens connections and sends garbage subscribes. Each costs one verification and is refused. The connection cap bounds the slots. No row is read. **I-3.**
- **S12 — a group switches to `multiplex`.** A direct SSE request to a member gets 421 `multiplex_only`. The client re-resolves, sees `streams.proxy_urls`, and opens the stream at the proxy. A POST from the same client to the member still succeeds. **I-9.**

## 8. Cross-cutting considerations

- **Durability and recovery:** no change. An append through the proxy has the same durability path as a POST, including `X-Durability: sync`. The proxy acknowledges nothing itself; it relays the member's ack. A lost connection loses no acknowledged write; a write whose ack was lost is retried by the client under its own idempotency rules, as after a lost HTTP response today.
- **Replication and consistency:** no change to the feed. The hub reads what the member's engine holds, primary or follower, as a direct stream does. Frames carry the term, as feed entries do.
- **Compatibility:** additive. The mux port is off by default; `direct` mode is the default. A client that does not know `streams` streams direct; a directory that does not publish `streams` means direct. Rollback: set `direct`, set `MEMBER_MUX_PORT=0`. Version skew: `Hello.protocol` names the protocol version; a member refuses an unknown major version with `FailedPrecondition`.
- **Security and tenancy:** a new trust boundary, the mux port, authenticated by the proxy token and protected by TLS and a NetworkPolicy. The tenant wall stays at the member, for each subscription and each append. The proxy holds no ticket after its subscription and no data authority. The token risk is in §6.3.7 rule 6. This change needs the access-control review gate: the permission matrix of §9, an independent review, and full coverage of the new gate code before merge.
- **Operability:** member metrics: `mux_connections_open`, `mux_subscriptions_open`, `mux_subscriptions_refused_total{code}`, `mux_subscriptions_ended_total{reason}`, `mux_hubs_open`, `mux_catchup_readers_open`, `mux_appends_total{code}`. Per-namespace labels are bounded by the namespaces a member holds. Proxy metrics: `proxy_mux_connections_open{member}`, `proxy_downstream_streams_open`, `proxy_downstream_ended_total{reason}`. Every log line names the viewer's `Sub` and `User`. An operator who sees `catchup_cap` rise raises `MEMBER_MUX_CATCHUP_MAX` or `MEMBER_MUX_WINDOW` within the read budget.
- **Performance and resources:** the member trades a reader for each viewer for a reader for each namespace, plus a fixed record for each subscription and one signature check for each subscribe. Memory is bounded by §6.3.5. The §9 drill measures CPU, memory and ack latency; no number here is a measurement.

## 9. Test plan

- **Oracles (member):**
  - `TestSubscriptionNeverReceivesANamespaceItsTicketDoesNotCover` — the permission matrix. Axes: ticket namespace {A, B} × subscribed namespace {A, B} × verbs {read, write, read+write, none} × expiry {valid, expired, inside skew} × group {same, other, empty} × origin {none, own tenant, other tenant} × request {intact, body changed, path changed, replayed} × mode {direct, both, multiplex}. For each cell: the exact status and code, and, for every accepted cell, that every frame for the id carries only the ticket's own namespace. Two and three subscriptions of different subjects share one connection in every run. **I-1, I-5.**
  - `TestRevokeEndsOnlyItsOwnSubscription` — the hook ends subscriptions of one `User`, then of one `User` and namespace; the others on the same connection and namespace keep receiving rows. **I-4.**
  - `TestExpiryEndsOnlyItsOwnSubscription` — staggered `exp`; each ends at its own. **I-4.**
  - `TestTheHubNeverWaitsOnASubscription` — one subscription stops draining; it ends `slow`; the others get every batch. **I-6.**
  - `TestASubscriptionIsContiguousAcrossCatchUp` — positions behind, inside and ahead of the window; random timing; no gap and no duplicate. **I-7.**
  - `TestCatchUpIsRefusedPastItsCap` — `catchup_cap`, never a queue. **I-6.**
  - `TestAppendsGetTheDirectAnswers` — a table of every POST answer (200, 202, 400 `bad_body`, 401, 403 `kind_not_allowed`, 413 caps, 421 `wrong_group`, 423, 503 budgets, 307) produced through the mux and through HTTP with the same inputs; the answers are equal. **I-8.**
  - `TestAnAppendUnderAnotherSubjectIsRefused` — `subscription_mismatch`. **I-2.**
  - `TestAcksDoNotWaitOnRows` — the `Tail` RPC is stalled; append acks still arrive inside their deadline. **I-8.**
  - `TestTheProxyTokenOpensNothing` — a valid token with no valid signed request reads and writes nothing; a wrong or missing token gets `Unauthenticated` before any frame; both rotation tokens are accepted. **I-3.**
  - `TestDirectStreamsInEachMode` — the existing RFC-0025 oracles pass unchanged in `direct` and `both`; `multiplex` answers 421 `multiplex_only` before the first byte; paged reads and POSTs pass in every mode. **I-9.**
- **Oracles (proxy):**
  - `TestTheProxyNeverSigns` — a static check over `proxy/`: no call to `MACKey`, `ComputeMAC` or `SignRequest` outside the route lookup. **I-2.**
  - `TestTheProxyForwardsTheSignedRequestUnchanged` — byte equality of the four headers, method, path and body hash. **I-1.**
  - `TestTheProxyNeverResendsASignedRequest` — after a refusal, a lost connection or a 307, the same MAC never reaches any member twice. **I-2.**
  - `TestLogsNameTheViewer` — every subscription log line and metric names the viewer's own subject. **I-2.**
- **Drills:** `make smoke-mux-kind` on the kind rig only (never against a shared cluster context), extending the RFC-0027 drill. Shape: 3 members in one group, 2 proxy replicas, **10,000 viewers over 50 namespaces** (200 for each namespace, from 2,000 distinct subjects), and 50 writers, one for each namespace. During the run: 1% of viewers stop reading; one subject is revoked through the hook; one proxy replica restarts; the primary fails over. Assertions: member readers equal the namespaces it serves; multiplex connections equal replicas × pool; no member exceeds its read budget; every slow viewer ends `slow` and nobody else does; the revoked subject's subscriptions end and nobody else's do; no row lost or duplicated for any viewer across the restart and the failover; append ack latency with 1% slow viewers stays within the latency without them (the drill records both). The numbers set the starting values in §6.3.5.
- **Gate:** none in a phase table yet. The access-control merge gate applies: the permission matrix, an independent in-depth review, and full coverage of the subscription gate and the append gate.

## 10. Delivery

Each step lands green before the next. Each is reversible by configuration.

1. **Remove the cross-viewer rotation.** Delete `freshest` and the rotation onto another viewer's ticket from `proxy/pkg/upstream`. Key upstreams by `(member, namespace, subject)` (Option E) so that a tail is shared only between viewers of one subject; it ends when its own ticket expires or its last viewer leaves. Oracle: `TestNoUpstreamServesAnotherSubject`. From this step, I-2 holds in the code.
2. **The shared subscription gate.** Extract the ticket gate so that an `http.Request` and a forwarded `SignedRequest` go through one function. Oracle: the permission matrix, run against the HTTP path first.
3. **The namespace hub, behind direct SSE off.** The hub, the window, catch-up, and the queue drop rule, with unit oracles. Not yet reachable from the network.
4. **The member multiplex service.** Port, TLS, token check, `Hello`, `Tail`, the caps of §6.3.5, the revocation hook. Off by default. Oracles of §9 (member, read side).
5. **Appends on the mux.** The `Append` RPC through the same append functions. Oracles of §9 (member, write side).
6. **The proxy token in the charts.** The Secret, the two-key rotation, the NetworkPolicy for the mux port.
7. **The proxy as a multiplex client.** Replace `pkg/member`'s HTTP source with the mux client; downstream wire unchanged; POST downstream route. Proxy oracles of §9.
8. **Discovery.** `streams` in the route answer, `MEMBER_STREAMS_MODE`, `DIRECTORY_PROXY_URLS`, and the 421 `multiplex_only` refusal.
9. **Clients follow the route answer.** Go first, then Python, the CLI and the consoles.
10. **The kind drill** of §9, then one group set to `both`, then, after the drill's numbers, to `multiplex`.

## 11. Consequences

- A viewer through the proxy is authorized, charged and logged at the member as itself. The audit trail is correct.
- A popular namespace costs one reader on its member, however many viewers it has. The viewer count is bounded by subscription caps sized for records, not for readers.
- A member failover is visible to viewers as one clean reconnect. RFC-0027 hid it by borrowing tickets; this RFC gives that up on purpose.
- The proxy becomes simpler: no credential, no rotation, no backfill, no fan-out window. The fan-out code moves into the member.
- The member gets a new port, a new service and a new secret to run. The feed's lesson applies: the port must not be reachable from outside the cluster.
- An operator can put a group behind a proxy without a client change, once clients follow the route answer.
- Writes through the proxy become possible, with exactly the member's answers.

## 12. Open questions

- **Q1 (security).** Is forwarding the viewer's own HTTP signed request (unchanged method, path, headers and body hash) the right authority for a subscription, rather than a new MAC for each frame? **Recommendation:** yes. It reuses `VerifyRequest` unchanged, needs no new key derivation, and the replay cache covers it. The one new rule is that the proxy never resends (§6.3.2 rule 3).
- **Q2 (engine).** Two RPCs on one connection (`Tail`, `Append`) or one bidirectional RPC with both? **Recommendation:** two. Separate HTTP/2 windows are what keep acks independent of rows (I-8) without a scheduler of our own.
- **Q3 (engine).** Should direct SSE streams also read from the namespace hub? **Recommendation:** yes, as a later step after the drill. The wire does not change, and the member's reader count then falls for direct viewers too. Not in this RFC's delivery, so that direct behaviour stays exactly as today until measured.
- **Q4 (product).** The scope of the stream mode: per group, per cluster or per tenant? **Recommendation:** per group (§6.5).
- **Q5 (security).** TLS on the mux port: where does the certificate come from? **Recommendation:** a chart-generated CA and member certificates by default, with an option for cert-manager. Plaintext only under the development switch.
- **Q6 (engine).** Should the per-identity cap count direct streams and subscriptions together? **Recommendation:** no, separate, as specified. A subject that uses both paths is bounded by both caps. Revisit if the drill shows one subject holding both at the limits.
- **Q7 (security).** A revocation source shorter than the ticket's life. **Recommendation:** not in this RFC. The hook is built and tested; the source (for example, revoked subjects in the settings pull) is a separate design. Until then, revocation latency is at most the ticket's 5 minutes, the same as a direct stream.
- **Q8 (security).** The proxy still signs the directory route lookup with the viewer's ticket (§6.3.8 rule 4). Should it route instead by the ticket's verified `Group` claim to that group's members, and sign nothing? **Recommendation:** yes, if the directory can publish group addresses without a ticket and without exposing tenant data (the SR-29 concern, `server.go:766-775`). Verify that first.
- **Q9 (product).** The refusal for a direct stream in `multiplex` mode: 421 with `multiplex_only`, or another status? **Recommendation:** 421, because clients already re-resolve on 421; the distinct code stops a loop, because the client follows `streams.proxy_urls` instead of the member URL.
- **Q10 (engine).** Verification cost on a reconnect storm: one Ed25519 check and one HMAC for each subscribe. Is a cache of verified ticket signatures (keyed by the signature, until `exp`) needed? **Recommendation:** not until the drill shows verification as the limit; the MAC and replay checks stay for each request in any case.
- **Q11 (engine).** One `Head` frame for each namespace on a connection, copied by the proxy, or one for each subscription? **Recommendation:** one for each subscription at first (simple, exact), then the shared form if the drill shows heartbeat traffic matters.
- **Q12 (engine).** Final proto names and the package path. **Recommendation:** `statefs.mux.v1` in a new `mux/muxpb` directory, so it can never be confused with `replicafeedpb`.

## 13. Future work

- **A revocation source** for the hook of §6.3.2 rule 6 — tracked by Q7; revisit when a revocation must take effect faster than the ticket's life.
- **Direct SSE on the hub** — Q3; revisit after the drill.
- **The RFC-0026 socket at the proxy** — terminate a client's socket at the proxy and carry it as one subscription; revisit when RFC-0026 is ruled.
- **mTLS instead of the shared token** — a certificate for each proxy replica would let a member name the replica cryptographically and revoke one replica; revisit if the shared token's blast radius (§6.3.7 rule 6) becomes a concern.
