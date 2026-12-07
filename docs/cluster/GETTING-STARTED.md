# Getting started: a statefs cluster on your machine

This guide stands up a real replicated cluster locally: one Postgres, one
or more **directory** services (the referee), and a few **members** (your
apps embedding `node.Node`). Fifteen minutes, three terminals.

What each piece is:

| Piece | Job | Runs as |
|---|---|---|
| Postgres | the directory's memory (roles, terms, heartbeats) | docker compose |
| directory service | the referee: who leads, who is alive, who gets promoted | `statefs-node-cluster` binary — run one, or several |
| member | your app: an engine + `node.Node` behind one write door | your process |

## 1. Start Postgres

```bash
cd cluster
docker compose up -d postgres     # listens on 127.0.0.1:5566
```

## 2. Start the directory

```bash
cd cluster
DSN="postgres://postgres:postgres@127.0.0.1:5566/statefs_cluster?sslmode=disable" \
CLUSTER_DEV_MODE=true \
CLUSTER_ALLOW_PRIVATE_NODES=true \
PORT=8090 \
go run ./cmd/statefs-node-cluster
```

`CLUSTER_DEV_MODE` skips auth tokens and `ALLOW_PRIVATE_NODES` accepts
localhost members — both are for local development only.

**Want a highly-available directory? Just start more of them** (same DSN,
different `PORT`). Every instance serves the API — Postgres is the shared
state — and they elect ONE background sweeper among themselves with a
Postgres advisory lock, so health sweeps and failover promotions never run
twice. Kill the sweeping instance and another takes over by itself: the
lock dies with its database connection. (This lock is the swappable piece
if directory coordination ever moves to etcd or DynamoDB.)

```bash
# a second directory, for HA:
DSN="postgres://...same..." CLUSTER_DEV_MODE=true CLUSTER_ALLOW_PRIVATE_NODES=true \
PORT=8091 go run ./cmd/statefs-node-cluster
```

## 3. Start some members

The smallest possible member lives in `demos/cluster-minimal` (~100 lines,
commented — it is the code version of this guide). Start two or three:

```bash
cd demos
go run ./cluster-minimal -directory http://localhost:8090 -group demo -id member-1
go run ./cluster-minimal -directory http://localhost:8090 -group demo -id member-2   # 2nd terminal
go run ./cluster-minimal -directory http://localhost:8090 -group demo -id member-3   # 3rd terminal
```

Each prints one line per second: its role, door state, term, row count,
and lease. At first everyone is a FOLLOWER — a member never assumes it
leads. Within a couple of sweeps the directory promotes one, its door
opens, and its appends start landing. The others' appends are refused
with "leader is member-1" — which is exactly what your app would turn
into an HTTP redirect.

## 4. Break things (the fun part)

```bash
# Failover: ctrl-c the LEADER's terminal and watch.
#   - its heartbeats stop
#   - the directory walks it SUSPECT -> DEAD (about a minute on default
#     timers)
#   - a survivor is promoted; its next status line says PRIMARY
#   - restart the member you killed: it rejoins as a follower

# Planned handover: ask the directory to promote a specific member.
curl -X POST http://localhost:8090/api/v1/cluster/groups/demo/promote \
  -d '{"instance_id": "member-2", "reason": "trying it out"}'

# Look around:
curl http://localhost:8090/api/v1/cluster/groups/demo/instances   # who's who
curl http://localhost:8090/api/v1/cluster/events                  # what happened
```

## 5. Where to go next

- **Embed it in your own app** — the member you just ran is ~100 lines;
  the walkthrough of what the node does for you (doors, leases, redirects,
  rejoin) is in [`node/README.md`](../../node/README.md).
- **The full show** — `make demo-cluster` runs a scripted three-act
  dashboard version of everything above (switchover, blackout, rejoin
  from scratch) with a final data-integrity verification.
- **What happens in every failure shape** — [`SCENARIOS.md`](SCENARIOS.md).

## Production notes (the short list)

- Set real tokens (`CLUSTER_REGISTER_TOKEN`, read token) and drop
  `CLUSTER_DEV_MODE` / `ALLOW_PRIVATE_NODES`.
- Timers: members' `LeaseTTL` must stay BELOW the directory's
  `INSTANCE_DEAD_TTL` (default 36s vs 45s). That gap is the two-leaders
  protection — do not narrow it.
- Run at least two directory instances behind any plain HTTP load
  balancer; the sweeper lock handles the rest.
