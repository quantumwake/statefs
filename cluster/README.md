# statefs/cluster

The **directory** module of the statefs monorepo — the horizontal-scale layer
above many group members (the monorepo's [`node/`](../node) module). Library-first: [`pkg/cluster`](pkg/cluster) + [`pkg/postgres`](pkg/postgres) are the embeddable
core (`cluster.NewRouter(...)` in your own process, no sockets); [`pkg/api`](pkg/api) is
the optional HTTP shell. statefs-nodes self-register, and the directory
resolves each namespace-scoped request to the node that owns the target
namespace. Nodes hold per-node local manifests, so a namespace is bound to its
node — the authoritative `namespace → node` directory (Postgres) is what gives
sticky routing with **no rebalancing** when nodes come and go. Placement runs
once, at namespace birth, for *new* namespaces only; consistent hash is the
registered strategy.

See [docs/cluster/ARCHITECTURE.md](../docs/cluster/ARCHITECTURE.md).

## Quickstart

```bash
make test          # unit + in-process integration tests (Postgres tests skip without a database)
make up            # start the test Postgres from docker-compose.yml (127.0.0.1:5566)
TEST_PG_DSN='postgres://postgres:postgres@127.0.0.1:5566/statefs_cluster?sslmode=disable' make test
make down          # stop the test Postgres and delete its data
make help          # list targets
```

For a whole cluster on your computer (directory, member groups, consoles), use
`make install` from the repository root (kind).

## Layout

```
pkg/cluster/     domain: Directory/NodeRegistry/Placement ports, Router (+ ResolveRoute), ConsistentHash (pure, fully tested)
pkg/inmem/       in-memory adapter (default when no DSN; groups disabled)
pkg/postgres/    Postgres directory (lib/pq, parameterized, ON CONFLICT pins) + instance registry:
                 roles/terms, Promote CAS, term ledger, ReapInstances failover loop
pkg/api/         HTTP shell: register/heartbeat/nodes/route/groups/promote/telemetry/events/health
pkg/config/      env config
cmd/statefs-node-cluster/  main
```

## API (cluster)

- `POST /api/v1/cluster/resolve/{id}` — resolve a namespace to its owner, PLACING it on first sight (a writer's first call; its read-only twin `GET route/{id}` never places). The old `/api/v1/state/...` proxy endpoints are GONE — the directory is never a data hop.
- `GET /api/v1/cluster/{nodes,states,stats}` — directory/telemetry (UI)
- `GET /api/v1/cluster/route/{id}` — read-only resolution (with groups enabled: + primary direct path + term)
- `POST /api/v1/cluster/{register,heartbeat}` — node self-registration (token-gated)
- `GET /api/v1/cluster/groups/{id}/instances` — group view (roles, marks, term)
- `POST /api/v1/cluster/groups/{id}/promote` — manual promotion (cluster-token-gated; D4-11 entry)
- `POST /api/v1/cluster/instances/{register,{id}/heartbeat}` — group-member lifecycle
- `GET /health`, `GET /readyz`

UI: the operator console is the monorepo's [`ui/`](../ui) module.
