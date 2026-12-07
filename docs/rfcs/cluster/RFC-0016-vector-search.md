# RFC-0016 — Vector search: vector stores as namespaces

- **Decision:** Adopted 2026-09-13 for §5 (A first, then B, C between), §6
  (the design of A), and §7 (the ports and contracts, binding for every
  index type); the problem is in §0, and the order was decided at the
  second reading (2026-09-11), which keeps C in scope. Draft for §4
  B and C and for §9 Q2 and Q5 to Q8, each open until its step comes.
- **Build:** ✅ A built and shipped in v0.5.18 (`pkg/index/vector_index.go`,
  the change); 🔷 B and C decided in shape, not built; §7 built, except
  `Traverse` and its route (§7.3, §7.4).
- **Origin:** PROPOSAL 2026-09-09; second reading 2026-09-11.
  Extends [RFC-0010](RFC-0010-indexes-and-native-query.md) D1 and
  [P15](../../phases/P15-indexing.md) with a `vector` index type. Assumes
  the 2026-09-09 index decisions: an index is a cache of the rows, fed by
  the tap on the append path, rebuilt by replaying the WAL and the
  archived blocks; one store per namespace; no index parity between
  members, only WAL parity.

## 0. The problem (2026-09-09)

statefs needs vector support. The product stores vector representations
of its rows and searches them. Each vector store is its own namespace or
sub-namespace, at both sizes the product has: a single conversation of a
few hundred messages, and a corpus of an entire chat history of a couple
of thousand. The vector store is the primitive to design around, not a
column index bolted onto a key-value structure. The design goals: complete
support, good speed, the simplest design that fits the existing
architecture, and steps that add to one another rather than rewrite.

Second reading (2026-09-11): advanced vector search, knowledge-graph
and vector-graph search, and search that reaches hundreds of thousands to
millions of sessions, which means namespaces that summarise other
namespaces.

## 1. The need, precisely

- **A vector store is a namespace.** The product creates a namespace
  whose rows carry a vector column beside whatever else the row needs: the
  text, a reference to the source row, labels. One store per conversation
  or per corpus, named by the product (`conversation-123.vectors` or the
  like; the directory has no namespace hierarchy, so a "sub namespace" is
  a naming convention). The engine does not care what else the row holds.
- **Sizes.** A conversation is hundreds of rows. A corpus, an entire chat
  history, is a few thousand. The design must be comfortable at tens of
  thousands and must not fall over at hundreds of thousands. There are a
  million such namespaces on a cluster, most of them idle.
- **Search.** A query vector, a count `k`, and an optional filter, against
  one namespace, answering positions with scores. Rows come from the
  positional fetch (`GET /api/v1/state/{ns}/rows`). The engine never
  joins namespaces; search across them is a composition of per-namespace
  searches, planned one layer up (§1.1).
- **The engine never embeds.** The client computes the vector and writes
  it as a column. The index records which model produced it and refuses a
  query from a different one, because nearest neighbours across two
  embedding spaces are silently meaningless.

Inherited invariants: positions are the currency; the index is declared
on the namespace; the index is a rebuildable cache of the rows; nothing
about it travels between members.

### 1.1 Scale: sessions, summaries, and search across millions

A search must reach hundreds of thousands of sessions, and in time
millions. Fanning out to every session is not a design: it opens and
scans every namespace. The design is **two-stage retrieval over summary
namespaces**, which the per-namespace primitive already admits.

- A **summary namespace** holds one row per session, or per topic within
  a session: a vector, a reference to the source namespace, and whatever
  labels the product filters on. It is written by the product, since the
  engine never embeds, and it is a namespace like any other.
- A search runs against the summary namespace first, takes the top
  sessions, and descends into those few with exact searches. Filters on
  labels apply at the summary stage, where they are cheapest. This is the
  shape of an inverted-file index with the sessions as its lists, and it
  keeps a million idle sessions cold.
- Summaries can stack: a namespace summarising summary namespaces is one
  more level of the same thing.

Three sizes therefore exist, and they want different structures:

| Namespace | Rows | Structure |
|---|---|---|
| a session | hundreds to a few thousand | exact (A) |
| a summary, a graph | hundreds of thousands to millions | disk-resident approximate (B), required, not optional |
| in between | tens of thousands | exact, or an in-memory graph while loaded (C) |

Who produces summaries is the product today. The engine feature that
lifts that later is a **derived namespace**: a declared consumer of one
or more namespaces' feeds that writes into another namespace, with the
product supplying the function. It is recorded in §9 and not built here.

### 1.2 Graph search and vector-graph search

A knowledge graph in statefs is rows: a node is a row, an edge is a row
naming its source, its target, and its relation. Nothing in the engine
needs to know which is which.

- **Adjacency is a hash index.** An index on the edge's source column
  answers "edges out of this node"; one on the target answers "edges into
  it". A hop is two lookups and a positional fetch. A composite key on
  source plus relation narrows a hop to one relation (§9, Q6).
- **Traversal belongs on the member.** A k-hop walk as k round trips is
  the wrong cost; a bounded breadth-first walk over the hash indexes,
  with a hop limit and a visited set, is one call (§7.3). It is a
  composition over `PointIndex` and the positional fetch, not a new
  index type.
- **Vector-graph search** is a seed, an expansion, and a rerank: nearest
  neighbours give the starting nodes, the walk expands them along edges,
  and the result is reranked by similarity, hop count, or both. Every
  part exists once the pieces above do.
- **Edges across namespaces** carry a row reference: a namespace and a
  position. A position is stable for the life of the row, and an edge is
  what makes the one exception matter: a truncate at a fork reassigns the
  positions above it. Until RFC-0007 settles row identity, an edge into a
  namespace that can fork should reference a client-assigned id column
  with a hash index on it, not a position (§9, Q7).

## 2. How vector search works

Every method answers the same question, the `k` stored vectors closest
to a query under a metric (cosine, dot product, Euclidean), through the
same four steps. The methods differ only in the first.

1. **Candidate generation.** Which stored vectors to compare. Exact search
   compares all of them; approximate methods walk a structure to visit a
   fraction, trading recall for speed.
2. **Distance.** The metric against each candidate. This is the hot loop,
   bound by memory bandwidth, which is why compressed vectors matter.
3. **Top-k.** A heap of the best `k`.
4. **Rerank and filter.** Recompute survivors on full-precision vectors if
   distances used compressed ones. Apply a filter either before the search,
   by restricting candidates, or after, by oversampling.

Recall, the fraction of true neighbours returned, is the quality measure.
Exact search has recall one; everything else is a dial.

| Family | Candidates | Build and insert | Memory | Filtering | Wins when |
|---|---|---|---|---|---|
| **Flat** | every vector | none; append only | the vectors | trivial: scan only the allowed positions | sets up to tens of thousands; also the rerank stage for every other method |
| **Quantization** (scalar, product, binary) | not a method; compresses vectors so any method compares more per second | codebook trained on a sample, order dependent, rebuildable | 4x to 32x smaller | unchanged | vectors exceed memory, or bandwidth is the limit |
| **Inverted file (IVF)** | k-means centroids; probe the nearest clusters, scan their lists | training on a sample; inserts append to a list; recall drifts as data leaves the training distribution | centroids plus lists, disk friendly | post-filter within probed lists | large sets on disk, classically paired with product quantization |
| **Graph** (HNSW, Vamana/DiskANN) | walk a navigable graph toward the query | expensive build; online inserts mutate the graph; deletes are tombstones then rebuild | vectors plus neighbour lists, resident (DiskANN moves the graph to SSD with compressed vectors in memory) | pre-filtering breaks connectivity; oversample and post-filter, or a filtered variant | best recall per millisecond in memory, past roughly a hundred thousand vectors |
| **Trees, hashing** (Annoy, LSH) | projection forests or hash buckets | immutable once built | mapped from disk | poor | read-only sets; largely superseded |

Two facts cut across every approximate method. None takes inserts well:
IVF degrades, graphs mutate and cannot delete, codebooks and trees are
fixed at build. And none is deterministic across insertion orders, which
does not matter here because the index is rebuildable.

**The primitive.** Every production vector store (Lucene and so
Elasticsearch, Milvus, LanceDB, Qdrant) resolves the insert problem the
same way. Vectors live in **immutable segments**, each carrying a
structure built once over a fixed set. New vectors go to a **mutable
tail** searched flat. A search **fans out** over every segment and the
tail and **merges the per-segment top-k**. Background **merging** folds
small segments into larger ones and rebuilds the structure over the
merged set, paying the build cost off the write path. Lucene keeps one
graph per segment and merges by copying the largest graph and inserting
the rest.

That is a vector store: vectors addressed by row, a structure per segment
chosen by segment size, a flat tail, a merge policy, and a fan-out search.
It is not a key-value index. Pebble, chosen for the hash and btree types,
can hold vectors by position but is not the store. And the shape is
statefs's own: a WAL tail feeding sealed blocks keyed by position range
is a segment store, and its parity is the WAL order.

## 3. Measured baseline

Exact scan, float32, 1536 dimensions (the common embedding width), one
goroutine, a plain Go loop with no SIMD, on a development laptop,
2026-09-09:

| Vectors | Bytes | Exact scan |
|---|---|---|
| 2,000 | 12 MB | 3.3 ms |
| 20,000 | 123 MB | 27 ms |
| 200,000 | 1.2 GB | 294 ms |

At the sizes in §1 an exact scan is a few milliseconds. Scalar
quantization to int8 cuts bandwidth four times before any structure is
needed. A graph earns its cost at the bottom row, not the top.

## 4. Proposals

### A. Exact store, segments aligned to blocks

Per sealed block, a sidecar file of raw float32 vectors in position
order. Tail in memory, fed by the tap. Search scans every sidecar and the
tail into a top-k heap. No build, no merge, no library.

- Write path: the tap decodes the column to float32 (normalised for
  cosine) and appends to the tail. At block seal the tail's rows for that
  block become the sidecar.
- Read path: fan-out over sidecars through the page cache, then the tail.
  A filter is a sorted position set; the scan visits only those.
- Memory: the tail only, bounded by the active segment, so by the same
  rotation and the same idle-namespace unload that bound the memtable.
- Truncate at a fork: delete the sidecars past the fork, drop the tail,
  replay. Compaction: sidecars are keyed by position range, so a merged
  block changes nothing (P15 §2).
- Rebuild: the sidecar names are the marker. Replay from the last one.

### B. Segmented approximate store, disk-resident

A, plus a structure inside each sidecar that lets a search skip most of
it, for the namespaces that hold hundreds of thousands to millions of
vectors (§1.1). Two shapes fit immutable segments:

- **Partitioned sidecars with a shared codebook** (the inverted-file
  shape). A set of centroids is trained once from a sample and kept per
  index epoch. Each sealed sidecar stores its vectors grouped by nearest
  centroid, with a small table of where each group starts. A search
  probes the few nearest centroids in every sidecar and scans only those
  groups, reading them through the page cache. Nothing is resident but
  the centroids, nothing is merged, and a new sidecar is written by the
  same seal that writes A's. Recall drifts as the data leaves the
  training sample; retraining is a new epoch and a rebuild, which P15
  already has. Scalar quantization inside the groups is the first speed
  move after this.
- **A graph per merged segment** (the Lucene shape). Sidecars are folded
  into larger segments by a background merge and a graph is built over
  each. Best recall per millisecond, at the cost of a merge policy,
  resident graphs while loaded, and build time on every merge.

The first is recommended for B: it composes over immutable segments with
no merge, lives on disk, and bounds memory on a member that must hold
many such namespaces. The choice is confirmed by a measured benchmark on
the summary namespace's real vectors before B is built.

### C. An in-memory graph per loaded namespace, over A

A, plus a graph (HNSW, pure Go) held in memory for each loaded namespace.
Built from A's sidecars and tail when the namespace loads, fed by the
same tap on append, dropped on unload, never written to disk. A cache of
a cache; nothing in A changes.

- Fast at any size once loaded, and the simplest addition to A.
- Filtering: a selective filter scores the filtered positions flat, which
  is A's scan; the graph answers the unfiltered case.
- Truncate at a fork: drop the graph, rebuild from A after A truncates.
- Costs: the graph is rebuilt on every load, which is milliseconds at
  thousands of vectors and seconds at hundreds of thousands; graph memory
  per loaded namespace; recall below one on the graph path; one pure Go
  dependency.

### D. An external vector database fed from the replica feed

Rejected before comparison. The core is an embeddable library; a search
that needs a second service beside every member is not a capability of
statefs.

### Comparison

| | A exact, block aligned | C in-memory graph over A | B segmented approximate |
|---|---|---|---|
| Recall | 1 | tunable, below 1 on the graph path | tunable, below 1 on graph segments |
| 2,000 vectors | ~3 ms | under 1 ms | ~3 ms (flat, under threshold) |
| 20,000 | ~27 ms | under 1 ms | ~27 ms, or a few ms if merged |
| 200,000 | ~300 ms | a few ms | a few ms |
| Memory per loaded namespace | tail only | tail plus the graph | tail, plus graphs for large segments |
| Write path | float32 decode and append | same, plus a graph insert | same |
| Build | none | on load, from A's files | at merge, off the write path, persisted |
| Filtering | exact and free | selective filter goes flat, else graph | oversample, fall back to flat |
| Truncate | delete files | A's truncate, then rebuild the graph | delete files, rebuild touched segments |
| Persistence | sidecars | none beyond A | graph inside each segment |
| Dependency | none | one pure Go library | the same library |
| Code | small | small on top of A | medium |
| Additive | base | yes, over A | yes, over A and C |

## 5. Recommendation

**Build A, then B, with C as the in-between. Each is additive.**

- **A first**, because it is the durable store everything else is built
  from: the sidecars, the tail, rebuild, truncate, the exact path, and
  the filter path. It is the whole answer for sessions.
- **B second**, because the summary layer (§1.1) needs it from the day a
  summary namespace exists, and that is what makes search across a
  million sessions possible at all. The partitioned-sidecar shape adds a
  codebook per epoch and a group layout inside the sidecar A already
  writes; the search fans out over the same files.
- **C where it earns it**: an in-memory graph per loaded namespace, built
  from A's files on load, fed by the same tap, never persisted. Right for
  the tens-of-thousands middle, where a full build on load is
  milliseconds and B's codebook is more machinery than the size wants.
- **Graph search** rides on the hash index that exists today and on the
  member-side traversal in §7.3, so it can be built before, after, or
  beside B.

Int8 scalar quantization in the sidecar, with float32 rerank, is a format
change available at any step and the first move if bandwidth rather than
structure is the limit.

## 6. Design of A

### 6.1 Declaration

On the namespace record, beside the other index types (P15 §1), at birth
or by `PATCH /namespaces/{ns}/indexes`:

```json
{"indexes": [{
  "name": "by_embedding", "type": "vector", "column": "embedding",
  "dimensions": 1536, "metric": "cosine", "model": "text-embedding-3-small"
}]}
```

- `dimensions` is required and positive. `metric` is one of `cosine`,
  `dot`, `l2`. `model` is a free string the client chose; it is compared
  for equality and never interpreted.
- Several vector indexes on one namespace are allowed, for example two
  models over the same rows. Each has its own files.

### 6.2 The row

The column arrives as whatever the transport decoded: a JSON array over
HTTP, a `[]float64` or `[]float32` from the Go SDK. **It is translated
once, at the engine's edge, and never again** (2026-09-11: each decode
costs CPU). `Validate`, which
runs before the WAL append, canonicalises the declared column to
`[]float32` in place. From there the engine carries floats as bytes:
`ColumnTypeVector` in `pkg/types`, a `tagVector` in the WAL codec (a
memcpy, and the replica feed uses the same codec, so a replica receives
floats too), and a byte-array column in parquet whose file metadata names
the vector columns so the reader hands `[]float32` back. Replay therefore
returns the same floats the tap saw, with no parse in between.

Blocks and WAL files written before the type existed hold the column as
JSON text; replaying such a row is the one place text is still parsed,
and it goes away as those blocks are rewritten.

- A row without the column is not a vector row. It is skipped and
  counted, as every index skips a missing column; a store may hold
  metadata rows.
- A row whose column is present but is not an array of `dimensions`
  numbers **is refused at append**. A vector store with a wrong-length
  vector is a product bug, and skipping it silently hides it. This is the
  one place an index rejects a write, and it is proposed as a decision
  (§9, Q1).

### 6.3 Files

```
<ns>/index/<name>/seg-<rowStart>-<rowEnd>.vec     one per sealed block
```

Header: magic, format version, dimensions, metric, model tag, vector
count. Body: the positions of the vector rows in the block as int64, then
the vectors as contiguous float32 in the same order, normalised at write
when the metric is cosine. Written under a temporary name outside the
segment prefix and renamed into place. Read through the page cache; never
held in memory.

### 6.4 Write path

```mermaid
flowchart LR
    append["Append(records)"] --> wal[("WAL append + fsync<br/>positions assigned")]
    wal --> memtable["memtable"]
    memtable --> tap["vector tap<br/>decode → float32, normalise<br/>append to tail"]
    tap --> ack["return to client"]
    memtable -- "rotation" --> seal["seal block to parquet"]
    seal --> sidecar[("write seg-&lt;start&gt;-&lt;end&gt;.vec<br/>from the tail rows of that block")]
    sidecar --> drop["drop those rows from the tail"]
```

The tap runs inside the append call, after the fsync and before the
return, under the namespace lock, so the index never runs ahead of the
WAL and a client's own append is searchable when the call returns. The
tail holds the vectors of the active segment and nothing else. Its cost is
below what the memtable already holds for the same rows, since the
memtable keeps the JSON array as decoded `[]any`.

### 6.5 Recovery, backfill, truncate

- **Boot:** the highest `rowEnd` among the sidecars is the sealed mark.
  Replay the WAL from the next position through the tap. No other marker.
- **Backfill** (index declared on a namespace with data): for each
  existing block, read the column and write the sidecar. Parallel per
  block, resumable, and identical in outcome to an index from birth, which
  is the P15 §4 backfill oracle.
- **Truncate at a fork:** delete every sidecar with `rowStart` past the
  fork, drop the tail, replay. A sidecar straddling the fork is deleted
  and rebuilt from its block.
- **Drop the index:** delete the directory.

### 6.6 Search

On the member control surface (P15 §5), gated like every read. The full
contract is in §7.4:

```
POST /admin/index/{ns}/by_embedding/search
{"model": "text-embedding-3-small", "vector": [...], "k": 10,
 "filter": {"positions": [...]}}
→ {"hits": [{"position": 4112, "score": 0.91}, ...]}
```

As built, the member serves this route as
`POST /api/v1/index/{ns}/{name}/search`
(`node/cmd/statefs-member/index_routes.go`).

```mermaid
flowchart TB
    query["query vector, k, filter"] --> check["refuse: wrong dimensions,<br/>wrong model, k ≤ 0"]
    check --> fan["fan out"]
    fan --> s1[("seg-0000-0999.vec")]
    fan --> s2[("seg-1000-1999.vec")]
    fan --> tail["tail (in memory)"]
    s1 --> heap["top-k heap<br/>filter = sorted position set,<br/>visited only where it intersects"]
    s2 --> heap
    tail --> heap
    heap --> answer["positions with scores"]
    answer --> rows["positional row fetch"]
```

- Refusals: `dimensions` mismatch, `model` mismatch, `k` not positive.
- The filter is a sorted set of positions, typically the postings of a
  hash or bitmap lookup on the same namespace. The scan intersects it
  with each sidecar's position list and touches only the matches, so a
  selective filter makes the search cheaper, not more expensive.
- Scores are the metric's similarity, higher is closer, so the caller
  need not know which metric was declared.
- The query service wraps this as a function over one namespace later;
  the member endpoint comes first.

### 6.7 Determinism

Exact search over the same rows answers identically on every member, so
no parity oracle exists and none is needed. The only oracle is that the
live-built store answers the same as one rebuilt from the rows.

## 7. Ports and contracts

The index subsystem is one package, `pkg/index`, behind four contracts:
what the engine calls into it, what it needs from the engine, what a
reader asks it, and what the wire carries. The style follows
`node/ports.go`: an interface per seam, one default implementation, and
the engine untouched by the choice of implementation. Names are
illustrative; the rules beside them are the contract.

```mermaid
flowchart LR
    subgraph engine["engine (pkg/engine)"]
        append["appendWALLocked<br/>wal_engine.go"]
        seal["sealHead<br/>wal_view.go"]
        truncate["TruncateToFork<br/>truncate.go"]
        load["namespace load / unload"]
        read["Read<br/>read.go"]
    end
    subgraph index["index (pkg/index)"]
        maintainer["Maintainer<br/>one per loaded namespace"]
        hash["hash / btree<br/>Pebble store"]
        vector["vector<br/>sidecars + tail (+ graph)"]
    end
    subgraph member["member (node/)"]
        http["/api/v1/index/{ns}/{name}/…"]
        heartbeat["heartbeat: index state"]
    end
    append -- "Validate, then OnAppend" --> maintainer
    seal -- "OnSeal(rowStart, rowEnd)" --> maintainer
    truncate -- "OnTruncate(fork)" --> maintainer
    load -- "Open / Close" --> maintainer
    maintainer -- "RowScanner.ScanFrom" --> read
    maintainer --> hash
    maintainer --> vector
    http -- "Lookup / Range / Nearest" --> maintainer
    maintainer -- "State" --> heartbeat
```

### 7.1 Engine → index: the Maintainer

One `Maintainer` per loaded namespace owns every index the namespace
declares (P15 §2). The engine calls it at four seams, all of which exist
today.

```go
package index

// Definition is one index as declared on the namespace (P15 §1, §6.1).
type Definition struct {
	Name   string `json:"name"`
	Type   string `json:"type"`   // hash | btree | bitmap | vector
	Column string `json:"column"`

	// vector only
	Dimensions int    `json:"dimensions,omitempty"`
	Metric     string `json:"metric,omitempty"` // cosine | dot | l2
	Model      string `json:"model,omitempty"`
}

// Open builds the Maintainer for one namespace: adopts what is on disk
// under directory, then recovers every index from its own durable mark by
// replaying rows through the scanner. A definition with no files yet is
// backfilled the same way, from position zero.
func Open(ctx context.Context, directory string, definitions []Definition, scanner RowScanner) (Maintainer, error)

type Maintainer interface {
	// Validate is the only place an index may refuse a write, and the
	// only place it may change one: it runs before the WAL append, so a
	// refused batch is never durable and a canonicalised column is
	// durable in its canonical form. It is what enforces §6.2: a vector
	// column becomes []float32 here, once, or the batch is refused.
	Validate(records []types.Record) error

	// OnAppend is the tap. Called once per engine append, under the
	// namespace write lock, after the WAL fsync and the memtable append,
	// and before Append returns. firstPosition is the position of
	// records[0]. Positions at or below an index's mark are ignored, so a
	// replay that overshoots is harmless.
	OnAppend(firstPosition int64, records []types.Record) error

	// OnSeal is called after the block covering [rowStart, rowEnd] is
	// committed to the manifest. Vector writes its sidecar for that range
	// and drops those rows from its tail; the Pebble-backed types ignore it.
	OnSeal(ctx context.Context, rowStart, rowEnd int64) error

	// OnTruncate drops everything at or above fork, after the engine has
	// cut the data. Whatever cannot be dropped precisely is rebuilt by
	// replay from the scanner.
	OnTruncate(ctx context.Context, fork int64) error

	// Index answers the read port for one declared index.
	Index(name string) (Index, bool)

	// States is what the heartbeat reports (P15 §1): per index, building
	// or ready, the position built through, and the epoch.
	States() map[string]State

	// Close releases memory: the tails, any graph, the Pebble handle.
	// Called on namespace unload. Nothing durable happens here.
	Close() error
}

type State struct {
	State        string `json:"state"` // building | ready
	BuiltThrough int64  `json:"built_through"`
	Epoch        int    `json:"epoch"`
}
```

Rules the engine keeps:

| Rule | Where |
|---|---|
| `Validate` runs before the WAL append and may canonicalise a declared column in place, so the WAL, the memtable, the blocks, and the feed all carry the canonical form; `OnAppend` runs after the fsync and the memtable append, before the return. The index never runs ahead of durable rows. | `appendWALLocked`, `pkg/engine/wal_engine.go:86`. `AppendAt`, the replica path, shares the body, so replicas index the same way. |
| `OnAppend` is called under the namespace write lock. `OnSeal` is called under the seal lock, which the sealer holds while it commits a block, and may run beside an `OnAppend`; the Maintainer serialises the two itself. | `appendWALLocked`; `sealSegmentToBlock`, `pkg/engine/wal_view.go:260` |
| An `OnAppend` or `OnSeal` error does not fail the append. It is logged, the engine closes the namespace's Maintainer, and the next touch reopens it and replays from the mark. As built, `ready` is the only state an index reports (`StateReady`, `pkg/index/index.go`); there is no `building` state. | engine, at the call site (`indexOnAppend`, `indexOnSeal`, `pkg/engine/index.go`) |
| `OnSeal` follows `InsertBlock`, never precedes it, so a sidecar always describes a committed block. | `sealHead`, `pkg/engine/wal_view.go:227` |
| On a truncate the engine closes the Maintainer at the quiesce and the next touch reopens it. Opening reconciles an index that is ahead of its data by cutting to the head, which also covers a whole-namespace archive. `OnTruncate` is the port that cut uses. | `TruncateToFork`, `pkg/engine/truncate.go`; `acquireOpenIndex`, `pkg/engine/index.go` |
| `Open` on load, `Close` on unload. The idle close (`INDEX_IDLE_CLOSE`, [RFC-0022](../engine/RFC-0022-member-request-caps.md)) bounds index memory: the engine closes an index store that has gone unused, and the next touch reopens it. | namespace lifecycle |

### 7.2 Index → engine: the RowScanner

The one thing an index needs from the engine is rows in position order,
across the archived blocks and the WAL tail, from any position. That is
`Engine.Read` (`pkg/engine/read.go:34`) behind a narrow interface.

```go
// RowScanner yields rows from position onward, in order, spanning blocks
// and the tail, and stops at the head. It is the sole source for
// recovery, backfill, and rebuild after truncate, so those are one
// mechanism.
type RowScanner interface {
	ScanFrom(ctx context.Context, position int64, visit func(position int64, record types.Record) error) error
}
```

### 7.3 Read ports

```go
// Index is what every type answers.
type Index interface {
	Definition() Definition
	State() State
}

// PointIndex answers equality: hash, btree, bitmap. key takes the same Go
// value the record carried: a string, a number, or a bool. A number is
// one kind whatever type carried it, so int64(5) and float64(5) are the
// same key.
type PointIndex interface {
	Index
	Lookup(ctx context.Context, key any) ([]int64, error) // positions ascending
}

// RangeIndex answers an inclusive range in the value order. A nil bound is
// open on that side, within the kind of the other bound: from 9 upward
// means numbers from 9, not the strings that sort after every number.
type RangeIndex interface {
	Index
	Range(ctx context.Context, low, high any) ([]int64, error)
}

// VectorIndex answers nearest neighbours.
type VectorIndex interface {
	Index
	// Nearest refuses a query whose model differs from the declaration
	// or whose length is not Dimensions. filter is a sorted position set;
	// nil means every row. Hits come best first; Score is the declared
	// metric's similarity, higher is closer.
	Nearest(ctx context.Context, model string, query []float32, k int, filter []int64) ([]Hit, error)
}

type Hit struct {
	Position int64   `json:"position"`
	Score    float32 `json:"score"`
}
```

Postings are positions, ascending, for every type (P15). A filter is the
postings of another index on the same namespace, so the ports compose
without a planner: look up, then search within.

**Traversal** (§1.2) is a member-side composition over `PointIndex` and
the positional fetch, not an index type, so it lives beside the ports
rather than among them. It is not built:

```go
// Traverse walks edges from the seed positions, hop by hop, over the
// declared edge index (source column) and answers the visited rows'
// positions with the hop at which each was reached. Bounded by hops and
// by a total count; a visited set stops cycles. relation, when set,
// narrows each hop to edges carrying it, which is cheap only with a
// composite key on (source, relation).
Traverse(ctx context.Context, namespace, edgeIndex string, seeds []int64, hops, limit int, relation string) ([]Visit, error)

type Visit struct {
	Position int64 `json:"position"`
	Hop      int   `json:"hop"`
}
```

**Composite keys.** `Definition.Column` becomes a list when a graph needs
an index on (source, relation): the encoding already concatenates
order-preserved values, so a composite key is the same key with more
parts, and a lookup on a prefix of the parts is the same bounded
iteration (§9, Q6).

### 7.4 Wire contracts

**Directory → member**: the declaration on the namespace record and the
fan-out and heartbeat carry are P15 §1 unchanged. The directory
validates the vector fields at `POST /namespaces` and
`PATCH /namespaces/{ns}/indexes`: `dimensions` positive, `metric` one of
`cosine`, `dot`, `l2`, `model` non-empty.

**Member control surface**, gated like every read, the P15 §5 shape:

```
GET  /admin/index/{ns}                              → {"by_id": State, ...}
GET  /admin/index/{ns}/{name}/postings?value=…      → {"positions": [...], "next": …}
GET  /admin/index/{ns}/{name}/range?from=…&to=…     → {"positions": [...], "next": …}
POST /admin/index/{ns}/{name}/search                → {"hits": [{"position": …, "score": …}, ...]}
     {"model": "…", "vector": [...], "k": 10, "filter": {"positions": [...]}}
POST /admin/index/{ns}/{name}/traverse              → {"visits": [{"position": …, "hop": …}, ...]}
     {"seeds": [...], "hops": 2, "limit": 500, "relation": "…"}
```

As built, the member serves these routes under `/api/v1/index/{ns}`
(`node/cmd/statefs-member/index_routes.go`): `GET /api/v1/index/{ns}`,
`.../{name}/postings`, `.../{name}/range` and `POST .../{name}/search`.
The `traverse` route is not built.

A cross-namespace search plan, summary first and then the top sessions,
is composed from these calls by the query layer; the directory already
routes by namespace, so the fan-out to the chosen sessions is parallel
across members. No member call ever spans two namespaces.

Refusals are `400` with a reason: unknown index, wrong model, wrong
dimensions, `k` not positive. An index not yet `ready` answers `409`
with its state, so a caller can tell an empty answer from an unbuilt one.

**Rows from positions**, the consumer of every answer above and the
positional fetch. Defined here so the loop closes. As built, the route is
`GET /api/v1/state/{ns}/rows?positions=…`
(`node/cmd/statefs-member/index_routes.go`):

```
GET /namespaces/{ns}/rows?positions=4112,7,913   → {"rows": [{"position": 4112, "record": {...}}, ...]}
```

Rows come back in the order asked. A position past the head is omitted,
not an error.

### 7.5 What the contracts fix, and what they leave open

Fixed: the tap is synchronous and after durability; refusals happen only
in `Validate`; an index error never fails a write; recovery, backfill,
and rebuild are one replay over one scanner; postings are positions;
filters compose by position set.

**Decided 2026-09-11: the index adds as little as possible to the append
path; what it holds in memory is bounded, and the WAL append is throttled
past the bound.** `OnAppend` accepts the batch and returns; a worker per namespace
applies queued batches to the store in order, and every read port, seal,
truncate, and close applies the queue first, so read-your-writes holds
and a mark never claims a queued row. `State.BuiltThrough` reports what
applied. Two bounds throttle the append: rows queued per namespace
(`Options.MaxQueuedRows`, 16,384) and rows held across every namespace on
the member (`QueueLimit`, `Config.IndexMaxHeldRows`, 262,144). Below
those an append pays an enqueue; at a sustained rate above the workers'
the append converges to their rate. Rows are the unit because a queued
batch holds references to records the memtable already retains. Measured
at two million rows with four indexes and no fsync: 168k rows/s with the
apply inside the append, 219k with the queue, against 407k plain; the
remaining gap is one goroutine applying three sorted inserts per row,
and one worker per index is the next step.

## 8. Oracles

1. **Rebuild:** live-built equals rebuilt by replay from zero, positions
   and scores.
2. **Exactness:** results equal a brute-force reference over the rows,
   which guards the heap, the header, and the file format.
3. **Crash:** kill before a seal, reopen, replay from the last sidecar,
   same answers.
4. **Filter:** filtered search equals brute force over the filtered set.
5. **Refusal:** wrong length refused at append; wrong dimensions or model
   refused at query.
6. **Truncate:** build, fork, truncate, equals a store that never saw the
   forked suffix.
7. **Backfill:** declared after data equals declared at birth.
8. **Metadata rows:** rows without the column are skipped and the store
   still answers.

## 9. Open questions

- **Q1.** A present but wrong-length vector at append: refuse (proposed)
  or skip and count.
  **Verdict (2026-09-13):** refuse. `Validate` canonicalises the column before the WAL append and refuses a wrong length (`pkg/index/vector.go`, `canonicaliseVector`); a row without the column is skipped.
- **Q2.** The C trigger, when the graph is built for a loaded namespace:
  always, or only past a vector count. And the B trigger: a measured
  load-time build cost, proposed at one second.
- **Q3.** ~~A fixed-length float array column type.~~ **Done 2026-09-11**
  (each decode costs CPU). `ColumnTypeVector`,
  `tagVector` in the WAL codec, a marked byte-array column in parquet, and
  canonicalisation in `Validate`; see §6.2. A 1536-float vector is 6 KB as
  bytes against 15 to 30 KB as text, and nothing parses it after the edge.
- **Q4.** Search surface: the member endpoint only in the first cut, with
  the query service wrapping it later (proposed), or both at once.
  **Verdict (2026-09-13):** both shipped in one step: the member endpoint (RFC-0018 §2) and the query service's explicit filter (RFC-0018 §4), v0.5.18.
- **Q5.** Derived namespaces (§1.1): a declared feed consumer that writes
  a summary or a graph into another namespace, with the product
  supplying the function. Its own RFC when the product's summaries stop
  fitting in the product.
- **Q6.** Composite keys (§1.2, §7.3): `Column` as a list, for an edge
  index on (source, relation). Cheap in the encoding; the declaration
  and the lookup surface need the plural.
- **Q7.** Row references across namespaces (§1.2): position, which a
  fork can reassign, or a client id column with a hash index. Tied to
  RFC-0007.
- **Q8.** The B shape (§4): partitioned sidecars with a shared codebook,
  proposed, or graphs per merged segment. Decided by a benchmark on a
  real summary namespace's vectors before B is built.
- **Q9.** Tiering index files to S3 (needed; 2026-09-11). Sidecars
  and codebooks tier like blocks; the Pebble store as a checkpoint; never
  ahead of the blocks; restore is adopt, reconcile, replay. [RFC-0017](RFC-0017-index-tiering.md),
  draft and incomplete until A's files exist.

## 10. Rejected

- **D, an external vector database.** Contradicts the embeddable core.
- **Vectors as Pebble entries for the scan path.** A key-value store adds
  per-entry overhead and scatters vectors across blocks; a contiguous
  sidecar is what a bandwidth-bound scan wants. Pebble stays for hash and
  btree.
- **A cgo library (usearch, FAISS) for the graph.** Breaks the static
  binaries the CLIs and images rely on. The graph is pure Go.
- **Persisting C's graph by snapshot.** A second persistence mechanism
  beside the sidecars; if persistence is needed it is B's segment shape.
- **Index parity between members.** A rebuildable cache has no parity
  invariant. The WAL does.
- **Approximate search for sessions.** Recall below one and machinery to
  solve a size a session does not have. Approximate search belongs to
  summary and graph namespaces (B).
- **Fan-out across every session for a global search.** Opens and scans
  a million namespaces. Search across sessions goes through a summary
  namespace (§1.1).
- **A member-wide index spanning namespaces.** It would break the
  per-namespace rule for the same result a summary namespace gives
  without breaking it, and it would keep every session's vectors hot.

## 11. Relation to RFC-0010 and P15

Adds `vector` to the P15 §3 type table. The store layout, one immutable
segment per position range beside the data and a tail rebuilt from the
WAL, is P15 §2's layout exactly. The declaration path, the heartbeat
state, the backfill and truncate hooks are P15's unchanged. The
2026-09-09 decisions that an index is a cache with no parity oracle and
that the tap is synchronous on the append apply here as everywhere.
