# RFC-0001 — Replication & write-ordering for the statefs cluster

- **Status:** Draft — **decided** (2026-06-27; decision recorded 2026-07): the
  chosen model is **primary-authoritative WAL-ship** (see the §2 as-decided note
  and [RFC-0004 — replica feed protocol](RFC-0004-replica-feed-protocol.md)),
  **built and shipped** as statefs v0.2.0 `pkg/replication` (gRPC). The
  broker-hosted ordering of §7/§11 was **not** adopted; the options analysis
  below is retained as the decision record.
- **Parent:** [RFC-0002 — statefs-cluster as a queryable log platform](RFC-0002-queryable-log-platform.md).
  This RFC is the **replication consumer** of RFC-0002's unifying core — replicas are
  internal consumers of a namespace's log; the replication ack-floor is the truncation
  point. The offset / ack-floor / retention machinery here *is* the pub/sub core.
- **Delivered as a host-agnostic library** (kernel + ports), not a statefs-node feature
  — embedded by statefs-node, statefs-cluster, and the pub/sub broker/cluster. See
  [RFC-0002 §9 "Replication (and the directory) are shared libraries"](RFC-0002-queryable-log-platform.md).
- **Supersedes nothing; refines:** [DIRECTORY-AND-REPLICATION.md](../../archive/DIRECTORY-AND-REPLICATION.md),
  [REPLICAS.md](../../archive/REPLICAS.md), [ARCHITECTURE.md](../../cluster/ARCHITECTURE.md)
- **Depends on (statefs seams):** idempotent/ordered append (dedupe token);
  manifest snapshot + tail-replay bootstrap; per-sealed-block **stream-offset
  watermark** in the manifest (stream-as-WAL recovery); (later) manifest schema
  versioning (D6)

> This RFC captures the design conversation around two coupled questions: **(1)**
> how the cluster routes reads/writes without becoming a bottleneck, and **(2)**
> how a logical node is replicated for HA — and where the unavoidable
> "single total order" authority should live. It is written to **review options**,
> with a recommendation, not to lock in an implementation.
>
> Diagrams are at **C4 levels C1 (context) and C2 (container)** only; C3/C4
> (component/code) are deferred to a detailed design doc once an option is chosen.

---

## 1. Goals & non-goals

**Goals**
- Keep the cluster on the **control plane** (directory), off the data path.
- Provide **redundancy** for a logical node (survive an instance dying).
- Preserve statefs's correctness contract (single total order of appends per state).
- Prefer relocating hard distributed-systems problems onto **systems we already
  operate** (NATS, S3) over hand-rolling them inside statefs/nodes.

**Non-goals (for this RFC)**
- The concrete NATS wiring (parked — but its *role* is decided here).
- Cross-version manifest format migration (statefs D6, parked upstream).
- Multi-region / geo-replication.

---

## 2. Architecture (C4: context & container)

> **As-decided (2026-07):** these diagrams reflect the final direction —
> **primary-authoritative WAL-ship** (the ordering authority is the owning node's
> own WAL; no external bus in the write path — the no-bus-for-durability
> resolution of §6 Option C, made concrete in
> [RFC-0004 — replica feed protocol](RFC-0004-replica-feed-protocol.md)) and
> **resolve-once client discovery** (cache the primary's path; rotation events or
> error-driven re-resolve; the directory is never a per-request hop).

### C1 — System context

Who uses the system and what it depends on. The cluster system is one box here;
the **data plane and control plane split** is drawn at C2.

```mermaid
flowchart TB
  writer["Writer client<br/>in-process embed / gRPC primary<br/>(bus-consumption = app-layer)"]
  reader["Reader client<br/>data explorer / downstream publish service"]
  operator["Operator"]

  sys["statefs cluster system<br/>directory (control) + node groups (data)<br/>write ordering lives on the OWNING NODE's WAL"]

  s3[("S3-compatible object store<br/>sealed blocks + snapshots")]
  pg[("Postgres<br/>directory + registry + terms")]

  writer -->|"resolve once, then write DIRECT to the primary"| sys
  reader -->|"read / query direct"| sys
  operator -->|"admin: cordon / repin / evict"| sys

  sys --- s3
  sys --- pg
```

### C2 — Containers

The system decomposed: the caller (resolve-once + cached path), the control-plane
directory (+ Postgres), and a **replication group** — primary + replicas, where
the primary's WAL **is** the ordered log and replicas pull it over gRPC. Writes
flow **client → primary, direct**; replication flows **primary → replicas**; the
directory carries only control traffic (registration, heartbeats, terms, rotation
events).

The **data path**, top to bottom — the directory never appears on it:

```mermaid
flowchart TB
  sdk["caller - resolver cache<br/>resolve once; rotation events or<br/>re-resolve on fenced/unreachable error"]
  p["PRIMARY instance<br/>orders + WALs + acks locally"]
  r["replica instances<br/>pull WAL, apply, ack marks"]
  s3[("S3-compatible object store<br/>sealed blocks + snapshots [P10]")]

  sdk -->|"write / read / query - direct, cached path"| p
  p -->|"WAL-ship, gRPC pull [built]"| r
  r -.->|"written + heard marks [built]"| p
  p --- s3
  r --- s3
```

The **control plane** (resolve-once, rotation events, register/heartbeat, terms)
is drawn separately in [ARCHITECTURE-C4 §C2](../../cluster/ARCHITECTURE-C4.md) — one concern per
diagram; not duplicated here.

---

## 3. The hard constraint (why this is non-trivial)

statefs assigns row numbers **positionally and locally**: the next append to a
state gets `[MAX(row_end)+1 …]`. Readers reference rows **by offset**. Two
consequences drive everything below:

1. **A single total order of appends per state is mandatory.** Two independent
   writers to the same logical state compute the *same* next row number for
   *different* data → collision, not mergeable divergence.
2. **Renumbering is corrosive.** "Reconciling" two divergent writers means
   renumbering rows, which breaks offset stability for every reader that already
   observed the old numbers.

A replica is also only a **read** replica if it has **its own manifest**. The
manifest is node-local SQLite and is **not** reconstructable from the S3 Parquet
bytes. So replicating block *bytes* (S3 multi-bucket) gives cold-byte durability,
**not** a readable replica.

---

## 4. The conservation law of consensus

You cannot delete the "who orders writes" problem — only **relocate** it. There
are exactly three escape hatches, and statefs's numbering closes one:

| Escape hatch | Mechanism | Viable here? |
|---|---|---|
| **Elect a node** | Leader election among instances (Raft/lease) picks the writer | Yes, but adds consensus to the nodes |
| **Use a log/broker** | A broker/shared log imposes total order; nodes consume it | Yes — relocates ordering to infra we already run |
| **Make writes commutative** | CRDTs / order-independent merge | **No** — positional `MAX(row_end)+1` is inherently order-dependent |

So the real choice is **elect vs broker**. Pushing ordering to a broker is not
"sweeping it under the rug" — it is **buying a solved consensus instead of
building one inside statefs.**

---

## 5. Decision already taken: directory, not proxy

**Today:** the cluster is a directory **+ reverse proxy** (`proxyState`,
`pkg/nodeclient` `httputil.ReverseProxy`). Every state-scoped read/write flows
*through* the cluster → extra hop, bandwidth funnel, availability coupling.

**Direction (confirmed):** the cluster is a **control-plane directory only**. It
owns registration, liveness, the `state_id → node_id` directory, and placement. It
does **not** carry data. Clients **resolve, then connect directly** to the node(s)
(see C2 above). A small **resolver SDK** caches `state_id → …` with a TTL and
re-resolves on a miss/error (self-healing, mirrors the node's `clusterclient`).

This holds regardless of which replication option below we pick.

---

## 6. The replication options

All options keep the directory as `state_id → node_id` (sticky; consistent hashing
places **new** states only; no rebalance on instance churn) and split **logical
node** from **instance** (a `node_id` maps to a SET of instances). They differ in
**who orders writes** and **how copies propagate**.

### Option A — Cluster-coordinated leader (Postgres as coordinator)

One instance per `node_id` is `PRIMARY` (accepts writes), the rest `REPLICA`. The
**cluster** elects/promotes via the registry: a unique partial index
(`WHERE role='PRIMARY'`) makes "exactly one leader" a DB invariant; promotion on
primary death is a single guarded `UPDATE`. Data propagation is a *separate*
concern (see Axis B in [DIRECTORY-AND-REPLICATION.md](../../archive/DIRECTORY-AND-REPLICATION.md)).

- ➕ Trivial; no consensus library; Postgres serializes the election.
- ➕ Lowest write latency (direct append at the primary; read-your-writes is local).
- ➖ Leadership can't change while the cluster/Postgres is unreachable.
- ➖ The cluster is on the **leadership** critical path (still not the data path).
- ➖ Still needs a real **data-propagation** path to make replicas useful for reads.

### Option B — Self-coordinating group, cluster only reflects it

Instances of a `node_id` agree on the primary among themselves (a **fenced lease**
+ epoch, not necessarily full Raft) and **publish** `{primary, epoch, in-sync set}`
to the directory; the cluster stores and serves it for routing but never *decides*
it.

- ➕ Group survives a cluster outage; leadership lives where the data is.
- ➕ Cluster involvement = pure directory ("not in-depth involvement").
- ➖ You now run a lease/fencing mechanism (needs a CAS store + fencing tokens).
- ➖ Without an upstream ordered log this still needs real consensus for ordering.

### Option C — Log as the ordering authority, symmetric consumers (no node election) ★

No node is elected, because **no node originates the order.** One **ordered
partition/log per `node_id`**; every instance is a **symmetric consumer**.

- **Writes** (from HTTP / gRPC / NATS — all of them) **publish to the subject**.
  The broker assigns the total order. Multiple producers are fine.
- Every instance applies the same ordered stream via `engine.Append` in order.
  Same input order + deterministic append ⇒ **identical manifests, independently,
  with no inter-node coordination.**
- **There is no PRIMARY.** Reads → any caught-up instance; failover = "route
  elsewhere," not "promote." A new/recovered replica replays from its durable
  offset.
- The engine is fed **only** by the consumer. The HTTP/gRPC append handler becomes
  "publish to the subject," not "write to the engine" → single-writer is trivial
  (the consumer is the only writer) and replicas are *free* (just more consumers).

```mermaid
flowchart LR
  c1["client / HTTP / gRPC / NATS"] -->|publish append| S[("ordered log<br/>per node_id")]
  S --> i1["instance 1 consumer"]
  S --> i2["instance 2 consumer"]
  S --> i3["instance 3 consumer"]
  rc["reader"] -->|resolve + read direct| i2
```

- ➕ **No node-level leader election at all.** The election that remains lives
  *inside* the broker (JetStream Raft), where it is a solved problem.
- ➕ Replicas are genuine read replicas (each builds its own manifest from the log).
- ➕ Cluster is the thinnest possible: `state_id → node_id → {subject, consumers + lag}`,
  **no leadership field at all.**
- ➖ Write latency = log round-trip; **read-your-writes** needs offset tracking.
- ➖ Broker availability is on the write path.
- ➖ Broker **stream-count scaling** with the number of logical nodes.
- ➖ Retention: the log can't be the eternal source of truth → cold-bootstrap path.

> **Concrete protocol:** the low-latency realization of Option C — primary orders +
> WALs + acks locally, ships an ordered WAL stream with rotation markers, replicas
> seal identical blocks to their own S3 buckets and report watermarks — is drawn out
> in [RFC-0004 — replica feed protocol](RFC-0004-replica-feed-protocol.md)
> (topology, steady-state, replica-lifecycle, and failover diagrams). It keeps
> ordering local (no broker on the ack path) and isolates the only consensus step to
> **fencing at failover**.

### Option D — Dual-writer — **rejected**

Two instances both accept writes independently. With positional row numbering this
guarantees collisions whose only resolution is **renumbering**, which breaks the
offset contract readers depend on. The only way dual-writer "works" is if both
writers feed a shared total order upstream — at which point it *is* Option C. **Do
not pursue.**

---

## 7. If we pick the log model: where does ordering live?

Option C relocates the order-authority into a system that totally-orders and is
itself HA. Two candidates, **both already in our stack**:

### 7a. NATS JetStream — one stream per `node_id`

- ➕ Incumbent write path; symmetric-consumer replication with **zero new infra**.
- ➕ Ordering + durability + fan-out + retention in one system.
- ➖ Per-stream overhead bounds the number of logical nodes (JetStream limits).
- ➖ Operating clustered JetStream HA is now write-path-critical.

### 7b. Object-store-as-log (S3-compatible object store) — Warpstream/Neon-style

S3 is the durable, ordered truth for sealed segments; a **thin sequencer** only
orders the **hot tail**.

- ➕ Pushes the heavy, stateful HA part onto **S3, which we already run** and
  already depend on (statefs offloads blocks there).
- ➕ Cheap, effectively unbounded retention; bootstrap-from-S3 is native.
- ➖ Higher tail latency than a broker; we build the thin hot-tail sequencer
  (which itself needs to be HA — a smaller version of the same problem).

> **Reframed decision:** the question is not "can we avoid the hard problem"
> (no) — it is **"which already-HA system hosts the ordering: NATS or S3?"**

---

## 8. Granularity: per-`node_id` vs per-`state_id`

- **Per-`node_id` (recommended).** Replication group = placement unit = log
  partition — one concept. Bounded stream count (= # logical nodes). Per-state
  order is preserved as a subsequence of the per-node_id order.
- **Per-`state_id`.** Maximum parallelism, but potentially millions of
  streams/subjects — operationally heavy for a broker; only attractive with
  object-store-as-log where "a log" is cheap.

---

## 9. Costs we own regardless (clear-eyed list)

1. **statefs seam — idempotent append (required).** The broker/log gives ordering
   + at-least-once; **exactly-once apply** is ours via a dedupe token
   (`subject+sequence` or client id). Without it, redelivery adds phantom rows and
   replicas diverge.
2. **Read-your-writes.** Publish returns the log sequence; a reader waits until the
   target instance's **applied-offset ≥ that sequence**. We already collect per-node
   telemetry, so exposing applied-offset is a small extension.
3. **Cold replica bootstrap & retention.** A fresh replica replaying all history is
   expensive and forbids log expiry. Clean answer: bootstrap from **sealed S3
   blocks + a manifest snapshot**, then replay only the **WAL tail** from the
   snapshot's offset (ties into statefs `Snapshot`/`MaterializeLocal`).
4. **Async write semantics.** In Option C a write acks as "published & ordered,"
   not "durably queryable." Fits the existing NATS-driven grain; a synchronous,
   low-latency read-your-writes requirement would push back toward Option A.

---

## 10. Dedup, replay, and the local WAL (stream-as-WAL)

With a **single ordered partition**, dedup collapses to an **offset comparison**,
and the node's **local WAL becomes redundant** — the stream already *is* the
durable ordered log.

**Dedup = offset high-water-mark.** Every message in a single ordered partition has
a monotonic stream sequence. The consumer persists "last applied seq N"; on
redelivery *or* replay it skips any `seq ≤ N`. No arbitrary dedupe-token seen-set
is needed (that is only required for the generic, *unordered* at-least-once case).
The "dedupe token" listed under "Depends on" above is, here, just `stream_sequence`.

**Don't log replayed/consumed messages locally.** The local WAL exists to recover
the *unsealed tail* after a crash. But if the tail is still in the stream (within
retention), it is re-derivable — so a stream-fed node can persist **only sealed
blocks + the last-sealed stream offset** and skip the tail WAL entirely. Recovery
= "replay the stream from `last_sealed_offset`."

| | Tail durability | Dedup state | On restart | Cost |
|---|---|---|---|---|
| **WAL-backed** (statefs today) | local WAL fsync | applied-offset | recover memtable from WAL | double durability (stream **and** WAL) |
| **Stream-backed** (stream-as-WAL) | the stream | last-sealed offset | replay tail from last-sealed offset | re-derive tail each restart; retention coupling |

Stream-backed removes the write-amplification we just tuned WAL fsync modes for.
**For a stream-fed replica the stream is the WAL, so statefs runs with its local
WAL effectively off.** Note the tension — same knob, opposite setting, not a fork:
a **standalone** node still wants the local WAL; a **stream-fed** node wants it off.

**The correctness hinge:** the durable offset must only advance to
**durably-recoverable** state. In the no-WAL model that means `last_sealed_offset`,
**never** "last received." Advance it to the in-memory tail without a WAL and a
crash silently *loses* rows the dedup logic then skips forever.

**Three constraints stream-as-WAL imposes:**
1. **Atomic seal + offset commit.** Sealing a block and advancing the durable
   offset must be atomic, or recovery re-seals already-sealed rows → duplicate
   block. The clean seam: **the manifest records the stream-offset watermark per
   sealed block**, so recovery resumes exactly. (statefs already commits
   compaction atomically via `ReplaceBlocks`; the seal path needs the same.)
2. **Retention coupling.** The stream must retain back to the **minimum
   `last_sealed_offset` across all instances** of the `node_id` (the slowest
   replica). Down longer than retention ⇒ can't tail-replay.
3. **Snapshot-bootstrap is the mandatory fallback** for #2: an instance lagged past
   retention bootstraps from **S3 sealed blocks + a manifest snapshot**, then
   replays from the snapshot's offset. So we need the snapshot+offset path
   regardless.

---

## 11. Recommendation (for review — historical; see the verdicts in brackets)

1. **Directory-only** cluster — make resolve the primary path, add the resolver
   SDK, deprecate `proxyState`. (Independent of replication; do first.)
   *[Adopted — proxy is legacy, being removed.]*
2. **Adopt Option C** (log as ordering authority, symmetric consumers) as the
   target replication model — it is the only one that yields true read-replicas
   *and* requires **no node-level leader election**, relocating the unavoidable
   election into the broker where it is solved. *[Superseded: the adopted design
   keeps ordering on the primary's own WAL (the low-latency realization noted in
   §6 Option C) with directory-refereed promotion + term fencing — no broker on
   the write path.]*
3. **Host ordering in JetStream per-`node_id` first** (incumbent, zero new
   infra); treat **S3-as-log** as the evolution if stream-count or broker-ops
   become the pain point. *[Not adopted; NATS parked as an upstream option.]*
4. **Stream-as-WAL** for stream-fed instances (statefs WAL off; persist sealed
   blocks + per-block offset watermark; dedup = offset compare). *[Not adopted —
   the local WAL stays; replicas apply via idempotent `AppendAt` and dedup by
   position.]*
5. Build the **cluster-side instance/group model now** (instance table, instance-
   aware registry, `Resolve(stateID, intent)`) behind a seam where **instances
   report applied-offset/lag, not roles** — so it is identical whether leadership
   is later a broker (C), a lease (B), or a bootstrap cluster election (A).
   *[Adopted — built + wired in the cluster module (P4).]*

Build order is decoupled from the replication decision: the schema + resolve API
are the same across A/B/C, so we can ship the cluster-side model and the
directory-only refactor before committing the data path.

---

## 12. Open questions (need answers to proceed)

1. **Order of magnitude of logical nodes** — tens / hundreds / thousands? This is
   the dial that picks **JetStream-per-node_id** (low/medium) vs **S3-as-log or
   coarser partitioning** (high).
2. **Do we accept async write semantics** (write = "published & ordered";
   queryability follows the consumer)? A "no" pulls us toward Option A.
3. **Lease/CAS substrate for Option B** (if we ever want cluster-independent
   leadership) — Postgres advisory locks? etcd? Or is "broker owns it" (C)
   sufficient that B is never needed?
4. **Retention/bootstrap ownership** — confirm statefs can produce a manifest
   snapshot + offset so tail-replay bootstrap is real (vs full-history replay).
5. **WAL-backed vs stream-as-WAL** for clustered nodes — and does statefs expose a
   per-block stream-offset watermark in the manifest so seal+offset commit is
   atomic and recovery is exact?
