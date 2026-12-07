# RFC-0007 — Row identity & fork safety: do we need per-row term stamps?

- **Status:** Draft — **decision pending**. Written 2026-08-05, sharpened
  the same day through review (multi-writer semantics; the
  order/authority/intent layering). Trigger: the P9 scoping question of whether rows need an identity
  when the WAL sequence already identifies each one, and its follow-ups:
  what multiple writers change, and why the writer matters when the WAL
  append is serial.
- **Amends:** [RFC-0003](RFC-0003-rejoin-reconciliation-and-merge.md) §6
  (stable write-ids), the P9 phase scope.
- **TL;DR:** every safety property P9's "row identity" was raised for can
  be delivered by four cheaper invariants that change **no wire, WAL, or
  Parquet schema**. Per-row term stamps stay recorded as the option the
  AP/**merge** era (P11) may revive. This RFC walks each failure scenario
  twice — without and with the invariants — so the trade is inspectable.

---

## 1. Vocabulary (60 seconds)

| Term | Meaning |
|---|---|
| **position** | a row's global index in its namespace's log (row 0, 1, 2, …). The engine's only built-in row identity. |
| **term** | leadership epoch of a group. Bumps on every promotion. The fencing token. |
| **fork** | rows a deposed leader acked that the NEW timeline never adopted: positions `[fork, head)` exist only on it. |
| **term ledger** | directory table: one row per promotion — term, promoted member, and the **fork positions** (per-namespace heads) at the CAS. |
| **marks** | each member's per-namespace `written` head, reported on heartbeats. |
| **app `seq`** | a field *applications* put in the payload (e.g. loadgen's `UnixNano`). The engine never reads it. |

**The question in one line:** position + the term ledger is the system's
identity today. Is that pair enough, or must every row also carry the
term that wrote it?

---

## 2. What can actually go wrong (the incident's three scenarios)

These are the concrete failures the 2026-07-26 incident surfaced. Each
gets a worked example with small numbers; `A, B, C` are one group's
members.

### S1 — Fork-carrier resurrection

The reaper picks the failover candidate by *most-caught-up*
(`written_total`). But "ahead" is timeline-blind: a member can be ahead
**because it wrote a forked suffix**.

```mermaid
sequenceDiagram
    participant A as A (leader, term 1)
    participant B as B (replica)
    participant D as Directory
    Note over A: writes rows 0..1049 (acked)
    Note over B: replicated through row 999
    D->>D: A misses heartbeats → failover CAS
    D->>B: B leads at term 2, ledger fork = 1000
    Note over B: writes rows 1000..1019 (NEW timeline)
    Note over A: A returns; holds 0..1049 of the OLD timeline
    D->>D: B dies. Candidate choice: A written=1050 > C written=1020
    D->>A: A leads at term 3 ← THE FORK IS NOW CANONICAL
    Note over A: rows 1000..1049 (orphans) silently become truth;<br/>B's 1000..1019 become the "fork" instead
```

Position-only comparison cannot see that A's last 50 rows belong to a
dead timeline. **Nothing in the data is wrong on any single member — the
mistake is in the** ***choice***.

### S2 — The cold-start gate skip

The rejoin gate (shipped, P5) compares a member's heads against the
ledger's fork positions **when it witnesses a term change**. A member
that restarts remembers nothing about which term it had adopted — so its
first adoption after a cold start skips the gate (the recorded v1
limitation).

```mermaid
sequenceDiagram
    participant A as A (ex-leader, restarting)
    participant B as B (leader, term 2)
    Note over A: holds 0..1049 (50 forked rows past fork=1000)
    A->>A: cold start: adopted term = 0 (nothing persisted)
    A->>B: follows at term 2 — GATE SKIPPED (cold-start rule)
    B-->>A: feed streams from A's head (1050)
    Note over A,B: A keeps its forked 1000..1049 forever;<br/>B has different rows at 1000..1019 → S3
```

### S3 — Divergent prefixes at identical positions

The end state S2 produces: two members, same positions, different bytes.
Positional dedupe (`AppendAt`) is *designed* to skip already-held
positions — so replication silently preserves the divergence forever.

```
        position:   ...998  999  1000  1001 ... 1019  1020...
        member B:   ... r998 r999 s1000 s1001... s1019 s1020...   (new timeline, term 2)
        member A:   ... r998 r999 x1000 x1001... x1049            (orphaned suffix, term 1)
                                  ^^^^^ same positions, DIFFERENT rows
```

No read, no handshake, no mark comparison notices: heads and positions
all look consistent. Only comparing **content** (or knowing which term
wrote each row) reveals it.

### Why these are rare now — but must be impossible, not rare

Fixes already shipped make forks unusual: leader-driven switchover
(drain first → empty suffix), the gate arming at resolve (2026-07-28),
`ArchiveTruncate` quarantining suffixes (2026-08-05). S1–S3 need a
*failover* (not switchover) plus specific timing or a cold start. The
failover drill has never reproduced them. They remain **possible**, and
each would be silent — which is exactly what we don't accept.

---

## 3. Option 1 — per-row term stamps (the original P9 idea)

Every row carries the term that wrote it, as a system column:

```
row = {position 1000, term 1, payload{...}}     ← A's orphan
row = {position 1000, term 2, payload{...}}     ← B's adopted row
```

- **S1**: candidate comparison becomes `(term, position)` — A's tail is
  term-1 rows past a term-2 fork point → never preferred. ✔
- **S2**: a cold-started member's own rows carry their terms; comparing
  its tail terms to the ledger reproduces the gate without any persisted
  state. ✔
- **S3**: divergence is *visible in the data*: same position, different
  term. The feed handshake can detect it (compare tail `(term,pos)`);
  the exact fork point is computable as the longest common `(term,pos)`
  prefix. ✔

**Costs** (why this RFC exists):

| Cost | Detail |
|---|---|
| Schema, everywhere | WAL TLV frame, `replicafeedpb.AppendBatch`, Parquet (a system column), the read API (hide it? expose it?), CSV/Parquet export, the client SDK |
| Storage | ~8B/row before encoding; a *system* column in every block forever |
| Compatibility | every existing block/WAL/stream lacks the column — dual-format readers or a migration |
| Consumers | anything that round-trips rows (export → load, clone) must preserve a field applications must not touch |

---

## 4. Option 2 — the invariant set (no schema change)

Four mechanisms, each closing a specific door. None touches the row
format.

### I-1 Persisted adoption → closes S2

The member durably records the highest term it has adopted (one integer,
in the engine's manifest store). A cold start reads it back and the gate
runs exactly as if the adoption had been witnessed live.

```mermaid
sequenceDiagram
    participant A as A (ex-leader, restarting)
    participant D as Directory
    A->>A: cold start: reads adopted=1 from manifest
    A->>D: resolve → view term 2 > adopted 1 → GATE ARMS
    A->>D: fetch ledger record for term 2 (fork=1000)
    A->>A: head 1050 > fork 1000 → ArchiveTruncate(1000)
    Note over A: orphans quarantined; A follows cleanly → S3 never forms
```

### I-2 Ledger-validated candidate choice → closes S1

The failover CAS already reads candidates' marks. Add one check: a
candidate whose marks exceed the fork positions of any term **after its
last adoption** is fork-suspect — pick the best *clean* candidate, or
truncate-first. (Members report their adopted term on heartbeats — one
int on an existing message, not a row-format change.)

```mermaid
flowchart LR
    R[reaper: B died] --> C{for each candidate:\nmarks ≤ ledger fork positions\nof terms since its adoption?}
    C -- "A: written 1050 > fork 1000 (term 2 not adopted)" --> X[A = fork-suspect\nskip or truncate-first]
    C -- "C: written 1020 ≤ heads of term 2" --> P[promote C — clean]
```

### I-3 Anti-entropy checksum scrub → detects any S3 residue

The drill's SHA-256 range checksums, systematized: members expose
per-10k-range checksums (cheap, over sealed blocks); a background
directory job compares them across each group and alarms on mismatch
(heal = ArchiveTruncate back to the last matching range). This detects
byte divergence from **any** cause — forks, disk corruption, bugs — which
term stamps alone would not.

### I-4 Deterministic block IDs + content checksums

Block identity (`[RowStart,RowEnd]` + content hash) for cross-node block
fetch and P10's deferred transfer checksums. Block-level, not row-level;
independent of the stamp question but folded here because "identity" is
often conflated across the two.

---

## 5. The scenarios, re-run under Option 2

| Scenario | Without anything | With the invariant set |
|---|---|---|
| **S1** resurrection | fork becomes canonical, silently | I-2: A is fork-suspect → C promoted. If every candidate is suspect: promote-with-truncate — orphans quarantined by I-1's gate on adoption. **Prevented.** |
| **S2** cold-start skip | gate skipped, orphans survive | I-1: adoption persisted → gate always runs → ArchiveTruncate quarantines. **Prevented.** |
| **S3** divergent prefixes | permanent, invisible | Cannot *form* (S1+S2 closed). If it ever exists anyway (bug, disk): I-3 detects within one scrub period and heals. **Detected + healed.** |

Same table for Option 1: S1 ✔ prevented, S2 ✔ prevented, S3 ✔ detected
(at handshake) — **equal outcomes**, different machinery. The residual
difference:

| | Option 1 (stamps) | Option 2 (invariants) |
|---|---|---|
| Fork point precision | exact, per-row | ledger-recorded positions (drained switchovers: exact; failovers: candidate-marks at CAS — the quarantine may hold a few extra rows, never fewer) |
| Detects non-fork corruption | ✘ | ✔ (I-3 checksums are content-blind) |
| Schema/compat cost | high, permanent | none |
| Merge (AP, P11) readiness | native | needs payload-level op-ids **when merge arrives** (RFC-0003 already assumes app-supplied `op_id`/content hash for merge — the app `seq` pattern) |

## 6. Identity layering: order, authority, intent

The review distilled the whole question to one line:

> **Position = order** — the WAL's, settled by serial append.
> **Term = authority** — the ledger's, settled by the door/lease.
> **Writer identity = intent** — the application's, and OPTIONAL.

The system's correctness never leans on the third layer. Serial append
makes authorship irrelevant to ordering; terms make it irrelevant to
fork safety (S1–S3 are leadership scenarios — client count never
appears in them). "Who wrote a row" only ever means *"have I already
written this?"* — a retrying writer recognizing its own earlier intent.

### 6.1 The app `seq` (and any app key) is the intent layer

`seq` (loadgen's `UnixNano`) is application identity: it survives
export/load/clone round-trips, and it is what the future
durable-publisher SDK and the P11 merge reconciler would dedupe by. It
cannot substitute for the system layers — the engine never reads
payloads, and uniqueness is the app's promise, not the protocol's.

### 6.2 Many CLIENT writers, one leader — supported today

Any number of clients may append to one namespace concurrently; all
pass the same leader door, and group-append serializes their batches —
**the log is the serialization point**:

```mermaid
flowchart LR
    W1[writer 1] -->|batch a| L[leader door → engine group-append]
    W2[writer 2] -->|batch b| L
    W3[writer 3] -->|batch c| L
    L --> Log["log: ...a1 a2 b1 b2 b3 c1 a3 a4...  (one total order)"]
```

Two consequences:

- **App keys must be writer-scoped under concurrency.** A timestamp is
  not unique across writers; multi-writer intent keys are
  `(writer_id, writer_seq)` or UUIDs — the app's design, per its
  topology.
- **The at-least-once caveat (exists today, any writer count):** an
  append that lands but whose response is lost gets retried, appending a
  duplicate row at a new position — two perfectly ordered appends the
  WAL cannot know were one intent. The recorded fix is the
  durable-publisher SDK + **write-door idempotency keys**: the door
  remembers `(writer_id, batch_seq)` for a window and answers
  duplicates with the original positions. The key never enters the log
  — an opt-in app-layer service, irrelevant to apps with idempotent
  consumers, and orthogonal to this RFC's decision.

### 6.3 Multiple LEADERS on one namespace — impossible by design (CP v1)

Two live writers for one namespace is precisely what the
term/door/lease machinery prevents (D2/D7; the failover drill asserts
it every cycle). True multi-master is the AP/**merge** era (RFC-0003
Option 2, parked P11) — and is exactly where per-row intent identity
becomes load-bearing, via payload op-ids/content hashes: the same
writer-scoped pattern as §6.2, still not an engine schema change. That
is the strongest form of this RFC's conclusion: **identity-per-row is a
merge-era requirement, not a CP-era one.**

## 7. Recommendation

Adopt **Option 2** as the reshaped P9:

1. **I-1 persisted adoption** (engine manifest int + gate wiring)
2. **I-2 ledger-validated candidate choice** (+ adopted-term on heartbeat)
3. **I-4 deterministic block IDs + content checksums**
4. Ops-log control records (`ROTATE`/`COMPACT`/`DELETE`) — unchanged P9 item
5. **Reads-from-replica policies** (`primary-only | fresh-replica | stale-ok`) — the headline feature
6. **I-3 anti-entropy scrub** (last: it verifies everything above)

Per-row term stamps: **recorded, not scheduled** — revisit with P11
merge, where the payload-level op-id route (RFC-0003 §6) is likely to
win even then.

## 8. Decision

- [ ] **Pending** — awaiting review of this RFC.
