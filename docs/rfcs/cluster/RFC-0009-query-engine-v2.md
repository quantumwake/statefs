# RFC-0009 — Query engine v2: materialization, caching, and pinning

- **Status:** DRAFT 2026-08-12 (problem: slow queries + duplicate S3
  downloads; measurements below). Amends RFC-0008 (isolation walls stay
  exactly as they are — this RFC is only about WHERE bytes come from and
  WHERE they are kept).

## 1. Problem, measured

A measurement, 100k rows × 23 cols, `SELECT count(*)`:

| Run | total | server-side | scanned |
|---|---|---|---|
| #1 | 10.7s | 9.98s | 100,000 |
| #2 | 12.0s | 11.79s | 100,000 |
| #3 | 11.0s | 10.74s | 100,000 |

Three facts fall out:

1. **Materialization is ~100% of latency.** The engine's SQL time is
   milliseconds; the ~10s is `Scan` paging every row over HTTP as JSON,
   re-encoding to JSONL, and `read_json_auto` re-parsing it — per query.
2. **Nothing is cached.** Repeat #2/#3 cost the same as #1. At this
   ~10k rows/s materialization rate a 1M-row namespace is ~100s/query.
3. **Every query lands on the LEADER** (`Route → InClusterReadURL` =
   the primary's control URL): analytics load rides the write path, and
   any cold tiered block is pulled from S3 into whichever member serves
   the scan — per service replica, per tenant service, repeatedly
   (the observed duplicate S3 downloads).

## 2. What already exists to build on

- Members store sealed **Parquet blocks** (the engine's native format) and
  the feed already serves `SnapshotManifest` + `FetchBlock` (P10 — block
  bootstrap moves 40.9M rows in 9.5s, ~500× the JSON scan rate).
- `pkg/tier` (S3) + `pkg/diskcache` exist engine-side.
- The directory RESOLVES query routing (RFC-0008) — the natural pinning
  point.

## 3. Options

- **O1 — Block cache (query service).** ~~"Snapshot cache"~~ — renamed in
  review: a snapshot is a permanent point-in-time capture; this is a
  CACHE. Serve queries from locally-cached immutable blocks keyed by
  block path, LRU-evicted on capacity/age. Repeat queries: 10s → ms.
  ADOPTED as P14, riding the engine's existing tier+diskcache read path.
- **O2 — Block-native materialization.** Fetch the namespace's sealed
  Parquet blocks (feed `FetchBlock`) + scan only the WAL tail; DuckDB
  reads Parquet natively. First query drops from row-rate to
  block-transfer rate; combined with O1's key = `(manifest, head)`,
  refresh is INCREMENTAL: new blocks + tail only.
- **O3 — Pinning.** (a) namespace→query-replica affinity at the directory
  resolver (consistent hash), so O1/O2 caches actually hit; (b) a
  DESIGNATED read member per namespace — in review this became a
  swappable per-namespace ReadPlacement PORT (v1 = hash over caught-up
  read replicas; proximity/load/explicit-pin are future implementations
  of the same port). Analytics leaves the write path; the S3 tier cache
  warms on ONE member, not three.
- **O4 — S3-direct.** The query service reads tiered blocks straight from
  the object store (own `diskcache`), members serve only manifest + WAL
  tail. Removes member load entirely for cold data; needs S3 creds in the
  query pod (an RFC-0008 wall-4 discussion: read-only, prefix-scoped).

## 4. Recommendation

Two slices, in order:

1. **O1 + O3** — cache keyed by `(namespace, head)` + resolver affinity +
   designated scan member. Small, no wire changes, immediate: repeat
   queries go interactive, S3 downloads stop multiplying, leaders stop
   serving analytics.
2. **O2** — block-native materialization as the engine's real shape
   (Parquet end to end; JSON only for the WAL tail), with O4 as a
   follow-on for cold namespaces once the credential posture is agreed.

Isolation walls (RFC-0008 §1–4) are untouched by all of the above: the
cache lives inside the tenant's own service, under the same locked DuckDB
config and single-namespace AST gate.

## 5. Decision record — where the engine RUNS (2026-08-16)

Four shapes traced; the first is v1, the rest are recorded futures:

| Shape | Locality | Isolation | Verdict |
|---|---|---|---|
| **Separate service + S3-direct + LRU** (P14) | cold-first-pull, then cached | strongest: per-tenant service, escape sees ONE tenant's cache; read-only prefix-scoped tier creds | **CHOSEN — and as the END-STATE, not a compromise (see below)** |
| Co-scheduling affinity (query pods on member nodes) | network-local | unchanged from v1 | cheap later tweak, no design change |
| Sidecar + read-only VOLUME mount | zero-copy | broken: the member volume is multi-tenant by placement — one tenant's escape reads co-located tenants' raw blocks; localhost admin surface adjacent | **rejected until tenant-DEDICATED groups exist** (raises the priority of P4 placement strategies) |
| Sidecar + member-mediated LOCAL SOCKET | near-zero-copy (UDS; fd-passing hands a read-only descriptor for exactly the authorized block) | member GATES every read: per-request claim checks; no raw volume; NO tier creds in the query pod; requires authenticated member admin surface | **viable future without dedicated groups** — the strongest locality/isolation compromise |

**Settled 2026-08-16:** the sidecar family is DEMOTED from
"future shape" to "workload-specific optimization at most" — the
decisive argument is SCALE COUPLING: a per-member engine caps query
throughput at member count and welds analytics capacity to data-plane
capacity. The disaggregated shape is the architecture:

- **members** produce immutable blocks (write path, seal, tier) —
  their query involvement shrinks to manifest + the bounded WAL tail;
- **the object store** is the scale-out read substrate (member-count
  independent);
- **the query tier** scales on QUERY demand alone, horizontally, with
  namespace→replica affinity keeping caches hot.

What SURVIVES from the socket idea is its best part, detached from the
sidecar: the authenticated, claims-gated member read surface
(tail + non-tiered blocks + P15 index reads, fd-passing optional) —
useful to any consumer, wherever it runs. The P14 block **Fetcher stays
a port** (disk cache ← S3 / `FetchBlock` / gated socket), so none of
this reshapes the layer.

## 6. Open questions

- Cache invalidation source: head from `Route` (cheap, already fetched)
  vs a manifest etag from the feed (needed for O2 anyway).
- Affinity granularity when `query.replicas > 1`: per-pod resolution needs
  the resolver to answer pod-stable URLs (headless service) — or keep
  replicas=1 per tenant until proven insufficient.
- O4 credentials: per-tenant read-only S3 prefixes vs staying member-mediated.
