# RFC-0027 — A stream proxy: one connection to a member instead of one per viewer

- **Decision:** Proposal 2026-09-25. Option A (§4) was built.
- **Build:** built as `statefs-proxy` (`proxy/cmd/statefs-proxy`, chart `deploy/charts/statefs-proxy`): delivery steps 1–3 (§10). The step-4 kind drill is in the enterprise repository. Step 5 (a client pointed at the proxy) is not started. The proxy is off by default and not deployed.
- **Series:** cluster
- **Superseded by:** in part, when adopted: [RFC-0043](RFC-0043-multiplexed-streams-between-proxy-and-member.md) (Draft 2026-12-19) replaces §6.3.1 (the upstream credential and its rotation across viewers), §6.3.3 step 2, §6.3.5 cap edges 1 and 2, §6.3.6 for the proxy-to-member hop, I-6, S3 and Q3 with multiplexed subscriptions, each verified at the member under its own viewer's ticket.
- **Depends on:** [RFC-0025](RFC-0025-live-tail-over-server-sent-events.md) (the live tail this sits in front of, unchanged); [RFC-0022](../engine/RFC-0022-member-request-caps.md) (refuse-never-queue, D-M1…D-M6 — the rule this must not violate at a second tier); `pkg/ticket` (the ticket and MAC verification this reuses, not reinvents).
- **Related:** [RFC-0026](RFC-0026-a-namespace-socket.md) (§6.5 answers its own multiplexing question the same way this RFC answers its); [RFC-0019](RFC-0019-applications-and-application-keys.md) (applications are tenant-scoped — why the proxy cannot hold one, §6.3.1); [RFC-0009 §5](RFC-0009-query-engine-v2.md) and [RFC-0018 §2](RFC-0018-index-read-surface-and-query-path.md) ("the directory is never a data hop" — §3 Option D); `pkg/clustercred` (the shared cluster credential, which the proxy must not use).
- **Verified against:** `node/cmd/statefs-member/events.go:1-509` (the tail this fronts, its caps, its ship loop, its `moved`/`expired`/slow-reader handling); `node/cmd/statefs-member/main.go:32-43,324-330,407-442,528` (the events env knobs, `fetchVerifier`, `registerEventsRoute`); `node/node.go:741` (`Term()`); `client/events.go:1-70` (`client.Client.Events`, the exact shape a proxy would also present downstream); `cluster/pkg/api/identity.go:210` (the 5-minute ticket default); `pkg/ticket/ticket.go:123-159` (`MACKey`, `ComputeMAC`, `CheckMAC`); `pkg/ticket/verifier.go:33-92` (`VerifyRequest`, the replay window); `deploy/charts/statefs-group/values.yaml` (`eventsMaxStreams`, chart default 0: the route is off until an operator turns it on) — read on `main` at `2e2a1bd4`.

## Summary

A viewer of a live tail (RFC-0025) holds one SSE connection straight to the member, and a member caps that at 256 — 32 per namespace, 64 per one ticket subject. That is a connection budget sized for a member's own memory, not for however many people want to watch the same namespace at once, and that mismatch is the trigger for this RFC. This RFC proposes a **stream proxy**: a new, stateless tier between viewers and members that holds **one** upstream tail per (namespace, member) pair it is asked to watch and fans it out to every downstream viewer, each verified at the proxy under the exact same ticket a member would check. The wire the proxy speaks downstream is byte-identical to a member's own — the same SSE events, the same resume rule, the same refusal codes — so an existing client cannot tell the difference and going direct to a member stays available, unchanged, forever. The cost is a second tier to run — one that holds **no credential of its own**: it opens each upstream with a ticket a viewer has just presented and it has just verified, never the shared cluster credential — and a bounded per-viewer buffer that drops a slow viewer rather than growing without limit, exactly the rule RFC-0022 already keeps at the member. It was written as a recommendation, laid out against ten open design questions; Option A was built.

## 1. Context

**In plain words.** Today, if 1,000 people are all watching the same conversation update live, that is 1,000 separate phone lines into the one member holding that conversation — and the member only has 256 lines. A stream proxy is a switchboard: it opens **one** line to the member for that conversation, and puts everyone who wants to watch it on an extension off that one line. The member never knows there are 1,000 listeners; it sees one caller. A worked example, at the load the drill target names (§9): 10,000 viewers spread over 50 conversations, at roughly 200 viewers per conversation on average. Direct to the members, that is 10,000 held connections and, on a member holding several of those conversations, well past its 256-stream ceiling. Through one proxy replica, that is at most 50 upstream connections to members — one per conversation — carrying all 10,000 viewers. Spread the viewers over several proxy replicas (§6.4) and the true number of upstream connections is `distinct namespaces × proxy replicas that happen to be serving them`, not `distinct namespaces` alone; that trade-off is named plainly in §5 and §12 Q2 rather than glossed over.

```mermaid
flowchart LR
  v1["viewer 1"] --> proxy["stream proxy"]
  v2["viewer 2"] --> proxy
  v3["viewer ... 1,000"] --> proxy
  proxy -->|"one stream, this conversation"| member["member"]
```

**The problem.** [RFC-0025](RFC-0025-live-tail-over-server-sent-events.md) is built: a viewer opens `GET /api/v1/state/{ns}/events` on the member holding the namespace and holds that connection for as long as its ticket allows, at most five minutes before reconnecting. A member bounds that at three ceilings, all in `node/cmd/statefs-member/events.go`: `MEMBER_EVENTS_MAX_STREAMS` (`:45`, default 256, `:79`), `MEMBER_EVENTS_MAX_PER_NAMESPACE` (`:46`, default 32, `:80`), and `MEMBER_EVENTS_MAX_PER_IDENTITY` (`:53`, default 64, `:82` — "without it a single identity with one valid grant can take every slot on the member and starve readers of OTHER tenants' namespaces"). Those ceilings are correctly sized for what one member can hold in memory and file descriptors; they say nothing about how many people in the world want to watch one namespace. A namespace that is popular — a shared channel, a widely-watched run — hits the per-namespace cap of 32 concurrent viewers before it hits anything else. The fix this RFC takes: fewer, reused connections to the member, with the many-viewer fan-out happening somewhere in front of it.

**Problem.** Each viewer holds its own connection to a member, and a member holds at most 256 streams. That is too few for a namespace with many viewers. **Proposal.** A stream-proxy tier in front of the members. It holds one upstream stream per namespace and fans it out to every viewer, and it checks each viewer's ticket itself, as the member does.

Three open design points come with it: where a resume position lives when a viewer reconnects to a different proxy; back-pressure for a slow viewer (drop it, never buffer without bound, the same rule as the member); and whether the proxy is its own deployment or part of the query/API tier.

**As found in code (2026-09-25).**

- **The tail's caps, exactly.** `eventsCaps` (`events.go:44-72`) carries `MaxStreams` (256), `MaxPerNamespace` (32), `MaxPerIdentity` (64), a 10s `WriteTimeout`, a 15s `Heartbeat`, a 5-minute `MaxLife` matching the ticket TTL, and `SendBuffer` (64 KiB, `MEMBER_EVENTS_SNDBUF`) so a dead reader's kernel-held memory is bounded even before the write deadline fires (`:65-69`). `streamSlots.acquire` (`:127-152`) checks all three ceilings under one lock and refuses (never queues) if any is exceeded; every slot is released in a `defer` (`:159-171`).
- **The ticket that gates it.** A stream is opened with `gate.allowWithTicket(w, r, namespace, ticket.VerbRead, nil)` (`events.go:206`), the same door the paged read uses. The ticket is Ed25519-signed and defaults to **five minutes** (`cluster/pkg/api/identity.go:206-213`: `if ticketTTL <= 0 { ticketTTL = 5 * time.Minute }`). Its MAC key is **derived from the ticket's own signature** via HKDF (`pkg/ticket/ticket.go:123-143`, `MACKey`): "only a holder of the full ticket can derive it, and both sides derive it independently" — there is no separate secret to distribute. `VerifyRequest` (`pkg/ticket/verifier.go:50-92`) checks the ticket's signature, its namespace and verb claim, a ±30s freshness window on the timestamp, the MAC over method/path/body-hash/timestamp/nonce, and a replay cache keyed by the MAC.
- **How a member itself gets the verify key.** `fetchVerifier` (`node/cmd/statefs-member/main.go:407-442`) asks the directory for it once at startup: `GET {directoryURL}/auth/ticket/pubkey`, retried five times, and builds `ticket.NewVerifier(pub, 30*time.Second)` (`:461-462`) from the answer. A 404 means an intentionally open data plane; any other failure fails member startup rather than running open silently. **Nothing about this is member-specific** — any process that can reach the directory's `/auth/ticket/pubkey` can build the identical verifier and check a ticket exactly as a member does, with no shared secret and no new distribution channel.
- **What ends a stream.** `stream.run` (`events.go:329-410`) closes on: the ticket's `exp` (`expired` event, `:337-341`), a namespace whose head has fallen below the client's position **on a primary only** (`moved`, `:349-360` — a follower behind the feed just says so in its `head` heartbeat instead, `:389-399`), a write past the deadline (`:363-368`, "a slow or gone reader is dropped, never buffered for"), or a read error (`error` event, `:404-409`). `registerEventsRoute`'s `primary` argument is `func() bool { return member.Role() == node.RolePrimary }` (`main.go:528`), backed by `node.Node.Term()` (`node/node.go:741`).
- **The client already speaks this, unchanged.** `client.Client.Events` (`client/events.go:56-70` and following) opens the SSE request, follows `Last-Event-ID`/`from`, and returns cleanly on a stream end so "the caller decides whether to open another from the returned position." **A proxy that answers the identical wire contract is invisible to this client** — nothing in `client/events.go` names a member; it takes a URL.
- **The shared cluster credential is not for the proxy.** Design rule: the proxy must not use the shared cluster credential (`pkg/clustercred`) on any upstream path (§6.3.1).
- **The directory is a control plane, never a data hop.** RFC-0018 §2 records the rule: callers resolve once, cache the primary's direct path, and re-resolve only on a fenced or unreachable error. Anything that proxies rows through the directory's own process breaks that promise; nothing in this RFC does.
- **What a ticket names.** `Payload.Namespace` is checked against exactly one namespace per request (`verifier.go:56`); RFC-0026 recorded the same bound for its socket ("One socket, one namespace, one ticket — the same bound the ticket already has"). No mechanism in the tree today lets one ticket authorize more than one namespace.

**Already decided.**

- **RFC-0022 D-M1…D-M6** (`../engine/RFC-0022-member-request-caps.md`): refuse rather than queue, with a categorical status, whenever a request would cost more than a component has budgeted. A stream proxy is a new component; the rule does not bend for it.
- **RFC-0025 §5, §6.2 rule 5, I-2, I-5**: a stream ends at its ticket's `exp`, a slow reader is dropped rather than buffered, and a clean end (`moved`, `expired`, EOF) means "reconnect from the last id," never "error."
- **RFC-0009 §5 / RFC-0018 §2**: the directory is never a data hop. It resolves; it does not relay rows.
- **The engine is a library**; everything else — members, query, consoles, and now a stream proxy — is a composition over it. Nothing in this RFC touches `pkg/engine`.

**Vocabulary.**

- **stream proxy** — a stateless tier between viewers and members that holds one upstream live tail per (namespace, member) pair it is watching and fans it out to every downstream viewer of that namespace, verified at the proxy under the same rules a member applies.
- **upstream stream** — the proxy's own live tail against a member, opened once per namespace per proxy replica and shared by every downstream viewer that replica serves for that namespace.
- **downstream viewer** — one SSE connection from a viewer to the proxy, verified by its own ticket, fed from the upstream stream's fan-out.
- **late joiner** — a downstream viewer whose requested resume position is older than what the proxy's own fan-out buffer still holds, caught up by a direct paged read rather than by rewinding the shared upstream stream.

## 2. Goals and non-goals

**Goals**

- A namespace watched by many viewers costs a member roughly one live-tail stream, not one per viewer — checkable as `events_streams_open` on the member staying near the number of *distinct namespaces* being watched through the proxy, not the number of viewers.
- A viewer verified at the proxy gets exactly the stream it could open directly at a member: same ticket, same namespace, same verb, same `exp` — never wider.
- A slow or gone viewer is dropped from the proxy's fan-out, never buffered without bound, under a stated per-viewer buffer size.
- Going direct to a member keeps working, unchanged, forever; the proxy is optional infrastructure a viewer opts into by dialing it instead.
- A viewer's resume position (`Last-Event-ID`) is honored correctly regardless of which proxy replica answers it.

**Non-goals**

- **Writes.** The proxy is read-only fan-out. A producer that wants a write path still dials a member directly, or [RFC-0026](RFC-0026-a-namespace-socket.md)'s namespace socket once it is built; this RFC changes neither.
- **Cross-namespace multiplexing on one downstream connection.** A ticket names one namespace (§1); a downstream connection stays one namespace per connection, the same bound RFC-0026 keeps for its socket (§6.5).
- **Changing the member's own caps.** `MEMBER_EVENTS_MAX_STREAMS` and its siblings are untouched; the proxy is one more (well-behaved) caller against them, subject to the same refusal contract as anyone else (§6.3.5).
- **A new authorization model.** The proxy verifies the exact ticket a viewer already holds; it does not mint capabilities, widen a verb, or invent a session concept.
- **Placing the proxy on the directory.** Considered and rejected in §3 Option C: the directory is never a data hop.

## 3. Options considered

### Option A — a dedicated stream-proxy tier (recommended)

A new, stateless, horizontally-scalable deployment (`statefs-proxy`) sitting between viewers and members. It speaks the identical downstream wire contract a member's `/api/v1/state/{ns}/events` already does (§6.2), so `client.Client.Events` cannot tell the two apart. For each namespace at least one downstream viewer is watching, a proxy replica resolves the namespace's current member (the same directory resolve call any client already makes) and opens exactly one upstream live tail there, fanning its rows out to every attached viewer.

- **For:** the member's connection ceiling now bounds *distinct namespaces watched through the proxy*, not viewer count; a viewer's own ticket is still the only thing that authorizes what it sees, so the tenant wall does not move; going direct stays available unchanged, so this is purely additive infrastructure.
- **Against:** a new deployable to build, secure and run; upstream ticket rotation across viewers (§6.3.1); resume across stateless replicas needs its own answer (§6.3.3) instead of inheriting the member's.
- **Cost:** medium. A new small service, upstream ticket rotation (§6.3.1), a load balancer or resolve step in front of it, and the fan-out/buffer machinery of §6.4.

### Option B — raise the member's own caps (do nothing new)

Turn `MEMBER_EVENTS_MAX_STREAMS`, `MAX_PER_NAMESPACE` and `MAX_PER_IDENTITY` up, and let popular namespaces cost more member memory and file descriptors directly.

- **For:** zero new code, zero new deployment, zero new credential to secure.
- **Against:** it does not change the shape of the cost, only its ceiling — 10,000 viewers of one namespace is still 10,000 held connections and 10,000 authenticated opens (MAC verify, replay-cache insert) against the one member that happens to hold that namespace, which is exactly the load class RFC-0022 exists to keep off a member. A popular namespace still crowds out every other tenant sharing that member (the per-namespace and per-identity ceilings exist for precisely that reason). Raising the numbers moves the OOM incident RFC-0022 fixed, it does not remove its cause.
- **Cost:** small to try, but it is the one option that does not answer the problem in §1, which is about the shape of the cost, not the number.

### Option C — fold the proxy into the directory — rejected

The directory already resolves every namespace to its current member and already sees the heartbeat's `Appended` list (RFC-0024); it could plausibly relay rows too.

**Why not:** RFC-0018 §2 is explicit and already relied upon by every client: "the directory is never a data hop." It is deliberately kept out of the data path so a directory outage never stops a read that is already resolved, and so its own resource profile (Postgres-backed control-plane metadata) never has to answer for held connections and per-row throughput. Putting row fan-out there breaks a promise every existing client depends on. **Rejected.**

### Option D — fold the proxy into the query tier — rejected

`query/` (`query/cmd/statefs-query`, `query/pkg/query`, `query/pkg/access`) already authenticates tenant callers and already dials members on their behalf for SQL; it could plausibly serve live tails too.

**Why not:** the query tier's isolation model (RFC-0008's four walls, an untrusted-SQL sandbox with its own resource and blast-radius assumptions) is built for short-lived, bounded SQL requests, not held, long-lived streaming connections whose scaling knob is open file descriptors and per-viewer buffers rather than query memory. Sharing the process couples two components with different failure and scaling profiles for no saved cost — a fan-out tier needs none of DuckDB's sandboxing. **Rejected**, though the two could reasonably share an ingress host and TLS certificate as an operational convenience (§6.5).

### Option E — connection sharing inside the client SDK only, no server tier — rejected

Let one process's `client.Client` de-duplicate: if two callers in the same process ask to tail the same namespace, hand both the same underlying connection.

**Why not:** it only helps viewers that already share a process (one agent process, say), which is not the shape of the problem in §1 — many independent viewers (browsers, separate agent sessions) each dialing a member on their own. It does nothing for the namespace whose 200 viewers are 200 separate processes. **Rejected** as an answer to this problem, though it is a reasonable, unrelated micro-optimization the client could still do on its own.

### Comparison

| | A: stream proxy | B: raise caps | C: on the directory | D: on the query tier |
|---|---|---|---|---|
| Member connections for 1,000 viewers of one namespace | ~1 per proxy replica serving it | 1,000 | 1,000 (routed through, not fixed) | 1,000 (routed through, not fixed) |
| New credential to secure | **none**: upstreams ride verified viewer tickets (§6.3.1) | no | n/a | n/a |
| Breaks "directory never a data hop" | no | no | **yes** | no |
| Mixes with an unrelated isolation model | no | no | no | **yes** (RFC-0008) |
| Answers the stated problem (§1) | yes | no | no | no |

### Prior art

- **Fastly's Pushpin / the GRIP protocol**: a reverse proxy that holds long-lived client connections (SSE, WebSocket, long-poll) and lets a lightweight backend publish once per channel; the backend never holds the client connections itself. The shape here is the same, with the member as the lightweight publisher of record and the proxy as Pushpin's role.
- **Redis pub/sub and NATS**: one publish reaches every subscriber through the broker's own fan-out, with no per-subscriber cost on the publisher. The proxy is the broker; the member is the publisher, unaware of how many are subscribed.
- **Our own replication feed** (`replication/server.go`, RFC-0004/0006): the closest internal precedent for "one source, many readers," though it fans out to replicas that each dial the leader directly rather than sharing a proxied connection — the gap this RFC closes for read-only viewers, which the feed's own trust model (a cluster-internal port) makes unsuitable for tenant viewers (RFC-0025 §3 Option D rejected exposing it for exactly this reason).

## 4. Recommendation

**Option A: a dedicated stream-proxy tier**, additive to RFC-0025's live tail, verifying every downstream viewer under its own ticket exactly as a member would, and opening each upstream with a verified viewer's own ticket, never a credential of its own and never the shared cluster token (§6.3.1). This was the recommendation, with the ten design questions answered in §6 and left open where the answer needs a measurement or a decision (§12).

## 5. Rationale

**The insight is the same one RFC-0025 already used once.** A member's own live tail exists because "ask again every two seconds" does not scale with readers; this RFC applies the identical move one hop further out, because "one connection per viewer" does not scale with *viewers of the same thing*. In both cases the fix is: hold the state (a position in the log; now, a fan-out point) once, and serve many callers from that one hold, rather than repeating the expensive part per caller.

**Why the proxy must re-verify every ticket rather than trust its own upstream credential for downstream admission.** A viewer's ticket is the *only* thing that has ever authorized what it may read — never who dialed it. If the proxy admitted any downstream connection once it had itself opened an upstream stream, a namespace's tenant wall would depend on which tier a caller happened to be talking to. Re-verifying downstream, with the same `Verifier` and the same namespace/verb/`exp` checks a member makes, means the proxy can grant no stream a direct member connection would have refused. That single design choice is what makes §6.3.1's answer possible: the upstream needs no authority of its own, because every namespace it reads is one a viewer it just verified is allowed to read — so it borrows that viewer's ticket rather than holding a standing credential.

**Why resume must not rewind the shared upstream stream for one late viewer.** The upstream stream is now shared state across every viewer of a namespace on a given proxy replica; rewinding it for one late joiner would either replay rows every other attached viewer has already seen (breaking `client.Events`'s own "no gap, no duplicate" contract downstream) or force the proxy to buffer full history "just in case," which is the same unbounded-memory shape RFC-0022 exists to forbid. Answering a late joiner with an ordinary paged read — the same route and caps a direct viewer already uses — keeps the shared upstream stream single-purpose (deliver the current head forward) and keeps the catch-up path bounded by caps that already exist and are already trusted (§6.3.3).

**What would change the answer.** If the true bottleneck is measured to be *authentication cost* (MAC verify, replay insert) rather than *held connections*, a cheaper fix is a longer per-namespace read-ceiling exemption at the member, not a new tier; §12 Q1 asks for that measurement before building. If security rules that a proxy signing with a viewer's ticket is not acceptable delegation (§12 Q5), the fallback is a directory-minted, per-namespace proxy ticket issued only against a ticket the viewer just presented — more machinery, same blast radius.

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** Many viewers want the same conversation; the proxy holds it open once and copies it out to everyone watching.

```mermaid
flowchart TB
  viewers["many viewers of the same namespace"] --> proxy["stream proxy: one shared hold"]
  proxy --> member["member: one upstream tail"]
```

**C1 — context.** Who is involved. Omits: the write path, the directory's other routes, replication between members.

```mermaid
flowchart TB
  viewer["viewer: browser, agent, SDK caller"]
  dir["directory: resolve only, never a data hop"]
  proxy["stream proxy"]
  member["member: primary or replica"]
  viewer -->|"GET .../events, ticket + Last-Event-ID"| proxy
  proxy -->|"resolve namespace"| dir
  dir -->|"member address"| proxy
  proxy -->|"one upstream tail per namespace, its own ticket"| member
```

**C2 — containers.** What is added, and where it sits beside the existing pieces. Omits: query and consoles, unaffected.

```mermaid
flowchart TB
  client["client SDK: Events() [unchanged]"]
  member["member: /api/v1/state/{ns}/events [built, unchanged]"]
  proxy["statefs-proxy [proposed]"]
  verifier["ticket verifier: same /auth/ticket/pubkey fetch a member makes [reused]"]
  upstream["upstream manager: one client.Events() call per (namespace, member) [proposed]"]
  fanout["per-namespace fan-out + bounded per-viewer buffers [proposed]"]
  client -->|"direct, unchanged"| member
  client -->|"through the proxy"| proxy
  proxy --> verifier
  proxy --> upstream
  upstream -->|"client.Client.Events, its own ticket"| member
  upstream --> fanout
  fanout -->|"relay"| client
```

**C3 — components.** Inside one proxy replica. Omits: metrics wiring, the resolve cache's own refresh.

```mermaid
flowchart TB
  accept["accept downstream: parse ns, ticket, Last-Event-ID"] --> verify["verify ticket: same Verifier a member holds"]
  verify --> capcheck["proxy caps: downstream slot, per-namespace slot"]
  capcheck --> lookup["find or create this replica's upstream(ns, member)"]
  lookup -->|"position within the fan-out buffer"| attach["attach to live fan-out"]
  lookup -->|"position behind the buffer: late joiner"| catchup["paged read direct to the member, the viewer's OWN ticket and caps"]
  catchup --> attach
  attach -->|"rows/head"| relay["relay to the viewer, bounded per-viewer buffer"]
  relay -->|"buffer full: viewer too slow"| drop["drop this viewer only"]
  upstream_end["upstream ends: moved / EOF / expired"] -->|"re-resolve, reopen"| lookup
  upstream_end -->|"relay the same event downstream"| relay
```

**C4 — a viewer's connect, resume and drop.**

```mermaid
sequenceDiagram
  participant V as viewer
  participant P as stream proxy
  participant D as directory
  participant M as member
  V->>P: GET /api/v1/state/ns/events (ticket, Last-Event-ID)
  P->>P: verify ticket (namespace, verb, exp, MAC, replay)
  alt no free downstream slot
    P-->>V: 503 events_proxy_at_capacity, Retry-After
  else admitted
    P->>P: find or create this replica's upstream(ns)
    alt no upstream yet for ns
      P->>D: resolve ns
      D-->>P: member address
      P->>M: GET .../events (proxy's own ticket, from = fan-out's own start)
    end
    alt viewer's position within the fan-out buffer
      P-->>V: attach, replay buffered rows from Last-Event-ID
    else viewer's position behind the buffer (late joiner)
      P->>M: GET .../state/ns?offset=Last-Event-ID (paged, viewer's own ticket)
      M-->>P: rows up to the buffer's oldest position
      P-->>V: relay those rows, then attach live
    end
    loop live
      M-->>P: rows / head
      P-->>V: relay (bounded per-viewer buffer)
    end
  end
  alt viewer's own ticket expires
    P-->>V: expired, close (this viewer only)
  else viewer too slow (buffer full)
    P-->>V: close (this viewer only, I-3)
  else member sends moved
    M-->>P: moved
    P-->>V: moved (relayed as-is, every viewer of this upstream)
    P->>P: drop cached member address, re-resolve on next open
  end
```

Nothing below C4 changes the engine or the member; the deepest level this design reaches is the proxy's own process, so there is no C5.

### 6.2 Data and formats

The proxy's downstream wire is the **identical** SSE contract RFC-0025 §6.2 defines: `Content-Type: text/event-stream`, the same five event names (`rows`, `head`, `moved`, `expired`, `error`), the same `id:` rule (a position, resumed with `from`/`Last-Event-ID`, no arithmetic), and the same refusal-before-first-byte contract via the same status/`code` shape. A viewer, and `client.Client.Events` in particular, cannot distinguish a proxy from a member by anything in the response.

The proxy adds exactly two refusal codes of its own, before the first byte, in the same `{"error": "...", "code": "..."}` shape RFC-0022 §6.2 already established:

| Status | `code` | Meaning |
|---|---|---|
| 503 + `Retry-After` | `events_proxy_at_capacity` | This proxy replica has no free downstream slot (§6.3.5). Retry, or dial another replica, or fall back to a direct member connection. |
| 503 + `Retry-After` | `events_upstream_unavailable` | The proxy could not resolve or open the upstream for this namespace (the directory is unreachable, or the member refused with its own `events_cap`). Never surfaced as a bare 500. |

### 6.3 Ports and contracts (normative)

#### 6.3.1 The upstream credential (Q1)

**Recommendation: the proxy holds no credential of its own. It opens each upstream with the ticket of a viewer it has just verified for that namespace, and when that ticket nears `exp` it reopens from its last delivered position under another attached viewer's fresher ticket.**

Three options were weighed:

| | (a) a verified viewer's ticket, rotated **(recommended)** | (b) an application identity (RFC-0019) | (c) the cluster token |
|---|---|---|---|
| Can read every tenant's namespaces | yes — only those a viewer of that tenant is watching right now | **no**: an application belongs to one tenant, so a shared proxy would need one per tenant, or a new cross-tenant read grant | yes — and far more (operator plane) |
| New authority created | none | a new service identity, and for (b) to work at all, a cross-tenant read grant | none new, but a new use of the shared cluster credential |
| Blast radius of a compromised replica | the tickets its viewers presented, each ≤ 5 minutes, one namespace, `read` | every tenant the grant spans | the whole fleet |

- **Why (a) is possible.** A ticket travels with every request, and its MAC key is derived from the ticket's own signature (`pkg/ticket/ticket.go:123-143`), so the proxy — like any holder of the ticket — can sign its own upstream request with a fresh nonce. The member checks it exactly as it checks the viewer; the replay cache is keyed by the MAC, so a new nonce is a new request, not a replay.
- **What (a) costs.** The upstream is charged to that viewer's identity at the member (one stream against its `MEMBER_EVENTS_MAX_PER_IDENTITY`, however many others share it), and the upstream reopens at least once per five minutes as tickets rotate. The fan-out buffer (§6.3.3) covers the reopen; viewers see no gap. When the last attached viewer leaves, the upstream closes, so the proxy never holds a stream no viewer is authorized for.
- **MUST NOT** use `pkg/clustercred` on any upstream path (`TestProxyNeverUsesTheClusterToken`, §9). **MUST NOT** use a ticket whose namespace or verb differs from the upstream it opens, or one the proxy has not itself verified.
- **Accepted by the security review, on these conditions (normative):**
  1. **Every upstream request carries `X-Statefs-Via: stream-proxy/<replica>`**, and the member logs it beside the ticket subject. It is a header, not a ticket field: the proxy cannot add to a ticket without the directory's signing key. It is audit only and grants nothing.
  2. **The proxy rotates only to the ticket of a viewer still attached**, and holds no ticket past its viewer's disconnect plus the rotation window. When no attached viewer's ticket remains, the upstream ends. A ticket whose viewer has left is a credential with no principal behind it.
  3. **The proxy fetches the verify key as a member does and refuses to start on a 404** (no open mode), the same wall a later change gives the member.

#### 6.3.2 Downstream ticket verification and MAC key distribution (Q2)

**Recommendation: the proxy builds its own `ticket.Verifier`, exactly as a member does, from the same public key.** `fetchVerifier` (`main.go:407-442`) is not member-specific code; it is "ask the directory for the ticket verify key." The proxy runs the identical fetch at startup (`GET {directoryURL}/auth/ticket/pubkey`) and constructs `ticket.NewVerifier(pub, skew)` itself. Because `MACKey` is derived from each ticket's own signature (`ticket.go:123-143`), there is **no separate MAC secret to distribute between a member and the proxy at all** — every verifier, member or proxy, derives the same per-ticket key from the ticket it is handed, independently, the moment it sees it. This is the answer to Q2 in full: reuse the existing key-fetch verbatim; invent nothing.

A downstream stream ends at its **own** ticket's `exp`, verified by the proxy the moment it is presented, exactly as `stream.run`'s `exp` check does at the member (`events.go:337-341`). It is independent of whichever ticket the upstream is currently using (§6.3.1): the upstream outlives any one viewer's ticket by rotating to another attached viewer's.

#### 6.3.3 Resume across proxy replicas (Q3)

The proxy is stateless across replicas: nothing about a viewer's resume position is pinned to a specific replica, because the position travels with the viewer as `Last-Event-ID`/`from`, exactly as it does against a member today (RFC-0025 §6.2 rule 1). Each replica keeps a small, bounded **fan-out buffer** per namespace it is actively serving (an estimate to start: the last `eventsBatch`-equivalent worth of rows, on the order of the member's own default batch of 256 rows / ~25 KB — to be set by the load drill in §9, not asserted here as measured). A viewer's resume position falls into one of two cases, handled identically whichever replica it lands on:

1. **Within the buffer** — the replica attaches the viewer to the live fan-out and replays whatever of the buffer is at or after the requested position before joining live traffic.
2. **Behind the buffer (a late joiner): subscribe, then backfill.** The replica does **not** rewind its shared upstream stream; that would replay rows to every other attached viewer. In order:
   1. **Attach first.** The viewer joins the live fan-out at once, and its own bounded buffer (§6.3.4) starts collecting live rows from the fan-out's current position `P`.
   2. **Backfill.** Page `GET /api/v1/state/{ns}?offset=<position>` up to `P` straight to the member, signed with **that late joiner's own ticket** (possible for the reason in §6.3.1). It is charged to that viewer and bounded by exactly the caps a direct catch-up read has (RFC-0022's `READ_MAX_ROWS`/`READ_MAX_BYTES`, the block-load budget).
   3. **Deliver the page, then drain the buffer, dropping any row whose position was already delivered.** Every row carries its position, so the seam needs no promise from the shared buffer: rows that arrived while the page was being read are in the viewer's own buffer, and duplicates are removed by position.

   If the viewer's buffer fills during the backfill, it is dropped (§6.3.4) and reconnects from its last delivered id. No proxy ever buffers a namespace's full history. A fresh replica, or one that just restarted, treats every reconnecting viewer as a late joiner until its fan-out has run long enough to serve live attaches.

#### 6.3.4 Back-pressure (Q4)

**MUST: the upstream reader never waits on a downstream.** The member bounds a tail's send buffer at 64 KiB and drops a reader that stops reading (RFC-0025 I-5, a later change), and a proxy replica *is* that reader. If one slow viewer could stall the goroutine reading the upstream, the member would drop the whole upstream and every viewer with it. So the upstream read loop only ever does non-blocking sends into per-viewer bounded buffers, and drops the viewer whose buffer is full.


Every downstream viewer gets its **own bounded buffer**, fed by the fan-out broadcaster; the write to the viewer's own connection runs under a write deadline exactly as `stream.writeFrame` does at the member (`events.go:436-451`). When a viewer's buffer is full — its connection cannot keep up with the namespace's rate — the proxy **drops that one viewer**, closing its connection, rather than either blocking the broadcast to every other viewer of that namespace or growing the buffer without bound. This is RFC-0022's rule applied one tier out: **refuse (here: disconnect), never queue.** A dropped viewer reconnects and resumes from its last delivered id (§6.3.3), which may make it a late joiner if it was gone long enough — never a silent gap, because a viewer that cannot be given every row in order is disconnected rather than given a hole in the sequence (preserving RFC-0025 I-1's "no gap, no duplicate" one hop further out).

A starting size for the per-viewer buffer (an estimate — unmeasured, to be set by §9's drill, not a claim about built behavior): a small fixed number of in-flight `rows` events (for example, 4), on the same order as the member's own single-batch-at-a-time discipline (RFC-0025 §6.2 rule 4). The number that matters is not the exact figure but the property: **fixed and small**, never grown under pressure.

#### 6.3.5 Caps and refusal (Q5)

New knobs, in the shape RFC-0025's own are (`PROXY_` prefix, mirroring `MEMBER_EVENTS_` naming):

| Knob | Meaning | Refusal |
|---|---|---|
| `PROXY_DOWNSTREAM_MAX` | Total viewer connections one proxy replica will hold — bounded by file descriptors and the per-viewer buffers of §6.3.4 | 503 `events_proxy_at_capacity` + `Retry-After` |
| `PROXY_DOWNSTREAM_MAX_PER_NAMESPACE` | Mirrors the member's own per-namespace fairness cap, at the proxy | 503 `events_proxy_at_capacity` + `Retry-After` |
| `PROXY_UPSTREAM_MAX` | Distinct (namespace, member) upstream subscriptions one replica will hold at once | 503 `events_upstream_unavailable` + `Retry-After` for any NEW namespace past this bound; already-open namespaces are unaffected |

**The capacity math:** upstream count at one replica is exactly the number of *distinct namespaces* that replica is actively serving (never per viewer); downstream count is bounded by `PROXY_DOWNSTREAM_MAX`, which in turn is sized against file descriptors and `PROXY_DOWNSTREAM_MAX × per-viewer buffer size` in memory — the same shape RFC-0022 §6.2 rule 4 already charges the member's own tail batches against its read budget, applied here to the proxy's own process memory instead.

**A ceiling this design must name plainly, found by reading `events.go` rather than assumed: `MEMBER_EVENTS_MAX_PER_IDENTITY` (default 64, keyed by the verified ticket *subject*, `streamSlots.byWho`, `events.go:53,90,141-146`).** Under §6.3.1(a) each upstream is charged to the viewer whose ticket opened it, one stream per namespace, so this cap binds exactly as it would for that viewer going direct — one identity watching more than 64 namespaces on one member is refused either way. A shared proxy identity (option (b)) would instead have hit it at 64 namespaces per member for *everyone*; that is one more reason against (b). A security review proposed a proxy-sized bucket at the member. It is not needed under (a): the upstreams of different namespaces are charged to different viewers' subjects, and a rotation moves the charge to the next viewer. Revisit it only if the §9 drill shows one subject fronting more than 64 namespaces on one member through the proxy.

**Two cap edges, named:**
1. **A viewer's own slot pays for the upstream.** The ticket that opens or rotates an upstream spends that viewer's `MEMBER_EVENTS_MAX_PER_IDENTITY` slot. A viewer who also tails other namespaces directly can reach its own 64 through a proxy it never chose. The proxy SHOULD rotate onto the attached viewer with the fewest upstreams it already holds under that subject (it knows its own count; it cannot see the member's). When the member refuses with `events_cap`, it rotates to the next attached viewer before giving up.
2. **The member's per-namespace cap now bounds proxy replicas, not viewers.** `MEMBER_EVENTS_MAX_PER_NAMESPACE` (32) is how many replicas can each hold an upstream for one namespace on one member. That is the Q2 multiplier. The guaranteed bound is `distinct namespaces × replicas serving each`. **Namespace-consistent routing** at the proxy's load balancer (hash the namespace path) keeps it near 1, and it is an optimisation, not a correctness requirement.

#### 6.3.6 Relationship to RFC-0026 and namespace multiplexing (Q7) (normative)

RFC-0026 §6.2.2 fixes a ticket to exactly one namespace and, in its own non-goals, declines cross-namespace multiplexing on one socket "the same bound the ticket already has." This RFC keeps the identical bound for the same reason: **one downstream connection, whether to a member, to RFC-0026's socket, or to this proxy, carries one namespace**, because there is no authorization model in the tree today under which one connection could hold several tickets' worth of claims at once. A viewer wanting several namespaces opens several downstream connections to the proxy, exactly as it would open several to a member directly. This RFC does not propose to change that; if RFC-0026's own per-frame model is ever extended to open several logical channels over one physical connection, revisiting multiplexing at the proxy becomes that RFC's decision to make, not this one's.

The proxy is **read-only** and has no relationship to RFC-0026's write path beyond sharing the ticket and MAC verification machinery (§6.3.2); a producer that also wants to write still dials a member or (once built) a namespace socket directly.

### 6.4 State and concurrency

- **Per (namespace, member) upstream:** one goroutine per active upstream, holding `client.Client.Events`'s own connection, a small ring buffer of recently-shipped rows (the fan-out window, §6.3.3), and a reference count of attached downstream viewers. The upstream is torn down when its reference count reaches zero; a new viewer for that namespace either attaches to a live upstream or, finding none, starts one (a lock-guarded "find or create," the same shape `streamSlots.acquire` uses at the member).
- **Per downstream viewer:** one goroutine owning the HTTP response, fed by a small bounded channel from the fan-out; a full channel means a drop (§6.3.4), never a block that could stall the broadcaster feeding every other viewer.
- **No lock is held across a network write**, matching the member's own discipline (`events.go`'s package comment: "no lock held across a write").
- **Cancellation** is the request context, as at the member: a viewer that goes away ends its own goroutine at the next delivery attempt.

## 7. Invariants and failure modes

**Invariants**

- **I-1 — no stream the proxy grants is wider than a direct member stream would be.** A viewer's ticket is re-verified at the proxy under the identical namespace/verb/`exp`/MAC rules a member checks (§6.3.2); the proxy never widens the tenant wall.
- **I-2 — a downstream viewer never outlives its own ticket, independent of the upstream's lifetime.** The proxy may hold one upstream open across many downstream tickets' `exp`; each downstream connection still ends at its own (§6.3.2).
- **I-3 — refuse or drop, never buffer without bound, at either tier.** The proxy's own downstream admission is 503 at capacity (§6.3.5); a slow viewer already admitted is dropped, never queued behind a growing buffer (§6.3.4) — the same rule RFC-0022 keeps at the member, applied one tier out.
- **I-4 — no gap, no duplicate, across a viewer's own resume.** Whichever proxy replica answers a reconnect, the viewer's position is honored exactly, either from the fan-out buffer or by a paged catch-up read (§6.3.3); a viewer that cannot be given every row in order is disconnected, never handed a hole.
- **I-5 — nothing existing changes.** A member's routes, caps and refusal contract are untouched; a viewer may always dial a member directly; the proxy is optional infrastructure a viewer opts into.
- **I-7 — the upstream reader never blocks on a viewer.** A full per-viewer buffer drops that viewer; the upstream keeps reading, so the member never drops a shared upstream for one slow viewer (§6.3.4).
- **I-6 — the proxy holds no authority of its own.** Every upstream request is signed with a ticket a viewer presented for that namespace and the proxy verified; never the fleet cluster token, never a service identity (§6.3.1).

**Scenarios**

- **S1 — a viewer reconnects to a different proxy replica.** Its `Last-Event-ID` travels with it; the new replica either has its own live fan-out for that namespace (attach) or does not (late joiner, paged catch-up). **I-4** holds regardless of which replica answers.
- **S2 — a slow viewer.** Its per-viewer buffer fills; the proxy closes its connection. Every other viewer of the same namespace is unaffected. **I-3.**
- **S3 — the upstream member restarts or fails over.** The proxy's `client.Client.Events` call ends (EOF or `moved`); the proxy re-resolves the namespace through the directory and reopens the upstream from the last position its fan-out delivered — **viewers do not see the member's own restart or switchover at all**, beyond a brief pause in the `head` heartbeat, because the proxy absorbs the reconnect on their behalf. **I-4, I-5.**
- **S4 — a proxy replica restarts.** Every viewer it held sees its connection end cleanly; each reconnects (to any available replica, or falls back to a direct member connection) with its own last id. The new replica, holding no fan-out buffer yet for that namespace, treats every reconnecting viewer as a late joiner (§6.3.3) until its own buffer has run long enough to serve live attaches. No row lost, none duplicated. **I-4, I-5.**
- **S5 — the member sends `moved`.** The proxy relays the identical `moved` event to every viewer attached to that upstream (their own client libraries already know to treat it as "reconnect from the last id," RFC-0025 §6.2 rule 5) and, on its own account, drops its cached member address and re-resolves before opening the next upstream for that namespace. **I-1** is untouched: `moved` carries no row data.
- **S6 — a downstream viewer's own ticket expires mid-stream.** The proxy emits `expired` to that one viewer and closes only its connection; every other viewer of the same upstream is unaffected. **I-2.**
- **S7 — a burst under load (the drill's target, §9): 10,000 viewers across 50 namespaces.** Upstream count stays at `50 × (replicas serving each namespace)`, never at 10,000; each viewer's own admission is independent (§6.3.5); a burst of rows fans out from each upstream's own buffer without any per-viewer re-read of the member. This is the property §9's drill exists to prove, not a measured result recorded here.

## 8. Cross-cutting considerations

- **Durability and recovery:** none affected. The proxy acknowledges nothing and holds no retention floor; a lost upstream or downstream connection costs only a reconnect (§7 S3, S4). A row reaches a viewer only once it was already readable through the member's own paged read.
- **Replication and consistency:** unchanged. The proxy's upstream sees whatever position the member it dialed is at — primary or replica, same as a direct viewer would (RFC-0025 §8).
- **Compatibility:** purely additive. A viewer may always dial a member directly; the proxy is new, optional infrastructure with its own opt-in address. No wire format, ticket format, or member route changes. Rollback is simply not routing viewers at the proxy — nothing to un-deploy on the member or engine side.
- **Security and tenancy:** the new trust boundary is the proxy process itself, holding only tickets its viewers presented (§6.3.1, never the cluster token, never a service identity) and independently re-verifying every downstream ticket under the same rules a member applies (§6.3.2, I-1). A compromised proxy replica can read only the namespaces its current viewers are authorized for, at `read`, for at most those tickets' remaining five minutes — the union of its viewers' sessions, and nothing a viewer could not already read.
- **Operability:** new metrics, mirroring RFC-0025's own naming with a `proxy_` prefix: `proxy_upstream_streams_open` (by namespace, by member), `proxy_downstream_streams_open` (by namespace), `proxy_downstream_refused_total`, `proxy_downstream_slow_closes_total`, `proxy_catchup_reads_total`, `proxy_upstream_reconnects_total`. An operator whose proxy is at `PROXY_DOWNSTREAM_MAX` sees the refusal counter rise while direct member connections keep working.
- **Performance and resources:** the proxy trades member connections for its own process's file descriptors and per-viewer buffer memory (§6.3.4, §6.3.5) — a cost that scales with viewers per replica rather than with members. The measurement that will confirm the trade is worth it is §9's drill: member `events_streams_open` and CPU before and after the same viewer load moves behind the proxy.

## 9. Test plan

- **Oracles (proxy):**
  - `TestProxyGrantsNoStreamAViewerCouldNotOpenDirectly` — I-1, a ticket for another namespace or an expired ticket is refused identically to the member's own answer.
  - `TestProxyDownstreamEndsAtItsOwnTicketExpiry` — I-2, independent of the upstream's own lifetime.
  - `TestProxyResumesExactlyAcrossReplicas` — I-4, a viewer's `Last-Event-ID` honored whichever (simulated) replica answers, including the late-joiner paged-catchup path.
  - `TestASlowViewerIsDroppedNotBuffered` — I-3, with a reader that stops reading.
  - `TestProxyRefusesPastItsOwnDownstreamCap` — 503 `events_proxy_at_capacity` + `Retry-After`.
  - `TestProxyNeverUsesTheClusterToken` — I-6, a static check that the upstream credential path never touches `pkg/clustercred`.
  - `TestGoingDirectToAMemberIsUnaffected` — I-5, the existing RFC-0025 client oracles pass unchanged against a member with no proxy in front of it.
- **Drills:** a kind rig extending RFC-0025's own (`make smoke-events-kind`) with a new `make smoke-stream-proxy-kind`: several proxy replicas in front of several members, and the load target §7 S7 names — **10,000 viewers across 50 namespaces** — as the number this drill exists to prove, not a claim made here about built behavior. Assertions: member `events_streams_open` stays near the namespace count the proxy is serving on that member, not the viewer count; no member exceeds its memory budget; no row lost or duplicated across a forced proxy-replica restart and a forced member failover during the run.
- **Gate:** none — not a phase exit, additive infrastructure alongside RFC-0025.

## 10. Delivery

1. The upstream manager and its oracles (find-or-create, fan-out buffer, late-joiner catch-up), behind a `PROXY_UPSTREAM_MAX=0`-style off switch: lands green, nothing deployed yet.
2. The downstream listener: ticket verification (reusing `pkg/ticket`'s `Verifier` unchanged), per-viewer bounded buffers, the refusal contract of §6.2.
3. Upstream ticket rotation (§6.3.1): reopen from the last delivered position under another attached viewer's ticket before `exp`; close when none remain. `TestProxyNeverUsesTheClusterToken` as a standing check.
4. The kind drill of §9, including a forced member failover and a forced proxy-replica restart mid-run.
5. One viewer (an agent client, or a console) pointed at the proxy instead of a member, behind its own opt-in, with the direct path kept as the default until the drill's numbers are in.

Each step lands green before the next; every step through 4 is reversible by simply not deploying the proxy tier.

## 11. Consequences

- A popular namespace's viewer count stops being bounded by any one member's connection ceiling; it is bounded by however many proxy replicas are run, which is a knob operated independently of member sizing.
- A member failover or restart becomes invisible to a viewer behind the proxy (§7 S3) — a resilience improvement that falls out of the design rather than being its stated goal.
- A second tier now exists to run, secure, and watch: no new credential (§6.3.1), but new metrics (§8) and a new failure surface (a proxy replica itself going down, §7 S4).
- Going direct to a member stays available and unchanged forever; nothing here is a one-way door.

## 12. Open questions

- **Q1 (product).** Is the actual pain point *held connections* (this RFC's target) or *per-request authentication cost* (MAC verify, replay-cache insert)? If it is the latter, a longer per-namespace read-ceiling exemption at the member might be the cheaper fix and this tier may not be needed yet. No measurement exists for either today.
- **Q2 (engine) — answered:** yes to namespace-consistent routing (hash the namespace path) as an optimisation; `distinct namespaces × replicas` is the guaranteed bound, and the per-namespace cap bounds replicas (§6.3.5).
- **Q3 (engine) — answered:** rotate at `exp − 30 s`. If no fresher attached ticket exists, the upstream ends and reopens on the next viewer's reconnect **from the fan-out's last delivered position** (`Last-Event-ID`), never from 0. That is RFC-0025 §6.2 rule 1, carried up one tier.
- **Q4 (product).** Placement: is one proxy tier shared across all groups, or one per group? This RFC assumes one tier that resolves any namespace via the directory (§6.1 C1), since nothing about the proxy is group-specific — it is a client of each group's members, exactly as any viewer already is.
- **Q5 (security) — answered 2026-09-25:** the delegation is acceptable. A ticket is a bearer capability, and the proxy already sees it as the verifier. The conditions are in §6.3.1.

## 13. Future work

- **Cross-namespace multiplexing**, if RFC-0026's per-frame authorization model is ever extended to carry several logical channels over one connection (§6.3.6); not before then.
- **Sharing a TLS host/ingress with the query tier** as an operational convenience (§3 Option D), without sharing its process or isolation model.
