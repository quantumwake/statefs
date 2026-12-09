# RFC-0003 — Rejoin reconciliation & divergent-write merge

- **Status:** Draft — **v1 policy decided** (2026-06-29): DISCARD with the
  `archive` sub-policy (§3); MERGE stays future/AP. The P4 term ledger's
  `fork_positions` is the v1 fork-point source (arbiter-recorded, D4-9 poll
  hardens it); the archive/rebase path itself lands with P5.
- **Parent:** [RFC-0002 — queryable log platform](RFC-0002-queryable-log-platform.md).
- **Builds on:** [RFC-0001 — replication & write-ordering](RFC-0001-replication-and-write-ordering.md),
  [replication-modes-and-quorum](RFC-0005-replication-modes-and-quorum.md) (quorum, fencing, PACELC).
- **Depends on (seams):** pluggable **dedup key** (offset / op-id / content-hash);
  stable **write id + term/offset** on the envelope (for fork detection).

> When a demoted primary (or any lagged member) **rejoins**, its log may carry a
> **divergent suffix** — writes it accepted (and, in async, acked) that never reached
> the quorum. This RFC defines what happens to those writes.

---

## 1. One mechanism, two policies

Reconciliation is always **(a) find the fork point, then (b) apply a policy to the
divergent suffix.** Only the policy differs.

```mermaid
flowchart TB
  rejoin["demoted primary / lagged member rejoins"] --> fork["find fork point<br/>= longest common prefix with the leader<br/>(term + offset match)"]
  fork --> policy{namespace<br/>reconcile policy}
  policy -->|"DISCARD (default · CP)"| disc["truncate divergent suffix → fork point;<br/>resync from leader<br/>(un-replicated tail lost)"]
  policy -->|"MERGE (AP · future)"| merge["re-append divergent writes as NEW entries;<br/>dedup by content-hash / op-id;<br/>resolve conflicts (set-union / LWW-HLC / app)"]
  disc --> done["follower in sync"]
  merge --> done
```

> **Option 1 = Option 2 with policy `discard`.** Same fork-detection + reconcile seam;
> the merge policies are additive. Build Option 1 now; Option 2 slots in behind the seam.

---

## 2. Fork point (shared by both policies)

On rejoin the member and the leader find the **longest common prefix** of their logs —
the highest offset whose `(term, offset)` match. Everything after it on the rejoining
member is the **divergent suffix.** (This is the Raft log-matching handshake; it is
determined **live on rejoin**, not pre-computed.)

---

## 3. Option 1 — DISCARD (default, CP) — ship this

The rejoining member **truncates its divergent suffix to the fork point** and streams
the authoritative log forward (the [ReplicaFeed](RFC-0004-replica-feed-protocol.md)
catch-up path). Its divergent writes are **dropped** — this is the bounded at-risk
tail already accepted by async/CP ([RFC-0005](RFC-0005-replication-modes-and-quorum.md)).

- **Right for:** all **linear / CP** namespaces (the default).
- **Cost:** the demoted primary loses its un-replicated tail (bounded by the
  lease/heartbeat window).
- **Complexity:** low — standard follower reconciliation; no merge, no clocks, no
  conflict policy.

### Sub-policy: `discard = delete | archive` (default: **archive**)

The truncated suffix already exists as WAL segment files on the rejoiner's disk, so
archiving is a **rename, not a copy**: move the affected segments (and a truncated
copy of the fork-boundary segment) to a quarantine dir —
`<ns>/forked/term-<t>-<rowStart>-<rowEnd>.wal` — instead of deleting. WAL files are
self-describing (header + TLV records), decodable offline.

What this buys:
- **No silent loss of acked data** (async mode's ugliest edge): the orphaned rows are
  quarantined and auditable — failover loss becomes *measurable*, not estimated.
- **Client reconciliation:** an authz'd API lists a namespace's forked sets
  (`(ns, old term, row range)`); the app decides — re-submit as new writes (it knows
  its own retry/idempotency semantics) or drop.
- **The bridge to Option 2:** the archive is exactly the MERGE input (re-append with
  op-id/content-hash dedup). Ship archive now; gain backend merge later with nothing
  lost in between.

Rules:
- Archived rows are **not queryable in the namespace** — their positions now belong
  to new-term rows. Side-channel artifact only; same access control as reads
  (tenant data).
- **No backend auto-re-append** until Option-2 identity exists: an orphaned-but-acked
  write may have been *retried* by its client against the new primary — blind
  re-append duplicates it. Default = archive + surface; merge stays gated.
- **Bounded:** TTL/size cap on the quarantine (a flapping node must not accumulate
  forks); `DeleteNamespace` removes archives.

---

## 4. Option 2 — MERGE (advanced, AP) — future

Preserve the divergent writes by **replaying them as new appends** onto the
authoritative log, rather than discarding them. Requires three things the discard path
doesn't:

1. **Offset-independent dedup** — key on **content-hash** (value) or **op-id**
   (occurrence), **never offset** (offsets change on re-append). Hash **logical rows,
   not Parquet bytes**; dedup at the **write grain, not the block** (blocks aren't
   identically bounded across a partition).
2. **A conflict policy** for concurrent writes to the same key:
   - **grow-only / accumulate** → content-hash + **set-union** = a clockless CRDT
     (also gives storage dedup for free);
   - **last-value / overwrite** → content-hash for dedup **+ HLC** for per-key ordering;
   - **app-defined merge** → a callback (most general).
3. **An eventual-consistency read contract** — readers tolerate seeing branches during
   partition and a reordered result after heal.

**Transient divergence → linear on heal:** during partition there are two branches;
reconciliation produces one canonical order (leader log + re-appended suffix), so the
substrate's single-ordered-log invariant is restored post-heal.

- **Right for:** **opt-in AP / mergeable** namespaces only — a distinct namespace
  *class*, not a flag on the linear log.
- **Cost:** high (dedup keying, fork/version tracking, conflict policies, merge-aware
  readers, HLC for overwrite). **Develop carefully; not v1.**

---

## 5. Worked scenarios — `primary`, `replica-ace`, `replica-aba`

Fresh cluster, one namespace, 1× primary + 2× replicas, async (W=1), pipelined acks.

**S0 — steady state.** Writes land in the primary's memtable + active WAL segment;
segments rotate/seal; both replicas tail the stream and stream acks back. Three
distinct positions — never conflate:

| Position | Meaning | Owner |
|---|---|---|
| **PRIMARY POSITION** `H_p` | primary's fsync'd head (its own durability) | primary |
| per-replica **written mark** | that replica's durable ack | each replica |
| **REPLICA FLOOR** `F` = min(written marks) | "everyone has it up to here" → WAL prune point | marks board (coord) |

Invariant: `F ≤ every written mark ≤ H_p`. Retention holds exactly `[F, H_p]`.

**S1/S2 — replica outage & rejoin** (implemented + churn-tested): outage freezes `F`
→ retained WAL grows (disk ∝ lag, never RAM); rejoin resumes from the **stale
primary-side mark** (never below its own reported durable mark), redelivered overlap
deduped by position.

**S3 — primary fails.** At the moment of death there are three positions:
`H_p ≥ H_ace ≥ H_aba` (say ace is more caught up). The arbiter/witness promotes
**ace** (most caught-up), bumps the term. The **orphan suffix `(H_ace, H_p]`** —
rows the old primary fsync'd and (async) acked but never shipped — exists only on
the old primary's disk. New writes now land at positions `H_ace+1, H_ace+2, …`
under the new term: **the same positions the orphan suffix occupies, with
different data.** That is a fork, not a gap.

**S4 — old primary rejoins (sub-scenario i→a): rebase, never merge.**

> **Q:** the returning primary has extra active-segment records past the new
> primary's history — merge them forward, or rebase the old primary?
>
> **A (v1/CP): REBASE — always.** Fork point = `H_ace` (the promotion position).
> The old primary truncates its orphan suffix `(H_ace, H_p]` — **archiving it to
> the fork quarantine (§3 sub-policy), not deleting it** — demotes to replica,
> and resubscribes from `H_ace`. Merging is impossible in the positional engine:
> both histories already assigned the **same row numbers to different rows**;
> "merging forward" would renumber, breaking every reader's offsets (RFC-0001 §3).
> Re-appending the orphans as *new* rows is Option 2 (MERGE) — AP-class only,
> requires op-id/content-hash identity, explicitly future.

Loss accounting for the discarded suffix: bounded by (pipelined-ack lag + detection
window) in async; **zero in sync mode** (W=majority — the primary cannot ack what a
replica hasn't heard, so no acked write can be orphaned). This is the PACELC "E"
dial doing its job, not an accident.

Degenerate sub-cases: old primary returns **behind** the new primary (`H_p ≤ H_ace`,
e.g. its unshipped tail was empty) → no fork, pure catch-up from `H_p`; equal →
trivial. Only the *ahead* case forks.

**Fork-point detection — v1 shortcut vs exact.** Entries carry no term stamp yet, so
the rejoiner cannot discover the fork by comparing `(term, offset)` pairs. **v1:** the
arbiter records the **promotion position** alongside the term bump; a stale-term node
is told "term t+1, fork at `H_ace`" at handshake and truncates to it. **Hardening
(with 2g ops-log):** per-entry `(term, offset)` makes fork detection exact and
arbiter-independent (the Raft log-matching handshake).

### Where the ack traffic lives (micro-quorums — the scale constraint)

Positions/acks at write cadence across thousands of nodes × namespaces **must never
touch the coordination service.** The tiering is strict:

| Traffic | Cadence | Path | Never |
|---|---|---|---|
| acks / marks (heard, written) | per-batch (up to millions/s aggregate) | **group-internal** gRPC stream, replica → its primary's marks board | etcd/PG |
| floor updates | per-mark recompute | in-process: board → `SetReplicationFloor` | etcd/PG |
| lag/health summary | seconds | primary → directory | — |
| leadership (term, promotion position, membership) | **rare** (failover, join/evict) | arbiter: PG (v1) → etcd (P8) | the data path |

Each replication group is a **micro-quorum holding its own positions**; the
cluster/witness (itself HA — PG- or etcd-backed) participates **only** in "who is
primary." An etcd cluster sees one lease + occasional elections per `node_id`
group — thousands of groups is trivial; per-ack traffic through it would be
prohibitive and is architecturally forbidden here.

---

## 6. Minimal hooks to design now (so Option 2 stays additive)

> **2026-08-05:** whether rows need SYSTEM-level identity (term stamps)
> before the merge era is analyzed and decided in
> [RFC-0007 — row identity & fork safety](RFC-0007-row-identity-and-fork-safety.md):
> the order/authority/intent layering keeps write-ids at the APP layer
> (op-ids/content hashes in the payload) until merge, with fork safety
> carried by schema-free invariants.

Even while only Option 1 ships, keep these cheap seams open:

- **Pluggable dedup key** — `offset | op-id | content-hash` (linear uses offset today).
- **Stable write id on the envelope** — even for linear namespaces.
- **Record `(term, offset)`** per entry — needed for fork detection in *both* options.

---

## 7. Open questions

1. **Fork-point granularity** — entry/offset (Raft-style) vs block boundary; the latter
   only works with deterministic seals.
2. **Default reconcile policy per namespace class** — `discard` for linear; what's the
   AP default (`set-union`?).
3. **HLC scope** — only for `last-value` AP namespaces, or a platform-wide clock?
4. **Read contract** for AP namespaces during/after heal — what staleness/reordering is
   promised, and how is it surfaced to clients.
