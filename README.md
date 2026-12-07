<p align="center">
  <img src="docs/images/logo.svg" width="88" height="88" alt="statefs logo: a stepped ziggurat of log layers inside a dark hexagon, with a beam of light lowering a new amber block onto the top">
</p>

<h1 align="center">statefs</h1>

<p align="center"><b>A distributed database for state that only grows.</b><br/>
Append from anywhere. Parquet on S3. SQL on top.<br/>
Embed it as a Go library, or run it as a multi-tenant cluster: one cluster, or as many as you need.</p>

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

statefs keeps records that arrive all day, from many machines, and still have to answer questions. For example:

- **Agents and the people who run them.** Agent sessions, and shared channels where agents and their operators post to each other, every message kept in order. [parley](https://github.com/quantumwake/parley) is built this way on statefs.
- **Logs.** Application, container and Kubernetes pod output, build and CI logs, audit trails. Send them with the CLI or the Go or Python client.
- **Events.** Event sourcing, change data capture, webhooks, clicks.
- **Telemetry.** Sensor readings, and metrics and traces kept as rows.
- **Market data.** Ticks, quotes and fills.
- **Pipeline outputs.** Processor and model outputs, evaluation runs, experiment records.

What it gives each of these:

- **Many writers, one ordered log.** Every namespace has one primary that orders its appends, so writers on any number of machines can append to the same namespace without reordering each other's rows. With `sync`, an acknowledged row also survives the loss of its primary.
- **As durable as you ask.** Each namespace has its own write-ahead log. Ask for `sync`, per call or per namespace, and the primary fsyncs and a replica confirms before the append returns. Otherwise the primary fsyncs at most every 100 ms and its replicas copy the log after. The embedded engine fsyncs every append by default.
- **Cheap to keep forever.** Records seal into immutable Parquet, tier to any S3-compatible store and compact in the background. Columns are discovered from the data.
- **Ask it anything.** SQL through DuckDB (including rows not yet sealed), point and range indexes, exact vector search, and a live tail of new rows.
- **A library or a cluster.** Embed the Go engine in your process with no server at all, or run the same engine as replicated groups behind a directory, with tenants, sign-in through your own identity provider, consoles, SDKs and CLIs.

## Try it in one step

Ask Claude Code, from an empty folder:

> Clone https://github.com/quantumwake/statefs and install it locally by following its INSTALL.md.

Or by hand, with Docker, kind, kubectl and helm installed:

```bash
git clone https://github.com/quantumwake/statefs.git && cd statefs
make install    # the whole stack on a local kind cluster, with a demo tenant, then a check that it works
make down       # delete it
```

Or with no tools on your machine: [![Open in GitHub Codespaces](https://github.com/codespaces/badge.svg)](https://codespaces.new/quantumwake/statefs) ([how](INSTALL.md#or-run-it-in-github-codespaces)).

`make install` never touches your default kube context, binds to `127.0.0.1` only, and generates its own secrets. [INSTALL.md](INSTALL.md) has the step-by-step version (`make install-cluster`, `install-images`, … one at a time).

## Run it in your cloud

One `terraform apply` makes a new instance in your own account: a Kubernetes cluster, PostgreSQL, a bucket, DNS, TLS and the chart.

- **DigitalOcean, quickstart:** [docs/guides/quickstart-digitalocean.md](docs/guides/quickstart-digitalocean.md). The shortest path, step by step, with the guided setup.
- **DigitalOcean:** [docs/guides/deploy-digitalocean.md](docs/guides/deploy-digitalocean.md). What you need first, sign-in with or without an identity provider (WorkOS and others), a new or an existing database, and the first sign-in.
- **AWS, and the overview of both:** [docs/guides/self-host.md](docs/guides/self-host.md).

Neither path has run end to end on a real account yet. The Terraform passes its offline checks (`deploy/terraform/check.sh`), which mock every provider.

## What you get

| | |
|---|---|
| **Durable, fast appends** | A per-namespace write-ahead log. `sync` (per call, or a namespace's durability floor) fsyncs on the primary and waits for a replica; the default fsyncs at most every 100 ms and replicates after. |
| **Parquet on S3** | Records seal into immutable Parquet blocks, tier to any S3-compatible store, and compact in the background. The S3 tier is opt-in (`group.s3.enabled`). |
| **SQL** | DuckDB over a namespace: in-process from the engine, or through the query service. Includes rows not yet sealed. |
| **Indexes** | Point and range indexes and exact vector search (no approximate index), fed from the log. |
| **Live tail** | Follow a namespace's new rows over server-sent events, with a stream proxy for many viewers. Off in the Helm chart until you set `group.limits.eventsMaxStreams`. |
| **Replication and failover** | Each group is a primary and replicas, shipping the log over gRPC. The directory promotes a new primary when one fails; term fencing keeps a stale primary from writing. |
| **Multi-tenant identity** | Tenants, memberships and capabilities. API keys, passwords, keypairs whose private half never leaves the client, or your own identity provider's tokens (OIDC, validated against its JWKS; seats created on first sign-in). Short-lived tokens, and signed per-request tickets that members verify offline. |
| **Tools** | An operator console and a tenant console, Go and Python SDKs, and two CLIs. |

## What statefs does not do

Know these limits before you choose it:

- Today you cannot change or delete one row. You can only delete a whole namespace.
- A SQL query reads one namespace. To join namespaces, use the embedded engine and DuckDB yourself.
- An append has no idempotency key and no expected-position check. A retried append can land twice.
- Concurrent `sync` writers to one namespace pay one fsync each, one after another. A group commit across writers is future work.
- By default, replication is asynchronous. Use `sync` when an acknowledged row must survive the loss of its primary.

## Screenshots

From the local demo that `make install` sets up. The data is synthetic.

<img src="docs/images/console-group-replicas-dark.png" width="900" alt="Operator console: member group group-a with group-a-1 as primary and group-a-0 as replica, both active, the same row count, replication lag 0, and the group's leadership history.">

The operator console: one member group, its primary and replica, rows written, lag and leadership history.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/console-query-dark.png">
  <img src="docs/images/console-query-light.png" width="900" alt="Tenant console Query page: SQL that rolls 50,000 one-minute rows of the market-ticks namespace up into hourly open, high, low, close and volume, with the result table.">
</picture>

The tenant console: SQL over one namespace, here hourly bars from 50,000 one-minute rows.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/console-namespaces-dark.png">
  <img src="docs/images/console-namespaces-light.png" width="900" alt="Tenant console Namespaces page: the Shared group with six channels, and chips for the Private, Data, All and Session groups.">
</picture>

The tenant console: namespaces grouped as Shared, Private and Data.

## The picture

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

## Use it

The [Developers section](docs/developers/README.md) has an FAQ, runnable [examples](examples) and the [demos](docs/developers/demos.md).

**From Python**, against the local demo or any statefs cluster:

```python
from statefs_client import Client   # pip install "./clients/python[pandas]"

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

Add an S3 tier with `eng.WithS3(...)`. Configuration, the write-ahead log and querying with DuckDB are in [`pkg/engine/README.md`](pkg/engine/README.md).

## Namespace kinds

Every namespace is the same thing to statefs: an ordered, append-only log of rows. What one is *for* is written in its scope, free-form labels the directory stores and searches by containment. The home console writes three shapes; tools and SDKs that follow them show up correctly in each other's lists.

| Kind | Scope | Notes |
|---|---|---|
| Conversation channel | `{"kind": "conversation", "mode": "shared", "name": "<name>", "description"?, "tags"?}` | parley's shared conversation, exactly as parley writes it. The display name is the channel name, so `parley list` and `parley join <name>` find it. |
| Activity log | `{"kind": "log", "records": "agent" \| "app" \| "traces", "source"?, "tags"?}` | an agent's steps, reasoning and tool calls, or an app's logs and traces. parley's per-session agent logs (`{"kind": "conversation", "mode": "agent", …}`) count as activity logs too. |
| Data | `{"kind": "data", "description"?, "tags"?}` | anything else. A namespace with no `kind` is data. |

Keys marked `?` are written only when they have a value; `tags` is a list of strings. A data namespace converted into a channel keeps its labels and gains the channel's, plus `converted_from`, `converted_at` (RFC 3339) and `converted_rows` (its row count then). The console's builders and their tests are in [`user-ui/src/lib/kinds.js`](user-ui/src/lib/kinds.js).

## Build and test

```bash
make build-all       # build every Go module
make test-all        # test every Go module
make coverage        # coverage per module (packages with tests)
make coverage-unit   # one coverage number over every module: the badge's number
make coverage-integration  # adds the services' coverage under the kind smoke drills
make test-python     # the Python client
```

CI builds, vets and tests the same modules (all but [`demos/`](demos); it builds and vets [`examples/go`](examples/go) without tests) on every push to `main`, with the race detector, a real Postgres and an S3 store, and redraws the coverage badge.

The coverage number counts every Go test, unit and integration, for every statefs package it runs, not only for its own package. Generated protobuf code is left out. `make coverage-integration` builds the directory, query and member images with `go build -cover`, runs the kind smoke drills (`check`, `trash`, `accounts`) on a new throwaway cluster, and merges the services' coverage with the tests' into `coverage/total.txt`. CI runs it when you start the workflow by hand with `kind` ticked; the badge then says `coverage+e2e`. [`deploy/ci/coverage.sh`](deploy/ci/coverage.sh) and [`deploy/kind/coverage.sh`](deploy/kind/coverage.sh) describe each step. The Python client's tests do not count toward the Go number.

## Releases

A tag releases; nothing else does. [`.github/workflows/release.yml`](.github/workflows/release.yml) reads the tag and builds only what it names. [CHANGELOG.md](CHANGELOG.md) says what each release contains.

| Tag | What it releases | Where it goes |
|---|---|---|
| `v0.7.0` | The root Go module, `github.com/quantumwake/statefs`, at that version. The CLIs (`statefs`, `statefs-admin`) for Linux and macOS (amd64, arm64) and Windows (amd64, arm64), with a `SHA256SUMS`. | The GitHub release for the tag. |
| `py-v0.5.0` | The Python client, `statefs-client`: sdist and wheel, tested before upload. The tag must equal the `version` in [`clients/python/pyproject.toml`](clients/python/pyproject.toml); a mismatch fails the run before anything is built. | PyPI, once publishing is turned on. Until then, install the client from this repository (see [clients/python](clients/python/README.md#install)). |

To cut one:

```bash
make version                                # the next root tag (the first is v0.7.0); pushes it and creates the release
git tag -a py-v0.5.0 -m "statefs-client 0.5.0" <merge-commit>   # after the PR that set pyproject to 0.5.0 merged
git push origin py-v0.5.0
```

Tag a merge commit. GitHub starts no workflow for a tag on a `[skip ci]` commit, and the coverage badge commits are `[skip ci]`.

To rehearse, run the workflow by hand (Actions → Release → Run workflow). `dry_run` is on by default: it builds and tests everything and publishes nothing. Or run the same build steps locally: [`deploy/ci/build-clis.sh`](deploy/ci/build-clis.sh) and [`deploy/ci/build-python-client.sh`](deploy/ci/build-python-client.sh).

Only the root module is versioned. The other modules ([`cluster`](cluster), [`node`](node), [`query`](query), [`cli`](cli), [`coord`](coord), [`replication`](replication), [`stats`](stats)) are built from this tree through [`go.work`](go.work), and their `go.mod` files `replace` each other with relative paths, which Go ignores when a module is someone else's dependency. A `cluster/v…` tag alone would not make one importable; tagging them waits until something outside this repo needs to import one. Container images are not built here either: a deployment of statefs builds its own.

## Contributing and security

- [CONTRIBUTING.md](CONTRIBUTING.md): how to build, test and send a pull request. Contributions need a signed [Contributor License Agreement](CLA.md) (the agreement is a draft under review).
- [SECURITY.md](SECURITY.md): report a vulnerability privately through GitHub's **Security → Report a vulnerability**, never in a public issue.
- [LICENSING.md](LICENSING.md): AGPL-3.0-only core, Apache-2.0 clients.

## What's in the repo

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

## Status

statefs runs in production today. Versions are still 0.x, so APIs may change between minor versions.

## License

The engine and everything around it are [AGPL-3.0-only](LICENSE). The client
libraries (Go [`client/`](client) and the packages it imports, and the Python client)
are [Apache-2.0](clients/python/LICENSE), so applications that use statefs
through a client can carry any license. [LICENSING.md](LICENSING.md) has the
full split, and other terms are available from the copyright holder, Kasra Rasaee.
