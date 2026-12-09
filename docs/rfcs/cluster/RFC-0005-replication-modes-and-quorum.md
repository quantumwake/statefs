# RFC-0005 — Replication modes, quorum, fencing & failover

- **Status:** Adopted — source of decisions D1–D8 (2026-06-28; promoted from
  `proposals/replication-modes-and-quorum` to the RFC series 2026-08-01)
- **Parent:** [RFC-0001 — Replication & write-ordering](RFC-0001-replication-and-write-ordering.md)
  (operational layer — durability, quorum, fencing, split-brain — on top of the
  [ReplicaFeed protocol](RFC-0004-replica-feed-protocol.md)).
- **Platform context:** [RFC-0002 — queryable log platform](RFC-0002-queryable-log-platform.md).

> How replication actually behaves and what an operator can **choose**: per-node
> durability, the durability ladder, a **per-namespace PACELC policy**, majority
> quorum of voting members, fencing (token + lease), and worked failure scenarios —
> distilled into invariants (I1–I6).

---

## Plain-language glossary

Scoped to this proposal.

| Term | In plain words |
|---|---|
| **leader / primary** | the one member currently *allowed to write* a namespace |
| **follower / replica** | a data copy that *follows* the leader |
| **witness** | a **vote-only** member — no data; it's there to make an odd quorum |
| **voting member** | any member that gets a vote in leader elections (data members *and* witnesses) |
| **majority / quorum** | more than half the voting members (e.g., 2 of 3) |
| **term (epoch)** | a *generation number*; bumped each election; writes stamped with an old term are ignored |
| **fence** | *lock the old leader out* so it can't keep writing |
| **lease** | a leader's *time-limited permission*, kept alive by majority heartbeats |
| **ack** | a *confirmation* a write was received / stored |
| **ack-floor / truncation floor** | the "**everyone has it up to here**" line — log below it is safe to delete |
| **heard** (applied) | a member has the data *in memory* |
| **written** (durable) | a member has the data *saved so a crash won't lose it* |
| **WAL** | write-ahead log — the *ordered on-disk journal* of every write |
| **seal / rotate** | turn a batch of WAL into a *finished Parquet block* |
| **split-brain** | two members both think they're leader → *corruption* |

---

## 1. Scope & decisions

What a node *guarantees*, who may write, how copies stay consistent, what an operator
can choose, and what happens on failure.

- **D1** transport = **gRPC streaming pull** (follower pulls from leader at an offset).
- **D2** fencing = **term (token) + leader lease** (lease kept alive by *majority*
  heartbeats — see §5/§6).
- **D3** durability = **per-namespace `async` | `sync`** (the PACELC "E" dial — §7).
- **D4** ack-floor sink = **follower → leader direct**; cluster gets a coarse summary.
- **D5** reads = **per-namespace policy** `primary-only | fresh-replica | stale-ok`
  (the PACELC "P-read" dial — §7).
- **D6** granularity = **per-`node_id` stream**.
- **D7** leadership = **majority of voting members** (data + witness); a leader writes
  only while it holds a majority; minority **self-fences** (§6).
- **D8** *where consensus lives* = **decided**: PG-arbiter (v1, shipped in P4) →
  **etcd** (P8); peer/multi-raft only if the peer-availability requirement hardens (§6).

---

## 2. Per-node durability modes

Each node's write guarantee is its **own** config — leader and each follower set it
independently.

| Mode | On ack, data is… | Loss window on crash | Eligible role |
|---|---|---|---|
| **fsync** (`always`) | durably on disk | **none** | **durability member** — anchors the floor/quorum |
| **interval** | page cache + periodic fsync | ≤ one interval | durability-ish; usable as read replica |
| **rotate** (as-built 4th mode, statefs v0.2.0) | page cache within a segment, fsync once at rotation | ≤ one active segment | durability-ish; rotation is the durability point |
| **off** | page cache only | until the OS flushes | **read replica only** — never anchors the floor |

**Roster split:** a member counts toward the **durability quorum / truncation floor**
only if it acks *durably* (fsync). `off`/`interval` members are **read replicas** —
they serve reads and catch up, but their "I have it" can vanish on crash, so they must
not move the floor.

### The durability ladder — what a write survives, rung by rung

**A write climbs a ladder; each rung survives a worse failure than the last.** You
choose *how high a write must climb before it's "done"* (node mode §2 + ack level §9).

```mermaid
stateDiagram-v2
  direction LR
  [*] --> in_memory: write received
  in_memory --> wal_page: WAL append (off)
  wal_page --> wal_fsync: fsync (sync / interval flush)
  wal_fsync --> repl_memory: shipped → follower heard
  repl_memory --> repl_durable: quorum fsync'd
  repl_durable --> sealed_local: rotation → block (local disk)
  sealed_local --> geo_durable: block → S3 / multi-bucket
  geo_durable --> [*]
```

| Rung | Reached when | **Survives** | Lost on |
|---|---|---|---|
| **in-memory** | leader received it | — | any crash |
| **WAL (page cache)** | `off`-mode ack | process crash / restart | power loss |
| **WAL (fsync)** | `fsync` / interval-flush ack | leader **power loss** | leader **disk** loss |
| **replicated (memory)** | a follower *heard* it | **leader loss** (if a follower lives) | correlated crash of all holders |
| **replicated (durable)** | quorum *fsync'd* it | **a single node loss** | simultaneous disk loss of the quorum |
| **sealed (local)** | rotation → block | as above, columnar / queryable | node loss (until geo) |
| **geo-durable** | block in S3 / multi-bucket | **a whole region / bucket loss** | — (cold archive; not the live tail) |

Read it as **"ack at the rung that matches the failure you must survive."** Geo-durability
is a *later* property of *sealed* data (needs S3), not of the hot tail.

---

## 3. What an "ack" means (and why the floor depends on it)

Two distinct uses of a member's progress — don't conflate (see
[replica-feed §two markers](RFC-0004-replica-feed-protocol.md)):

- **heard / applied** (in memory) → read-freshness, liveness, *who to promote*.
- **written / durable** (fsync'd or sealed) → the **truncation floor** and recovery.

> **Floor rule:** advance the truncation floor only to the **min durable offset across
> the durability quorum**, and **only on durable acks** — never on "received in memory."

---

## 4. Promotion (who wins)

- **Winner = highest caught-up member** (most *heard* = least loss); it re-derives any
  gap from the stream, then **flushes memory→WAL/seals** before serving (durable base).
  *[As-built (P4) the arbiter keys on reported **written** heads; D4-9 polls
  candidates' actual heads before Promote.]*
- **One leader per term**, elected by a **majority** — so a tie-break can be arbitrary
  (the majority vote, not a coin, decides; two leaders can't both hold a majority).
- **Caught-up bound:** never crown the "highest" of a badly-lagged set.

---

## 5. Fencing: term (token) + leader lease

A leader may be stopped **only** to preserve single-writer safety (positional row
numbering → two writers corrupt each other). Two mechanisms:

### Term/token — mandatory, never self-blocks
Each election bumps a monotonic **term**; every ship carries it; **stale terms are
rejected.** A superseded leader's ships are refused → **no corruption.** But token
*alone* lets a partitioned leader keep **acking writes that will be lost** in async.

### Leader lease — kept alive by the *majority*
A leader holds leadership while it can reach a **majority** (heartbeats). If it **loses
the majority**, it **self-fences** before its lease lapses. A new leader can only be
elected by a (necessarily overlapping) majority — so the old leader is already silent.

```mermaid
stateDiagram-v2
  [*] --> LEADER: won majority vote (term t)
  LEADER --> LEADER: holds majority (heartbeats ok)
  LEADER --> FENCED: lost majority within timeout (self-fence)
  LEADER --> FENCED: higher term observed (superseded)
  FENCED --> LEADER: re-won a majority (new term t')
  FENCED --> [*]: evicted / drained
  note right of LEADER
    accepts writes · acks per durability (§2/§9) · ships async (term-tagged)
  end note
  note right of FENCED
    rejects writes (409) · client re-resolves
  end note
```

> **Token = no corruption. Lease (majority heartbeats) = no lost-acked-writes under
> partition.** Use both.

---

## 6. Quorum: voting members & where consensus lives

A leader + a single follower **cannot** safely fail over (split-brain = corruption).
The fix is a **majority of voting members.**

- Every member **votes**; orthogonally, a member either **holds data** (can lead/follow)
  or is a **witness** (vote only, no data — the cheap odd vote).
- All role combos are legal: `data+leader`, `data+follower`, `witness`. The "observer"
  is just **a witness vote** — and *any* member supplies one.
- **A writer must hold a majority.** Lose it → self-fence. This is the key correction:
  **a leader does NOT stop because it can't reach the cluster — only because it lost the
  majority.** If it still reaches a follower, that's a majority; it keeps writing.

```mermaid
flowchart TB
  subgraph grp["replication group — voting members (odd ≥ 3)"]
    a["member A · DATA · LEADER<br/>writes · ships WAL"]
    b["member B · DATA · follower<br/>pulls WAL · serves reads"]
    c["member C · WITNESS · vote only<br/>(no data)"]
  end
  a <-->|heartbeat / vote| b
  a <-->|heartbeat / vote| c
  b <-->|vote| c
  dir["cluster / directory<br/>(routing — may ALSO supply the witness vote)"]
  cl["client"] -->|"resolve ONCE, cache leader path"| dir
  dir -.->|"rotation events (subscribe) / re-resolve on error"| cl
  cl -->|"write → leader · read → per §7 policy (direct, cached path)"| grp
```

**Any single loss is survivable; only losing the majority stops writes:**

| Lost | Remaining | Majority? | Leader keeps writing? |
|---|---|---|---|
| witness / cluster | A + B | 2/3 ✅ | **yes** |
| follower | A + witness | 2/3 ✅ | **yes** |
| leader | B + witness | 2/3 ✅ | elect B |
| both peers (A isolated) | A alone | 1/3 ❌ | **no — self-fence** |

Minimum safe = **3 voting members** (2 data + 1 witness, or 3 data). Never 2 alone.

### Where does the consensus live? (D8 — decided: (A) v1 → etcd at P8)

- **(A) PG-arbiter (v1 shortcut).** The cluster + Postgres serializes elections/epoch.
  Simple (PG is the serializer, no consensus lib). *But* leadership depends on reaching
  PG — weaker than majority-quorum (a node that reaches its peer but not PG must still
  wait). Good enough to ship the first test.
- **(B) Peer majority-quorum / Raft (end-state).** Members elect/sustain the leader
  themselves; survives any single loss **including the cluster**; the cluster drops to
  **pure directory** (+ optionally one witness vote). This is what D7 implies. Cost:
  real consensus → **use a proven Raft lib** (etcd/raft, hashicorp/raft, dragonboat)
  for *leadership + membership + commit-floor only*; the WAL-ship data plane stays ours.
  **Do not hand-roll consensus.**

Recommendation: target **(B)**; use **(A)** as the v1 stepping-stone (term/epoch
concepts port directly when the authority moves from PG to Raft). *[Verdict
(locked): (A) shipped in P4; the partition-safe step is **etcd** (P8), with
peer/multi-raft only if "write while reaching a peer with coordination down"
becomes a hard requirement.]*

---

## 7. Per-namespace PACELC policy (the choosable options)

This is **PACELC**, configurable per namespace — with one cell locked by the data model.

| Axis | Your choice | Knob | Note |
|---|---|---|---|
| **E** — no partition | **L** (low latency) ↔ **C** (durable) | `async` (W=1) ↔ `sync` (W=majority) | free choice |
| **P — writes** | **C only** | majority-quorum; minority self-fences | **A = corruption** (positional log) |
| **P — reads** | **A** (stale-ok) ↔ **C** (fresh) | read routing: `stale-ok`/`fresh-replica` ↔ `primary-only` | free choice |

So per namespace you set **two real dials** — write latency-vs-durability, and read
staleness-vs-freshness — while **writes-under-partition are always C-on-the-majority**
(a safety invariant, not exposed).

> **Why P-writes can't be A:** "available" under partition means *both sides write*.
> With `MAX(row_end)+1` numbering, two partitioned writers assign the same offsets to
> different data → unmergeable without renumbering → corruption. "Available under
> partition" here = *the majority side stays write-available; the minority stops.*

**Future class (not a flag on this engine):** a true **PA-writes** namespace would need
a *mergeable* data model (CRDT / last-writer-wins log) — a separate namespace type, not
the positional log. The reconciliation mechanics (discard vs merge on rejoin) are
specified in **[RFC-0003 — rejoin reconciliation & divergent-write merge](RFC-0003-rejoin-reconciliation-and-merge.md)**.

Concrete policy surface:
```
namespace policy:
  durability:  async | sync          # E dial
  reads:       primary-only | fresh-replica | stale-ok   # P-read dial
  # writes-under-partition: always majority-C (not configurable)
```

---

## 8. Failure scenarios

### 8.1 Steady state
Leader orders + WALs + acks; followers pull at their offset, apply in order, seal on
`ROTATE`, report **written** + **heard**; leader truncates at `min(written)` across the
durability quorum.

### 8.2 Leader loses contact with the majority
- In-flight writes hit the leader's disk but can't propagate.
- The leader **can't reach a majority → self-fences** (stops writing). Floor frozen.
- **Client acks:** async → leader was acking locally; a small tail may be lost once a
  new leader (the majority side) takes over (bounded by the heartbeat/lease timeout).
  sync → leader couldn't ack without the quorum, so **no acked write is lost.**
- No "buffered stream" ambiguity — gRPC-pull means a partitioned leader is simply
  unreachable; nothing is in flight to reconcile.

### 8.3 Loses only the witness/cluster (still reaches the follower)
Leader + follower = majority → **leader keeps writing.** (The correction: cluster
unreachable ≠ stop.) Reads continue. No election.

### 8.4 Split-brain (2 members, no witness) — disallowed
No majority is possible → no safe writer. **Don't run 2 voting members.** Add the 3rd
vote (witness).

### 8.5 Leader dies → election
```mermaid
sequenceDiagram
  autonumber
  participant A as A (leader, term t)
  participant B as B (follower, highest caught-up)
  participant C as C (witness)
  Note over A: dies / isolated — stops heartbeating the majority
  Note over A: (if alive) can't reach majority → self-fences
  B->>C: election — term t+1, request vote
  C-->>B: vote granted (B + C = majority)
  B->>B: flush memory→WAL (durable base); become leader, term t+1
  Note over A,B: A never had majority acks for its tail → no split-brain
  Note over A: if A returns, term t < t+1 → stale → steps down
```

---

## 9. Sync vs async (the E dial)

- **Async (L):** leader publishes; follower acks **float the truncation floor**; the
  **client ack is local** (own WAL durability). Lowest latency; bounded at-risk tail on
  leader partition.
- **Sync (C):** the **client ack waits** for a durable **majority**. Zero loss on
  failover, at write latency. K and the durability level (memory vs fsync) are the dials.

---

## 10. Invariants (the safety rule-set)

> - **I1 — Single writer:** a member accepts writes **iff** it holds the current term
>   **and** a majority.
> - **I2 — Self-fence:** a leader that loses its majority (or sees a higher term) stops
>   writing — *triggered by majority-loss, not by losing any single member.*
> - **I3 — Safe promote:** a new leader is elected only by a majority (overlapping with
>   the old leader's majority), picks the highest caught-up member, bumps the term.
> - **I4 — Floor:** truncation floor = min **durable** offset across the **durability**
>   quorum; advances only on durable acks.
> - **I5 — Client ack:** local WAL durability (async) or a durable **majority** (sync).
> - **I6 — Quorum:** ≥ 3 voting members (data + witness); never 2 alone.

---

## 11. Config knobs

| Knob | Scope | Values |
|---|---|---|
| **durability** (E dial) | per namespace | `async` / `sync` |
| **reads** (P-read dial) | per namespace | `primary-only` / `fresh-replica` / `stale-ok` |
| WAL durability | per node | `always` (fsync) / `interval` / `rotate` / `off` |
| member role | per member | `data` / `witness` |
| replication factor / write quorum | per namespace/shard | RF, W |
| lease / heartbeat timeout | per group | duration |
| term (epoch) | per group | monotonic |

---

## 12. First-test scope (vs full design)

- **First test (clean `kill -9`, local disk, 3 voting members):** term/epoch via the
  **PG-arbiter (D8-A)** is enough to demonstrate fence + elect; majority-quorum/Raft can
  follow. gRPC-pull, async (W=1), reads→primary.
- **Partition-safe (next):** peer majority-quorum (D8-B), self-fence on majority-loss,
  durability/read roster, sync (W=majority), and the per-namespace PACELC policy.

---

## 13. Open questions

1. **D8 — consensus home:** PG-arbiter vs peer Raft. *[Decided: PG-arbiter v1
   (shipped, P4) → etcd (P8); multi-raft only if the requirement hardens.]*
2. **Lease/heartbeat timeout** — bounds both the async at-risk window and election speed.
3. **Sync-quorum durability** — K *fsync'd* acks vs K *memory* acks (faster, weaker)?
4. **PACELC defaults** — what's the default policy for a new namespace (`async` +
   `fresh-replica`?), and who can override it.
5. **Read-your-writes under `fresh-replica`/`stale-ok`** — client carries an offset
   token; replica self-checks `heard ≥ token`, else falls back to the leader.

---

## 11. Sync mode — as designed (amendment, 2026-08-08; reviewed)

Resolves open questions 3 (fsync'd acks — YES) and half of 4. Design
review trail: 2026-08-07/08 (latency, stickiness, multi-writer
mixing, per-append mode).

### Problem

Today's ack = leader memtable + WAL buffer (fsync ≤ WALSyncInterval).
Leader crash loses ≤interval of ACKED rows; failover loses the unshipped
suffix. No durability contract exists for callers that need one.

### Design

1. **Any-W anonymous quorum, not a sticky sync partner.** Marks are
   cumulative positions (a replica durable through p holds everything
   below p), so "ack when the FASTEST W−1 eligible replicas + leader are
   durable" is safe: at failover the most-caught-up survivor holds every
   sync-acked row (violating this needs >1 failure — outside W's
   tolerance by definition). A sticky partner would stall on partner
   failure and need re-designation consensus mid-partition; rejected.
   **Eligibility is sticky** (the durability roster: only fsync-posture
   members may anchor), **participation is dynamic** (raced per batch).
2. **Per-append mode, three-level resolution, strengthen-only:**
   namespace floor (pin row) → SDK session default → per-call flag
   (wire: `X-Durability: sync` header); `effective = max(...)`.
   Weakening a sync namespace is an operator policy change, never a
   client flag.
3. **Mixing sync/async on one namespace is safe:** WAL is serial +
   replication is prefix-ordered ⇒ ANY loss is a suffix, never a hole.
   A sync ack at p guarantees rows ≤ p durable-on-quorum; later async
   rows are an at-risk suffix behind it. Async rows between sync
   batches get group-committed free; sync callers pay the latency.
4. **Mechanics (corrected in review, 2026-08-08):** sync append = engine
   append, then park on the board until the W-th best eligible mark ≥
   batch end (wait-for-mark, signaled by ReportMarks). **The ack means
   REPLICA CONFIRMATION — the redundancy dial.** Whether any node's ack
   implies fsync is that node's OWN WAL-mode dial (§2) — orthogonal,
   never coupled per batch. A client receives an ack only once the
   replica has confirmed.
   The dials compose: a disk-durable quorum = sync mode over
   `WALSync=always` members — which is what the ELIGIBILITY ROSTER
   expresses (only members whose posture meets the namespace's need may
   anchor its quorum). Pipelined; per-batch latency ≈ RTT + apply
   (~1–3ms), not fsync-bound.
5. **Failure semantics:** quorum unreachable → bounded timeout →
   honest error (`ErrDurabilityTimeout`); NEVER a silent downgrade.
   Operator-only degrade verb (cordon-style) for incidents. Minority-
   side leader: sync appends time out → lease expires → self-fence →
   majority side re-elects (no new machinery).
6. **N=2 data + witness caveat:** W=2 is sticky by arithmetic (one
   replica); its outage stalls sync writes until return or operator
   degrade. The topology's truth, not a flaw.
7. **Oracle:** the failover drill gains: sync namespaces ⇒ pre-failover
   acked loss must be ZERO (async keeps the bounded-loss contract).

### Implementation order

1. this amendment · 2. engine batch-fsync + board wait-for-mark ·
3. feed per-batch durability flag + apply-fsync · 4. directory floor on
pin row + fanout + eligibility roster · 5. member/door three-level
resolution + timeout error · 6. SDK/CLI (`WithDurability`,
`--durability`) · 7. drill mixed-mode zero-loss oracle + dated report.

## 14. Promotion freshness floor — amendment, 2026-09-19 (D4-13)

(Numbered 14, not 12: this file already carries two `## 11` headings —
"Config knobs" and the 2026-08-08 sync amendment — and a `## 12`
First-test scope, so a fresh number is the only unambiguous anchor.)

Addresses the internal gap list's 2026-09-19 Correctness/Durability row. **Merged, commit `12b6a555`, released in
v0.5.30 on 2026-09-20.** The open choice below (promote nobody vs. promote the
best candidate anyway) is **decided 2026-09-19: Option A** (promote
nobody automatically; a manual promote from the console is the override),
which is what this section already built. The manual override's own
ceremony — a typed-confirmation dialog naming the rows at risk, since a
click can now discard acknowledged rows with no drain — is merged, the change
(`b5d774f7`), released in v0.5.30 on 2026-09-20 (see §14's
"The decided choice" below).

### Problem

Section 4 says "As-built (P4) the arbiter keys on reported **written**
heads" — true, but incompletely: the reaper's promotion pass
(`cluster/pkg/postgres/instances.go`, `ReapInstances`) ranked a
leaderless group's ACTIVE replicas only **against each other**
(`InstancesByGroup`, `ORDER BY written_total DESC`) and promoted the
first one, with **no comparison to what the dead primary itself last
reported**. On a kind drill 2026-09-19 an empty replica the feed had
never reached was promoted this way and answered `200 total_rows: 0` for
a 72,000-row namespace; in another drill a replica 40 of 1,000
acknowledged rows short was promoted. The graceful switchover path never
had this defect: `node/loops.go`'s `Switchover` → `drainTo` →
`candidateHolds` (~line 1101) already proves the candidate holds every
row, per namespace, before the directory CAS runs. Only the
non-cooperative (failover) path was missing the check.

### Design

1. **The floor: per-namespace WRITTEN, never HEARD.**
   `coord.Marks`'s own doc comment (`coord/coord.go:109-113`) says WRITTEN
   "anchors floors, retention, and promotion choice" while HEARD is
   "observability only and never anchors anything" — this amendment is
   that promise kept for the ONE remaining promotion path that wasn't
   honoring it. A candidate qualifies iff, for every namespace the
   REFERENCE PRIMARY (below) last reported, the candidate's WRITTEN mark
   is at least as far along (`cluster.FloorShortfall`,
   `cluster/pkg/cluster/promotion.go`). A namespace the candidate holds
   that the primary never mentioned is ignored (extra data cannot cause
   loss); a namespace the primary held that the candidate never
   mentioned reads as WRITTEN 0 and disqualifies the candidate (unless
   the primary itself reported 0 there).
2. **The reference primary: the most recent PRIMARY-role row on file,
   and — when role alone has been erased — the instance the term ledger
   last promoted.** The schema's `uq_instance_primary` unique index
   (`cluster/pkg/postgres/schema.sql:83-84`) forbids two LIVE primaries
   but NOT two DEAD ones — an operator's recovery tool can raw-register a
   replacement primary directly through `POST .../instances/register`
   (`cluster/pkg/api/groups.go` `handleInstanceRegister`), bypassing
   `Promote`, while an earlier primary's dead row is still on file. So
   `cluster.ReferencePrimary` picks the PRIMARY-role row with the latest
   `last_heartbeat` (ID ascending breaks an exact tie).
   **Role alone is not enough**, because a member's own re-registration
   rewrites its role: `node/node.go`'s `register` always announces
   `RoleReplica`, and `RegisterInstance`'s upsert applies it — so a
   crashed primary whose process restarts deletes the group's only
   PRIMARY-role row and, with it, the floor's evidence, at exactly the
   moment the floor is protecting the group. The term ledger's newest row
   names the instance the group last promoted and no role churn can
   rewrite it, so when no PRIMARY-role row is on file the reference is
   the row under that name (`lastPromotedInstance`,
   `cluster/pkg/postgres/instances.go`; the API's group view does the
   same lookup through `TermRecords`, and only for a leaderless group
   with no PRIMARY row, so a healthy request pays nothing). A
   PRIMARY-role row always wins over the ledger name: a promotion demotes
   every other primary row of the group inside the same transaction.
   Pinned by `TestReferencePrimary_RejoinedExPrimaryFoundViaLedger`,
   `TestReferencePrimary_PrimaryRoleBeatsTheLedgerName` and
   `TestPromotionFloor_LedgerNamesReferenceAfterRejoin`.
2b. **A registration is not a data report, and a kept position is
   EVIDENCE, not a claim.** `RegisterInstance` KEEPS the row's
   `written_total` and `marks_json` when the registration carries none of
   its own — which is every registration a member sends. Zeroing them
   made a restarting member look EMPTY to everything that reads the
   roster until its first heartbeat (up to one `HeartbeatInterval`, 2s):
   the candidate ordering, the console, and the floor's own evidence; a
   restarting ex-primary could hand leadership to an empty replica in
   that window.
   But the kept number is what the member reported BEFORE that
   registration, and a member that came back on a fresh disk (PVC lost,
   node replaced) holds nothing — nothing on the row tells the two apart
   until it heartbeats. Keeping a position therefore also stamps
   `position_kept_role` with the role the member held when it reported
   it (`cluster/pkg/postgres/schema.sql`; `Instance.PositionKeptRole`,
   `Instance.PositionUnconfirmed()`), and **the promotion pass refuses to
   promote ON an unconfirmed position**: the row is skipped this sweep,
   and NOT reported as a `promotion_blocked` — "awaiting its first
   heartbeat" is not a floor shortfall, and it resolves itself within one
   heartbeat interval. Every accepted heartbeat clears the stamp,
   including a seq-less one from an old client. Without this rule,
   keeping the position merely traded one wrong promotion for another:
   the emptied ex-primary ranks first by `written_total`, is its own
   reference primary, clears the floor against itself, and takes
   leadership from a replica that really holds the rows
   (`TestPromotionFloor_WipedExPrimaryNotPromotedBeforeItsFirstHeartbeat`,
   `…_UnconfirmedCandidateIsNotAShortfall`, `…_WipedExPrimaryConfirmsEmpty`,
   `…_SeqlessHeartbeatConfirmsPosition`).
   The stamp is also the reference primary's THIRD source (point 2): a
   `PRIMARY` stamp keeps the row findable as the group's last leader even
   when re-registration has rewritten its role AND the group has no term
   ledger row to name it — the shape of a group whose first primary was
   seeded through the register-instance route rather than installed by
   `Promote`. The operator's manual override is unaffected: it may
   promote anything, and the ledger note is unchanged.
3. **A vacuous floor promotes as before D4-13, on purpose, in two
   distinct situations that must not be confused (see the edge-case
   table):** a primary that registered but never heartbeated marks
   (nothing on file COULD show a shortfall), and no primary record at all
   (something MAY have been lost). Both leave `FloorShortfall` vacuously
   satisfied; only the second is worth an operator's attention, which is
   why `cluster.ReferencePrimary`'s `found` return is documented to
   matter beyond "were there marks."
   The **retention backstop no longer causes the second case**:
   `PurgeInstances` (`cluster/pkg/postgres/instances.go`) skips the dead
   PRIMARY row of a group that has no live primary. Before that, the
   floor silently expired at `InstancePurgeTTL` (`INSTANCE_PURGE_TTL`,
   default **15 minutes**, `cluster/pkg/config/config.go:20,67`): a
   blocked group promoted the very replica the floor had refused, a
   quarter of an hour after the primary died, with nothing in the console
   but a routine purge line. Keeping the row costs nothing — WAL
   retention is held by a group's LEADER for its followers, and a
   leaderless group has no leader holding anything — and the row becomes
   purgeable again as soon as leadership settles, because the promotion
   demotes it (`TestPurgeKeepsTheFloorsEvidence`). What remains is
   **deregistration**: `DELETE .../groups/{id}/instances/{iid}` removes a
   DEAD primary's row, and with it the floor, by operator action
   (`TestPromotionFloor_PrimaryRemovedFromRoster`).
4. **No qualifying candidate ⇒ promote nobody** — the recommended
   option, and the availability trade it makes explicit: the group stays
   leaderless, which the write door already refuses loudly (P4's
   write-reject door, 307/503), and `ReapInstances` re-evaluates every
   sweep from CURRENT state.
   Be precise about what "retried every sweep" can and cannot heal. While
   the primary is gone, **nothing advances a replica's marks** — its feed
   source is the dead primary — so a group blocked by a genuinely lagging
   replica stays blocked until one of two things happens: the
   **ex-primary's process comes back** (it re-registers as a REPLICA,
   keeps the position it last reported per point 2b, and is promoted on
   the next sweep as the most caught-up candidate — no operator, and the
   lagging replica never leads), or the **operator overrides** (point 5).
   On that heal the promoted candidate IS the group's reference primary,
   so the term ledger records `reaper: primary returned and resumed`
   (`reapPromotionReason`, `cluster/pkg/postgres/instances.go`) — not
   `reaper: primary dead`, which is true of nothing when the leader is
   the one that came back. Every other reaper promotion keeps the
   failover wording (`TestReapReason_FailoverSaysPrimaryDead`,
   `TestReapReason_ReturnedPrimarySaysItResumed`).
   A candidate whose marks rise on their own is the rarer shape: a
   replica still applying a backlog it had already received when the
   primary died. Both are covered by oracles 2 and 3 of a switchover demo script that
   is not in this repository.
5. **The operator's override is explicit, never silent.** `Promote` /
   `PromoteWithFork` (`cluster/pkg/postgres/instances.go`,
   `promoteOnce`) — the same entry point manual promotion, the leader-
   driven switchover fallback, and the reaper all funnel through — now
   runs the SAME floor check on its own pre-mutation read (scoped to
   `role='PRIMARY'` rows only, so it never contends with the group's
   replicas' routine heartbeat traffic; the ledger fallback of point 2
   runs only when that read finds nothing) and, if the candidate falls
   short, appends `— FLOOR OVERRIDDEN: namespace … primary_written=…
   candidate_written=…` to the term ledger's `reason` column.
   What the candidate HOLDS, for this check, is its reported marks folded
   with the promotion's `forkPositions` — the TRUE heads a drained leader
   verified (`cluster.HeldMarks`; `node/loops.go` `Switchover` captures
   them after `drainTo`/`candidateHolds`). Without that fold the note
   would fire on every graceful switchover under write load, because both
   sides' `marks_json` are up to one heartbeat old and the candidate's
   last REPORTED position is then behind the live leader's last REPORTED
   position — burying the real overrides in false ones
   (`TestPromotionFloor_DrainedSwitchoverIsNotAnOverride`, and its
   counterpart `TestPromotionFloor_OverrideWithoutProofStillTagged` for
   an operator yanking leadership with nothing proving anything). So the
   note fires for exactly one thing: a promote past a shortfall that
   nobody drained.
6. **Surfaced where an operator already looks, not a new route.**
   `GET /api/v1/cluster/groups/{id}/instances` (`cluster/pkg/api/groups.go`
   `handleGroupInstances`) adds `promotion_blocked` to its `GroupView`
   response — the SAME `cluster.ReferencePrimary` + `cluster.FloorShortfall`
   check, computed fresh from the response's own `instances` list, so it
   can never go stale between the reaper's last sweep and the request.
   The console's group panel (`ui/src/components/GroupsPanel.jsx`) shows
   a small "promotion blocked" badge next to the group's term when set,
   with the facts in its tooltip. The background sweep
   (`cluster/cmd/statefs-node-cluster/main.go` `instanceReapLoop`) logs
   ONE line per group per CAUSE — newly blocked, a different best
   candidate or namespace, or cleared — never one per sweep, and never
   one per catch-up heartbeat: the blocked candidate's row count moves on
   every beat, so the throttle compares causes, not counts
   (`cluster.PromotionBlock.SameCause`). Only the directory replica
   holding the sweeper lock runs the pass at all, so two replicas do not
   double-log; a takeover re-logs at most one line per blocked group.

### The decided choice — Option A (2026-09-19)

**Option A — promote nobody (built here; DECIDED).** A leaderless group
refuses writes loudly (307/503) and is recoverable; rows that silently
vanished from the acknowledged history are not. The argument for it is
that the alternative is not really a trade of availability against
correctness: it converts acknowledged writes into data that answers `200`
and reads back wrong or missing, with no error to any client and no
signal to the operator beyond the row count changing — the same "NEVER a
silent downgrade" stance §11.5 already takes for sync mode's failure
semantics.

Decided 2026-09-19: Option A. A fresh replica is not promoted
automatically; the manual promote already in the console (the
existing "promote" button on a member row) is the intended
override. That override needed more ceremony once this section shipped:
before D4-13 a manual promote's only warning was a lag-based
`window.confirm`; after it, the SAME button on a blocked group can discard
rows already acknowledged to writers, with no drain, and the loss surfaced
only in a toast afterward. The change (`b5d774f7`, merged, released and
deployed in v0.5.30 on 2026-09-20) adds a typed-confirmation dialog — shown only when the group
carries `promotion_blocked` and has no live primary — that states the
namespace, the dead leader's last reported count, the candidate's count,
the shortfall in rows, that those rows were acknowledged to writers and
will be lost, and the alternative (wait for the old leader, which leads
again with nothing lost); it requires typing the candidate's instance id
to confirm, the same ceremony `ConfirmMoveDialog` uses for a tenant move.
The ordinary switchover warning (lag > 10,000 rows, a live primary) moved
into a small library dialog alongside it, off `window.confirm`.

**Option B — promote the best candidate anyway (availability first,
NOT taken).** The pre-existing behavior, still exactly one `if` away: the
promotion pass would skip the `FloorShortfall` gate and keep the
`PromotionBlock` facts as a WARNING only (the log line, the console badge
and the ledger note all already exist and are option-independent). Its
argument was that a group that cannot serve at all is an outage for every
namespace in it, including those whose rows are entirely present on the
candidate, and that the loss window is already a recorded `async`
trade-off — not the argument that decided it.

Cost of switching to B now: the gate in `ReapInstances`' promotion pass,
plus the edge-case tests that assert a refusal, plus reworking the
override dialog's wording (it is written for "promote nobody, operator
overrides," not "promote the best candidate, operator was warned").
Everything else — the reference primary, the marks kept across a
re-registration, the purge protection, `promotion_blocked` on the group
view, the ledger note — is the same evidence either way, which is why it
was built first.

### Edge-case table

| Case | Behavior | Test |
|---|---|---|
| Primary has no marks (fresh group, never heartbeated) | Floor vacuous — promote as before D4-13 | `TestPromotionFloor_FreshGroupVacuousFloor` |
| Namespace on primary, absent from replica | Replica does not qualify (reads as WRITTEN 0) | `TestPromotionFloor_NamespaceMissingFromReplicaDisqualifies` |
| Namespace on replica, absent from primary | Ignored — never disqualifies | `TestPromotionFloor_NamespaceOnlyOnReplicaIgnored` |
| Primary removed from the roster entirely (no row) | Floor vacuous (nothing on file to compare against) — promote as before D4-13; a documented, accepted gap | `TestPromotionFloor_PrimaryRemovedFromRoster` |
| More than one DEAD ex-primary row (history) | Compare against the MOST RECENT one by `last_heartbeat`, not any older row | `TestPromotionFloor_MultipleDeadPrimariesComparesMostRecent` |
| Rejoined ex-primary now a REPLICA, freshest | Ordinary candidate — may be promoted back (it holds its own rows) | `TestPromotionFloor_RejoinedExPrimaryMayLeadAgain` |
| Ex-primary's PROCESS restarts (bare registration, no marks) | Its row keeps the position it last reported, stamped `position_kept_role=PRIMARY`: still the floor's evidence for everyone else, but not promotable until it heartbeats | `TestPromotionFloor_RejoinedExPrimaryKeepsItsEvidence` |
| Same, and its disk is GONE (PVC lost) — a replica holds the rows | The replica leads; the emptied ex-primary is never promoted on a position it has not confirmed | `TestPromotionFloor_WipedExPrimaryNotPromotedBeforeItsFirstHeartbeat` |
| Same, and the only other candidate is short | Nobody promoted; the block names the SHORT REPLICA, never the unconfirmed ex-primary. Its heartbeat then confirms 72,000 and the next sweep promotes it back | `TestPromotionFloor_UnconfirmedCandidateIsNotAShortfall` |
| Wiped ex-primary heartbeats 0 (honest empty) while a replica holds the rows | Reference primary is that row, now with NO marks: the floor is vacuous and the replica leads — never a deadlock, never the empty member | `TestPromotionFloor_WipedExPrimaryConfirmsEmpty` |
| Seq-less heartbeat (client without seq support, D4-12) | Confirms the position like any other accepted report | `TestPromotionFloor_SeqlessHeartbeatConfirmsPosition` |
| A member restarts TWICE before its first heartbeat lands (a crash loop) | The second re-registration keeps the `PRIMARY` stamp the first one wrote; overwriting it with the role the row now reads (`REPLICA`) would lose the reference primary of a group with no ledger row and make the floor vacuous | `TestPromotionFloor_CrashLoopKeepsThePrimaryStamp` |
| Two reapers, one short candidate and one qualifying | The loser of the CAS reports NO block: someone promoted, and the leaderless scan is re-checked against the rows in hand before the pass runs | `TestPromotionFloor_NoBlockReportedWhenACandidateQualifies` |
| Rejoined ex-primary dies AGAIN before promotion (crash loop) | No PRIMARY-role row exists; the term ledger names it, its row is still the reference, the floor still holds | `TestPromotionFloor_LedgerNamesReferenceAfterRejoin` |
| Dead primary of a leaderless group past `INSTANCE_PURGE_TTL` | NOT purged (its marks are the floor's only evidence); other long-dead rows still are, and it is purged once leadership settles | `TestPurgeKeepsTheFloorsEvidence` |
| Graceful switchover under write load (candidate's heartbeat marks stale, drain proven) | Ledger reason recorded VERBATIM — the drained fork positions are what the candidate holds | `TestPromotionFloor_DrainedSwitchoverIsNotAnOverride` |
| Operator promotes a lagging replica past a LIVE primary, no drain | Still tagged `FLOOR OVERRIDDEN` | `TestPromotionFloor_OverrideWithoutProofStillTagged` |
| Blocked candidate catching up (its mark rises every beat) | ONE log line and ONE console event for the whole catch-up, not one per sweep | `TestPromotionBlockSameCause_IgnoresMovingCounts` |
| Empty replica vs. a 72,000-row primary (incident shape 1) | Not promoted; group left leaderless | `TestPromotionFloor_EmptyReplicaNotPromoted` |
| Replica 40/1,000 rows short (incident shape 2) | Not promoted | `TestPromotionFloor_ShortReplicaNotPromoted` |
| Caught-up replica | Promoted | `TestPromotionFloor_CaughtUpReplicaPromoted` |
| Manual override on a blocked group | Still works; ledger reason says `FLOOR OVERRIDDEN` | `TestPromotionFloor_ManualOverrideStillWorks` |
| Concurrent reapers | Unchanged: `Promote`'s SERIALIZABLE CAS + retry loop still admits exactly one winner per term | `TestPromoteRace` (pre-existing, unmodified) |

### C3/C4 — the promotion pass

```mermaid
flowchart TD
    subgraph C3["C3 — statefs-node-cluster: the reaper sweep"]
        Sweep["instanceReapLoop\n(cluster/cmd/statefs-node-cluster/main.go)"] --> Reap["Store.ReapInstances\n(cluster/pkg/postgres/instances.go)"]
        Reap --> Ladder["Stage 1/2:\nACTIVE→SUSPECT→DEAD"]
        Ladder --> Scan["Stage 3: leaderless scan\n(no live PRIMARY row)"]
        Scan --> Pass["Promotion pass,\nper leaderless group"]
    end

    subgraph C4["C4 — the promotion pass, per group"]
        Pass --> Members["InstancesByGroup\n(written_total DESC)"]
        Members --> Ref["cluster.ReferencePrimary\n(PRIMARY-role row → ledger's last\npromoted → row holding a PRIMARY's\nkept position)"]
        Ledger["lastPromotedInstance\n(statefs_cluster_term_ledger,\nonly when no PRIMARY row is on file)"] --> Ref
        Members --> Cand{"next ACTIVE REPLICA\ncandidate whose position\nis CONFIRMED"}
        Ref --> Floor{"cluster.FloorShortfall\n(primary.Marks, candidate.Marks)"}
        Cand --> Floor
        Floor -- "qualifies" --> Promote["Store.Promote\n→ promoteOnce\n(SERIALIZABLE CAS,\nterm+1, ledger row)"]
        Floor -- "falls short" --> Next{"more\ncandidates?"}
        Next -- yes --> Cand
        Next -- no --> Blocked["PromotionBlock recorded\n(best candidate + first\nshortfall namespace)"]
        Promote --> Done["group has a PRIMARY\n(reaper's job done)"]
        Blocked --> Leaderless["group stays leaderless\n(retried next sweep)"]
        Blocked --> Log["instanceReapLoop: ONE log line\nper group per state change"]
        Blocked --> API["GET .../groups/{id}/instances:\npromotion_blocked (live, same check)"]
        API --> Console["ui/GroupsPanel.jsx:\n'promotion blocked' badge"]
    end

    subgraph Override["The operator's override (unchanged entry point)"]
        Manual["POST .../groups/{id}/promote\n(handlePromote)"] --> PromoteOnce["promoteOnce\n(same function Promote calls)"]
        PromoteOnce --> Held["cluster.HeldMarks\n(reported marks ∪ drained\nforkPositions, higher wins)"]
        Held --> Check{"floor check\n(role='PRIMARY' rows only —\nnever contends with replica\nheartbeats)"}
        Check -- "shortfall found" --> Tag["ledger reason +=\n'FLOOR OVERRIDDEN: ...'"]
        Check -- "qualifies" --> Plain["ledger reason\nrecorded verbatim"]
        Tag --> Commit["CAS commits:\nterm+1, new PRIMARY"]
        Plain --> Commit
    end
```

### What this does NOT cover

**1. Rows acknowledged after the primary's last heartbeat are invisible.**
The floor compares against the primary's **last delivered heartbeat**, so
any row it acknowledged to a client after that heartbeat is not in
`marks_json` and cannot be protected: a candidate can clear the floor and
still be missing them. Two different bounds, and the larger one is the
honest one:

- **Clean death** (process killed, node gone): the primary stops acking
  when it stops beating, so the window is at most one `HeartbeatInterval`
  — 2s by default (`node/node.go:72,155`).
- **Silence that is not death** (partition from the directory, directory
  outage, a heartbeat rejected as seq-stale): the primary KEEPS ITS WRITE
  DOOR OPEN and keeps acking until its own lease expires — `LeaseTTL`,
  default `lease.TTLFor(INSTANCE_DEAD_TTL)` = 0.8 × 45s = **36s**
  (`node/node.go:73`, `node/lease/lease.go:27-33`; the self-fence itself
  is `node/loops.go:79-84`). So the bound on acked-but-invisible rows is
  the **lease TTL, ~36 seconds**, not the heartbeat interval.

D4-13 makes the directory's PROMOTION CHOICE honest about what it knows;
it does not shrink either window.

**2. The floor only sees the namespaces a heartbeat carries.** A
heartbeat's per-namespace detail is CAPPED: `buildHeartbeat`
(`node/loops.go`) sorts by footprint and takes the first `MarksCap`,
default **64** (`node/node.go:75,166-168`). Consequences, on both sides
of the comparison:

- A group holding more than 64 namespaces has the rest outside the
  primary's reported marks — the floor cannot protect them at all, and a
  candidate arbitrarily far behind on one of them still qualifies.
- The cap is per member and footprint-ordered, so the primary's 64 and
  the candidate's 64 need not be the same set. A namespace in the
  primary's list but outside the candidate's reads as candidate WRITTEN 0
  and blocks the promotion even if the candidate holds it in full — a
  FALSE block, which the operator resolves with the override (point 5)
  after checking the member directly.
- This is a real difference from the switchover path, for a reason that
  has nothing to do with staleness: `candidateHolds` (`node/loops.go`)
  iterates `eng.ListNamespaces` — every namespace, uncapped.

A cap-aware floor (using the row's uncapped `namespace_count` to tell
"absent because capped" from "absent because empty") is possible and is
NOT built here; it needs a decision on which way to fail.

**3. Deregistration still erases the evidence.** `DELETE
.../groups/{id}/instances/{iid}` removes a DEAD primary's row (a live one
is refused), and with it the floor for that group — deliberately, since
the roster row is also what pins WAL retention. The retention backstop no
longer does this on its own (point 3 of the design).

**4. `sync` durability (§11) closes window 1 for the namespaces that use
it**, not by beating faster but by changing what an ACK means: a sync
append parks until a quorum of replicas' marks reach the batch end, so
the write is already held elsewhere before the client hears `200`. As
built: `node.AppendDurable` (`node/node.go:480`) → leader fsync → the
wait at `node/node.go:505` → `FeedServer.AwaitQuorum`
(`replication/server.go:782`), with `ErrDurabilityTimeout`
(`node/node.go:473`) as the honest failure and per-request selection via
`X-Durability: sync` / the namespace's `SyncFloor`
(`node/cmd/statefs-member/state_routes.go:133-140`). Note that
`AwaitQuorum` is ANY-W and anonymous — it counts whichever members'
marks arrive, not a roster of eligible ones (the eligibility roster is
item 4 of §11's unbuilt implementation order), so "the W-th best
eligible replica" in §11 is the design, not the code. `async` (the
default, §2) acks on leader-local durability alone and never closes the
window by construction — which is why the gap list's framing, and this
amendment, call the floor a mitigation for the failover path, not a
substitute for choosing `sync` on namespaces that cannot tolerate the
window at all.
