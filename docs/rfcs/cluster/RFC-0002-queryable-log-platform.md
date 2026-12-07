# RFC-0002 — statefs-cluster as a queryable log platform

- **Status:** Draft — **stable, build against it** (2026-06-28). As-built since:
  the §9 module layout **shipped** (statefs v0.2.0: `pkg/coord` leaf +
  `pkg/replication` + `pkg/stats`, boundary test enforced); the pub/sub
  consumer is **parked** (tracker P11 — positioning, not near-term).
- **Scope:** platform positioning / vision. Frames statefs-node + statefs-cluster as
  **one substrate with three consumers** (state store, pub/sub, replication).
- **Children (specializations):**
  - [RFC-0001 — Replication & write-ordering](RFC-0001-replication-and-write-ordering.md) — the *replication* consumer.
  - [proposals/replica-feed-protocol.md](RFC-0004-replica-feed-protocol.md) — the concrete WAL-ship protocol.
  - [RFC-0003 — rejoin reconciliation & divergent-write merge](RFC-0003-rejoin-reconciliation-and-merge.md) — what happens to a demoted primary's divergent writes (discard vs merge).
  - *future* RFC — **pub/sub** (consumer registry, tail-notify, retention).

---

## 1. Thesis

statefs-node + statefs-cluster are not just a state store. They are a general
**durable, ordered, namespaced append-log that is natively queryable.** The existing
state store, **pub/sub**, and **replication / HA** are **three consumers of one
core** — not three systems.

The immediate payoff: **the broker's durable backend is statefs itself**, used **directly
(embedded), not over a network hop.** This terminates the regress we kept hitting —
"the bus needs its own durable store" — because it bottoms out in statefs, the thing
we already make durable.

---

## 2. The regress this resolves

Every time we leaned on a message bus (NATS) for durability, the hard problem
didn't disappear — it **moved into the bus's own disks**: a second stateful, HA,
retained system to operate and trust (RFC-0001 §"conservation of consensus").

The exit is not a better bus. It is to **not stand up a second durable system at
all** — the bus reuses statefs's durability (WAL + replicated nodes + S3). There is
exactly one set of disks of record, and they are statefs's.

---

## 3. The unifying core

One per-namespace **ordered append-log**:

- **Ordered append** (`MAX(row_end)+1`), **offset-addressable reads**.
- **Two tiers:** a **hot** WAL/memtable (row-oriented — fast append + sequential
  tail) that ages into a **cold** Parquet + S3 tier (columnar — queryable, and the
  backfill source for a far-behind consumer).
- **Offset + ack-floor tracking** per consumer → drives **retention / truncation**.
- **DuckDB queryability** over the cold tier (and the hot tail).

Everything else in this RFC is a *view* over this core.

### C1 — system context

```mermaid
flowchart TB
  app["App — state writers / SQL readers"]
  pub["pub/sub publishers"]
  sub["pub/sub subscribers"]

  P["<b>statefs-cluster platform</b><br/>ordered, namespaced append-log<br/>+ ack-floors · natively queryable"]

  s3[("S3-compatible storage<br/>cold tier + snapshots")]
  pg[("Postgres<br/>directory")]

  app -->|append · SQL query| P
  pub -->|publish| P
  P -->|tail-notify · consume| sub
  P --- s3
  P --- pg
```

### C2 — one core, three consumers

The boundary that splits the three is the **consumer-position registry**: the state
store talks to the bare log directly; pub/sub and replication go *through* the registry
(that's the only structural difference — see §4).

```mermaid
flowchart TB
  subgraph logcore["Ordered append-log per namespace — the BARE CORE"]
    direction LR
    wal["hot tier · WAL/memtable<br/>(row · fast append + tail)"]
    pq["cold tier · Parquet + S3<br/>(columnar · queryable · backfill)"]
    wal --> pq
  end

  reg["CONSUMER-POSITION REGISTRY<br/>(subject, consumer/group) → offset<br/>min = ack-floor"]

  st["① State store<br/>append · DuckDB query"]
  ps["② Pub/sub<br/>publish · subscribe/tail · ack"]
  rep["③ Replication / HA<br/>internal replica group"]

  st -->|"direct — NO tracked position"| logcore
  ps -->|"+ tracked positions"| reg
  rep -->|"+ internal-group positions"| reg
  reg --> logcore
  reg -. "ack-floor drives" .-> ret["retention / WAL truncation"]

  classDef boundary fill:#3a2b1b,stroke:#d0a03a,color:#fff7e8;
  class reg boundary;
```

---

## 4. Three consumers of one core

### ① State store (today's statefs)
Append rows to a namespace; query columns via DuckDB over Parquet. Unchanged.

### ② Pub/sub
`subject = namespace`, `publish = append`, `subscribe = read-from-offset + tail`,
`ack-floor = min consumer offset → retention`. The broker **is** a statefs-node.

### ③ Replication / HA
Replica instances are **internal consumers** of a namespace's log; the replication
ack-floor (min committed across replicas) is the truncation point. This is RFC-0001.

### The key identity: replication *is* pub/sub

Term-for-term, the replication machinery we designed already *is* the pub/sub core:

| Pub/sub | Replication (RFC-0001 / ReplicaFeed) |
|---|---|
| subject / topic | **namespace** (state-id) |
| publish | **append** (ordered, `MAX(row_end)+1`) |
| consume from offset | **read from offset** + tail |
| consumer offset | a replica's position (*heard* / *written*) |
| **ack-floor** (min over consumers) | **min commit across replicas → truncation** |
| retention bounded by ack-floor | WAL/stream retention bounded by the floor |
| a subscriber | **a replica** (a consumer that rebuilds a full copy) |

> **A replica is a consumer; a subscriber is a consumer.** Both track an offset, both
> pull up the ack-floor, both drive retention. Building replication well *is* building
> the pub/sub core — we have been designing a pub/sub broker all along.

### What actually differs: the consumer-position registry

State store and pub/sub are the *same log*. The only **structural** difference is
whether a namespace carries a **registry of consumer positions** (per
subscriber/group):

- **State store** = the **bare log.** Readers are ephemeral/ad-hoc (a SQL query, a
  range read); the system tracks **no** per-reader position. Retention follows the
  *data's* lifecycle.
- **Pub/sub** = the log **+ tracked positions.** Each subscriber/group has a durable
  offset advanced by its ack; **min over a subject's consumers = ack-floor →
  retention.**
- **Replication** = the log + an **internal** consumer group ("the replicas"); each
  replica's commit offset *is* a consumer position, and their ack-floor drives WAL
  truncation.

So **everything is a consumer; the only variables are (a) whether it registers a
tracked position and (b) what its ack-floor governs.** That single primitive — the
`(subject, consumer/group) → offset` registry — is what turns the store into a bus.

**Position granularity** (a pub/sub semantic *on top*): *broadcast* (each subscriber
its own offset; ack-floor = min over all) vs *competing consumer group* (one shared
offset, messages partitioned across members — needs in-group assignment). Broadcast is
the simple first cut; competing groups are the heavier add-on.

**Member classes — floor-anchoring vs floor-neutral** (candidate feature, recorded
2026-07-04; wire hook = P3-D9): the same feed serves two kinds of follower.
A **quorum replica** registers on the marks board → anchors the retention floor and
is promotable. A **consumer** never enters the board → **zero retention impact**; it
owns its local read offset, and when it falls behind retained WAL it **backfills
from the sealed Parquet blocks at its own offset** (blocks are position-addressed),
then resubscribes to the live stream. This is §5's differentiator cashed in — the
queryable log doubles as the consumer backfill path, so slow analytics consumers
never pin WAL retention. Primary use case: realtime analytics operators over a
streaming namespace — the first concrete slice of a pub/sub broker.

The **non-structural** residuals (tuning, not identity): access pattern (analytical
random-read vs sequential tail + notify), retention driver (data lifecycle vs
ack-floor + time/size), and workload profile (wide rows / heavy queries vs
high-frequency small appends with many tailers).

---

## 5. The differentiator: a natively-queryable log

Kafka and friends need a **separate** sink + query engine (ksqlDB / Flink / a
warehouse) to make a stream analyzable. Here the **stream is already columnar Parquet
you can DuckDB directly** — no ETL, no second store.

The two-tier shape serves both roles instead of fighting them:
- **hot WAL tail** — row-oriented, ideal for low-latency append + sequential consume;
- **cold Parquet** — columnar, ideal for analytics **and** for a far-behind consumer
  backfilling before it switches to the live tail.

A log that you can `SELECT` over, and a query store you can subscribe to — same bytes.

---

## 6. Deployment: direct embedding, one control plane

- **The pub/sub broker *is* a statefs-node** — it **embeds statefs in-process** rather
  than calling a statefs-node over gRPC. One less hop, one less serialization layer.
- **statefs-cluster routes subjects exactly as it routes namespaces** — the same
  directory (`subject/state-id → node_id`), placement, and (RFC-0001) replication
  coordination. One control plane for state, pub/sub, and HA.
- Inbound transport (gRPC/REST request-response, or a publish call) is **dumb
  delivery**; durability is statefs's (WAL + replica quorum + S3), never the
  transport's (RFC-0001 §"Writer availability & fencing").

---

## 7. New primitives the log role adds

All three **reuse the offsets we already track** for replication:

1. **Consumer / ack-floor registry** — per subject, per consumer (group): "consumer C
   is at offset N." The ack-floor = `min` over consumers → retention. *This is the
   replica-commit-floor, generalized to arbitrary consumers.*
2. **Tail-notify (subscribe)** — push / long-poll on new appends so consumers get
   low-latency delivery instead of polling. The one genuinely new mechanism.
3. **Retention policies** — ack-floor-bounded (never drop unconsumed) **plus** time /
   size aging, and optionally **key-compaction** (Kafka-style keep-latest-per-key).
   Note: statefs "compaction" today means *merge blocks* — log retention is a
   different policy on the same tier.

---

## 8. Hard parts / design constraints (eyes open)

- **Workload duality.** A log wants high append + low tail latency; analytics wants
  big columnar scans. Same data, different read paths — fine — but **resource
  contention** is real (a hot-log namespace and a heavy-DuckDB namespace on one node
  interfere). Mitigate with **workload class as a placement dimension** — keep
  hot-log shards and heavy-query shards apart (same lever as durability class in
  RFC-0001 §"Topology & quorum").
- **The single-connection SQLite manifest is the shared per-node ceiling.** statefs's
  own perf evals show a node's append rate is gated by the manifest, and "scale = more
  nodes." A log workload is append-heavy and spends that same budget — so plan the
  combined (state + log) append rate **per node as one pool** and scale horizontally.
- **Latency regime.** Pub/sub consumers expect ms-class delivery → needs tail-notify
  (push/long-poll), and the durable-publish floor is the group-commit `fsync` interval.
  The "publish ack level" knob = the memory-vs-commit-quorum discussion (RFC-0001),
  reused verbatim.
- **Retention semantics** differ from state-store lifecycle — see §7.3; needs explicit
  per-namespace policy.

---

## 9. Component / repo map

| Layer | Role in the platform |
|---|---|
| **statefs** (library) | the unifying core: ordered append, WAL hot tier, Parquet/S3 cold tier, DuckDB queryability, offset reads |
| **statefs-node** | serves the core (embeddable-first; gRPC primary, HTTP admin), runs replication (ReplicaFeed), would host the embedded pub/sub broker (parked) |
| **statefs-cluster** | directory/routing of namespaces *and* subjects, placement (by durability + workload class), replication coordination, ack-floor summaries |
| **pub/sub broker** | pub/sub semantics (publish/subscribe/ack, consumer groups, tail-notify, retention) **embedded on statefs**, routed by statefs-cluster |

### Replication (and the directory) are shared *libraries*, not node features

The replication mechanism is a **host-agnostic library — a kernel + ports** — embedded
by every component that needs it, **not** a feature welded into statefs-node:

- **Kernel (the library owns):** ordered append + WAL-ship, offset & ack-floor
  tracking, retention/truncation at the floor, fencing/epoch enforcement, consumer
  catch-up/bootstrap, failover/promotion logic.
- **Ports (the host supplies via adapters):** `LogSource`/`Appender`, `DurableSink`,
  `Membership`/`Directory` (primary, replicas, epoch), `ConsumerRegistry`/ack-floor
  store, `Transport` (gRPC/bus).

Hosts compose it differently for different purposes:

| Host | Adapters it supplies | Purpose |
|---|---|---|
| **statefs-node** | statefs WAL + blocks/S3 | HA replication of state namespaces |
| **statefs-cluster** | directory + fence authority | state routing, placement, failover |
| **pub/sub broker** | embedded statefs + publish/consume | replicate subjects, track consumer ack-floors |
| **pub/sub cluster** | directory + fence authority (subjects) | pub/sub routing — *its own* cluster, same kernel |

```mermaid
flowchart TB
  subgraph lib["replication library — LEAF module (kernel + ports)"]
    kernel["KERNEL<br/>ordered append + WAL-ship · offset/ack-floor ·<br/>retention · fencing/epoch · catch-up · failover"]
    subgraph ports["ports — interfaces only"]
      p1["LogSource / Appender"]
      p2["DurableSink"]
      p3["Membership / Directory<br/>(primary · replicas · epoch)"]
      p4["ConsumerRegistry / ack-floor"]
      p5["Transport (gRPC / bus)"]
    end
    kernel --- ports
  end

  n["statefs-node<br/>adapters: WAL + blocks/S3"]
  c["statefs-cluster<br/>adapters: directory + fence authority"]
  kb["pub/sub broker<br/>adapters: embedded statefs + pub/consume"]
  kc["pub/sub cluster<br/>adapters: subject directory + fence"]

  n -->|embeds| lib
  c -->|embeds| lib
  kb -->|embeds| lib
  kc -->|embeds| lib

  classDef kern fill:#1b3a2b,stroke:#3ad07a,color:#e8fff2;
  class kernel kern;
```

> Arrows = *imports/embeds*: dependency points **into** the library; the library
> imports no host (it's a leaf). Hosts differ only by which **adapters** they supply.

Two consequences:
- The library is a **leaf** — it depends only on its port interfaces, never on
  node, cluster and pub/sub broker (no import cycles). Shipped as a **package** in the one `statefs`
  module (see *Module layout* next), not a separate module.
- **statefs-cluster and pub/sub cluster are two instantiations of the same
  directory + fencing kernel**, serving state-routing vs subject-routing. So the
  **directory/clustering is itself a candidate shared library**, by the same logic.

### Module layout — one module, packages (not multi-module)

> **Superseded.** The repository is now multi-module. `coord`, `replication`,
> `stats`, `cluster`, `node`, `cli`, `query` and `demos` each have their own
> `go.mod`, and a root `go.work` ties them together. The text below records the
> 2026-06-28 decision.

**Decision: ship one Go module — `github.com/quantumwake/statefs` — with `engine`,
`coord`, and `replication` as packages.** The kernel/ports boundary is enforced at the
**package** level, not the module level.

Why one module:
- **Packages are free; modules carry the cost.** Tags, versions, `go.work` syncing, and
  cross-module version skew *all* come from having >1 module. The boundary we want
  (coord vs replication vs engine) is fully expressible as packages.
- **"Import the whole module" ≠ "build the whole module."** A consumer `require`s one
  module at one version (a single line), but `go build` compiles only the packages it
  imports. statefs-cluster importing `statefs/coord` pulls in **no** `engine` code →
  **no CGO**. Module-graph pruning (Go ≥1.17) keeps engine deps out of the
  cluster's graph; the only residue is a few cosmetic go.mod hashes in `go.sum`.
  (As-built the whole module is CGO-free anyway — `modernc.org/sqlite` manifest,
  DuckDB external — so the boundary guards leanness, not just CGO.)
- **No version skew.** `coord`, `replication`, `engine` are always the same version
  because they're the same module — you cannot build `replication` against a stale
  `coord`. The multi-module options reintroduce exactly that skew.

Package DAG (imports point downward):

```mermaid
flowchart TB
  cluster["statefs-cluster"]
  kcluster["pub/sub cluster"]
  node["statefs-node"]
  broker["pub/sub broker"]

  coord["<b>coord</b> — leaf (no heavy deps)<br/>offsets · ack-floor · epoch ·<br/>membership · directory + fence"]
  repl["<b>replication</b> — data-plane<br/>WAL-ship · apply · seal ·<br/>catch-up · failover"]
  engine["<b>engine</b> (pkg/storage)<br/>parquet · sqlite (pure Go) · s3<br/>CGO-free; DuckDB stays external"]

  cluster --> coord
  kcluster --> coord
  node --> repl
  broker --> repl
  repl --> coord
  repl --> engine
  node --> engine
  broker --> engine

  classDef leaf fill:#1b3a2b,stroke:#3ad07a,color:#e8fff2;
  classDef heavy fill:#3a1b1b,stroke:#d05a5a,color:#ffe8e8;
  class coord leaf;
  class engine heavy;
```

- `coord` → nothing heavy. `replication` → `coord` + `engine`.
- **Consumers import only what they need:** clusters → `coord`; node & pub/sub broker →
  `replication` (+ `engine`, which they embed anyway). The statefs-node module stays
  a pure consumer.

**The one rule that keeps it honest:** `coord` must never import `engine` — enforce it
mechanically so the cluster stays CGO-free:

```go
// coord/boundary_test.go — coord must stay engine-free (keeps clusters CGO-free)
func TestCoordHasNoEngineImports(t *testing.T) {
    // packages.Load("./...", NeedImports|NeedDeps);
    // fail if any coord package transitively imports .../engine or go-duckdb.
}
```

**Escape hatch (do not pre-build it):** extract a package to its **own repo** (single
module — a normal dependency) *only* when its release cadence genuinely diverges from
the engine, or a hard firewall is required. The package boundary makes that extraction
mechanical. **Never** in-repo multi-module + `go.work` — it carries the versioning tax
of separate modules with none of the isolation. (Superseded: see the note at the
start of this section.)

---

## 10. Relationship to RFC-0001 and future RFCs

- **RFC-0001 (Replication & write-ordering)** is the **replication consumer** of this
  core — now reframed as a *specialization*: "replicas are internal consumers; the
  ack-floor is the truncation point." Its primitives (offsets, ack-floor, fencing,
  WAL-ship, multi-bucket S3) are the platform's, exercised for HA.
- **proposals/replica-feed-protocol.md** is RFC-0001's concrete protocol — equally a
  specialization of "a consumer tailing the log."
- **Future RFC — pub/sub** will specialize the *pub/sub consumer*: the consumer
  registry, tail-notify, retention/compaction policies, consumer-group semantics, and
  delivery guarantees (at-least-once via offset dedupe; exactly-once at the apply
  boundary).

```mermaid
flowchart TD
  R2["RFC-0002<br/>queryable log platform (this doc)"]
  R1["RFC-0001<br/>replication & write-ordering"]
  RF["proposals/replica-feed-protocol"]
  RM["proposals/replication-modes-and-quorum"]
  R3["RFC-0003<br/>rejoin reconciliation & merge"]
  KR["future RFC — pub/sub"]
  R2 --> R1
  R2 --> R3
  R2 --> KR
  R1 --> RF
  R1 --> RM
```

---

## 11. Open questions

1. **Is pub/sub a near-term goal or a positioning?** If near-term, the pub/sub RFC and
   tail-notify move up; if positioning, RFC-0001 (replication) proceeds and we simply
   *don't paint ourselves out* of the pub/sub view.
2. **Tail-notify mechanism** — push (server-initiated) vs long-poll; per-namespace
   fan-out limits.
3. **Consumer-group semantics** — does a pub/sub broker need partitioned consumer groups
   (competing consumers) or only broadcast (each consumer its own offset)? The former
   adds partition-assignment coordination.
4. **Retention/compaction policy model** — ack-floor + time + size + key-compaction;
   per-namespace config surface.
5. **Workload isolation** — is "class as a placement dimension" enough, or do we need
   per-namespace QoS (rate/CPU/memory) within a node given the shared manifest ceiling?
6. **Delivery guarantee surface** — at-least-once (offset dedupe) is free; is
   exactly-once-apply required for pub/sub consumers, or left to the consumer (idempotent
   handlers)?
