# RFC-0022 — Member request caps: a client must not be able to kill a member

- **Decision:** Adopted 2026-09-19. Partly decided 2026-09-18: a client must not be able to crash a member; reads and writes both get caps, one fixed set across all members for now; a request past the memory budget gets an error, never a wait (§1). The refusal shapes, the numbers and the read paging follow from those decisions. **§4's leading recommendation, reading a sealed block through its file, is a call on the measurement in §1 and was not decided separately** (Q1). A review pass over the built branch on 2026-09-19 changed three things in this document rather than in the design's intent: the decode batching of §6.3, the vector element estimate, and that `APPEND_MAX_BYTES` cannot be disabled.
- **Build:** ✅ **Built, merged as commit `473b562b`, released in v0.5.28 on 2026-09-19**. Verified on kind before the merge; §9 carries the numbers. D-M1 to D-M6 close the READ path of the incident; **the write path was bounded by none of this** and was Q8. **2026-09-19 amendment:** D-M7…D-M9, the write path (seal), is designed and **merged as commit `e9088261`, released in v0.5.30 on 2026-09-20**. **Same day, a second amendment:** the rig then found compaction's OWN read of already-sealed source blocks as a separate OOM vector (12 blocks of ~72 MiB, no ingest, killed at the compaction interval) — D-M10 fixes it (file-backed, batched reads plus a merged-file byte target) and is **also merged in the same PR, released in v0.5.30**. **And a third:** D-M10 still left the rig shape at 780–860 MiB against a 1 GiB member, because the shared WRITE path retained every data page's full min and max until the file closed — **D-M11** turns those bounds off for BYTE_ARRAY columns, taking the same merge to a peak of 145–154 MiB, flat in the merge's total volume, and the seal from 135 MiB to 35 MiB; **also merged in the same PR, released in v0.5.30**. See [the amendment section](#amendment-write-path-2026-09-19).
- **Series:** engine. The caps are enforced in the member's HTTP layer (`node/cmd/statefs-member`), but the resource they protect and the change that matters most, the block read, are the engine's (`pkg/engine`, `pkg/parquet`). Numbered 0022 to continue the repo's single running RFC number; the cluster series is at 0021.
- **Depends on:** [RFC-0018 §10](../cluster/RFC-0018-index-read-surface-and-query-path.md) (the member-side settings pull, which is how per-namespace limits would arrive later); the data-plane ticket and its body MAC (`pkg/ticket`, [PERMISSIONS](../../cluster/PERMISSIONS.md) §5).
- **Decisions:** D-M1…D-M6.
- **Related:** an internal incident record, whose reproduction is this RFC's evidence (§1); security item SR-25; the `readBlockData` and merge-target rows of an internal gap list; [RFC-0021 §2.2](../cluster/RFC-0021-blobs-claim-check.md) (the feed's row-bounded batches, the same class of gap on the replication path).
- **Verified against:** §1's record of the code is `c7f6356a` (`main`), which is what the design was decided against; §6 and §9 describe the build as merged at `473b562b` and released in v0.5.28 (tag commit `496d9a3e`), 2026-09-19.

## Summary

A member can be killed by a client that is behaving legitimately. On 2026-09-18 a console asking a namespace's row count once a second drove a member with a 2 GiB memory limit from a third of that limit to all of it in fifty seconds, and the kernel killed it. This RFC proposes two things. First, **read a sealed block through its file**: hand parquet an `io.ReaderAt` on the open file instead of a byte slice of the whole file, which a reproduction puts at 10 MiB of heap where today's path peaks at 1,487 MiB for the same reads. Second, **cap what a request may cost and refuse rather than queue**: a byte and a row cap on an append answered 413, a member-wide budget on what the remaining whole-block loads may hold answered 503 with `Retry-After`, a non-retryable 507 for a block larger than that whole budget, and reads paged to a row and a byte bound instead of being refused at all. The cost is that some requests that succeed today will be refused, that every refusal becomes a contract clients must handle, and that the caps are fixed member-wide until the settings pull carries per-namespace ones.

## 1. Context

**The problem.** Nothing on a member bounds what one request, or many at once, may make it allocate. The container limit is enforced by the kernel, which kills rather than refuses. An incident is the demonstration: a console polled one namespace every 1.5 seconds; each poll asked the statefs Go client for the namespace's head; the client learned the head by reading row 0; and on the member any read that returns a row loads the whole sealed block, 117,507,430 bytes in this case. The member went from 0.34 to 1.00 of its memory limit in about fifty seconds and was OOM-killed. The group failed over in 3.4 seconds, the polling followed to the new primary, and that member reached 1.00 as well before the polling stopped.

**The measurement (2026-09-19).** A reproduction runs the mechanism on a synthetic block of 28,262 rows and 164 MiB, read with one `Read(ns, 0, 1)` every 300 to 500 ms, **serial, no concurrency**, on Go 1.25.0 and parquet-go v0.28.0:

| Path | Peak `HeapInuse` over 16 reads | GC target (`NextGC`) at the end |
|---|---|---|
| `os.ReadFile` alone, no parquet | 168 MiB | 334 MiB, flat |
| today's path: `os.ReadFile` then `ReadBlock(data, 0, 1)` | **1,487 MiB** | 1,979 MiB, still rising |
| parquet opened over the open file, no whole-file load | **10 MiB** | 9 MiB, flat |
| today's path under a 1 GiB Go memory limit | 828 MiB | 979 MiB |

Per read, today's path allocates 165.3 MiB in about 1,630 mallocs. The trace is a ratchet: `HeapInuse` steps 170, 334, 499, 664, 829, 994, 1159, 1324, 1489 MiB while `NextGC` steps 334 → 665 → 994 → 1323 → 1652 → 1982 MiB. Each collection finds one more block-sized buffer still reachable than the last; Go's default pacing (GOGC=100, no memory limit) then sets the next target at about twice the live heap, so the ceiling rises with the heap instead of holding it down. Three consequences that this RFC is built on:

- Row 1 says the whole-block load **by itself** is not the mechanism. Loading the file and dropping the bytes holds one block and a flat target.
- Row 3 says the fix is to stop loading the file. It is a factor of 148 on the same work.
- Row 4 says `GOMEMLIMIT` bounds the ratchet without removing it: the heap climbs to the limit instead of past it, and every read still pays a block.

The mechanism inside parquet-go is **not established**, and two things in v0.28.0 would each produce it: its internal buffers are pooled through `sync.Pool` (`internal/memory/pool.go`), whose victim cache keeps an object alive across one extra collection; and the row-group and async-page readers carry finalizers (`row_group.go:232`, `page.go:139`, through `internal/debug`'s `SetFinalizer`, which is the real `runtime.SetFinalizer` unless the `debug` build tag is set), and a finalized object with everything it references survives one extra collection. A third candidate, `buffer.go:521`, was checked and does not apply: it is registered only when `debug.TRACEBUF > 0`. Isolating which one is not needed, because row 3 removes the question.

**The decision (2026-09-18).** A client, even one that misbehaves, must not be able to crash a member. Reads and writes both get caps: one fixed set across all members for now, with per-namespace limits possible later. A request past the memory budget gets a categorical error (4xx or 5xx), never a wait and never a 2xx.

**As found in code (2026-09-19, `c7f6356a`).**

*The read path.*

- `pkg/engine/read.go:87` `readRows` lists the blocks covering the requested range; `:99` calls `readBlockData`; `:111` calls `ReadBlock(data, blockOffset, blockLimit)`.
- `readBlockData` (`:241`) tries the in-memory tier (off by default), then `ensureLocal` (`:250`, defined `:296`), which returns a local path for a LOCAL block and for an S3 block staged into the disk cache. **`os.ReadFile(path)` at `:251` is the production load**: one exactly-sized allocation of the whole file. `io.ReadAll` at `:272` is the fallback, reached only for an S3-tier block with the disk cache disabled or when the local read fails.
- The disk cache is on by the zero value (`pkg/engine/config.go:138-143`, `DiskCacheDisabled`) and nothing under `deploy/` sets it, so production reads through `os.ReadFile`.
- `pkg/parquet/reader.go:23` `ReadBlock` then calls `goparquet.OpenFile(bytes.NewReader(data), int64(len(data)))`, seeks with `SeekToRow`, and reads `count` rows. **`goparquet.OpenFile` takes an `io.ReaderAt` and a size**, which `*os.File` satisfies; the byte slice is a choice, not a requirement.
- The member's read route has no bound of its own: `node/cmd/statefs-member/main.go:585-599`, `limit := queryInt(r, "limit", 1000)`, passed straight to `eng.Read`. A caller may ask for any limit.
- `types.ReadResult` already carries `HasMore` and `NextOffset` (`pkg/types/types.go:120-128`), so the paging contract has a wire shape already.

*The append path, layer by layer.*

- The chart's member ingress sets `nginx.ingress.kubernetes.io/proxy-body-size: "8m"` (`deploy/charts/statefs-group/templates/ingress.yaml:30`). Its own comment records why it is not nginx's default: "nginx's 1m default aborts a few-thousand-row wide batch mid-upload."
- The member reads the append body with `io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))` (`node/cmd/statefs-member/main.go:368`). **The body is read whole before the ticket check**, and the code says why at `:366-367`: "The MAC binds the exact body, so the body is read whole before the ticket check and decoded from the same bytes after it."
- On any read error, including the cap being hit, the member answers `400 {"error":"body read failed"}` (`:370`). There is no distinct status, no limit in the message, and it is indistinguishable from a client that dropped the connection.
- Only then does `gate.allow(...)` verify the ticket and the MAC (`:372`), and only then is the body decoded, with `400 {"error":"body must be a JSON array of records"}` on failure (`:380`).
- `"8m"` in nginx and `8<<20` in Go are the same 8,388,608 bytes. Because the two are equal, an internet caller over the limit is refused by NGINX first, with NGINX's own 413 and an HTML page: no JSON, no `code`. The member's 400 is only ever seen by an in-cluster caller or by a body that slips under the ingress bound and over the member's.
- **There is no row cap at all.** Eight million bytes of one-field records is a great many rows.
- Other member routes bound their small JSON bodies at 64 KiB and 4 KiB (`main.go:455`, `:520`, `:572`), so bounding a body is already the house habit; the append route is the one with a body worth bounding and the weakest answer.

Everything above is a record of `c7f6356a` and stays as it is, because that is what the design was decided against. One structural note for a reader following the citations into the built branch: both state handlers move out of `apiHandler` into `node/cmd/statefs-member/state_routes.go`, so `main.go:368` and `:380` become `state_routes.go`'s `appendHandler`, and `main.go:585-599` becomes its `readHandler`.

*The client, today.*

- The Go client's append switch (`client/client.go:519-575`) knows 200, 202, 307, 401 and 503. **413 is not recognised**: it falls to `default:` and becomes `fmt.Errorf("append %s: HTTP %d: %s", ...)` with the body truncated at 256 bytes. 507 would do the same.
- **503 is currently read as "leadership in motion"** (`:557`): the client waits `(attempt+1) * 300 ms`, re-resolves through the directory, and retries, up to five attempts. A 503 used for "over budget" would therefore be retried five times with a re-resolve each time: bounded, but wasted work that also hides the refusal from the caller. `Retry-After` is not read. Planned: the client reads `code` first, and a 503 with `over_memory_budget` returns at once as a typed error carrying the `Retry-After` interval, so the caller owns the retry policy; a 503 without that code keeps today's leadership handling.
- The read path's generic helper already reads a stable `code` out of an error body (`client/client.go:845-857`, for `passphrase_required`), so `code` is an existing convention in this repo rather than a new one.

**Already decided.**

- **D-M1…D-M5** (2026-09-18): caps on both read and write, one fixed set member-wide for now; refuse, never queue; an append over a cap is 413; a member-wide block-load budget with 503 and 507; reads paged, not refused.
- **D15-10 / RFC-0018 §10**: the member-side settings pull is the existing seam for per-namespace settings, so per-namespace caps have a home when they come, and do not justify a second mechanism now.
- **The body MAC**: the data-plane ticket binds the exact request body, so the body must be read before the caller is authorized. This RFC does not change that; it bounds it.

**Vocabulary.**

- **block-load budget** — the number of bytes of sealed block files a member may hold in memory at one moment because a read path had to load them whole. One number per member, shared by every namespace and caller.
- **file-backed block read** — opening parquet on an `io.ReaderAt` over the block's open file, so the member never holds a copy of the whole file.
- **refusal contract** — the fixed set of statuses and machine-readable `code`s a member answers when a request is over a cap, so a client can branch on the reason rather than on a string.

## 2. Goals and non-goals

**Goals**

- No sequence of requests from any client, however malformed or however fast, makes a member exceed its container memory limit. Checkable: the reproduction of §1 re-run against the built member shows a flat heap.
- A read of one row costs memory proportional to the row, not to the block that holds it, on the path production uses.
- Every refusal names itself: one status, one stable `code`, one human message that says what the limit is.
- A caller can always make progress. A read is paged rather than refused; an append that is too large can be split; a block that cannot be served says so in a way that does not invite a retry loop.
- The caps are operator-visible and settable without a code change.

**Non-goals**

- **Per-namespace and per-caller limits.** Deferred by the same decision that set the caps (§1). They arrive through the settings pull (RFC-0018 §10) and answer 429; §13 carries them.
- **Bounding the replication feed's batches.** The feed has the same class of gap, row-bounded batches against a byte-bounded receive, and it is [RFC-0021 §2.2](../cluster/RFC-0021-blobs-claim-check.md)'s item, not this one.
- **Byte-sized seal and compaction targets.** Blocks are cut by row count, which is why one grew to 117 MB. That is a row in an internal gap list and it becomes far less urgent once the read path stops paying for block size.
- **Row-group-granular reads of a cold S3 block.** A block with no local file still loads whole. §13.
- **CPU, connection or rate limiting.** This RFC bounds memory per request. A request rate limit is a different control on a different axis.
- **Changing what a ticket authorizes.** The MAC still binds the body; the caps sit around it.

## 3. Options considered

### Option A — cap admission only (the first plan)

Leave the read path as it is and put a member-wide budget in front of it. Before a block is loaded, add its size to a counter; if the counter would exceed the budget, refuse with 503 and `Retry-After`. Cap appends by bytes and rows, page reads, and set `GOMEMLIMIT`.

- **For:** it matches the decision of §1 directly, it bounds every byte-loading path at once including compaction and the feed if they opt in, and it needs no change to how a block is read.
- **Against:** it refuses the reads a namespace exists to serve. The incident's caller was **one** reader of **one** block; under a 512 MiB budget a 117 MB block admits four concurrent readers and refuses the fifth, and every one of those four still pays 117 MB. It also does not remove the ratchet of §1: the budget counts bytes loaded, and the ratchet is bytes **retained after the load returns**, which the budget's own accounting cannot see unless it holds the reservation far longer than the load.
- **Cost:** one counter with a lock, a size lookup before each load, refusal plumbing on three routes, and a new failure mode for legitimate readers of large namespaces.

### Option B — read the block through its file, then cap what is left (recommended)

Change `ReadBlock` to take an `io.ReaderAt` and a size, and change `readBlockData`'s local path to open the file rather than read it. `goparquet.OpenFile` already takes exactly that (`pkg/parquet/reader.go:23`), and `*os.File` satisfies it, so parquet reads the footer, seeks to the row group it needs and reads the rows, touching a few pages instead of the whole file. Whole-block loads survive only where there is no file to read: an in-memory cache hit, an S3 block with the disk cache disabled, a failed local read, the feed's `FetchBlock` (`pkg/engine/bootstrap.go:44`) and compaction (`pkg/compaction/compactor.go:447`), which ship or merge whole files by nature. The budget of Option A then guards those, which are few, bounded in number and not driven by client polling. The append caps, the read paging and the refusal contract are unchanged.

- **For:** it removes the problem on the path every client uses rather than bounding it: 10 MiB against 1,487 MiB, measured, and the GC target stays flat. It makes the budget's remaining job small enough that its refusals become rare. It also makes reads of large namespaces faster and cheaper, which the query path's own direction (an internal gap list, the seekable-S3 row) has wanted for other reasons.
- **Against:** it changes an engine interface (`types.BlockReader`) and every caller of `ReadBlock`; the disk cache must not evict a file while a read holds it open, which needs the same pin the query path already uses; and it leaves the fallbacks paying a whole block, so the budget is still needed and is now the thing nobody exercises in normal operation, which is the kind of code that rots.
- **Cost:** a focused change in `pkg/parquet` and `pkg/engine`, plus pinning; then all of Option A's work, with smaller numbers at stake.

### Option C — `GOMEMLIMIT` alone — rejected

Set the Go soft memory limit from the cgroup limit and let the collector work harder as the heap approaches it.

Rejected on the measurement: row 4 of §1 shows the heap still climbs, to 828 MiB under a 1 GiB limit, and the collector simply runs more often at the top. Nothing is refused, every read still costs a block, and a member under this treatment is alive but thrashing. It stays in the design as a **backstop** at 80% of the cgroup limit, not as the answer.

### Option D — queue requests past the budget — rejected

Hold a request that would exceed the budget until headroom appears, then serve it.

Rejected 2026-09-18: a request past the memory budget gets an error, not a wait. A queue converts a memory bound into a latency bound, hides the refusal from the caller that most needs to back off, and the waiters are themselves resident. It also makes the member's behaviour under load depend on a timeout nobody can tune from outside.

### Option E — roll a long namespace into a new one — rejected

Cap the size a namespace may reach and start a new one past it, so no block gets large.

Rejected during the incident, 2026-09-18: namespace length is not the problem, and namespaces of tens of millions of rows had already been tested. The namespace was not the unit that was too big; one block was, and a caller was asking for it once a second. It also pushes a storage problem into every client's data model.

### Comparison

| | A: cap only | B: file-backed read, then cap | C: `GOMEMLIMIT` | D: queue |
|---|---|---|---|---|
| Heap for one row of a 164 MiB block | 165 MiB per read, ratchets | ~10 MiB, flat | 165 MiB per read, ratchets to the limit | 165 MiB per read |
| Concurrent readers of a 117 MB block under 512 MiB | 4, then 503 | unbounded by the budget | until the kernel intervenes | 4, then wait |
| Refuses a misbehaving client | yes | yes | no | no, delays it |
| Legitimate large-namespace reads | may be refused | unaffected | unaffected | may hang |
| Engine interface change | none | `BlockReader.ReadBlock` | none | none |
| Honours the decisions of §1 | yes | yes | no | no |

### Prior art

- **PostgreSQL** bounds work per backend with `work_mem` and refuses or spills rather than growing without limit, and it reads heap pages through a shared buffer cache rather than loading a relation. The parallel is exact: a page-granular read plus an admission bound, not one or the other.
- **DuckDB** reads parquet through a file handle with predicate and projection pushdown, touching the row groups a query needs. statefs already relies on this for the query path and stages whole files only because the tier abstraction hands it a path; the engine's own read path never adopted the same habit.
- **Kafka** answers a produce request larger than `max.message.bytes` with a typed error the client library handles by splitting, rather than a generic failure. That is the shape of the 413 contract in §6.3.

## 4. Recommendation

**Option B.** Read a sealed block through its file wherever a local file exists, which is the production path, and keep the full cap and refusal contract around the paths that still load bytes whole. Register as D-M6 (the file-backed read) alongside D-M1…D-M5 (the caps).

D-M1 to D-M5 carry the decisions of 2026-09-18 and are not in question here. **D-M6 is a recommendation on the measurement of §1 and was not decided separately**; it is Q1 in §12. Nothing else in the design depends on the answer: if D-M6 is declined, the design is Option A and the budget's numbers matter a great deal more.

## 5. Rationale

The insight is that "a read costs a whole block" and "a member's heap climbs under a steady poll" are two different problems, and the first is not the cause of the second. §1 row 1 separates them: loading a 164 MiB file sixteen times and discarding the bytes never exceeds one block of heap. The ratchet appears only once parquet is opened over those bytes, and it appears because something in that stage keeps its buffers alive one collection longer than the caller does, which Go's proportional pacing then compounds by raising the ceiling as fast as the floor rises.

That matters for the choice because an admission bound is the right tool for the first problem and a poor one for the second. A budget counts bytes at the moment they are loaded; the ratchet is bytes that outlive the load. To bound it with a budget you would have to hold each reservation across an unknown number of collections, which is to say you would have to guess. Removing the whole-file load removes both problems at once: there is no large buffer to retain, so nothing to ratchet, and the budget's remaining job is the handful of paths that genuinely need whole files.

The caps are still wanted, and not as a consolation. They are what makes the member's behaviour **stated** rather than merely better. A cap is a number an operator can read, a client can be tested against and a review can check; "we made the read path cheaper" is none of those. They also cover what the file-backed read does not: an append is a body the member must hold whole to check its MAC, a cold S3 block with no local file is still a whole-file load, and compaction and the feed will always move whole blocks.

**Assumptions that would change the answer.** That parquet-go's file-backed path reads only the row groups it needs and does not internally buffer the whole file for a small read; the measurement says it does not, on v0.28.0, for this schema. That the disk cache can pin an open file for a read's lifetime; the query path already does exactly this. That per-namespace limits stay deferred; if one tenant's traffic must be bounded against another's, the budget's single number becomes wrong rather than incomplete.

## 6. Design

Everything in this section is **built, merged, released in v0.5.28 on 2026-09-19**. Where a diagram below still says "planned", read it as planned at the time it was drawn: it is built now.

### 6.1 Shape — C0 → C4

**C0 — in one picture.** A member is a program with a fixed amount of memory. Requests arrive and each one asks the member to hold some data while it works. Today nobody counts, so enough requests, or one expensive one repeated, use all the memory and the machine kills the program. The change is to count, to say no out loud when the next request would not fit, and, for the most common request by far, to stop needing the memory at all by reading the file on disk instead of copying it into memory first.

```mermaid
flowchart TB
  ask["a request arrives and asks the member to hold some data"]
  count["the member checks what it is already holding"]
  work["it does the work and answers"]
  refuse["it refuses now, in words the caller can act on"]
  ask --> count
  count -->|it fits| work
  count -->|it does not fit| refuse
```

Omits: everything about what the data is, who the caller is, and which requests need to hold anything at all.

**C1 — context.** Who talks to a member, and what each one can make it hold. Omits: the directory's control plane, the consoles, and every route that is not an append or a read.

```mermaid
flowchart TB
  client["a client: SDK, console poll, agent capture"]
  ingress["ingress-nginx, per group"]
  member["statefs member"]
  peer["replica members, over the feed"]
  store[("block files: local disk and S3")]
  client --> ingress --> member
  peer --- member
  member --- store
```

**C2 — containers.** The pieces a request passes through and where bytes are held. Omits: the WAL and memtable on the append path past the engine boundary, the index store, and the manifest.

```mermaid
flowchart TB
  client["client"]
  ingress["ingress-nginx<br/>proxy-body-size, planned 9m"]
  http["member HTTP layer<br/>node/cmd/statefs-member"]
  engine["engine<br/>pkg/engine"]
  parquet["parquet reader<br/>pkg/parquet"]
  cache[("disk cache and local block files")]
  s3[("S3 tier")]
  client --> ingress --> http --> engine
  engine --> parquet
  engine --> cache
  cache --> s3
  parquet -->|planned: io.ReaderAt on the open file| cache
```

**C3 — components.** Inside the member, the parts this design adds or changes. Every box tagged planned is new. Omits: cordon, durability, the CORS middleware and the index routes, none of which this design touches.

```mermaid
flowchart TB
  subgraph http["member HTTP layer"]
    body["body reader<br/>MaxBytesReader, planned: distinguish the cap from an error"]
    appendcap["append cap check [planned]<br/>bytes then rows"]
    gate["ticket gate and body MAC<br/>unchanged"]
    clamp["read clamp [planned]<br/>row cap on limit"]
    page["page byte budget [planned]<br/>stops a page at the byte bound"]
    refusal["refusal writer [planned]<br/>status, code, message, Retry-After"]
  end
  subgraph eng["engine"]
    chooser["block source chooser [planned]<br/>file-backed if a local file exists, else byte-loading"]
    budget["block-load budget [planned]<br/>one counter per member"]
    reader["block reader<br/>planned: ReaderAt in place of a byte slice"]
  end
  body --> appendcap --> gate --> refusal
  clamp --> page --> refusal
  clamp --> chooser
  chooser -->|file-backed| reader
  chooser -->|byte-loading| budget --> reader
  appendcap -.->|413| refusal
  budget -.->|503 or 507| refusal
```

**C4 — code.** The one path the decision turns on: how a block's bytes reach the parquet reader. Left is today, right is planned.

```mermaid
flowchart TB
  subgraph today["today, pkg/engine/read.go and pkg/parquet/reader.go"]
    t1["readRows :87 lists blocks"]
    t2["readBlockData :241"]
    t3["ensureLocal :250 returns a local path"]
    t4["os.ReadFile :251 loads the whole file"]
    t5["ReadBlock data, offset, limit :23"]
    t6["goparquet.OpenFile over bytes.NewReader"]
    t1 --> t2 --> t3 --> t4 --> t5 --> t6
  end
  subgraph planned["planned"]
    p1["readRows lists blocks"]
    p2["blockSource :planned chooses a source"]
    p3["os.Open on the local file, pinned in the disk cache"]
    p4["ReadBlockAt reader io.ReaderAt, size, offset, limit :planned"]
    p5["goparquet.OpenFile over the file handle"]
    p6["budget.Acquire :planned, fallbacks only"]
    p1 --> p2
    p2 -->|a local file exists| p3 --> p4 --> p5
    p2 -->|no local file| p6 --> p4
  end
```

Omits, in both: the in-memory tier, the manifest lookup, and the unsealed tail, which is served from the memtable and never loads a block.

**Sequence — an append, with every refusal named.**

```mermaid
sequenceDiagram
  participant C as client
  participant N as ingress-nginx
  participant H as member HTTP
  participant G as ticket gate
  participant E as engine
  C->>N: POST /api/v1/state/ns with a body
  N-->>C: 413 HTML, planned only above 9m, the backstop
  N->>H: forwarded body
  H->>H: read the body under MaxBytesReader, 8 MiB
  H-->>C: 413 JSON code append_too_large, planned
  H->>G: verify ticket and body MAC over the exact bytes
  G-->>C: 401 or 403, unchanged
  H->>H: decode JSON, then count rows
  H-->>C: 400 code bad_body, planned wording
  H-->>C: 413 JSON code append_too_many_rows, planned
  H->>E: Append records
  E-->>C: 200 with row_start and row_end
```

The order is fixed by the MAC: the body must be whole before the ticket can be checked, so the byte cap is the only thing that can protect the member from an unauthenticated caller, and it runs first. The row cap needs the decoded body and therefore runs after authorization, which is safe because the byte cap has already bounded what was held.

**Sequence — a read, with every refusal named.**

```mermaid
sequenceDiagram
  participant C as client
  participant H as member HTTP
  participant G as ticket gate
  participant E as engine
  participant B as block-load budget
  C->>H: GET /api/v1/state/ns with offset and limit
  H->>G: verify read ticket
  G-->>C: 401 or 403, unchanged
  H->>H: clamp limit to READ_MAX_ROWS, planned
  H->>E: Read ns, offset, clamped limit
  E->>E: choose a source per block, planned
  E->>B: acquire bytes, byte-loading sources only, planned
  B-->>C: 503 with Retry-After, code over_memory_budget, planned
  B-->>C: 507, code block_exceeds_budget, not retryable, planned
  E->>E: build rows, stop at READ_MAX_BYTES, planned
  E-->>H: records with has_more and next_offset
  H-->>C: 200, a short page is normal
```

A read is never refused for asking too much: the clamp and the byte budget turn an over-large ask into a short page. The two refusals above come from the member's own memory state, not from what the caller asked for.

### 6.2 Data and formats

**The refusal body.** Every refusal this RFC adds answers exactly two fields, which is the shape every route on this member already writes plus one (`writeCapError`, `state_routes.go`):

```json
{
  "error": "append body exceeds the 8388608-byte limit",
  "code": "append_too_large"
}
```

`code` is the stable machine-readable field and a client MUST branch on it; `error` is for a human, names the limit in words, and may be reworded at any time. A future refusal MAY add numeric `limit` and `actual` fields; none is sent today, and a client MUST NOT require them.

Nothing about another tenant, another namespace or the member's internal state appears in a refusal body. `over_memory_budget` and `block_exceeds_budget` deliberately do **not** echo the engine's own error text, which names the block and the bytes it wanted: the first is caused by other callers' traffic, so any figure in it is a reading on them (I-4), and a fixed short sentence also keeps the body small enough that a client reading a bounded prefix still finds the `code`.

**The block-load budget's accounting.** A `golang.org/x/sync/semaphore.Weighted` of `BLOCK_LOAD_BUDGET_BYTES`, one per engine, shared by every namespace and every caller, used **only** with `TryAcquire` so a load that cannot be admitted fails fast instead of parking a goroutine (`pkg/engine/budget.go`). A budget of zero or less is a nil budget: admission always succeeds with a no-op release, which is the pre-caps behaviour exactly.

The weight is the file's **real size**, never a manifest-recorded one: `os.Stat` for a block already on local disk (`readLocalBlockFile`), and `TierStorage.Size` for a direct tier read (`readBlockFromTier`). On the tier path the reservation is taken **before** the read stream is opened, so a refused load never pays for the S3 GET. A tier that cannot answer `Size` at all is a transient tier error rather than a caller-driven pattern, and that load proceeds **unbudgeted** through `io.ReadAll` (`readBlockFromTierUnbudgeted`): the budget cannot weigh what it cannot measure, and refusing over a tier hiccup would be worse than the rare unbounded read.

A byte is released when the caller is done with the loaded bytes, not when the load returns; the release func is threaded back to the caller and is idempotent (`sync.Once`).

**A stated accounting hole.** When the in-memory block tier is enabled, a load that misses it is `Put` into that cache and then releases its budget, so those bytes stay resident with nothing charged for them: the member's real block-byte residency is the budget **plus** the cache. That cache's own ceiling is a block **count** (`MemCacheMaxSize`, 100 by default), not bytes, so the sum is not a number an operator can compute from the budget alone. What keeps it safe today is that the tier is off unless `Config.MemCacheEnabled` is set, which nothing under `deploy/` sets and no member enables. Making the budget own the cache's eviction is therefore a **prerequisite** for ever enabling the hot tier on a member (§7 S9, §13).

### 6.3 Ports and contracts (normative)

**Refusal codes.** A member MUST answer each condition below with exactly this status and `code`. A client MUST branch on `code` and MUST NOT branch on `error`.

| Condition | Status | `code` | Retryable | Who answers today | Who answers planned |
|---|---|---|---|---|---|
| Append body over the byte cap, from the internet | 413 | `append_too_large` | no, split first | NGINX, HTML page, no JSON, no code | the member, JSON with a code; NGINX only above its raised bound |
| Append body over the byte cap, in-cluster | 413 | `append_too_large` | no, split first | the member, `400 {"error":"body read failed"}` | the member, JSON with a code |
| Append body decodes but has more than the row cap | 413 | `append_too_many_rows` | no, split first | nothing; there is no row cap | the member |
| Append body is not a JSON array of records | 400 | `bad_body` | no | the member, `400 {"error":"body must be a JSON array of records"}`, no code | the member, the same sentence with a code |
| `GET /api/v1/state/{ns}/rows` asks for more positions than `READ_MAX_ROWS` | 400 | `too_many_positions` | no, ask in batches | nothing; there is no cap | the member |
| A byte-loading block read would exceed the budget | 503 + `Retry-After` | `over_memory_budget` | yes, after the interval | nothing | the member |
| A client-facing read would answer an empty page that still claims `has_more` | 503 + `Retry-After` | `rows_unavailable` | yes, a bounded number of times, then surface it | nothing; the empty page was answered | the member |
| One block is larger than the whole budget | 507 | `block_exceeds_budget` | **no** | nothing | the member |
| Per-namespace or per-caller share exceeded | 429 | `over_namespace_budget` | yes | nothing | deferred, §13 |

A member MUST NOT answer 503 for a condition that will not clear with time; that is what 507 is for, and a client MUST NOT retry a 507 against the same member.

**Why `/rows` is refused where a read is clamped.** Everywhere else a row cap is a clamp: `limit` on a state read, `limit` on an index `postings` or `range` lookup, and `k` on a vector search are all lowered to `READ_MAX_ROWS` and the caller is told there is more. `positions` is different in kind. It names **specific rows the caller asked for by identity**, and the route's own contract is that a position past the head is simply missing from the answer, so silently dropping the positions past the cap would be indistinguishable from those rows not existing. It is refused whole instead. No caller breaks: both SDKs already split a positional fetch into batches of 256 before sending it (`client/index.go` `rowsPerRequest`, `clients/python/statefs_client/client.py` `ROWS_PER_REQUEST`), which is far below any plausible `READ_MAX_ROWS`.

**`rows_unavailable`: the one refusal that protects an invariant rather than memory.** I-3 forbids an empty page that claims `has_more`, and until the build there was no answer for the case where the manifest counts rows at an offset that nothing will serve: for a moment while a seal is in flight, or for good when a namespace is damaged, which the kind rig produced on 2026-09-19 after a fork truncation (`total_rows` 92,000, no row readable). A refusal is the honest answer, so `ReadWithOptions` returns `ErrRowsUnavailable` (`pkg/engine/read.go`) and the member answers `503 rows_unavailable` with `Retry-After: 1` (`state_routes.go` `writeEngineError`). **Only the client-facing entry point refuses**: `readRows` keeps its old answer for the engine's own callers, the index replay and `Profile`, which must not be made to fail by a read that is momentarily unserveable.

**Routes.** No new route. Both state handlers move into `node/cmd/statefs-member/state_routes.go` and are registered by `registerStateRoutes`, so they can be exercised against a bare mux the way the index routes already are. The index read surface takes the same `READ_MAX_ROWS` as an argument (`registerIndexRoutes(mux, eng, gate, caps.ReadMaxRows)`) and applies it as a clamp on `postings`/`range` `limit` and on a search's `k`, and as the `/rows` refusal above. Every index and state route that can surface a budget error now funnels through one `writeEngineError`, so neither budget refusal can slip out as a bare 500.

**Read paging.** A read MUST return whole rows only; a row is never split across pages. A read that has at least one row to return MUST return at least one whole row, even when that row alone exceeds `READ_MAX_BYTES`; otherwise a namespace with a row larger than the budget would page forever and no client loop would terminate. A read MUST NOT answer an empty page with `has_more` true. `next_offset` MUST be the position the caller passes to continue, and equals `total_rows` when the page is the last.

**The byte budget bounds the page as rows are taken, not as batches are requested.** `takeBounded` (`pkg/engine/read.go`) walks the records a block or the tail just answered, in order, and stops at the last one that fits under the remaining budget, always keeping the first when the page is still empty. A budget that only decided whether to ask for a *next* batch would let the first batch alone be as large as the row clamp allows, which is 4,096 rows of whatever size they happen to be and no byte budget at all. When the batch is short the outer loop's existing exit path runs, so `has_more` and `next_offset` are computed exactly as they are for any other short page.

**Under a byte budget a sealed block is decoded in batches of 256 rows** (`boundedReadBatchRows`). This follows from the line above: because trimming happens *after* decoding, one ask for the clamp's worth of rows could decode 4,096 rows of 256 KiB, about a gigabyte, in order to keep a handful. A short batch ends the block listing and the outer loop re-lists from the current position, resuming inside the same block. Batching is **cheaper, not a cost**: measured on the incident's 164 MiB block, a full paged scan takes 103 ms and 418 MiB of total allocation with 256-row batches, against 184 ms and 913 MiB unbatched. An unbounded read (`MaxBytes` 0) is unaffected and still asks for everything at once.

The byte accounting is an **estimate** over the decoded records (`estimateRecordBytes`), not a JSON encoding: key lengths, string and byte-slice lengths, 8 bytes for each number or bool, recursing into nested maps and slices. A vector column is counted as its **element count times 8**, because each element is a number in the JSON response; it was first counted as one 8-byte word for the whole `[]float32`, which the 2026-09-19 review pass corrected. The estimate undercounts quotes, colons, commas, braces, escaping and the HTTP framing, so a real response may exceed `READ_MAX_BYTES` by a margin that grows with the number of fields. It is a budget meant to bound growth, not to measure a response, and it is not a security control; the alternative, marshalling every record to weigh it, would cost more than sending it.

**Appends are all-or-nothing.** A member MUST NOT truncate a batch to fit a cap. Either every record in the body is appended or none is, and a body over a cap is refused whole. A single record larger than `APPEND_MAX_BYTES` can never be written, by any splitting; a client MUST surface that to its caller rather than retry.

**Settings and environment.** All are member-wide, read once at start and logged (`request caps in force`), and take the same shape as the existing `MAX_ROWS_PER_FILE` style knobs. The chart renders each only when an operator sets `limits.*` in `deploy/charts/statefs-group/values.yaml`, so the member's own defaults are what production runs.

| Env | Default | Meaning |
|---|---|---|
| `READ_MAX_ROWS` | 4096 | the largest `limit` a read may ask for; clamped, not refused. Also clamps index `postings`/`range` `limit` and vector-search `k`, and is the cap `/rows?positions=` refuses above |
| `READ_MAX_BYTES` | 8 MiB | the estimated response byte budget for one page |
| `APPEND_MAX_BYTES` | 8 MiB | the append body cap; unchanged in value from today's `8<<20` |
| `APPEND_MAX_ROWS` | 10000 | records in one append body |
| `BLOCK_LOAD_BUDGET_BYTES` | 25% of the cgroup memory limit; 512 MiB when none is readable | bytes of whole-loaded block files a member may hold at once |
| `GOMEMLIMIT` | derived, see below | the Go soft memory limit; a backstop, not a cap |

Three rules apply to every value above, and a reader tuning a member needs all three:

- **A value that does not parse, or is negative, is ignored**: the default applies and the member says so at Warn (`envInt64`). A unit suffix such as `8Mi` is the likely mistake, because the chart's own values speak in those. Silence would leave a member running an untuned cap with nothing in the log to say the operator's number was thrown away, and a negative `APPEND_MAX_BYTES` would make `http.MaxBytesReader` refuse every append body outright.
- **`0` disables a cap, except for `APPEND_MAX_BYTES`.** There, `0` is ignored with a Warn and the default applies. Two reasons, both structural: the append body is read whole before the caller is authorized (the MAC binds its bytes), so an unbounded body is memory any unauthenticated caller can make the member hold; and `http.MaxBytesReader` reads a literal `0` as "refuse every body", which is the opposite of what an operator writing `0` means.
- **`GOMEMLIMIT` is derived, not forced.** An operator who sets it is honoured and the member does nothing. Otherwise the member sets 80% of the container's cgroup memory limit, **unless that would land below a 64 MiB floor**, in which case nothing is set and the member warns: `GOMEMLIMIT` is a soft limit the collector chases, and setting it too low makes the runtime spend its time collecting instead of working, a worse failure than the one it backstops. The limit is read from **cgroup v2 only** (`memory.max` in the member's own resolved cgroup directory, `pkg/resources`). On a cgroup v1 host, or one where `memory.max` reads `max`, nothing is derived and nothing is capped: this **fails open**, which is right for a backstop and worth knowing before assuming a member is protected by it. `BLOCK_LOAD_BUDGET_BYTES` reads the same limit and falls back to 512 MiB, so on a v1 host the budget is still in force at that figure.

**A sibling knob outside these caps: `FEED_IDLE_EVICT`** (built). Not a request cap — it is `node.Config.FeedIdleEvict`, the replication feed's idle-stream lifetime (`replication.ServerOptions.IdleEvict`, `replication/server.go`), wired from the environment in the same `node/cmd/statefs-member/main.go` this section documents. Default `node.DefaultFeedIdleEvict` = 5 minutes; `off`, `0`, or any non-positive duration never evicts, so a replica's `Subscribe` stream lives for the member's whole life as it did before the knob was wired; anything else parses as a Go duration. It follows this section's first rule exactly as its neighbours do: an unparseable value **warns once**, naming the rejected value and the default that replaced it, and the member comes up on the default rather than refusing to start — the same reasoning recorded for `WRITE_BUDGET_BYTES` in D-M8 (a member should serve traffic on a corrected number rather than fail to start over a typo in a knob most operators will never tune). The effect is observable without reading logs: `GET /status` carries `feed_streams`, the count of `Subscribe` streams the member is serving right now, which falls back towards zero as quiet namespaces are evicted. The engine-side half is `INDEX_IDLE_CLOSE`, below.

**A second sibling: `INDEX_IDLE_CLOSE`** (built; RFC-0018 §12, D15-12). Also not a request cap — it is `engine.Config.IndexIdleClose`, the engine's own idle-close janitor for a namespace's index store (`pkg/engine/index.go`), wired from the environment in the same `main.go`. Default `engine.DefaultIndexIdleClose` = 10 minutes; `off`, `0`, or any non-positive duration disables the janitor, so an index store stays open for the member's whole life as it did before this landed; anything else parses as a Go duration. It follows the same rule as its neighbours: an unparseable value **warns once**, naming the rejected value and the default, and the member comes up on the default. Observable the same way: `GET /status` carries `index_stores_open` (how many namespaces have an open index store right now — falls towards the namespaces actually in use as the TTL passes) and `index_idle_closes` (a running count of how many the janitor has closed). The janitor never fails an in-flight append and never wrong-answers an in-flight lookup; the mechanism is `openIndex.useLock` and `Engine.IndexOf`'s `release` return. This is the engine half of the idle-unload work that `FEED_IDLE_EVICT` above left open. The namespace handle itself (memtable, WAL descriptor, replication floor) is still not unloaded, and is not expected to be; the internal gap list's Operability row records why.

### 6.4 State and concurrency

The budget is a non-blocking weighted semaphore (`semaphore.Weighted`, `TryAcquire`, never `Acquire`), taken and released around a byte-loading read. Acquire never blocks: it succeeds or it refuses, which is D-M2 and is what keeps it from becoming a queue in disguise. The two refusals are distinct errors, not one with a flag: `ErrBlockExceedsBudget` when the block's own size exceeds the whole budget, decided before the semaphore is touched, and `ErrOverMemoryBudget` when `TryAcquire` fails against the bytes other loads hold.

The reservation is taken once the size is known and, on the local path, after `os.Stat`; on the tier path it is taken **before** the read stream opens, so a refusal costs no S3 GET. It is released when the caller is done with the bytes, through an idempotent release func the caller holds, rather than when the load returns. A budget refusal on the local path is returned immediately rather than falling through to a direct tier read: retrying through the tier would repeat the same refusal, and on an S3 block it would spend a round trip first.

The file-backed read holds an open file descriptor for the read's lifetime and MUST pin the disk cache entry for the same interval, exactly as `MaterializeLocal` already pins blocks for a query (an internal gap list, the disk-cache eviction row). The existing all-pinned condition applies unchanged and is already a known gap; this design adds readers to it, which §8 records.

## 7. Invariants and failure modes

**Invariants**

- **I-1** No sequence of client requests makes a member's heap exceed its container memory limit. The kernel never has to intervene.
- **I-2** A refusal is never silent data loss. An append is all-or-nothing; a member never writes part of a refused batch.
- **I-3** A read that has rows always makes progress: at least one whole row per page, `next_offset` strictly greater than the offset asked for.
- **I-4** A refusal discloses nothing about other tenants, other namespaces, or the member's load beyond the fact of the refusal.
- **I-5** The body MAC still covers the exact bytes appended. The caps bound the body; they never change what is authorized.
- **I-6** A 503 is always retryable and a 507 never is. A client that honours this cannot build a retry loop against a permanent condition.

**Scenarios**

- **S1 — the incident, re-run.** A console polls `?offset=0&limit=1` once a second against a namespace whose block is 117 MB. On the branch: the block has a local file, so the read is file-backed, no budget is taken, and the member holds a few pages per read. The heap is flat. **I-1** holds by removing the allocation rather than by refusing anything, and the caller is not refused at all, which is right: it was never misbehaving.
- **S2 — the same, on the fallback path.** The same poll against an S3-tier block on a member whose disk cache is disabled. Each read loads 117,507,430 bytes. Under a 512 MiB budget, four concurrent loads fit and the fifth is refused 503 with `Retry-After`. A serial poll is never refused, and the ratchet of §1 still applies to it, which is why `GOMEMLIMIT` at 80% is the backstop and why §13 keeps row-group-granular S3 reads on the list. **I-1** holds by the budget plus the backstop.
- **S3 — a block larger than the whole budget.** A namespace has a 700 MB block and the budget is 512 MiB, on the fallback path. Every read of that block is 507 `block_exceeds_budget`. This is a namespace that cannot be read on that path until the block is split or the budget raised, and the answer says so rather than inviting retries. **I-6** holds. This is the scenario that makes the byte-sized merge target (an internal gap list) worth doing even after D-M6.
- **S4 — an agent capture sends a 40 MB row.** The body is over `APPEND_MAX_BYTES`. The member reads at most 8 MiB and refuses 413 `append_too_large`. The client cannot split it, because one record exceeds the cap, and must stub or truncate the content itself, **I-2** holds: nothing partial is written.
- **S5 — an unauthenticated caller floods large bodies.** Each request makes the member buffer up to `APPEND_MAX_BYTES` before the ticket is checked, because the MAC binds the body. The cap is therefore also the bound on what an unauthenticated caller can make a member hold per request: 8 MiB. Concurrency multiplies it, and nothing in this RFC bounds the number of concurrent requests; that is a rate and connection limit, a non-goal here, and the honest statement is that `APPEND_MAX_BYTES` times the server's concurrency is the exposure. **I-5** holds; **I-1** holds only together with the connection limits the ingress and the Go server already impose.
- **S6 — a read asks for ten million rows.** The clamp makes it 4,096, the byte budget may make it fewer, and the answer carries `has_more` and `next_offset`. Nothing is refused. **I-3** holds.
- **S7 — the disk cache evicts under a file-backed read.** A read holds an open file; eviction would unlink it. An S3-tier block's local copy is pinned for the read's whole duration, the same protection `MaterializeLocal` already uses, and the pin is taken *before* `ensureLocal` runs so there is no window between the path being resolved and the file being opened. Past `os.Open` the read relies on an ordinary POSIX guarantee instead: an unlink does not invalidate an already-open descriptor, so the inode stays reachable through that fd. That guarantee also covers a LOCAL-tier block, which is never in the disk cache but whose file the compactor can replace while a read holds it open. If every entry is pinned the cache stops evicting and logs the all-pinned condition, which is the pre-existing gap, now reachable from the read path as well.
- **S8 — a read's page would be empty and still claim there is more.** The manifest counts rows at the offset asked for but nothing serves them: a seal in flight, or a damaged namespace, which the kind rig produced on 2026-09-19 after a fork truncation (`total_rows` 92,000, no row readable). Answering the empty page would break **I-3**, so the client-facing read refuses instead: `503 rows_unavailable` with `Retry-After: 1`. A client retries a bounded number of times and then surfaces it, which is right for both causes: the transient one clears, and the permanent one is a namespace an operator must look at rather than a loop a client should hide. The engine's own callers keep the old answer, so an index replay is not failed by a transient read. **I-3** holds by refusing rather than by lying.
- **S9 — the in-memory block tier is enabled on a member.** A budgeted load is `Put` into that cache and its budget released, so the bytes stay resident uncharged, and the cache's own ceiling is a block count (100) rather than bytes. The member's real residency becomes the budget plus up to a hundred blocks of unknown size, and **I-1 no longer holds**. Nothing sets `Config.MemCacheEnabled` today and no member enables it, so this is a latent failure mode rather than a live one; making the budget own the cache's eviction is a prerequisite for turning the tier on, recorded in §13. The code states this hole at `loadBlockData` rather than hiding it.

## 8. Cross-cutting considerations

- **Durability and recovery:** nothing changes. No cap touches the WAL, the seal path or recovery. A refused append is a write that never happened, and I-2 makes that unambiguous; an accepted append is durable exactly as today. Crash recovery cost is unchanged.
- **Replication and consistency:** nothing changes on the feed. The feed's `FetchBlock` reads whole block files through `ReadBlockFile` (`pkg/engine/bootstrap.go`), which calls the engine's deliberately **unbudgeted** loader, as compaction's own reader does. It is left out because refusing a replica's bootstrap fetch trades a memory bound for a convergence delay, which needs its own decision (Q4). The replication feed port is not authenticated; isolate it on a trusted network (see [SECURITY.md](../../../SECURITY.md)). Q4 stays open. Replica reads, when P9 brings them, inherit the read path and therefore the caps.
- **Compatibility:** the wire change is additive: new statuses on existing routes and a new `code` field in error bodies that already carried `error`. An old client sees 413 or 507 as an unrecognised status and reports a generic error, which is what it does today for anything outside its switch (`client/client.go:573`); it will not misbehave, it will merely be unhelpful. A new client against an old member sees a 400 where it expects a 413 and must keep the old path until every member is upgraded. Rolling upgrade is safe in both orders, because no member reads another member's refusals. Raising the ingress to `9m` must land **before or with** the member change, or a body between the two bounds is refused by NGINX with HTML rather than by the member with JSON. `BlockReader.ReadBlock`'s signature change is internal to this repo.
- **Security and tenancy:** this closes SR-25. It adds no credential and no trust boundary. It makes an existing boundary honest: an unauthenticated caller's reach is now a stated number (S5) rather than an unstated one. The refusal bodies are written to disclose nothing (I-4); in particular `over_memory_budget` is a cross-tenant signal by nature, since one tenant's reads can cause another's refusal, and that is the accepted cost of one member-wide budget, which §13's per-namespace share is the answer to.
- **Operability:** every refusal is countable by `code`, and the budget's high-water mark is the number an operator needs before a member is in trouble. The member's resource block (RFC-0020) already carries `memory_used_ratio`, so a refusal count beside it completes the picture. The operator action on a rising `over_memory_budget` count is to raise `BLOCK_LOAD_BUDGET_BYTES` and the container limit together, or to find the block that keeps being loaded. A rising `block_exceeds_budget` count means one namespace has a block nothing can serve, which is an escalation, not a tuning knob. Nothing here alerts by itself; alerting on member memory and restarts is its own open item.
- **Performance and resources:** the file-backed read is faster as well as smaller, since it reads a few pages instead of a whole file; §9 carries the numbers from the branch. The append caps cost one length check and one slice length. The budget costs one `TryAcquire` per byte-loading read, which is a path that becomes rare. The decode batching of §6.3 is also a saving rather than a cost: 103 ms and 418 MiB against 184 ms and 913 MiB for a full paged scan of the 164 MiB block.

## 9. Test plan

These are on `main` and in v0.5.28, and pass.

- **The acceptance oracle for D-M6:** `pkg/engine/file_backed_read_test.go` `TestSealedBlockOneRowReadDoesNotLoadWholeFile`. It builds one sealed block of a few tens of megabytes from unique-per-row payloads (dictionary encoding would otherwise collapse a repeated value and defeat the fixture), reads one row from it twelve times, and asserts the bytes allocated per read stay under an **absolute 2 MiB ceiling**. The ceiling is absolute rather than a fraction of the block on purpose: a fraction would slacken every time the fixture grew, and would still pass a half-regression that read one whole row group instead of one whole file. The test also refuses to run if the fixture is smaller than the ceiling, so it can never pass vacuously.
- **Equivalence of the two read forms:** `pkg/parquet/readat_equivalence_test.go`, `TestReadBlockAtMatchesReadBlockAcrossRowGroups`, `TestReadBlockAtSchemaMatchesReadSchema`, `TestReadBlockAtRecordsOwnTheirBytes`. These assert against the **source records**, not against the byte path's answers, because `ReadBlock` is now `ReadBlockAt` over a `bytes.Reader`: comparing path to path would cancel a seek bug that both forms shared.
- **Paging and the decode batching:** `pkg/engine/read_paging_test.go` — `TestReadMaxBytesPagesSealedBlocksAndTailExactlyOnce`, `TestReadMaxBytesReturnsOneOversizedRowFromASealedBlock` (I-3's oversized-row rule), `TestReadMaxBytesZeroIsUnbounded`, and `TestReadMaxBytesDecodesABlockInBatches`, which pins §6.3's 256-row rule.
- **The budget:** `pkg/engine/budget_test.go` — disabled is unbounded, a block over the whole budget refuses, concurrent loads refuse and release, and the two `ReadWithOptions` paging cases.
- **The routes and their codes:** `node/cmd/statefs-member/state_routes_test.go` — the clamp above the cap, `limit=0` keeping the `total_rows` contract, 413 on rows and on bytes, 507 and 503 with their codes, `bad_body` carrying a code, and `/rows` over the position cap carrying `too_many_positions`.
- **The client:** `client/overbudget_test.go` — `TestAppenderOverBudget503DoesNotRetryOrResolve` and `TestAppenderPlainServiceUnavailableStillRetriesAndResolves`, the pair that keeps a budget refusal and a leadership move apart.

**Acceptance numbers on the branch**, for the incident's 164 MiB block:

| Measure | before | after |
|---|---|---|
| in-process: allocation per one-row read | 165.3 MiB | **0.7 MiB** |
| in-process: peak heap under the paced poll | 1,490 MiB | **10 MiB** |
| in-process: peak heap, 8 concurrent readers | about 9 to 10 GiB | **24 MiB** |
| kind, 1 GiB members, one poll a second | at the limit within 5 s; four pollers OOM-kill the member | **14 to 22 MB held** |

The kind regression set before the merge was 95 of 95 oracles (identity 36, index 13, verify 10, app-namespaces 12, act_as 11, settings-pull 5, resources 8), and `main`'s tree at the merge was byte-identical to the integration branch that was drilled.

**Judged, not verified**, stated so the numbers above are not over-trusted:

- A value aliasing one of parquet-go's **pooled page buffers** cannot be seen by a black-box test. Those buffers are neither the file nor the byte slice, and no test can disturb them on demand; the mutation check confirms it, since replacing the vector conversion with an unsafe view still passes. What closes the hole is reading the two conversions (`VectorFromBytes` copies into a fresh `[]float32`; goparquet's `Value.String()` is a copy, `value.go:778` in v0.28.0), and a change to either is what a reviewer must look at.
- The **fd-survives-unlink** guarantee that S7 rests on is relied on, not unit-tested. The kind drill is where it gets exercised against a real compactor and a real eviction, and that drill is in progress.

- **Drills:** kind verification is **in progress**. A large-block namespace polled while the member's `memory_used_ratio` is watched from the directory's telemetry, then each refusal driven against a real member behind a real ingress, which is the only place the NGINX-versus-member question of §6.3 can be answered, and the fd-survives-unlink case above.
- **Gate:** none; this is not a phase exit. It closes SR-25 in the security ledger once merged and released, and the next security review re-verifies that closure.

## 10. Delivery

This was the recommended order and it is what was built. All eight steps are done, merged as commit `473b562b` and released in v0.5.28 on 2026-09-19.

1. `ReadBlockAt` on an `io.ReaderAt` beside today's `ReadBlock`, with the heap oracle. Nothing calls it yet.
2. `readBlockData` chooses the file-backed source when a local file exists, pinning the disk-cache entry; the byte-loading paths stay as they are. The heap oracle goes green. (D-M6.)
3. The refusal writer and the `code` table, with `bad_body` as the first user, so the shape lands before anything depends on it.
4. The append byte and row caps and their 413s. (D-M3.)
5. The read clamp and the page byte budget. (D-M5.)
6. The block-load budget over the remaining byte-loading paths, with 503 and 507. (D-M2, D-M4.)
7. `GOMEMLIMIT` at 80% of the cgroup limit, set by the member itself at start (`debug.SetMemoryLimit`, so every deployment gets it, not only the chart's), and the ingress raised to `9m` in the chart.
8. The kind drill, and the incident's poll re-run against a built member. Done: it found two further defects that are now Open work items of their own, the feed's row-bounded batches (SR-7, fixed in the change) and the write path's memory with large rows (Q8).

## 11. Consequences

Written for the recommended option, as the drawbacks that come with it.

- Requests that succeed today will be refused. An 8 MiB append has always been refused; a 9 MiB one now says so clearly, and a batch of 20,000 small rows that fits in 8 MiB is refused for the first time by `APPEND_MAX_ROWS`.
- **One user-visible behaviour change in the tooling:** `statefs load --batch N` with `N` above 10,000 is now refused with a 413. The flag's default is 1,000 (`cli/internal/verbs/load.go`), so an ordinary load is unaffected; an operator who raised it is not.
- **A clamped top-k is not a page.** `READ_MAX_ROWS` clamps a vector search's `k` and an index `postings`/`range` `limit` the same way it clamps a read's `limit`. For a read that is a page and the caller is told there is more. For a top-k it is a silent change to the result set: a caller asking for the 10,000 nearest gets 4,096 and nothing in the answer says so. Flagged as Q7 rather than settled here.
- Every refusal becomes a contract. Once a client branches on `append_too_large`, the code and the status cannot change without a client release, and the §6.3 table becomes a compatibility surface.
- The member's behaviour now depends on a memory reading. `BLOCK_LOAD_BUDGET_BYTES` derived from the cgroup limit means a member moved to a different node size behaves differently, which is intended but is one more thing that varies between rigs. A rig with no readable cgroup limit gets 512 MiB, which on a laptop is a different ratio entirely.
- One member-wide budget means one tenant's reads can refuse another's. That is accepted until the per-namespace share arrives.
- The budget becomes code that normal operation never exercises, because D-M6 removes its common caller. It needs its own tests precisely for that reason.
- The file-backed read adds readers to the disk cache's pinned set, so the pre-existing all-pinned condition becomes reachable from more places.
- statefs gains a stated memory contract it did not have. That is the point, and it is also a promise: a future change that reintroduces an unbounded allocation is now a regression against a written invariant rather than an oversight.

## 12. Open questions

- **Q1.** D-M6, the file-backed block read, was a call on the measurement rather than a separate decision. It is now **released in v0.5.28**, measured on kind (14 to 22 MB held where the old images were OOM-killed), so the question is no longer whether to build it but whether to confirm the call. **Recommendation:** record it as decided. The change is local, `goparquet.OpenFile` already took the `io.ReaderAt` it needed, and every release since v0.5.28 carries it.
- **Q2.** `BLOCK_LOAD_BUDGET_BYTES` defaults to 25% of the cgroup limit: 512 MiB on a 2 GiB member, against `GOMEMLIMIT` at 1.6 GiB and a hard limit of 2 GiB. Is a quarter the right share? **Recommendation:** start there and watch the refusal count. It leaves room for the memtable, the index store and the request working set, and after D-M6 it is exercised rarely enough that a conservative number costs little.
- **Q3.** `APPEND_MAX_ROWS` at 10,000 is a number with no measurement behind it. Should it instead be derived, for example rows such that the decoded records are bounded rather than counted? **Recommendation:** keep the plain count for now. It is the number a client can reason about when it splits, and a derived bound is one a client cannot predict.
- **Q4.** Should the feed's `FetchBlock` and compaction acquire from the same budget? **Recommendation:** not in this RFC. Refusing a replica's bootstrap fetch trades a memory bound for a convergence delay, and refusing compaction lets small blocks accumulate; both need a decision of their own, and both are internal callers whose concurrency the member controls.
- **Q5.** Raising the ingress to `9m` makes the member the one that answers. Should the ingress instead be raised far higher, so it never answers, or removed as a bound? **Recommendation:** `9m`. It keeps a backstop against a caller streaming an unbounded body, while leaving the normal over-limit case to the member's JSON.
- **Q6.** Should a 503 `over_memory_budget` carry a hint of how long to wait beyond `Retry-After`, such as the position in line? **Recommendation:** no. There is no line, by D-M2, and a hint would disclose other tenants' load (I-4).
- **Q7 (new, 2026-09-19, from the build).** `READ_MAX_ROWS` clamps a vector search's `k` and an index lookup's `limit`, not only a read's `limit`. On a read the clamp is a page and `has_more` says so; on a top-k it silently changes the result set, and a caller asking for the 10,000 nearest receives 4,096 with nothing in the answer to say it was narrowed. Three ways out: leave it (simple, silently wrong for a caller that needed 10,000), give `k` its own larger cap, or answer a `truncated: true` field beside the hits. **Recommendation:** the third, because a top-k's contract is the set, not the page, and the caller can then decide. Not settled; it needs a decision.
- **Q8 (new, 2026-09-19, from the kind drill).** **Nothing in this RFC bounds the write path.** 82 MiB of 250 KiB rows holds 883 MiB of heap at the peak, about 10.7 times the input, and on the kind rig 84 MB of such rows took both members of a group to their 1 GiB limit and both were OOM-killed, after which the failover promoted the replica that was behind and 40 of 1,000 acknowledged rows were lost. Every one of those appends was under `APPEND_MAX_BYTES` and `APPEND_MAX_ROWS`: the cost is the Parquet writer's page buffers at seal time, not the request. **SR-25 therefore stays Open** past v0.5.28. The shape of an answer is the counterpart of D-M4: bound resident unsealed bytes plus in-flight seal memory, refuse an append over it with `503 over_memory_budget` rather than accept what cannot be sealed, size row groups and page buffers by bytes rather than by the 5,000-row default, and bound concurrent seals. It needs a design, an amendment to this RFC, and a decision, because it means refusing writes. Tracked in an internal gap list (the 2026-09-19 write-path row).

## 13. Future work

- **Per-namespace and per-caller shares, answering 429.** Carried by the settings pull, [RFC-0018 §10](../cluster/RFC-0018-index-read-surface-and-query-path.md). Revisit when one tenant's reads are observed refusing another's, which the `over_memory_budget` count by namespace will show.
- **Row-group-granular reads of a cold S3 block.** The one path that still loads a whole file for a small read once D-M6 lands. Tracked in an internal gap list, the seekable-S3 row; revisit with the FUSE or custom-filesystem work the query path already wants.
- **Byte-sized seal and merge targets.** Tracked in an internal gap list; revisit when a 507 `block_exceeds_budget` is answered in production, which is the trigger that makes it urgent rather than tidy.
- **The feed's byte-bounded batches**, [RFC-0021 §2.2](../cluster/RFC-0021-blobs-claim-check.md): the same class of gap on the replication path, still unreproduced.
- **A connection and request-rate bound**, which is what S5's exposure ultimately wants and what no cap in this RFC provides.
- **The budget owning the in-memory block tier's eviction**, which S9 makes a **prerequisite** for ever setting `Config.MemCacheEnabled` on a member: until it exists, that cache holds block bytes the budget has already released and bounds itself by a block count rather than by bytes. Revisit when anyone proposes turning the hot tier on.

## Amendment: Write path (2026-09-19)

**Status: merged as commit `e9088261`, released in v0.5.30 on 2026-09-20.** This amendment answers Q8: nothing in the sections above bounds the write path, and 82 MiB of ~250 KiB rows was measured to hold 883 MiB of Go heap at seal time on `main` (an internal gap list, 2026-09-19). SR-25 is Closed by this PR.

### The defect, confirmed again on this branch's starting point

`main` at the branch point: 336 rows of ~250 KiB (82 MiB total, appended in batches of 28) peaked at **883.3, 917.5 and 943.4 MiB** of `HeapInuse` sealing them across three runs of a local harness (the earlier kind drill's number of 883 MiB sits at the bottom of that range — the same phenomenon, a different run). A heap profile forced at 636.4 MiB of `HeapInuse` during that run (below its own peak, so an undercount) attributes 83.9 MB of 229.5 MB live to parquet-go's page-buffer pool for the one giant row group, reached from `ConcurrentRowGroupWriter.WriteRows` via `ColumnWriter.writeDataPage`, and a further 50.0 MB to per-page min/max bounds retained by `byteArrayColumnIndexer.IndexPage` — 58% of live between them, next to 87.7 MB for the rows themselves. The cause: `sealSegmentToBlock` (`pkg/engine/wal_view.go`, pre-amendment) called `e.writer.WriteBlock(records)` (`pkg/parquet/writer.go`), which builds the WHOLE frozen segment as **one row group** in a `bytes.Buffer`, never flushed until `Close`. A segment already rotates by bytes (`SegmentMaxBytes` 64 MiB, `MemtableMaxBytes` 128 MiB — `pkg/engine/config.go`; `shouldRotate`, `pkg/engine/wal_engine.go`) — an earlier internal record said sealing had no byte trigger at all, which is corrected below; the trigger existed, the SEAL's cost at that trigger did not scale with anything but the segment's total bytes.

### D-M7 — a seal costs about one row group, not the whole segment

**The decision on the flush trigger** (raised by compaction's identical mechanism): flush on bytes or on row count, whichever is reached first, and never cut a row. Implemented exactly that: a flush happens only **between** rows — a single row larger than the byte target still goes out whole, as its own row group, never truncated — and the trigger is whichever of (bytes since the last flush) or (rows since the last flush) is reached first.

**Where it lives.** The record→parquet-row mapping is now ONE implementation, not two: `buildSchema`, `columnTypesForFields`, `rowFromRecord`, and `vectorMetadataOption` (all `pkg/parquet/writer.go`) are shared by `Writer.WriteBlock` (unchanged: one row group, whole in memory — still what `append.go`'s non-WAL path, `materialize.go`, and any other small-batch caller use) and by `StreamingWriter` (`pkg/parquet/streaming_writer.go`), which gained a byte-aware flush trigger: `WithMaxRowGroupBytes` (`streaming_writer.go:56`), consulted in `WriteRecords` alongside the existing row-count trigger (`rowGroupSize`, default 5,000, unchanged). The estimator, `estimateRowBytes` (`pkg/parquet/streaming_writer.go`), sums key-name lengths plus each value's size, RECURSING into `map[string]any` and `[]any` and handling `[]byte`/`[]float32`/`[]float64` explicitly, with 8 bytes standing in for any scalar. The recursion is load-bearing, not thoroughness: the member's append route decodes a body with `json.Unmarshal` into `types.Record` (`map[string]any`), so a nested JSON object arrives as a `map[string]any` and `segment.snapshotRecords` hands it to the encoder untouched. The first cut of this function charged such a value a flat 8 bytes, which made the byte trigger silently never fire for exactly the payload shape this amendment exists to bound — measured, 60 records of a 200 KB nested map sealed as ONE row group, while the same data as a pre-serialized string column sealed as ten. `TestStreamingWriterByteTriggerSeesNestedValues` (`pkg/parquet/streaming_writer_test.go`) is the regression guard, and it fails against the flat-8 version. The estimate need not be exact — it is never what gets written, only WHEN a flush happens — but it must not be blind to a shape.

The seal path (`pkg/engine/wal_view.go`): `sealSegmentToBlock` now calls `streamSealBlock` (`wal_view.go:356`), which pipes `parquet.NewStreamingWriter` (with `WithMaxRowGroupBytes(e.sealRowGroupBytes())`) through an `io.Pipe` into `e.local.Write` — the same pipe-into-tier-Write shape `pkg/compaction/compactor.go`'s `streamMerge` already used, reused rather than forked. `Config.SealRowGroupBytes` (default `defaultSealRowGroupBytes`, 8 MiB, `wal_view.go:320`) is the byte target; 0 takes the default, not "unbounded" — sealing a whole segment as one row group is the defect this exists to fix, so unlike `BlockLoadBudgetBytes` there is no "off" setting. The exact bytes written are read back from `local.Write`'s own return value (an `io.Copy` count), which is what `addSealedBlock` meters — `WriteBlock`'s old `len(data)` on a whole in-memory buffer no longer applies, because there is no such buffer.

**One segment still becomes exactly one block.** Row groups are chunks INSIDE the parquet file, not extra blocks: the manifest still gets one `InsertBlock` call per sealed segment, at the same row range, same as before. Compaction — which merges many blocks into fewer, larger ones — is untouched in its own row-count logic (`MaxRowsPerFile`, see below); it already streamed through `StreamingWriter` and now also gets the byte-aware flush trigger (`Config.RowGroupMaxBytes`, `pkg/compaction/compactor.go`, default 8 MiB — same constant value as the seal path's default, independently named `defaultRowGroupMaxBytes`).

**The cache decision.** The old `sealSegmentToBlock` did `e.cache.Put(path, data)` after writing — impossible now without holding the whole encoded block again, which would defeat the fix. Checked what depends on it: `e.cache` is the in-memory block LRU, non-nil only when `Config.MemCacheEnabled` is set — nothing under `deploy/` sets it and no `statefs-member` enables it (`loadBlockData`'s own doc comment, `pkg/engine/read.go`, already stated this). Even when enabled, the PRIMARY read path for a LOCAL-tier block is file-backed (`readBlockFileRecords`/`ReadBlockAt`, D-M6) and never consults `e.cache` at all; the cache is only reached by the byte-loading FALLBACK path (`readBlockData`), which for a LOCAL block is hit only when the file-backed path cannot open it. One correction to the shape of that claim: `e.cache` is also read by the COMPACTOR (`pkg/compaction/compactor.go`'s `readBlockData` — the engine passes it the same LRU instance) and by `ReadBlockFile`, which `replication`'s `FetchBlock` uses, so with the hot tier on the seal-time warm served those too, not only the local read path. All become cold-first-read. So: dropping the seal-time `cache.Put` is a designed behavior change, not an oversight — a freshly sealed block, on a member with the hot tier turned on (which no member enables today), is simply cold on its first read instead of pre-warmed, and warms itself on that first read via `loadBlockData`'s own `cache.Put` (`read.go`) exactly as any other cache miss does.

**Multi-row-group reads, proved.** `pkg/parquet/reader.go`'s `ReadBlockAt` opens the file with `goparquet.OpenFile` and reads through `goparquet.NewReader(file)` with `SeekToRow`/`ReadRows` — a reader that already spans row groups transparently; `pkg/parquet/readat_equivalence_test.go`'s existing `TestReadBlockAtMatchesReadBlockAcrossRowGroups` already proved this for a 12,001-row streaming-writer block (row-count triggered). New tests for the byte trigger specifically: `pkg/parquet/streaming_writer_test.go`'s `TestStreamingWriterFlushesOnlyBetweenRows` seals mixed-size rows — several small, one far bigger than the byte target — through several row groups and reads every row back whole, in order, byte-identical, pinning the decision above; `TestStreamingWriterVectorColumnRoundTrip` proves a vector column round-trips through `StreamingWriter` (see the finding below for why this needed proving).

**A live bug found and fixed along the way, not introduced by this branch.** Sharing the row-mapping code surfaced that `StreamingWriter`, before this branch, had **no vector encoding at all** — `pkg/parquet/readat_equivalence_test.go`'s pre-amendment `writeStreamingBlock` comment said so explicitly ("The streaming writer has no vector encoding, so these rows carry none", line 95 pre-fix). `pkg/compaction/compactor.go`'s `streamMerge` is `StreamingWriter`'s only production caller — **compacting a namespace with a vector column silently corrupted it**: the vector byte-array column got no `VectorColumnsKey` metadata, so a read after compaction returned the column's JSON-array-of-floats TEXT, not a `[]float32`. Reproduced against the original code (renamed copy, not committed, deleted after verification): writing `{"embedding": []float32{0.25,-1,3}}` through the original `StreamingWriter` and reading it back answered the STRING `"[0.25,-1,3]"`, not the vector. Fixed as a side effect of sharing `buildSchema`/`columnTypesForFields`/`rowFromRecord` between `WriteBlock` and `StreamingWriter`; `TestStreamingWriterVectorColumnRoundTrip` (`pkg/parquet/streaming_writer_test.go`) is the regression guard. **Still to do before merge:** `readat_equivalence_test.go` is NOT touched on this branch — its `writeStreamingBlock` comment and its `expectedRecords` helper (which still deletes `"vec"` for streaming-written blocks) continue to encode the old no-vector behaviour as expected, so the equivalence matrix does not yet cover the fix.

**Measured.** Every number below was produced on one machine in one review pass (macOS, `go test` in `pkg/engine`/`pkg/parquet`, scratch harness not committed). "main" means `origin/main` at `e6270a81` in a separate worktree, the same harness copied in. Where a range is given it is the spread of repeated runs of the same measurement; where a single number is given only one run was taken, and that is said so. Nothing here is extrapolated.

**Why a sealed block was 3x its payload, and what that cost.** The first thing the measurement turned up was not a heap number: a block holding 68.4 MiB of payload was **205.6 MiB on disk on main**, and no compression is in play to explain it. Attributed with parquet-go's own inspection APIs: goparquet's per-data-page header statistics carry the page's min AND max value, each written twice (`Statistics.Min`/`Max`, the deprecated pair, plus `Statistics.MinValue`/`MaxValue` — its `makePageStatistics`), and at the 256 KiB default page size a page of 250 KiB values holds about two of them, so the statistics come to about twice the data. The same bytes are also RETAINED in memory while a row group is open: `byteArrayColumnIndexer.IndexPage` appends the full, untruncated min and max per page and only truncates when the column index is emitted. So one knob was both the disk cost and part of the heap cost.

`writerOptions` (`pkg/parquet/writer.go`) — the single goparquet configuration both writers now go through — sets `DataPageStatistics(false)`. Measured, 280 records of 250 KiB (68.4 MiB of payload), round-tripped byte-identical in every case:

| writer configuration | bytes | ratio to payload | row groups |
|---|---|---|---|
| one row group, page statistics on (main's configuration) | 215,581,590 | 3.008x | 1 |
| 8 MiB row groups, page statistics on | 223,776,395 | 3.122x | 9 |
| one row group, page statistics **off** | 72,219,108 | 1.008x | 1 |
| 8 MiB row groups, page statistics **off** (this branch) | 76,317,482 | 1.065x | 9 |

Narrow rows are unaffected: 20,000 x 200 B measured 4,178,951 bytes with statistics and 4,165,067 without, a 0.3% difference. Null handling is untouched: statefs writes v2 data pages, whose `NumNulls` is its own header field rather than a statistics field. Blocks written before this change keep their statistics and read back exactly as they always did.

> **Superseded in part, 2026-09-19 (D-M11).** This paragraph originally also promised that "what an outside reader uses for pruning is untouched — the per-page `ColumnIndex` is still written … and per-column-chunk statistics still carry a full min and max". That was true of D-M9 and is no longer true after D-M11, which had to go further: turning the page statistics OFF stops them being WRITTEN but not RETAINED, and the retention is what the rig's OOM was made of. See [D-M11](#d-m11--the-write-path-was-retaining-every-pages-bounds-until-close) for the mechanism, the measurement, and exactly what a BYTE_ARRAY column's readers lose (row-group min/max; numeric columns keep theirs). `TestBlockSizeIsCloseToPayload` and `TestNullsAndVectorsSurvivePageStatisticsOff` (`pkg/parquet/block_size_test.go`) pin both halves; the size test fails at ~3.05x against the old configuration.

**1. Full scale, 336 rows of ~250 KiB (82.0 MiB), appends of 28.** The run seals one block covering 280 of those rows (68.4 MiB of payload); the remaining 56 stay unsealed. Peak `HeapInuse` is sampled every 2 ms across the append + seal.

| | main (3 runs) | branch (4 runs) |
|---|---|---|
| peak `HeapInuse` | **883.3 / 917.5 / 943.4 MiB** (10.8x–11.5x the 82 MiB) | **212.7 / 224.6 / 224.8 / 232.8 MiB** (2.6x–2.8x) |
| sealed block on disk | **205.6 MiB** (3.01x the 68.4 MiB it holds) | **72.8 MiB** (1.06x) |
| append throughput | 1,763 / 2,032 / 2,081 rows/s | 1,769 / 2,003 / 2,014 / 2,055 rows/s |
| read, full scan, p50 of 40 | 35.02 / 36.87 / 36.91 ms | 20.03 / 20.07 / 20.25 / 20.36 ms |
| read, full scan, p95 of 40 | 36.61 / 38.90 / 39.08 ms | 21.61 / 21.69 / 21.83 / 22.17 ms |
| read, 100-row slice from the middle, p50 of 40 | 13.13 / 13.23 / 13.88 ms | 7.71 / 7.71 / 7.71 / 7.85 ms |
| read, 100-row slice, p95 of 40 | 13.76 / 14.91 / 15.12 ms | 8.06 / 8.25 / 8.64 / 8.93 ms |

The stated target was roughly 2x, not 10x, of the unsealed bytes. The branch lands at **2.6x–2.8x**, short of 2x, and that is reported as it measured rather than rounded to the target. Reads are **faster** than main here, not slower, because the block is a third of the size; an intermediate state of this branch (streaming seal, page statistics still on, block 213.4 MiB) measured 36.32 / 36.55 / 36.92 ms full-scan p50 and 13.64 / 13.72 / 14.16 ms slice p50 — i.e. a small regression against main, which the page-statistics change more than removes. See "read latency" below.

**Where the remaining ~225 MiB is.** A heap profile forced at the peak (2 ms sampler, `runtime.GC` then `pprof.WriteHeapProfile`, so it attributes RETAINED bytes) on the branch, taken at 201.9 MiB of `HeapInuse`, accounts for 106.8 MB live:

| | |
|---|---|
| 71.2 MB | the base64 payload strings themselves — the unsealed memtable rows. Unavoidable: this IS the unsealed data. |
| 13.4 MB | `plain.AppendByteArray` under `byteArrayColumnIndexer.IndexPage` — the column indexer's per-page min/max bounds, held until the row group is flushed, so bounded by `SealRowGroupBytes`. |
| 9.3 MB | goparquet's page-buffer pool — one row group's column buffers. |
| 5.0 MB | `runtime.allocm`. |
| 3.0 MB | `wal.EncodeRecord` — the in-flight batch's WAL buffer. |

The gap between 106.8 MB live and the ~225 MiB `HeapInuse` peak is GC headroom: at `GOGC=100` the heap is allowed to reach about twice the live set before a collection. So the multiplier is roughly `2 x (unsealed bytes + one row group's buffers)`, and a member setting `GOMEMLIMIT` (which `statefs-member` does, at 80% of the cgroup limit) collects more aggressively than this unconstrained test does. The same profile on main, taken at 636.4 MiB of `HeapInuse` (below its own 883–943 MiB peak, so an undercount), accounts for 229.5 MB live: 87.7 MB base64, **83.9 MB** page-buffer pool for the one giant row group, and **50.0 MB** of retained per-page bounds under `IndexPage`. Those two goparquet costs are what the streaming seal and the statistics change remove.

**2. Row-group byte target sensitivity.** Measured before the page-statistics change and NOT re-measured after it, so the absolute numbers below no longer hold; the direction (smaller target, lower heap, slightly larger block) is what they are cited for. `Config.SealRowGroupBytes` at 4 MiB measured 217.9 MiB peak / 221.2 MiB block; 8 MiB measured 258.2 MiB / 213.4 MiB; 16 MiB measured 309.3 MiB / 207.5 MiB. 8 MiB is kept as the branch's default. Whether 4 MiB is the better default is open, and the numbers that would settle it have not been taken since the block shrank by 3x.

**3. Committed regression tests, smaller scale for CI speed.** `pkg/engine/seal_heap_test.go`'s `TestSealLargeRowsHeapBound` (60 rows of ~300 KiB, 18 MiB unsealed, measuring the delta over a stable pre-seal baseline rather than an absolute number): **10 consecutive runs on this branch measured 3.45x–3.87x**; the SAME test file copied into a clean `origin/main` worktree measured **17.31x–23.71x over 5 runs**. The bound is **7x** — about 1.8x above the branch's measured ceiling and about 2.5x below main's measured floor. `pkg/compaction/heap_test.go`'s `TestCompactLargeRowsHeapBound` is the compaction-side twin (4 blocks x 15 rows of 300 KiB): branch **5.70x–7.75x over 10 runs**, main **15.13x–16.29x over 5 runs**, bound **11x**. Compaction's two ranges sit closer together because it reads each source block fully into memory twice (once for schema, once for rows) regardless of row-group size, so that baseline is a larger share of the total at this scale. Both tests run in about a tenth of a second and both fail against main.

**Measured — narrow rows.** 200,000 rows of ~200 B, appends of 1,000, 2 runs each:

| Measure | main | branch |
|---|---|---|
| append throughput | 153,209 / 153,698 rows/s | 151,147 / 158,812 rows/s |
| sealed block size (4 blocks) | 34.5 MiB | 34.4 MiB |
| read, full scan, p50 of 40 | 50.69 / 51.27 ms | 50.99 / 51.66 ms |
| read, 100-row slice, p50 of 40 | 148 / 178 µs | 167 / 168 µs |

At ~180 bytes/row the row-COUNT trigger (5,000) fires long before the 8 MiB byte trigger would, so row-group cadence is essentially main's, and neither the streaming seal nor the statistics change moves anything measurably. Each column's branch numbers sit inside the other's spread across these two runs; run-to-run spread was not characterised beyond these two runs, so "no regression" here means "no difference larger than the spread of two runs", not a variance measurement.

**Read latency.** The streaming seal alone made a mid-file slice slower — measured above, 13.64–14.16 ms against main's 13.13–13.88 ms — which is consistent with more row groups meaning more `SeekToRow`/row-group-switch work. With the page-statistics change the block is a third the size and the slice is **7.71–7.85 ms**, about 42% faster than main; a full scan is about 44% faster. So the regression the streaming seal introduced is not merely absorbed, it is reversed. This is 40 samples per run and four runs on the branch, three on main; p50 and p95 are both reported above.

**Compression: none, on either branch.** Neither writer calls `goparquet.Compression(...)`, and parquet-go v0.28.0's `DefaultWriterConfig` leaves `Compression` at its zero value when no option sets it. So none of the block-size numbers above is a compression-ratio effect — they are page-header, column-chunk-statistics and dictionary-reset overhead on otherwise-identical uncompressed data.

### D-M8 — a member-wide write budget that refuses

**Design.** `pkg/engine/write_budget.go`: a plain mutex-guarded counter (`writeBudget`, not a semaphore — see below for why), `Config.WriteBudgetBytes` (0 = disabled, matching `BlockLoadBudgetBytes`'s own library-level convention). `ErrOverWriteBudget` (`write_budget.go:35`) is refused BEFORE the WAL is touched: `appendWALLocked` (`pkg/engine/wal_engine.go:95`) computes `walEncodedSize(records)` (`pkg/engine/wal_engine.go` — sums `wal.EncodedSize(rec)` per record, a new arithmetic sizer in `pkg/wal/codec.go` that derives each record's WAL payload length from the codec's own layout WITHOUT encoding it, so admitting a batch costs no second copy of its payloads; the first cut encoded every record a second time, which measured as a second 82 MiB of short-lived buffers on the 82 MiB run below. `wal.Writer.Append` sums the byte-identical per-record lengths internally, so the pre-check number is byte-for-byte what the WAL write reports, not a separate estimate — pinned by `pkg/wal`'s `TestEncodedSizeMatchesEncodeRecord`, which compares `EncodedSize` against `len(EncodeRecord(...))` for every value shape the codec knows) and calls `tryAdmit` (`write_budget.go:66`) before `active.appendWAL(records)` runs at all. A WAL-write failure after admission releases the reservation immediately (`wal_engine.go`, the `active.releaseWriteBudget`/`e.writeBudget.release` pair right after `appendWAL`'s error branch), so a run of failed appends cannot leak budget.

**Client vs. replica: two admission entry points, not one.** The plan did not anticipate this, and it is the one place the build diverged from a literal semaphore design: `appendWALLocked` is shared by `Append` (client-driven, `enforceWriteBudget=true`) and `AppendAt` (replica apply, `enforceWriteBudget=false`, `pkg/engine/replica_apply.go`). A replica MUST NOT be refused by its own local write budget — it is applying rows the leader already committed, and refusing would desync it from the leader over the follower's own memory pressure, which is a correctness problem (a diverged replica), not a memory-safety improvement. So `writeBudget.admit` (`write_budget.go:86`) reserves the SAME bytes unconditionally for a replica apply — never refusing, but still counted, still released at retire — while `writeBudget.tryAdmit` (`write_budget.go:66`) is the only path that can answer `ErrOverWriteBudget`, and only for a client-driven append.

**Accounting lives on the segment.** `segment.writeBudgetBytes` (`pkg/engine/segment.go`) accumulates each accepted append's reservation — deliberately NOT reusing `memBytes`, because `evict()` (WAL-floor mode) zeroes `memBytes` when a frozen segment's rows are spilled to WAL-backed pread reads, but those rows are still UNSEALED and must still count against the write budget; the write budget tracks unsealed bytes, not Go-heap-resident bytes. Released in full, exactly once, through `segment.takeWriteBudget` (`pkg/engine/segment.go`), which ZEROES the segment's counter as it hands the number over. That is what makes a double release structurally impossible, and it is not theoretical: the async sealer holds only `sealMu`, never the per-namespace write lock, so a `DeleteNamespace` can land while `sealHead` is mid-seal on the same head. Releasing that head twice would not merely floor the counter at zero — the counter is ENGINE-WIDE, so the second release comes out of an unrelated namespace's reservation and silently widens the budget for every writer on the member. `TestWriteBudgetDeleteRacingSealReleasesOnce` drives exactly that race and fails without the zeroing.

The release sites are `retireHead` (`pkg/engine/wal_view.go`, right after a successful seal commits — first in the function, unconditionally) and `dropSegmentsBudget` (`pkg/engine/write_budget.go`) from every path that drops segments from a view WITHOUT sealing them. Review found three of those paths leaking and one under-counting, all now closed and each pinned by a test that fails without the fix:

- `DeleteNamespace` (`pkg/engine/namespace.go`) — already released; now goes through the zeroing helper.
- `TruncateToFork` (`pkg/engine/truncate.go`) and `adoptInstalledCoverage` (`pkg/engine/bootstrap.go`) — both `LoadAndDelete` the whole namespace handle, so no `retireHead` can ever run for those segments. Their reservations were orphaned for the life of the process. These are the FOLLOWER paths (fork truncation, bootstrap adoption), so a member that forks or bootstraps repeatedly ratcheted its own budget down until every client append answered `ErrOverWriteBudget`.
- The empty-active drop at rotation and at close (`pkg/engine/wal_engine.go`) — rows-0 normally means bytes-0, but `appendWALLocked` reserves and writes the WAL BEFORE `active.append` puts rows in the memtable, so a failed `walSync` in between leaves an active segment with no rows and a live reservation, which the drop then threw away.
- **WAL replay at startup** (`recoverWAL` and `recoverNamespace`, `pkg/engine/wal_engine.go`) never charged the replayed tail at all, so a member restarted holding a large unsealed tail came back believing its whole budget was free — precisely the case the budget exists for. Both sites now `admit` the replayed bytes and set the segment's counter to the same number (taken from the WAL's own valid-byte count, framing included, so slightly above what `walEncodedSize` would say; release hands back exactly that stored number, so the two cannot drift). `TestWriteBudgetRecoveryChargesReplayedTail` also proves the charge still DRAINS to zero when the replayed tail seals. A segment that fails to seal (`sealErr` test seam, or a genuine seal failure under `maxSealAttempts` retries) never calls `retireHead`, so its reservation correctly stays held — not a leak, since its rows genuinely remain unsealed until a later retry succeeds.

**HTTP mapping.** `node/cmd/statefs-member/state_routes.go`'s `writeAppendError` (split out of `appendHandler` specifically so this mapping is unit-testable without a `*node.Node` whose door has settled real leadership) answers `503` + `Retry-After: 1` + `{"code":"over_write_budget"}` — the identical shape `over_memory_budget` already uses. The Go client's `wrapIfOverBudget` (`client/named.go`) now matches EITHER code into the same `*OverBudgetError`, so `IsOverBudget`/`RetryAfter` treat `over_write_budget` exactly like `over_memory_budget`, per the plan. Python's `Client._over_budget` (`clients/python/statefs_client/client.py`) does the same via `_OVER_BUDGET_CODES = ("over_memory_budget", "over_write_budget")`.

**The default: ONE EIGHTH of the cgroup limit, 256 MiB with no cgroup.** `writeBudgetBytes` (`node/cmd/statefs-member/main.go:789`), resolved BEFORE `engine.NewEngine` runs (moved `APPEND_MAX_BYTES` resolution earlier in `main.go` to make this possible) — deliberately NOT the block-load budget's quarter. The two budgets buy very different amounts of heap per byte they admit: a block load's bytes ARE the heap it costs, a ratio of about 1, while unsealed bytes measured **2.3x-2.7x** (see the concurrency table below). The arithmetic on a member with a 2 GiB memory limit (`GOMEMLIMIT` 80% = 1.6 GiB):

| | admitted | heap at the measured ratio |
|---|---|---|
| a quarter (the block-load rule) | 512 MiB | 1.29–1.37 GiB — **past GOMEMLIMIT before the read side is counted** |
| **an eighth (this default)** | **256 MiB** | **0.6–0.7 GiB**, leaving room for `BLOCK_LOAD_BUDGET_BYTES`' own 512 MiB: ~1.1–1.2 GiB together, inside 1.6 GiB |

Measured at the new default on a 2 GiB-shaped configuration (budget 256 MiB, `GOMEMLIMIT` 1,717,986,918), namespaces appending 250 KiB rows flat out with seals running:

```
MMCONC ns=8  budget=256MiB GOMEMLIMIT=1717986918 peak_heap=577.6MiB peak_budget_held=253.0MiB ratio_to_budget=2.26x
MMCONC ns=16 budget=256MiB GOMEMLIMIT=1717986918 peak_heap=650.6MiB peak_budget_held=253.0MiB ratio_to_budget=2.54x
```

577.6 MiB + 512 MiB of block loads = 1.09 GiB; at 16 namespaces, 1.14 GiB. Both inside the 1.6 GiB GOMEMLIMIT with the node's own baseline to spare. **This number is a choice from those measurements, not a derived constant — an operator who measures their own shape tunes `WRITE_BUDGET_BYTES`.** The block-load budget's quarter is unchanged; `TestWriteBudgetBytesDefaultsToAnEighth` pins both, because the two functions sit next to each other and look alike.

It diverges from `blockLoadBudgetBytes` on one more point per the plan: `WRITE_BUDGET_BYTES=0` is NOT accepted as "disabled" (warns, uses the computed default), the same as `APPEND_MAX_BYTES=0` already behaves, because disabling this budget reopens SR-25 outright. A budget smaller than one append can never admit even one: **decided to CLAMP, not refuse to start** — `writeBudgetBytes` raises the resolved budget up to `APPEND_MAX_BYTES` with a Warn log naming both numbers, on the reasoning that a member should come up serving traffic with a corrected number rather than fail to start over an operator's typo in a knob most operators will never tune (the same "warn and use a sane default" philosophy `envInt64` already applies everywhere else in this file, rather than the harder "refuse to start" the plan offered as the alternative).

**Tests:** `pkg/engine/write_budget_test.go` — disabled is unbounded; refusal happens before the WAL is touched, with the namespace's row count and read results asserted unchanged; release on retire (measured via `walEncodedSize` so the budget is sized to exactly one batch); no leak across a seal that fails twice then succeeds (`sealErr` test seam), with a follow-up append proving the eventual release was exact, not just "some room freed up"; release on `DeleteNamespace`; a replica apply (`AppendAt`) is NEVER refused even when the budget is already full, while a client append right after IS refused (proving the replica's bytes still counted); concurrency under `-race` (50 goroutines against a 5-admission budget: every refusal is `ErrOverWriteBudget`, admitted count never exceeds the budget); a single append over the WHOLE budget refuses cleanly (no panic); release on `TruncateToFork` and on bootstrap adoption; a delete racing an in-flight seal releases exactly once; and a restart charges the replayed WAL tail and drains it again when that tail seals. `node/cmd/statefs-member/state_routes_test.go` — `TestWriteAppendErrorOverWriteBudgetReturns503` and its wrapped-error sibling, calling `writeAppendError` directly (a real `*node.Node` in this test file's rig never settles leadership without a directory, so it refuses every append regardless of the write budget — this is why the mapping was split into its own testable function rather than asserted through the full mux).

### D-M9 — a per-row cap

`memberCaps.AppendMaxRowBytes` (`node/cmd/statefs-member/state_routes.go:73`), env `APPEND_MAX_ROW_BYTES`, default 1 MiB (`appendMaxRowBytesDefault`), 0 disables. `appendHandler` decodes the body into `[]json.RawMessage` FIRST (`state_routes.go:131`) — measuring each record's JSON-encoded size straight off the request bytes, no re-encoding, no drift from what the client actually sent — checks `AppendMaxRows` and `AppendMaxRowBytes` against that decoded array, THEN unmarshals each `json.RawMessage` into a `types.Record` only once both caps pass. A non-array body still answers `400 bad_body` exactly as before (`json.Unmarshal(body, &raw)` failing is indistinguishable from the old failure mode), and so does an array whose elements are valid JSON but not objects — those now fail on the SECOND stage rather than the first, which `TestAppendHandlerBodyShapesUnchangedByRawDecode` pins. `[]` and `[null]` were accepted before and still are (`null` unmarshals into a map as a nil map, in both shapes) — `TestAppendHandlerAcceptedBodyShapesStillAccepted`.

**What the two-stage decode costs, measured.** `json.RawMessage.UnmarshalJSON` COPIES its element's bytes (`*m = append((*m)[0:0], data...)`), so the handler transiently holds the body twice — once as `body`, once as the sum of the raw messages — before the records exist at all. Benchmarked on an 8 MiB body of 32 records of 250 KB: the old single `json.Unmarshal` into `[]types.Record` allocated **11.5 MB per decode in 27.4 ms**; the two-stage decode allocates **19.6 MB in 57.0 ms** — **+8.1 MB (the body again) and 2.08x the CPU**. It is bounded by `APPEND_MAX_BYTES` (8 MiB) per in-flight append and it is not charged against the write budget, which counts WAL payload bytes only. It is a real cost on the hot path of the thing this amendment exists to bound, and it is recorded here rather than optimised away: a `json.Decoder` walking the array with `InputOffset()` would size each element with no copy and stop at the first offending record instead of copying the whole body first, but it would also change the `append_too_many_rows` message (which today names the exact record count, knowable only after the whole array is decoded) and would size an element including its leading comma. Left as a deliberate trade, not an oversight. The first record over the cap answers `413` with `code: "row_too_large"` and a message naming that record's index (`state_routes.go:151`), before any record becomes a `types.Record` or reaches the engine.

**Client coverage:** the Go client's `IsTooLarge` already matches on the bare HTTP status (413), documented as covering `append_too_large`/`append_too_many_rows`/`row_too_large` alike — no Go client CODE change was needed for this, only its doc comment (`client/named.go`). Python gained a `TooLargeError` (`clients/python/statefs_client/client.py`), raised from `Client._json` on any 413 (including a proxy's own HTML 413 with no `code`), which Python previously had none of at all (any 4xx not otherwise mapped fell through to the generic `StatefsError`) — exported from `statefs_client/__init__.py`.

**Tests:** `node/cmd/statefs-member/state_routes_test.go`'s `TestAppendHandlerRowTooLargeReturns413` (a two-record body, the second over the cap, asserts the 413/`row_too_large`/index-in-message) and `pkg/engine`'s write-budget tests indirectly cover the decode-order change by exercising ordinary appends through the same handler path. `clients/python/tests/test_write_budget_and_row_cap.py` (new — network-free, builds a `requests.Response` directly rather than going through the existing stub-server fixture, which has a pre-existing, unrelated failure on `main` before this branch — see Report) covers both `row_too_large` and `append_too_large` raising `TooLargeError`, and both `over_memory_budget`/`over_write_budget` raising `OverBudgetError` with the right `retry_after`, plus that a plain leadership-in-motion 503 is NOT mistaken for a budget refusal.

### D-M10 — compaction reads a source block the way reads do, and gets a byte target of its own

**The rig evidence that reopened this (2026-09-19, `member/write-path-budget` deployed).** D-M7 fixed the SEAL. The rig then showed the next killer, on the SAME branch: a 1 GiB member holding a namespace of 12 blocks of ~72 MiB each (3,360 rows of ~250 KiB), with NO ingest running, reached 836 MiB of anonymous memory about 30 s after each start (the compaction interval on the rig) and was OOM-killed, repeatedly; its peer logged `compacted blocks namespace=… source_blocks=12 total_rows=3192 target_tier=S3` around the kills. Confirmed from the code: `pkg/compaction/compactor.go`'s `mergeBatch` read every source block's bytes WHOLE, TWICE — once via `readBlockData`+`ReadSchema` to discover the union schema (phase 1), again via `readBlock`+`readBlockData` to stream its rows (phase 2, `streamMerge`) — the identical whole-block-load mechanism the incident's reproduction measured on the read path (§1: a 164 MiB block read over a byte slice 16 times → 1,487 MiB peak; through the open file, 10 MiB). `readBlockData`'s own doc comment already named this "deliberately NOT under the engine's block-load memory budget," on the reasoning that compaction is a background job the member controls, not a client request — true of the REFUSAL question, irrelevant to the MEMORY question the rig just answered.

**Design.** `streamMerge` and its phase-1 schema discovery now share ONE resolved source per block (`blockSource`, `pkg/compaction/compactor.go`), read through a NEW `parquet.BlockBatchReader` (`pkg/parquet/batch_reader.go`) — parquet opened on an `io.ReaderAt` over the block's own file, decoding a bounded batch of rows at a time and handing each batch straight to the streaming writer before decoding the next, so a source block's full row set is never resident. This is compaction's twin of D-M6's `ReadBlockAt`: same principle (open the file, never the whole byte slice), applied to a full sequential scan instead of a point read.

- **Resolving a block to a file, in order of preference (`openBlockFile`):** (1) a file already resident on `c.local` — covers every LOCAL-tier block AND every S3-tier block the disk cache has already staged, because `c.local` in `pkg/compaction` IS the same `*tier.LocalStorage` instance the engine's disk cache (`pkg/diskcache`) stages S3 blocks into, at the block's own path (`pkg/engine/read.go`'s `fetchBlockToDisk`) — so reaching a disk-cache-staged block costs nothing beyond `c.local.Read`, no new plumbing to the `DiskCache` type itself needed. (2) An S3-tier block not yet resident is staged to a PRIVATE temp file (`.compaction-tmp/<blockID>.parquet`, never `block.Path` itself, which the disk cache owns) via `c.local.Write`, then read and deleted (`stageS3BlockFile`) — deletion runs via `context.Background()`, not the caller's `ctx`, the same reasoning `fetchBlockToDisk` uses for its own partial-file cleanup, and it is UNCONDITIONAL: a `defer`'d cleanup runs whether the merge that follows succeeds or fails. (3) Anything that does not resolve to a real `*os.File` — a test double, a genuine read failure — falls back to the pre-D-M10 whole-byte-load path (`readBlockData`), which is also what surfaces a real error; `openBlockFile` itself never errors, it only reports whether the fast path worked.
- **The batch bound is bytes-or-rows-whichever-first, whole rows only** (`compactionBatchRows` = 256, matching the read path's `boundedReadBatchRows`; the byte bound reuses `Config.RowGroupMaxBytes`, the SAME number the output row-group flush trigger already uses, rather than adding a second knob an operator would have to reason about separately). `BlockBatchReader.Next(maxRows, maxBytes)` appends decoded rows until either bound is hit, checking the byte bound only AFTER a row is appended — a row is never split, mirroring D-M7's "never cut off rows" flush rule. At 250 KiB rows, 256 rows would be 64 MiB — too much — so the byte bound (8 MiB default) is what actually governs at this row size, landing ~31 rows per batch.
- **The in-memory block cache (`c.cache`, consulted first in `resolveBlockSource`) keeps working exactly as before** — `MemCacheEnabled` is confirmed set nowhere under `deploy/`, `node/`, or `cmd/` (`grep -rn MemCacheEnabled` finds only `pkg/engine/config.go` and `engine.go`) — but it is a byte-loading path, same as the pre-D-M10 fallback, never the one a member's own `LocalStorage` takes.
- **Schema discovery** (`UnionSchema`, `pkg/parquet/streaming_writer.go`) has exactly one caller (`compactor.go`, confirmed by `grep`) and was already reading only a FOOTER per block in intent (the phase-1 loop's own comment said so) but not in fact: it called `ReadSchema` on a fully-loaded byte buffer. It now calls `ReadSchemaAt` directly against each block's resolved `io.ReaderAt` (the SAME resolved source phase 2 then streams), so a merge fetches or opens each block exactly ONCE, not twice — a real efficiency win alongside the memory fix, since the old code paid the whole-block cost twice per block regardless of size.
- **A merged file's byte target, `Config.MaxBytesPerFile`** (default 256 MiB), closes the internal gap-list row (the compaction byte-target row, raised to High 2026-09-18): `planMerge` now closes a batch once adding the next block would cross EITHER `MaxRowsPerFile` or `MaxBytesPerFile`, and skips a block already at either target, using each tier's `Size` (a stat/HEAD call, never a read) to plan by real on-disk bytes. Without this, a namespace of large-row blocks under `MaxRowsPerFile` alone (500,000 rows; at 250 KiB/row that is ~119 GiB) is re-merged into one ever-growing file on every pass; with it, a namespace of large-row blocks reaches a STEADY STATE — proved by `TestCompactionByteTargetReachesSteadyState`, which runs `Compact` twice and asserts the second pass merges nothing further.
- **The merged block goes through an `io.Pipe` into the target tier's `Write`, unchanged** — for the S3 target that is `pkg/tier/s3.go`'s AWS `manager.Uploader`, whose default part size (5 MiB) × default concurrency (5) bounds its own buffering to roughly 25 MiB, independent of the merged object's size, and was already the shape D-M7's own commit described. Confirmed by reading the code, not assumed.
- **Bounded concurrency, confirmed, not added:** only one compaction merge runs at a time per member. `pkg/engine/compact.go`'s `Compact` takes `e.compactGate`'s WRITE side (`lockGate`, a `TryLock` loop) for its whole duration, and holds it until the pass returns — so two `Compact` calls, manual or scheduled, for the SAME or DIFFERENT namespaces, cannot run concurrently on one member; `CompactAll` (`compact.go`) also iterates every namespace in one sequential `for` loop within a single such call. The scheduler itself (`startCompactor`, `compact.go`) runs ONE ticker goroutine calling `CompactAll` once per tick. No change needed.

**What D-M10 did NOT achieve — and what D-M11 then found.** The plan's acceptance bar was "peak memory for a merge is about one row batch plus one output row group, independent of block size and of the number of source blocks." The READ side gets there: reading all 12 rig-shaped blocks (853 MiB) through `BlockBatchReader` in isolation costs ~63 MiB total, essentially flat regardless of block count or size. The FULL merge did not, because the shared `StreamingWriter`/goparquet write path cost roughly **2.3x–2.8x whatever TOTAL volume one merge processes**, almost independent of how finely that volume was split into row groups (measured: varying `RowGroupMaxBytes` from 4 MiB to 128 MiB over a fixed 568.8 MiB write held peak between 1.27 GiB and 1.79 GiB — flushing MORE often did not proportionally shrink the peak). D-M10's own write-up left that multiplier unexplained and left `MaxBytesPerFile × 2.3–2.8` as the real bound, which at the 256 MiB default is ~590–720 MiB — still enough to kill the 1 GiB rig member, as the DEFAULT-config numbers below (780–860 MiB) show.

**[D-M11](#d-m11--the-write-path-was-retaining-every-pages-bounds-until-close) found and fixed the multiplier.** The "flushing more often does not help" observation was the clue: the retention was per-FILE, not per-row-group. With it fixed the write path costs 0.11x the volume and is flat in it, the rig shape compacts at a peak of **145–154 MiB**, and `MaxBytesPerFile` no longer bounds a merge's memory at all. Q4 (whether compaction and the feed should share the block-load/write budgets) is unchanged but much less pressing.

**Measured — rig shape (12 blocks, ~72 MiB each, 3,360 rows of ~260 KiB), `HeapInuse` sampled every 2 ms, 3 runs each, local tier:**

```
# Before (this branch's starting point, commit f12d67df — no read fix, no byte target, one 853 MiB merge):
RIG(before) local run=1 baseline_heap=78446592 peak_heap=3035398144 delta=2956910592 (2819.93 MiB)
RIG(before) local run=2 baseline_heap=78708736 peak_heap=3033661440 delta=2954952704 (2818.06 MiB)
RIG(before) local run=3 baseline_heap=78741504 peak_heap=3089874944 delta=3011133440 (2871.64 MiB)

# After (D-M10, MaxBytesPerFile raised to isolate the READ fix alone — still one 853 MiB merge):
RIG local run=1 baseline_heap=78446592 peak_heap=2693816320 delta=2615369728 (2494.21 MiB)
RIG local run=2 baseline_heap=78725120 peak_heap=2695020544 delta=2616295424 (2495.09 MiB)
RIG local run=3 baseline_heap=78741504 peak_heap=2448048128 delta=2369306624 (2259.55 MiB)

# After (D-M10, DEFAULT config — MaxBytesPerFile 256 MiB splits the 12 blocks into 4 merges of ~3 blocks/~213 MiB each):
RIG default-config run=1 baseline_heap=78454784 peak_heap=896614400 delta=818159616 (780.26 MiB) blocks_after=4
RIG default-config run=2 baseline_heap=78667776 peak_heap=911048704 delta=832380928 (793.82 MiB) blocks_after=4
RIG default-config run=3 baseline_heap=78675968 peak_heap=979845120 delta=901169152 (859.42 MiB) blocks_after=4
```

The DEFAULT-config numbers were D-M10's honest headline: **2.8–2.9 GiB → 780–860 MiB**, a 3.3x–3.7x reduction, achieved primarily by the byte target (which bounds any ONE merge's volume regardless of namespace size) with the read fix keeping each block's own contribution to that bounded volume flat. The S3-offload variant (a fake S3 sink that discards bytes via `io.Copy(io.Discard, ...)`, standing in for the real AWS uploader without a network/credentials dependency) tracks the local numbers closely (before: 2.82–2.82 GiB; after, byte target raised: 2.31–2.49 GiB), confirming the upload side adds nothing material, as the code read predicted.

**Reproduced on a second machine, 2026-09-19**, before D-M11 was applied, same harness, `-count=1`: one 853 MiB merge peaked at 2,421 / 2,499 / 2,652 MB, and the DEFAULT config at 797 / 936 / 938 MB. 780–860 MiB was not a one-machine artifact. **780–860 MiB is also not good enough** — the rig member has 1 GiB — which is what sent the work looking for the multiplier. See D-M11 for where it went.

This measurement harness (`pkg/compaction/rig_bench_test.go`) is gated behind the `rigbench` build tag — never runs in `go test ./...` or CI — because it writes ~850 MB of fixtures to disk and is intentionally slow; run it with `go test -tags=rigbench -run TestRigCompactionHeap -v ./pkg/compaction/`.

**Committed regression test, fast, at a scale that actually shows D-M10's effect.** `pkg/compaction/heap_test.go`'s pre-existing `TestCompactLargeRowsHeapBound` (4 blocks × 15 rows × 300 KiB, 18 MiB total) guards a DIFFERENT, already-fixed defect (D-M9's byte-aware row-group flush) and is too small to show D-M10: at that scale the write path's own baseline dominates and reading each 4.5 MiB block whole, twice, barely moves the number (measured 6.85x consistently with D-M10 applied, squarely inside this branch's pre-D-M10 range of 5.70x–7.75x). The NEW `TestCompactSourceBlockHeapBound` uses 4 blocks × 120 rows × 260 KiB (121.9 MiB total, ~30.5 MiB/block) specifically so the once-per-block-not-twice, batched-not-whole read shows up: **before this fix (commit f12d67df), 3.85x–4.16x over 8 runs; after, 2.84x–3.23x over 8 runs.** (Both tests' bounds were tightened again by D-M11 — see its own test section; the numbers here are the D-M10 measurement they were set from at the time.)

**Correctness.** `pkg/parquet/batch_reader_test.go`'s `TestBlockBatchReaderMatchesReadBlock` is the equivalence oracle (the same shape as D-M6's `readat_equivalence_test.go`): a 12,001-row block spanning three row groups, for both an engine-sealed shape (carries a vector column, nested JSON, nulls) and a compaction-streamed shape, read back through `BlockBatchReader` in five different batch shapes (1 row at a time, 37 at a time, byte-bounded small and large, and the whole block in one call) and compared record-for-record, in order, against `ReadBlock`'s whole-block answer — all pass. `TestBlockBatchReaderByteBoundNeverSplitsARow` proves a row is never truncated even when it alone exceeds the byte bound. `pkg/compaction/dm10_test.go` covers the compaction-level integration: `TestCompact_S3SourceBlocksFileBackedRoundTrip` merges a LOCAL and a REAL staged S3-tier block (a second `*tier.LocalStorage` standing in for S3, so the real stage/open/cleanup path runs, not a mock's fallback) and checks row order/content and that the staged temp file is gone afterward; `TestOpenBlockFile_StagesS3ThenCleansUp` checks the same at the `openBlockFile` unit level, including that cleanup NEVER deletes the source S3 object; `TestCompact_ErrorMidMergeStagedTempFileIsCleanedUp` fails the merge's target write (via a `failingWriteTier` wrapper that delegates every other call to a real tier) and confirms the staged temp file is still cleaned up, no merged block was registered, and both source blocks — LOCAL and S3 — survive untouched and ACTIVE.

**Something the plan got wrong, corrected on reading the code.** The plan characterized `readBlockData`'s exemption from the block-load budget as ONLY a refusal-buys-nothing argument; the code comment (`compactor.go`, unchanged by this branch) also states it gets "the same right-sized allocation as the budgeted path" via `io.ReadFull` into a precisely-sized buffer — true, but irrelevant to the rig's finding: a right-sized allocation of a 71 MiB block is still a 71 MiB allocation, held whole, twice per block. Sizing the allocation correctly and bounding how much is allocated at all are different questions; D-M10 answers the second one directly by not allocating the whole block in the first place.

### C4 — compaction's read path

```mermaid
flowchart TB
  subgraph before["before (this branch's starting point, f12d67df)"]
    c1["mergeBatch: phase 1, schema"]
    c2["for each block: readBlockData(block)<br/>WHOLE byte slice, block.RowCount bytes"]
    c3["reader.ReadSchema(data) -- footer only,<br/>but data was already loaded whole"]
    c4["mergeBatch: phase 2 (streamMerge)"]
    c5["for each block AGAIN: readBlock(block)<br/>-> readBlockData -> WHOLE byte slice again"]
    c6["reader.ReadBlock(data, 0, RowCount)<br/>decodes ALL rows into one []types.Record"]
    c7["sw.WriteRecords(records) -- whole block written at once"]
    c1 --> c2 --> c3
    c3 -.->|next block, schema loop repeats| c2
    c3 --> c4 --> c5 --> c6 --> c7
    c7 -.->|next block, stream loop repeats| c5
  end
  subgraph after["after (D-M10, this branch)"]
    a1["mergeBatch: phase 1, schema"]
    a2["for each block ONCE: resolveBlockSource(block)<br/>-> openBlockFile: resident on c.local,<br/>or stage S3 to a temp file, or byte fallback"]
    a3["reader.ReadSchemaAt(src, size) -- footer only,<br/>through the file, nothing else loaded"]
    a4["mergeBatch: phase 2 (streamMerge)<br/>reuses the SAME resolved sources"]
    a5["BlockBatchReader.Next(rows, bytes)<br/>one bounded batch (~31 rows @ 250 KiB)"]
    a6["sw.WriteRecords(batch) -- one batch at a time"]
    a7["src.cleanup() -- close file / delete staged temp"]
    a1 --> a2 --> a3
    a3 -.->|next block, schema loop repeats| a2
    a3 --> a4 --> a5 --> a6
    a6 -.->|next batch, same block| a5
    a6 -.->|block exhausted, next block| a4
    a4 --> a7
  end
```

Omits: `planMerge`'s byte-target batching (`Config.MaxBytesPerFile`), which runs BEFORE either diagram, deciding which blocks go into one `mergeBatch` call at all; and the profile-sample accumulation, unchanged by D-M10 (still capped by `profileSampleRows`/`ProfileSampleMaxBytes`, now fed from each batch rather than each whole-block decode).

### D-M11 — the write path was retaining every page's bounds until Close

**Status: merged as commit `e9088261`, released in v0.5.30 on 2026-09-20.**

**Why this exists.** D-M10 left compaction of the rig shape at 780–860 MiB on the DEFAULT config, against a 1 GiB member — still fatal — and left the reason unexplained, as "the shared write path costs 2.3x–2.8x the total volume, almost independent of row-group size". A streaming writer that flushes an 8 MiB row group should hold about one row group. Two things about the D-M10 measurement pointed at the answer: the cost tracked the FILE's total volume, not the row group's, and flushing more often did not help. That is the signature of something accumulated per file and freed only at `Close`.

**What it was, proven by a heap profile taken AT the peak.** `pkg/compaction`'s write-only diagnostic wrote 840 rows of 260 KiB (213.3 MiB of payload) through `StreamingWriter` to `io.Discard` with the 8 MiB row-group trigger, sampling `HeapInuse` every 1 ms, and at 441 MiB forced a GC and wrote a heap profile — so the profile shows what was LIVE, not what was garbage:

```
WRITEONLY rows=840 volume=223641600 (213.28 MiB) baseline=3940352 peak=542433280 delta=538492928 (513.55 MiB) ratio=2.41

Showing nodes accounting for 366.47MB, 98.81% of 370.89MB total
      flat  flat%   sum%        cum   cum%
     325MB 87.63% 87.63%      325MB 87.63%  github.com/parquet-go/parquet-go.splitByteArrays
      19MB  5.12% 92.75%       19MB  5.12%  .../parquet-go/encoding/plain.AppendByteArray (inline)
   10.24MB  2.76% 95.51%    10.24MB  2.76%  github.com/parquet-go/parquet-go.Value.AppendBytes
         0     0% 98.81%      325MB 87.63%  github.com/parquet-go/parquet-go.(*byteArrayColumnIndexer).ColumnIndex
         0     0% 98.81%       19MB  5.12%  github.com/parquet-go/parquet-go.(*byteArrayColumnIndexer).IndexPage
         0     0% 98.81%      325MB 87.63%  github.com/parquet-go/parquet-go.(*writer).writeRowGroup
```

**88% of the live heap at the peak is the page index's min/max values**, and the mechanism is exactly reconstructible from the library (v0.28.0):

1. `ColumnWriter.recordPageStats` (`writer.go`) calls `columnIndex.IndexPage(numValues, numNulls, min, max)` for EVERY data page, whatever `DataPageStatistics` says — D-M9 turned off writing them into the page HEADER, not recording them for the file's `ColumnIndex`.
2. `byteArrayColumnIndexer.IndexPage` (`column_index.go`) appends each page's **full, untruncated** min and max into one growing buffer per column chunk.
3. At each row-group flush, `ColumnIndex()` calls `splitByteArrays`, which **copies that whole buffer**, then truncates to 16 bytes (`DefaultColumnIndexSizeLimit`) by RE-SLICING into the copy — so the 16-byte slices pin the entire copy.
4. Those `format.ColumnIndex` values are appended to the writer's file-level `columnIndexes` and written after the last row group, so every row group's copy stays live until `Close`.

At a 256 KiB default page buffer, a 250 KiB value is one page on its own and is therefore both that page's min AND its max — so the retained bytes are ~1–2x the WHOLE FILE's payload, and shrinking the row group does nothing, because the retention is per file. That is the 2.3x–2.8x multiplier, and it is also why D-M7's seal showed the same ratio.

**The fix: the library's own switch, applied to the columns whose values have no size bound.** `writerOptions` (`pkg/parquet/writer.go`, still the ONE configuration both writers go through) now adds `goparquet.SkipPageBounds(name)` for every BYTE_ARRAY leaf — string columns and vector columns. `ColumnWriter.writePageBounds` then goes false for those columns: `page.Bounds()` is never called, `IndexPage` records an empty min/max, and (a consequence, not a side effect) the column-chunk statistics for that column are not populated either. Numeric and boolean leaves keep their bounds: 8 bytes a page is not a budget problem, and theirs are the bounds a range predicate can actually use.

**What that costs, measured rather than reasoned.** Nothing in statefs reads parquet bounds: goparquet is imported by four files, all in `pkg/parquet/`, and they use only `OpenFile → Schema/NumRows/key-value metadata → NewReader → SeekToRow → ReadRows`; the query service hands DuckDB file paths (`read_parquet`) and prunes by a synthesized int64 row `position` derived from `BlockRef.RowStart/RowEnd`, never by column min/max, and user SQL cannot reach `parquet_metadata` at all (`allowedTableFuncs` is empty). For an OUTSIDE reader, on a 400-row file forced to one row per page, duckdb **v1.4.4**:

The probe wrote the same 400 rows twice, once with bounds and once with `SkipPageBounds` on BOTH columns — deliberately harsher than what ships, which keeps the numeric column's bounds, so that the correctness question is asked of the numeric column too:

| | `bounds.parquet` | `nobounds.parquet` (both columns skipped) |
|---|---|---|
| `parquet_metadata` `stats_min_value`/`stats_max_value`, `n` (INT64) | `0`…`99` per row group | `NULL` |
| same, `s` (BYTE_ARRAY) | `val-0000-xxx…`…`val-0099-xxx…` | `NULL` |
| `count(*)`, `where n = 357`, `where n > 300`, `where s like 'val-0357%'`, full-value `s =` | 400, 1, 99, 1, 1 | 400, 1, 99, 1, 1 |

So: a column with bounds skipped loses row-group pruning (DuckDB scans it and filters), and **results stay correct** — DuckDB v1.4.4 does not prune on the empty-bounds `ColumnIndex` the library still emits. What ships skips only the BYTE_ARRAY leaves, so `n` above would keep its statistics in a real block. That last point is the one genuine risk in this change and the reason it was tested rather than argued: an empty `MinValues`/`MaxValues` for a non-null page is a lie, and a reader that DID prune on the page index would silently drop rows. `TestWrittenBlockKeepsNumericStatisticsOnly` pins which columns keep bounds so a future widening cannot happen quietly.

**Measured — the rig shape, `HeapInuse` sampled every 2 ms, `-count=1`, 3 runs each, local tier. The peak is ABSOLUTE heap, not a delta: the ~78 MB baseline is the harness's own fixture residue.**

```
# Before (D-M10 only), DEFAULT config — 4 merges of ~213 MiB:
RIG default-config run=1 baseline_heap=78897152 peak_heap=797908992 delta=719011840 (685.70 MiB) blocks_after=4
RIG default-config run=2 baseline_heap=78872576 peak_heap=936329216 delta=857456640 (817.73 MiB) blocks_after=4
RIG default-config run=3 baseline_heap=78864384 peak_heap=938590208 delta=859725824 (819.90 MiB) blocks_after=4

# After (D-M11), DEFAULT config:
RIG default-config run=1 baseline_heap=78626816 peak_heap=152363008 delta=73736192 (70.32 MiB) blocks_after=4
RIG default-config run=2 baseline_heap=78635008 peak_heap=145719296 delta=67084288 (63.98 MiB) blocks_after=4
RIG default-config run=3 baseline_heap=78643200 peak_heap=153731072 delta=75087872 (71.61 MiB) blocks_after=4

# Before (D-M10 only), byte target disabled — ONE 853 MiB merge:
RIG local run=1 baseline_heap=78569472 peak_heap=2421964800 delta=2343395328 (2234.84 MiB)
RIG local run=2 baseline_heap=78848000 peak_heap=2499600384 delta=2420752384 (2308.61 MiB)
RIG local run=3 baseline_heap=78864384 peak_heap=2652807168 delta=2573942784 (2454.70 MiB)

# After (D-M11), byte target disabled — ONE 853 MiB merge:
RIG local run=1 baseline_heap=78503936 peak_heap=144703488 delta=66199552 (63.13 MiB)
RIG local run=2 baseline_heap=78651392 peak_heap=148267008 delta=69615616 (66.39 MiB)
RIG local run=3 baseline_heap=78675968 peak_heap=149356544 delta=70680576 (67.41 MiB)

# After (D-M11), with GOMEMLIMIT=858993459 — what a 1 GiB member actually sets (80%):
RIG local run=1 baseline_heap=78528512 peak_heap=146653184 delta=68124672 (64.97 MiB)
RIG local run=2 baseline_heap=78651392 peak_heap=149331968 delta=70680576 (67.41 MiB)
RIG local run=3 baseline_heap=78667776 peak_heap=150003712 delta=71335936 (68.03 MiB)
RIG default-config run=1 baseline_heap=78635008 peak_heap=146636800 delta=68001792 (64.85 MiB)
RIG default-config run=2 baseline_heap=78643200 peak_heap=147693568 delta=69050368 (65.85 MiB)
RIG default-config run=3 baseline_heap=78618624 peak_heap=147677184 delta=69058560 (65.86 MiB)
```

The S3-offload variant (the discarding sink, `TestRigCompactionHeapS3Sink`) tracks it: 149.3 / 151.3 / 152.7 MB — the upload side still adds nothing material.

**The acceptance bar is met on both counts.** Peak **145–154 MiB**, well under 300 MiB, and a merge of 853 MiB costs the same as a merge of 213 MiB — the peak no longer grows with the merge's total volume. Isolated on the write path alone, at four volumes (fresh process each, `io.Discard` sink):

```
WRITEONLY rows=420  volume=111820800 (106.64 MiB) delta=25272320 (24.10 MiB) ratio=0.23
WRITEONLY rows=840  volume=223641600 (213.28 MiB) delta=27181056 (25.92 MiB) ratio=0.12
WRITEONLY rows=1680 volume=447283200 (426.56 MiB) delta=27492352 (26.22 MiB) ratio=0.06
WRITEONLY rows=3360 volume=894566400 (853.12 MiB) delta=28459008 (27.14 MiB) ratio=0.03
```

Eight times the volume for 1.13x the peak.

**The seal (D-M7) drops again too**, same shape as the rig (336 rows of 250 KiB, 82.0 MiB, one segment, one `forceRotate`), 3 runs each:

```
# Before (D-M10 only):
SEAL rig run=1 unsealed=86016000 (82.03 MiB) peak_heap=141533184 (134.98 MiB) delta=136429568 (130.11 MiB, 1.59x)
SEAL rig run=2 unsealed=86016000 (82.03 MiB) peak_heap=142729216 (136.12 MiB) delta=133595136 (127.41 MiB, 1.55x)
SEAL rig run=3 unsealed=86016000 (82.03 MiB) peak_heap=141000704 (134.47 MiB) delta=130031616 (124.01 MiB, 1.51x)

# After (D-M11):
SEAL rig run=1 unsealed=86016000 (82.03 MiB) peak_heap=37240832  (35.52 MiB) delta=32432128  (30.93 MiB, 0.38x)
SEAL rig run=2 unsealed=86016000 (82.03 MiB) peak_heap=37937152  (36.18 MiB) delta=30048256  (28.66 MiB, 0.35x)
SEAL rig run=3 unsealed=86016000 (82.03 MiB) peak_heap=36470784  (34.78 MiB) delta=29663232 (28.29 MiB, 0.34x)
```

Note this harness measures the seal from a baseline taken with the input already resident, so it is not directly comparable to D-M7's 213–233 MiB figure above (a different harness on a different machine, measuring append + seal together); that number was not reproduced here. What IS comparable is before-to-after on the same harness: **135 MiB → 35 MiB.**

**`MaxBytesPerFile` stays at 256 MiB, and the arithmetic says why.** It is no longer a memory knob: the measurements above show a merge peaking at 63–72 MiB over baseline whether its volume is 213 MiB or 853 MiB. The budget a 1 GiB member has to fit, with `GOMEMLIMIT` at 80% = 858,993,459 bytes (819 MiB):

| tenant | bytes | how it is derived |
|---|---|---|
| read budget (`BLOCK_LOAD_BUDGET_BYTES`) | 256 MiB | 25% of the cgroup limit, `node/cmd/statefs-member/main.go`'s `blockLoadBudgetBytes` |
| write budget (`WRITE_BUDGET_BYTES`), unsealed bytes resident | 128 MiB | one eighth of the cgroup limit, `writeBudgetBytes` |
| the seal of that 128 MiB, at the measured 0.34–0.38x | ~49 MiB | D-M11's seal measurement above (was 1.51–1.59x = ~204 MiB) |
| one compaction merge | ~72 MiB | D-M11's rig measurement above, flat in merge volume |
| **total** | **~505 MiB** | leaves ~314 MiB of headroom under 819 MiB |

So the byte target has ~314 MiB of slack to spend and does not need any of it — raising or lowering it changes the peak by nothing measurable. **It stays for the two reasons that are still real:** (1) **termination** — without it a namespace of large-row blocks under `MaxRowsPerFile` alone (500,000 rows; at 250 KiB/row, ~119 GiB) is re-merged into one ever-growing file on every pass; `planMerge` closes a batch at either target and skips a block already at either, so a namespace converges on blocks in roughly `[MaxBytesPerFile/2, MaxBytesPerFile)` and then stops. Block count also strictly decreases on every merge, so termination does not depend on the size arithmetic being exactly right. `TestCompactionByteTargetReachesSteadyState` now runs **five** passes, not two, asserting the block set is identical every time (a two-pass test would also pass for a namespace that merges on alternate passes, which is not a steady state), and `TestCompactionSmallRowNamespaceStillCompactsByRows` pins that an ordinary narrow-row namespace still merges by the ROW target exactly as before. (2) **Bounding the staging disk** — `mergeBatch` resolves every source in a batch before streaming, so an all-S3 batch stages up to `MaxBytesPerFile` of temp files at once; 256 MiB is a size a member's volume and its disk cache can both absorb.

**Defects found and fixed while checking D-M10, each with a mutation-checked test.**

1. **A truncated disk-cache copy made compaction fail forever** (`pkg/compaction/compactor.go`, `openBlockFile`). D-M10 prefers a file already resident on `c.local` — for an S3-tier block that is the DISK CACHE's copy, and `pkg/engine/read.go`'s `fetchBlockToDisk` writes it in place, unsynced, with no rename. A member killed mid-fetch — the OOM this whole branch is about — leaves a truncated file at `block.Path`, and every later merge that touches that block fails on it, forever, on a member that is otherwise healthy. Pre-D-M10 compaction read the S3 object directly and was immune, so this was a regression D-M10 introduced. `openBlockFile` now accepts a resident copy of an S3-tier block only if it opens as parquet (a footer read, `ReadSchemaAt`, no row data) and otherwise re-stages from S3; a LOCAL-tier block has no second copy, so an unreadable one still surfaces as the error it is. `TestOpenBlockFile_TruncatedDiskCacheCopyRestagesFromS3`.
2. **`.compaction-tmp/` was never swept** (`sweepStagedBlocks`, called at the top of `Compact`). A merge cleans up its own staged copies on every exit path, but a member KILLED mid-merge never runs that cleanup, and a crash-looping member accumulates one abandoned temp copy per merge it never finished, on the same volume its blocks live on. The sweep deletes only what is under `.compaction-tmp/` — never a block path — and needs a new optional tier capability (`types.TierLister`, implemented by `tier.LocalStorage.List`, the same shape as the existing `TierCopier`); a tier that does not implement it is simply not swept. Safe because only one merge runs at a time per member (`e.compactGate`), and benign even if that ever changed: a swept-away copy is either still open on a file descriptor or not yet opened, in which case `resolveBlockSource` falls back to reading the block from its own tier. `TestCompact_SweepsStagedBlocksLeftByACrashedRun`. (The separate, PRE-existing orphan-BLOCK-file gap — item 5 under "Unresolved" — is untouched: there is still no sweeper for a truncated `.parquet` left at a final block path.)
3. **`TestPlanMerge_RespectsMaxBytesPerFile` was measuring the defect.** Its byte target was a literal (400 KiB) chosen because "a single-row, 50 KiB-payload block's real on-disk size is ~150 KiB (footer/schema overhead dominates at one row per file)". That ~3x was not footer overhead — it was the page bounds this decision removes, retained and then written. With D-M11 the same block is ~51 KiB and the test silently became a test of something else (it failed, which is how it was found). It now derives the target from the block's real size.

**Tests.** `pkg/parquet/page_bounds_test.go`: `TestStreamingWriteHeapIsFlatInVolume` is the committed regression guard — it writes 213 MiB and 853 MiB to `io.Discard` and asserts each peak is under 0.8x its volume and under 96 MiB absolute, and that 4x the volume costs under 2.5x the peak. Measured post-fix: 0.11x and 0.02x, growth 0.61x–1.00x over 5 runs (and 0.09x/0.02x under `-race`); pre-fix it fails at **2.44x**. It runs in 0.32 s (3.2 s under `-race`) and passed 10 consecutive `-race` runs. `TestWrittenBlockKeepsNumericStatisticsOnly` pins which columns keep row-group bounds (pre-fix it fails, reporting `text` min `alpha` max `omega`). `TestReadsBlockWrittenWithPageBoundsOn` writes a block the OLD way — page statistics AND page bounds on — and reads it back through both `ReadBlock` and `BlockBatchReader`, because a member upgrades into a namespace full of them. `TestBlockBatchReaderEmptyBlock` covers the footer-only file.

The three existing heap guards were re-measured and tightened to what the fixed code achieves, each verified to still FAIL on the pre-D-M11 code (in parentheses) and to pass 10 consecutive `-race` runs:

| test | was | now | measured, 8 `-race` runs | pre-fix |
|---|---|---|---|---|
| `TestSealLargeRowsHeapBound` | 7x | **2x** | 1.06x–1.22x | 3.87x |
| `TestCompactLargeRowsHeapBound` | 11x | **3.5x** | 2.24x–2.49x | 8.32x |
| `TestCompactSourceBlockHeapBound` | 3.9x | **0.6x** | 0.24x–0.26x | 3.29x |

**Concurrency with serving: what `e.compactGate` actually blocks, and for how long.** `Engine.Compact` takes the gate's WRITE side for the whole pass (`pkg/engine/compact.go`'s `lockGate`, a `TryLock` loop so a never-resumed pause cannot wedge `Close`). Read-side holders are the only things it can stall, and there are exactly three, all bootstrap: `replication/server.go:359` and `:384` (serving a block to a bootstrapping replica) and `node/bootstrap.go:46` (a replica installing one). **Appends and reads do not take this gate and are not blocked by a merge** — worth saying plainly, because "a gate held for the whole merge" reads like a serving stall and is not one. What a bootstrap waits for, measured on the rig shape (`compaction end` elapsed, 3 runs each): **0.85–0.91 s** after D-M11, against **1.09–1.15 s** before it — one namespace, 853 MiB of source blocks, local tier. A bootstrap arriving mid-pass waits that long, and the pass also waits for any bootstrap already in flight. Pre-existing, unchanged by D-M10 or D-M11, and now ~20% shorter because the merge is faster as well as smaller. **Later change (2027-01):** the two serving calls no longer hold this gate. Each holds a gate for its own namespace (`Engine.PauseCompactionOf`), so a merge of one namespace does not stop the bootstrap of another one.

**The rig harness is kept** (`pkg/compaction/rig_bench_test.go`, build tag `rigbench`, never part of `go test ./...`): it is how every RIG line above was produced. Reproduce with

```bash
go test -count=1 -tags=rigbench -run 'TestRigCompactionHeapDefaultConfig|TestRigCompactionHeapLocal' -v ./pkg/compaction/ -timeout 900s
```

`-count=1` matters: without it Go serves a cached result and the "new" numbers are the old ones.

### C4 — where a merge's memory goes, before and after D-M11

```mermaid
flowchart LR
  subgraph b["before D-M11 — one 853 MiB merge, peak 2.42-2.65 GB"]
    b1["BlockBatchReader<br/>one bounded batch<br/>~8 MiB"]
    b2["StreamingWriter<br/>current row group<br/>~8 MiB"]
    b3["goparquet columnIndexes<br/>every page's FULL min+max,<br/>copied at each row-group flush,<br/>freed only at Close<br/>~1-2x THE WHOLE FILE"]
    b4["pipe -> tier.Write"]
    b1 --> b2 --> b3
    b2 --> b4
  end
  subgraph a["after D-M11 — same merge, peak 145-154 MB"]
    a1["BlockBatchReader<br/>one bounded batch<br/>~8 MiB"]
    a2["StreamingWriter<br/>current row group<br/>~8 MiB"]
    a3["goparquet columnIndexes<br/>BYTE_ARRAY leaves: empty bounds<br/>numeric leaves: 8 bytes a page<br/>~KB, flat in file size"]
    a4["pipe -> tier.Write"]
    a1 --> a2 --> a3
    a2 --> a4
  end
```

Omits the bounded profile sample (8 MiB) and the source files' OS-level page cache, neither of which is Go heap.

### Refusal table, extended

| Condition | Status | `code` | Retryable |
|---|---|---|---|
| A client-driven append's WAL bytes would exceed the write budget | 503 + `Retry-After: 1` | `over_write_budget` | yes, once enough unsealed segments seal and retire — **but `Retry-After: 1` is a MINIMUM, not an estimate** |
| A single record's JSON-encoded size exceeds `APPEND_MAX_ROW_BYTES` | 413 | `row_too_large` | no, split or truncate the record |

**How long an `over_write_budget` refusal can actually last.** `Retry-After: 1` is the same fixed second `over_memory_budget` sends, and on the write path it is a floor rather than a forecast. The budget drains when an unsealed segment rotates and seals. Rotation fires on `SegmentMaxBytes` (64 MiB), on `MaxRowsPerFile`, or on the age sweep at `SegmentMaxAge` (30 s by default, swept on a ticker that floors at one second). So the honest worst case, when the namespaces holding the budget have gone quiet, is **about `SegmentMaxAge` plus one seal** — roughly half a minute at the defaults, not one second. A client should treat `Retry-After` as the earliest it is worth asking again and back off from there; both SDKs already decline to retry it automatically for exactly this reason.

That worst case is only bounded because the age sweep now has a BYTE gate (`minSealBytes`, `pkg/engine/wal_engine.go`) beside its row gate. Before it, the sweep rotated an aged segment only if it held at least `FlushThreshold` (1,000) rows — and with large rows an idle namespace can sit on tens of MiB in a few hundred rows, under `SegmentMaxBytes`, under the row gate, with no further appends to move it. A handful of such namespaces pin the whole budget, every client append is refused, and **nothing short of a restart ever clears it**: the `Retry-After` on that refusal could not come true at all. A cordoned namespace is the same shape, since cordon stops appends and appends were the only thing left that could rotate it — and the engine has no notion of cordon, so the sweep treats it like any other idle namespace, which is the point. The byte gate is an OR beside the row gate, at 1 MiB: `FlushThreshold` exists to stop a near-idle namespace sealing TINY blocks, and a megabyte is not tiny, so a few small rows still wait exactly as before. The same sweep also re-nudges the sealer for any namespace still carrying pending segments, so a head whose seal gave up after `maxSealAttempts` is retried on the next tick instead of holding its bytes until the process restarts. Three tests pin this: `TestWriteBudgetIdleLargeRowTailDrains` (four idle large-row tails fill the budget, an append is refused, and within the age plus a seal the budget drains to zero and an append is admitted), `TestAgeSweepStillSkipsTinySegments` (a few small rows are still NOT swept — it drives `sweepAgedSegments` directly, because the sweep ticker floors at one second and a sleep short enough to keep the test fast would make the assertion vacuous), and `TestAgeSweepRetriesAGivenUpSeal` (through the `sealErr` seam, after `drainSeals` has genuinely given up). Each fails against its own removal.

**Amendment, 2026-12-20: small rows, and the relief.** The two gates left a hole that this section did not see. A segment below BOTH (fewer than 1,000 rows and less than 1 MiB) was never swept, so many quiet namespaces of a few small rows filled the budget together, and again nothing short of a restart or a delete cleared it. No fixed gate closes that, because any gate leaves something below it. `pkg/engine/budget_relief.go` looks at the budget itself, once a second:

- **High mark, 3/4 of the budget.** Quiet segments (older than `SegmentMaxAge`) seal early, but only when they can bring the use to the low mark by themselves. If they cannot, busy segments hold the budget, and those seal by the limits above.
- **A refused client append.** Every segment that was open when the append was refused may seal early, once it is one second old. That holds until the relief ends, over as many rounds as it needs, with no second refusal, so a member that starts with a full budget and many tails also comes back to the low mark. If the refused append needs more room than the low mark leaves, the relief goes on until it fits. A segment opened after the refusal waits for the next one: a busy member does not get a small block of each namespace each second.
- **Low mark, 1/2 of the budget.** The relief ends there. The largest segments go first, and the older of two equal ones, so it makes the fewest blocks.
- **Limits.** Four namespaces seal at once, at most 1,024 in one round, on the relief's own goroutines and not through the seal queue. A round of failing seals ends after three in a row, and the wait before the next one doubles, up to 30 seconds. A namespace whose seal or rotation failed is left alone for 30 seconds, and then the relief tries it again.

**A follower waits.** A replica apply is never refused, so on a follower the budget had no effect: nothing bounded its unsealed rows, and nothing told the relief to start. Now the feed asks for room before it applies a batch (`pkg/engine/apply_room.go`). With no room it ends the session of that namespace, waits in line with no lock, no batch and no stream in hand, and then follows again from its own head, which is the same row. A waiting apply, and a use above the limit, count as a refusal at each check, so the relief works for it. The unsealed bytes of a follower stay at or below the budget. The one exception is a message larger than the whole budget: it goes in when the use is at the low mark. The leader keeps no rows in memory for a follower that waits, but it keeps the WAL files that the follower still needs, so a follower that cannot seal for a long time costs the leader disk. An async append does not wait for a follower. A sync append that needs this follower for its quorum can time out. `write_budget` answers `applies_waiting`.

So a refusal is no longer permanent, whatever shape the unsealed rows have, as long as blocks can be written. It is not over at once: the relief starts at the next check, about one second later, and frees bytes as fast as the disk takes small blocks. Until then clients still see the 503. Without pressure nothing changes: small segments wait as before. `GET /status` answers `write_budget` (`limit_bytes`, `held_bytes`, `refused_total`, `pressure_seals`), and the member logs `write budget under pressure` when a check finds the high mark or a refusal. Bytes that arrive faster than one check are refused before that line.

A member MUST NOT answer `over_write_budget` for a replica-apply position (`AppendAt`/the feed's apply path) — see D-M8's client/replica split above; that path is never refused by this budget. It can wait (amendment above). `row_too_large` follows the SAME all-or-nothing rule §6.3 already states for `append_too_large`/`append_too_many_rows`: nothing in a refused batch is written.

### C4 — the new seal path

```mermaid
flowchart TB
  subgraph before["before (main)"]
    b1["sealSegmentToBlock"]
    b2["seg.snapshotRecords — all records in memory"]
    b3["e.writer.WriteBlock(records)<br/>ONE row group, whole file in a bytes.Buffer"]
    b4["e.local.Write(path, bytes.NewReader(data))"]
    b5["e.cache.Put(path, data)"]
    b1 --> b2 --> b3 --> b4 --> b5
  end
  subgraph after["after (D-M7, this branch)"]
    a1["sealSegmentToBlock"]
    a2["seg.snapshotRecords — all records in memory (unchanged)"]
    a3["streamSealBlock: io.Pipe"]
    a4["streamEncodeRecords: parquet.NewStreamingWriter<br/>WithMaxRowGroupBytes(sealRowGroupBytes)"]
    a5["e.local.Write(path, pr) — io.Copy from the pipe"]
    a6["written := local.Write's own byte count<br/>(no cache.Put — see the cache decision above)"]
    a1 --> a2 --> a3
    a3 -->|writer side, its own goroutine| a4
    a3 -->|reader side| a5
    a5 --> a6
  end
```

Omits: the write-budget admission/release calls (D-M8, in `appendWALLocked`/`retireHead`, upstream and downstream of this diagram's box), and the per-row-group flush trigger inside `a4` (see D-M7's own description above for the byte-vs-row-count race that trigger runs).

### Seal scheduling, and the concurrency-bound question

**How seals are scheduled today** (`pkg/engine/sealer.go`): the DEFAULT is `serialSealer` (`Config.SealWorkers <= 1`) — **one background goroutine for the WHOLE engine**, through which every namespace's async seal work funnels (`sealer.go`, `serialSealer.start`). A `poolSealer` alternative exists (`SealWorkers > 1`, seals different namespaces concurrently, FIFO preserved per namespace) but is not the default; the file's own comment records that a benchmark showed no throughput gain from it (the bottleneck under load is the single-connection SQLite manifest, not sealer CPU). So under NORMAL (non-backpressured) load, concurrent seal memory is already bounded to roughly one row group's worth of overhead, REGARDLESS of how many namespaces are seal-eligible at once, by the serial sealer alone.

**The exception: backpressure's inline seal.** `rotate()` (`pkg/engine/wal_engine.go`) seals the FIFO head SYNCHRONOUSLY, on the CALLING goroutine, when a namespace's pending-segment backlog reaches `MaxPendingSegments` (default 4) — this bypasses the serial sealer entirely, and runs under the PER-NAMESPACE lock, so it can genuinely run concurrently across namespaces that each independently trip backpressure at the same moment.

**Measured, against the budget rather than against a namespace count.** The question that matters is not "how much does N concurrent seals cost" but "does `WriteBudgetBytes` bound the member's heap". Driven directly: N namespaces appending ~250 KiB rows as fast as the engine will take them, write budget ON, seals running throughout, peak `HeapInuse` sampled every 2 ms, one run each:

| namespaces | `WriteBudgetBytes` | `GOMEMLIMIT` | peak `HeapInuse` | ratio to the budget | peak budget actually held |
|---|---|---|---|---|---|
| 8 | 512 MiB | unset | 1,370.5 MiB | **2.68x** | 505.9 MiB |
| 8 | 512 MiB | 1.6 GiB | 1,289.0 MiB | **2.52x** | 505.9 MiB |
| 16 | 512 MiB | unset | 1,159.0 MiB | **2.26x** | 505.9 MiB |
| 8 | 256 MiB | unset | 593.1 MiB | **2.32x** | 253.0 MiB |

Doubling the namespace count did NOT raise the peak — it lowered it slightly. That is the answer to the concurrency-bound question: inline seals draw their rows from the SAME budgeted pool, so the budget bounds the aggregate regardless of how many namespaces seal at once, and the per-seal transient (one row group's column buffers plus the column indexer's page bounds, both bounded by `SealRowGroupBytes`) is small next to it. **Decision: no seal-concurrency bound is added, and this is now a measurement rather than a judgment call.**

**What this arithmetic decided.** The ratio above is what set the default. On a member with a 2 GiB memory limit, `GOMEMLIMIT` 80% = 1.6 GiB, `BLOCK_LOAD_BUDGET_BYTES` a quarter = 512 MiB. Had the write budget copied that quarter, it would admit 512 MiB for **1.29–1.37 GiB of heap** — past `GOMEMLIMIT` before a single block load. At one eighth it admits 256 MiB for a measured 577.6 MiB (8 namespaces) to 650.6 MiB (16), about 1.1–1.2 GiB with the read side beside it. See D-M8's default paragraph for the table and the measured lines.

### What in the original plan turned out to need correcting

- **An earlier internal record** claimed sealing's target was rows-only (`MaxRowsPerFile`). False: `Config.SegmentMaxBytes` (`pkg/engine/config.go`, 64 MiB default) has rotated the active segment by bytes all along (`shouldRotate`, `pkg/engine/wal_engine.go`). What was actually unbounded was the seal's COST at that trigger, not the trigger itself.
- **The byte-based flush trigger belongs in the ONE shared `StreamingWriter`**, not a seal-only helper (a correction made during the build) — done: `WithMaxRowGroupBytes` is a `StreamingWriter` option, and `pkg/compaction/compactor.go`'s `streamMerge` now passes it too (`Config.RowGroupMaxBytes`), closing the identical defect on the compaction path (see the block-size/heap numbers above; compaction's own live vector-encoding bug, found while doing this, is also fixed as a result).
- Everything else in the original plan (the seal-is-the-cost diagnosis, D-M6's cache non-dependency, the write budget's shape, the per-row cap's shape) held up as written.

### Unresolved / needs a decision

1. **The refusal policy itself** — refuse-before-WAL for a client append, never-refuse for a replica apply — has not been decided on its own; it follows D-M2 (refuse, never queue) by extension but was not itself stated for the write path.
2. **`SealRowGroupBytes`'s default**, 8 MiB vs. the measured slightly-better-on-heap 4 MiB (at a slightly-worse-on-block-size cost) — see the sensitivity table above.
3. **`DataPageStatistics(false)` and, since D-M11, `SkipPageBounds` on every BYTE_ARRAY leaf** — a change to the bytes every NEW block is written with. Old blocks are untouched and still read (`TestReadsBlockWrittenWithPageBoundsOn`). Nothing in statefs reads page statistics or parquet bounds — verified across `pkg/`, `query/`, `node/`, `replication/`, `client/`, `cli/`, `coord/`, `stats/`: goparquet is imported by four files, all in `pkg/parquet/`, and they use only `OpenFile → Schema/NumRows/key-value metadata → NewReader → SeekToRow → ReadRows`; the query service's pruning is by a synthesized int64 row `position`, never by column min/max. What an OUTSIDE reader loses, measured rather than reasoned: a BYTE_ARRAY column's row-group statistics are gone (`parquet_metadata` reports `stats_min_value`/`stats_max_value` NULL), so DuckDB scans those columns instead of pruning row groups on them; every other column keeps full statistics; results stay correct (duckdb v1.4.4, same rows for `where n = 357`, `where s like 'val-0357%'` and a full-value equality, on a file forced to one row per page). Worth a reviewer's eye because it changes an on-disk artifact and narrows a promise this document made in D-M9.
4. **`WRITE_BUDGET_BYTES`'s default is now one eighth of the cgroup limit** (256 MiB with none), chosen from the measured 2.3x–2.7x multiplier — see D-M8's arithmetic and the 2 GiB-shaped measurement. Recorded here as a number that may be tuned, not as an open question.
5. **Orphan block files.** The seal now writes the block file progressively, so a hard crash or OOM-kill mid-encode can leave a truncated `.parquet` at the final path that the manifest never references (`pkg/tier/local.go`'s `Write` creates the final name directly; it does not write to a temp name and rename). Readers never see it — every block is resolved through the manifest — and the seal retries with a fresh uuid, so it is a disk leak, not a correctness problem. Main could already produce one (between `local.Write` and `InsertBlock`); this branch widens the window from milliseconds to the duration of the encode. **There is no orphan-block sweeper anywhere in the repo** (verified: a planted, manifest-unknown block file survives close, restart, disk-cache recovery and the compactor). Pre-existing gap, now more likely to be hit on exactly the OOM-killed member SR-25 is about.
6. **The read-latency question is closed, in the good direction** — see the numbers above; no decision needed, recorded here only because item 3 of the original list asked about it.

## Appendix — what clients must do

An agent client is the worked example: it polls without `Head`, vendors the statefs change, and fits, splits or stubs a capture on a 413 or a 507. The Go and Python SDKs carry the helpers below, released in v0.5.28 (the Python wheel is published on the release tag).

**The general rules.**

- **Branch on `code`, never on the message.** The message is for a human and may be reworded.
- **On 413 `append_too_large` or `append_too_many_rows`:** split the batch and retry the halves. Do not retry the same body. If a single record is over the cap, no split can help; truncate or stub the record's content and say so in the record, or fail the write to the caller.
- **On 400 `too_many_positions`:** ask for the positions in batches. Both SDKs already batch at 256.
- **On 503 `over_memory_budget`:** honour `Retry-After` and back off. Do not re-resolve the namespace: this is not a leadership move.
- **On 503 `rows_unavailable`:** retry a bounded number of times, then surface it. It means the namespace counts rows at that offset that nothing can serve: usually a seal in flight, which clears in moments, and sometimes a damaged namespace, which will not clear and which an operator must look at. An unbounded retry turns the second case into a hang.
- **On 507 `block_exceeds_budget`:** do not retry. Surface it. A retry loop here is the incident with extra steps.
- **On a short page:** a read that returns fewer rows than asked is normal and is not the end of the data. Use `has_more` and `next_offset`, never the row count, to decide whether to continue.
- **Never learn a namespace's head by reading a row.** Ask for `?offset=0&limit=0`, which the statefs change does and which the engine answers without touching a block.

**What the Go SDK provides** (`client/named.go`), and the one distinction that matters most:

- `IsOverBudget(err)` matches **only** the typed `*OverBudgetError` built from a 503 that actually carried `code: over_memory_budget`. A string fallback on `"HTTP 503"` was written first and **removed in review**, because 503 is also this cluster's leadership-in-motion answer (`"leader unknown — re-resolve via the directory and retry"`): a caller branching on a string match would have backed off on `Retry-After` instead of re-resolving, and would have sat out a failover it should have followed. There is nothing to be lenient for, either, since a member old enough to omit the code is old enough never to answer `over_memory_budget` at all. Both SDKs check the code **first** wherever a 503 can arrive, before any leadership retry.
- `RetryAfter(err)` answers the member's own suggestion and whether it was usable. It parses **integer seconds only**, which is the form the member always sends; the HTTP-date form is not accepted, and an absent or unparsable header answers `false` so the caller picks its own backoff. Neither SDK retries a budget refusal automatically.
- `IsTooLarge(err)` matches on the **status alone**, because a proxy's 413 is an HTML page with no JSON and therefore no `code` to read. This is the one helper that cannot be code-based, and it is why the ingress is raised above the member's cap: so the member's coded JSON is what a caller normally sees.
- `IsNotServable(err)` is the 507 helper, `block_exceeds_budget`, matched on the status.
- A refusal body is read up to **8 KiB** for parsing and shown truncated at **256 bytes** in the error string. The two differ on purpose: the parse needs whole JSON, and a body cut at 256 bytes mid-object does not decode at all, which would silently turn any refusal with a longer message back into an uncoded one.
- **429 is not implemented**, in either SDK. It belongs to the deferred per-namespace share (§13), and no member answers it.

**Python** carries `OverBudgetError` with a `retry_after` attribute and the same code-first check on every 503. It still has no equivalent of `IsNotServable` or `RetryAfter` as standalone helpers, so a Python caller reads the status and the `code` itself for those two.

**Merged as commit `e9088261`, released in v0.5.30 on 2026-09-20:** that 503 check also matches `over_write_budget`, and Python gains a `TooLargeError` raised by `Client._json` on any 413 (`append_too_large`, `append_too_many_rows`, or `row_too_large`) — the Python equivalent of the Go SDK's `IsTooLarge`, which already matched on the status alone and so needed no code change for `row_too_large`.

**What a caller does with `row_too_large`, specifically.** It is the one 413 a caller cannot split its way out of: the batch is already down to the offending record, and the message names that record's index. A vendoring caller whose 413 handling is "split the batch and retry the halves" must branch on the `code` before splitting, or it will halve the batch until each half is one record and then loop on that record forever. The correct action is to truncate or stub that record's content (saying so inside the record), or to fail the write to its own caller; never to retry the same bytes.
