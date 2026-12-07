# statefs-node-cluster: the directory

`statefs-node-cluster` is the **directory**, the control plane of a statefs cluster. It decides which member group owns each namespace and answers routing questions. It keeps the roster of groups and members, promotes a new primary when one fails, and holds identity: tenants, members, keys, the token exchange, and the signed tickets members verify. Data never flows through it: clients resolve a namespace once, then talk to the group's primary directly. It runs as a pod: the `statefs-directory` chart, from the image [`deploy/docker/Dockerfile.directory`](../../../deploy/docker/Dockerfile.directory) builds. Any number of replicas can serve one Postgres, and only the holder of an advisory lock runs the background sweeps.

## How it authenticates

It holds the cluster's secrets; it does not authenticate to anything but Postgres (`DSN`).

- **Control plane.** Member registration, heartbeats and telemetry need `CLUSTER_REGISTER_TOKEN`. Without it the directory refuses to start unless `CLUSTER_DEV_MODE=true`, which runs an open control plane. `CLUSTER_READ_TOKEN` gates the read endpoints (empty means open), and `CLUSTER_SERVICE_TOKEN` is a limited service-to-service token (introspection and reads only).
- **People and programs.** With `AUTH_JWT_SECRET` set, callers exchange an authenticator (password, API key, keypair assertion, or an OIDC `id_token`) at `POST /auth/token` for a short-lived HS256 acting token signed with that secret. Without it, authentication is off. `AUTH_USERS` adds static break-glass users.
- **Tickets.** With `CLUSTER_VAULT_SECRET`, `AUTH_JWT_SECRET` and a Postgres store, the directory keeps an Ed25519 signing key sealed in the store, created on first boot, and mints per-request tickets that members verify offline. Without the vault secret, identity still works but no tickets are minted: members then serve an open data plane, or refuse to start when `MEMBER_REQUIRE_TICKETS=true`.
- **Your identity provider.** `AUTH_OIDC_CONFIG` names a trust file of issuers. `id_token`s are validated against each issuer's JWKS. It requires `AUTH_JWT_SECRET` and `DSN`, and the directory refuses to start without them.
- **Namespace move.** Namespace move needs `CONSOLE_TOKEN` (at least 32 characters). Empty or shorter means those routes are disabled, not open.

## Build and run

```bash
go build -o bin/statefs-node-cluster ./cluster/cmd/statefs-node-cluster   # from the repository root (go.work)
docker build -f deploy/docker/Dockerfile.directory -t statefs-directory:dev .
```

`make install-images` (part of `make install`) builds the image for the kind demo. It has no release asset: a deployment builds its own image.

It takes no flags (`--help` starts the server); it is configured by environment. One subcommand, `check-token`, is a dry run of the `id_token` trust file. It reads a token from stdin, fetches the issuer's JWKS, and prints what the directory would map it to, writing nothing and needing no database. It exits 0 if the token is accepted, 1 if refused, and 2 on a usage error.

## Configuration

From [`cluster/pkg/config`](../../pkg/config) and [`main.go`](main.go):

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `9000` | HTTP listen port |
| `DSN` | (empty) | Postgres DSN; empty runs an in-memory directory with no groups, identity or tickets |
| `CLUSTER_REGISTER_TOKEN` | (empty) | control-plane token; required unless `CLUSTER_DEV_MODE=true` |
| `CLUSTER_DEV_MODE` | `false` | allow starting without a register token |
| `CLUSTER_READ_TOKEN` | (empty) | gates read endpoints; empty = open |
| `CLUSTER_SERVICE_TOKEN` | (empty) | limited service token (introspect and reads) |
| `CONSOLE_TOKEN` | (empty) | gates namespace move; under 32 characters = disabled |
| `AUTH_JWT_SECRET` | (empty) | HS256 secret for acting tokens; empty = authentication off |
| `AUTH_USERS` | (empty) | JSON list of static users: `[{"username","password","claims":{}}]` |
| `AUTH_OIDC_CONFIG` | (empty) | path to the trusted `id_token` issuers file |
| `CLUSTER_VAULT_SECRET` | (empty) | key that seals the ticket signing key; empty = no tickets |
| `PUBLIC_URL` | (empty) | this installation's URL, used in enrollment URLs |
| `QUERY_URL_PATTERN` | (empty) | routes `/api/v1/query` to a tenant's query service; `%s` is replaced by the tenant |
| `TENANT_CLAIM` | `tenant` | claim naming the tenant, for query routing |
| `MIN_CLIENT_VERSIONS` | (empty) | e.g. `parley=0.3.17,acme-app=1.2.0` |
| `CLUSTER_CORS_ORIGINS` | (empty) | allowed browser origins, comma-separated (`*` reflects any) |
| `CLUSTER_ALLOW_PRIVATE_NODES` | `false` | accept member URLs on loopback, link-local or private ranges |
| `DIRECTORY_RATE_PER_IP` | `0` (off) | requests/s per forwarded client IP; over it, 429 |
| `DIRECTORY_RATE_BURST_PER_IP` | `0` | burst for that limit |
| `DIRECTORY_TRUSTED_PROXIES` | (empty) | CIDRs whose `X-Forwarded-For` is believed |
| `NODE_TTL` | `30s` | heartbeat staleness before a node is marked down |
| `SWEEP_INTERVAL` | `10s` | reaper cadence |
| `INSTANCE_SUSPECT_TTL` | `15s` | member heartbeat staleness before SUSPECT |
| `INSTANCE_DEAD_TTL` | `45s` | SUSPECT duration before DEAD, which triggers promotion |
| `INSTANCE_PURGE_TTL` | `15m` | DEAD duration before the member leaves the roster |
| `PLACEMENT_REPLICAS` | `0` (built-in) | consistent-hash virtual nodes |
| `MAX_BODY_BYTES` | `1048576` | cap on control-endpoint request bodies |
| `MAX_NAMESPACE_LEN` | `512` | longest accepted namespace name |
| `HTTP_READ_TIMEOUT` / `HTTP_WRITE_TIMEOUT` / `HTTP_IDLE_TIMEOUT` | `30s` / `120s` / `120s` | HTTP server timeouts |
| `DB_MAX_OPEN_CONNS` / `DB_MAX_IDLE_CONNS` / `DB_CONN_MAX_LIFETIME` | `10` / `5` / `30m` | Postgres pool |
| `STATS_CACHE_TTL` | `3s` | cache for `/stats` counts |
| `ACCESS_LOG` | `false` | one structured log line per request |
| `LOG_LEVEL` | `INFO` | `DEBUG`, `INFO`, `WARN` or `ERROR` |

Main routes: `/api/v1/cluster/*` (the control plane: register, heartbeat, resolve, route, groups, namespaces, tenants), `/api/v1/tenant/*` and `/api/v1/account*` (tenant and account administration), `/auth/*` (token exchange, enrollment, introspection, ticket and its public key, sign-in providers), `/health`, `/readyz`, `/api/v1/version`.

## Examples

```bash
# a throwaway in-memory directory on a laptop (open control plane, no identity)
CLUSTER_DEV_MODE=true PORT=9000 bin/statefs-node-cluster
curl -s localhost:9000/health

# with Postgres and identity
DSN='host=localhost user=postgres password=... dbname=statefs sslmode=disable' \
CLUSTER_REGISTER_TOKEN=... AUTH_JWT_SECRET=... CLUSTER_VAULT_SECRET=... \
PUBLIC_URL=https://directory.example.com bin/statefs-node-cluster

# check an id_token against a trust file without running the server
bin/statefs-node-cluster check-token -config deploy/oidc/localdev-idp.json - < token.jwt
```

## Related

- [`cluster/README.md`](../../README.md): the directory's packages and API.
- [`deploy/charts/statefs-directory`](../../../deploy/charts/statefs-directory) and [`deploy/README.md`](../../../deploy/README.md): how it is deployed.
- [`deploy/oidc/`](../../../deploy/oidc): example `id_token` trust files for the local identity provider.
- [`statefs-member`](../../../node/cmd/statefs-member/README.md) (registers with it), [`statefs-query`](../../../query/cmd/statefs-query/README.md) (introspects through it), [`statefs-proxy`](../../../proxy/cmd/statefs-proxy/README.md), [`statefs-localdev-idp`](../../../cmd/statefs-localdev-idp/README.md).
