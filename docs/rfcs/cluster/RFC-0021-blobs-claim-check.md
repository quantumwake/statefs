# RFC-0021 — Blobs: large values by claim-check, kept out of the row path

- **Decision:** Proposed 2026-09-15. **Not adopted, not built.** Three
  decisions are open (§11). Nothing here describes code that exists
  except where §2 says so and names the file.
- **Build:** ⬜ none. The only shipped pieces are the fail-fast guard from
  2026-07-02 (§2.1) and the feed's byte bound (§2.2).
- **Series:** cluster
- **Supersedes:** the parked blob-pointer proposal of 2026-07-02, an
  internal design record. This RFC keeps its core idea and
  corrects three of its assumptions against the code as it is today (§2.4).
- **Asked for by:** application and agent-client users — a request, a first contract
  sketch, product input. **The storage shape sketched is corrected here** (§2.4):
  it would have lost blobs on failover.
- **Verified against:** main `65e50e79` (v0.5.25) and the group chart,
  2026-09-15.

## Summary

statefs stores rows. Callers also need to keep files — tool output, logs,
diffs, uploaded artifacts — that are too large to be rows. This RFC proposes
that a file's bytes never enter the row path: the caller streams the file to
the member, which writes it straight to object storage under a prefix the
whole replication group shares, records it in the directory, and answers a
pointer string. The caller then appends an ordinary row carrying that pointer.
The WAL, memtable, parquet blocks, the replica feed and DuckDB only ever see a
short string.

Reading the code for this RFC turned up **two risks in the engine today**,
with or without blobs (§2.2, §2.3). They are the most urgent part of this
document, and the fix for the first does not wait on any decision.

---

## 1. The problem in one paragraph

A row is resident several times over on its way to disk: decoded from the
request, held as a `types.Record`, encoded into a WAL buffer, kept in the
memtable, copied at seal, and built whole into a parquet block in memory.
That is right for rows of hundreds of bytes. For a multi-megabyte value it
multiplies memory, drags the bytes through every columnar scan that never
wanted them, and — §2.2 — can stop replication. Files are the wrong shape for
rows; the question is only what the right shape is.

## 2. What exists today (as found in code)

### 2.1 The one shipped piece: a guard against raw binary

`pkg/engine/validate.go` rejects a record field whose Go type is a byte slice
(`[]byte`, `json.RawMessage`, any named `[]uint8`) with
`ErrBinaryUnsupported`, checked once at `Append`/`AppendAt`, so it covers the
HTTP member, replica apply and direct embedders. It exists because the WAL
codec has no bytes tag — its tags are `Null`, `String`, `Int64`, `Float64`,
`Bool` and `Vector` (`pkg/wal/codec.go`) — and a byte slice used to be
silently rendered as a decimal string. The parquet writer's `inferType`
(`pkg/parquet/writer.go`) likewise maps anything unrecognised to string.

**The guard does not bound size.** A base64-encoded file is a string. It
passes, and travels the whole row path.

### 2.2 Risk found while checking: one large batch can stall replication

**Status: fixed (SR-7).** The feed now caps each shipped message at
`MaxBatchBytes` (default 2 MiB) as well as by rows, and both ends set the
gRPC message limit to `MaxMessageBytes` (16 MiB) (`replication/server.go`,
`replication/limits.go`). The text below records the risk as found on
2026-09-15.

Independent of blobs. **Found by reading the code,
not yet reproduced on a rig.**

- The member accepts an append body up to **8 MiB**
  (`node/cmd/statefs-member/main.go`, `POST /api/v1/state/{ns}`,
  `http.MaxBytesReader(w, r.Body, 8<<20)`).
- The replica feed ships rows in batches bounded **by row count only** —
  `MaxBatch`, default **4096** (`replication/server.go`). Nothing bounds a
  batch's bytes.
- The replica dials the primary with `grpc.NewClient` and **no call options**
  (`node/loops.go`, `node/bootstrap.go`), so it receives with grpc-go's
  default of **4 MiB** per message.

So any single `FeedEntry` whose encoded rows exceed 4 MiB is refused at the
replica with `ResourceExhausted`. Two ordinary ways to produce one: a single
append of large rows near the 8 MiB body cap, or a replica catching up through
up to 4096 rows averaging over ~1 KiB. Seventeen rows of 256 KiB in one batch
already cross 4 MiB.

If the reading is right, the failure repeats: the follower reconnects at the
same position, the primary builds the same oversized batch, and replication
for that namespace makes no progress.

```mermaid
sequenceDiagram
  autonumber
  participant C as caller
  participant P as primary member
  participant R as replica member
  C->>P: POST /api/v1/state/{ns}  (body ≤ 8 MiB)
  P->>P: WAL append · memtable
  R->>P: Subscribe(from position)
  P->>P: cursor.Next(MaxBatch = 4096 rows)
  Note over P: bounded by rows, not bytes
  P-->>R: FeedEntry(AppendBatch) larger than 4 MiB
  R--xR: gRPC receive limit (4 MiB default) → ResourceExhausted
  R->>P: reconnect · Subscribe(same position)
  P-->>R: the same oversized batch
  Note over R: no progress for this namespace
```

**Proposed fix, separable from blobs, small:** bound each feed batch by
encoded bytes as well as rows (stop filling at, say, 2 MiB; a single row
larger than the bound ships as a batch of one), and set the replica's receive
limit explicitly above the largest row the member will accept, so the two
limits are chosen together rather than one being a library default.
**First step: reproduce it on kind** (§10, item 1).

### 2.3 Risk found while checking: large strings pay the full amplification

Also independent of blobs. The parked proposal put a 100 MiB value at roughly
0.5 GiB of transient memory; the member's 8 MiB body cap keeps a single
request far below that, so **at today's limits this is a performance cost,
not an out-of-memory vector.** But nothing stops a caller writing
multi-megabyte strings routinely: each is resident several times during
append and seal, lands in parquet blocks, and is read by every scan of that
column. `MemtableMaxBytes` (`pkg/engine/wal_engine.go`) bounds accumulation,
not a single row.

Today statefs relies on callers to keep values small. A caller
that does not slows its own namespace and, per §2.2, may stop its
replication.

### 2.4 Three assumptions in the earlier sketches that the code does not support

| Earlier sketch said | What the code and chart say | Consequence |
|---|---|---|
| "Storage: the S3 tier under `<namespace>/blobs/<sha256>`", i.e. under the member's own tier | **Every member offloads under its own prefix**, `statefs/{group}/{instance}` — set in `deploy/charts/statefs-group/values.yaml` ("EVERY member — leader or replica — offloads its OWN blocks under its OWN prefix"), and read from `S3_PREFIX` in `node/cmd/statefs-member/main.go`. | A blob written under the primary's prefix would exist on the primary only. **After a failover the promoted replica could not serve it.** §6.2 puts blob objects under a **group** prefix instead. |
| "`DeleteNamespace` is a prefix delete" | The tier interface `types.TierStorage` (`pkg/types/types.go`) has `Write`, `Read`, `Delete`, `Exists`, `Size` — **no list, no prefix delete**. `DeleteNamespace` (`pkg/engine/namespace.go`) deletes blocks one at a time from the list the manifest returns. | Blobs must be recorded somewhere enumerable. §6.1 records them in the directory. |
| "A pointer is just a string, so nothing on the transport changes" | True for the row. But the member's write gate reads the body whole and MACs its SHA-256 (`pkg/ticket/verifier.go`, `CheckMAC(..., sha256(body), ...)`). Reusing it as-is would buffer the entire blob in memory. | The upload binds the MAC to a **declared** digest and verifies it against the stream (§6.5). |

What does hold: the S3 tier already streams writes (`pkg/tier/s3.go` `Write`
feeds an `io.Reader` to the multipart uploader), and the directory already
fans a namespace delete out to members (`cluster/pkg/api/namespaces.go`,
`tearDownNamespace`). Most of the machinery exists.

---

## 3. Goals and non-goals

**Goals**

1. Blob bytes never enter the row path: no WAL, memtable, segment, block,
   replica feed or DuckDB traffic for a blob's content.
2. No new credential: upload and download use the per-namespace tickets every
   data call already uses, so a grant decides who can read a blob exactly as
   it decides who can read a row.
3. Streaming end to end: no component holds a whole blob in memory.
4. Survives failover: a blob written through one member is readable through
   any member of its group.
5. Content-addressed and immutable: the pointer names the bytes, the bytes
   never change, duplicates within a namespace are free.
6. Bounded: a per-blob cap enforced before bytes are stored past it, plus
   per-namespace and per-tenant quotas.
7. Deleting a namespace deletes its blobs (callers asked for this in v1).

**Non-goals for v1**

- Reclaiming blobs no row references any more (§12).
- Presigned object-storage URLs (§11 Q3; recommended against).
- Small values inline as a bytes column (§11 Q1; recommended against).
- Blobs on a deployment with no object storage (§6.7).
- Range requests, resumable uploads, and blobs visible to DuckDB.
- Any change to the row codec, the replica feed format or the gRPC contract.

---

## 4. Shape — C0 to C4

### C0 — the one picture

A caller keeps files beside its rows, not inside them.

```mermaid
flowchart LR
  caller["an application or agent"]
  statefs["statefs"]
  caller -- "rows — small, queryable" --> statefs
  caller -- "files — streamed, referenced by pointer" --> statefs
```

### C1 — system context

```mermaid
flowchart TB
  portal["a web portal<br/>(browser)"]
  api["an application API ·<br/>agents"]
  dir["directory<br/>routing · identity · tickets<br/>+ blob registry (new)"]
  pg[("Postgres<br/>(directory store)")]
  member["member<br/>(data plane)"]
  s3[("object storage")]

  portal -- "ticket" --> dir
  api -- "ticket" --> dir
  portal -- "upload · download<br/>(CORS + ticket)" --> member
  api -- "rows · upload · download" --> member
  member -- "register blob (new)" --> dir
  dir --- pg
  member -- "blocks: own prefix (today)<br/>blobs: group prefix (new)" --> s3
```

### C2 — containers

```mermaid
flowchart TB
  subgraph member["member process"]
    http["HTTP data plane<br/>/api/v1/state · /api/v1/blobs (new)"]
    gate["ticket gate (existing)"]
    engine["row engine<br/>WAL · memtable · segments · blocks"]
    blobsvc["blob service (new)<br/>stream · hash · cap"]
  end
  subgraph directory["directory"]
    reg["blob registry (new)<br/>quota sums · list by namespace"]
    teardown["namespace teardown (existing)"]
  end
  s3own[("S3<br/>statefs/{group}/{instance}/…<br/>blocks")]
  s3grp[("S3<br/>statefs/{group}/blobs/…<br/>blobs")]

  http --> gate
  gate --> engine
  gate --> blobsvc
  engine --> s3own
  blobsvc --> s3grp
  blobsvc -- "register · quota check" --> reg
  teardown -- "list + delete blobs" --> reg
  teardown -- "delete objects" --> s3grp
```

The important line is the one that is **absent**: `blobsvc` never calls
`engine`. A blob upload cannot reach the WAL, the memtable or a block.

### C3 — the blob service on an upload

```mermaid
flowchart LR
  req["PUT /api/v1/blobs/{ns}/{sha256}"] --> auth["ticket check<br/>MAC over the declared sha256"]
  auth --> pre["before reading the body<br/>· Content-Length ≤ cap<br/>· quota headroom (directory)<br/>· already registered → 200"]
  pre --> stream["stream to S3 group prefix<br/>running sha256<br/>hard stop at the cap"]
  stream --> verify{"computed = declared?"}
  verify -- "no" --> abort["delete the object<br/>400"]
  verify -- "yes" --> register["register in the directory"]
  register --> answer["201 {pointer, sha256, bytes, content_type}"]
```

### C4 — the code this would add or change

| Where | What | New / changed |
|---|---|---|
| `pkg/blob` | streaming writer with running hash and hard cap; pointer format | new |
| `pkg/ticket` | verify a MAC over a declared digest, beside `VerifyRequest` | new function |
| `node/cmd/statefs-member` | `PUT`, `GET`, `HEAD /api/v1/blobs/{ns}/{sha256}`; CORS entries; a second S3 tier handle on the group prefix; an upload concurrency limit | new routes |
| `cluster/pkg/postgres/schema.sql` | `statefs_cluster_blob (namespace, sha256, bytes, content_type, object_key, created_at)`, primary key `(namespace, sha256)` | new table |
| `cluster/pkg/api` | member-only `register` / `lookup` routes under the cluster credential; quota sums; blob deletion inside `tearDownNamespace` | new routes, changed teardown |
| `deploy/charts/statefs-group` | a `blobPrefix` value, default `statefs/{group}/blobs` | new value |
| WAL codec, parquet writer, replica feed, gRPC, query | unchanged | — |

---

## 5. The pointer

`blob://<namespace>/<sha256>` — an ordinary string in whatever column the
caller chooses (for example a `blob_ref` column). About 110 characters with a UUID
namespace.

- **Content-addressed.** The name is the hex SHA-256 of the bytes. The same
  bytes uploaded twice to one namespace are stored once.
- **Namespace-scoped.** The same bytes in two namespaces are two objects.
  That costs duplicate storage across namespaces and buys two things: a
  namespace delete never asks whether another namespace still needs an
  object, and a grant on one namespace never exposes another's blob.
- **Immutable.** No overwrite. A changed file is a new pointer.

---

## 6. Design

### 6.1 Where the bytes and the records live

| What | Where | Why there |
|---|---|---|
| Blob bytes | object storage, `statefs/{group}/blobs/<namespace>/<sha256>` | one prefix the whole group reads, so failover changes nothing; content addressing makes concurrent writes of one key write identical bytes |
| Blob record (size, type, key) | the directory's Postgres, `statefs_cluster_blob` | the directory is already the cluster's durable, shared metadata; member manifests are per member and would be lost or divergent across a failover |
| Row carrying the pointer | the namespace, like any row | unchanged |

### 6.2 Why a group prefix, not the member's own

Blocks are per member because each member seals its own copy of the rows it
replicated; two members' blocks for one namespace are different files. A blob
is not like that: there is exactly one correct set of bytes for a digest, and
nothing about it depends on which member received it. So blobs go under a
prefix every member of the group shares. A write by any member is readable by
every member, and a promoted replica needs nothing copied.

The object key is also stored in the registry row, so a blob stays readable if
its namespace is later repinned to a different group: reads go to the key that
was recorded, not to a key recomputed from the current group.

### 6.3 Upload

```mermaid
sequenceDiagram
  autonumber
  participant C as caller
  participant D as directory
  participant M as member
  participant S as object storage
  C->>C: sha256 of the file
  C->>D: GET /auth/ticket?ns=…&verbs=write
  D-->>C: write ticket
  C->>M: PUT /api/v1/blobs/{ns}/{sha256}<br/>Content-Length · Content-Type<br/>MAC over (method, path, sha256, ts, nonce)
  M->>M: verify ticket and MAC — body not read yet
  M->>M: Content-Length above the per-blob cap → 413
  M->>D: registered already? · quota headroom?
  D-->>M: 200 existing → answer the pointer<br/>or 507 over quota
  M->>S: stream body, hashing as it goes,<br/>hard stop at the cap even if Content-Length lied
  M->>M: computed sha256 = declared?
  alt mismatch, short body, or over the cap
    M->>S: delete the object
    M-->>C: 400 / 413
  else match
    M->>D: register (ns, sha256, bytes, content_type, object_key)
    M-->>C: 201 {pointer, sha256, bytes, content_type}
  end
  C->>M: POST /api/v1/state/{ns}  [row with blob_ref = pointer]
```

What the order guarantees, each asked for or implied:

1. **Refusal before bytes flow.** An oversized `Content-Length` or a namespace
   over quota is refused before the body is read, so a browser hears it before
   it uploads.
2. **A pointer only for bytes that are stored, verified and registered.** The
   registry row is written last. A caller can never cite a blob that is not
   there.
3. **No buffering.** The MAC covers a declared digest (§6.5), so the member
   streams.

**One failure to name:** if the member writes the object and then fails to
register it (directory unreachable), the object exists with no record. The
upload answers an error and the caller retries; the retry writes the same key
with the same bytes and registers. An object that is never retried is an
orphan the registry does not know about — bounded by one blob per failed
upload, reclaimed by the sweep in §12.

### 6.4 Download

```mermaid
sequenceDiagram
  autonumber
  participant C as caller
  participant D as directory
  participant M as any member of the group
  participant S as object storage
  C->>D: GET /auth/ticket?ns=…&verbs=read
  D-->>C: read ticket
  C->>M: GET /api/v1/blobs/{ns}/{sha256}  (ticket)
  M->>M: verify ticket (read)
  M->>D: lookup (ns, sha256) → object_key, bytes, type
  D-->>M: record · or 404
  M->>S: open reader on object_key
  M-->>C: 200 stream · Content-Type · Content-Length<br/>ETag = sha256 · Cache-Control: immutable
  Note over M,C: HEAD answers the same headers without a body
```

Reads go through the member rather than a presigned URL (§11 Q3), so the
ticket — and therefore the grant — decides access, exactly as for rows. The
member streams. Re-hashing on read is off by default (the object is
content-addressed and immutable) and available as a configuration for
integrity checks. The directory lookup is small and cacheable per member,
because a registry row never changes once written.

### 6.5 Why the MAC binds a declared digest

The existing write gate reads the body whole and MACs its SHA-256
(`pkg/ticket/verifier.go`). For a 64 MiB blob that is 64 MiB in memory per
request — the thing this RFC exists to avoid. The MAC function already takes a
digest rather than bytes, so the upload route passes the digest the caller
declared in the path. The binding is not weaker: a caller who declares one
digest and streams different bytes is caught when the member's running hash
disagrees, and nothing is registered. The row routes keep their body MAC
unchanged.

### 6.6 Deleting a namespace

```mermaid
flowchart TB
  del["DELETE namespace<br/>(operator or the creating application)"] --> td["tearDownNamespace (directory, existing)"]
  td --> fan["fan out to members:<br/>drop rows and blocks (existing)"]
  td --> list["list the namespace's blobs<br/>from the registry (new)"]
  list --> objs["delete each object (new)"]
  objs --> rows["delete the registry rows (new)"]
  fan --> unpin["unpin, sweep grants (existing)"]
  rows --> unpin
```

The directory already owns the namespace delete, so blob deletion joins it
there rather than in each member. It follows the teardown's existing rule: a
partial failure answers 502 with the per-step outcome and leaves what failed in
place for a retry, rather than claiming a delete that did not happen.

### 6.7 Deployments without object storage

A member with no S3 tier has no store its group shares. Rather than write
blobs to one member's disk and lose them on failover, v1 answers the blob
routes with **501 Not Implemented** there, naming the reason. kind runs MinIO,
so development and the drills are unaffected.

---

## 7. Limits and quotas

| Boundary | Limit | Enforced where | Status |
|---|---|---|---|
| Row append body | 8 MiB | member (`MaxBytesReader`) | exists |
| Replica feed message | 16 MiB send and receive (`MaxMessageBytes`) | both ends of the feed (`replication/limits.go`) | exists — fixed since §2.2 |
| Feed batch | 4096 rows and 2 MiB (`MaxBatchBytes`) | `replication/server.go` | exists — fixed since §2.2 |
| WAL record | 256 MiB sanity bound | `pkg/wal/wal.go` `maxRecord` | exists (corruption guard, not a budget) |
| Memtable | `MemtableMaxBytes` | engine | exists (accumulation, not one row) |
| **Per blob** | **Q4** — proposed 64 MiB | member, before and during the stream | proposed |
| **Per namespace, blob bytes** | **Q4** — proposed 10 GiB | member, from the registry | proposed |
| **Per tenant, blob bytes** | **Q4** — proposed 100 GiB | member, from the registry | proposed |
| Concurrent uploads per member | proposed 8 | member | proposed (§8) |

A quota check is one indexed sum in Postgres. Two uploads racing can each see
headroom and together overshoot by at most one blob; v1 accepts that rather
than serialising uploads per namespace.

---

## 8. Effect on engine performance

This was asked as a direct question, so it gets its own section.

**On the row path: none, by construction.** Nothing in the WAL, memtable,
seal, compaction, parquet writer, replica feed or query path changes. A row
carrying a pointer carries a string of about 110 characters.

**On a member serving blobs: new, bounded work on a separate path.**

| Cost | Bound | Why it stays off the row path |
|---|---|---|
| Memory per upload | the S3 uploader's in-flight parts — **see the note below** | streamed; never assembled |
| CPU per upload | one SHA-256 pass | on the request's goroutine; no engine lock |
| Directory calls per upload | two small ones (check, register) | the row path makes none |
| Object-storage egress | the blob's size | shares the S3 client with block offload — see below |

**Memory is bounded, but not small by default, and worth stating exactly.**
The S3 tier builds its uploader with the SDK's defaults
(`manager.NewUploader(cfg.Client)` in `pkg/tier/s3.go`): 5 MiB parts, 5
uploaded in parallel. For a stream the SDK cannot seek, each in-flight part is
held in memory, so **one upload can hold about 25 MiB**. At the proposed limit
of 8 concurrent uploads that is about 200 MiB, against a member
with a **2 GiB** memory limit. v1 therefore
gives blob traffic its own uploader with **2 parts in parallel** — about 10 MiB
per upload, 80 MiB at the concurrency limit — and leaves block offload's
uploader as it is.

**The other contention risk is network and the S3 client's
connections**, which blob traffic would share with block offload on the same
member. v1 caps concurrent uploads per member (proposed 8) so a burst queues
instead of starving offload, and gives blob traffic its own S3 client so the
two do not draw from one connection pool. Those two limits, with the per-blob
cap, are what keep row serving predictable under blob load. §10 item 5
measures it rather than asserting it.

**Explicitly out, because each would harm performance:** a bytes column type
(Q1's alternative), raising the gRPC limit so the feed can carry large values,
and exposing blob content to DuckDB. Each puts large values back into paths
built for small ones.

---

## 9. Invariants

- **I-B1** Blob bytes never enter the WAL, memtable, segment, block, replica
  feed or query engine.
- **I-B2** A pointer is answered only after the object is written, its
  computed digest equals the declared one, and the registry row exists.
- **I-B3** Upload and download are authorised by the per-namespace tickets
  rows use. No new credential, no presigned URL.
- **I-B4** No component holds a whole blob in memory.
- **I-B5** Blobs are immutable. No overwrite.
- **I-B6** A blob written through any member of a group is readable through
  every member of that group, including after a failover.
- **I-B7** Deleting a namespace deletes its blob objects and registry rows, or
  reports which it could not.
- **I-B8** An upload over the per-blob cap is refused before bytes are stored
  past the cap, whether or not `Content-Length` was honest.

## 10. Test plan

1. **Reproduce §2.2 before any blob code.** A kind drill appends 32 rows of
   256 KiB and asserts the replica's head reaches the primary's within a
   heartbeat window. It was expected to fail before the fix; the
   byte-bounded batch, now built (§2.2), makes it pass.
2. **Unit:** the stream writer stops at the cap under a lying
   `Content-Length`; a digest mismatch deletes the object and registers
   nothing; an existing blob answers 200 without re-uploading; the declared-
   digest MAC refuses a changed method, path, digest or replayed nonce.
3. **Store:** registry list and delete by namespace; quota sums under
   concurrent inserts.
4. **Kind drill `smoke-blobs-kind`:** upload with a write ticket, download
   with a read ticket; a seat without a grant refused both; an oversized
   upload refused before bytes flow; a mismatched digest refused; **upload
   through the primary, fail it over, download through the promoted replica**
   (I-B6); a namespace delete removes the object from MinIO and the registry
   rows; and the replica feed's shipped byte count does not move during an
   upload (I-B1, measured).
5. **Performance:** append latency and seal time on a namespace, before and
   while a second client uploads 64 MiB blobs to the same member at the
   concurrency limit. Recorded as a table in the PR.

## 11. Decisions needed

| | Question | Recommendation | Reason |
|---|---|---|---|
| **Q1** | Every blob a pointer, or small values inline as a bytes column? | **Every blob a pointer** in v1 | A bytes column changes the WAL codec, the parquet writer and DuckDB, and reopens §2.3 for every caller. One path is easier to bound and to reason about. |
| **Q3** | Reads proxied through the member with the ticket, or presigned object-storage URLs? | **Proxied** | A presigned URL is a credential the ticket and the grant do not govern: it outlives a revoked grant, cannot be narrowed to a verb, and exposes the bucket layout. |
| **Q4** | Per blob / per namespace / per tenant | **64 MiB / 10 GiB / 100 GiB**, operator-configurable | 64 MiB covers tool output, logs and diffs with room; the namespace and tenant numbers bound storage fill without touching normal use. Defaults, not constants. |

Q2 (reclaiming unreferenced blobs) is technical and recorded in §12.

## 12. Future work

- **Sweep.** A blob stays until its namespace is deleted even if no row points
  at it, and §6.3 names one way an unregistered object can be left behind. A
  periodic sweep can reclaim both.
- **Blobs without object storage** (§6.7).
- **Range requests and resumable uploads.**
- **The same claim-check for other large messages.**

## 13. Staging

```mermaid
flowchart LR
  s0["0 · shipped<br/>binary guard"] --> s1["1 · feed byte bound<br/>reproduce §2.2 · fix · drill"]
  s1 --> s2["2 · decisions<br/>Q1 · Q3 · Q4"]
  s2 --> s3["3 · registry + group prefix<br/>schema · routes · quotas"]
  s3 --> s4["4 · member blob routes<br/>stream · MAC · cap"]
  s4 --> s5["5 · namespace delete<br/>failover drill · perf table"]
  s5 --> s6["6 · release"]
```

**Stage 1 did not depend on the decisions, and it is now built** (§2.2).
