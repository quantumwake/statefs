# RFC-0028 — An extent store for WAL segments and index files

- **Decision:** Parked 2026-10-04, because no performance problem is measured today: the figure on record under `interval` is about 500 thousand rows per second (§1). Reopens on the trigger in §4. Nothing in §3–§6 is decided; §4 is a recommendation.
- **Build:** 🅿 parked, nothing built, not scheduled.
- **Series:** engine. Numbered 0028 to continue the repo's single running RFC number; the cluster series is at 0027.
- **Parent:** [engine/RFC-0001](RFC-0001-active-segment-wal.md), whose WAL and segment lifecycle this would re-home without changing.
- **Depends on:** the WAL frame format and replay of `pkg/wal`; the index store's file-system option (`pkg/index/store.go:70`).
- **Related:** [evals/performance.md](../../evals/performance.md), the only measurement this rests on; [cluster/RFC-0017](../cluster/RFC-0017-index-tiering.md), which also moves index files and would have to agree with §6 if both are built.
- **Verified against:** `1c15c62e` (`main`), 2026-10-04.

## Summary

This RFC records a design for the engine to own its storage layout: WAL segments, and later index files, written as chains of fixed-size extents on one preallocated device, which is either a single large file or a raw block device. The reason it would win is that one device sync can then make every namespace's pending appends durable at once, and no append ever changes file-system metadata. It is parked because nothing measured says the file system is the limit today: the one figure it would improve, 19 thousand rows per second under `always`, was taken on a laptop running macOS, and members run `interval`, where the sync is off the append path and the design gains nothing. The cost, if built, is a storage layer the engine must keep crash-safe itself, and for indexes an implementation of Pebble's file-system interface.

## 1. Context

**The problem.** There is no measured problem. The question was raised as an idea, and the measurements on record do not show the file system limiting a member:

| `WALSync` | rows/s, one namespace | Source |
|---|---:|---|
| `always` | 19 k (5.2 ms per append of 100 rows) | [performance.md](../../evals/performance.md), Env A |
| `interval` | 503 k | same |
| `off` | 512 k | same |

Env A is an Apple M3 Max, macOS 15.5, APFS, Go 1.25.0, captured 2026-06-25/26 with `make perftest`; the numbers were not re-run for this RFC. Two facts limit what they say. On macOS Go's `File.Sync` issues a full device flush (`F_FULLFSYNC`), so the 5.2 ms is that platform's flush and not a Linux member's (from Go's documented behavior; not measured here). And the same page finds that with many namespaces in `off` mode the ceiling was the single-connection manifest, not file I/O; that finding is also from June and was not re-checked.

**The idea (2026-10-04).** WAL segments could go straight to a block device instead of through a file system, to skip the file system's journal and overhead. That needs a small storage layer of its own, suited to WAL and index files. Two refinements followed. Group commits can share one sync without one shared WAL. Preallocation can avoid the cost of growing files, with any wasted space reclaimed later. **Decision:** record the design, and reopen it on the trigger in §4.

**As found in code (2026-10-04, `1c15c62e`).**

- A segment is one ordinary file per namespace, created with `O_CREATE|O_EXCL` and no preallocation, written through a `bufio.Writer` (`pkg/wal/wal.go:63`, `:73`). It grows with every append.
- Making appends durable is a buffer flush followed by `File.Sync` (`pkg/wal/wal.go:209-217`). Because the file grew since the last sync, the file system must also commit the new size.
- The engine syncs once per `Append` call: one buffered write and one sync for the batch, under the namespace's write lock (`pkg/engine/wal_engine.go:119-131`). Nothing shares a sync between two namespaces.
- The policy is `walSync` (`pkg/engine/wal_engine.go:240-266`): `always` syncs every append; `interval` syncs only when the last sync is older than `WALSyncInterval`; `rotate` and `off` only flush to the page cache. The engine default is `always` (`pkg/engine/config.go:338`); a member's default is `interval` at 100 ms (`node/cmd/statefs-member/main.go:257`, `WAL_SYNC`, `WAL_SYNC_INTERVAL`).
- A segment rotates at 64 MiB of payload or thirty seconds after it opened (`pkg/engine/config.go:342`, `:347`).
- File-system calls the WAL lifecycle relies on beyond write and sync: `Truncate` to cut a torn tail on reopen (`pkg/wal/wal.go:109`); `os.Remove` of the segment file once its range is sealed (`pkg/engine/wal_view.go:455`) and of stale files found at recovery (`pkg/engine/wal_engine.go:402`, `:412`); `os.Rename` into an archive directory on truncation (`pkg/engine/truncate.go:186`, `:235`, `:249`). Readers use positional reads on the open file (`pkg/wal/reader.go:95`).
- The index store is Pebble, opened with its own WAL disabled and with a file-system option that is nil in production and a memory file system in tests (`pkg/index/store.go:70`, `:153-155`, `:176`). Vector sidecars are written to a temporary name and renamed into place (`pkg/index/vector_index.go:804`).

**Already decided.**

- [engine/RFC-0001](RFC-0001-active-segment-wal.md): one WAL per namespace, rotate, seal to a block, replay on restart. This RFC keeps all of it.
- A vector sidecar is a cache of rows the tap can replay: a failed checksum on open is answered by rebuilding the range (an internal decision record). Indexes as a whole are rebuilt by replay (phase P15).
- The engine is a library a program embeds. A design that needs a dedicated device to run at all would end that.

**Vocabulary.**

- **device** — the one preallocated byte range the store lives on: a regular file of fixed size, or a raw block device.
- **extent** — a fixed-size, aligned slice of the device; the unit of allocation.
- **extent store** — the layer that hands out extents, chains them into named objects, and makes them durable.
- **object** — a chain of extents with a name: one WAL segment, or one index file.
- **node committer** — the single goroutine that issues the device sync and releases every append waiting on it.

## 2. Goals and non-goals

**Goals**

- One device sync makes durable the pending appends of every namespace on the node.
- No append, rotation or seal changes file-system metadata.
- The store runs inside one ordinary file, so the engine stays embeddable; a raw device is a deployment choice.
- The WAL frame format, replay, rotation, sealing and the replication feed are unchanged.
- Space wasted is bounded and is reclaimed without copying.

**Non-goals**

- A general file system: no directories, permissions, links or in-place file growth beyond appending extents.
- A page cache or in-place page updates. Everything stored is append-only or write-once.
- Sealed Parquet blocks and the manifest. They stay on the file system and the tier (`pkg/tier`).
- Replacing the file backend. It remains, and remains the default.
- Any change to durability modes or what an acknowledgment means ([cluster/RFC-0005](../cluster/RFC-0005-replication-modes-and-quorum.md)).

## 3. Options considered

### Option A — do nothing

Keep one growing file per segment and one sync per append.

- **For:** it is built, tested and deployed; members run `interval`, where the measured rate is 503 thousand rows per second (Env A).
- **Against:** under `always` each namespace pays its own sync, and each sync also commits a size change.
- **Cost:** none.

### Option B — stay on the file system: preallocate, recycle, data-only sync

Create each segment file at its full size, reuse sealed segment files instead of removing them, and sync data only (`fdatasync`), so a sync commits no metadata.

- **For:** removes the metadata commit, which is the part of the cost the file system adds; confined to `pkg/wal`; no new on-disk format.
- **Against:** a sync still covers one file, so namespaces still cannot share one; preallocating 64 MiB per active namespace is too much for many small namespaces, so the size must be chosen or grown, which brings resizing back.
- **Cost:** small. A preallocated tail needs an end-of-data rule at replay, which the frame checksum already gives.

### Option C — an extent store on one device, with a node committer

Segments become chains of small fixed extents on one preallocated device. The device is an interface, so it is a file or a raw block device. A node committer issues one sync for all namespaces. Indexes can follow through Pebble's file-system option.

- **For:** one sync covers every namespace; no metadata changes after the device is created; waste is at most one partly filled extent per open segment and is freed whole at seal; per-namespace WALs, replay, rotation and the feed stay as they are.
- **Against:** the engine owns allocation and its crash safety; a second backend to test; operators lose `ls` and `du` on WAL files and need the store's own inspection tool; device size is fixed at creation.
- **Cost:** large. A new package, an on-disk format, crash tests, and for indexes a `vfs.FS` implementation.

### Option D — raw block device only — rejected

Option C without the file form. Rejected because a library that needs a dedicated device cannot be embedded, cannot run in tests or on a laptop, and the file form already removes the metadata commit.

### Option E — one shared WAL per node — rejected

All namespaces append to one log so one sync covers them. Rejected 2026-10-04, because group commits do not need a shared log: the node committer of option C gives the same single sync while each namespace keeps its own segments, so replay, rotation, sealing and the feed need no rewrite.

### Option F — a page file with in-place updates — rejected

Fixed pages, a page cache, and updates in place. Rejected because nothing stored needs it: WAL segments are append-only, Pebble's table files and the sidecars are written once.

### Comparison

| | A do nothing | B preallocate on the file system | C extent store |
|---|---|---|---|
| Metadata commit per sync | yes | no | no |
| One sync for many namespaces | no | no | yes |
| Gain under `interval` | — | none expected | none expected |
| Space held per idle open segment | bytes written | the preallocated size | one extent |
| Embeddable | yes | yes | yes (file form) |
| New on-disk format | no | no | yes |

### Prior art

- **PostgreSQL** preallocates fixed-size WAL segment files and recycles them by renaming (`wal_recycle`, `wal_init_zero`), staying on the file system. It implies option B is the well-trodden first step.
- **RocksDB and Pebble** recycle WAL files (`recycle_log_file_num`) for the same reason: a sync into already-allocated space commits no metadata.
- **Ceph BlueStore** writes to a raw device and carries a minimal file system, BlueFS, only so that RocksDB has somewhere to live. It implies the index half of option C is the larger half, and that it is a known shape.

## 4. Recommendation

Parked: build nothing now (2026-10-04, see the header). If it is reopened, the recommendation is option C in the order of §10, with a measurement first and option B as the step that may prove sufficient.

**Reopen when** a Linux member running `always` is shown to be limited by sync cost across many namespaces, or the maintainers ask. A request for more throughput under `interval` is not a trigger; this design does not address it.

## 5. Rationale

The cost of a durable append has two parts: the device flush, and whatever the file system adds to it. No layout removes the first. Options B and C both remove the second. What separates them is that only C lets one flush serve many namespaces, because a file-system sync is per file and a device sync is per device. That is the whole case for C, and it only matters under `always` with many busy namespaces.

Two refinements shaped C. A shared log was not needed to share a sync. And preallocation should not predict sizes: small extents bound the waste, and sealing already frees a segment, so reclaim costs nothing extra.

Assumptions that would change the answer:

- That on Linux the metadata commit is a meaningful share of sync time. If option B's measurement shows it is not, neither B nor C helps a single namespace.
- That many namespaces are busy at once under `always`. If members stay on `interval`, the gain is nil.
- That a raw device is measurably faster than a preallocated file opened for direct I/O. If it is not, the raw form is not worth supporting.

## 6. Design

A sketch for the reopening, not a contract. Nothing here is normative; formats are fixed when the RFC is adopted.

### 6.1 Shape — C0 → C4

**C0 — in one picture.** Appends from every namespace land in extents on one device; one sync makes them all durable.

```mermaid
flowchart TB
  appends["appends from many namespaces"] --> store["extent store on one device"]
  store --> durable["one sync, every append durable"]
```

**C1 — context.** Omits the tier and the manifest, which do not change.

```mermaid
flowchart TB
  program["embedding program or member"] --> engine["engine"]
  engine --> store["extent store"]
  store --- device[("device: one file or one raw block device")]
  engine --- files[("file system: blocks, manifest")]
```

**C2 — containers.** Omits readers and the replication feed, which read segments as they do today.

```mermaid
flowchart TB
  wal["WAL writer per namespace"] --> store["extent store"]
  index["index store (Pebble)"] --> adapter["file-system adapter"]
  adapter --> store
  store --> committer["node committer"]
  committer --> device[("device")]
  sealer["sealer"] --> blocks[("Parquet blocks on the file system")]
  sealer -->|"free the segment's extents"| store
```

**C3 — components of the extent store.** Omits the inspection tool.

```mermaid
flowchart TB
  objects["object table: name to extent chain"] --> allocator["allocator: free list"]
  allocator --> headers["extent headers on the device"]
  objects --> checkpoint["table checkpoint, two copies"]
  writer["append and positional read"] --> headers
  committer["node committer"] --> sync["device sync"]
```

**C4 — the append path under `always`.** Omits the write budget and the index tap, which keep their places.

```mermaid
sequenceDiagram
  participant A as Append (namespace lock held)
  participant S as segment object
  participant C as node committer
  participant D as device
  A->>S: write frames at the object's end
  S->>D: positional write into the current extent
  A->>C: wait for durable past this write
  C->>D: sync (covers all namespaces' writes so far)
  C-->>A: durable
  A->>A: memtable append, return
```

### 6.2 Data and formats

- **Superblock:** magic, format version, extent size, extent count, a store identifier; two copies.
- **Extent header:** the owning object's name, the extent's index in the chain, a generation, and a checksum. The headers are the truth about which extent belongs to which object.
- **Table checkpoint:** a snapshot of the object table, two copies written alternately, each with a generation and a checksum. It exists to avoid reading every header at start. A start reads the newer valid copy and then the headers of extents allocated after it.
- **Object names:** kind (WAL segment, index file), namespace, and the name the caller gave. Segments keep their header (`pkg/wal/wal.go:42-48`) and frame format inside the object.
- **Extent size:** to be measured (Q2). The working figure is 1 MiB, against a 64 MiB segment ceiling and a thirty-second age rotation.

### 6.3 Ports and contracts

- **`Device`** (new, `pkg/extent`): read at, write at, sync, size. Two implementations: a file opened at a fixed size, and a raw block device.
- **WAL storage seam** (new, in `pkg/wal`): what `Writer` and `Reader` need — create, append, sync, positional read, close, remove. The current code calls `os` directly; the file implementation of the seam is that code, unchanged in behavior.
- **Index adapter:** an implementation of Pebble's `vfs.FS` over objects, passed through the existing option (`pkg/index/store.go:155`). It must supply rename, listing and a lock, which the store does not otherwise have.
- **Config:** a storage backend setting, default `file`; for `extent`, the device path and size. Names are chosen at adoption.

### 6.4 State and concurrency

- An extent is free, or allocated to one object. Allocation writes the header with the first data write, so the same sync covers both. Freeing updates the table; a freed segment extent whose header is still on the device is recognized as stale because the manifest already holds its row range as sealed, the same test recovery applies to stale WAL files today (`pkg/engine/wal_engine.go:407-413`).
- Lock order: namespace write lock, then the allocator's lock. The node committer takes neither.
- The node committer syncs as soon as any append waits. Appends that arrive during a sync wait for the next one, which covers them all. One writer therefore sees today's latency; many writers share syncs.
- Under `interval`, `rotate` and `off` the committer follows the same policy `walSync` applies today, per node instead of per segment.

## 7. Invariants and failure modes

**Invariants**

- **I-1** Under `always`, an append is acknowledged only after a device sync that began after its write completed.
- **I-2** A segment replays to the same rows at the same positions as the file backend would give.
- **I-3** An extent belongs to at most one object.
- **I-4** A crash at any point leaves the store openable: one superblock copy and one table checkpoint copy are always valid.
- **I-5** A torn write is detected by a checksum and never returned as data.
- **I-6** With the backend set to `file`, behavior is what it is today.
- **I-7** An index object that is lost or damaged is rebuilt from the rows.

**Scenarios**

- **S1 — crash in the middle of an append.** Frames are partly on the device. Replay reads the segment's chain and stops at the first frame whose checksum fails, as `Replay` does today. No truncation is needed; the next append overwrites the torn tail. I-2, I-5.
- **S2 — crash while allocating an extent.** The header was written and the sync did not complete. At start the header either fails its checksum, and the extent is free, or is valid and belongs to a chain whose earlier extents are durable, and holds no acknowledged data. I-1, I-3.
- **S3 — crash between a seal's manifest commit and the free.** The segment's extents are still allocated. Recovery finds the range already sealed and frees them, as it removes a stale WAL file today (`pkg/engine/wal_engine.go:407-413`). I-3.
- **S4 — crash while writing a table checkpoint.** The copy being written is invalid; the other copy and the extent headers rebuild the table. I-4.
- **S5 — the device is full.** Allocation fails and the append is refused before anything is acknowledged. Sealing frees extents, so the condition clears as the sealer catches up. How the refusal is reported is Q4.
- **S6 — a sync fails.** Every append waiting on that sync fails. None is acknowledged. I-1.
- **S7 — thousands of open segments.** Each open segment holds at most one partly filled extent. With 1 MiB extents, 10,000 open segments hold at most 10 GiB of the device beyond their data. A segment under both age-rotation gates, 1,000 rows and 1 MiB of payload, is not rotated by age (`pkg/engine/wal_engine.go:511-533`), so a near-idle namespace can hold its extent for a long time. This sets the device's minimum size and argues for a small extent.

## 8. Cross-cutting considerations

- **Durability and recovery:** what an acknowledged write survives is unchanged per durability mode. Recovery adds reading the table checkpoint and the headers written after it; its cost on a large device is Q3.
- **Replication and consistency:** none, because the feed reads segments through the WAL reader and sees the same frames at the same positions.
- **Compatibility:** a new on-disk format behind a setting that defaults to the current files. Moving a member to the extent backend is seal everything, stop, restart on the new backend; rolling back is the same in reverse. No wire or API change. Members of one group may run different backends.
- **Security and tenancy:** all namespaces share one device, where today each has its own directory. A bug in the allocator could expose one tenant's bytes to another's reader; I-3 and the extent header's owner check are the guard. A raw device needs the process to hold access to it.
- **Operability:** WAL files disappear from the file system, so the store needs its own listing and usage commands and metrics for free extents, sync count and waiters per sync. The device does not grow; running out is S5.
- **Performance and resources:** expected gain only under `always`: fewer syncs per second as namespaces are added, and no metadata commit. Expected gain under `interval`: none. Confirmed by the measurement in §9 before anything is built.

## 9. Test plan

- **Oracles (to be written):** the WAL package's existing replay and reader tests run against both backends and must agree (I-2, I-6); a crash test over a fault-injecting device that cuts power at every write boundary and reopens (I-3, I-4, I-5); an acknowledgment test that no append returns before its sync (I-1).
- **Measurement first:** on a Linux member's volume class, compare a growing file with sync per append, a preallocated file with data-only sync, and a raw device, at 1, 8 and 64 writers. This decides between options A, B and C.
- **Gate:** none: not a phase exit.

## 10. Delivery

Not adopted; this is the order if it is reopened.

1. The measurement in §9. Stop here if the file system is not the cost.
2. Option B in `pkg/wal`: preallocate, recycle, data-only sync. Re-measure. Stop here if it is enough.
3. The WAL storage seam, with the file implementation as the default and no behavior change.
4. `pkg/extent` and the node committer, WAL only, behind the backend setting, with the crash test.
5. The index adapter over Pebble's file-system option, only if step 4's numbers justify it.

## 11. Consequences

Parked, so none today. If built: sync cost stops scaling with the number of busy namespaces; the engine takes on a storage format and its crash safety; operators need the store's tools to see WAL usage; device size becomes a capacity decision made at creation.

## 12. Open questions

- **Q1.** On a Linux member volume, how much of an `always` append is the metadata commit, and how much the device flush? Decides whether B or C is worth anything. Needs the §9 measurement.
- **Q2.** What extent size, and do WAL segments and index files want different sizes?
- **Q3.** How long does a start take on a large device when headers written after the last table checkpoint must be read, and how often must the checkpoint be written to bound it?
- **Q4.** When the device is full, is the append refused under [RFC-0022](RFC-0022-member-request-caps.md)'s refusal contract, and with which code?
- **Q5.** Is the raw device form worth supporting, or is a preallocated file with direct I/O the only form? Needs the §9 measurement.
- **Q6.** An internal glossary defines group-commit as a per-namespace writer goroutine draining many queued appends into one sync. The append path read for this RFC syncs once per `Append` call under the namespace lock (`pkg/engine/wal_engine.go:119-131`); whether callers are queued and merged before that point was not traced. If they are not, the glossary line is ahead of the code. Recorded as a finding for whoever next touches either; not changed here.

## 13. Future work

- Sidecars and the tail snapshot on the extent store — not tracked; revisit after §10 step 5.
- Direct I/O on the device with the engine's own write buffer — not tracked; revisit if page-cache copying shows in a profile after §10 step 4.
