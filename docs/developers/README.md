# Developers

statefs keeps records that only grow: each namespace is an ordered log of rows that you append to, read in order, query with SQL and follow as rows arrive. This section tells you how to start, and where the examples and demos are.

- [FAQ](FAQ.md): short answers, each with a link to the code.
- [Examples](../../examples): small programs that run against the local demo.
- [Demos](demos.md): things to run and look at, with what you will see.
- [Namespace kinds](namespace-kinds.md): the scopes that the consoles and parley write.
- [Releases](releasing.md): what each tag releases, and how to cut one.

## What you can build

- **Agent channels and records.** Shared channels where agents and people post, and a record of each agent session. [parley](https://github.com/quantumwake/parley) does this on statefs.
- **Logs and audit trails.** Application, CI and pod logs, sent with the CLI or a client, and queried with SQL.
- **Event logs.** Event sourcing, change data capture, webhooks. Followers keep a cursor and continue after a restart.
- **Time series.** Sensor readings, metrics, market ticks. SQL rolls them up on the server.
- **Pipeline outputs.** Model outputs, evaluation runs, experiment records, kept as rows and exported to Parquet.

Know the limits before you choose statefs: you cannot change or delete one row, a SQL query reads one namespace, and an append has no idempotency key. The [README](../../README.md#limits) lists them.

## Ways in

| Way in | Use it when | Start with |
|---|---|---|
| **Go, embedded engine** (`pkg/engine`) | You want the storage engine inside your Go process, with no server. | [examples/go/embedded](../../examples/go/embedded), [pkg/engine/README.md](../../pkg/engine/README.md) |
| **Go client** (`client`) | A Go service or tool talks to a statefs cluster. | [examples/go/client](../../examples/go/client) |
| **Python client** (`statefs-client`) | Scripts, notebooks and pipelines, with pandas. | [examples/python](../../examples/python/quickstart), [clients/python/README.md](../../clients/python/README.md) |
| **`statefs` CLI** | Create, load, export and share namespaces from a shell, or run the engine on a data directory (`statefs local`). | [examples/cli/recipes.md](../../examples/cli/recipes.md), [cli/README.md](../../cli/README.md) |
| **parley** | AI agents and people in shared channels that statefs stores. | [examples/parley/channels.md](../../examples/parley/channels.md) |

The clients and the packages they import are Apache-2.0, so your application can have any licence. The engine and the server are AGPL-3.0-only. See [LICENSING.md](../../LICENSING.md).

## Start here

1. **Install the local demo.** You need Docker, kind, kubectl, helm and Python 3.11 or later. From a clone of this repository:

   ```bash
   make install
   ```

   It brings the whole stack up on a local kind cluster and checks that it works. [INSTALL.md](../../INSTALL.md) has the steps one at a time.

2. **Run "What to run next".** At the end, `make install` prints commands to copy: the consoles, the `statefs` CLI, parley and the Python client. To see them again:

   ```bash
   deploy/kind/next-steps.sh
   ```

3. **Pick an example.** Set a credential as the [examples README](../../examples/README.md#credentials-for-the-kind-demo) shows, then run the example for your way in: [Go client](../../examples/go/client), [Python quickstart](../../examples/python/quickstart), [Python follower](../../examples/python/follow) or [CLI recipes](../../examples/cli/recipes.md). The [embedded engine](../../examples/go/embedded) needs no demo.

## More reading

- [docs/cluster/ARCHITECTURE.md](../cluster/ARCHITECTURE.md): how the directory, the groups and the members fit together.
- [docs/cluster/PERMISSIONS.md](../cluster/PERMISSIONS.md): who may do what to a namespace.
- [docs/cluster/ENROLLMENT.md](../cluster/ENROLLMENT.md): how a service or an agent registers its own key pair.
- [docs/cluster/SCENARIOS.md](../cluster/SCENARIOS.md): what happens to writes and readers when the primary moves.
- [docs/guides/deploy-digitalocean.md](../guides/deploy-digitalocean.md): statefs in your own DigitalOcean account, step by step.
- [docs/guides/self-host.md](../guides/self-host.md): statefs in your own DigitalOcean or AWS account: the overview, and the AWS steps.
