# statefs-member: a group member

`statefs-member` is one member of a replication group: a statefs engine and a `node.Node` behind a small HTTP API. It is what runs inside each group pod (the `statefs-group` chart, one pod per member, several members per group, every group joining one directory). The directory elects one member of the group as primary. The primary takes appends and ships its write-ahead log to the replicas over gRPC; any member serves reads. It serves rows, index lookups and a live tail, and it can offload sealed blocks to S3.

## How it authenticates

- **To the directory:** with `CLUSTER_TOKEN` (`-token`), the control-plane token, on registration and heartbeats. Empty means an open control plane (dev rigs).
- **Its data plane:** at start it fetches the directory's ticket verify key, then checks the signed per-request ticket on every append, read, index and tail call, offline. When the directory advertises no key, it serves an **open** data plane, unless `MEMBER_REQUIRE_TICKETS=true`, in which case it refuses to start. The `statefs-group` chart sets it true unless `requireTickets` is false.
- **Its admin surface:** `/admin/*` (compact, cordon, durability, indexes, namespace delete, switchover) requires the same `CLUSTER_TOKEN`. Empty leaves it open, and the ingress is what keeps `/admin` off the public internet.
- **S3:** `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` from the environment (the `statefs-s3` Secret in the chart).

## Build and run

```bash
go build -o bin/statefs-member ./node/cmd/statefs-member      # from the repository root (go.work)
docker build -f deploy/docker/Dockerfile.member -t statefs-member:dev .
```

`make install-images` (part of `make install`) builds the image for the kind demo. It has no release asset: a deployment builds its own image. `statefs-member -h` lists the flags.

## Configuration

Environment first; each of the first eleven has a flag that overrides it.

| Variable | Flag | Default | Meaning |
|---|---|---|---|
| `DIRECTORY_URL` | `-directory` | (required) | the directory |
| `GROUP_ID` | `-group` | (required) | the replication group to join |
| `INSTANCE_ID` | `-id` | hostname (the pod name) | this member's unique id |
| `DATA_DIR` | `-data` | `/data` | engine storage root; the folder must exist and be writable |
| `HTTP_PORT` | `-http-port` | `8080` | member API port |
| `FEED_PORT` | `-feed-port` | `9001` | replication feed port |
| `ADVERTISE_HOST` | `-advertise` | `POD_IP`, then hostname | host peers dial for both ports |
| `BASE_URL` | `-base-url` | `http://<advertise>:<http-port>` | advertised application URL |
| `CLUSTER_TOKEN` | `-token` | (empty) | directory control token; also gates `/admin/*` |
| `RESOURCE_SAMPLE_INTERVAL` | `-resource-sample-interval` | the heartbeat interval | resource sample cadence; `0` does not sample |
| `FEED_IDLE_EVICT` | `-feed-idle-evict` | `5m` | close a replica stream that shipped nothing this long; `off` or `0` never |
| `MEMBER_REQUIRE_TICKETS` | | `false` | refuse to start without a ticket verify key |

Storage and the S3 tier:

| Variable | Default | Meaning |
|---|---|---|
| `WAL_SYNC` | `interval` | `always`, `interval`, `rotate` or `off` (the engine library's own default is `always`) |
| `WAL_SYNC_INTERVAL` | `100ms` | fsync cadence under `interval`; an unparseable value keeps the engine default |
| `MAX_ROWS_PER_FILE` | `0` (engine default, 50,000) | rows per block before the segment seals |
| `COMPACTION_INTERVAL` | `5m` | compaction scheduler cadence; `0` turns it off |
| `COMPACTION_MAX_ROWS_PER_FILE` | `0` (compactor default, 500,000) | rows per merged file |
| `INDEX_IDLE_CLOSE` | `10m` | close an unused namespace index store; `off` or `0` never |
| `INDEX_OPEN_CONCURRENCY` | `0` (engine default, 8) | index stores opening at once; over it, 503 |
| `INDEX_SYNC_BUILD_ROWS` | `0` (engine default, 16,384) | the largest backlog an index open replays at once; a larger one builds in the background; `-1` always in the background |
| `INDEX_BUILD_CONCURRENCY` | `0` (engine default, 2) | background index builds at once; a build over it waits and holds no rows |
| `INDEX_BUILD_ROWS_PER_SECOND` | `0` (engine default, 50,000) | rows per second all background builds read together; `-1` no pace |
| `S3_BUCKET` | (empty: no tier) | bucket; turns the S3 tier on |
| `S3_PREFIX` | `statefs/{group}/{instance}` | key prefix; `{group}`, `{instance}`, `{ordinal}` are filled in (also in `S3_BUCKET`) |
| `S3_ENDPOINT` | `AWS_ENDPOINT_URL` | S3-compatible endpoint |
| `S3_REGION` | `AWS_REGION`, then `us-east-1` | signing region |
| `S3_PATH_STYLE` | `true` | path-style addressing |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | | S3 credentials |

Limits and admission (over a limit the member answers 413, or 429 with `Retry-After`; it never queues):

| Variable | Default | Meaning |
|---|---|---|
| `READ_MAX_ROWS` | `4096` | clamps a read's limit; `0` disables |
| `READ_MAX_BYTES` | `8MiB` | estimated response-size budget for a read; `0` disables |
| `APPEND_MAX_BYTES` | `8MiB` | append body cap; `0` is not accepted |
| `APPEND_MAX_ROWS` | `10000` | rows per append; `0` disables |
| `APPEND_MAX_ROW_BYTES` | `1MiB` | one record's JSON size; `0` disables |
| `BLOCK_LOAD_BUDGET_BYTES` | 25% of the cgroup limit, else `512MiB` | block data in memory across reads; `0` disables |
| `WRITE_BUDGET_BYTES` | 1/8 of the cgroup limit, else `256MiB` | unsealed data in memory across namespaces |
| `GOMEMLIMIT` | 80% of the cgroup limit | honoured as-is when set |
| `MEMBER_READ_CEILING` | `20000` | read requests/s, shared fairly across identities; `0` disables |
| `MEMBER_WRITE_CEILING` | `10000` | write requests/s, shared fairly across identities; `0` disables |
| `MEMBER_RATE_PER_IP` | `0` (off) | requests/s per forwarded client IP |
| `MEMBER_TRUSTED_PROXIES` | (empty) | CIDRs whose `X-Forwarded-For` is believed, comma-separated |
| `MEMBER_RATE_EXEMPT_IDENTITIES` | (empty) | ticket subjects exempt from the ceilings, comma-separated |
| `MEMBER_PENDING_DELETE_MAX` | `25` | pending deletes one settings answer may carry before the member holds them for an operator |
| `MEMBER_EVENTS_MAX_STREAMS` | `256` | live tails member-wide; `0` leaves the route unregistered (404) |
| `MEMBER_EVENTS_MAX_PER_NAMESPACE` | `32` | live tails per namespace; `0` = no cap |
| `MEMBER_EVENTS_MAX_PER_IDENTITY` | `64` | live tails one ticket subject may hold; `0` = unbounded |
| `MEMBER_EVENTS_MAX_PER_TENANT` | three quarters of the configured member-wide cap | live tails one tenant may hold; `0` = unbounded |
| `BLOCK_LOAD_IDENTITY_SHARE_BYTES` | one eighth of `BLOCK_LOAD_BUDGET_BYTES` | tail bytes one identity may hold; `0` is not accepted |
| `BLOCK_LOAD_TENANT_SHARE_BYTES` | one quarter of `BLOCK_LOAD_BUDGET_BYTES` | tail bytes one tenant may hold; `0` is not accepted |
| `WRITE_IDENTITY_SHARE_BYTES` | two segment maxima plus one append | unsealed bytes one identity may hold; `0` is not accepted |
| `WRITE_TENANT_SHARE_BYTES` | one half of `WRITE_BUDGET_BYTES` | unsealed bytes one tenant may hold while another tenant holds bytes. The first writer can keep up to three quarters of the write budget. One tenant alone may use the write budget. `0` is not accepted |
| `MEMBER_EVENTS_WRITE_TIMEOUT` | `10s` | drop a slower reader |
| `MEMBER_EVENTS_HEARTBEAT` | `15s` | idle `head` event cadence |
| `MEMBER_EVENTS_MAX_LIFE` | `5m` | longest stream life when there is no ticket expiry to honour |
| `MEMBER_EVENTS_SNDBUF` | `64KiB` | `SO_SNDBUF` per tail connection; `0` keeps the kernel's |

Routes: `POST /api/v1/state/{ns}` (append; a non-leader answers 307 to the leader, or 503 to re-resolve), `GET /api/v1/state/{ns}` (read, `?offset=&limit=`), `GET /api/v1/state/{ns}/rows` (`?positions=`), `GET /api/v1/state/{ns}/events` (live tail), `GET /api/v1/index/{ns}`, `GET /api/v1/index/{ns}/{name}/postings`, `GET /api/v1/index/{ns}/{name}/range`, `POST /api/v1/index/{ns}/{name}/search`, `GET /status`, `GET /health`.

A ticket can have a list of allowed kinds ([RFC-0035](../../../docs/rfcs/cluster/RFC-0035-allowed-kinds.md)). The member then compares the `kind` of each row with that list. When one row is not allowed, the member answers 403 with the code `kind_not_allowed`, the position (`row`) and the `kind`, and it stores nothing. A member with tickets off does not check kinds.

Admin routes (each needs `CLUSTER_TOKEN`; the directory calls them):

| Route | Body | What it does |
|---|---|---|
| `POST /admin/switchover` | `{"candidate": "<instance>"}` | hands leadership to the candidate after it catches up; a non-leader answers 409 |
| `DELETE /admin/namespace/{ns}` | | deletes the namespace on this member |
| `POST /admin/durability/{ns}` | `{"mode": "..."}` | sets the namespace's durability floor |
| `POST /admin/cordon/{ns}` | `{"cordoned": true}` | stops or starts writes to the namespace |
| `POST /admin/compact` | | runs a compaction pass on every namespace now |
| `POST /admin/compact/{ns}` | | runs a compaction pass on one namespace now |
| `POST /admin/indexes/{ns}` | the index declarations | sets the namespace's indexes |

## Shares and caps

Each limit is one knob. An empty chart value keeps the default in the table above. `0` on a count cap means no cap. `0` on a byte share is not accepted.

A live tail that is over a count cap is refused at open. The answer is 503, with `Retry-After: 5`. The code is `events_cap` for the member and for one namespace, `events_cap_identity` for one ticket subject, and `events_cap_tenant` for one tenant. The reader closes a tail and tries again, or polls. Another subject, or another tenant, still opens a tail.

Tail bytes are a share of the block-load budget. One identity and one tenant each have a share. A new tail that is over its share is 503 `over_memory_budget`. A tail of another identity, or of another tenant, still opens.

Unsealed write bytes are a share of the write budget. One identity and one tenant each have a share. The first writer can keep up to three quarters of the write budget. The tenant share applies while another tenant holds unsealed bytes. One tenant alone may use the write budget. An append that would put this namespace's writer over a share is not refused when this namespace's active segment holds at least 1 MiB, or at least the flush threshold (1,000 rows unless that setting is changed). The member seals that segment and then accepts the append. A smaller segment stays open, and the append is refused. The member does not seal another namespace on this path. A share refuses an append only when the member is at its high mark. Below that mark, quiet segments of a full share seal, and the append is admitted. An append that would put the member over its write budget is 503 `over_write_budget`.

An open tail that cannot take its byte charge sends `head` and tries again. The `head` value is the namespace head. The tail stops when its ticket expires. A new tail that cannot take a charge is 503 `over_memory_budget`. The batch cap counts the marshalled body. A page still returns at least one row.

`GET /status` reports `event_streams` for the member, and `event_stream_refusals` with one count each for `member`, `namespace`, `identity` and `tenant`.

## Examples

A member needs a directory backed by Postgres: an in-memory directory (no `DSN`) refuses registration with `replication groups not enabled`. The data folder must exist and be writable. The member does not create it: when the folder is missing, the member stops with `data folder "..." does not exist`. Inside the folder, the engine creates `blocks/` and its other files. For the whole stack on kind, use `make install` instead.

```bash
mkdir -p member-a0
DIRECTORY_URL=http://localhost:9000 GROUP_ID=group-a INSTANCE_ID=group-a-0 CLUSTER_TOKEN=<register token> \
  bin/statefs-member -data ./member-a0 -http-port 8080 -feed-port 9001 -advertise 127.0.0.1

# the same with flags only, a second member of the group
mkdir -p member-a1
bin/statefs-member -directory http://localhost:9000 -group group-a -id group-a-1 -token <register token> \
  -data ./member-a1 -http-port 8081 -feed-port 9002 -advertise 127.0.0.1

curl -s localhost:8080/status     # role (door), term, lease, sizes
```

## Related

- [`node/README.md`](../../README.md): `node.Node`, the embeddable member this binary wraps.
- [`pkg/engine/README.md`](../../../pkg/engine/README.md): the engine and its write-ahead log.
- [`deploy/charts/statefs-group`](../../../deploy/charts/statefs-group) and [`deploy/README.md`](../../../deploy/README.md): how groups are deployed.
- [`statefs-node-cluster`](../../../cluster/cmd/statefs-node-cluster/README.md) (the directory) and [`statefs-proxy`](../../../proxy/cmd/statefs-proxy/README.md) (fans one member tail out to many viewers).
