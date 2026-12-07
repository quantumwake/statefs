# Platform architecture — C0 → C4

- **Status:** canonical architecture reference (2026-07-03). Companion to
  the RFCs (why it's shaped this way). The older [ARCHITECTURE.md](ARCHITECTURE.md) describes
  the as-built cluster *service* only.
- **Build-status tags used inside diagrams** (plain text — emoji break mermaid):
  `[built]` today (P3 replication shipped in statefs v0.2.0; the P4 group
  layer/reaper/route are wired — former gaps H1-H3 closed) ·
  `[P5]`/`[P8]`/`[P9]` planned phase · `[parked]` parked · `[legacy]` to be
  retired.
- **Canonical domain model:** entities, invariants, and lifecycles live in
  an internal design record (the cluster-directory phase)
  — this doc draws the architecture; that record is the authority on the model.
- **Diagram convention:** vertical (`flowchart TB`), **one concern per diagram** —
  split data plane / control plane rather than jamming both into one picture; keep
  labels short; a diagram whose edges cross is a diagram that should be two.
- **How to read C-levels:** each level zooms in one step. **C0/C1** = the system and
  who touches it. **C2** = the deployable pieces. **C3** = the moving parts inside a
  piece. **C4** = the actual code paths, only where the detail earns its keep.

---

## C0/C1 — The system in one picture

**Plain words:** this platform stores **ordered rows, grouped by namespace** (a
namespace ≈ one dataset). You can **append** rows, **read** them back by
position, and **query** them with SQL. Behind the scenes it keeps **copies on other
nodes** so a machine dying doesn't lose data or availability, and it ages data into
**Parquet files** that analytics tools read directly.

```mermaid
flowchart TB
  writer["Writers<br/>apps appending rows<br/>in-process embed first; HTTP data plane,<br/>HTTP admin (bus-consumption = app-layer pattern)"]
  reader["Readers / analysts<br/>reads by position, SQL via DuckDB,<br/>Parquet files"]
  operator["Operators<br/>dashboards, admin actions"]

  sys["statefs platform<br/>ordered, namespaced, replicated append-log<br/>with SQL-queryable Parquet storage"]

  pg[("Postgres<br/>directory and membership")]
  s3[("S3 / object store<br/>cold Parquet tier [built in engine, opt-in;<br/>unused on the rig until P10]")]
  etcd[("etcd<br/>leadership authority [P8]")]

  writer --> sys
  reader --> sys
  operator --> sys
  sys --- pg
  sys --- s3
  sys -.-> etcd
```

Three promises the system makes:
1. **Order** — within a namespace, rows have permanent global positions (row numbers).
2. **Durability** — an acknowledged write survives per the namespace's policy
   (local fsync by default; replica quorum opt-in).
3. **One writer** — per namespace exactly one node accepts writes at a time; failover
   hands that role over safely (fencing), never splits it.

---

## C2 — The deployable pieces

**Plain words:** a small **directory service** knows where everything lives; groups
of **statefs-member** processes hold the actual data, one leader + followers per
group. Data flows **directly** between clients and nodes, and between nodes — the
directory only answers "who/where" questions and referees leadership.

**Data plane** — where bytes flow; the directory never appears here:

```mermaid
flowchart TB
  client["client<br/>writes via its cached primary path"]
  P["statefs-member PRIMARY - node [built], role [P5]<br/>orders + WALs + acks locally"]

  subgraph R["replica set - feed [built], node role wiring [P5]"]
    R1["replica 1"]
    R2["replica 2"]
  end

  client -->|"write / read / SQL - always direct"| P
  P -->|"WAL-ship, gRPC pull [built]"| R
  R -.->|"marks: written + heard [built]"| P
```

**Control plane** — discovery, liveness, leadership; light traffic only:

```mermaid
flowchart TB
  client2["client"]
  dir["cluster directory [built]<br/>resolve + placement within the tenant's pool [D4-7]<br/>instances, terms, promotion [built]"]
  nodes["node instances"]
  pgc[("Postgres [built]")]

  client2 -.->|"resolve ONCE / re-resolve on error"| dir
  dir -.->|"rotation events (push) [P9]"| client2
  nodes -.->|"register, heartbeat, lag summary [built]"| dir
  dir -.->|"term / promotion on failover [built]"| nodes
  dir --- pgc
```

The directory's storage is **three tiers with different consistency needs**
[D4-8] — one `Store` interface in front, so v1 = one Postgres and the later
split (etcd referee, DynamoDB-class ledger) is a swap, not a redesign:

```mermaid
flowchart TB
  cache["TIER 3: routing cache [D4-8]<br/>client/node-side - pins, group map, roles, terms<br/>stale-tolerant: fencing catches wrong answers"]
  dsvc["directory service, stateless"]
  referee["TIER 1: referee [built]<br/>linearizable CAS - membership, roles, terms<br/>tiny, write-rare - PG now, etcd P8"]
  ledger["TIER 2: pin ledger [built]<br/>per-key OCC, write-once births<br/>billions of keys, read-heavy - PG now, DynamoDB-class later"]

  cache -->|"resolve miss / birth only"| dsvc
  dsvc --> referee
  dsvc --> ledger
```

**Pools** [D4-7]: node groups carry a pool label (tenancy- and region-scoped);
a tenant's capacity request provisions or assigns a pool, and the placement
strategy operates WITHIN it. Pools are also the region boundary: a group and
its referee live in one region, so no partition shape can split a group's
leadership across regions.

Deliberate split, in plain words:
- **The directory is never in the data path — not even as a per-request resolve
  hop.** A caller resolves a namespace **once**, caches the primary's direct path,
  and writes/reads straight to the node. It learns about a **primary rotation**
  either by **subscribing to rotation events** (push — proactive, low-latency
  failover) or **lazily**: keep using the cached path until it errors (fenced
  stale-term / unreachable), then re-resolve and retry against the newly promoted
  primary.
- **Why a stale cache is safe:** fencing. A deposed primary rejects writes with a
  stale-term error, so a client on an old cached path can never corrupt anything —
  it just gets an error and re-resolves. Routing freshness affects *latency only*;
  correctness never depends on it. The subscription is an optimization, the
  error-driven path is the always-sufficient floor.
- **Heavy traffic never touches the directory.** Rows go client→node and node→node.
  Acks (millions/sec possible) stay **inside the group**. The directory sees only
  heartbeats and coarse lag summaries — seconds cadence. (RFC-0003 §5 "micro-quorums".)
- **Leadership is rare traffic.** Only failover/join/evict touch the arbiter
  (Postgres now, etcd later). One lease per group, not per write — and one rotation
  *event* per failover, fanned out to subscribers.
- **pub/sub** (parked — an upstream option, not core) would be another face of
  the same node (publish=append, subscribe=follow the log) — see RFC-0002; not drawn
  to keep this honest.

---

## C3 — Inside each piece

### C3a — Inside a statefs-member (embeddable-first; role wiring is P5)

Write/read path (vertical — everything funnels into the engine). The node is
**embeddable-first**: an app calls `node.New` in-process — no protocol hop
between app and storage. Its serving shell speaks **HTTP** for the data
plane and admin/stats, and **gRPC** for replication. A bus
consumer (e.g. a downstream app's node reading a NATS stream and calling
Append) is an application-layer pattern, not part of the node contract:

```mermaid
flowchart TB
  embed["in-process embed [primary]<br/>app calls node.New - no hop"]
  api["HTTP data plane [primary]<br/>append, read, index search; admin/stats"]
  nats["bus consumer (e.g. NATS)<br/>app-layer pattern, downstream"]
  stats["stats [built]<br/>counts all appends/reads"]
  q["DuckDB query runner [built]"]
  eng["statefs engine, embedded library [built]"]

  embed --> stats
  api --> stats
  nats --> stats
  stats --> eng
  api --> q --> eng
```

Replication + cluster components in the same process:

```mermaid
flowchart TB
  srv["feed server [built] - active when primary<br/>sessions, marks board, floor ctrl"]
  cli["feed client [built] - active when replica<br/>FollowAll discovery, apply, report marks"]
  eng2["statefs engine"]
  cc["directory client [built]<br/>register, heartbeat, telemetry"]
  dir2["directory"]

  srv --> eng2
  cli --> eng2
  cc -.-> dir2
```

### C3b — Inside the statefs engine (the heart) — all built

**Plain words:** new rows land in a **write-ahead log** (crash-safe journal) and an
in-memory table; when a batch is big/old enough it's **sealed** into an immutable
Parquet **block** and recorded in a small SQLite **manifest** (the table of
contents). Replication reads the journal back out in order.

Write and seal (the spine — a row's life, top to bottom):

```mermaid
flowchart TB
  ap["append path [built]<br/>validate, WAL fsync, memtable"]
  seg["WAL segments [built]<br/>ACTIVE to frozen to sealed-retained"]
  sealer["background sealer [built]<br/>segment to Parquet block"]
  blocks[("Parquet blocks [built]<br/>local disk; S3 opt-in [built]")]
  man[("manifest, SQLite [built]<br/>block ranges = table of contents")]

  ap --> seg --> sealer --> blocks
  sealer --> man
```

Replication seams (added in P2, hang off the spine):

```mermaid
flowchart TB
  aat["AppendAt [built]<br/>idempotent replica apply, dedup by position"]
  ap2["append path"]
  seg2["WAL segments"]
  cur["ReplicaCursor [built]<br/>stream the log from any position"]
  hold["retention hold [built]<br/>keep retired WAL until floor passes"]

  aat --> ap2 --> seg2
  seg2 --> cur
  hold -.-> seg2
```

Query and maintenance:

```mermaid
flowchart TB
  man2[("manifest")]
  blocks2[("Parquet blocks")]
  mat["materialize / query [built]<br/>blocks + live tail to DuckDB"]
  comp["compactor [built]<br/>merge small blocks; age trigger OFF when replicated [P9]"]

  man2 --> mat
  blocks2 --> mat
  comp --> man2
```

### C3c — Inside the cluster directory

```mermaid
flowchart TB
  res["resolve [built]<br/>namespace to node; instance-level Route [built]"]
  place["placement - strategy at birth, pin immutable [D4-6]<br/>interface [built]; CH the only registered strategy today;<br/>round-robin / least-loaded / region strategies pending"]
  arb["arbiter [built]<br/>reap dead primary, Promote CAS, bump term,<br/>ledger row with fork positions"]
  poll["candidate poll [P5]<br/>ask replicas for ACTUAL per-namespace heads<br/>before promoting - fork positions from truth,<br/>not believed marks [D4-9]"]
  inquest["death inquest [P5]<br/>quorum of replicas must corroborate<br/>feed-heartbeat loss; witness-view staleness<br/>alone never promotes [D4-10]"]
  reg["registry [built]<br/>nodes; instance registry [built]"]

  res --> reg
  place --> reg
  inquest --> arb
  poll --> arb
  arb --> reg
```

Arbiter notes: believed marks (heartbeats) trail an instance's actual heads by
up to one interval, so before Promote the reaper **polls each live replica**
for its real per-namespace heads — the winner is the highest heads and the
polled values are written as the ledger's fork positions (no longer
provisional) [D4-9]. And death must be **group-corroborated**: promotion runs
only when a quorum of replicas confirms loss of the primary's feed heartbeat —
the witness/directory view going stale alone never executes a live leader
[D4-10].

Also in the service, not on the resolve path: telemetry/events `[built]`; the
group API and manual promote endpoint `[built]` (former wiring gaps H1-H3 are
closed; proxy retirement H4 and placement strategies H5 remain — tracked in
an internal design record); and the reverse proxy — **REMOVED 2026-07-25 (the directory
is never a data hop)**.

### C3d — Node write door + manual switchover [P5] (D4-11)

**Plain words:** every node has a **write door** for the namespaces it leads.
Manual switchover is an *operator-initiated, zero-loss* leadership handover
with a cooperating old primary; failover is the degenerate case where the
leader is dead and the polite steps are impossible.

```mermaid
stateDiagram-v2
  direction TB
  [*] --> FOLLOWER : start as replica
  FOLLOWER --> OPEN : Promote CAS elects this node
  OPEN --> DRAINING : operator switchover begins
  DRAINING --> FOLLOWER : marks equal, Promote CAS at T+1
  OPEN --> FOLLOWER : fenced (failover) - self-demote
```

- **OPEN** — accepts writes (gate-admitted, term-fenced).
- **DRAINING** — new writes get a typed REDIRECT marker ("moved: new-primary
  path + term" — not a bare error; clients reconnect directly, no directory
  hop); in-flight appends drain, and the feed drains until the target's
  written mark equals the old head (exact, observable on the marks board).
  Only then does the Promote CAS run at T+1 — fork positions equal the old
  head, so the forked suffix is **empty by construction**: nothing lost,
  nothing to archive.
- **FOLLOWER** — redirects writers to the current primary. The same REDIRECT
  marker doubles as crash-fencing: a deposed-but-alive leader returns it after
  self-demotion instead of erroring forever.

Failover is the degenerate case: no cooperating leader, so the close-and-drain
steps are skipped — the suffix may be non-empty and is archived per RFC-0003.
Full ordering and decision record: D4-11 in an internal design record.

---

## C4 — The two hot code paths (only where detail matters)

### C4a — Write path (primary) — built

```mermaid
sequenceDiagram
  autonumber
  participant C as caller
  participant E as engine.Append
  participant W as WAL (active segment)
  participant M as memtable
  participant S as sealer (async)
  C->>E: Append(ns, records)
  E->>E: validateRecords (reject raw bytes)
  E->>W: append frames + fsync (group-commit, per WALSync)
  E->>M: add batch (rows get positions MAX(row_end)+1...)
  E-->>C: ACK - ordered + locally durable
  Note over E: rotate? (size/count) -> freeze segment, open fresh
  S->>S: seal frozen segment -> Parquet block
  S->>S: InsertBlock (manifest) = COMMIT, then retire
  Note over S: hold registered? RETAIN wal file, else delete
```

### C4b — Replication loop (primary to replica) — built (statefs v0.2.0)

```mermaid
sequenceDiagram
  autonumber
  participant R as replica (feed client, built)
  participant P as primary (feed server, built)
  participant EC as ReplicaCursor (built)
  participant EA as replica engine.AppendAt (built)
  R->>P: Subscribe(ns, from=my durable head, term)
  loop stream
    P->>EC: Next(maxN)
    EC-->>P: records at position (or nil = at head, wait)
    P-->>R: batch (term-tagged)
    R->>EA: AppendAt(ns, records, position)
    Note over EA: dedup = skip head minus position (redelivery-safe)
    R-->>P: mark: written (pipelined ack)
    P->>P: floor = min(marks) -> SetReplicationFloor -> prune retained WAL
  end
  Note over R,P: stale term anywhere -> FENCED -> re-resolve leader
```

State machines already normative elsewhere — not duplicated here:
segment lifecycle & retention hold ([replica-feed §Terminology](../rfcs/cluster/RFC-0004-replica-feed-protocol.md)),
leader WRITING/FENCED ([modes-and-quorum §5](../rfcs/cluster/RFC-0005-replication-modes-and-quorum.md)),
follower connection lifecycle ([grpc contract §5](../rfcs/cluster/RFC-0006-replicafeed-grpc-protocol.md)),
rejoin fork/archive ([RFC-0003](../rfcs/cluster/RFC-0003-rejoin-reconciliation-and-merge.md)).

---

## Where each concern lives (one-line index)

| Concern | Lives in | Level |
|---|---|---|
| row order & positions | engine append path (`MAX(row_end)+1`) | C4a |
| crash durability | WAL fsync policy (per node) | C4a |
| replica copies | WAL-ship loop | C4b |
| ack/floor bookkeeping | group-internal marks board (never etcd) | C2/C3a |
| WAL space reclaim | retention hold + floor | C3b |
| who is leader | directory arbiter (PG→etcd), term + fence | C3c |
| lost-leader rejoin | fork point → archive suffix → follow | RFC-0003 |
| SQL / analytics | manifest + blocks → DuckDB | C3b |
| binary values | strings now; `blob://` pointers later | proposals |
