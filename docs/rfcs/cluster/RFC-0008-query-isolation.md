# RFC-0008 — Untrusted SQL isolation (statefs-query)

- **Status:** Draft — implemented v1 (2026-08-09); review the isolation
  model. Problem: a DuckDB query can break out of a single-process
  sandbox. Decision: run queries behind hard isolation.
- **Baseline:** the query engine pattern from an earlier prototype:
  statement allowlist + locked DuckDB config.

## Problem

The user console runs **arbitrary user SQL** server-side (DuckDB). DuckDB
is a large C++ engine with extensions, a filesystem/network layer, and a
parser — any of which could carry an RCE. A single hardening flag in the
same process is not isolation: a breakout owns the service, its
credentials, and every tenant's in-flight data.

## Threat model

An attacker submits SQL crafted to (a) write/modify data, (b) read the
filesystem or reach the network (exfiltrate), (c) exploit DuckDB itself
to execute code in the service process, (d) reach another tenant's data.

## Design — four independent walls (defense in depth)

Any one wall failing must not grant the attacker's goal.

```
     user SQL
        │
   [1] statement allowlist  ── only single read-only SELECT/WITH/… ; DDL/DML/ATTACH/COPY/INSTALL/SET rejected
        │
   [2] locked DuckDB config ── allowed_directories=snapshot only · extensions off ·
        │                      external_access=false · memory/thread caps · lock_configuration=true
        │
   [3] secret-less pod      ── holds NO jwt secret, NO database; validates bearers via the
        │                      directory (/auth/introspect). A breakout finds no credentials.
        │
   [4] locked-down pod      ── non-root · read-only rootfs · all caps dropped · no-new-privs ·
                               seccomp · egress ONLY to directory+members · gVisor-ready · ephemeral
```

### Wall 1 — statement allowlist (in-process, the primary gate)

The SQL must be a **single statement** beginning with a read-only
keyword (`SELECT/WITH/FROM/VALUES/TABLE/DESCRIBE/SHOW/EXPLAIN/SUMMARIZE/
PIVOT/…`). Multi-statement chaining, DDL/DML, `ATTACH`, `COPY`,
`INSTALL/LOAD`, `SET` — none can begin a valid query of these forms, so
all are rejected before DuckDB opens (`ValidateReadOnly`, verbatim from
the baseline).

### Wall 2 — locked DuckDB config (in-process)

Per query, a fresh in-memory DuckDB, configured in a strict order then
**sealed**: `allowed_directories` = only the snapshot temp dir →
`temp_directory` there → `memory_limit`/`threads` caps →
`enable_external_access=false` (last) → `CREATE VIEW rows` over the
snapshot → `SET lock_configuration=true`. After the lock the user SQL
cannot relax any setting, read another path, or reach the network.

### Wall 3 — secret-less pod

The query pod holds **no JWT secret and no database connection**. It
validates every bearer by calling the directory's `/auth/introspect`
(service-to-service, cluster-token). A fully compromised query pod
therefore cannot mint tokens, cannot read Postgres, and cannot forge
identity — the credential material never leaves the directory.

### Wall 4 — locked-down, disposable pod (deployment)

`securityContext`: non-root, `readOnlyRootFilesystem` (the only writable
mount is a 2 GiB `emptyDir` for snapshots), all Linux capabilities
dropped, `allowPrivilegeEscalation=false`, seccomp `RuntimeDefault`.
`runtimeClassName: gvisor` where available — a syscall-level sandbox so a
native breakout is trapped in the gVisor sentry, never on the host
kernel. A `NetworkPolicy` restricts egress to the directory and members
only (no Postgres, no internet — exfiltration has nowhere to go). The pod
is stateless and replaceable.

## What's built vs opt-in

- Walls 1–3: **built and tested** (allowlist rejects writes/attach/copy/
  install/multi-statement/SET; scope gate; external-access-locked read of
  `/etc/passwd` fails; secret-less introspection auth).
- Wall 4 securityContext + NetworkPolicy + gVisor: **chart flags**
  (`query.gvisor`, `query.networkPolicy`) — off on kind (no gVisor
  RuntimeClass, default CNI doesn't enforce NetworkPolicy), **on** for a
  real cluster. The securityContext (non-root/read-only/no-caps/seccomp)
  applies everywhere.

## Future: per-tenant services unlock intra-tenant joins

The current single-namespace rule (wall 3) exists because a SHARED query
service materializes one namespace at a time. With **per-tenant query
services** (a service pinned to one tenant, holding only that tenant's
namespaces), cross-namespace joins WITHIN a tenant become safe — every
namespace the service can reach belongs to the same tenant, so a join
cannot cross a tenant boundary. This requires:
  - the per-tenant deployment model (`Deployer` + router — being built),
  - a routing service/proxy that fans `query.<domain>` out to the
    tenant's backend (the `router` package),
  - relaxing wall 3 to "tables ⊆ {the tenant's namespaces}" ONLY inside a
    tenant-pinned service (never in the shared one).
Marked for future development; not built. Until then, cross-namespace
analysis = multiple scoped fetches joined client-side.

## Residual risks / follow-ups

- The snapshot is materialized in the pod (fetched via Scan); a breakout
  sees the *current query's* tenant data (already authorized to that
  caller) — not others'. Per-query process isolation (one child per
  query, killed after) shrinks this further; recorded, not built.
- `read_json_auto` type inference over adversarial rows is DuckDB's
  parser surface — wall 4 is the containment for that.
- Scale path: parquet pushdown over the cold tier (P10 S3) replaces the
  fetch-to-JSONL materialization; the isolation walls are unchanged.

## Server-side query is OPTIONAL (2026-08-09)

The query service is one path, not the only one. A client that wants to
run its OWN analytics (duckdb-wasm in the browser, pandas+duckdb in a
notebook) hits the **group members' read/scan API directly** — resolve
the namespace, page the rows, query locally (the Python client's
`read_df` + duckdb does exactly this). The server-side query service
exists for callers that prefer not to pull the data (large scans, thin
clients); both share the same scope-gated read path. The
client-vs-server choice is the user's.

## Routing: the directory RESOLVES, it does not PROXY (2026-08-09)

The directory is the routing CONTROL PLANE: `GET /api/v1/query/endpoint`
reads the caller's tenant claim, provisions the tenant's query service
(Deployer — Static/pre-provisioned or Kubernetes/on-demand), and returns
its URL. The client then queries that service DIRECTLY — SQL and results
never transit the directory (the same resolve→direct pattern as
namespace routing; the directory is never a data proxy).

## Decision

- [ ] Ratify the four-wall model; confirm gVisor + NetworkPolicy required
      for any non-demo deployment.
