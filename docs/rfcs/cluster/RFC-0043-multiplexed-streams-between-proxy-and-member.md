# RFC-0043 — Multiplexed streams between the stream proxy and a member

- **Decision:** Draft 2026-12-19. Ruled on 2026-12-19: the transport (a gRPC bidirectional stream modelled on the replication feed); writes and paged reads on the same protocol; discovery through the directory with a stream mode for each node group, where `multiplex` mode means members take no direct client data connections; a proxy service token that opens connections only (§1 "The direction", §4). Ruled from §12: Q1, Q4, Q5, Q7, Q8. Open: Q2, Q3, Q6, Q9–Q13.
- **Build:** ⬜ not started.
- **Series:** cluster
- **Parent:** [RFC-0027](RFC-0027-stream-proxy.md) (the stream proxy this changes)
- **Depends on:** [RFC-0025](RFC-0025-live-tail-over-server-sent-events.md) (the live tail and its wire contract, unchanged); [RFC-0022](../engine/RFC-0022-member-request-caps.md) (refuse, never queue); [RFC-0004](RFC-0004-replica-feed-protocol.md) and [RFC-0006](RFC-0006-replicafeed-grpc-protocol.md) (the replication feed, whose gRPC patterns this reuses); [RFC-0035](RFC-0035-allowed-kinds.md) and [RFC-0036](RFC-0036-move-and-clone-a-namespace.md) (the write checks a forwarded append must pass, and the `wrong_group` refusal); `pkg/ticket`.
- **Supersedes (when adopted):** RFC-0027 §6.3.1 (the upstream credential and its rotation across viewers), §6.3.3 step 2 (a backfill signed by the proxy), §6.3.5 cap edges 1 and 2, §6.3.6 for the proxy-to-member hop only, invariant I-6, scenario S3 and Q3; RFC-0027's non-goal "writes" (the proxy now carries writes). The rest of RFC-0027 stays.
- **Related:** [RFC-0026](RFC-0026-a-namespace-socket.md) (a namespace socket for clients; §6.6 says how the two relate; this RFC does not supersede it).
- **Verified against:** `main` at `c9edb8f`, read 2026-12-19: `node/cmd/statefs-member/events.go:45-74,80-94,134-174,207-288,299-320,340-418,442-456`; `node/cmd/statefs-member/ticketgate.go:1-15,63-117`; `node/cmd/statefs-member/state_routes.go:91-92,104-133,147-230,238-293`; `node/cmd/statefs-member/index_routes.go:60-64`; `node/cmd/statefs-member/kinds.go:32,88-95`; `node/cmd/statefs-member/main.go:429-431,467-478`; `pkg/ticket/ticket.go:27-60,137-196,219-228`; `pkg/ticket/verifier.go:66-133`; `pkg/ticket/transport.go:17-37`; `proxy/pkg/upstream/upstream.go:11-21,41-64,138-160,182,216-245,552-570,592-596`; `proxy/pkg/listener/listener.go:242-278`; `proxy/cmd/statefs-proxy/main.go:313-335,381-396`; `replication/limits.go:44-139`; `replication/server.go:297-304,425-445,739-773`; `replication/replicafeedpb/replicafeed.proto`; `node/node.go:648-660`; `cluster/pkg/cluster/types.go:86-93`; `cluster/pkg/api/server.go:251,766-790,826`; `cluster/pkg/api/identity.go:258-262,4064-4067,4234-4236`; `client/moved.go:28-51`; `client/events.go:95-114`; `client/client.go:798-809`; `client/tickets.go:217`; `client/index.go:472`; `clients/python/statefs_client/client.py:352-366`; `query/pkg/query/service.go:537`; `SECURITY.md` "Deployment requirements".

## Summary

**Problem.** The stream proxy of RFC-0027 opens one live tail to a member for each namespace. It shares that tail between all its viewers of the namespace. To keep the tail open, it signs it with the ticket of one viewer, and it rotates to the ticket of another viewer before the first expires (`proxy/pkg/upstream/upstream.go:552-570`). So the member serves viewer B under viewer A's ticket. It charges A's caps, and it logs A's name. The member is not the authority for B. Also, the shared tail does not scale on the member: a member runs one reader for each direct stream, and it holds at most 256 streams (`events.go:81`).

**Proposal.** Multiplexing, with the member as the only authority. Each proxy keeps a small pool of gRPC connections to each member, built like the replication feed. One connection carries many **subscriptions**, one for each viewer and namespace. Each subscription carries that viewer's own signed request, which the proxy forwards unchanged. The member verifies every subscription itself, charges it to that viewer's own caps, and ends it at that ticket's expiry. Inside the member, all subscriptions to one namespace share one tail reader. Appends and paged reads travel on the same connection, each one the viewer's own signed request, checked by the member exactly as a direct request. A **proxy service token** authenticates the connection. It opens a connection and nothing more. In `multiplex` mode a member takes no direct client data connections; the directory sends clients to the proxy.

**Cost.** A new authenticated gRPC port on the member, a member-side fan-out hub, a new token to issue and rotate, and a directory route that tells proxies where each member's multiplex port is. A member failover is no longer hidden from viewers: they reconnect, with their own tickets, from their last position. Deployed clients need no change.

## 1. Context

**In plain words.** Today the proxy is a switchboard with one line to the member for each conversation. It keeps that line open with whichever caller's pass is still valid. The member sees one caller and believes that caller is the only one listening. This RFC changes the switchboard into a trunk. The proxy has a few trunks to each member. Each caller's own pass goes down the trunk with that caller's own request. The member checks every pass, and it can hang up one caller without touching the others.

A worked example. Ann and Bob both watch the namespace `orders`. Ann's ticket expires at 10:05; Bob's expires at 10:07.

- **Today (RFC-0027).** The proxy opens one tail to the member under Ann's ticket. At 10:04:30 it reopens the tail under Bob's ticket. From then on, the member serves Ann's rows under Bob's name, until Ann's own downstream stream ends.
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
- **Problem:** writes may also go through the proxy. **Decision:** the protocol carries appends and their acks and refusals for each subscription. Each append is under that writer's own write ticket and allowed kinds, and the member checks it exactly as a direct write. A slow reader never stalls writes or other subscriptions.
- **Problem:** clients must know where to connect, and an operator must be able to put members behind a proxy. **Decision:** the directory publishes proxy URLs if and only if the proxy is enabled. Member URLs can also be published. A control decides whether members accept direct client connections or run in multiplex mode. Clients (Go, Python, CLI, consoles) follow what the directory publishes.
- **Problem:** what `multiplex` mode covers. **Decision:** in `multiplex` mode, members take no direct client data connections. The tail, appends and paged reads all go through the proxy. Only the proxy (with the proxy token) and the cluster control plane reach the member.
- **Problem:** anyone could otherwise open a multiplex connection to a member. **Decision:** a proxy service token, shared by proxies and members and distinct from the cluster token, authenticates the connection. It grants no data access. Issue, storage, rotation and leak are designed in §6.3.7.

**As found in code (2026-12-19, `c9edb8f`).**

- **The ticket.** `Payload` carries `Sub` (user name, display and audit), `User` (user id), `Tenant`, `Namespace`, `Verbs`, `Exp`, `Kinds` and `Group` (`pkg/ticket/ticket.go:27-60`). One ticket names one namespace. The directory sets `Group` to the node group that owns the namespace when it mints the ticket (`identity.go:4234-4236`). Tickets live 5 minutes by default (`identity.go:258-262`).
- **A signed request.** A client stamps four headers: `X-Statefs-Ticket`, `X-Statefs-TS`, `X-Statefs-Nonce` and `X-Statefs-MAC` (`ticket.go:219-222`; `transport.go:17-37`). The MAC binds the method, the path, the SHA-256 of the body, the timestamp and the nonce (`ticket.go:180-188`). It does not bind the query string or any other header. Its key is derived from the ticket's own signature (`ticket.go:163-178`). `VerifyRequest` checks the signature, the namespace and the verb, a ±30 s timestamp window, the MAC, and a replay cache keyed by the MAC (`verifier.go:66-133`). The replay cache belongs to one verifier, so to one member.
- **Revocation today.** `Verify` and `VerifyRequest` check the signature, the claims and the expiry. Nothing consults a revocation list (`ticket.go:137-160`; `verifier.go:66-108`). So a ticket that a member has accepted stays valid there until its `exp`. A revoked grant stops new tickets at the directory; the revocation latency of a direct stream is the rest of its ticket's life, at most 5 minutes.
- **The member gate.** `allowWithTicket` verifies the request, refuses a ticket for another node group with 421 `wrong_group`, charges the read or write fair-share limiter by `User`, and narrows the browser origin to the ticket's tenant (`ticketgate.go:63-117`).
- **The member's client data routes.** `GET` and `POST /api/v1/state/{ns}` (`state_routes.go:91-92`), `GET /api/v1/state/{ns}/events` (`events.go:200`), `GET /api/v1/state/{ns}/rows` and the index routes (`index_routes.go:60-64`). All are ticket-gated. The `/admin/*` routes use the cluster token; `/health` and `/status` are open.
- **The member tail.** `eventsHandler` gates with `VerbRead`, takes a slot by `tk.User`, reads the first batch before the status line, ends at the ticket's `Exp`, and logs `X-Statefs-Via` beside `tk.Sub` (`events.go:207-288`). `readBatch` charges a batch to the read budget, and `stream.run` releases the charge as soon as the batch is flushed (`:299-320`, `:380`). `stream.run` ends on `expired`, on `moved` (primary only), on a slow write, and on a read error (`:340-418`).
- **The member write.** `appendHandler` reads `X-Durability: sync` (`state_routes.go:113`). `prepareAppend` caps the body, verifies the ticket with `VerbWrite` over the exact body, then checks the cordon (423) — after the ticket, so that a caller with no ticket does not learn of a cordon — then caps rows and refuses kinds the ticket does not allow (`:147-230`; 403 `kind_not_allowed`, `kinds.go:88-95`). `writeAppendError` maps a frozen namespace to 423, budgets to 503, and a non-leader to 307 with the leader URL (`:238-293`). A namespace in the trash gets read tickets only (`identity.go:4064-4067`).
- **The proxy today.** The listener verifies the viewer's ticket for `VerbRead`, narrows the origin, takes a slot by `tk.User`, and builds `Credential{Raw, Exp, Subject: tk.User}` (`listener.go:242-278`). The upstream manager keys upstreams by `(member, namespace)` (`upstream.go:182`), rotates to `freshest` (`:552-570`), and signs backfills and tails with the held credential (`:41-64`). The resolver asks the directory for the route with the viewer's ticket and caches the answer by namespace for 5 minutes (`main.go:313-335`, `:381-396`).
- **The replication feed.** A gRPC service with a handshake, a server stream of `FeedEntry`, and a client stream of marks (`replicafeed.proto`). Every entry carries the term; a stale term is `FailedPrecondition` (`server.go:297-304`); resume is by position (`SubscribeRequest.from`, `server.go:425-445`). `replication/limits.go` holds the shared options: 16 MiB message bounds, keepalive 10 s with a 5 s timeout and a 5 s server floor (`:44-139`). The feed port has no authentication and no TLS (`node/node.go:648`; `SECURITY.md`, "Deployment requirements"). This RFC copies the feed's shape, not its trust model.
- **The member's HTTP server** is plain HTTP/1.1 (`main.go:467-478`).
- **What the directory publishes.** The route answer (`server.go:251`, `routeAnswer` `:826`) gives the owning node's `base_url` and the primary's public view: `instance_id`, `base_url`, `control_url`, `role`, `status` (`RouteMember`, `:776-790`). The instance record also holds the feed's `grpc_addr` (`cluster/pkg/cluster/types.go:86-93`), which the route answer does not publish. Nothing names a proxy or a multiplex port.
- **What deployed clients do with a 421.** The Go client re-resolves on 421 only when the code is `wrong_group` (`client/moved.go:28-51`); otherwise it reports an error. The stream path forgets the owner and returns an error, and the caller's next connect resolves again (`client/events.go:95-114`). The append path (`client/client.go:798-809`) and the data-plane GETs (`client/tickets.go:217`, `client/index.go:472`) retry once at the new address. The Python client does the same on a 421 `wrong_group` (`client.py:352-366`). A member answer of 404 to the tail makes the Go client fall back to polling (`client/events.go:95-97`).
- **The query service** scans a member through the Go client at the in-cluster address from the route answer (`query/pkg/query/service.go:537`).

**Already decided.**

- RFC-0022 D-M1…D-M6: refuse, never queue, with a categorical code.
- RFC-0025 I-1, I-2, I-5: no gap and no duplicate; no byte after the ticket's `exp`; a slow reader is dropped.
- RFC-0027 I-1, I-3, I-4, I-5, I-7 stay: no stream wider than direct; refuse or drop; exact resume; direct stays available (in `direct` and `both` modes); the reader never waits on a viewer.
- RFC-0009 §5 and RFC-0018 §2: the directory is never a data hop.
- Paged reads, writes and batch writes keep their wire. In `multiplex` mode they reach the member through the proxy, on the same wire.

**Vocabulary.**

- **multiplex connection** — one authenticated gRPC connection from a proxy replica to a member. It carries many subscriptions.
- **subscription** — one logical channel on a multiplex connection: one subject (`User`), one namespace, opened by one signed request. A **tail subscription** carries a live tail; a **write subscription** carries appends. Its id is picked by the proxy and means nothing outside its connection.
- **signed request** — the viewer's own HTTP request (method, path, query, the four ticket headers, the headers the member reads, and the body), forwarded by the proxy unchanged. The member verifies it as if the viewer had sent it directly.
- **namespace hub** — the member-side reader for one namespace. It reads each batch once, at the namespace head, and hands it to every live tail subscription of that namespace.
- **proxy service token** — the credential that authenticates a multiplex connection. It grants no data access.
- **stream mode** — a node group's setting: `direct`, `both`, or `multiplex`. It says whether the group's members accept direct client data connections.
- **borrowed ticket** — a ticket used for a request, stream or subscription that serves anyone other than the viewer who presented it. This RFC forbids it.

## 2. Goals and non-goals

**Goals**

- G1. Every subscription and every forwarded request is authorized by its own viewer's ticket, at the member. Checkable: for every subscription, the member's log names the viewer's own `Sub` and `User`, and the per-identity count charges that `User`.
- G2. Many viewers cost few connections and one reader for each namespace on a member. Checkable in the §9 drill: member hub readers equal the watched namespaces on that member, and multiplex connections equal proxy replicas × pool size.
- G3. A slow viewer is dropped alone. It never stalls the namespace hub, other subscriptions, or writes.
- G4. Appends and paged reads through the proxy get the exact answers a direct request gets: the same codes, the same kinds check, the same group check, the same durability.
- G5. A subscription ends at its own opening ticket's `exp`, and a revocation (when a source exists) ends only the subscriptions under that ticket or subject.
- G6. In `direct` mode, nothing a client sees changes.
- G7. Deployed clients reach the proxy in `multiplex` mode without a code change, by following what the directory publishes.

**Non-goals**

- **A new authorization model.** No ticket field, verb or grant changes. A ticket still names one namespace.
- **Cross-namespace downstream connections.** A viewer still opens one downstream stream for each namespace at the proxy. Multiplexing is on the proxy-to-member hop only (§6.6).
- **A browser socket.** RFC-0026 §6.5 stays: a browser does not hold a ticket on a raw socket.
- **Exposing the replication feed.** The feed port stays internal and unauthenticated; the multiplex port is a separate, authenticated service.
- **A member-side revocation source.** The hook is designed (§6.3.2); the source is future work (§13, Q7).
- **Operator routes through the proxy.** The `/admin/*` routes stay on the member's HTTP port, under the cluster token, in every mode.

## 3. Options considered

The ruling fixes the transport. The options stay here so that the reasons are on record.

### Option A — HTTP/2 streams: one SSE request for each viewer over a shared connection

The proxy opens one HTTP/2 connection to each member and sends one ordinary `GET .../events` request for each viewer, with that viewer's own signed headers. HTTP/2 multiplexes the requests.

- **For:** the wire contract is the existing one. Each request is verified by the existing gate. HTTP/2 has flow control for each stream, so one slow stream does not block the others. No new protocol.
- **Against:** the member still runs one handler, one goroutine and one reader for each viewer, because each request is a separate stream (`events.go:340-418`). Fan-out in the member needs a dedup layer behind the handler anyway. The member serves HTTP/1.1 only today (`main.go:467-478`), so it needs h2c or TLS. Each subscription costs an HTTP/2 stream with its own headers.
- **Cost:** small on the protocol; the member-side cost does not change unless the hub of §6.3.3 is built behind it.

### Option B — a framed multiplex protocol over one WebSocket for each connection

The proxy opens one WebSocket (or one full-duplex HTTP/2 stream) to the member. Frames carry `subscribe`, `unsubscribe`, `rows`, `end`, `append` and `ack`, each with a subscription id.

- **For:** one port, the existing HTTP listener. The member sees subscriptions, not connections, so the hub of §6.3.3 fits naturally.
- **Against:** framing, heartbeats, flow control, message limits and reconnect are ours to write and to keep. The module has no WebSocket library today. One WebSocket is one TCP flow with no flow control for each subscription. RFC-0026 §3 records the same cost ("ours to write").
- **Cost:** medium, and most of it is code that we own forever.

### Option C — a gRPC bidirectional stream, modelled on the replication feed (ruled)

A new gRPC service on a new member port with TLS and the proxy service token. Each multiplex connection carries a bidirectional RPC for tails, one for appends, and a call for each paged read (§6.2). The frames are typed in protobuf with a subscription id. Keepalive, message limits and resume by position come from `replication/limits.go` and the feed's patterns.

- **For:** the transport, framing, keepalive and flow control already run between members (`replication/limits.go:44-139`). A typed contract for both ends. Separate RPCs on one connection give reads and writes separate HTTP/2 flow-control windows, so acks never wait behind rows. grpc-go is already a dependency of the member (`node/node.go:648`).
- **Against:** a new port to secure. The feed has no auth and no TLS, so these parts are new work, not reuse. Not reachable from a browser (not needed: the proxy is the client).
- **Cost:** medium. A proto, a member service, the hub, the token, TLS, a directory route, and chart work.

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
| Authority for each subscription | the existing gate, for each request | the forwarded signed request | the forwarded signed request |
| Slow viewer | its own HTTP/2 stream window | the member's queue drop rule; one TCP flow | the member's queue drop rule; reads and writes on separate HTTP/2 windows |
| Resume | `Last-Event-ID`, unchanged | `from` in subscribe | `from` in subscribe, as the feed's `SubscribeRequest.from` |
| Revocation latency | the ticket's life | the ticket's life, or a hook | the ticket's life, or a hook |
| Observability | per request, as today | per frame, ours to add | per frame, plus gRPC's own interceptors |
| Writes and paged reads | ordinary requests | frames | an append RPC and a read call, each with its own window |
| Code we own | little | framing, keepalive, flow control | the service and the hub; transport reused |

### Prior art

- **etcd watch.** `rpc Watch(stream WatchRequest) returns (stream WatchResponse)` carries many watches on one stream, each with a `watch_id`, created and cancelled by frames. etcd authorizes the stream's user and checks the key range when it creates a watch. Here each subscription carries its own ticket, because one proxy connection serves many users.
- **HTTP/2 (RFC 9113).** Flow control for each stream and for the connection. Option C uses it to keep the tail, append and read traffic apart.
- **Kafka fetch sessions.** One connection fetches many partitions; ACLs are checked for each topic. The same split: the connection is authenticated, each resource is authorized.
- **Our replication feed.** A handshake, a stream with a term on every entry, resume by position, keepalive, bounded messages. This RFC copies those patterns. It does not copy the feed's open port.

## 4. Decision

**Option C, with writes and paged reads, directory discovery, a stream mode for each node group, and a proxy service token.** Ruled 2026-12-19 (§1 "The direction"). In detail:

1. A proxy keeps a small pool of TLS gRPC connections to each member. Each connection carries a `Tail` RPC, an `Append` RPC and `Read` calls.
2. Each subscription and each read carries the viewer's own signed request, forwarded unchanged. The member verifies it and charges the viewer. The proxy signs nothing and holds no ticket after its subscription ends.
3. Inside the member, one namespace hub serves all tail subscriptions of a namespace.
4. The directory publishes proxy URLs when the proxy is enabled, and each group's stream mode. In `multiplex` mode, the directory gives clients the proxy as the address, and members refuse direct client data requests with a refusal that deployed clients follow (§6.5).
5. A proxy service token authenticates a connection. It grants no data access.
6. The proxy routes by the ticket's verified group, not by a signed directory lookup (Q8).

No decision ID is registered yet; see the registration note in the change that adds this RFC.

## 5. Rationale

**The member is the only place that can say no to one viewer.** A shared upstream needs one credential for many viewers, so a member that serves it cannot tell the viewers apart. It cannot charge them, log them, or end one of them. Multiplexing keeps the connection shared and makes the authority individual again. The connection becomes a carrier; the subscription becomes the unit the member checks.

**Forwarding the signed request makes the proxy a carrier, not a signer.** A viewer's request already holds everything the member checks: the ticket, the timestamp, the nonce, and the MAC over method, path and body. If the proxy forwards these bytes unchanged, the member runs the same `VerifyRequest` it runs on a direct request. The proxy needs no `MACKey`, makes no signature, and holds no ticket after the subscription ends. RFC-0027 needed the proxy to sign because the shared upstream had to outlive any one viewer. A subscription does not outlive its viewer, so the need goes away. With Q8, the proxy also stops signing its directory lookup: the ticket's verified `Group` claim says where the namespace lives.

**Fan-out belongs where the rows are.** In RFC-0027, fan-out lived in the proxy because the member saw one stream. When the member sees every subscription, it can read each batch once and hand the same bytes to every subscription. The cost of one more viewer is a small record and a queue slot, not a reader.

**Why the feed's transport.** The proxy-to-member hop has the same needs as follower-to-leader: a long-lived stream, positions, heartbeats, dead-host detection, bounded messages. The feed has those, tested (`replication/limits.go`). What the feed does not have is authentication; §6.3.7 adds it.

**Why the proxy token grants nothing.** If the token could read, a leak of the token would be a leak of every tenant. Because every subscription and every forwarded request still needs a viewer's valid signed request, the token only decides who may open a connection. A leaked token gives connection slots, not data.

**Why the refusal reuses `wrong_group`.** Deployed Go and Python clients already answer a 421 `wrong_group` by forgetting the address and asking the directory again (`client/moved.go:28-51`; `client.py:352-366`). In `multiplex` mode the directory's answer is the proxy. So the one refusal that every deployed client already follows is the one that moves it to the proxy. A new code would be a hard error in every deployed client.

**What would change the answer.**

- If the drill shows the member CPU limited by ticket verification for each subscription, not by readers, a verified-ticket cache keyed by the ticket signature becomes necessary (Q10).
- If a revocation source with latency below the ticket life is required, the hook of §6.3.2 needs a source, and that is a separate design (Q7).
- If proxies must run outside the cluster, the mux port must cross a public network, and a public certificate becomes required.

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** Viewers and writers talk to a proxy. The proxy carries each one's own request to the member on a few shared connections. The member checks each request and reads each namespace once.

```mermaid
flowchart TB
  people["viewers and writers, each with own ticket"] --> proxy["stream proxy: carries, never signs"]
  proxy -->|"few connections, many subscriptions"| member["member: checks every ticket, one reader per namespace"]
```

**C1 — context.** Omits: replication between members, consoles.

```mermaid
flowchart TB
  client["client: Go, Python, CLI, console, query service"]
  dir["directory: route answer, proxy URLs, stream mode, member mux addresses"]
  proxy["stream proxy"]
  member["member"]
  client -->|"route"| dir
  client -->|"tail, read, append: own signed request"| proxy
  client -.->|"direct, only in direct or both mode"| member
  proxy -->|"group members, proxy token"| dir
  proxy -->|"gRPC: proxy token on the connection, viewer request on each frame"| member
```

**C2 — containers.** Omits: metrics, the engine's internals.

```mermaid
flowchart TB
  client["client [unchanged: follows the route answer]"]
  dir["directory [changed: proxy URLs, stream mode, mux addresses]"]
  proxy["statefs-proxy [changed: member data wire downstream, mux client, no signing]"]
  muxsvc["member: multiplex service on its own port [new]"]
  http["member: HTTP data routes [wire unchanged, refused in multiplex mode]"]
  admin["member: admin routes [unchanged, cluster token]"]
  hub["member: namespace hubs [new]"]
  eng[("engine")]
  secret[("Kubernetes Secret: proxy service token")]
  client --> dir
  client --> proxy
  client -.-> http
  proxy --> muxsvc
  muxsvc --> hub
  muxsvc -->|"append and read: same checks as HTTP"| eng
  hub --> eng
  http --> eng
  admin --> eng
  secret -.-> proxy
  secret -.-> muxsvc
  secret -.-> dir
```

**C3 — components inside the member's multiplex service.** Omits: TLS setup, metrics.

```mermaid
flowchart TB
  conn["connection: TLS, proxy token check, Hello"] --> tailrpc["Tail RPC reader"]
  conn --> apprpc["Append RPC reader"]
  conn --> readcall["Read calls"]
  tailrpc --> gate["shared request gate: verify, group, fair share, origin"]
  apprpc --> gate
  readcall --> gate
  gate --> caps["subscription caps: member, namespace, identity, connection"]
  caps --> hubs["namespace hub registry"]
  hubs --> catchup["catch-up reader: one subscription behind the window"]
  hubs --> queue["subscription queue: bounded"]
  catchup --> queue
  queue --> writer["tail writer: round robin, send deadline"]
  caps --> prep["append checks: cordon, caps, kinds"]
  prep --> appendpath["append path: door, durability"]
  appendpath --> ackwriter["ack writer"]
  gate --> readpath["paged and index read handlers"]
```

**C4 — one tail subscription: open, live, end.**

```mermaid
sequenceDiagram
  participant V as viewer
  participant P as proxy
  participant M as member mux service
  participant H as namespace hub
  V->>P: GET /api/v1/state/ns/events (ticket, ts, nonce, MAC, Last-Event-ID)
  P->>P: verify (early refusal only), take proxy slot, pick member by ticket group
  P->>M: Subscribe{sub_id, from, signed request}
  M->>M: VerifyRequest on the forwarded request, group, fair share, caps by User
  alt refused
    M-->>P: Refused{sub_id, status, code}
    P-->>V: the same status and code
  else accepted
    M->>H: attach(sub_id, from) as live, ahead, or catching up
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

**Downstream wire.** Unchanged. A client of the proxy gets the member's own HTTP contract for every client data route: the RFC-0025 §6.2 SSE tail, the paged read, `rows`, the index routes and the POST append. The proxy maps every member answer to the same status, headers and body the member would give on HTTP.

**Proto.** New package `statefs.mux.v1`, beside `replication/replicafeedpb` and never shared with it. Field names are final only after review (Q12).

```proto
service Multiplex {
  rpc Hello (HelloRequest) returns (HelloResponse);
  rpc Tail (stream TailClientFrame) returns (stream TailServerFrame);
  rpc Append (stream AppendClientFrame) returns (stream AppendServerFrame);
  rpc Read (SignedRequest) returns (stream ReadChunk);   // one call for each paged or index read
}

message HelloRequest  { string proxy_replica = 1; uint32 protocol = 2; }
message HelloResponse { string member = 1; string group = 2; uint64 term = 3;
                        string stream_mode = 4; Limits limits = 5; }

// The viewer's request, forwarded byte for byte (Q1).
message SignedRequest {
  string method = 1; string path = 2; string query = 3;    // raw query: from, batch, offset, limit ...
  string ticket = 4; string ts = 5; string nonce = 6; string mac = 7;
  bytes  body   = 8;
  // The other headers the member reads today, as received:
  string origin = 9; string last_event_id = 10; string durability = 11; string content_type = 12;
}

message TailClientFrame {
  oneof kind {
    Subscribe   subscribe   = 1;   // {sub_id, SignedRequest request}: a GET .../events
    Unsubscribe unsubscribe = 2;   // {sub_id}
  }
}
message TailServerFrame {
  uint64 term = 1;                 // as FeedEntry.term
  oneof kind {
    Subscribed subscribed = 2;     // {sub_id, exp}
    Refused    refused    = 3;     // {sub_id, status, code, message, headers, body}
    Rows       rows       = 4;     // {sub_id, next, body}: body is the SSE data bytes
    Head       head       = 5;     // {sub_id, head}
    End        end        = 6;     // {sub_id, reason, at, head, code, message}
  }
}

message AppendClientFrame { uint64 sub_id = 1; uint64 seq = 2; SignedRequest request = 3; }   // a POST
message AppendServerFrame {
  uint64 sub_id = 1; uint64 seq = 2;
  oneof kind {
    Answer answer = 3;             // {status, headers, body}: the member's HTTP answer, success or refusal
    End    end    = 4;             // {reason}: the write subscription ended
  }
}

message ReadChunk { int32 status = 1; map<string, string> headers = 2; bytes body = 3; }
```

- `Rows.body` is the exact JSON that the SSE `data:` line carries today (`{"offset":…,"records":…}`, `events.go:309`). The hub marshals a batch once and every subscription that starts at that batch shares the bytes.
- `End.reason` is one of `expired`, `moved`, `slow`, `error`, `revoked`, `unsubscribed`, `draining`. `expired`, `moved` and `error` map to the RFC-0025 events of the same name. The others end the downstream stream with no event, and the viewer reconnects from its last id, as after a dropped connection today.
- **What the MAC binds.** The MAC covers `method`, `path`, the SHA-256 of `body`, `ts` and `nonce` (`ticket.go:180-188`). `query`, `origin`, `last_event_id`, `durability` and `content_type` are not covered, on HTTP today or here. They carry no authority: a position inside what the ticket already allows, a durability choice the writer could make itself, and a browser origin that only narrows. The proxy MUST forward them as received (§6.3.8). Binding `X-Durability` into the MAC is a change for HTTP and the mux together, not for this RFC (§13).
- Message bounds: `replication.MaxMessageBytes` (16 MiB) on both ends, through the same option helpers (`replication/limits.go:74-139`). One append body is at most `APPEND_MAX_BYTES` (8 MiB), so it fits. A `Read` answer streams in chunks.

### 6.3 Ports and contracts (normative)

#### 6.3.1 The connection and how a proxy finds it

1. A member MUST serve the multiplex service on its own port (`MEMBER_MUX_PORT`; 0 = off, the default and the rollback). It MUST NOT be the feed port and MUST NOT be published by the group ingress.
2. The connection MUST use TLS (Q5, ruled). A plaintext connection MAY be allowed only under an explicit development switch, as the open data plane is today.
3. Every RPC MUST carry the proxy service token in gRPC metadata (`authorization: Bearer <token>`). The member MUST check it before it reads any frame, in constant time, against its set of valid tokens (§6.3.7). A missing or wrong token MUST end the RPC with `Unauthenticated`.
4. **Discovery.** A member MUST report its multiplex address (`mux_addr`) and the TLS server name of its certificate (`mux_server_name`) in its instance record, beside the feed's `grpc_addr` (`cluster/pkg/cluster/types.go:86-93`). The directory MUST serve `GET /api/v1/cluster/groups/{id}/mux` with each member's `instance_id`, `role`, `status`, `mux_addr` and `mux_server_name`. That route MUST accept only the proxy service token, and it MUST NOT answer any namespace, size, mark or tenant data (the SR-29 rule for route answers, `server.go:766-775`).
5. **Routing (Q8, ruled).** The proxy MUST choose the member from the **verified** `Group` claim of the viewer's ticket (`identity.go:4234-4236`), through the route of rule 4. It MUST NOT sign a directory request with a viewer's ticket. A ticket with an empty `Group` comes from a directory older than this RFC; the proxy MUST refuse it with 503 `events_upstream_unavailable`, and the directory is upgraded first (§10). Tails, appends and reads go to the group's primary; reads from replicas are future work (§13).
6. `Hello` comes first on a connection. It answers the member, group, term, stream mode and limits. A proxy MUST NOT send a subscription or a read on a connection whose `Hello` failed.
7. Keepalive, message bounds and dead-host detection MUST use `replication.DialOptions`, `KeepaliveClientParams`, `KeepaliveServerParams` and `KeepaliveEnforcement` (`replication/limits.go:74-139`), or a copy kept in step with them by a test.
8. A proxy SHOULD keep 1 connection to each member and MAY keep up to `PROXY_MUX_POOL` (default 2). It counts its own subscriptions on each connection against `Limits.max_per_connection` from `Hello`, and opens the next connection before the current one is full.
9. Each server frame carries the member's term, as `FeedEntry.term` does. A change of term tells the proxy to look up the group's primary again for new subscriptions. It is not authority: the member's own checks decide.

#### 6.3.2 A subscription's authority and its end

1. A tail subscription opens with the viewer's signed request for `GET /api/v1/state/{namespace}/events`. A write subscription opens with the writer's signed request for `POST /api/v1/state/{namespace}` (§6.3.6). A `Read` call carries the reader's signed request for a paged or index read. In every case the proxy MUST forward the request exactly as received and MUST NOT compute any MAC.
2. The member MUST verify a forwarded request with the same verifier and the same rules as a direct request: `VerifyRequest` for the namespace and the verb of the route (`verifier.go:66-108`), the group check (421 `wrong_group`), the fair share keyed by `User`, and the origin narrowing by tenant (`ticketgate.go:63-117`). One function MUST serve both paths, so that the two cannot drift (the reason `ticketGate` exists, `ticketgate.go:1-15`).
3. **A MAC is spent once.** The member's replay cache sees each forwarded MAC once. A proxy MUST NOT send the same signed request twice, to any member, on any connection. A retry is a new request from the viewer.
4. The member MUST charge each subscription to the verified `User`: the caps of §6.3.5. The member's log line for a subscription or a read MUST name `Sub`, `User`, `Tenant`, the namespace, the subscription id and the proxy replica from `Hello`.
5. **Every subscription ends at its opening ticket's `Exp`.** There is no renewal. A tail subscription ends with `End{expired}`; a write subscription ends with `End{expired}` on the `Append` RPC. No frame for it may follow. Other subscriptions on the connection are not affected. A client that goes on opens a new subscription with a new signed request.
6. The member MUST keep a revocation hook: `endWhere(predicate)` on the subscription registry, which ends every subscription that matches (by `User`, by `User` and namespace, or by ticket signature) with `End{revoked}`, and only those. Expiry uses the same hook. Until a revocation source exists (Q7, ruled), the revocation latency is the opening ticket's remaining life, the same as a direct stream.
7. A subscription id that is already open on the connection MUST be refused. Ids are not reused on a connection.
8. In `direct` mode the member MUST refuse every multiplex subscription and read with `Refused{421, "multiplex_off"}`.

#### 6.3.3 The namespace hub (the member's fan-out)

1. **Start.** The member keeps at most one hub for each namespace with at least one live tail subscription. A hub starts at the namespace head at the moment it is created (the engine's row count), never at a subscriber's position. Its window starts empty. It ends when its last subscription ends.
2. **Read loop.** The hub runs the loop that `stream.run` runs today (`events.go:340-418`): poll from its position with the same backoff, read one batch, charge it to the read budget, and hand it on. It never waits on a subscription.
3. **Window and its charge.** The hub keeps its last `MEMBER_MUX_WINDOW` batches, by reference. A batch is charged to the read budget once, when it is read, and the charge is released when the batch leaves the window and no subscription queue holds it (a reference count). A hub that has read no new batch for one heartbeat interval drops its window and releases its charge. So the held charge is bounded by `hubs × (MEMBER_MUX_WINDOW + MEMBER_MUX_SUB_BUFFER) × batch bytes`, it is inside the read budget (RFC-0025 I-4), and an idle namespace holds none. This differs from today's tail, which releases at the flush (`events.go:380`); the window is the price of sharing one read.
4. **Attach.** Under the hub lock, a new tail subscription with position `from` is placed by comparing `from` with the window's first position `W` and the hub's position `H` (the next position the hub will read):
   - `W ≤ from ≤ H` — **live.** The window's batches from `from` are put into its queue (the first one trimmed to `from`), then each new batch.
   - `from < W`, or the window is empty and `from < H` — **catching up** (rule 5).
   - `from > H` — **ahead.** On a primary, the head is the truth: the member ends the subscription with `End{moved, head}`, as `stream.run` does (`events.go:356-376`). On a follower, the subscription is attached live with its cursor at `from`; batches before its cursor are trimmed away, and it gets `Head` frames until the hub reaches `from`.
   The first subscriber of a new hub is therefore live if `from` equals the head, ahead if `from` is past it, and catching up otherwise. No case makes the hub read from a subscriber's old position, so no subscriber waits for another's catch-up.
5. **Catch-up.** A catching-up subscription gets its own reader goroutine. It reads from its cursor with `readBatch`, charged and released as today, and puts each batch into its own queue. It may wait on its own queue, because it serves only that subscription, for at most `MEMBER_EVENTS_WRITE_TIMEOUT`; if the queue does not drain in that time, the subscription ends `slow`. After each batch it takes the hub lock and checks rule 4: when its cursor is inside the window, it attaches live and its reader ends. The engine keeps every row, so no batch is held for it while it reads. Catch-up readers are capped member-wide (`MEMBER_MUX_CATCHUP_MAX`); past the cap, a subscription that needs one is refused with `Refused{503, "catchup_cap"}`, never queued.
6. **The cursor.** Every frame for a subscription passes its cursor, as in `proxy/pkg/upstream` (`upstream.go:11-21`): rows before the cursor are trimmed, a batch that starts past the cursor is a gap and ends the subscription with `End{error, at}` so that the viewer reconnects from `at`, and a sent batch advances the cursor. So I-7 (no gap, no duplicate) holds whichever path the subscription took. This code moves from the proxy into the member.
7. The `Head` heartbeat for each subscription keeps the RFC-0025 cadence (`MEMBER_EVENTS_HEARTBEAT`).

**Why G3 holds.** The hub puts batches into queues without blocking (§6.3.4 rule 1). A catch-up reader waits only on its own queue. The tail writer serves queues in turn and never blocks on one queue. So no subscription can delay the hub or another subscription.

#### 6.3.4 Back-pressure

1. **The hub never waits on a subscription.** It puts a batch into each live subscription's queue without blocking. A full queue (`MEMBER_MUX_SUB_BUFFER` frames) ends that subscription with `End{slow, at}`. This is RFC-0025 I-5 and RFC-0027 I-7, inside the member.
2. **The tail writer serves queues in turn** (round robin), one frame at a time. A gRPC `Send` that does not return within `MEMBER_EVENTS_WRITE_TIMEOUT` ends the whole connection: the proxy has stopped reading. The member does not hold rows for a proxy that does not read.
3. **The proxy never waits on a viewer.** It reads every frame from the connection at once and puts it into the viewer's bounded buffer. A full buffer ends that viewer and sends `Unsubscribe`. So one slow viewer cannot fill the connection's HTTP/2 window.
4. **Writes and reads do not wait on tails.** Appends and their answers use the `Append` RPC, and each `Read` is its own call; each has its own HTTP/2 flow-control window. A slow proxy reader stalls the `Tail` RPC at worst.
5. **Appends are refused, not queued.** A write subscription has at most one append in flight. An `AppendClientFrame` that arrives before the previous answer is refused with `Answer{503, "append_inflight"}`. Member-wide, at most `MEMBER_MUX_APPEND_WORKERS` appends run at once; one more is refused with `Answer{503, "append_busy"}`. The engine's own budgets answer as on HTTP (`over_write_budget`, `index_open_busy`, `state_routes.go:252-272`). A writer that wants parallel appends opens more write subscriptions, within its identity cap.
6. **Reads use the HTTP caps.** A `Read` call runs the paged or index read handler's own caps (`READ_MAX_ROWS`, `READ_MAX_BYTES`, the read budget) and answers the same refusals.

#### 6.3.5 Caps, re-sized for subscriptions

The direct-stream caps stay as they are, for direct streams only (`MEMBER_EVENTS_MAX_STREAMS` and its siblings, `main.go:429-431`). Subscriptions have their own counters, because their cost is different: a record, a cursor, an id and a queue of frame references, not a goroutine, a reader and a socket.

| Knob | Counts | Refusal | Starting value (to be set by the §9 drill, not measured) |
|---|---|---|---|
| `MEMBER_MUX_MAX_CONNECTIONS` | multiplex connections | `ResourceExhausted` on the RPC | 64 |
| `MEMBER_MUX_MAX_SUBSCRIPTIONS` | subscriptions, member-wide | `Refused{503, "subscription_cap"}` | 16384 |
| `MEMBER_MUX_MAX_PER_NAMESPACE` | subscriptions of one namespace | `Refused{503, "subscription_cap"}` | 4096 |
| `MEMBER_MUX_MAX_PER_IDENTITY` | subscriptions of one `User` | `Refused{503, "subscription_cap"}` | 256 |
| `MEMBER_MUX_MAX_PER_CONNECTION` | subscriptions on one connection | `Refused{503, "connection_full"}`: the proxy answers this viewer 503 with `Retry-After`; its own count (§6.3.1 rule 8) keeps this rare | 8192 |
| `MEMBER_MUX_CATCHUP_MAX` | catch-up readers | `Refused{503, "catchup_cap"}` | 32 |
| `MEMBER_MUX_APPEND_WORKERS` | appends running at once, member-wide | `Answer{503, "append_busy"}` | 64 |
| `MEMBER_MUX_WINDOW` | batches each hub keeps | — | 4 |
| `MEMBER_MUX_SUB_BUFFER` | frames a tail subscription may queue | `End{slow}` | 4 |

Every 503 refusal carries `Retry-After`, as the HTTP caps do. The per-identity cap counts tail and write subscriptions of one `User` across all connections. It is not combined with the direct-stream count (Q6). A refused subscription's signed request is spent (§6.3.2 rule 3): the viewer retries with a new one.

#### 6.3.6 Appends and write subscriptions

1. **Open.** A write subscription opens with a `AppendClientFrame` whose `sub_id` is new on the connection and whose request is the writer's signed `POST /api/v1/state/{namespace}`. That request is both the open and the first append: the member verifies it once, records the subscription's `User`, namespace and opening `Exp`, and runs the append. Its MAC is spent once (§6.3.2 rule 3).
2. **Checks.** For every append the member MUST run the same checks as the HTTP append, in the same order and through the same functions (`state_routes.go:147-230`): the body caps, then `VerifyRequest` with `write` over the exact body, the group (421 `wrong_group`), the write fair share and the origin narrowing (`ticketgate.go:63-117`), then the cordon (423), then the row caps and the allowed kinds (403 `kind_not_allowed`). `durability` = `sync` is honoured as `X-Durability: sync` is (`state_routes.go:113`). The trash needs no new check: the directory gives a trashed namespace read tickets only (`identity.go:4064-4067`).
3. **Same subject.** The verified `User` and namespace of each later append MUST equal those of its subscription; otherwise `Answer{403, "subscription_mismatch"}`. One subscription never mixes identities. A later append may carry a fresh ticket of the same `User`, but the subscription still ends at its opening ticket's `Exp` (§6.3.2 rule 5).
4. **Order.** Appends of one write subscription are applied in `seq` order, one at a time (§6.3.4 rule 5). Appends of different subscriptions run in parallel, bounded by `MEMBER_MUX_APPEND_WORKERS`.
5. **Answers.** The member answers each append with the exact HTTP status, headers and body that a direct POST would get, including 202 for an accepted asynchronous append, every refusal, and 307 with `Location` when this member does not lead. The proxy MUST NOT resend the request to the leader: the signed request is spent. It answers the client with the same 307, but with `Location` set to the proxy's own URL for the same path, looks up the group's primary again, and the client re-signs and resends to the proxy.
6. **End.** A write subscription ends at its opening ticket's `Exp`, after `MEMBER_MUX_WRITE_IDLE` with no append (default 30 s), on a revocation, or when the proxy closes it. The proxy opens write subscriptions on demand: one for each writer `User` and namespace while that writer has a POST in flight, more for concurrent POSTs, within the identity cap.

#### 6.3.7 The proxy service token

1. **What it is.** A random secret of at least 32 bytes, encoded as text. It is not the cluster token, and nothing else accepts it.
2. **What it grants.** Permission to open a multiplex connection, to send frames, and to read the group mux route of §6.3.1 rule 4. It MUST NOT make any subscription, read or append valid. Every one needs its own viewer's signed request.
3. **Issue.** The umbrella chart (`deploy/charts/statefs`) makes one Kubernetes Secret with `randAlphaNum 48` on first install and keeps it across upgrades with `lookup`, as `statefs-directory/templates/secrets.yaml` does. The group, directory and proxy charts reference it by name (`proxyTokenSecret.name`), as `clusterTokenSecret.name` works today. An operator MAY supply an existing Secret instead.
4. **Storage.** Proxies mount the token (`PROXY_MUX_TOKEN`). Members and the directory SHOULD hold only its SHA-256 (`MEMBER_MUX_TOKEN_SHA256`, `DIRECTORY_MUX_TOKEN_SHA256`), so that their environments do not hold a token that can open connections.
5. **Rotation.** The Secret holds two keys, `current` and `next`. Members and the directory accept both. Proxies present `current`. To rotate: write the new value as `next`; roll members and the directory; switch proxies to present `next` and roll them; move `next` to `current` and remove the old value; roll members and the directory again. At every step, every proxy presents a token that every member accepts.
6. **If it leaks.** The holder can open multiplex connections to any member that it can reach on the mux port, and learn member mux addresses. It cannot read or write a row without a viewer's valid signed request. The remaining risks:
   - **Connection-level denial of service.** The holder can take connection and subscription slots, and each garbage subscription costs one signature check. `MEMBER_MUX_MAX_CONNECTIONS` and the caps of §6.3.5 bound it. Mitigation: a NetworkPolicy that lets only proxy pods reach the mux port (the rule `SECURITY.md` gives for the feed port), and rotation.
   - **Replay of captured requests.** A captured signed request can be accepted only inside the ±30 s timestamp window (`verifier.go:81-90`), and each member's replay cache refuses the same MAC a second time in that window (`:103-133`). A different member has its own replay cache, so a capture can be accepted once on each member inside 30 s. This risk exists today for direct requests. It does not grow with the token.
   - **A captured raw ticket** is a bearer capability for one namespace and its verbs, until its `exp` (at most 5 minutes). The token does not change this; TLS on the mux port keeps tickets off the wire in clear.

#### 6.3.8 The proxy's duties

1. The proxy MUST NOT use a ticket for any request that serves another viewer, MUST NOT sign any request, and MUST NOT keep a ticket after its subscription or read ends. Static check: no package under `proxy/` calls `ticket.MACKey`, `ticket.ComputeMAC` or `ticket.SignRequest`.
2. The proxy SHOULD verify a viewer's request before it forwards it (`listener.go:242`), as an early refusal that keeps garbage off the member. Its verdict grants nothing. Its replay cache is its own and does not conflict with the member's.
3. The proxy MUST forward every field of `SignedRequest` exactly as received, including the fields the MAC does not cover.
4. Every log line and metric label about a subscription or read names the viewer's own `Sub` and `User`. The proxy has no subject of its own.
5. The proxy serves the member's client data wire downstream for every route of §1 ("The member's client data routes"), because in `multiplex` mode it is the only way in.

### 6.4 State and concurrency

- **Member, for each connection:** one goroutine reads the `Tail` RPC, one reads the `Append` RPC, one tail writer serves the subscription queues; each `Read` call is its own handler. The subscription registry is keyed by `(connection, sub_id)`.
- **Member, for each namespace hub:** one goroutine reads the engine. It holds the hub lock only to update the window, to attach a subscription, and to put references into queues. It never holds a lock across a `Send` or a read.
- **Member, for each catch-up:** one goroutine, ended when the subscription attaches live or ends.
- **Lock order:** hub registry → hub → subscription. The tail writer takes only the subscription lock, to pop its queue. This is the order `proxy/pkg/upstream` uses (`u` before `v`, `upstream.go:592-596`).
- **Proxy, for each member:** a pool of connections; for each viewer, one goroutine owns its HTTP response and its bounded buffer, as today.
- **Cancellation:** the end of a viewer's HTTP request sends `Unsubscribe`. The end of a connection ends every subscription on it on both sides, and each viewer reconnects from its cursor.

### 6.5 Discovery and the stream mode

**The control is set for each node group** (Q4, ruled):

- A group's members share one listener configuration, and the route answer already names the group's members. So the group is the unit that both enforces and publishes.
- A rollout can move one group at a time.
- Per tenant would need a check on every ticket's tenant and a client setting for each tenant, on members that serve many tenants. Per cluster cannot be rolled out gradually.

**The modes.**

| Mode | Member HTTP data routes (tail, paged reads, rows, index reads, appends) | Multiplex service | The route answer's member addresses point to |
|---|---|---|---|
| `direct` (default; today) | accepted | refused (`multiplex_off`) | the members |
| `both` | accepted | accepted | the members; `streams.proxy_urls` is published for clients that opt in |
| `multiplex` | refused before the first byte: 421 `wrong_group`, `reason: multiplex_only` | accepted | the proxy |

- **`multiplex` means no direct client data connection.** Every ticket-gated data route on the member's HTTP port is refused. Only the multiplex port (proxies, with the proxy token) and the `/admin/*` routes (the cluster control plane, with the cluster token) reach the member. `/health` and `/status` stay open. The query service is a client: it reaches members through the proxy's in-cluster URL, which the route answer gives it (`query/pkg/query/service.go:537` reads that address).
- **The refusal deployed clients follow.** A member in `multiplex` mode answers a direct data request with 421, code `wrong_group`, and an extra field `"reason": "multiplex_only"`. Deployed Go and Python clients treat 421 `wrong_group` as "ask the directory again" (`client/moved.go:28-51`, `client/client.go:798-809`, `client/tickets.go:217`, `client/index.go:472`, `client.py:352-366`); the directory now answers the proxy, so they move there. The Go stream path also drops its cached ticket for the namespace on this answer (`client/events.go:108-114`), which costs one ticket mint. The code keeps its RFC-0036 meaning — "this address does not serve this namespace for you; ask the directory" — and `reason` tells a reader which case it is (Q9).
- **The route answer.** For a group in `multiplex` mode, `routeAnswer` (`server.go:826`) puts the proxy's public URL in `base_url` and in the primary's `base_url`, and the proxy's in-cluster URL in `control_url`. Deployed clients then reach the proxy with no change. The answer also gains a `streams` object in every mode: `{"mode": "...", "proxy_urls": [...], "in_cluster_proxy_urls": [...]}`. An answer with no `streams` object comes from a directory older than this RFC.
- **Proxy URLs.** The directory publishes `proxy_urls` if and only if the proxy is enabled in its configuration (`DIRECTORY_PROXY_URLS`, set by the chart when `proxy.enabled`). They are the proxy's Service or ingress addresses, not each replica. A group MUST NOT be set to `multiplex` when no proxy URL is published; the directory refuses to publish that combination and logs it.
- **Source of truth.** The group chart value `streams.mode` sets `MEMBER_STREAMS_MODE` on the members. Each member reports it in its heartbeat. The directory publishes the mode that the group's members report. If members disagree during a rollout, the directory publishes the least strict mode and the member addresses, and each member enforces its own mode; a client that reaches a member already in `multiplex` gets the 421 and asks again.
- **Client changes.** None is required for correctness. Recommended, in this order: the Go client reads `streams` and the `reason` field and logs `multiplex_only` distinctly; the Python client the same; the CLI and the consoles show the mode in a namespace's details. A client in `both` mode MAY prefer `streams.proxy_urls`.

### 6.6 Relation to RFC-0026 and RFC-0027

- **RFC-0027.** The proxy stays: its downstream wire, its listener, its caps, its early verification, its drain. The sections in the header's "Supersedes" line change: the proxy no longer holds an upstream credential, no longer rotates, no longer signs backfills or lookups, no longer hides a member failover from viewers, and now carries writes and paged reads. RFC-0027 I-6 is replaced by I-1, I-2 and I-3 below, which are stricter. RFC-0027 §6.3.6 said multiplexing becomes RFC-0026's decision; this RFC takes it for the proxy-to-member hop only.
- **RFC-0026.** Not superseded. RFC-0026 is a client-facing socket: one connection, one namespace, one ticket, a MAC chained for each frame. This RFC is a proxy-facing trunk: one connection, many subscriptions, each with its own forwarded signed request. They can share a proto package and the namespace hub. If RFC-0026 is built, the proxy can terminate a client's socket and carry it as subscriptions; that is RFC-0026's decision. RFC-0026's Q4 (a separate MAC label for frames) does not arise here, because this RFC forwards HTTP request MACs and invents no frame MAC.

## 7. Invariants and failure modes

**Invariants**

- **I-1 — the member is the only authority.** Every subscription, append and read is verified at the member against its own viewer's signed request. Nothing the proxy verifies grants anything.
- **I-2 — no borrowed ticket.** No ticket is ever used for a request, stream or subscription that serves anyone other than the viewer who presented it. The proxy signs nothing and keeps no ticket after its subscription or read ends. Replaces RFC-0027 I-6.
- **I-3 — the proxy holds no data authority; the proxy token only opens connections.** A connection with a valid token and no valid viewer request reads nothing and writes nothing.
- **I-4 — a subscription ends alone.** Its opening ticket's expiry, a revocation of its ticket or subject, its slowness, or its viewer's departure ends that subscription only.
- **I-5 — a subscription sees only its own namespace.** No frame tagged with a subscription id carries rows of a namespace other than the one its own ticket names.
- **I-6 — refuse or drop, never queue.** Every cap refuses with a code; a full tail queue drops that subscription; a second append in flight is refused; the hub never waits.
- **I-7 — no gap, no duplicate.** A tail subscription's rows are contiguous from its `from`, whichever path (live, ahead, catch-up) it took (§6.3.3 rule 6). A reconnect from its last id continues exactly.
- **I-8 — writes are independent of tails.** A slow tail never delays an append answer, and an append is checked exactly as a direct POST.
- **I-9 — direct stays unchanged where it is allowed.** In `direct` and `both` modes, nothing a direct client sees changes. In `multiplex` mode, a direct client reaches the proxy and gets the same wire.

**Scenarios**

- **S1 — two subjects, one connection.** Ann (namespace `orders`) and Bob (namespace `billing`) subscribe on one connection. Every `Rows` frame for Bob's id carries `billing` rows. **I-1, I-5.**
- **S2 — a forged subscribe.** A proxy (or a token holder) sends a subscribe for `orders` with Bob's `billing` ticket, or with a changed path or body hash. `VerifyRequest` fails; `Refused{401}`. **I-1, I-3.**
- **S3 — Ann's ticket expires.** At Ann's `exp` the member sends `End{expired}` for Ann's subscription only; Bob's continues. **I-4.**
- **S4 — a revocation.** The hook ends every subscription of `User` = Ann. Bob's subscriptions on the same connection and namespace continue. **I-4.**
- **S5 — a slow viewer.** Carol stops reading. At the proxy, her buffer fills; the proxy ends her stream and unsubscribes. If the proxy were slow instead, the member's queue for her subscription fills first, and the member ends it alone. The hub keeps reading. **I-6.**
- **S6 — a slow proxy.** A proxy stops reading the `Tail` RPC. The member's `Send` misses its deadline; the member ends the connection. Every viewer on it gets a clean end and reconnects with its own ticket. Appends and reads on other RPCs keep their own windows. **I-6, I-8.**
- **S7 — a member failover.** The connection ends, or the term changes. Every subscription ends. Each viewer reconnects with its own ticket from its last id; the proxy looks up the group's primary and subscribes there. The proxy does not resend the old signed requests. This replaces RFC-0027 S3: the failover is visible as one reconnect. **I-2, I-7.**
- **S8 — a reconnect storm.** A proxy restarts and 5,000 viewers reconnect at once. Positions inside a hub window attach live. The rest catch up; past `MEMBER_MUX_CATCHUP_MAX` they are refused with `catchup_cap` and retry. **I-6, I-7.**
- **S9 — the first viewer of a namespace.** Dan opens a tail from position 0 on a namespace with 1,000,000 rows. The hub starts at the head; Dan catches up on his own reader. Eve opens from the head a moment later and is live at once; she does not wait for Dan. **I-7, G3.**
- **S10 — a viewer ahead of the hub.** On a follower behind the feed, Fay opens from a position past the follower's head. She is attached with her cursor there and gets `Head` frames until the follower reaches it. On a primary, the same request ends `moved` with the head. **I-7.**
- **S11 — an append under another subject.** On Ann's write subscription, the proxy sends an append signed with Dave's ticket. The member answers `subscription_mismatch`. **I-1, I-2.**
- **S12 — an append to a cordoned namespace through the proxy.** The member answers 423, the same body as direct. **I-8.**
- **S13 — the token leaks.** An attacker opens connections and sends garbage subscribes. Each costs one verification and is refused. The connection cap bounds the slots. No row is read or written. **I-3.**
- **S14 — a group switches to `multiplex`.** A deployed client with a cached member address sends a paged read to the member. It gets 421 `wrong_group` with `reason: multiplex_only`, asks the directory, gets the proxy's address, and repeats the read there with a new signature. Its tail and its appends follow the same way. **I-9.**

## 8. Cross-cutting considerations

- **Durability and recovery:** no change. An append through the proxy has the same durability path as a POST, including `X-Durability: sync`. The proxy acknowledges nothing itself; it relays the member's answer. A lost connection loses no acknowledged write; a write whose answer was lost is retried by the client under its own rules, as after a lost HTTP response today.
- **Replication and consistency:** no change to the feed. The hub reads what the member's engine holds, primary or follower, as a direct stream does. Frames carry the term, as feed entries do.
- **Compatibility:** additive until a group is set to `multiplex`. The mux port is off by default; `direct` mode is the default. Deployed clients follow `multiplex` through the existing 421 `wrong_group` handling and the route answer (§6.5). Rollback: set the group to `direct`, then `MEMBER_MUX_PORT=0`. Version skew: `Hello.protocol` names the protocol version; a member refuses an unknown major version with `FailedPrecondition`. A directory older than this RFC mints tickets without `Group` and publishes no mux route; the directory is upgraded first.
- **Security and tenancy:** a new trust boundary, the mux port, authenticated by the proxy token and protected by TLS and a NetworkPolicy. The tenant wall stays at the member, for each subscription, append and read. The proxy signs nothing and holds no data authority. The token risk is in §6.3.7 rule 6. This change needs the access-control review gate: the permission matrix of §9, an independent review, and full coverage of the new gate code before merge.
- **Operability:** member metrics: `mux_connections_open`, `mux_subscriptions_open{kind}`, `mux_subscriptions_refused_total{code}`, `mux_subscriptions_ended_total{reason}`, `mux_hubs_open`, `mux_catchup_readers_open`, `mux_appends_total{code}`, `mux_reads_total{code}`, `direct_refused_multiplex_total`. Proxy metrics: `proxy_mux_connections_open{member}`, `proxy_downstream_open{route}`, `proxy_downstream_ended_total{reason}`. Every log line names the viewer's `Sub` and `User`. An operator who sees `catchup_cap` rise raises `MEMBER_MUX_CATCHUP_MAX` or `MEMBER_MUX_WINDOW` within the read budget.
- **Performance and resources:** the member trades a reader for each viewer for a reader for each namespace, plus a fixed record for each subscription and one signature check for each subscription or read. Memory is bounded by §6.3.3 rule 3 and §6.3.5. In `multiplex` mode every paged read and append also crosses the proxy, which adds one hop of latency. The §9 drill measures CPU, memory, read latency and append latency; no number here is a measurement.

## 9. Test plan

- **Oracles (member):**
  - `TestSubscriptionNeverReceivesANamespaceItsTicketDoesNotCover` — the permission matrix. Axes: ticket namespace {A, B} × requested namespace {A, B} × route {tail, paged read, rows, index read, append} × verbs {read, write, read+write} × kinds {allowed, refused} × expiry {valid, expired, inside skew} × group {same, other, empty} × origin {none, own tenant, other tenant} × request {intact, body changed, path changed, replayed} × mode {direct, both, multiplex}. For each cell: the exact status and code, equal to the HTTP answer for the same inputs, and, for every accepted tail, that every frame for the id carries only the ticket's own namespace. Two and three subscriptions of different subjects share one connection in every run. **I-1, I-5.**
  - `TestRevokeEndsOnlyItsOwnSubscription` — the hook ends subscriptions of one `User`, then of one `User` and namespace; the others on the same connection and namespace keep receiving rows. **I-4.**
  - `TestExpiryEndsOnlyItsOwnSubscription` — staggered `exp`, tail and write; each ends at its own opening ticket's `exp`, also when a later append carried a fresher ticket. **I-4.**
  - `TestTheHubStartsAtTheHead` — a first subscriber from 0, from the head, and past the head, on a primary and on a follower; a second subscriber from the head is live without waiting. **I-7, G3.**
  - `TestTheHubNeverWaitsOnASubscription` — one subscription stops draining; it ends `slow`; the others get every batch. **I-6.**
  - `TestASubscriptionIsContiguousAcrossCatchUp` — positions behind, inside and ahead of the window, random timing, appends during catch-up; no gap and no duplicate. **I-7.**
  - `TestCatchUpIsRefusedPastItsCap` — `catchup_cap`, never a queue. **I-6.**
  - `TestAnIdleHubReleasesItsWindow` — the read-budget charge returns to zero one heartbeat after the last batch. **I-6.**
  - `TestAppendsGetTheDirectAnswers` — every POST answer (200, 202, 400 `bad_body`, 401, 403 `kind_not_allowed`, 413 caps, 421 `wrong_group`, 423, 503 budgets, 307) through the mux and through HTTP with the same inputs; the answers are equal, in the same check order. **I-8.**
  - `TestReadsGetTheDirectAnswers` — the same for paged reads, `rows` and the index routes. **I-1.**
  - `TestASecondAppendInFlightIsRefused` — `append_inflight`; `append_busy` at the worker cap. **I-6.**
  - `TestAnAppendUnderAnotherSubjectIsRefused` — `subscription_mismatch`. **I-2.**
  - `TestAppendAnswersDoNotWaitOnRows` — the `Tail` RPC is stalled; append answers still arrive inside their deadline. **I-8.**
  - `TestTheProxyTokenOpensNothing` — a valid token with no valid signed request reads and writes nothing; a wrong or missing token gets `Unauthenticated` before any frame; both rotation tokens are accepted; the group mux route accepts only the token. **I-3.**
  - `TestDirectRoutesInEachMode` — the existing RFC-0025 and data-route oracles pass unchanged in `direct` and `both`; in `multiplex`, every ticket-gated HTTP data route answers 421 `wrong_group` with `reason: multiplex_only` before the first byte, and `/admin/*`, `/health` and `/status` still answer. **I-9.**
- **Oracles (clients):**
  - `TestDeployedClientFollowsMultiplexMode` — the Go client of `c9edb8f`, unchanged, against a directory and members in `multiplex` mode: its tail, paged read and append each move to the proxy after one 421. The same for the Python client. **I-9, G7.**
- **Oracles (proxy):**
  - `TestTheProxyNeverSigns` — a static check over `proxy/`: no call to `MACKey`, `ComputeMAC` or `SignRequest`. **I-2.**
  - `TestTheProxyForwardsTheSignedRequestUnchanged` — byte equality of every `SignedRequest` field with what the viewer sent. **I-1.**
  - `TestTheProxyNeverResendsASignedRequest` — after a refusal, a lost connection or a 307, the same MAC never reaches any member twice. **I-2.**
  - `TestTheProxyRoutesByTheVerifiedGroup` — a ticket for group G goes to G's primary; an empty `Group` is refused. **I-2.**
  - `TestLogsNameTheViewer` — every subscription log line and metric names the viewer's own subject. **I-2.**
- **Drills:** `make smoke-mux-kind` on the kind rig only (never against a shared cluster context), extending the RFC-0027 drill. Shape: 3 members in one group in `multiplex` mode, 2 proxy replicas, **10,000 viewers over 50 namespaces** (200 for each namespace, from 2,000 distinct subjects), 50 writers (one for each namespace), and a paged-read load. During the run: 1% of viewers stop reading; one subject is revoked through the hook; one proxy replica restarts; the primary fails over; the token rotates. Assertions: member hub readers equal the namespaces it serves; multiplex connections equal replicas × pool; no member exceeds its read budget; every slow viewer ends `slow` and nobody else does; the revoked subject's subscriptions end and nobody else's do; no row lost or duplicated for any viewer across the restart and the failover; no direct client data request is served by a member; append latency with 1% slow viewers stays within the latency without them (the drill records both). The numbers set the starting values in §6.3.5.
- **Gate:** none in a phase table yet. The access-control merge gate applies: the permission matrix, an independent in-depth review, and full coverage of the request gate, the subscription gate and the append gate.

## 10. Delivery

Each step lands green before the next. Each is reversible by configuration.

1. **Remove the cross-viewer rotation.** Delete `freshest` and the rotation onto another viewer's ticket from `proxy/pkg/upstream`. Key upstreams by `(member, namespace, subject)` (Option E), so that a tail is shared only between viewers of one subject; it ends when its own ticket expires or its last viewer leaves. Oracle: `TestNoUpstreamServesAnotherSubject`. From this step, no ticket is used for another subject.
2. **The shared request gate.** Extract the ticket gate so that an `http.Request` and a forwarded `SignedRequest` go through one function, for reads and writes. Oracle: the permission matrix, run against the HTTP path first.
3. **The namespace hub.** Start at the head, window, attach rules, catch-up, the cursor, the queue drop rule, the idle release, with unit oracles. Not yet reachable from the network.
4. **The member multiplex service.** Port, TLS, token check, `Hello`, `Tail`, `Read`, the caps of §6.3.5, the revocation hook. Off by default.
5. **Appends on the mux.** The `Append` RPC and write subscriptions, through the same append functions.
6. **Discovery and the token.** `mux_addr` and `mux_server_name` in the instance record; the directory's group mux route; the Secret and its two-key rotation in the charts; the NetworkPolicy for the mux port. The directory goes first: it must mint `Group` and serve the mux route before any proxy uses them.
7. **The proxy as a multiplex client.** Replace `pkg/member`'s HTTP source and the signed resolver with the mux client and routing by verified group; serve the member's full client data wire downstream. Proxy oracles of §9.
8. **The stream mode.** `MEMBER_STREAMS_MODE`, `DIRECTORY_PROXY_URLS`, `streams` in the route answer, the proxy as the published address in `multiplex` mode, and the 421 refusal. Oracle: `TestDeployedClientFollowsMultiplexMode`.
9. **The kind drill** of §9, then one group set to `both`, then, after the drill's numbers, that group to `multiplex`.
10. **Recommended client changes** (§6.5): Go, Python, CLI, consoles.

## 11. Consequences

- A viewer or writer through the proxy is authorized, charged and logged at the member as itself. The audit trail is correct.
- A popular namespace costs one reader on its member, however many viewers it has. The viewer count is bounded by subscription caps sized for records, not for readers.
- A member failover is visible to viewers as one clean reconnect. RFC-0027 hid it by borrowing tickets; this RFC gives that up on purpose.
- The proxy becomes simpler in authority (no credential, no rotation, no signing) and larger in surface (it serves every client data route).
- In `multiplex` mode, the proxy is on the path of every client read and write. A proxy outage is a data-plane outage for that group, so the proxy needs the same replica count and drain care as the members. The rollback is to set the group to `direct`.
- The member gets a new port, a new service and a new secret to run. The feed's lesson applies: the port must not be reachable from outside the cluster.
- The window keeps a read-budget charge for active namespaces, where today's tail releases at the flush.

## 12. Open questions

- **Q1 (security).** Is forwarding the viewer's own HTTP signed request the right authority for a subscription, an append and a read, rather than a new MAC for each frame? **Recommendation:** yes. It reuses `VerifyRequest` unchanged, needs no new key derivation, and the replay cache covers it. The forwarded fields are `method`, `path`, `query`, `X-Statefs-Ticket`, `X-Statefs-TS`, `X-Statefs-Nonce`, `X-Statefs-MAC`, `body`, and the headers the member reads that the MAC does not cover: `Origin`, `Last-Event-ID`, `X-Durability`, `Content-Type`. The one new rule is that a signed request is spent once (§6.3.2 rule 3).
  **Verdict (2026-12-19):** ruled as recommended, with the field list above.
- **Q2 (engine).** Separate RPCs for tails, appends and reads, or one bidirectional RPC with all of them? **Recommendation:** separate. Separate HTTP/2 windows keep append answers and reads independent of rows (I-8) without a scheduler of our own.
- **Q3 (engine).** Should direct SSE streams (in `direct` and `both` modes) also read from the namespace hub? **Recommendation:** yes, as a later step after the drill. The wire does not change.
- **Q4 (product).** The scope of the stream mode: per group, per cluster or per tenant? **Recommendation:** per group (§6.5).
  **Verdict (2026-12-19):** ruled as recommended: per node group.
- **Q5 (security).** TLS on the mux port: where does the certificate come from? **Recommendation:** a chart-generated CA and member certificates by default, with an option for cert-manager; the member publishes its TLS server name (§6.3.1 rule 4). Plaintext only under the development switch.
  **Verdict (2026-12-19):** ruled as recommended.
- **Q6 (engine).** Should the per-identity cap count direct streams and subscriptions together? **Recommendation:** no, separate. A subject that uses both paths is bounded by both caps. Revisit if the drill shows one subject holding both at the limits.
- **Q7 (security).** A revocation source shorter than the ticket's life. **Recommendation:** not in this RFC. The hook is built and tested; the source is a separate design. Until then, revocation latency is at most the ticket's 5 minutes, the same as a direct stream.
  **Verdict (2026-12-19):** ruled as recommended.
- **Q8 (security).** Should the proxy route by the ticket's verified `Group` claim to that group's members, and sign nothing, instead of signing a directory lookup with a viewer's ticket? **Recommendation:** yes. A cached lookup signed by one viewer and used for another is a borrowed ticket by §1's definition. The group mux route (§6.3.1 rule 4) gives addresses under the proxy token, with no tenant data.
  **Verdict (2026-12-19):** ruled as recommended; §6.3.1 rules 4–5.
- **Q9 (product).** The refusal for a direct request in `multiplex` mode. **Recommendation:** 421 with code `wrong_group` and `reason: multiplex_only` (§6.5), because every deployed Go and Python client follows that answer to the directory, and the directory answers the proxy. A new code would be a hard error in those clients. The alternative is a new code behind a minimum client version, which needs a version signal that clients do not send today.
- **Q10 (engine).** Verification cost on a reconnect storm: one Ed25519 check and one HMAC for each subscription. Is a cache of verified ticket signatures (keyed by the signature, until `exp`) needed? **Recommendation:** not until the drill shows verification as the limit.
- **Q11 (engine).** One `Head` frame for each namespace on a connection, copied by the proxy, or one for each subscription? **Recommendation:** one for each subscription at first, then the shared form if the drill shows heartbeat traffic matters.
- **Q12 (engine).** Final proto names and the package path. **Recommendation:** `statefs.mux.v1` in a new `mux/muxpb` directory, so it can never be confused with `replicafeedpb`.
- **Q13 (product).** In `multiplex` mode, does the query service reach members through the proxy, as §6.5 says, or through a separate internal path? **Recommendation:** through the proxy's in-cluster URL. It is a client with its users' tickets, and the ruling admits only the proxy and the control plane to a member.

## 13. Future work

- **A revocation source** for the hook of §6.3.2 rule 6 — Q7; revisit when a revocation must take effect faster than the ticket's life.
- **Direct SSE on the hub** — Q3; revisit after the drill.
- **Reads from replicas through the proxy** — the proxy sends tails and reads to the primary first; revisit when a group's primary is read-bound.
- **`X-Durability` inside the MAC** — a change to the signed-request format for HTTP and the mux together; revisit with the next ticket format change.
- **The RFC-0026 socket at the proxy** — terminate a client's socket at the proxy and carry it as subscriptions; revisit when RFC-0026 is ruled.
- **mTLS instead of the shared token** — a certificate for each proxy replica would let a member name the replica cryptographically and revoke one replica; revisit if the shared token's blast radius (§6.3.7 rule 6) becomes a concern.
