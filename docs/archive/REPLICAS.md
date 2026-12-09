> **ARCHIVED (2026-08-01).** Earliest replica design. Superseded by [cluster RFC-0001/0002/0003](../rfcs/cluster/) where they conflict; its instance-table sketch is the ancestor of the shipped schema, its S3/shared-manifest data-sync options were not adopted (WAL-ship feed replaced them). The 'not yet implemented' status line is obsolete.

# Node replicas — design (planning)

Goal: **redundancy**. Today one logical node owns a partition of state-ids and is
a single point of failure — if it dies, its states are unavailable (the router
fails closed). Replicas let **multiple instances register under the same
node-id**, so the cluster can keep serving a node's states when an instance dies.

Status: **design only** — not yet implemented. Captures the model, schema,
routing, and the hard part (data replication) so we build it deliberately.

## Core idea: split *logical node* from *instance*

- The **directory stays unchanged**: `state_id → node_id` (logical). This is the
  whole point — pins never need to move when an instance comes/goes.
- A **node_id now maps to a SET of instances** (replicas). Each instance is a
  process with its own `base_url` and liveness. One is `PRIMARY`, the rest
  `REPLICA`.
- **Resolution gains a step**: `state_id → node_id → a healthy instance`.
  - **Writes** → the `PRIMARY` instance (single-writer per state-id preserved).
  - **Reads** → any in-sync instance (load-balance; fall back to primary).
  - Fail closed only when **no** instance of the node_id is healthy.

```mermaid
flowchart LR
  dir[("directory<br/>state_id → node_id")] --> res[Resolve]
  res --> pick[pick instance of node_id]
  pick -->|writes / fallback| p[(instance PRIMARY)]
  pick -->|reads| r1[(instance REPLICA)]
  pick --> r2[(instance REPLICA)]
```

## Registry schema change

Add an instance table; keep `statefs_cluster_node` as the logical node (or treat
it as a view). The directory's FK target stays `node_id`.

```sql
CREATE TABLE statefs_cluster_node_instance (
    instance_id    TEXT PRIMARY KEY,        -- unique per process (env INSTANCE_ID)
    node_id        TEXT NOT NULL,           -- logical node this instance backs
    base_url       TEXT NOT NULL,
    role           TEXT NOT NULL DEFAULT 'REPLICA',  -- PRIMARY | REPLICA
    status         TEXT NOT NULL DEFAULT 'ACTIVE',   -- ACTIVE | DRAINING | DOWN
    last_heartbeat TIMESTAMPTZ NOT NULL,
    registered_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_instance_node ON statefs_cluster_node_instance(node_id);
-- at most one PRIMARY per node_id:
CREATE UNIQUE INDEX idx_one_primary ON statefs_cluster_node_instance(node_id) WHERE role='PRIMARY';
```

Registration payload gains `instance_id` and optional `role`. The first healthy
instance of a node_id becomes `PRIMARY`; others are `REPLICA`. Primary election
on failure: when the primary is reaped, promote a live replica (single UPDATE
guarded by the unique-primary index).

## Port / code changes (incremental, behind the existing interfaces)

- `NodeRegistry` becomes instance-aware: `Register(instance)`, `Heartbeat(instanceID)`,
  `Reap` marks instances DOWN and **promotes** a replica if a primary fell.
- New resolution helper: `InstancesFor(nodeID) → []Node` (healthy only), plus a
  selector: primary-for-write, round-robin-for-read.
- `Router.Resolve(ctx, stateID, intent)` where `intent ∈ {read, write}` returns a
  concrete instance. `proxyState` chooses intent by HTTP method (GET/`/query` =
  read; POST/DELETE/compact = write).
- The `Node` domain type keeps `ID` = node_id; add `InstanceID`, `Role`.
- Telemetry/events extend naturally: record per `node_id` AND per `instance_id`.

## The hard part: data replication (must land with, or before, read-from-replica)

A replica can only serve reads if it **has the data**. statefs holds blocks on a
per-node PVC and the manifest in per-node SQLite, so replicas are NOT
automatically in sync. Options, roughly in order of effort:

1. **Failover-only (cold) — smallest step.** Replicas don't serve reads; they
   exist to take over a dead primary by rebuilding from **S3** (blocks already
   offloaded) + replaying/rehydrating the manifest. Redundancy for durability,
   not read scale. Requires S3 (the deferred tier) and a manifest rebuild path.
2. **Shared manifest.** Move the manifest to Postgres (or a shared store) so any
   instance sees the same block index; blocks served from S3 (with the local
   disk read-through cache per instance). Replicas can serve reads. Biggest
   statefs change, best payoff.
3. **Write fan-out.** Primary replicates each append to replicas (sync or async).
   Strong-ish consistency but couples write latency to replica health; least
   favored.

**Recommendation**: ship the cluster-side instance model (registry + routing +
promotion) first — it's self-contained and gives **automatic failover** the
moment data sync exists. Pair it with **option 1 (S3 failover)** as the first
redundancy milestone, then evolve to **option 2 (shared manifest)** for
read-scaling replicas. (S3 is currently deferred — replicas for *read* serving
depend on it.)

## Rollout phases
1. Schema + instance-aware registry + heartbeat/promotion (no behavior change with 1 instance/node).
2. Router instance selection (write→primary, read→any-healthy); fail-closed only when all instances down.
3. Telemetry/events per instance; UI shows replicas under each node.
4. Data sync (option 1 → option 2) — the gate for read-from-replica correctness.

## Invariants to preserve
- Directory remains `state_id → node_id` (no rebalance on instance churn).
- Single-writer per state-id (writes always to the one PRIMARY).
- Never serve a read from an instance not known to be in sync (until data sync exists, reads also go to primary).
