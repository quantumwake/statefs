# RFC-0004 — ReplicaFeed protocol (WAL-ship replication)

- **Status:** Adopted — semantics normative (2026-06-27; promoted from
  `proposals/replica-feed-protocol` to the RFC series 2026-08-01); the data plane is
  **built** (statefs v0.2.0 `pkg/replication`, gRPC pull per D1). The
  multi-bucket S3 / bootstrap legs are P10; the open questions at the bottom
  carry their taken verdicts.
- **Parent:** [RFC-0001 — Replication & write-ordering](RFC-0001-replication-and-write-ordering.md)
  (this is the concrete protocol for §6 Option C's *queryability* leg + §"ReplicaFeed port")
- **Relation to other docs:** [REPLICAS.md](../../archive/REPLICAS.md) (instance model),
  [DIRECTORY-AND-REPLICATION.md](../../archive/DIRECTORY-AND-REPLICATION.md) (directory-only cluster)
- **Wire contract:** the concrete gRPC service/messages, connection state machine, and
  sequences are in [replicafeed-grpc-protocol.md](RFC-0006-replicafeed-grpc-protocol.md).

---

## Summary

A logical `node_id` is a **replication group**: one **primary** instance (assigned
by the directory pin, *not* elected) plus N **replicas**. The primary orders writes
locally, acks on its own group-commit WAL fsync (low latency, no broker on the
critical path), and ships an **ordered WAL stream with rotation markers**. Each
replica applies the stream **deterministically**, seals **identical** blocks at the
marked offsets, PUTs them to **its own** S3 bucket, and reports two markers back to
the primary. The primary truncates the stream at the slowest replica's *written*
mark. Failover promotes the **most caught-up** replica and fences the old primary.

**Properties:** ordered + low-latency writes; **writes never block on replica
health**; multi-bucket geo-durability as a *side effect* of geo-distributed
replicas; the only consensus-flavored cost is **fencing at failover**; the cluster
stays a pure **directory**.

---

## Roles & the key invariant

- **Primary = owning node**, assigned by the directory pin `state_id → node_id`.
  There is **no election in steady state** — placement *is* the assignment.
- **Single-writer per state** is preserved because exactly one instance (the
  primary) appends to the engine; replicas only *apply a stream they did not order*.
- **Rotation is primary-driven and stream-encoded** (the refinement that makes this
  work): the primary decides *when* to rotate using local triggers
  (`SegmentMaxBytes` / `MemtableMaxBytes` / `SegmentMaxAge`) but emits the rotation
  as a **`ROTATE@offset` record in the stream**, so every replica seals identical
  blocks at identical offsets. Standalone node → rotation stays local; replicated
  node → rotation is a stream event.

> Why identical blocks matter: only then are the per-replica S3 buckets
> **interchangeable** copies (same files, same row ranges), so the manifest is
> portable and "fetch a block from any live bucket on failover" holds. Without
> stream-driven rotation, replicas under different memory/timing seal different
> block boundaries and the buckets diverge.

---

## Topology (C2)

```mermaid
flowchart TB
  C["Client (writer)"]

  subgraph group["logical node_id — replication group"]
    P["PRIMARY instance<br/>orders · WAL · group-commit fsync · acks"]
    R1["REPLICA A"]
    R2["REPLICA B"]
  end

  FEED[("ReplicaFeed stream<br/>ordered WAL + ROTATE markers")]
  B0[("S3 bucket · region-0")]
  B1[("S3 bucket · region-1")]
  B2[("S3 bucket · region-2")]
  DIR[("Directory (cluster)<br/>control plane only")]

  C -->|"append (low-latency)"| P
  P -->|publish ordered WAL| FEED
  FEED --> R1
  FEED --> R2

  P -->|PUT identical blocks| B0
  R1 -->|PUT identical blocks| B1
  R2 -->|PUT identical blocks| B2

  R1 -.->|written + heard marks| P
  R2 -.->|written + heard marks| P
  P -.->|lag / health summary| DIR
  DIR -.->|"primary-rotation events (subscribe) / re-resolve on error"| C
```

- **Write path** (`C → P → ack`) never touches the stream, the directory, or S3 —
  that is the low-latency guarantee.
- **Replication** (`P → FEED → replicas → S3`) is entirely **off the ack path**.
- **Control** (`replicas → P` marks, `P → DIR` summary) is the only cluster-facing
  traffic, and the cluster only consumes a *summary* for routing.

---

## The steady-state loop (sequence)

```mermaid
sequenceDiagram
  autonumber
  participant C as Client
  participant P as Primary
  participant S as ReplicaFeed stream
  participant R as Replica
  participant B as Replica's S3 bucket

  C->>P: append(state_id, records)
  P->>P: WAL append — assign rows MAX(row_end)+1
  P->>P: group-commit fsync (batched)
  P-->>C: ACK — ordered + locally durable
  Note over C,P: critical path ends here (no broker / S3 / directory)

  P->>S: publish WAL records (ordered, epoch-tagged)
  R->>S: consume in order
  R->>R: apply deterministically (identical rows)

  P->>S: publish ROTATE @offset N (local trigger fired)
  R->>R: seal block at offset N (identical boundaries)
  R->>B: PUT sealed block
  B-->>R: PUT confirmed (recoverable)
  R->>P: written mark = N (this rotation is durable)

  loop fast timer (~seconds)
    R-->>P: heard mark = Y (applied, healthy)
  end

  P->>P: truncate stream up to min(written mark over replicas)
```

---

## Two progress markers per replica

**The problem in one line:** a replica *receives* a write (holds it in memory) well
before it has *permanently saved* it (WAL written to your durability level, or sealed
to a block). Those are two different moments, and different decisions need different
ones — so every replica reports **two** positions, not one.

### Picture it as a lecture

| In a lecture… | …in the system |
|---|---|
| The professor speaking, in order | the **primary** shipping the ordered write stream |
| A **student** | a **replica** |
| **Hearing** a sentence (it's in your head) | **heard** — the write is in the replica's memory |
| **Writing it into your notebook** (permanent) | **written** — durable to disk (page/`fsync`) or sealed to S3; survives a crash |
| The **class recording** you can re-listen to | the **durable stream** (replay) |
| **Erasing** old recording to free space | **truncating** the stream |

A student has almost always **heard more than they've written down.** The sentences
heard-but-not-yet-written live *only in their head*: if they zone out (the replica
crashes), those are gone — **unless** they can re-listen to the recording.

So each replica tells the primary two things: **how far it has heard** and **how far
it has written down.** (Formal names: *heard* = `applied offset`; *written* =
`durable checkpoint`.)

### A record's journey

Every write moves left-to-right through these stages; the two markers just point at
how far a given replica has gotten.

```mermaid
flowchart LR
  s["① said<br/>(in the stream)"]
  a["② heard<br/>(in replica memory)"]
  d["③ written<br/>(durable: disk / S3)"]
  t["④ everyone wrote it<br/>(safe to erase from stream)"]
  s --> a --> d --> t
  classDef risk fill:#3a2b1b,stroke:#d0a03a,color:#fff7e8;
  classDef safe fill:#1b3a2b,stroke:#3ad07a,color:#e8fff2;
  class s,a risk;
  class d,t safe;
```

- **Amber = could still be lost** on a crash (only in memory, or only in the stream).
  **Green = safe** (durable; survives a crash).
- The **gap between "heard" and "written"** is the whole point: that data is real and
  answerable to readers, but not yet crash-proof on this replica.

### Why two markers? Three short examples

**① Erasing the recording — use "written", never "heard".**
A replica has *heard* up to #100 but only *written* up to #70. If we erased the
recording up to #100 (trusting "heard") and that replica then crashed, it would forget
#71–100 (only in its head) **and** be unable to re-listen (we just erased it). Lost for
good. Hence:

> **Erase rule:** erase the recording only up to the *lowest* "written" mark across
> **all** replicas — so whatever's left in any replica's head can always be re-heard.

**② Reading your own write — use "heard".**
A client writes, gets back "you're at #95," and immediately reads. The value is
answerable the moment a replica has *heard* #95 — it's in memory; no need to wait for
it to be written. So that read goes to any replica whose **heard** mark ≥ #95.

**③ The professor collapses (failover) — promote whoever *heard* the most.**
Replicas have heard up to #100, #98, #80; the primary dies. We promote the one that
**heard the most** (#100) — most complete picture — and anything a slower replica
missed, it re-listens for from the recording. The only writes truly lost are ones the
professor *said but no replica heard yet*. If even that is unacceptable, use
synchronous mode (below).

### Two small rules that follow

- **Write it down before you promise it.** Move the **written** mark only when the
  data is *truly recoverable* — at your chosen durability level (page-cache flush,
  `fsync`, or "sealed block confirmed in S3"), never just because a block was
  assembled in a buffer. Otherwise the erase rule could delete something a replica
  hasn't actually saved.
- **Cadence.** "Written" advances once per rotation, and the primary forces a rotation
  at least every `SegmentMaxAge` (**30s**) — so even an idle state advances "written"
  (and lets the stream be trimmed) at least twice a minute. The fast heartbeat carries
  "heard" in between, which tells the cluster a replica is alive and how far behind.

**Synchronous mode (optional, zero-loss).** By default the primary acks as soon as
*it* has the write — it never waits on replicas (see next section). If you can't
tolerate losing the last few un-replicated writes on a primary crash, ack only after
**K replicas have heard it**: zero loss, higher latency, one knob (quorum K). See
RFC-0001 "sync vs async durability."

---

## Writer availability & fencing

The hard rule first, then the one exception, then the mechanism and the charts.

### Rule: a write never waits on a replica

The primary acks a write the instant **its own** WAL reaches the chosen durability
level (page-cache flush or `fsync`). It does **not** wait for any replica. So a
replica that is slow, behind, or **entirely down never blocks or slows writes** — it
just falls further behind and catches up later from the stream. Write availability
depends only on the primary's own disk.

A down replica has exactly one consequence, and it is **not** a write stall: the
*erase rule* (`min` written across replicas) can't advance, so the stream grows on
disk. That's a **capacity** issue — alert, and after a grace period **evict** the dead
replica from the group so the `min` moves again.

### The one thing that may stop a primary — and why

A primary must stop only to protect **single-writer safety**. statefs numbers rows
positionally (`MAX(row_end)+1`), so **two primaries writing the same state at once
corrupt each other** — overlapping row numbers, divergent manifests, no clean merge
(RFC-0001 §3). The invariant we may never break:

> **At most one primary per state accepts writes at any instant.**

The only time this is at risk is **failover**: the directory thinks primary `P1` died
(missed heartbeats) and promotes `P2`, but `P1` is actually alive — just
**partitioned** from the directory, or **paused** (GC / VM freeze). Now two primaries
could be writing. **Fencing** makes the old one harmless.

### Mechanism: a fencing token (core) + an optional lease

**Core — fencing token (epoch).** Every promotion bumps a monotonic `epoch`. Every
write the primary *ships to the stream* carries its epoch, and **the stream rejects any
stale epoch.** Consequence: a superseded `P1` can keep appending to its *own* WAL, but
the moment it ships, the stream refuses it → `P1`'s writes never reach replicas, and
the new primary's history is the only one that propagates. **No corruption, ever — and
the primary never has to block proactively.** It stops only when it *discovers* it's
been superseded (a ship comes back "stale epoch").

That alone satisfies the rule: the writer keeps going until something concrete tells
it to stop. The cost: a *partitioned* `P1` keeps **acking** writes it can't ship — and
those acked-but-orphaned writes are lost when it finally fences (same loss-class as an
async crash, just a possibly longer tail).

**Optional — lease (bounds that loss).** If a partition-length tail of lost-but-acked
writes is too much, add a lease: `P1` holds a lease (TTL `L`) from the directory and
must renew it; if it can't, it **self-fences at `L − margin`**, *before* the directory
promotes anyone (the directory waits out the full `L`). This bounds the orphaned-ack
window to ~`L`. The token still backs it up for the *paused* case (a frozen `P1` that
thaws after `L` still thinks its lease is valid — but its epoch is now stale → ships
rejected).

> **Token** = safety (mandatory, never self-blocks). **Lease** = bounded staleness
> (optional, self-blocks only when it has lost contact with the directory). Add the
> lease only if the orphaned-ack window matters. *Simplest correct core = token-only.*

### Fencing conditions (precise)

A primary goes **FENCED** (rejects writes) when **either**:

- **C1 — Superseded (mandatory).** A ship is rejected with a higher epoch, or it reads
  a newer leaseholder. *Immediate.*
- **C2 — Lease un-renewable (only if leases are enabled).** It hasn't renewed within
  `margin` of TTL. *Self-fence; bounds the partition orphaned-ack window.*

**Not** a condition: *replica health.* Replicas down → keep writing.

### State chart

```mermaid
stateDiagram-v2
  [*] --> WRITING: acquire epoch e (+ lease, if enabled)
  WRITING --> WRITING: writes flow — replica health irrelevant
  WRITING --> FENCED: C1 superseded (stale epoch seen on ship)
  WRITING --> FENCED: C2 lease un-renewable (leases on)
  FENCED --> WRITING: re-acquire as fresh epoch e' (still designated & uncontested)
  FENCED --> [*]: evicted / drained
  note right of WRITING
    accept writes,
    ack on local WAL durability,
    ship async (epoch-tagged)
  end note
  note right of FENCED
    reject writes (409);
    client re-resolves via directory
  end note
```

### "Accept this write?" (logic)

```mermaid
flowchart TD
  W["write arrives at primary"] --> E{known to be<br/>superseded?<br/>(C1)}
  E -- yes --> F["reject 409 → client re-resolves"]
  E -- no --> L{leases on AND<br/>within expiry margin?<br/>(C2)}
  L -- "yes (can't renew)" --> F
  L -- "no / leases off" --> A["append to WAL · durability per policy · ACK"]
  A --> S["ship to replicas (async, epoch-tagged)"]
  A -. never waits on .-> R["replica health"]
```

### Why no overlap (timeline, leases enabled)

```mermaid
sequenceDiagram
  autonumber
  participant P1 as P1 (old primary)
  participant DIR as Directory
  participant P2 as P2 (→ new primary)
  Note over P1,DIR: P1 holds epoch e, lease TTL = L
  Note over P1: t1 — partitioned, renew starts failing
  Note over P1: t1 + (L − margin): SELF-FENCE (stop writing)
  Note over DIR: waits out full L before acting
  DIR->>P2: t1 + L: promote, epoch = e+1
  P2->>P2: writes under e+1
  Note over P1,P2: P1 silent since t1+L−margin; P2 starts at t1+L → gap, no overlap
  Note over P1: if P1 thaws later: ships under epoch e < e+1 → stream rejects (token)
```

Without leases, drop the self-fence step: `P1` keeps acking through the partition and
fences at **C1** when the partition heals. Safety still holds (the token blocked every
ship), at the cost of the larger orphaned-ack tail.

---

## Replica lifecycle

```mermaid
stateDiagram-v2
  [*] --> BOOTSTRAP
  BOOTSTRAP --> CATCHING_UP: load manifest snapshot + blocks from S3,<br/>resume stream at snapshot offset
  CATCHING_UP --> IN_SYNC: heard ≥ head − lag_bound
  IN_SYNC --> CATCHING_UP: fell behind lag_bound
  IN_SYNC --> PRIMARY: promoted on failover (most caught-up)
  CATCHING_UP --> BOOTSTRAP: lagged past stream retention
  IN_SYNC --> [*]: evicted / drained
  CATCHING_UP --> [*]: evicted / drained
```

- **BOOTSTRAP** uses the cold path: a **manifest snapshot in S3** + sealed blocks
  from any live bucket, then resume the stream from the snapshot's offset (so a new
  replica never replays all of history). This is why the stream alone is not the
  sole source of truth and why retention can be bounded.
- A replica serves **reads** only when `IN_SYNC` (directory routes reads only to
  in-sync instances; writes always to the primary).

---

## Failover

When the directory declares a primary down, it promotes the **most caught-up** replica
and bumps the epoch (fencing the old primary — see *Writer availability & fencing*).

```mermaid
sequenceDiagram
  autonumber
  participant D as Directory
  participant P as Primary (down)
  participant A as Replica A (heard=120)
  participant B as Replica B (heard=100)

  Note over P: heartbeats stop (dead or partitioned)
  D->>D: detect down · bump epoch (fence old primary)
  D->>A: promote — most caught-up (highest heard)
  A->>A: become PRIMARY; assign new rows from its tail
  A->>B: ship ReplicaFeed under new epoch
  B->>A: re-subscribe; resume from its written mark
```

- **Promote the most caught-up replica** (highest *heard*) — it has the most data and
  re-derives any gap from the stream. The *written* mark is only the truncation floor,
  not the promotion key (see *Two progress markers*). *[As-built (P4) the arbiter
  promotes on reported **written** heads (durable) — with heard≈written in the
  applied-then-mark loop — and D4-9 hardens this by polling candidates' actual
  heads before Promote.]*
- **Lost on failover** = only writes the old primary acked but never shipped (orphaned
  in its WAL). Async default makes this a small tail; **leases** bound it to ~`L`;
  **synchronous mode** eliminates it (ack after K replicas heard).
- *How* the old primary is guaranteed silent is defined in *Writer availability &
  fencing* (token, and optionally lease).

---

## Control-traffic routing (keeps the cluster a directory)

- **The two marks flow replica → primary** (group-internal). They govern truncation
  and promotion, so the replication control loop is **self-sufficient**: if the
  directory is down, replication keeps working.
- The primary sends only a **periodic lag/health summary → directory**, used for
  **read routing** and **placement**. The directory never decides leadership; it only
  detects down-primaries and assigns the epoch on failover.
- **Callers never route through the directory per-request.** A caller resolves a
  namespace once, caches the primary's direct path, and learns of a **primary
  rotation** either by **subscribing to rotation events** from the directory (push)
  or **lazily** — use the cached path until it errors (fenced stale-term /
  unreachable), then re-resolve. Safe because of fencing: a stale cache can only
  produce an error, never a corrupt write; the subscription is a latency
  optimization, the error-driven path is the correctness floor.
- This honors RFC-0001 §5: the cluster carries control *summaries* and *rotation
  events*, never data and never the replication control loop.

---

## Terminology & layers (normative)

**Layers of one namespace's data** — use **segment** only for WAL forms, **block** only
for sealed Parquet; never "block" for a WAL segment:

| Term | Layer | Form | In manifest? |
|---|---|---|---|
| **active segment** | WAL | writable WAL file + memtable | no |
| **frozen/pending segment** | WAL | immutable WAL file awaiting the sealer | no |
| **sealed-retained segment** | WAL | WAL file kept *after* its range sealed (Option A) | no (its block twin is) |
| **block** | Parquet | immutable columnar block | **yes** (`RowStart`/`RowEnd`) |

**Position vs offset:**
- A segment/block is `(RowStart, RowCount)` → range `[RowStart, RowEnd]`, with
  `RowEnd = RowStart + RowCount − 1` and `RowStart = prev.RowEnd + 1` (contiguous).
- **position** (absolute) = a row's global index = `RowStart + offset`; this is the
  replication resume point (the Kafka-style "log offset").
- **offset** (relative) = intra-segment index `0…count−1`; what `wal.Reader.ReadAt(from,n)` takes.
- Endpoint source by layer: **block** → manifest `RowEnd`; **any WAL segment** →
  `RowStart + count` (derived). The **active segment**'s usable head =
  `RowStart + flushed_count − 1` (grows with appends; only the *flushed* prefix is readable).

**"Slot" — two different things; never say "slot" unqualified:**

1. **Segment lifecycle state** (what a WAL file *is*): every segment walks
   `ACTIVE → FROZEN/pending → SEALED` (block committed to the manifest —
   `InsertBlock` is the commit point), then at retire (`retireHead`) one of:
   - **retained** — a *retention hold* is registered → the WAL file is kept,
     coexisting with its block, until `ReplicationFloor > RowEnd` → **pruned**;
   - **deleted** — no hold → the file is removed immediately (pre-replication
     behavior, byte-for-byte).

   So **retire ≠ remove**: retiring means "block committed; drop the segment from
   the unsealed view (freeing memtable RAM)" — whether the WAL *file* then lives
   or dies depends solely on the hold.

```mermaid
stateDiagram-v2
  direction LR
  ACTIVE --> FROZEN: rotation trigger
  FROZEN --> SEALED: block committed (InsertBlock)
  SEALED --> retained: retire w/ retention hold
  SEALED --> deleted: retire, no hold
  retained --> pruned: ReplicationFloor > RowEnd
```

2. **Retention hold** (Postgres's *replication slot* — we say **hold** to avoid the
   collision): a per-namespace **registration** created by
   `SetReplicationFloor(ns, row)`. Registered: the promise that **at retire, a
   segment's WAL file is kept rather than deleted**, back to `row`. Advanced/
   deregistered: the **floor** — min durable ack over the replica set, computed
   *outside* the engine (the engine stores one scalar and never knows the members).
   Note the hold modifies **retire only**: sealing (`InsertBlock`) is untouched —
   the range is already block-committed; the file just happens to be retained for
   replica flooring. Unsealed WAL (active/frozen) is on disk regardless, hold or no
   hold.

**Invariant — seal ≠ retain (do not conflate):**
- **Sealing** (segment → block) is **prompt**, on the normal size/count trigger; it
  **frees memtable RAM** and makes the range queryable. It is **not** gated on replicas.
- **WAL-file deletion** is gated on **`ReplicationFloor > RowEnd`** (all durability-quorum
  replicas consumed the range). Between seal and floor-passing, the range exists as
  **both** a Parquet block *and* a retained WAL segment (row-oriented + columnar twins).
- Consequence: a lagging replica costs **disk** (retained WAL ∝ lag), **never RAM**.
  Delaying seal until consumption would balloon primary memory — forbidden.

---

## The replication stream is an ordered ops log

What the primary ships is **not** "the WAL" (rows only) — it is an **ordered operations
log**: append records **interleaved with `ROTATE` and `COMPACT` control ops, in offset
order**. Replaying it reproduces a replica's rows *and its block set*.

Offsets (offset ≡ global row number, since 1 WAL record = 1 row):
- **Appends carry their offset for free** — a block's `RowEnd` already is its offset
  endpoint; no extra bookkeeping (this is why a separate manifest offset column, seam
  2c, is redundant *for appends*).
- **Control ops must be explicitly offset-stamped** — a `ROTATE`/`COMPACT` is a
  *decision*, not a row, so it is tagged with the row position at which it happened, to
  place it in the ordered stream. So offset-stamping does not disappear; for control ops
  it lives in the ops log, not the manifest.

Why rows alone are not enough:

```
primary: rows 0..99
         ROTATE                                   @100   seal block [0..99]
         rows 100..199
         ROTATE                                   @200   seal block [100..199]
         COMPACT [0..99] + [100..199] -> [0..199]  @200
```

Ship only the rows and a replica has identical *rows* but does not know where the
primary sealed or merged → it builds **different blocks**. Ship the ops log and every
node builds **identical blocks** (with deterministic block ids derived from
`[RowStart,RowEnd]`, seam 2f).

```mermaid
flowchart LR
  a["APPEND 0..99"] --> r1["ROTATE @100"] --> b["APPEND 100..199"] --> r2["ROTATE @200"] --> c["COMPACT [0..99]+[100..199]→[0..199] @200"]
```

**Persistence (seam 2g):** the **WAL gains `ROTATE`/`COMPACT` record types** → the WAL
*is* the ops log, so forwarding = stream the WAL. The primary is authoritative; replicas
apply the ops **blindly** (no dependence on identical config or deterministic
re-derivation).

### How much of the ops log is actually needed — v1 vs P9
- **v1 (reads → primary):** replicas only catch up **rows** (for failover safety); they
  do not serve reads, so their block layout is irrelevant. The cursor is **append-only**;
  `ROTATE`/`COMPACT` ops and control-op offset-stamping are **not built**. Replicas
  rotate/compact locally.
- **P9 (reads-from-replica / direct cross-node Parquet reads):** block sets must match
  across nodes → the cursor streams the **full ops log**, control ops are offset-stamped
  (2g), block ids are deterministic (2f), and age/TTL compaction is off.

So the ops log is the **end-state** model; **v1 exercises only its append slice.**

---

## statefs seams this requires

1. **Stream-encoded rotation** — primary emits `ROTATE@offset`; `Append`/seal can be
   driven by a stream marker, not only local triggers.
2. **Deterministic seal + deterministic block IDs** — identical ordered input +
   identical `ROTATE` points ⇒ identical sealed blocks; the **block id/key must be
   derived from `[RowStart,RowEnd]`** (drop `uuid.New()`) so the same rows = the same
   file on **every** node (logical/key identity; byte-identity not required).
2b. **Consistent compaction** (required for direct cross-node Parquet reads) — the
   *live block set* must match on every node. **Age/TTL compaction (`CompactMaxBlockAge`)
   OFF** (wall-clock → divergent); **count-based only** (`MinBlocksToCompact`), and the
   merge decision applied at a **deterministic applied-log point** — a replicated
   `COMPACT` op *or* a synchronous evaluation at seal boundaries. A wall-clock-interval
   compactor diverges transiently even with count triggers.
3. **Idempotent apply** — dedupe by `stream_offset` (skip `≤ heard`); see RFC §10.
4. **Per-block stream-offset watermark in the manifest** — for atomic seal+offset
   commit and exact recovery (RFC §10 constraint 1).
5. **Manifest snapshot + offset to S3** — for bounded-retention bootstrap (replica
   lifecycle BOOTSTRAP).
6. **Multi-bucket block tier** — a replica PUTs to its own bucket; manifest tracks
   `block → {bucket, region, status}` and a reconciler retries failed PUTs.
7. **Epoch tag on ship + stream-side epoch check** — the fencing token: the stream
   rejects a stale epoch (core of single-writer safety).

---

## Open questions (verdicts appended as taken)

1. **ReplicaFeed transport** — NATS subject per `node_id`, or a direct
   primary→replica gRPC stream? (Bus = durable + fan-out for free + bounded
   retention; gRPC = lower latency, but we own retention/replay/backpressure.)
   *[Decided D1: gRPC streaming pull — built.]*
2. **Sync vs async durability** — ack on local WAL only (async, bounded loss on
   failover) vs ack after ≥K replicas heard (sync, zero-loss, higher latency). Likely
   a per-state policy. *[Decided D3: async W=1 default; sync W=majority opt-in (P7).]*
3. **Fencing model** — token-only (max availability, orphaned-ack tail = partition
   length) vs token + lease (bounds the tail to ~`L`, at a small self-fence window).
   Substrate: directory Postgres (monotonic epoch column / advisory lock) reuses what
   we have. *[Decided D2/D8: term (token) + lease, self-fence on majority-loss only;
   PG-arbiter v1 → etcd P8.]*
4. **Marks sink** — confirm marks flow replica→primary direct (group-internal) vs via
   the directory. This proposal recommends direct, with only a summary to the directory.
   *[Confirmed: direct (ReportMarks stream); summary rides the heartbeat.]*
5. **Read-your-writes** — client gets the assigned offset on ack; a read needing it
   waits for an `IN_SYNC` replica whose *heard* ≥ that offset, or routes to the primary.
