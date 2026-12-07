> **ARCHIVED (2026-08-01).** Early planning (2026-06-27). Its decision 1 (directory is never a data hop) stands; its §2 bus-fan-out replication taxonomy was NOT adopted — superseded by [cluster RFC-0001](../rfcs/cluster/RFC-0001-replication-and-write-ordering.md).

# Cluster as a directory (not a proxy) + replication models — planning (2026-06-27)

Status: **historical planning — superseded where it conflicts with the RFCs.**
Decision (1) below (pure directory, never a data hop) **stands** and is being
executed (the proxy was removed 2026-07-25). The replication taxonomy in §2
was **decided differently**: not bus consumer fan-out, but **primary-authoritative
WAL-ship over gRPC** (RFC-0001 + proposals/replica-feed-protocol) — built and
shipped as statefs v0.2.0 `pkg/replication`; NATS is a parked upstream
option, not core. Refines the (older) model in [ARCHITECTURE.md](../cluster/ARCHITECTURE.md),
an older plan, and [REPLICAS.md](REPLICAS.md). Two decisions captured here:
**(1)** the cluster should be a **pure directory**, off the data path — not a
reverse proxy; **(2)** a taxonomy for **where replication happens** (client- vs
server-side) and how data propagates.

---

## 1. Directory, not pass-through

**Today:** the cluster is a directory **+ reverse proxy** — clients hit the
cluster, which resolves `state_id → node` and **forwards** the request
(`pkg/nodeclient` `httputil.ReverseProxy`, `proxyState`). Every state-scoped
read/write/append flows *through* the cluster.

**Problem with that:** the cluster sits in the **data path** — it's an extra hop,
a bandwidth funnel, and a availability coupling (all data traffic depends on the
cluster process), for a system whose whole point is per-node throughput. The
cluster doing routing logic is right; the cluster carrying the *bytes* is not.

**Direction:** the cluster is a **control-plane directory only**. It owns
registration, liveness, the `state_id → node` directory, and placement. It does
**not** carry data. Clients **resolve, then connect directly** to the owning
node(s).

```
client ──resolve(state_id)──▶ cluster (directory)         ← control plane
client ◀──node base_url(s)──── cluster
client ──append/read/query──▶ statefs-node (direct)       ← data plane (no cluster hop)
```

- The resolve endpoint already exists (`route`); make it the **primary** path and
  **deprecate** `proxyState` / the reverse proxy (keep it briefly as a
  compatibility fallback while clients adopt direct-connect, then remove).
- Clients need a small **resolver SDK**: call `route(state_id)` → cache the
  `state_id → node(s)` mapping with a TTL → connect directly → on `404 unknown
  state` / node error, re-resolve (the directory is the source of truth, so a
  stale cache self-heals on the next miss). This mirrors how the node's
  `clusterclient` already self-registers/heartbeats — same control-plane, opposite
  direction.
- The directory's existing invariants are unchanged: `state_id → node` is sticky,
  consistent hashing places **new** states only, no rebalancing.

**Net:** the cluster scales as a directory (cheap, stateless-ish over Postgres),
never as a throughput bottleneck; node failure / placement logic is unchanged.

---

## 2. Replication — who writes the copies, and how they propagate

Builds on [REPLICAS.md](REPLICAS.md) (logical `node_id` → a SET of instances,
PRIMARY + REPLICAs; directory still `state_id → node_id`). The open question is
**where the duplication happens** and **the propagation path**. Two axes:

### Axis A — where the fan-out originates

- **Client-side replication.** `resolve` returns the **set** of healthy instances
  for the state's `node_id`; the **client duplicate-writes** to all of them (or to
  a write-quorum). Simple cluster (no data plane at all); the client owns the
  fan-out, retries, and consistency policy. Fits the "directory only" model
  cleanly — the cluster never touches data.
- **Server-side replication.** The client writes to **one** instance; the
  **node/bus** propagates to the others. Two sub-shapes:
  - **Single-writer (PRIMARY) + readers.** Only the PRIMARY instance accepts
    writes (preserves statefs's per-state single-writer + `MAX(row_end)+1` row
    numbering); REPLICAs are read-only and catch up via the propagation path.
    Reads load-balance across in-sync replicas. *(This is REPLICAS.md's model.)*
  - **Any-node-accepts.** Any instance accepts a write and propagates. Harder —
    needs ordering/conflict resolution across instances (statefs assigns rows
    locally, so two accepting nodes would diverge). **Not recommended** unless the
    propagation path imposes a total order (i.e. a single ordered log upstream).

### Axis B — the propagation path (server-side only)

- **Pub/sub stream (preferred — NATS).** All instances of a `node_id`
  **consume the same subject**; each builds its own full copy (WAL + blocks +
  **its own manifest**, including the live tail). A lagging/recovered instance
  catches up by **replaying from its durable consumer offset**. This is the clean
  model — it makes a replica an *independently readable* node (it has its own
  manifest), and it reuses the bus that's already on the write path. **The only
  statefs-side requirement: idempotent/ordered append** (a dedupe token) — else
  at-least-once redelivery adds phantom rows and replicas diverge.
- **Per-request forwarding.** The PRIMARY forwards each inbound write to the
  replicas synchronously/async. Simpler to start, but it's a bespoke replication
  protocol (ordering, retries, backpressure, catch-up) the bus gives for free.

### Why the pub/sub path matters most

A replica is only useful for **reads/failover** if it has the **manifest**. S3
multi-bucket fan-out (replicating block *bytes* across buckets) does **not** make
a read replica — the manifest is node-local and not reconstructable from Parquet
files. Only an instance that **builds its own manifest** (by consuming the stream)
is a true read replica. So: **bus-level consumer fan-out is the road to
read-from-replica**; per-request forwarding and S3 multi-bucket are weaker
fallbacks (cold-byte durability, not HA reads).

---

## Recommended path (historical — see status note; item 2's bus propagation was NOT adopted)

1. **Directory-only first** (decouples the cluster from the data path; independent
   of replication): make `route`/resolve primary + the client resolver SDK;
   deprecate the proxy.
2. **Replication via bus consumer fan-out** (REPLICAS.md's PRIMARY/REPLICA, with
   the propagation path = the NATS subject): instances of a `node_id` consume
   the same subject; writes still land single-writer at the PRIMARY conceptually,
   but *every* instance materializes from the stream. Requires the statefs seam:
   **idempotent/ordered append**.
3. **Client-side duplicate-write** as a simpler option where the client already
   has the node set and wants explicit control (no server propagation).

Out of scope for the cluster but on the critical path: statefs's **idempotent
append** seam, and (for cross-version) the parked **manifest schema versioning**
(statefs D6).
