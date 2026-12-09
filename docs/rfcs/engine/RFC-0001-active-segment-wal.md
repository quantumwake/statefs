> **Naming note (2026-08-01):** written before the `pkg/storage` → `pkg/engine`
> package rename; file paths and symbol prefixes in this document map 1:1 onto
> today's `pkg/engine` (e.g. `storage.Engine` is now `engine.Engine`).

# RFC-0001 — Active segment + WAL (group-append, rotate-to-Parquet)

- **Status:** Implemented (phased A/B/C). Phase A — non-blocking rotation (freeze + async FIFO sealer + nsView/RCU); Phase B — WAL-floor memory control (sparse offset index + `pread` + eviction); Phase C — EWMA metrics + config parity. See [the implementation plan](../../archive/RFC-0001-IMPLEMENTATION-PLAN.md). Deferred future optimizations: temp-Parquet cache (§6.5), offset-index spill-to-disk (§6.13).
- **Author:** design captured 2026-06-18.
- **Affected packages:** `pkg/storage` (engine), `pkg/parquet` (reuse), `pkg/manifest` (optional), `pkg/types`, `pkg/wal` (new).
- **Driver:** A pub/sub bus wants statefs as its durable log.

---

## 1. Summary

Today `Engine.Append` writes **exactly one Parquet block file per call** (`pkg/storage/engine.go:255` →
`writer.WriteBlock` → `local.Write` → `manifest.InsertBlock`). It does not accumulate across calls;
the `FlushThreshold` config field (`pkg/storage/config.go:17`, default 1000) is **reserved/unused**.
A caller that appends frequently in small batches (the pub/sub message pattern, and any 1-row append)
produces a storm of tiny Parquet files, cleaned up only retroactively by the compaction loop.

This RFC adds an **active segment** per namespace: a durable, row-oriented **WAL** + an in-memory
**memtable** that **accumulate rows across many `Append` calls** and are **sealed (rotated) into a
single Parquet block** when they reach the row/byte/age threshold. This is the standard log-engine
pattern (LSM memtable+WAL; Kafka active segment; **Postgres/Oracle online redo-log rotation**).

The hard part is the **read path**: statefs's own `Read` can be taught to read the memtable directly,
but **DuckDB (via `MaterializeLocal`) can only read Parquet files**. The design below resolves this by
(a) making `Engine.Read` memtable-aware (it unions **all** unsealed segment memtables, not just one),
and (b) materializing each unsealed memtable to a **temporary Parquet snapshot** for DuckDB. Because
rotation is **asynchronous**, the unsealed tail is **not** a single segment: under load up to
`MaxPendingSegments` segments (each ≤ `MaxRowsPerFile`) can be mid-archive at once, so the read/materialize
paths are built to union N memtable-backed segments consistently (§6.3–§6.5).

---

## 2. Motivation

- **One block per append is the wrong primitive for high-frequency small appends.** It maximizes file
  count, manifest rows, and compaction work.
- **An external consumer confirms the leak:** its NATS consumer
  calls `engine.Append` **once per message** (one block per message), relying on producers to pack
  rows + compaction to merge later. A pub/sub bus emits many small messages and cannot rely on that.
- **statefs should own the buffering**, so every caller benefits and no consumer has to reinvent
  group-commit. The bus's caller-side group-commit is the interim until this lands; once this
  ships, that accumulator becomes a thin pass-through.

---

## 3. Goals / Non-goals

**Goals**
- Accumulate rows across `Append` calls into one Parquet block per `MaxRowsPerFile` (or byte/age) window.
- Preserve **durability on `Append` return** (via WAL fsync) — no weaker than today.
- Preserve **read correctness**: `Read(ns, offset, limit)` returns the same logical rows, including the
  unsealed tail, with **contiguous, gap-free, stable row indices** across rotation.
- Keep DuckDB/`MaterializeLocal` correct (freshness configurable).
- Crash-safe seal/rotation with deterministic recovery.
- **Opt-in** behind a flag; zero behavior change when disabled.

**Non-goals**
- No change to the immutable-Parquet-block model for **sealed** data (blocks stay immutable).
- No change to compaction's merge logic (it operates on sealed blocks; see §7.11).
- No multi-writer per namespace (the per-namespace single-writer lock stays).
- No new query engine; DuckDB still reads Parquet.

---

## 4. Background — current paths (cite)

- **Append** `engine.go:255`: per-namespace lock → `GetNamespaceRowCount` → `WriteBlock(records)` →
  `local.Write({ns}/blocks/{uuid}.parquet)` → `InsertBlock(Block{RowStart,RowEnd,RowCount,ACTIVE})`.
- **Read** `engine.go:319`: `GetNamespaceRowCount` (TotalRows) → `ListBlocksInRange(offset,end)` →
  per block `readBlockData` + `reader.ReadBlock(data, blockOffset, blockLimit)` → aggregate.
- **MaterializeLocal** `engine.go:397`: resolves ACTIVE blocks to local Parquet paths (LOCAL = on-disk
  path; S3 = disk-cache/temp) for DuckDB; returns `(paths, cleanup, err)`.
- **Row addressing:** global, contiguous per namespace; `ListBlocksInRange` maps a row range → blocks.
- **StreamingWriter** `pkg/parquet/streaming_writer.go`: writes Parquet incrementally, flushing a row
  group every `defaultRowGroupSize = 5000` rows. **Reuse this to seal a memtable.**

---

## 5. Design overview

Per namespace, introduce an **active segment**:

```mermaid
flowchart TB
    subgraph WRITER["writer goroutine — per namespace, serial"]
        direction TB
        AP["Append(ns, rows)"] --> POP["pop next from appendCh"]
        POP --> FULL{"active segment full?<br/>rows / bytes / age"}
        FULL -- "no" --> WR["append to active WAL (fsync)<br/>+ memtable"]
        FULL -- "yes — lazy rotate" --> FR["freeze active<br/>+ open new WAL<br/>+ switch active pointer"]
        FR --> HO["hand frozen segment to sealer"]
        HO --> WR
        WR --> RPLY["reply AppendResult"]
    end

    subgraph SEALER["sealer goroutine — background"]
        direction TB
        SW["frozen memtable → Parquet block"] --> IB{"InsertBlock<br/>commit?"}
        IB -- "committed" --> SMSG["Sealed{seq, block} → writer<br/>(advance watermark)"]
        IB -- "committed" --> RTW["retire frozen WAL"]
        IB -- "crash before commit" --> REC["WAL replayed on recovery"]
    end

    HO --> SW

    subgraph READER["read path (statefs) — pin snapshot, then per range"]
        direction TB
        RD["Read(ns, off, lim)"] --> REG{"row in which<br/>region?"}
        REG -- "≤ watermark: sealed" --> RBLK["read Parquet block"]
        REG -- "tail: resident" --> RMEM["copy from memtable"]
        REG -- "tail: below floor" --> RWAL["pread WAL + decode"]
        RBLK --> RMRG["merge → rows"]
        RMEM --> RMRG
        RWAL --> RMRG
    end
```

*(DuckDB `MaterializeLocal` workflow → §6.5; per-row read-source decision → §6.13.)*

- **WAL** = durable, row-oriented, append-only file for the active segment. `Append` writes rows here
  and fsyncs → durable on return.
- **Memtable** = the same rows in memory, for fast tail reads (no Parquet decode).
- **Rotation/seal** = when the active segment hits the threshold, **do not block on archiving**. Open a
  fresh active segment immediately (epoch swap) and migrate the old, now-frozen segment to a Parquet
  block (`InsertBlock`) on a background goroutine; retire its WAL only after the block commits. This is
  the **redo-log rotation** analogy (§Appendix): the active "online log" fills, a new one begins at once,
  and the filled log is archived into immutable storage *asynchronously*. Under load (high TPS / fast
  rotation / slow archive), **several segments can be SEALING at the same time** — an ordered pending
  list (§6.3), bounded by `MaxPendingSegments`.
- **Read** unions sealed blocks (history) + **every unsealed segment** (the pending list + active tail),
  each served from its in-memory memtable **or, when memory is constrained, decoded from its WAL on
  disk** (`MemtableMode`, §6.13). A read can therefore span **multiple unsealed segments**, not just one.
  The in-memory memtable is a **bounded cache over the WAL** (the durable row store), so RAM use is a
  tunable, not a hard requirement. See §6.4 for the split rule that keeps reads gap/dup-free across N
  segments.
- **Rotation is non-blocking (epoch swap):** sealing never stalls appends or reads. A threshold flips
  the active pointer to a *new* WAL/segment (monotonic `seq`); the old segment is **frozen** and migrated
  to Parquet on a background goroutine. Readers pin a consistent immutable view snapshot (RCU), so a read
  served before, during, or after a rotation never sees a gap or a duplicate. Detailed in §6.3, §6.8, §6.12.

---

## 6. Detailed design

### 6.1 On-disk layout & WAL format

```
{LocalPath}/{namespace}/blocks/{uuid}.parquet      # sealed blocks (unchanged)
{LocalPath}/{namespace}/wal/{segment_seq}.wal      # active segment WAL (new)
```

WAL file = **header** then **records**:

```
Header: magic "STFSWAL\x01" (8B) | version u32 | rowStart i64 | createdAtUnixNano i64 | nsLen u32 | ns bytes
Record (repeated): payloadLen u32 | crc32c u32(payload) | payload bytes
```

- `payload` = **typed** encoding of one `types.Record` (`map[string]any`). **Do NOT use plain JSON** —
  JSON collapses `int64`/`float64` to `number`, and statefs infers Parquet column type from the first
  non-nil Go value (`ColumnTypeInt64` vs `Float64`, see `pkg/parquet/writer.go`). A WAL→Parquet seal
  must reproduce the **same Go types** a direct `WriteBlock(records)` would, or schema drifts. Use a
  small typed [TLV](#glossary "Type-Length-Value: typed tag+value WAL encoding; preserves int64 vs float64") (tag byte ∈ {string,int64,float64,bool,null} + value) or `encoding/gob`. **Decision:
  TLV** (compact, no reflection surprises). Provide `pkg/wal` encode/decode with round-trip tests.
- `crc32c` per record gives **torn-write detection**: on recovery, stop at the first bad CRC / short
  read; rows past that point were never fsync-acked, so dropping them honors the durability contract.
- **Seekable for WAL-backed reads:** because each record is length-prefixed, the engine keeps a **sparse**
  in-memory `row→byteOffset` index (a checkpoint every `WALIndexStride` records) so any row can be
  `pread` + decoded directly from the WAL **without holding it in the memtable** — the basis for the
  WAL-floor read path (§6.13). Index RAM is O(rows / stride); the index is rebuilt by a single scan on
  recovery.

### 6.2 Append path (new, when WAL enabled)

Appends for a namespace are handled by a **single per-namespace writer goroutine** that *exclusively owns*
the active segment — callers send `{records, replyCh}` on a buffered channel (`appendCh`, §6.8) and wait
for the reply, instead of contending on the mutex at `engine.go:261`. Serialization, ordering, group-commit,
and the pointer-pinning invariant (§6.8) all fall out of "one goroutine owns the state" — no lock to hold,
no in-flight writer to drain. The goroutine processes each request to completion:

1. **Choose the target segment (lazy rotation).** If there is no active segment, open one
   (`rowStart = GetNamespaceRowCount(ns)` = max sealed `row_end`+1, create `{ns}/wal/{seq}.wal`). If the
   active segment is **full** (it crossed its threshold on a *previous* append), rotate now per §6.3 —
   open the new WAL, switch the `active` pointer, hand the old segment to the sealer — and target the new
   segment. Otherwise keep the current active segment. This `seg` is owned solely by the goroutine.
2. Encode each record, append `[len|crc|payload]` to the WAL buffer; **fsync** per `WALSync` policy
   (default `always` = fsync before returning → durable). Group-commit: a single `Append` of N rows is
   one buffered write + one fsync. On a WAL write/fsync **error**, `ftruncate` the file back to the byte
   offset captured *before* this Append and return the error **without** bumping `rowCount` — leaving the
   durable WAL exactly at the last good record so the tail stays clean (no torn record buried mid-file for
   a later append to stack on, which CRC-stop-at-first-bad recovery would otherwise turn into silent tail
   loss). The aborted rows were never acked, honoring durability (§6.9).
3. Append the records to the in-memory memtable (see §6.8 for the read-safe structure).
4. `seg.rowCount += len(records)`; compute `RowStart..RowEnd` from `seg.rowStart + prevCount`.
5. **Do not rotate here.** If this Append pushed `seg` over `MaxRowsPerFile`/`SegmentMaxBytes`, just leave
   it full — rotation happens lazily on the **next** pickup (step 1), by which point `seg`'s writes are
   guaranteed finished and its count final (§6.3). A near-idle namespace is rotated instead by a
   `SegmentMaxAge` timer that injects a synthetic rotate event on `appendCh`, so even time-based rotation
   runs on the one goroutine with no extra locking.
6. Return `AppendResult{RowStart, RowEnd, RowCount}` — identical shape to today (`types.go:108`).

Latency ≈ WAL append + fsync (comparable to or better than today's Parquet write + manifest insert).

### 6.3 Rotation / seal — non-blocking epoch swap

Rotation must **not** stall appends or reads while a (potentially slow) Parquet write runs. We therefore
**swap, freeze, then migrate** instead of holding a lock across the whole seal:

1. **Lazy swap on the next pickup (single writer goroutine, §6.8).** Rotation is **not** done eagerly at
   the end of the append that crosses the threshold. Instead, when the writer goroutine pops the *next*
   record from `appendCh` it tests `active.full()` (rows ≥ `MaxRowsPerFile` or WAL bytes ≥
   `SegmentMaxBytes`); if full it rotates **before writing that record**:
   1. **The old segment is already complete — no drain.** The serial channel guarantees the goroutine
      already finished and replied to every append to the old segment: there is exactly **one write at a
      time and none in flight**, so `oldSeg.rowCount` is final with no cutoff / `WaitGroup`. (If
      `WALSync != always`, fsync the old WAL once here so its *durable* count matches the boundary about to
      be derived.)
   2. **Derive + open.** `newSeg.rowStart = oldSeg.rowStart + oldSeg.rowCount` (the final count); create
      `{ns}/wal/{newSeq}.wal` with a monotonic `newSeq` and `rowStart` in its header.
   3. **Publish + switch the pointer.** Atomically publish a new `nsView` (§6.8) with the old segment
      `ACTIVE → SEALING` and `newSeg` `ACTIVE`, and set the goroutine's `active = newSeg`. **This publish is
      the linearization point.** Hand the old segment to the sealer, then write the just-popped record to
      the **new** active WAL.

   **Correct by construction:** the new segment's `rowStart` comes from a count that cannot still be
   changing — the serial channel finishes the old WAL's writes before the next record is even picked up.
   There is no window in which an unfinished/torn write to the old WAL could shift the boundary (the
   failure mode an eager, mid-append rotation would expose). A torn tail record is `ftruncate`d on write
   error (§6.2) or CRC-dropped on recovery (§6.1), and was never counted.
2. **Frozen.** Once handed off, the old (SEALING) segment is immutable — the goroutine never writes it
   again. Because it is frozen, **migration and reads touch it with no lock.**
3. **Migrate (sealer goroutine, off the owner).** Stream the frozen memtable to
   `{ns}/blocks/{uuid}.parquet` via `StreamingWriter`, then `manifest.InsertBlock(Block{… RowStart:
   seg.rowStart, RowEnd, RowCount, Status: ACTIVE})`. **`InsertBlock` is the commit point.** On commit the
   sealer sends `Sealed{seq, block}` back on the owner's channel — it does **not** publish the view itself.
4. **Commit + advance watermark (owner goroutine, on `Sealed`).** Handling the `Sealed` message keeps all
   view mutations single-threaded: mark the segment `SEALING → COMMITTED`, set its block pointer, advance
   the contiguous `committedWatermark` over any committed prefix of the pending list, and publish a new
   `nsView` that drops the now-sealed segments. Readers holding the prior view keep serving the memtable
   (still alive via GC); new readers get the block. No gap, no duplicate.
5. **Retire the WAL.** Only *after* InsertBlock: delete (or rename `.sealed` for a grace window)
   `{ns}/wal/{seq}.wal`. Reads never depend on the WAL (they use the memtable/block), so deletion is safe
   the moment the block is committed.

**Crash-safe ordering invariant (unchanged):** *Parquet write + `InsertBlock` happen BEFORE WAL retire.*
On recovery (§6.7): a WAL whose row range is already covered by a committed block is stale → delete;
otherwise replay. Never lose rows, never double-count. The `seq` and `rowStart` in each WAL header make
recovery deterministic **regardless of the order in which migrations committed** before the crash.

**Multiple in-flight SEALING segments.** Fast rotation (e.g. age-based) with slow migration (e.g. S3
tier) can leave several segments SEALING at once. They form an **ordered pending list** keyed by `seq`;
each migrates independently and may **commit out of order**. `committedWatermark` only advances across a
*contiguous* committed prefix, so an out-of-order commit is held in the view as `COMMITTED`-but-above-
watermark and served from its block until the prefix catches up — still gap/dup-free (§6.4 split rule).
`MaxPendingSegments` (§7) bounds this backlog: on reaching it the next rotation **forces a synchronous
seal** (back to Phase-1 behavior) so memory and recovery time stay bounded.

**Time-based rotation** (`SegmentMaxAge`) ensures low-traffic namespaces still seal; an empty segment is
never sealed (skip when `rowCount == 0`, see `FlushThreshold`, §7) to avoid zero-row Parquet blocks.

**Phasing:** Phase 1 ships the writer goroutine + lazy swap + **synchronous** migrate inline on that
goroutine (simplest, correct — it briefly blocks to seal before taking the next append). Phase 3 moves
migrate to a separate sealer goroutine that reports back via the `Sealed` message, so appends never stall
on a seal. The `nsView`/watermark machinery is identical in both; only *who* runs the migrate changes.

#### Segment state machine

```mermaid
stateDiagram-v2
    [*] --> ACTIVE: open (seq, rowStart)
    ACTIVE --> SEALING: full on next pickup, freeze + open new WAL (lazy)
    SEALING --> COMMITTED: Parquet written + InsertBlock (commit point)
    COMMITTED --> RETIRED: watermark advanced + WAL deleted
    RETIRED --> [*]
    note right of SEALING
      frozen: no more writes, no lock needed
      reads served from memtable or WAL pread
    end note
    note right of COMMITTED
      reads served from block
      memtable freed by GC once no
      nsView snapshot references it
    end note
```

**Terminology.** *frozen* = a segment that accepts no more writes (immutable), true from rotation onward
(both SEALING and COMMITTED). *seal / SEALING / sealed* = writing (or having written) the frozen memtable
to a Parquet block — the migration lifecycle, **not** a synonym for frozen (a segment is frozen the instant
it rotates, but only *sealed* once its block is committed). *tombstone* is **not** used for WAL segments
here — it is reserved for Parquet local→S3 tier migration (so in-flight reads never see Parquet files
disappear).

#### Rotation sequence (concurrent append + read)

```mermaid
sequenceDiagram
    autonumber
    participant W as Writer goroutine
    participant V as nsView
    participant S as Sealer
    participant M as Manifest
    participant R as Reader

    W->>W: append to A, fsync WAL and memtable, then reply
    Note over W: next record popped and A is full
    W->>W: open B at rowStart A.end plus 1, set active to B
    W->>V: publish sealing A, active B
    W-->>S: hand off A to sealer
    W->>W: write the popped record to B
    par background migrate
        S->>S: write A.memtable to parquet
        S->>M: InsertBlock A, the commit point
        S-->>W: Sealed message with seq and block
        W->>V: advance watermark by A.rows, clear sealing
        S->>S: delete A.wal
    and concurrent read
        R->>V: load view snapshot
        alt snapshot still has A as SEALING
            R->>R: serve A from memtable, frozen, no lock
        else snapshot advanced past A
            R->>M: serve A from committed block
        end
    end
```

### 6.4 Read path — `Engine.Read` (view-snapshot, memtable-aware)

Modify `engine.go:319`. A read takes **one immutable snapshot** of the namespace view at entry
(`v := nsView.Load()`) and serves the whole request from it — this is the **read epoch**. The view
defines three contiguous regions:

```
[0 .......... committedWatermark) [watermark ... pending segs ...) [active seg ...... TotalRows)
       manifest blocks                memtable-or-block per seg          memtable (RLock copy)
```

- **Split at `committedWatermark`.** Rows below the watermark are an unbroken prefix of committed blocks
  → serve via `ListBlocksInRange(offset, min(end, watermark))` exactly as today. **The manifest range
  query is never issued above the watermark** — that is what stops a just-committed-but-above-watermark
  block from being counted twice.
- **Pending list `[watermark, activeStart)`.** For each SEALING/COMMITTED segment overlapping the range,
  serve from its **block if `COMMITTED`; else its rows — resident in the memtable, or `pread` from the
  segment's WAL when below the data row floor (§6.13)** (lock-free either way — the segment is frozen).
  Out-of-order commits land here: a committed segment above the watermark is read from its block.
- **Active tail `[activeStart, TotalRows)`.** Serve from the active segment: resident (most-recent) rows
  via a slice copy under `RLock`; rows older than the resident floor via `pread` from its WAL (§6.13).
- `TotalRows = committedWatermark + Σ pending.rowCount + active.rowCount` (see §6.6). `HasMore`/
  `NextOffset` computed against it.

Because the snapshot is immutable, a rotation or commit that happens **after** `v` was loaded cannot
change what this read returns — it will serve a SEALING segment from its memtable even though the block
committed mid-read, which is correct (same rows, same order). The unsealed tail needs **no Parquet** for
statefs's own reads.

#### Read epochs vs a rotation

```mermaid
sequenceDiagram
    autonumber
    participant R1 as Read before swap
    participant R2 as Read during migrate
    participant R3 as Read after commit
    participant V as nsView versions

    Note over V: v0 has sealed H and active A
    R1->>V: load v0
    R1->>R1: A served from memtable
    Note over V: rotation swap to v1, sealed H, sealing A, active B
    R2->>V: load v1
    R2->>R2: A from memtable frozen, B tail from memtable
    Note over V: migrate commits v2, sealed H and A, active B
    R3->>V: load v2
    R3->>R3: A served from committed block
    Note over R1,R3: each read internally consistent, no gap, no dup
```

### 6.5 Read path — DuckDB / `MaterializeLocal` (the crux)

DuckDB reads **only Parquet files** (`MaterializeLocal` hands it paths; the unsealed memtable/WAL is
invisible). The WAL format is not Parquet and DuckDB cannot read it. Three options:

- **R1 — force seal on materialize:** rotate the active segment before returning paths. Correct, but
  forces manifest churn + tiny end-of-window blocks on every query.
- **R2 — bounded staleness:** return sealed blocks only; DuckDB misses the active tail. Staleness ≤ one
  rotation window (`MaxRowsPerFile` rows / `SegmentMaxAge`). Cheapest; fine for latency-tolerant queries.
- **R3 — memtable→temp Parquet snapshot (RECOMMENDED):** on `MaterializeLocal`, write the current
  memtable to a **temporary** Parquet file (no rotation, no manifest write), append its path to the
  returned list, and remove it in the existing `cleanup` func (`engine.go:397` already returns a
  cleanup). DuckDB sees sealed blocks + a fresh snapshot of the tail; nothing is mutated.

**Decision: R3 default, R2 as a config opt-out** (`MaterializeIncludeTail=false`) for callers that
prefer minimal per-query work. Each memtable is ≤ `MaxRowsPerFile` and at most `MaxPendingSegments` of
them coexist, so the R3 snapshot is bounded at `MaxPendingSegments × MaxRowsPerFile` rows across one or
more temp files. This directly answers "force the WAL to a Parquet vs read the WAL": statefs reads
the WAL/memtable directly (R3 internal), and only the **DuckDB** path needs a Parquet, produced as a
throwaway snapshot — with rotation bounding how much tail that snapshot ever contains.

**Snapshot consistency under concurrent rotation.** `MaterializeLocal` also pins one `nsView` snapshot,
then assembles the path set from it: committed-block paths (sealed prefix + any COMMITTED pending segs)
plus **one temp Parquet per memtable-backed (SEALING/ACTIVE) segment** in the snapshot. Because the
snapshot's segments and committed blocks are immutable for the query's lifetime — temp files live until
`cleanup` runs, committed blocks are immutable, and a memtable referenced by the snapshot is GC-pinned —
a rotation or commit that lands **during** the DuckDB query cannot move a row out from under it. The
returned `cleanup` removes every temp Parquet it created. With `MaterializeIncludeTail=false` (R2) the
memtable-backed segments are skipped entirely → bounded staleness, zero temp files.

```mermaid
flowchart TD
    subgraph MAT["MaterializeLocal (DuckDB) — pin snapshot, assemble Parquet paths"]
        direction TB
        A["MaterializeLocal"] --> B["pin nsView snapshot"]
        B --> C{"row region?"}
        C -- "≤ watermark: sealed prefix" --> D["block paths via manifest"]
        C -- "frozen seg COMMITTED" --> E["use block path"]
        C -- "frozen seg SEALING" --> FC{"temp cached<br/>by seq?"}
        FC -- "yes" --> RC["reuse cached temp parquet"]
        FC -- "no" --> GC["build temp parquet,<br/>cache by seq"]
        C -- "active seg" --> AT{"IncludeTail?"}
        AT -- "R3" --> G["fresh temp parquet<br/>from active memtable/WAL"]
        AT -- "R2" --> H["skip — bounded staleness"]
        D --> I["paths to DuckDB"]
        E --> I
        RC --> I
        GC --> I
        G --> I
        I --> J["cleanup: delete non-cached temps"]
    end
```

**Read optimization — reuse temp Parquet for frozen segments.** The read **watermark** (the committed
prefix) selects which segments must be materialized to temp Parquet: only the unsealed ones above it. Of
those, every **SEALING** segment is **frozen** — its rows can no longer change — so the temp
Parquet built from it is itself immutable and can be **generated once and cached, then reused across
`MaterializeLocal` calls**, keyed by segment `seq` and invalidated when the segment commits to a real block
(after which DuckDB reads the real block and the cached temp is dropped). **The sole exception is the
active WAL/segment**, which is still being appended to and so must be re-snapshotted each query (or
incrementally extended). Net: steady-state per-query materialize work collapses to ~the active tail, not
the whole unsealed backlog. *(Future optimization; the correctness baseline in §6.5 regenerates every tail
snapshot per query.)*

### 6.6 `GetNamespaceRowCount` / TotalRows

Today this is manifest-only (`manifest/sqlite.go:209`, sealed blocks). Callers needing the *logical*
total must add the active segment. Add `Engine.namespaceRowCount(ns) = manifest.GetNamespaceRowCount(ns)
+ activeSegmentRowCount(ns)` and use it in `Read` and any size-reporting path. Keep the manifest method
as the **sealed** count (compaction/snapshot rely on sealed semantics).

### 6.7 Crash recovery

On engine start (and lazily on first touch of a namespace), for each `{ns}/wal/*.wal`:

1. Parse header (rowStart). Replay records until EOF or first bad CRC/short read (torn tail dropped).
2. If an ACTIVE block already covers `[rowStart, rowStart+replayedCount-1]` → **seal committed before
   crash** → delete the WAL (stale). (Invariant from §6.3.)
3. Else → rebuild the memtable from replayed rows, set `seg.rowStart/rowCount`, resume as the active
   segment (it will seal on the next threshold).
4. If a `.sealed`-renamed WAL exists with a committed block → delete; without → re-seal.

Recovery is **idempotent** and ordering-driven; no separate recovery journal needed.

### 6.8 Concurrency & memory — the `nsView` (RCU)

Per namespace, the engine holds an immutable view published through a single `atomic.Pointer[nsView]`:

```go
type segment struct {
    seq      uint64
    rowStart int64
    rowCount int64               // mutated only while ACTIVE, by the writer goroutine
    state    segState            // ACTIVE | SEALING | COMMITTED
    batches  [][]types.Record    // memtable; frozen once state != ACTIVE
    mu       sync.RWMutex        // guards the ACTIVE memtable vs reader copies; unused once frozen
    block    *manifest.Block     // set on COMMITTED
    walPath  string
}
type nsView struct {
    committedWatermark int64       // contiguous rows fully in manifest blocks
    pending            []*segment  // SEALING/COMMITTED, ordered by seq (above watermark)
    active             *segment    // the one ACTIVE segment
}
```

- **Writes — one per-namespace writer goroutine (actor), not a mutex.** Writes must be synchronized
  regardless; the question is only the primitive. Each namespace has a single goroutine that **exclusively
  owns** the active segment and all `nsView` publishing; appends arrive as `{records, replyCh}` on a
  buffered channel (`appendCh`, depth `AppendQueueDepth`, §7). One goroutine over one serial stream gives
  mutual exclusion **and** total order — exactly what the contiguous per-namespace row index (§4) needs —
  plus group-commit (drain the channel into one WAL write + fsync), with no lock to hold. The epoch swap
  (§6.3) and every commit publish a *new* `nsView` via `atomic.Store` — **RCU**: readers never block the
  writer and the writer never blocks readers. The **only** remaining lock is a per-*active*-segment
  `RWMutex` guarding the live memtable's `[][]types.Record` against the writer-appends-vs-reader-copies
  race; frozen segments need none. (Throughput ceiling and WAL partitioning: §6.14.)
- **Pointer-pinning & quiescence are inherent (no drain).** The single owner goroutine is the *only*
  writer, so a write can never begin on segment A and be silently redirected to B, and rotation never
  races an append: the goroutine finishes an append, and only on the **next** pickup — if the segment is
  full — opens the new WAL and switches the `active` pointer (§6.2/§6.3). The new segment's `rowStart` is
  therefore always derived from a finalized, non-moving count (E19/E20) with **no `WaitGroup`**. A
  redirected/split write would be **catastrophic** (lost / duplicated / mis-indexed rows) — the serial
  channel makes it structurally impossible. The sealer runs on a separate goroutine but **never touches
  the active pointer or publishes the view directly**: on commit it sends `Sealed{seq, block}` back on the
  owner's channel and the owner advances the watermark, so **all** view mutations stay single-threaded.
- **Freeze-on-rotate** is the key simplification: once a segment leaves `active`, its memtable and WAL
  are immutable, so the sealer and all readers touch it **without any lock**. Only the live `active`
  memtable needs the `RWMutex`. (Rejected alternative: one big `RWMutex` held across the whole seal —
  it would stall appends and reads for the entire Parquet write, the exact cost this design removes.)
- **Memtable lifetime = GC.** A committed segment's memtable stays alive only as long as some in-flight
  read still references the older `nsView` that listed it; once those reads finish and a newer view is
  published, it becomes garbage. No manual refcount. The **WAL file** is the only explicit cleanup, and
  it is gated on `InsertBlock` (§6.3 step 5).
- **Memory guard — two distinct levers:** (1) `MemtableMaxBytes` triggers early **rotation** (seal the
  active segment to a Parquet block) under the §6.3 thresholds; (2) the **data row floor**
  (`InMemTailMaxRows`/`InMemTailMaxBytes`, §6.13) triggers **eviction** of resident rows to WAL-backed
  `pread` reads **without** sealing — a hard, swap-free ceiling on RAM regardless of how many segments
  are SEALING. `MaxPendingSegments` still caps the backlog (forcing a synchronous seal when migration
  falls behind). Because **k8s pods have no swap**, the floor — not the OS — is what bounds memory; see
  §6.13. (Same OOM class fixed in compaction's profile sampler.)

### 6.9 Durability semantics (call out for existing consumers)

- Today: `Append` returns after the block is durably written + in the manifest (it *is* a Parquet
  block immediately).
- New: `Append` returns after **WAL fsync** (durable + crash-recoverable), but the rows are a Parquet
  block only **after rotation**. `Read` still returns them immediately (memtable). DuckDB freshness =
  R3/R2 choice. **No durability regression**; the change is "when does it become a Parquet block."
  statefs-node is unaffected (its reads go through `Engine.Read`/snapshot, both made tail-aware).

### 6.10 Compaction interaction

Compaction operates on **sealed ACTIVE blocks** only and must **ignore active segments** (they are not
in `blocks`). Bonus: rotation already emits ~`MaxRowsPerFile` blocks, so birth-size is right and
compaction mostly merges across rotations / offloads to S3 — *less* compaction pressure than today's
tiny-block storm. No change to `pkg/compaction`.

### 6.11 Snapshot interaction

`Snapshot`/`SnapshotPlan` (`engine.go:515,572`) copy ACTIVE **blocks** → they miss the unsealed tail.
Fix: before snapshotting a namespace, **rotate** it (seal the active segment) so the published set
includes the tail; or include an R3 temp-Parquet of the memtable in the copy set. **Decision: force a
rotate at snapshot start** (snapshots are infrequent; correctness > a small extra block).

### 6.12 Edge cases (rotation / read / migration)

| #   | Scenario | Handling | Invariant kept |
|-----|----------|----------|----------------|
| E1  | Read starts **before** swap | Holds `v0`; serves old seg from memtable for its whole life | internal consistency |
| E2  | Read starts **during** migrate (after swap, before commit) | Holds `v1`; old seg is SEALING → memtable; new tail → active memtable | no gap |
| E3  | Read starts **after** commit | Holds `v2`; old seg → committed block via manifest prefix | no dup |
| E4  | Commit lands **mid-read** | Read keeps its pinned view; memtable stays GC-pinned until the read ends | no torn read |
| E5  | **Out-of-order** commit (seg N+1 before N) | Watermark advances only over contiguous committed prefix; N+1 served from its block while N still memtable | no gap/dup |
| E6  | Crash **after WAL fsync, before InsertBlock** | Recovery replays WAL → rebuilds SEALING seg → re-migrates | no rows lost |
| E7  | Crash **after InsertBlock, before WAL delete** | Recovery sees block covers range → WAL stale → delete | no dup |
| E8  | Crash with **several** SEALING WALs | Recovery sorts by `seq`, replays/deletes each by block-coverage; highest uncommitted resumes as ACTIVE | deterministic |
| E9  | **Migration backlog** (sealer slower than rotation) | `MaxPendingSegments` reached → next rotation forces **synchronous** seal (append backpressure) | bounded memory |
| E10 | **Age rotation on empty/near-idle** seg | Skip seal when `rowCount == 0`; `FlushThreshold` sets min rows before an age-triggered seal | no zero-row blocks |
| E11 | **MaterializeLocal during rotation** | Snapshot pinned; temp Parquet from frozen memtable; committed segs use block path; cleanup deletes temps | DuckDB sees consistent set |
| E12 | **WAL delete vs in-flight read** | Reads use memtable/block, never the WAL → delete is always safe post-commit | safe |
| E13 | **Memtable OOM** from large cells | `MemtableMaxBytes` early-rotate on Σ(pending + active) bytes | no OOM |
| E14 | **Two reads spanning the seal boundary** at different epochs | Each pins its own view; both internally correct even if they disagree on memtable-vs-block source | linearizable per read |
| E15 | **Snapshot()** while a seg is SEALING | Force-rotate at snapshot start (§6.11) seals the tail before the copy set is frozen | tail included |
| E16 | **Resident tail exceeds the data row floor** | Evict coldest SEALING segments (then oldest active batches) to WAL-backed `pread`; zero extra I/O (rows already in WAL); RAM stays ≤ floor with **no swap** | bounded RAM, no OOM-kill |
| E17 | **Read of a below-floor row mid-migration** | `pread` from the segment's WAL via the sparse offset index; WAL present until the block commits (§6.3 step 5), then reads switch to the block | no gap |
| E18 | **WAL fd lifecycle** | One open fd per unsealed segment for `pread`, closed on WAL retire (post-commit); bounded by `MaxPendingSegments + 1` | no fd leak |
| E19 | **Rotation threshold crossed *by* an Append** | The Append's N rows all go to the current `seg`; rotation is deferred to the **next** pickup (lazy, §6.3) on the single writer goroutine — never mid-append | one Append → one segment, contiguous range |
| E20 | **Old WAL's last write unfinished/torn at rotation** | Cannot race: the serial channel finishes (and fsyncs) the old segment's writes before the next pickup rotates, so `newSeg.rowStart` derives from a final count; a torn record is `ftruncate`d (§6.2) / CRC-dropped (§6.1) and never counted | no gap/overlap at the boundary |
| E21 | **Repeated `MaterializeLocal` while segments are SEALING** | Temp Parquet for a frozen segment is cached by `seq` and reused; only the active segment is re-snapshotted; the cache entry is dropped when the segment commits to a block (§6.5) | per-query materialize work ~ active tail |

All of the above reduce to two mechanisms: **(1) freeze-on-rotate** (a non-active segment is immutable,
so it is safe to read and migrate without locks) and **(2) RCU view snapshots** (every read/materialize
pins one immutable `nsView`, so a concurrent rotation/commit can never move a row out from under it).

### 6.13 Memtable backing store & memory control (WAL-floor, no swap)

**Constraint: Kubernetes pods run with swap disabled.** Anonymous heap memory cannot be paged out — if
the resident memtables exceed the container's cgroup limit, the pod is **OOM-killed, not swapped**. We
therefore must **not** rely on the OS (swap, or `mmap` page-cache reclaim) to bound memory; the engine
bounds it explicitly and **reads directly from the WAL** for anything beyond a configured **data row
floor**.

Key fact: **every unsealed row is already durably in its segment's WAL** (§6.2 fsync). So the in-memory
memtable is a **bounded read cache over the WAL**, and the WAL is the backing store. How much we mirror
in RAM is a hard, explicit ceiling — never the OS's decision.

**Mechanism — explicit `pread`, not `mmap`:**

- Per unsealed segment, keep the **sparse offset index** from §6.1 (`row→byte` every `WALIndexStride`
  records). Index RAM is negligible (O(rows / stride)).
- To read row `K` that is **below the floor** (not resident): binary-search the index for the largest
  checkpoint `≤ K`, `pread` the WAL from that byte offset, then decode forward (CRC-verify + TLV-decode,
  §6.1) up to `K`. At most `WALIndexStride` records are scanned per seek.
- Rows **within the floor** (the hot, most-recent window — where appends and most tail reads land) are
  served from the resident `[][]types.Record` (slice copy under `RLock` for the active segment; lock-free
  for frozen segments).

**Offset-index sizing & header caching (it *is* in memory).** The index is a `[]int64` of byte offsets —
**one entry per `WALIndexStride` records, not per row** — with the row number implicit from the slot
(slot `i` → row `seg.rowStart + i·stride`), so only the 8-byte offset is stored per checkpoint. A full
segment of `MaxRowsPerFile` rows at `stride = 1024` costs `MaxRowsPerFile/1024 × 8B` ≈ **~8 KB per million
rows**; summed across all unsealed segments (≤ `MaxPendingSegments + 1`) it stays in the tens of KB —
negligible beside the data, and tunable (denser stride = faster seeks, more memory). The **WAL header**
(`magic | version | rowStart | createdAt | ns`, §6.1) is a *single* record per file: parsed **once** when
the segment is opened and **cached in memory** (one small struct per open WAL, ≤ `MaxPendingSegments + 1`).
Index offsets are absolute file offsets that already skip past that header, so a `pread` lands directly on
the target record — the header is never re-read per lookup.

**Future improvement — spill the index itself to disk.** At the sparse default the index is tiny, but for
*very* large segments or a dense stride it is still O(rows/stride) resident `int64`s. If the *index* memory
ever becomes a concern, it can be bounded the same way the data is: persist the offset checkpoints to
**index range files** on disk (a `.idx` sidecar per WAL, or contiguous ranges) and keep only an **LRU of
recently-accessed checkpoints** resident — so even the index has a hard, swap-free memory ceiling. A read
then loads the relevant index range on demand (one extra small `pread`) before seeking the data. Deferred:
the sparse `[]int64` is negligible for realistic `MaxRowsPerFile`/stride; revisit only if a single segment's
index is measured to matter.

**Why `pread`, not `mmap`:** a file-backed mapping's clean pages *are* reclaimable without swap, but
page-cache still counts toward the container's `memory.current` (cgroup v2) and can trip the OOM killer
under a tight limit, and reclaim timing is not ours to control. Explicit `pread` keeps **resident bytes
flat and predictable** — the floor is a true ceiling we enforce, not a hint to the kernel. (`mmap` is a
rejected alternative; revisit only off-k8s where swap or generous limits exist.)

**The data row floor & eviction:**

- `InMemTailMaxRows` / `InMemTailMaxBytes` (§7) define the floor: the maximum unsealed rows/bytes kept
  resident across **all** unsealed segments (Σ pending + active).
- When resident exceeds the floor, **evict coldest-first**: SEALING segments (oldest `seq`) drop their
  in-memory batches — keeping only the open WAL fd + offset index — then, if still over, the active
  segment's oldest batches are dropped (its newest `floor` rows stay resident for fast tail reads).
- Eviction is **zero extra I/O**: the rows are already in the WAL; eviction just frees heap. A later read
  of an evicted row `pread`s it back.

**Modes (`MemtableMode`, §7):**

- **`wal-floor` (recommended default under k8s):** enforce the floor; serve below-floor rows by `pread`.
  Resident RAM is hard-capped regardless of tail size, rotation lag, or `MaxPendingSegments`.
- **`memory`:** floor = ∞, keep everything resident (fastest reads; only for small tails / RAM-rich,
  non-cgroup-constrained hosts).

**Lifecycle:** an unsealed segment holds one open WAL fd for `pread`, closed when the WAL is retired
(§6.3 step 5) — which only happens *after* the seal commits, at which point reads switch to the immutable
Parquet block and never touch that WAL again. Frozen-segment `pread`s need no lock (immutable); the
active segment guards index/batch growth with its existing `RWMutex`. Open fds are bounded by
`MaxPendingSegments + 1`.

**Read source decision (per row range):**

```mermaid
flowchart TD
    subgraph RS["read source — per row K in an unsealed segment"]
        direction TB
        A["read row K"] --> B{"segment<br/>COMMITTED?"}
        B -- "yes" --> C["read Parquet block"]
        B -- "no" --> D{"K within<br/>data row floor?"}
        D -- "resident" --> E["slice-copy from memtable"]
        D -- "below floor" --> F["binary-search sparse index"]
        F --> G["pread WAL from checkpoint offset"]
        G --> H["decode forward to K: CRC + TLV"]
        E --> I["return rows"]
        H --> I
        C --> I
    end
```

**Materialize (§6.5) under WAL-floor:** building a temp Parquet for an evicted segment reads its rows
from the WAL (same `pread` path) instead of resident batches; bounded by the segment size.

### 6.14 Write synchronization & throughput (single-writer default; WAL partitioning as a future lever)

Appends to a namespace **must** be synchronized regardless of mechanism — the only question is *which*
primitive. This design uses the **per-namespace writer goroutine + channel** (§6.8) as that
synchronization: one serial stream gives mutual exclusion **and** total order, which is exactly what the
**contiguous, gap-free global row index per namespace** (§4) depends on — row `N` is assigned by the one
writer, in order, with no extra coordination. (A mutex would also serialize, but the channel additionally
yields ordering, group-commit batching, and a single place to fold rotation + `Sealed` as serial events.)

**Throughput ceiling.** One namespace's append rate is bounded by **one goroutine's WAL write + fsync**.
With statefs's model — a namespace per state-id, scaled horizontally by sharding state-ids at the
**cluster layer** (a different axis) — most namespaces are not individually write-bound, so this is the
right default.

#### Feature note — partitioned WAL (multi-lane, multi-disk)

*Status: future / optional enhancement. **Not** in Phases 1–3.* A single hot namespace can fan its
appends across **P WAL partitions** (`{ns}/wal/{partition}/{seq}.wal`), each with its own writer goroutine
and segment lineage, so P fsyncs proceed concurrently. The point of this note is to capture the
opportunity and its honest cost before anyone builds it.

**Transparency to the appender.** Almost entirely **invisible to the caller**: `Append(ns, rows)` keeps
its signature and its durable-on-return contract. The engine picks a partition internally (round-robin /
whole-batch / by key), fans out, and returns once that partition's WAL fsyncs. Partition count, placement,
and routing are engine config — no consumer change. This low API blast-radius is the feature's best
property.

**Opportunities**
- **Multi-disk parallelism — the real win.** Place partitions on **separate volumes/disks** so the P
  fsyncs hit independent IO queues → near-P× durable-append throughput. This is the case that actually
  justifies the feature.
- **Latency-bound commit concurrency.** Even on one device, more in-flight commits can help when fsync
  *latency* (not bandwidth) caps the rate.
- **Sparse global index is fine for the tail.** Partitions interleave global row indices, but reads only
  need the **floor** (committed watermark = last Parquet index) and each partition's **ceiling** (max
  unsealed row). The unsealed tail is bounded, so a read above the floor **unions all partition memtables
  and merges by row index** — no per-row routing table. The sparseness does not matter, because floor +
  ceilings bound it.

**Tradeoffs**
- **Where the global row index is materialized.** A contiguous per-namespace index still must exist (Read
  offsets, compaction, snapshot depend on it). Either (a) a **global sequencer** assigns global row numbers
  at append (one cheap atomic; partitions then hold *sparse* global indices), or (b) global order is a
  **merge of partition-local sequences** resolved at read/seal time. Tail reads absorb sparsity by merge
  (above); the hard edge is the seal boundary (next).
- **Seal→Parquet vs the contiguous-block model.** Today a Parquet block covers a contiguous
  `[rowStart, rowEnd]` and `ListBlocksInRange` relies on it. A partition sealing its own memtable would
  emit a block holding a **sparse** global-row set. Options: seal **per-partition with partition-tagged
  block ranges** (the manifest learns about partitions), or run a **merge-seal** that interleaves
  partitions into contiguous global blocks — reintroducing a serialization point, but **only at seal**, not
  on the hot append path. This is the principal design cost.

**Risks**
- **Recovery complexity.** P independent WALs ⇒ P recovery streams; recovery must rebuild the floor +
  per-partition ceilings and re-establish global order. More moving parts than one serial WAL.
- **Skew.** Poor routing (a hot key) re-serializes onto one lane and erases the gain.
- **fd / memory multiplication.** P× open WAL fds and P× resident tails — the §6.13 floor must bound the
  sum across partitions, not per-partition.
- **Cross-partition atomicity.** Rule to preserve E19: **a single `Append` stays within one partition**
  (route whole batches), so one call still maps to one contiguous range.

**Caveats — when NOT to do it.** A single WAL append is **fsync/IO-bound**; on one disk, P partitions just
contend for the same queue → little benefit, real added complexity. **Do not partition until a single WAL
writer is measured as the bottleneck AND partitions can land on independent IO devices.** For statefs's
per-state-id namespaces (sharded at the cluster layer), that bar is rarely met — which is exactly why the
single serial lane is the default. The single-writer default also preserves the contiguous-row invariant
the rest of the engine already relies on, for free.

### 6.15 Observability (metrics)

Expose per-namespace and per-process signals. Headline among them: **memory and CPU utilization as
1m / 5m / 15m averages**, modeled on the **Unix load average** — each is an *exponentially-weighted moving
average* (EWMA) with a 1/5/15-minute time constant, so a recent sample decays exponentially rather than
dropping out of a flat window. The three numbers together separate a momentary spike (1m high, 15m calm)
from sustained pressure (all three high) — the practical signal for capacity decisions. (It is a *damped*
moving average; not a simple windowed mean, which is the "not quite a moving average" nuance.)

```
util_mem{ns,window=1m|5m|15m}    EWMA of resident bytes (memtable + index + caches)
util_cpu{ns,window=1m|5m|15m}    EWMA of CPU time attributed to the namespace's writer/sealer
```

Implementation: keep the three EWMAs per metric, updated on a fixed tick `Δ` by
`avg += (sample - avg) * (1 - e^(-Δ/τ))` with `τ ∈ {60s, 300s, 900s}` — the same decay the kernel uses.

Plus the WAL-specific gauges/counters that explain the utilization curves:
- **resident memtable bytes** (active + Σ pending) vs the `InMemTailMaxBytes` floor; eviction count and
  **evicted-read rate** (`pread`-backed reads / total).
- **append rate**, group-commit batch size, **fsync latency** (p50/p99), `appendCh` depth (backpressure).
- **rotation / seal rate**, pending SEALING count vs `MaxPendingSegments`, seal duration.
- **recovery time** + replayed-row count on startup.
- **offset-index bytes**, `pread` rate + decode latency for below-floor reads.
- **temp-Parquet cache** hit/miss for `MaterializeLocal` (§6.5).

Read together, these tell an operator when a single WAL writer has become the bottleneck — the trigger for
the §6.14 partitioning lever.

---

## 7. Config additions (`pkg/storage/config.go`)

```go
WALEnabled        bool          // master switch; default false in Phase 1-2, true in Phase 3
WALDir            string        // default "{LocalPath}/{ns}/wal" convention; configurable root
WALSync           string        // "always" (default) | "interval" | "off"
WALSyncInterval   time.Duration // used when WALSync=="interval"
SegmentMaxBytes   int64         // byte-based rotation (default e.g. 64 MiB)
SegmentMaxAge     time.Duration // time-based rotation (default e.g. 30s) — bounds tail/recovery
MemtableMaxBytes  int64         // memory guard → early rotate (default e.g. 128 MiB)
MaterializeIncludeTail bool     // R3 on/off (default true)
MaxPendingSegments     int      // cap on concurrent SEALING segments; over → synchronous seal (default e.g. 4)
AppendQueueDepth       int      // per-ns writer-goroutine channel buffer / group-commit depth (default e.g. 1024)
MemtableMode           string   // "wal-floor" (default under k8s) | "memory"  — §6.13
InMemTailMaxRows       int64    // data row floor: max resident unsealed rows across Σ(pending+active)
InMemTailMaxBytes      int64    // data byte floor (companion to rows; default e.g. 64 MiB)
WALIndexStride         int      // sparse offset-index density, records per checkpoint (default e.g. 1024)
```

- **Rotation vs eviction are different levers:** `MaxRowsPerFile` / `SegmentMaxBytes` / `MemtableMaxBytes`
  trigger a **seal** (new Parquet block + manifest row); `InMemTailMaxRows` / `InMemTailMaxBytes` (the
  data row floor, §6.13) trigger **eviction** of resident rows to WAL-backed `pread` reads — no seal, no
  manifest churn, just freed heap. Pods have no swap, so the floor is the hard memory ceiling.
- **Row-based rotation reuses `MaxRowsPerFile`** as the seal threshold.
- **`FlushThreshold` finally gets wired**: treat it as the *minimum* rows before a time-triggered
  rotation bothers to seal (avoid 1-row blocks from `SegmentMaxAge` on a near-idle namespace), or
  document it as superseded by these knobs. Resolve in implementation; do not leave it silently dead.

---

## 8. Backward compatibility & rollout

- **Flagged + default-off** (`WALEnabled=false`) ⇒ identical behavior to today; zero risk to current
  statefs-node deployments.
- No manifest schema change is **required** (WAL files are self-describing via header; recovery
  enumerates `{ns}/wal/`). *Optional* `active_segments(namespace PK, wal_path, row_start, row_count,
  updated_at)` table for O(1) listing + observability — add only if the directory scan is too slow.
- Existing data: untouched. A namespace with only sealed blocks simply opens a fresh active segment on
  its next append.

---

## 9. Phased implementation plan

1. **Phase 1 — write + recover (flagged).** `pkg/wal` (TLV encode/decode, CRC, header). Active segment
   in the engine; `Append`→WAL+memtable; the `nsView`/epoch-swap + freeze machinery (§6.3, §6.8) with a
   **synchronous** rotate at `MaxRowsPerFile`/bytes; crash recovery (§6.7). `Engine.Read` view-snapshot
   aware (§6.4); `TotalRows` (§6.6). Unit + crash tests. Default off. (The only Phase-3 delta is moving
   step 3 of the seal to a background goroutine — the view machinery is unchanged.)
2. **Phase 2 — DuckDB freshness.** `MaterializeLocal` R3 temp-Parquet snapshot (§6.5); `Snapshot`
   force-rotate (§6.11). Integration test with DuckDB seeing the tail.
3. **Phase 3 — production hardening.** Async sealer (§6.3 note); `SegmentMaxAge` time rotation;
   **WAL-floor memory control (§6.13): sparse offset index, `pread` read path, floor eviction —
   required before default-on under k8s (no swap)**; `WALSync` policies + group-commit tuning; metrics
   (§6.15 — incl. 1m/5m/15m EWMA memory + CPU utilization, seal rate, recovery time, evicted-read rate,
   resident bytes); flip `WALEnabled` default on; re-baseline statefs-node. (The sparse offset index itself lands in Phase 1 — recovery scans the
   WAL anyway, §6.7 — so Phase 3 adds only the read-side `pread` + eviction.)

---

## 10. Testing plan

- **WAL codec:** round-trip every value type; `int64` vs `float64` preserved; CRC catches corruption.
- **Seal correctness:** append M rows in random batch sizes spanning K rotations → `Read(0, M)` returns
  them **in order with contiguous, gap-free indices**; block row ranges abut exactly.
- **Crash recovery (both orderings):** kill (a) after WAL fsync, before seal → rows recovered from WAL;
  (b) after `InsertBlock`, before WAL delete → WAL detected stale, no duplicates. Torn-tail truncation.
- **Read union:** ranges fully in history, fully in tail, and **spanning the seal boundary**.
- **DuckDB freshness (R3):** query sees memtable rows; temp file cleaned up; R2 shows bounded staleness.
- **Concurrency / RCU:** readers during continuous append + rotation; a read pinned across a mid-read
  commit (E4); reads at the three epochs around one rotation (E1–E3); race detector clean.
- **Pointer-pinning (E19):** an Append whose N rows cross `MaxRowsPerFile` lands **all** N in one segment
  with a contiguous `[RowStart, RowEnd]` (never split across the pre/post-swap segments); the swap is
  observable only on the *next* Append. Fuzz batch sizes against the row threshold to force the boundary.
- **Rotation boundary durability (E20):** torn/abort the last record of a segment, then rotate on the next
  append → `newSeg.rowStart` derives from the final serial count; recovery shows contiguous, gap-free
  indices across the boundary — no overlap, no hole. Under `WALSync=interval`, the buffered tail is fsynced
  at rotation before the derive.
- **Writer-goroutine / channel:** group-commit drains multiple queued requests into one WAL write + fsync;
  `appendCh` backpressure under sustained load; the `Sealed` round-trip advances the watermark in order;
  `SegmentMaxAge` timer injects a rotate event on an idle namespace.
- **Out-of-order & backlog:** force seg N+1 to commit before N (E5); drive `MaxPendingSegments` to
  trigger synchronous-seal backpressure (E9); recovery with several SEALING WALs (E8).
- **Memory:** large-cell rows trigger `MemtableMaxBytes` early rotation; no OOM.
- **WAL-floor (k8s no-swap):** drive `InMemTailMaxRows` below the tail size → segments evict to `pread`
  reads; `wal-floor` and `memory` modes return **identical** rows for every range; resident bytes stay
  ≤ floor under sustained append (RSS-bounded, no OOM-kill); sparse offset index rebuilt correctly on
  recovery; `pread` + CRC + TLV decode verified; WAL fds closed on retire (no leak, E18).

---

## 11. Open questions

1. WAL payload encoding — TLV (recommended) vs `gob` vs msgpack. Pick for speed + type fidelity.
2. `WALSync` default — `always` (safe) vs `interval` (throughput). Recommend `always`; allow opt-down.
3. Async vs sync sealer in Phase 1 — recommend sync first; measure. With the channel model, async = a
   separate sealer goroutine that reports back to the owner via the `Sealed` message (§6.3).
4. Keep `.sealed` WAL grace window (eases debugging) vs immediate delete.
5. Should `active_segments` table ship in Phase 1 for observability, or stay directory-scan?
6. Sealer concurrency model — single per-ns sealer goroutine (ordered) vs a worker pool (parallel
   migrations, more out-of-order commits, §6.3/E5). Recommend a single per-ns sealer in Phase 3; revisit
   only if S3-offload latency during seal dominates.
7. WAL-floor read latency vs index density (`WALIndexStride`, §6.13) — denser index = faster seeks, more
   RAM; sparser = less RAM, up to `stride` records scanned per read. Measure to pick the default. (`mmap`
   rejected for the k8s no-swap reason; revisit only off-cluster.)
8. WAL partitioning (§6.14 feature note) — defer until a single WAL writer is proven IO-bound *and*
   partitions can land on independent disks. Then the principal open design choice is the **seal boundary**
   (per-partition tagged blocks vs a merge-seal into contiguous global blocks); tail reads are already
   handled by floor + per-partition ceilings. Out of scope for Phases 1–3.

---

## Appendix — redo-log rotation analogy & why DuckDB can't read the WAL

Postgres (WAL/`pg_wal` segments) and Oracle (online redo logs) take fast, durable, **row/record-oriented**
appends to an *active* log, then **rotate**: the filled log is archived/checkpointed into the
durable data files and a new active log begins. statefs's active segment is the same idea — the WAL is
the "online redo log," and **rotation = sealing it into an immutable Parquet block** (the "data file").

The reason the read path needs special handling: **Parquet is sealed-on-write** — its footer (schema,
row-group index, column stats) is written on close, and a standard reader (incl. DuckDB) **cannot read a
file without a footer**. So the unsealed tail can't masquerade as Parquet. We therefore (a) let statefs
read the WAL/memtable **natively** for its own `Read`, and (b) hand DuckDB a **temporary Parquet
snapshot** of the memtable (R3), with rotation guaranteeing that snapshot is never larger than one
segment. That is exactly the "force the WAL to a Parquet, OR read the WAL too" fork from the design
discussion — we do **both**, each where it's cheapest.

---

<a id="glossary"></a>

## Appendix B — Glossary

Terms used throughout. In-text mentions can link here — e.g. `[TLV](#glossary "Type-Length-Value …")`
renders a **hover tooltip** (the title) and **clicks through** to this table (markdown link titles are the
closest thing to a hover popup in GitHub-flavored Markdown).

| Term | Definition |
|------|------------|
| **WAL** | Write-Ahead Log — durable, row-oriented, append-only file for the active segment; fsynced before `Append` returns (§6.1–6.2). |
| **active segment** | The one segment per namespace currently accepting appends (state `ACTIVE`). |
| **memtable** | In-memory copy of a segment's rows; a **bounded cache over the WAL**, not the source of truth (§6.13). |
| **TLV** | Type-Length-Value — typed `tag byte + value` record encoding for the WAL; preserves Go types (int64 vs float64) that JSON would collapse (§6.1). |
| **CRC32C** | Castagnoli CRC per WAL record → torn-write detection; recovery stops at the first bad CRC (§6.1). |
| **fsync** | Force buffered WAL bytes to durable storage; the durability point of `Append` (`WALSync=always`). |
| **group-commit** | The writer goroutine drains many queued appends into one WAL write + one fsync (§6.2/§6.8). |
| **nsView** | Immutable per-namespace view (`committedWatermark`, `pending[]`, `active`) published via `atomic.Pointer`; the unit of RCU read snapshots (§6.8). |
| **RCU** | Read-Copy-Update — readers pin an immutable snapshot, writers publish a new one atomically; neither blocks the other (§6.8). |
| **writer goroutine** | The single per-namespace goroutine that owns the active segment + view publishing, fed by `appendCh`; the write-synchronization primitive (§6.8). |
| **appendCh** | Buffered channel carrying `{records, replyCh}` to the writer goroutine; depth = `AppendQueueDepth`. |
| **sealer** | Background goroutine that migrates a frozen memtable → Parquet block, then reports `Sealed{seq, block}` back to the writer (§6.3). |
| **frozen** | A segment that accepts no more writes (immutable); true from rotation onward (SEALING + COMMITTED). Distinct from *sealed* (§6.3 Terminology). |
| **seal / SEALING / sealed** | Writing (or having written) a frozen memtable to a Parquet block — the migration lifecycle. *Sealed* = block committed. |
| **tombstone** | Reserved here for Parquet **local→S3 tier migration** (so in-flight reads don't see files vanish) — **not** used for WAL segments. |
| **lazy rotation / epoch swap** | On the next append pickup, if the active segment is full: freeze it, open a new WAL, switch the active pointer (§6.3). |
| **committedWatermark** | Highest row R such that `[0, R)` is an unbroken prefix of committed Parquet blocks; the read split point (§6.4/§6.6). |
| **data row floor** | `InMemTailMaxRows` / `InMemTailMaxBytes` — hard cap on resident unsealed rows/bytes; beyond it rows are read from the WAL via `pread` (§6.13). |
| **WAL-floor** | `MemtableMode` that enforces the floor: keep ≤ floor resident, serve the rest by `pread` — a swap-free memory bound for k8s (§6.13). |
| **pread** | Positioned file read (`pread(2)`): seek-and-read a record from the WAL by byte offset without holding it in RAM (§6.13). |
| **WALIndexStride** | Sparse offset-index density: one `row→byte` checkpoint every N records (§6.13). |
| **StreamingWriter** | Existing incremental Parquet writer (`pkg/parquet`) reused to seal a memtable into a block. |
| **MaterializeLocal** | Engine call that hands DuckDB local Parquet paths; for the unsealed tail it builds a temp Parquet (R3) (§6.5). |
| **Parquet block** | Immutable sealed columnar file covering a contiguous `[rowStart, rowEnd]`; tracked in the manifest. |
| **manifest** | SQLite index of blocks (`ListBlocksInRange`, `GetNamespaceRowCount`); `InsertBlock` is the seal commit point. |
| **EWMA** | Exponentially-Weighted Moving Average — the Unix load-average model for the 1m/5m/15m utilization metrics (§6.15). |
| **MaxRowsPerFile** | Row threshold that triggers rotation/seal; also the per-segment size bound. |
| **MaxPendingSegments** | Cap on concurrent SEALING segments; exceeding it forces a synchronous seal (backpressure) (§6.3). |
| **SegmentMaxAge** | Time-based rotation so low-traffic namespaces still seal; injects a rotate event on `appendCh` (§6.2). |
