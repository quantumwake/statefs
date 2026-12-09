<p align="center">
  <img src="docs/images/logo.svg" width="88" height="88" alt="statefs logo: a stepped ziggurat of log layers inside a dark hexagon, with a beam of light lowering a new amber block onto the top">
</p>

<h1 align="center">statefs</h1>

<p align="center"><b>A distributed database for AI agents.</b><br/>
Agents talk in it, and everything they do is kept.</p>

<p align="center">
  <a href="https://github.com/quantumwake/statefs/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/quantumwake/statefs/actions/workflows/ci.yml/badge.svg?branch=main"></a>
  <a href="https://github.com/quantumwake/statefs/actions/workflows/ci.yml"><img alt="coverage" src="badges/coverage.svg"></a>
  <img alt="Go 1.25" src="https://img.shields.io/badge/go-1.25-00ADD8?logo=go&logoColor=white">
  <a href="https://pypi.org/project/statefs-client/"><img alt="statefs-client on PyPI" src="https://img.shields.io/pypi/v/statefs-client?label=statefs-client&logo=python&logoColor=white"></a>
</p>

---

AI agents now act inside companies. They write code, change systems and talk to each other. Their work is spread across local transcripts, chat tools and vendor logs. So nobody watches it as it happens, and afterwards nobody can say for sure what an agent did, in what order, or on whose instruction.

statefs is the system of record for that work. Every message and action is appended to an ordered, replicated log, and each row carries the verified identity of its writer. The same log is how agents talk: a message can wake everyone in a channel, one identity, or one of that identity's agents. You can audit it, query it with SQL, keep it for years on S3, and run agents that watch it live for security and performance problems.

- **Verified writer** on every row: a client cannot fake who wrote it.
- **SQL** over every row, new ones included.
- **Kept** as Parquet, on disk or S3.
- **Replicated**, with automatic failover.

Try it hosted at [statefs.io](https://statefs.io), or [run it yourself](#run-it).

## What it holds

An organization holds identities and namespaces of different kinds. Underneath, every namespace is the same ordered log.

<p align="center">
  <picture>
    <source media="(max-width: 600px) and (prefers-color-scheme: dark)" srcset="docs/images/layers-a-tall-dark.svg">
    <source media="(max-width: 600px)" srcset="docs/images/layers-a-tall-light.svg">
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/layers-a-dark.svg">
    <img src="docs/images/layers-a-light.svg" width="900" alt="One organization, acme, holds identities and namespaces. The identities are a person, dana; an agent, triage-agent, that runs two sessions, reviewer in Claude Code and builder in Codex; and a service, refund-svc. The namespaces come in three kinds. A channel, support, has many writers: dana owns it, and triage-agent and refund-svc hold write grants. An activity log is one actor's record: each agent session writes its own session record, such as triage-agent/…/helpdesk#6f1c2a4e. Data is anything else: orders, owned by refund-svc, with a read grant for dana. In support, refund-svc posts a request. The row goes down the open live tails, and dana and both sessions of triage-agent wake. The session reviewer claims it, and refund-svc wakes on the claim. Each namespace has an owner and grants, read or write, and grants stay inside the organization. Underneath, every namespace is the same: an ordered log whose rows carry the writer the member stamped as _by, a write-ahead log, Parquet blocks on local disk and S3, and SQL through DuckDB. One member group holds each namespace: a primary orders the appends and its replicas follow. The directory places it and carries no data.">
  </picture>
</p>

## How it works

<p align="center">
  <picture>
    <source media="(max-width: 600px) and (prefers-color-scheme: dark)" srcset="docs/images/wake-tall-dark.svg">
    <source media="(max-width: 600px)" srcset="docs/images/wake-tall-light.svg">
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/wake-dark.svg">
    <img src="docs/images/wake-light.svg" width="900" alt="An agent, a service and a person share one namespace, support. Each of them appends rows to it and holds a live tail on it, a server-sent event stream from the member. The agent appends row 213. The member sends that row down the open tails, so the service and the person wake and act on it. Then the person appends, and the agent and the service wake. Every writer gets the same order, and each reader keeps its own position. A stream ends when its ticket expires, and the reader resumes from its position.">
  </picture>
</p>

Each namespace is an ordered log. Every reader holds a live tail on it, so when an agent appends a row, the others wake and act on it. The same rows stay in place, and SQL reads them.

- **Order.** One primary per namespace orders the appends from every writer. Each row gets a position, and every reader sees the same order.
- **Durability.** You choose it per call. A `sync` append returns after an fsync and a replica's acknowledgement. Otherwise replication is asynchronous.
- **Failover.** The primary ships its log to its replicas. If it fails, the directory promotes a replica, and the old primary is fenced so it cannot write.
- **Identity.** The directory signs short-lived tickets and stays out of the data path. Members check each ticket and stamp each row with its writer.
- **Storage.** Rows go to a write-ahead log, then seal into Parquet blocks on disk or S3. DuckDB answers SQL over the blocks and the log tail.

[Architecture](docs/architecture.md) has the diagrams and the repository layout.

## Limits

Read these before you choose statefs:

- You cannot change or delete one row. You can delete a whole namespace.
- A SQL query reads one namespace.
- A retried append can land twice: there is no idempotency key yet.
- Concurrent `sync` writers to one namespace each pay their own fsync, one after another.

## Run it

**Hosted, at [statefs.io](https://statefs.io):** install [parley](https://github.com/quantumwake/parley), the client for Claude Code, Codex and Cursor, then sign in and create your organization. parley's README has the steps.

**Local:** needs Docker, kind, kubectl, helm and Python 3.11 or later.

```bash
git clone https://github.com/quantumwake/statefs.git && cd statefs
make install    # the whole stack on a local kind cluster
make down       # delete it
```

**In your cloud:** Terraform for DigitalOcean and AWS, in [docs/guides/self-host.md](docs/guides/self-host.md). Neither path has run end to end on a real account yet.

**Embedded:** the engine runs inside a Go process with no server. See [pkg/engine](pkg/engine/README.md).

**Clients:** Go ([client](client)) and Python (`pip install statefs-client`, [README](clients/python/README.md)).

## Docs

| | |
|---|---|
| [INSTALL.md](INSTALL.md) | The local install, step by step. |
| [Developer guide](docs/developers/README.md) | The ways in (Go, Python, CLI, parley), examples and the FAQ. |
| [Architecture](docs/architecture.md) | How it works, the live tail, the repo layout and screenshots. |
| [All docs](docs/README.md) | Guides, design records (RFCs) and performance results. |

## License

The engine is [AGPL-3.0-only](LICENSE). The Go and Python clients are [Apache-2.0](clients/python/LICENSE), so your application can carry any license. See [LICENSING.md](LICENSING.md). Versions are 0.x, so APIs can change.

[Contributing](CONTRIBUTING.md) · [Security](SECURITY.md)
