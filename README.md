<p align="center">
  <img src="docs/images/logo.svg" width="88" height="88" alt="statefs logo: a stepped ziggurat of log layers inside a dark hexagon, with a beam of light lowering a new amber block onto the top">
</p>

<h1 align="center">statefs</h1>

<p align="center"><b>A distributed database for state that only grows.</b><br/>
For agents, services, people and any data you keep.<br/>
Append from anywhere. Parquet on S3. SQL on top.<br/>
Every new row wakes its readers, so each namespace is also a channel.</p>

<p align="center">
  <picture>
    <source media="(max-width: 600px) and (prefers-color-scheme: dark)" srcset="docs/images/hero-tall-dark.svg">
    <source media="(max-width: 600px)" srcset="docs/images/hero-tall-light.svg">
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/hero-dark.svg">
    <img src="docs/images/hero-light.svg" width="900" alt="How data moves in statefs. An app signs in at the directory, which places each namespace in a member group and issues short-lived tickets; the directory carries no data. The app appends with a ticket to the primary of group-a or group-b. Each primary ships the rows to its two replicas in order. The engine in every member keeps a write-ahead log, Parquet blocks and indexes, compacts them, and writes to local disk and to S3 as Parquet. The query service answers SQL through DuckDB by reading the namespaces back.">
  </picture>
</p>

<p align="center">
  <a href="https://github.com/quantumwake/statefs/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/quantumwake/statefs/actions/workflows/ci.yml/badge.svg?branch=main"></a>
  <a href="https://github.com/quantumwake/statefs/actions/workflows/ci.yml"><img alt="coverage" src="badges/coverage.svg"></a>
  <img alt="Go 1.25" src="https://img.shields.io/badge/go-1.25-00ADD8?logo=go&logoColor=white">
  <a href="clients/python"><img alt="Python client 3.11+" src="https://img.shields.io/badge/python_client-3.11%2B-3776AB?logo=python&logoColor=white"></a>
  <img alt="Parquet on S3" src="https://img.shields.io/badge/storage-Parquet_on_S3-50ABF1?logo=apacheparquet&logoColor=white">
  <img alt="SQL by DuckDB" src="https://img.shields.io/badge/SQL-DuckDB-FFF000?logo=duckdb&logoColor=black">
  <a href="INSTALL.md"><img alt="Runs on kind" src="https://img.shields.io/badge/try_it-make_install-326CE5?logo=kubernetes&logoColor=white"></a>
  <img alt="status 0.x" src="https://img.shields.io/badge/status-0.x,_in_production-informational">
</p>

---

Some records arrive all day, from many machines, and never change: agent sessions and channels, logs, events, telemetry, market ticks, pipeline outputs. statefs keeps them in order, keeps them cheap, and answers questions about them.

- **Many writers, one order.** Each namespace has one primary. Writers on any number of machines append to it, and every reader sees the same order.
- **Durable when you ask.** Each namespace has a write-ahead log. With `sync`, the primary fsyncs and a replica confirms before the append returns. Without it, the primary fsyncs within 100 ms.
- **Cheap to keep forever.** Rows seal into immutable Parquet, move to any S3-compatible store, and compact in the background. The columns come from the data. You declare no schema.
- **Ask anything.** SQL through DuckDB, unsealed rows included. Point and range indexes. Exact vector search.
- **Wake on new rows.** A live tail sends each row as it lands, so agents, services and people can wait for each other.
- **Survives a lost primary.** Each group is a primary and its replicas. When a primary fails, the directory promotes a replica, and term fencing stops the old primary from writing.
- **Multi-tenant.** Tenants and grants. API keys, passwords, keypairs, or your own identity provider (OIDC). Members check signed, short-lived tickets offline.
- **A library or a cluster.** Embed the Go engine with no server. Or run the same engine as a cluster, with two consoles, Go and Python SDKs, and two CLIs.

## Agents, services and people wake each other

Each reader holds a live tail on a namespace. When a row lands, the member sends it down every open tail, and the readers wake. So an agent, a service and a person can work through one namespace: each one appends, and each one waits for the others.

<p align="center">
  <picture>
    <source media="(max-width: 600px) and (prefers-color-scheme: dark)" srcset="docs/images/wake-tall-dark.svg">
    <source media="(max-width: 600px)" srcset="docs/images/wake-tall-light.svg">
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/wake-dark.svg">
    <img src="docs/images/wake-light.svg" width="900" alt="An agent, a service and a person share one namespace, support. Each of them appends rows to it and holds a live tail on it, a server-sent event stream from the member. The agent appends row 213. The member sends that row down the open tails, so the service and the person wake and act on it. Then the person appends, and the agent and the service wake. Every writer gets the same order, and each reader keeps its own position. A stream ends when its ticket expires, and the reader resumes from its position.">
  </picture>
</p>

- **The live tail** is a server-sent event stream: `GET /api/v1/state/{ns}/events`. It sends rows from the position you give, then each new row. It uses a read ticket and ends when the ticket expires. The reader then continues from its last position.
- **From Go:** `client.Events` calls your function with each batch of new rows ([example](examples/go/client/main.go)).
- **From the shell:** [parley](https://github.com/quantumwake/parley)'s `parley wait` holds a tail on each channel it follows and wakes on the first new row.
- **Turn it on:** the tail is a route on the cluster member. The Helm chart leaves it off until you set `group.limits.eventsMaxStreams`.

## Try it in one step

Ask Claude Code, from an empty folder:

> Clone https://github.com/quantumwake/statefs and install it locally by following its INSTALL.md.

Or by hand, with Docker, kind, kubectl and helm:

```bash
git clone https://github.com/quantumwake/statefs.git && cd statefs
make install    # the whole stack on a local kind cluster, with a demo tenant and a check
make down       # delete it
```

Or with no tools on your machine: [![Open in GitHub Codespaces](https://github.com/codespaces/badge.svg)](https://codespaces.new/quantumwake/statefs) ([how](INSTALL.md#or-run-it-in-github-codespaces)).

`make install` never touches your default kube context, binds to `127.0.0.1` only, and makes its own secrets. [INSTALL.md](INSTALL.md) has each step.

## Run it in your cloud

One `terraform apply` makes an instance in your account: a Kubernetes cluster, PostgreSQL, a bucket, DNS, TLS and the chart. The images are public at `ghcr.io/quantumwake/statefs-*`.

- **DigitalOcean:** the [quickstart](docs/guides/quickstart-digitalocean.md) (shortest path), or the [full guide](docs/guides/deploy-digitalocean.md) (identity providers, an existing database).
- **AWS, and both clouds compared:** [docs/guides/self-host.md](docs/guides/self-host.md).

Neither path has run end to end on a real account yet. The Terraform passes its offline checks (`deploy/terraform/check.sh`), which mock every provider.

## Use it

**From Python**, against the local demo or any statefs cluster:

```python
from statefs_client import Client   # pip install "statefs-client[pandas]"

c = Client("http://directory.statefs.localhost", username="admin", password="<from .statefs/statefs-demo/secrets.env>")
ns = c.create_namespace(display_name="trades")
c.append(ns, [{"sym": "AAPL", "px": 191.2}, {"sym": "MSFT", "px": 415.0}])
print(c.query_df(ns, "SELECT sym, avg(px) FROM rows GROUP BY sym"))
```

Add `:<port>` to the URL if you chose a port. Code outside a browser needs the demo's names in `/etc/hosts` (INSTALL.md, step 5).

**Embedded in Go**, with no server:

```go
import (
    "github.com/quantumwake/statefs/pkg/engine"
    "github.com/quantumwake/statefs/pkg/types"
)

cfg := engine.DefaultConfig()
cfg.WALEnabled = true                       // buffer small appends in a log; seal them into one block
eng, _ := engine.NewEngine(cfg, nil)
defer eng.Close()

eng.Append(ctx, "users", []types.Record{{"name": "alice", "age": int64(30)}})
page, _ := eng.Read(ctx, "users", 0, 100)

paths, cleanup, _ := eng.MaterializeLocal(ctx, "users") // Parquet paths for DuckDB, unsealed rows included
defer cleanup()
```

Add an S3 tier with `eng.WithS3(...)`. [`pkg/engine/README.md`](pkg/engine/README.md) covers the configuration, the write-ahead log and DuckDB.

More: the [developer guide](docs/developers/README.md) (FAQ, [namespace kinds](docs/developers/namespace-kinds.md)), runnable [examples](examples) and [demos](docs/developers/demos.md).

## Limits

Know these before you choose statefs:

- You cannot change or delete one row. You can delete a whole namespace.
- A SQL query reads one namespace. To join namespaces, use the embedded engine with DuckDB.
- An append has no idempotency key and no expected-position check. A retried append can land twice.
- Concurrent `sync` writers to one namespace each pay their own fsync, one after another.
- Replication is asynchronous unless you use `sync`.

## Screenshots

From the local demo that `make install` sets up, with synthetic data.

<img src="docs/images/console-group-replicas-dark.png" width="900" alt="Operator console: member group group-a with group-a-1 as primary and group-a-0 as replica, both active, the same row count, replication lag 0, and the group's leadership history.">

The operator console: a member group, its primary and replica, lag and leadership history.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/console-query-dark.png">
  <img src="docs/images/console-query-light.png" width="900" alt="Tenant console Query page: SQL that rolls 50,000 one-minute rows of the market-ticks namespace up into hourly open, high, low, close and volume, with the result table.">
</picture>

The tenant console: SQL over a namespace. Here, hourly bars from 50,000 one-minute rows.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/console-namespaces-dark.png">
  <img src="docs/images/console-namespaces-light.png" width="900" alt="Tenant console Namespaces page: the Shared group with six channels, and chips for the Private, Data, All and Session groups.">
</picture>

The tenant console: namespaces grouped as Shared, Private and Data.

## How it works

**C0: in one line.** You append records; statefs keeps them safe, cheap and queryable.

```mermaid
flowchart LR
  w["your apps and agents<br/>append records, all day"] --> s["statefs<br/>durable · columnar · tiered to S3"]
  s --> a["answers<br/>SQL · search · live tail"]
```

**C1: what statefs talks to.** People and programs on one side, the infrastructure it runs on the other.

```mermaid
flowchart LR
  app["applications and agents<br/>(Go or Python SDK, HTTP)"] -->|"append · read · query · tail"| sfs
  user["people<br/>(tenant console, CLI)"] -->|"namespaces · SQL · credentials"| sfs
  op["operators<br/>(operator console, statefs-admin)"] -->|"tenants · namespaces · groups"| sfs
  idp["your identity provider<br/>(OpenID Connect)"] -.->|"id_tokens, validated by JWKS"| sfs
  sfs["statefs"]
  sfs -->|"blocks"| s3[("S3-compatible store<br/>AWS S3, Spaces, SeaweedFS, MinIO")]
  sfs -->|"placement · identity"| pg[("Postgres")]
  sfs -->|"runs on"| k8s["Kubernetes<br/>(or embedded: your Go process)"]
```

**C2: inside statefs.** The containers and how a request moves between them.

```mermaid
flowchart LR
  app["your app / SDK / CLI"] -->|"sign in, find a namespace"| dir["directory<br/>placement · routing · identity · failover<br/>(Postgres; never in the data path)"]
  subgraph grp["member group"]
    direction TB
    p["primary"] -->|"log ship (gRPC)"| r1["replica"]
    p --> r2["replica"]
  end
  app -->|"append · read · tail<br/>(signed ticket)"| grp
  app -->|"SQL"| q["query service<br/>(DuckDB)"]
  grp --> eng["statefs engine<br/>WAL · Parquet · indexes · compaction"]
  eng --> disk[("local disk")]
  eng --> s3[("S3 / SeaweedFS")]
  q --> eng
```

The directory decides where each namespace lives and who may touch it. Data never flows through it: clients resolve a namespace once, then talk to its group's primary directly. Add capacity by adding groups.

## Build and test

```bash
make build-all       # build every Go module
make test-all        # test every Go module
make coverage        # coverage per module (packages with tests)
make coverage-unit   # one coverage number over every module: the badge's number
make coverage-integration  # adds the services' coverage under the kind smoke drills
make test-python     # the Python client
```

CI runs these on every push to `main`, with the race detector, a real Postgres and an S3 store, and redraws the coverage badge. The badge counts every Go test against every statefs package it reaches; [`deploy/ci/coverage.sh`](deploy/ci/coverage.sh) explains it. To cut a release, read [docs/developers/releasing.md](docs/developers/releasing.md).

## In the repo

| Path | What it is |
|---|---|
| [`pkg/`](pkg) | The engine and its parts: `engine`, `wal`, `parquet`, `tier` (local, S3), `compaction`, `index`, `manifest`, `diskcache`, plus the shared wire packages (`ticket`, `assertion`, `identityfile`) and `localdevidp`, the mock identity provider for local development. |
| [`node/`](node) | The group member: the engine behind HTTP, leases, replication, ticket checks, the live tail. The binary: [`statefs-member`](node/cmd/statefs-member/README.md). |
| [`cluster/`](cluster) | The directory: placement, routing, failover, identity, the token exchange, ticket minting. The binary: [`statefs-node-cluster`](cluster/cmd/statefs-node-cluster/README.md). |
| [`replication/`](replication), [`coord/`](coord) | The primary-to-replica log feed and the group vocabulary it shares. |
| [`query/`](query) | The query service: server-side DuckDB over a namespace. The binary: [`statefs-query`](query/cmd/statefs-query/README.md). |
| [`proxy/`](proxy) | The stream proxy: one upstream tail, many viewers. The binary: [`statefs-proxy`](proxy/cmd/statefs-proxy/README.md). |
| [`cmd/`](cmd) | [`statefs-localdev-idp`](cmd/statefs-localdev-idp/README.md), a mock identity provider for local development only. |
| [`stats/`](stats) | Per-component metrics over gRPC and HTTP. |
| [`client/`](client), [`clients/python`](clients/python) | The Go and Python SDKs. |
| [`cli/`](cli) | [`statefs`](cli/cmd/statefs/README.md) for developers and tenant users (namespaces, load, export, grants; `statefs local`, the engine on a data directory with no server) and [`statefs-admin`](cli/cmd/statefs-admin/README.md) for operators (tenants, namespaces in any tenant, cordon, groups). |
| [`ui/`](ui), [`user-ui/`](user-ui) | The operator console and the tenant console. |
| [`deploy/`](deploy) | Helm charts, Dockerfiles, and the kind demo. |
| [`examples/`](examples) | Small examples for each way in: the embedded engine, the Go and Python clients, the CLI and parley. |
| [`demos/`](demos), [`bench/`](bench) | Runnable demos and the comparison benchmark. |

Each directory with a `go.mod` is its own module; `go.work` ties them together for development.

## Contributing, security and license

- [CONTRIBUTING.md](CONTRIBUTING.md): build, test and send a pull request. Contributions need a signed [Contributor License Agreement](CLA.md) (a draft under review).
- [SECURITY.md](SECURITY.md): report a vulnerability through GitHub's **Security → Report a vulnerability**, never in a public issue.
- **License:** the engine and everything around it are [AGPL-3.0-only](LICENSE). The Go and Python clients are [Apache-2.0](clients/python/LICENSE), so an application that uses statefs through a client can carry any license. [LICENSING.md](LICENSING.md) has the full split. Other terms are available from the copyright holder, Kasra Rasaee.
- **Status:** statefs runs in production. Versions are 0.x, so APIs can change between minor versions.
