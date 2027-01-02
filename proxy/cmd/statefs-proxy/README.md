# statefs-proxy: the stream proxy

**Status: built, off by default, not for production use.** [RFC-0043](../../../docs/rfcs/cluster/RFC-0043-multiplexed-streams-between-proxy-and-member.md) replaces its upstream hop. No public image is published until RFC-0043 is built.

`statefs-proxy` serves the live tail of a namespace to many viewers from one upstream tail. It keeps one live tail per namespace open to the member that serves it and fans the rows out to every viewer watching. Viewers see the same route and the same ticket check a member has (`GET /api/v1/state/{ns}/events`). A late joiner is backfilled first. It runs as a pod (the `statefs-proxy` chart), in front of the members, so that many browser tabs or agents watching one namespace cost the member one stream instead of many.

## How it authenticates

It holds **no credential of its own**. At start it fetches the directory's ticket verify key, exactly as a member does, and it refuses to start without one: there is no open mode (`the directory advertises no ticket key; the proxy has no open mode`). Each viewer presents a ticket, which the proxy verifies. Every upstream request, and the directory lookup that finds the namespace's member, is signed with the ticket of a viewer it has just verified.

## Build and run

```bash
go build -o bin/statefs-proxy ./proxy/cmd/statefs-proxy     # from the repository root (root module)
docker build -f deploy/docker/Dockerfile.proxy -t statefs-proxy:dev .
```

It has no release asset and is not part of the kind demo's `make install`; a deployment builds its own image. It takes no flags.

## Configuration

Environment only (`PROXY_*`, mirroring the member's `MEMBER_EVENTS_*`):

| Variable | Default | Meaning |
|---|---|---|
| `PROXY_DIRECTORY_URL` | (required) | the directory |
| `PROXY_LISTEN` | `:8090` | listen address |
| `PROXY_REPLICA` | the hostname | this replica's name in `X-Statefs-Via` |
| `PROXY_UPSTREAM_MAX` | `0` | distinct (namespace, member) upstream tails; **`0` turns the proxy off**: the route is not served (404) |
| `PROXY_DOWNSTREAM_MAX` | `0` | viewer connections; **`0` leaves the route unserved** (404) |
| `PROXY_DOWNSTREAM_MAX_PER_NAMESPACE` | `32` | viewers per namespace |
| `PROXY_DOWNSTREAM_MAX_PER_IDENTITY` | `64` | viewers per ticket subject; `0` = no bound |
| `PROXY_EVENTS_WRITE_TIMEOUT` | `10s` | drop a slower viewer |
| `PROXY_EVENTS_HEARTBEAT` | `15s` | idle heartbeat cadence |
| `PROXY_EVENTS_MAX_LIFE` | `5m` | longest viewer stream |
| `PROXY_EVENTS_SNDBUF` | `64KiB` | `SO_SNDBUF` per viewer connection |
| `PROXY_WINDOW` | `1024` | rows the fan-out window keeps per upstream |
| `PROXY_VIEWER_BUFFER` | `4` | batches a viewer may have in flight before it is dropped |
| `PROXY_ROTATION` | `30s` | how long before a ticket expires the upstream reopens under another attached viewer's ticket |
| `PROXY_IN_CLUSTER` | (unset) | `1` dials members by their in-cluster URL |
| `PROXY_RATE_PER_IP` | `0` (off) | requests/s per forwarded client IP, checked before the ticket; it warns at start when off |
| `PROXY_TRUSTED_PROXIES` | (empty) | CIDRs whose `X-Forwarded-For` is believed |
| `PROXY_CORS_ORIGINS` | (empty) | exact browser origins that may present a ticket of **any** tenant (the operator's own), comma-separated; `*` is dropped |
| `PROXY_CORS_ORIGINS_BY_TENANT` | (empty) | origins that may present a ticket of **one** tenant only (an application's), as `tenant=origin\|origin;tenant=origin`; a malformed value stops the start |
| `PROXY_ROUTE_CACHE_MAX` | `4096` | namespaces whose member is remembered |
| `PROXY_UPSTREAM_HEADER_TIMEOUT` | `30s` | how long a member may take to answer the status line of a tail or a page; a member that takes the connection and then says nothing is let go at this point |
| `PROXY_SHUTDOWN_GRACE` | `10s` | on SIGTERM: how long open streams may take to end after their closing `expired` event; `0` means the default |

With both CORS variables empty, no CORS header is sent. Otherwise the proxy checks the browser origin twice, as a member does. The preflight passes any listed origin. After the ticket verifies, the origin must be a shared origin or one listed for the ticket's own tenant, or the answer is 403. So a page of one application cannot stream another tenant's namespace. The member learns these lists from the directory with the cluster token; the proxy has no credential of its own, so the operator sets them.

Routes: `GET /api/v1/state/{ns}/events` (when `PROXY_UPSTREAM_MAX` and `PROXY_DOWNSTREAM_MAX` are both > 0; else 404, and a client goes to a member), `GET /status` (open streams and refusal counters), `GET /health` (204). Logs are JSON on stdout.

## Shutdown

On SIGTERM the proxy stops accepting connections and sends each open stream an `expired` event, the clean end of the member's own stream. A client then reconnects from its last id, to another replica or to a member, and misses no row. A viewer that arrives during the shutdown gets 503 `events_proxy_at_capacity` with `Retry-After`. The proxy waits up to `PROXY_SHUTDOWN_GRACE` for the streams to end, closes what is left, and exits 0.

## Examples

```bash
PROXY_DIRECTORY_URL=https://directory.example.com \
PROXY_UPSTREAM_MAX=256 PROXY_DOWNSTREAM_MAX=4096 \
PROXY_RATE_PER_IP=50 PROXY_TRUSTED_PROXIES=10.0.0.0/8 \
PROXY_CORS_ORIGINS=https://home.example.com bin/statefs-proxy

curl -s localhost:8090/status
```

## Related

- [`deploy/charts/statefs-proxy`](../../../deploy/charts/statefs-proxy): how it is deployed.
- [`statefs-member`](../../../node/cmd/statefs-member/README.md): the member's own live tail (`MEMBER_EVENTS_*`), which this proxy fans out.
- [`statefs-node-cluster`](../../../cluster/cmd/statefs-node-cluster/README.md): the directory that supplies the ticket key and the routes.
