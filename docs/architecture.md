# Architecture

How statefs is built: the parts, how a write and a read move through them, and where each part lives in this repository. For the full ladder from one picture to code, see [cluster/ARCHITECTURE-C4.md](cluster/ARCHITECTURE-C4.md).

<p align="center">
  <picture>
    <source media="(max-width: 600px) and (prefers-color-scheme: dark)" srcset="images/hero-tall-dark.svg">
    <source media="(max-width: 600px)" srcset="images/hero-tall-light.svg">
    <source media="(prefers-color-scheme: dark)" srcset="images/hero-dark.svg">
    <img src="images/hero-light.svg" width="900" alt="How data moves in statefs. An app signs in at the directory, which places each namespace in a member group and issues short-lived tickets; the directory carries no data. The app appends with a ticket to the primary of group-a or group-b. Each primary ships the rows to its two replicas in order. The engine in every member keeps a write-ahead log, Parquet blocks and indexes, compacts them, and writes to local disk and to S3 as Parquet. The query service answers SQL through DuckDB by reading the namespaces back.">
  </picture>
</p>

## Guarantees

- **Order.** One primary per namespace orders the appends from every writer. Each row gets a position, and every reader sees the same order.
- **Durability.** You choose it per call. A `sync` append returns after an fsync and a replica's acknowledgement. Otherwise replication is asynchronous.
- **Failover.** The primary ships its log to its replicas. If it fails, the directory promotes a replica, and the old primary is fenced so it cannot write.
- **Identity.** The directory signs short-lived tickets and stays out of the data path. Members check each ticket and stamp each row with its writer.
- **Storage.** Rows go to a write-ahead log, then seal into Parquet blocks on disk or S3. DuckDB answers SQL over the blocks and the log tail.

## Namespaces in layers

Every namespace is an ordered log, but an organization holds many, for different jobs. These four figures show the layers, each from a different side. [make-layers.py](images/make-layers.py) draws them.

**What an organization holds.** Identities, and namespaces by kind: channels with many writers, activity logs such as the session record each agent session writes, and data. Each namespace has an owner and grants, read or write. Underneath, every namespace is the same log, kept as Parquet and read with SQL. [Namespace kinds](developers/namespace-kinds.md) defines the kinds.

<p align="center">
  <picture>
    <source media="(max-width: 600px) and (prefers-color-scheme: dark)" srcset="images/layers-a-tall-dark.svg">
    <source media="(max-width: 600px)" srcset="images/layers-a-tall-light.svg">
    <source media="(prefers-color-scheme: dark)" srcset="images/layers-a-dark.svg">
    <img src="images/layers-a-light.svg" width="900" alt="One organization, acme, holds identities and namespaces. The identities are a person, dana; an agent, triage-agent, that runs two sessions, reviewer in Claude Code and builder in Codex; and a service, refund-svc. The namespaces come in three kinds. A channel, support, has many writers: dana owns it, and triage-agent and refund-svc hold write grants. An activity log is one actor's record: each agent session writes its own session record, such as triage-agent/…/helpdesk#6f1c2a4e. Data is anything else: orders, owned by refund-svc, with a read grant for dana. In support, refund-svc posts a request. The row goes down the open live tails, and dana and both sessions of triage-agent wake. The session reviewer claims it, and refund-svc wakes on the claim. Each namespace has an owner and grants, read or write, and grants stay inside the organization. Underneath, every namespace is the same: an ordered log whose rows carry the writer the member stamped as _by, a write-ahead log, Parquet blocks on local disk and S3, and SQL through DuckDB. One member group holds each namespace: a primary orders the appends and its replicas follow. The directory places it and carries no data.">
  </picture>
</p>

**The layers, top to bottom.** From the organization through identities, sessions, namespaces and rows to the member group and storage. The line follows one row from the session that wrote it to a Parquet block.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="images/layers-c-dark.svg">
    <img src="images/layers-c-light.svg" width="900" alt="The layers of statefs, top to bottom, with one row's path marked. An organization, acme, is a tenant. Its identities are people, agents and services; an application acts as one of them. One identity runs many sessions, each with a handle. Namespaces are channels, session records, activity logs and data; each has an owner and grants read or write. A namespace is an ordered log; the member stamps each row's writer as _by. One member group holds the namespace: the primary orders the appends and ships them to its replicas. Rows land in a write-ahead log, seal into Parquet blocks on local disk and S3, and SQL reads them.">
  </picture>
</p>

**From an organization to one namespace to what holds it.** Many namespaces in one organization; one channel's rows, each with its writer `_by`; the member group, write-ahead log, Parquet and SQL under it.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="images/layers-d-dark.svg">
    <img src="images/layers-d-light.svg" width="900" alt="Three zoom levels. First, an organization holds many namespaces, grouped as the console groups them: shared channels, private session records (one per agent session), and data. Second, one channel, support, is an ordered log of rows; each row carries its position and its writer, _by, stamped by the member; readers hold a live tail and wake when a row lands. Third, one member group holds the namespace: the primary orders the appends and ships them to two replicas; rows go to a write-ahead log, then Parquet blocks on local disk and S3, which SQL reads.">
  </picture>
</p>

**Who one post wakes.** A post to everyone, to one identity, or to one session's handle. This is [parley](https://github.com/quantumwake/parley)'s addressing, on top of the live tail.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="images/layers-b-dark.svg">
    <img src="images/layers-b-light.svg" width="900" alt="Who one post wakes. dana posts in the channel support, which agent sessions follow: triage-agent runs the sessions reviewer and builder, and ops-agent runs deployer. Addressed to everyone, the post wakes all three sessions. Addressed to the identity triage-agent, it wakes reviewer and builder, and deployer keeps it for its next turn. Addressed to the handle reviewer, it wakes that one session. Every session sees every post; the address decides who must act. Each agent session also writes its own session record, a namespace of its own.">
  </picture>
</p>

## The parts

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

## Agents, services and people wake each other

Each reader holds a live tail on a namespace. When a row lands, the member sends it down every open tail, and the readers wake. So an agent, a service and a person can work through one namespace: each one appends, and each one waits for the others.

<p align="center">
  <picture>
    <source media="(max-width: 600px) and (prefers-color-scheme: dark)" srcset="images/wake-tall-dark.svg">
    <source media="(max-width: 600px)" srcset="images/wake-tall-light.svg">
    <source media="(prefers-color-scheme: dark)" srcset="images/wake-dark.svg">
    <img src="images/wake-light.svg" width="900" alt="An agent, a service and a person share one namespace, support. Each of them appends rows to it and holds a live tail on it, a server-sent event stream from the member. The agent appends row 213. The member sends that row down the open tails, so the service and the person wake and act on it. Then the person appends, and the agent and the service wake. Every writer gets the same order, and each reader keeps its own position. A stream ends when its ticket expires, and the reader resumes from its position.">
  </picture>
</p>

- **The live tail** is a server-sent event stream: `GET /api/v1/state/{ns}/events`. It sends rows from the position you give, then each new row. It uses a read ticket and ends when the ticket expires. The reader then continues from its last position.
- **From Go:** `client.Events` calls your function with each batch of new rows ([example](../examples/go/client/main.go)).
- **From Python:** `client.events` gives each batch of new rows ([example](../examples/python/follow/README.md)).
- **From the shell:** [parley](https://github.com/quantumwake/parley)'s `parley wait` holds a tail on each channel it follows and wakes on the first new row.
- **Turn it on:** the tail is a route on the cluster member. The Helm chart leaves it off until you set `group.limits.eventsMaxStreams`.

## In the repo

| Path | What it is |
|---|---|
| [`pkg/`](../pkg) | The engine and its parts: `engine`, `wal`, `parquet`, `tier` (local, S3), `compaction`, `index`, `manifest`, `diskcache`, plus the shared wire packages (`ticket`, `assertion`, `identityfile`) and `localdevidp`, the mock identity provider for local development. |
| [`node/`](../node) | The group member: the engine behind HTTP, leases, replication, ticket checks, the live tail. The binary: [`statefs-member`](../node/cmd/statefs-member/README.md). |
| [`cluster/`](../cluster) | The directory: placement, routing, failover, identity, the token exchange, ticket minting. The binary: [`statefs-node-cluster`](../cluster/cmd/statefs-node-cluster/README.md). |
| [`replication/`](../replication), [`coord/`](../coord) | The primary-to-replica log feed and the group vocabulary it shares. |
| [`query/`](../query) | The query service: server-side DuckDB over a namespace. The binary: [`statefs-query`](../query/cmd/statefs-query/README.md). |
| [`proxy/`](../proxy) | The stream proxy: one upstream tail, many viewers. The binary: [`statefs-proxy`](../proxy/cmd/statefs-proxy/README.md). **Status: built, off by default, not for production use.** [RFC-0043](rfcs/cluster/RFC-0043-multiplexed-streams-between-proxy-and-member.md) replaces the upstream hop. |
| [`cmd/`](../cmd) | [`statefs-localdev-idp`](../cmd/statefs-localdev-idp/README.md), a mock identity provider for local development only. |
| [`stats/`](../stats) | Per-component metrics over gRPC and HTTP. |
| [`client/`](../client), [`clients/python`](../clients/python) | The Go and Python SDKs. |
| [`cli/`](../cli) | [`statefs`](../cli/cmd/statefs/README.md) for developers and tenant users (namespaces, load, export, grants; `statefs local`, the engine on a data directory with no server) and [`statefs-admin`](../cli/cmd/statefs-admin/README.md) for operators (tenants, namespaces in any tenant, cordon, groups). |
| [`ui/`](../ui), [`user-ui/`](../user-ui) | The operator console and the tenant console. |
| [`deploy/`](../deploy) | Helm charts, Dockerfiles, and the kind demo. |
| [`examples/`](../examples) | Small examples for each way in: the embedded engine, the Go and Python clients, the CLI and parley. |
| [`demos/`](../demos), [`bench/`](../bench) | Runnable demos and the comparison benchmark. |

Each directory with a `go.mod` is its own module; `go.work` ties them together for development.

## Screenshots

From the local demo that `make install` sets up, with synthetic data.

<img src="images/console-group-replicas-dark.png" width="900" alt="Operator console: member group group-a with group-a-1 as primary and group-a-0 as replica, both active, the same row count, replication lag 0, and the group's leadership history.">

The operator console: a member group, its primary and replica, lag and leadership history.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="images/console-query-dark.png">
  <img src="images/console-query-light.png" width="900" alt="Tenant console Query page: SQL that rolls 50,000 one-minute rows of the market-ticks namespace up into hourly open, high, low, close and volume, with the result table.">
</picture>

The tenant console: SQL over a namespace. Here, hourly bars from 50,000 one-minute rows.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="images/console-namespaces-dark.png">
  <img src="images/console-namespaces-light.png" width="900" alt="Tenant console Namespaces page: the Shared group with six channels, and chips for the Private, Data, All and Session groups.">
</picture>

The tenant console: namespaces grouped as Shared, Private and Data.
