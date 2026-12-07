# P3 — Replication library + gRPC (live phase doc)

- **Status:** ✅ COMPLETE (released as statefs v0.2.0) (started 2026-07-03). Built as we go — design first,
  work-log appended per commit.
- **Repo/branch:** `statefs` · `feat/replication-lib` (branched from `main@3c807bb`).
- **Design refs:** [replicafeed-grpc-protocol](../rfcs/cluster/RFC-0006-replicafeed-grpc-protocol.md)
  (wire contract), [replica-feed](../rfcs/cluster/RFC-0004-replica-feed-protocol.md) (semantics),
  RFC-0002 §Module layout (one module; `coord` leaf), tracker §3-P3 + §4 (test gate).

## Goal (one line)
Take the P2 in-process loop (cursor → apply → marks → floor) **onto the network**:
a `ReplicaFeed` gRPC server on the primary, a feed client on the replica — with the
churn test re-passing **over gRPC** as the exit gate.

## Setup
- Same single Go module (`github.com/quantumwake/statefs`) — new packages only:
  - `pkg/coord` — **leaf**: marks board, floor math, term types. Stdlib-only,
    enforced by a boundary test (clusters import this and stay CGO-free).
  - `pkg/replication` — data plane: feed server + client; imports `coord`,
    `pkg/storage` (engine), gRPC.
- New deps (module-level): `google.golang.org/grpc`, `google.golang.org/protobuf`.
  Pruning keeps them out of `coord` importers.
- Proto: `proto/replicafeed/v1/replicafeed.proto` → generated into
  `pkg/replication/replicafeedpb` (protoc + protoc-gen-go/-go-grpc; availability
  checked at setup — see work-log).

## Design decisions (made at phase start)

| # | Decision | Rationale |
|---|---|---|
| P3-D1 | **Wire payload = WAL TLV re-encode** (`wal.EncodeRecord` bytes in the message; replica decodes with `wal.DecodeRecord`) | schema-exact by construction (the TLV codec exists precisely to preserve engine types); one encode on ship; raw-frame passthrough is a later optimization, not a correctness need |
| P3-D2 | **Namespace-scoped streams** (`Subscribe(namespace, from, term)`) — one stream per namespace, not one multiplexed per-node_id stream | maps 1:1 onto the engine's per-namespace cursor; v1 has few namespaces. **Deviation from the wire doc's node_id framing** — multiplexing many namespaces over one peer stream is a P5/P9 aggregation layer, recorded there |
| P3-D3 | **Batch message** (`AppendBatch{namespace, start_position, repeated bytes records}`) instead of one entry per record | per-record messages are chatty; positions inside a batch are implicit (`start_position + index`) since 1 record = 1 row |
| P3-D4 | **Term plumbing thin**: server holds a `term` set by its host; stale term → `FAILED_PRECONDITION` + current term. No arbiter yet | the arbiter is P4; the fencing *seam* must exist now so P4 only wires authority, not new paths |
| P3-D5 | **Marks = client-stream** `ReportMarks`; floor controller lives server-side (board → `SetReplicationFloor`) | matches the contract doc; per-mark responses not needed (stale term ends the stream with an error) |
| P3-D6 | **Engine gains exported `Head(ctx, ns)`** | the server (handshake) and promotion (P5 flush-and-lead) need the live head; only `logicalRowCount` (private) provides it |
| P3-D7 | Namespace discovery is **out of scope** — the caller tells the client which namespaces to follow | discovery belongs to the node/directory wiring (P5); the lib stays mechanism-only |
| P3-D8 *(review 07-04)* | **`needs_bootstrap` = throwaway-cursor probe**: server runs `OpenReplicaCursor(ns, follower_head).Next(1)` — `ErrBelowWatermark` ⇒ bootstrap; rows or at-head ⇒ streamable | zero new engine surface; one-row probe cost; an exported `RetainedStart()` can replace it later if the probe ever shows up in profiles |
| P3-D9 *(candidate feature, 07-04)* | **Two subscriber modes**: `mode=replica` (Board-registered → anchors the floor, promotable) vs `mode=consumer` (**never enters the Board** → zero floor/retention impact; owns its local offset; on `ErrBelowWatermark` it backfills from sealed blocks at its offset, then resubscribes). Handshake gains a `mode` enum when built; the server's only branching is "Board-register iff replica" | the realtime-analytics / a pub/sub broker consumer face over the same feed — cheap because the queryable log doubles as the backfill path; v1 implements `replica` only |

### Byte bounds on the ship path (SR-7) — merged, commit `a9436ffc`, released in v0.5.28

Shipped batches were bounded by ROW COUNT only (`MaxBatch` 4096) against
gRPC's 4 MiB default receive limit. At ~4.5 KB/row that is an ~18.7 MB
message the follower can never receive: both ends loop, the leader's memory
grows, and a follower can sit at zero rows indefinitely. Reproduced on a kind
rig 2026-09-19; the regression test is `replication/limits_test.go`.

| # | Decision | Rationale |
|---|---|---|
| P3-D10 | **`ServerOptions.MaxBatchBytes`** (default 2 MiB) bounds the SERIALIZED size of each `AppendBatch`. One cursor pull ships as one or more consecutive messages; a row too big for the budget rides alone. Positions stay implicit (P3-D3): message *k* starts at the pull's base plus the rows already sent, so a follower that applies some messages and drops resumes at exactly the next row | the receiver's limit is the constraint, so the sender must measure what the receiver measures. 2 MiB also sits under gRPC's stock 4 MiB, so a NEW leader can still feed an OLD follower during a rolling upgrade |
| P3-D11 | **`ServerOptions.MaxPullBytes`** (default = `MaxBatchBytes`) sizes each `cursor.Next` from the average encoded row size measured so far; `MaxBatch` becomes the ceiling of that calculation, not the bound | a row count is not a memory bound. On the catch-up path the cursor decodes out of a WAL file, so 4096 rows of 256 KiB is ~1 GiB resident per stream, per follower — the same failure one level up from the message size. Residual: the FIRST pull of a stream has no measurement and asks for 16 rows blind, and growth is damped to 4x per pull; only a byte-aware cursor would make the bound hard |
| P3-D12 | **`replication.MaxMessageBytes` = 16 MiB**, applied at every feed dial (`DialOptions`) and serve (`GRPCServerOptions`) site. A row that cannot fit one message ends the stream with `ResourceExhausted` naming its position, after the rows before it have shipped; the leader logs it once per 5 minutes | refuse, never queue: a client that misbehaves must not crash the server. The member's 8 MiB append body cap maps to at most ~15.9 MiB of WAL TLV (measured 1.70x, arithmetic worst case ~1.89x); the ENGINE has no row limit at all, so an embedder can still create a row no feed can ship — it stops replication loudly at a named position instead of wedging |
| P3-D13 | **Follower reconnect backoff is exponential and jittered** (floor `ReconnectBackoff` 200 ms, doubling to `ReconnectBackoffMax` 10 s, equal jitter), reset to the floor the moment a batch is applied | a fixed 200 ms retry meant a permanently-failing namespace re-attempted ~5x/s per follower, each attempt costing the leader a full pull. Reset-on-progress keeps a healthy follower's recovery prompt: it only grows for a stream that gets nowhere |

**Still open after this change**: a follower parked on an unshippable row
retries forever and never replicates past it. The condition is visible (leader
`Error` log, the follower's head stops at the named position, the leader's
`Mark` for that member stops with it), but no promotion check consults lag.

### Review/validation notes (2026-07-04, step-by-step review of P3.1)
- `Position = int64` is an **alias** on purpose (no casts against engine rows);
  `Term` is declared-ahead for P3.2/P4 — part of the contract, not dead code.
- `Head()` lives in `replica_cursor.go` (the replication-facing engine surface),
  not `engine.go` — cohesion choice, recorded.
- `AppendBatch.namespace` is redundant with the subscription on purpose:
  self-describing entries are a prerequisite for later per-peer multiplexing.
- Leaf rule is enforced (import-parsing test), not conventional.

## Internals (as designed)

```
pkg/coord   (leaf, stdlib only — boundary-tested)
  board.go      Board: per-namespace {member → written}; Report() → floor
                (min over members); Evict(member) un-sticks the floor;
                floor monotonic here AND engine-side (belt+braces)
  types.go      Member, Term, Position

pkg/replication
  server.go     FeedServer (implements ReplicaFeed):
                  Handshake  → {term, head, needsBootstrap (from ErrBelowWatermark probe)}
                  Subscribe  → loop: cursor.Next → AppendBatch (term-tagged);
                               at head: poll + Heartbeat entries
                  ReportMarks→ board.Report → engine.SetReplicationFloor
  client.go     FeedClient: Handshake → Subscribe(from = own durable head) →
                  AppendAt per batch → mark stream (written after apply);
                  reconnect w/ backoff; stale term → Fenced state, returns
  replicafeedpb/  generated proto
```

## Test gate (tracker §4 tiers)
- [ ] Seam: coord board unit tests (report/min/evict/monotonic); boundary test.
- [ ] Integration: **churn-over-gRPC** — the P2 churn scenario with the wire in the
      middle (bufconn; generator + 2 replica clients; outage = client stop/restart;
      same oracles: contiguity, exact counts, redelivery>0 deduped, retained→0).
- [ ] Bench: cursor catch-up throughput, AppendAt overhead vs Append, gRPC ship
      throughput (rows/s) — Makefile target.

## Diagrams — the P3 as-built view

> The [wire-contract doc](../rfcs/cluster/RFC-0006-replicafeed-grpc-protocol.md) keeps the
> original C2/C3 and lifecycle diagrams; **where they disagree with these, THESE
> are current** (P3-D1..D8 deviations). Platform-wide context: [ARCHITECTURE-C4](../cluster/ARCHITECTURE-C4.md).

### Component block (C3) — the two packages in place

```mermaid
flowchart LR
  subgraph pn["PRIMARY node process"]
    subgraph rs["pkg/replication - server side"]
      fs["FeedServer<br/>term-checked RPCs"]
      sess["Session per namespace+member<br/>owns one ReplicaCursor"]
      fc2["floor controller<br/>board min to engine"]
    end
    subgraph cds["pkg/coord (leaf)"]
      bd["Board per namespace<br/>member to written mark"]
    end
    pe["engine [P2 seams]<br/>ReplicaCursor / Head /<br/>SetReplicationFloor / retention"]
  end
  subgraph rn["REPLICA node process"]
    subgraph rc["pkg/replication - client side"]
      cl["FeedClient<br/>handshake, subscribe, reconnect"]
      ap["apply loop<br/>AppendAt per batch"]
      mk["mark reporter<br/>written after apply"]
    end
    re["engine [P2 seams]<br/>AppendAt / Head"]
  end
  sess --> pe
  fs --> bd
  bd --> fc2 --> pe
  cl -->|"gRPC: Subscribe stream"| fs
  mk -->|"gRPC: ReportMarks stream"| fs
  ap --> re
  cl --> ap --> mk
```

### Process boundary — what is cross-process and what is not

The two subgraphs above are **separate OS processes on (normally) separate
machines**. Only the **three RPCs cross that boundary** — Handshake, Subscribe
(server-streamed entries), ReportMarks (client-streamed acks) — over gRPC/HTTP-2/TCP.
Every other arrow is an in-process function call (Session→cursor→engine on the
leader side; apply→AppendAt→engine on the follower side; Board and floor controller
live in the leader's memory).

| Fact | Consequence |
|---|---|
| **Roles, not node types.** Every node process embeds BOTH halves: server for namespaces it leads, client for namespaces it follows (with RF=3 over 8 nodes, one process typically does both at once) | "primary"/"replica" describe a node's relationship to *one namespace*; P4's directory decides which half is active per namespace |
| **Follower-initiated (pull).** The leader never dials followers | one-directional connectivity (replica→primary) — simple k8s network policy; a partitioned leader has nothing in flight to reconcile |
| **The hop is the only unreliable link** — drops, redelivery, stale leaders | every defense sits exactly there: term stamps (fencing), AppendAt position-dedup (redelivery), resume-from-own-engine (no trust in remote state) |
| **Order:** HTTP/2 preserves it within a stream; nothing preserves it across stream restarts | position arithmetic (`from`, `start_position`) is the cross-restart order, not the transport |
| **bufconn test gate** = same code, fake wire | the boundary is exercised in-process without ports; the compose/kind rig (P1/P6) exercises the real one |

### Entity model — runtime objects and wire messages

```mermaid
classDiagram
  class FeedServer {
    term
    engine
    boards per namespace
    Handshake()
    Subscribe() stream
    ReportMarks() stream
  }
  class Session {
    namespace
    member
    position
    cursor
  }
  class Board {
    marks member to written
    Report() floor
    Evict() floor
    Floor()
  }
  class FeedClient {
    member id
    engine
    Run(namespace)
  }
  class Engine {
    OpenReplicaCursor()
    AppendAt()
    Head()
    SetReplicationFloor()
  }
  FeedServer "1" --> "n" Session : one per namespace+member
  FeedServer "1" --> "n" Board : one per namespace
  Session --> Engine : cursor.Next
  Board --> Engine : SetReplicationFloor(min)
  FeedClient --> Engine : AppendAt, Head
  FeedClient ..> FeedServer : Handshake, Subscribe, ReportMarks
```

Wire messages (entity view of the proto — fields in `replicafeedpb/replicafeed.proto`):

| Message | Carries | Key rule |
|---|---|---|
| `HandshakeRequest` | ns, member, term, follower head | head is count-style (next position needed) |
| `HandshakeResponse` | leader term, leader head, `needs_bootstrap` | bootstrap decided by the P3-D8 cursor probe |
| `SubscribeRequest` | ns, member, term, `from` | `from` = first position wanted |
| `FeedEntry` | term + (`AppendBatch` \| `Heartbeat`) | every entry term-stamped (fencing) |
| `AppendBatch` | ns, `start_position`, repeated TLV records | row k is at `start_position + k` (1 record = 1 row) |
| `Heartbeat` | leader head | idle signal + lag observability |
| `MarkReport` | ns, member, term, **written**, heard | **written anchors the floor; heard never does** |
| `MarkAck` | term | stream end only; stale term ends with error |

### Entity glossary — what each thing is, holds, and why

Plain-language vocabulary first (normative definitions live in
[replica-feed §glossary](../rfcs/cluster/RFC-0004-replica-feed-protocol.md) and
[§Terminology](../rfcs/cluster/RFC-0004-replica-feed-protocol.md)):

| Value / concept | In one line |
|---|---|
| **Member** | a follower's identity (instance id) — the key marks are filed under |
| **Term** | the leadership generation number. Solves exactly one problem: two nodes both believing they lead (failover with a live old primary) — a stale term makes the deposed one's messages refusable. Checked **at the RPC door only**; the Board never sees it. Declared in `coord` purely as shared vocabulary (P4's arbiter assigns, the lib checks) |
| **Position** | absolute row number in a namespace's log; count-style (`head` = total rows = next needed) |
| **written mark** | "I have durably saved up to here" — the only mark that may move the floor |
| **heard mark** | "I have received up to here (memory)" — observability/read-routing only |
| **floor** | min(written) over the group — the "everyone has it" line that lets retained WAL be pruned |

Runtime entities, each in the same four parts:

**`FeedServer`** *(pkg/replication, runs on the primary)*
- **Is:** the single door through which followers get the log — the gRPC service implementing Handshake / Subscribe / ReportMarks.
- **Holds:** the current **term** (set by its host; the arbiter wires this in P4), the engine handle, one **Board per namespace**, and the live **Sessions**.
- **Why it exists:** fencing must be enforced *at the door* — every RPC is term-checked in one place — and someone must own the boards so marks have a home that outlives any single connection.
- **Associations:** owns 0..n Sessions (one per namespace+member stream); owns one Board per namespace; *reads* the engine (cursor, `Head`, the D8 probe); *writes* the engine only through the floor controller (`SetReplicationFloor`).

**`Session`** *(pkg/replication, server side)*
- **Is:** one follower's live subscription to one namespace — the unit of streaming work.
- **Holds:** namespace, member, the term it subscribed under, its current send position, and exactly **one `ReplicaCursor`**.
- **Why it exists:** isolation and backpressure. gRPC flow control paces each stream independently, so one slow follower slows only its own session; a follower dying kills its session and nothing else.
- **Associations:** belongs to FeedServer; **dies with the stream** — nothing durable lives here. The only thing that survives a session is the follower's position, and that is *the follower's* to bring back (it re-handshakes with its own durable head).

**`Board`** *(pkg/coord — the leaf)*
- **Is:** exactly what it sounds like — `{member → written position}` for one
  namespace, plus `min()`. A scoreboard, ~60 lines. **There is nothing more to it**;
  the design is in what it *refuses* to hold: no terms (authority is the RPC door's
  concern, never the Board's), no heard marks, no connection state, no roster
  authority.
- **Why per namespace (forced, not chosen):** positions are namespace-local — row
  500 in ns A and row 500 in ns B are unrelated numbers — and the floor is a
  per-namespace value gating that namespace's WAL pruning. The min() must be
  per-namespace regardless; per-ns Board objects vs one `(ns,member)`-keyed map is
  an implementation detail with identical semantics (per-ns just scopes the lock
  and the min naturally).
- **Why it exists at all:** it is the micro-quorum's memory — the floor is computed
  here, group-internally, so per-ack traffic never touches Postgres/etcd
  (RFC-0003 §5). Per-member monotonicity here is the first of the two belts that
  keep the floor from regressing.
- **Associations:** written by the ReportMarks handler; read by the floor
  controller. **Deliberately outlives connections:** a member that disconnects
  keeps its mark, so the floor stays held and retained WAL keeps covering it —
  exactly what lets an outaged replica resume from WAL instead of bootstrapping.
  Removing a member is an **explicit `Evict`** (an arbiter/policy act, P4/P7),
  never a disconnect side-effect. The authoritative *roster* lives in the
  directory (P4); the Board is the live position view.
- **Rule of thumb:** positions answer *"how far?"* (the Board's whole job); terms
  answer *"who may speak?"* (the door check). They never mix.

**Floor controller** *(pkg/replication, thin glue)*
- **Is:** the one-way valve from Board to engine: on every mark, recompute min and call `SetReplicationFloor`.
- **Holds:** nothing durable.
- **Why it exists:** keeps the Board pure/leaf (no engine import — the boundary test depends on this) while still making marks *do* something. Also the natural seat for P7 policies (durability roster: only fsync members count; evict-after-grace).
- **Associations:** Board → engine. The engine's own floor monotonicity is the second belt.

**`FeedClient`** *(pkg/replication, runs on the replica)*
- **Is:** the replica-side driver: resolve → handshake → subscribe → apply → report, with reconnect/backoff.
- **Holds:** its member id, the replica engine handle, and per-namespace loop state (position, backoff, fenced flag) — all reconstructible.
- **Why it exists:** replica autonomy. Its resume position comes from **its own engine** (`Head()` = what it durably has), never from server memory — which is why a crashed replica self-heals: reconnect, re-handshake with the truth on its own disk.
- **Associations:** speaks the three RPCs to FeedServer; writes its engine only via `AppendAt` (the idempotency boundary — redelivered overlap is skipped by position arithmetic); its mark reporter closes the loop back to the Board.

**Apply loop & mark reporter** *(inside FeedClient)*
- **Are:** the two halves of the client's duty cycle — apply a batch durably, then say so.
- **Hold:** the written (post-`AppendAt`) and heard (post-receive) positions.
- **Why split:** the gap between them is the *at-risk window* the whole marks design exists to manage — written may only be reported **after** the apply returns at the replica's own durability level; reporting heard as written would let the primary prune WAL a crashing replica still needs (the erase rule).
- **Associations:** apply loop → replica engine (`AppendAt`); mark reporter → FeedServer (`ReportMarks`) → Board → floor.

**`ReplicaCursor`** *(engine, P2 — consumed here)*
- **Is:** the read side of the log: ordered records from any position, tailing the live head.
- **Holds:** namespace + position only. No fds of its own; it reads through the RCU segment view and the retained list.
- **Why it exists:** one uniform path for catch-up and live-tail, so the Session has no modes; `ErrBelowWatermark` is its single "data no longer streamable" signal (bootstrap for replicas; block-backfill for future consumers, P3-D9).
- **Associations:** owned 1:1 by a Session (and used once per Handshake as the D8 probe); reads what `retireHead`/the retention hold preserve.

**Engine** *(statefs — the substrate)*
- **Is:** the thing being replicated: WAL segments + memtable + manifest + blocks + retained list + floor.
- **Why it appears here:** the lib adds **no state of record**. Every durable fact lives in an engine (primary's log, replica's log) or, later, the directory (roster, term). FeedServer/FeedClient/Board are rebuildable from those at any time — which is what makes restarts and failovers tractable.
- **Associations:** primary engine serves cursors and obeys the floor; replica engine accepts `AppendAt` and answers `Head`.

**Lifecycle summary** (who survives what):

| Entity | Survives disconnect | Survives process restart | Durable home |
|---|---|---|---|
| Session / cursor | no (by design) | no | — |
| Board marks | **yes** | no (rebuilt from re-handshakes; floor re-arms from P7 persisted floor) | engine floor (+P7 marker) |
| Client position | yes | **yes** — from its own engine (`Head`) | replica engine |
| Term | yes | yes (P4: directory) | directory |

### Feed-client lifecycle (state) — v1, bootstrap not yet built

```mermaid
stateDiagram-v2
  [*] --> RESOLVE: which node is leader (caller supplies in P3)
  RESOLVE --> HANDSHAKE: connect
  HANDSHAKE --> NEEDS_BOOTSTRAP: needs_bootstrap=true
  NEEDS_BOOTSTRAP --> [*]: v1 = surface error (bootstrap is P10)
  HANDSHAKE --> STREAMING: from = own durable head
  STREAMING --> STREAMING: batch -> AppendAt -> report written
  STREAMING --> AT_HEAD: heartbeat received
  AT_HEAD --> STREAMING: new batch
  STREAMING --> BACKOFF: stream error / disconnect
  AT_HEAD --> BACKOFF: stream error
  BACKOFF --> RESOLVE: retry (resume from durable head)
  STREAMING --> FENCED: stale term (leader superseded)
  FENCED --> RESOLVE: re-resolve new leader
```

### Server-side session lifecycle (state)

```mermaid
stateDiagram-v2
  [*] --> VALIDATE: Subscribe(ns, member, term, from)
  VALIDATE --> REJECTED: stale term -> FAILED_PRECONDITION + current term
  VALIDATE --> STREAM: term ok, cursor opened at from
  STREAM --> STREAM: Next(maxN) -> AppendBatch
  STREAM --> IDLE: at head (nil result)
  IDLE --> STREAM: rows arrive
  IDLE --> IDLE: periodic Heartbeat(head)
  STREAM --> CLOSED: client gone / context done
  IDLE --> CLOSED: client gone
  STREAM --> REJECTED: term bumped mid-stream (fenced)
  REJECTED --> [*]
  CLOSED --> [*]
```

### Handshake with the bootstrap probe (P3-D8, sequence)

```mermaid
sequenceDiagram
  autonumber
  participant F as follower (FeedClient)
  participant L as leader (FeedServer)
  participant E as leader engine
  F->>L: Handshake(ns, member, term, head=H)
  L->>L: term check (stale -> FAILED_PRECONDITION + current term)
  L->>E: probe: OpenReplicaCursor(ns, H).Next(1)
  alt probe returns ErrBelowWatermark
    E-->>L: below retained WAL
    L-->>F: needs_bootstrap = true (v1: follower surfaces error)
  else rows or at-head
    E-->>L: streamable
    L-->>F: term, leader head, needs_bootstrap = false
    F->>L: Subscribe(ns, member, term, from = H)
  end
```

## Work-log (appended as built)
- 2026-07-03 — phase opened; doc written; branch created.
- **P3.1** `fde6e12` — `pkg/coord` (Board: report/min/evict, per-member monotonic;
  LEAF RULE enforced by `TestCoordImportsStdlibOnly`), `engine.Head()`, proto +
  codegen (`replicafeedpb`: Handshake/Subscribe/ReportMarks; AppendBatch of
  WAL-TLV payloads; Heartbeat-at-idle carries leader head for lag observability).
  Toolchain: protoc 25.3 + GOPATH-bin plugins. Deps added: grpc 1.82, protobuf
  1.36. Build + coord tests + vet green.
- **P3.2** `ed0d613` — `pkg/replication` server + client shipped. FeedServer:
  Handshake (P3-D8 probe), Subscribe (ship loop, term-fenced every iteration,
  heartbeats at head), ReportMarks (Board → `SetReplicationFloor`; registering a
  subscriber's mark at its resume position BEFORE streaming holds retention).
  FeedClient: resume from OWN engine head, AppendAt apply, mark after each
  apply, reconnect w/ backoff, `ErrFenced` / `ErrBootstrapRequired` contract.
  **Exit gate green** (bufconn, `-race`): churn-over-gRPC (outage → retained WAL
  accumulates → rejoin → floor at head → pruned to 1 file → exact contiguous
  convergence), term-bump fencing, bootstrap signal. Test lesson: wait for WAL
  *files gone*, not seal commit — retire lags `InsertBlock`, and a probe racing
  retire still finds streamable segments. Style: guard clauses, blank line after
  every block, section comments.
- **P3.3** `096803c` — per-component diagnostics + endpoint-driven demo.
  `pkg/stats`: every component (primary, each replica; later cluster) owns one
  `Collector` — process reality (pid, goroutines, heap, GC, CPU% via getrusage
  deltas), the engine's own `WALMetrics` (windowed append/row TPS, resident
  bytes, seals), and replication state via a host `extra` hook (term, believed
  member marks, follower state, tail freshness). One proto schema
  (`statspb.Snapshot`) served over BOTH faces: gRPC `Stats` (Get +
  Watch-interval stream) and HTTP `GET /stats` / `/metrics` (one-shot JSON,
  `?watch=1` ndjson). **Capture is a switchable feature** (`SetEnabled`): off =
  identity-only snapshots, nothing sampled. **Cost contract:** pull-based —
  nothing runs on the engine's append/read hot path (hot path only bumps the
  atomics the engine keeps for itself), so diagnostics can never reduce r/w
  throughput; 50ms interval floors bound sampler cost; optimization path if
  pull rates ever matter is documented in the package (cache ReadMemStats,
  TTL the namespace list). `cmd/replication-demo`: primary + two replicas
  (independent outage cadences) over real localhost gRPC; **the ASCII dashboard
  is a pure consumer of the components' stats endpoints** (curl any printed
  /stats URL mid-run); ends by verifying both replicas hold exactly the
  produced rows contiguously — also verified with diagnostics OFF (capture is
  provably not load-bearing). `FeedServer.Mark()` accessor added (believed-mark
  vs actual-head ack-gap seam). Makefile: `test-replication`, `test-stats`,
  `demo-replication[-plain]` (RATE/PRODUCE/STATS tunables).
- **2026-07-05 — PHASE CLOSED, released as statefs v0.2.0** (merged to main,
  tagged, GitHub release). Post-exit additions in the release: `replication.Gate`
  (graduated write admission — quorum-lag + resident-bytes triggers,
  OPEN/SLOWDOWN/STOP), `WALSync=rotate` (fsync at rotation; loss window = active
  segment), single-cap adaptive ship batches (MaxBatch 4096; cursor returns only
  what is available — a simplification of a two-knob detour),
  `OnShip` hook, stats `Sampler`/`Distribution` (ship-batch sizes per member),
  demo harness (presets incl. 32-namespace max, game mode, valve, namespace
  ramp, CSV export, silent mode). Measured uncapped ceilings (one host):
  always ~71k / rotate ~122k / interval ~239k / off ~200k rows/s.
- **Trailing item (can slide to P7):** formal `go test -bench` replication
  benches (cursor catch-up, AppendAt vs Append, gRPC ship rows/s) for
  regression comparison.
- **2026-09-19 — SR-7 byte bounds (built; released in v0.5.28).** P3-D10..D13 above:
  `MaxBatchBytes` (2 MiB serialized) splits a pull into byte-bounded messages;
  `MaxPullBytes` sizes the cursor pull from measured row bytes;
  `MaxMessageBytes` (16 MiB) applied at all four feed dial sites
  (`node/loops.go` follow + drain, `node/bootstrap.go`,
  `query/pkg/access/feedsource.go`) and the one serve site (`node/node.go`);
  an unshippable row ends the stream with `ResourceExhausted` after its
  prefix has shipped; follower reconnect backoff is exponential + jittered
  with reset-on-progress. `OnShip` gained a bytes argument (breaking for
  hosts — `demos/replication-demo` updated). Tests: `replication/limits_test.go`.
