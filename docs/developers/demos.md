# Demos

Things to run and look at. The first one needs Docker and kind. The Go demos need Go only, and some need the Postgres from `cluster/docker-compose`.

| Demo | Start it | What you will see |
|---|---|---|
| [The kind demo](#the-kind-demo) | `make install` | The full stack on your machine: consoles, SQL, sign-in, a check that ends in `PASS`. |
| [The mock identity provider's admin page](#the-mock-identity-providers-admin-page) | open http://idp.statefs.localhost/admin | The users of the local sign-in provider, recent sign-ins, add and remove. |
| [The Python notebooks](#the-python-notebooks) | `jupyter lab` in `clients/python/notebooks` | The Python client, step by step, with tables and charts. |
| [The replication demo](#the-replication-demo) | `make demo-play` | A primary and its replicas in a terminal dashboard; you kill and revive replicas. |
| [The cluster demo](#the-cluster-demo) | `make demo-cluster` | A switchover, a crash failover and a rejoin, then a check of every row. |
| [A cluster by hand](#a-cluster-by-hand) | [GETTING-STARTED.md](../cluster/GETTING-STARTED.md) | A directory and members in three terminals; kill the leader and see another take over. |
| [The index benchmark](#the-index-benchmark) | `make smoke-index` | What indexes cost and what they answer, checked against known answers. |

## The kind demo

```bash
make install    # about ten minutes the first time; then "What to run next"
make show       # the URLs and the sign-ins again (PASSWORDS=1 shows the passwords)
make down       # delete it
```

`make install` makes a kind cluster named `statefs-demo` and installs the `statefs` Helm chart: SeaweedFS as the S3 store, the mock identity provider, Postgres, the directory, the query service, both consoles and two members. Then `make check` signs in, creates a namespace, appends, reads back, runs SQL and signs in through the mock provider. It ends with `PASS: the demo works`. [INSTALL.md](../../INSTALL.md) has every step.

What you will see:

- **The tenant console**, http://home.statefs.localhost: namespaces grouped as Shared, Private and Data, a SQL page, members, credentials and grants.

  <img src="../images/console-namespaces-dark.png" width="700" alt="Tenant console Namespaces page: the Shared group with six channels, and chips for the Private, Data, All and Session groups.">

  <img src="../images/console-query-dark.png" width="700" alt="Tenant console Query page: SQL that rolls 50,000 one-minute rows up into hourly bars, with the result table.">

- **The operator console**, http://console.statefs.localhost (user `ops`): each member group, its primary and replicas, rows written, lag and leadership history.

  <img src="../images/console-group-replicas-dark.png" width="700" alt="Operator console: member group group-a with its primary and replica, both active, the same row count, replication lag 0.">

- **"What to run next"**: the commands for the `statefs` CLI, parley and the Python client against the demo. [`deploy/kind/next-steps.sh`](../../deploy/kind/next-steps.sh) prints it again.

The data in the screenshots is synthetic.

## The mock identity provider's admin page

The kind demo runs a mock OpenID Connect provider for "Sign in with SSO" and for CLI sign-in. Its admin page is at http://idp.statefs.localhost/admin. Sign in as `admin`; `make show PASSWORDS=1` prints the password.

What you will see: the provider's users, recent sign-ins, and buttons to add, change and remove users, export `seed.json` and reset to the seed. The page and the provider are for local development only. [docs/guides/local-dev-idp.md](../guides/local-dev-idp.md) covers both.

## The Python notebooks

Six notebooks in [clients/python/notebooks](../../clients/python/notebooks):

| Notebook | What you will see |
|---|---|
| 01 connect and store | Sign in, create a namespace, append, sync durability, read back, delete. |
| 02 bulk loading | 50,000 wide rows in batches, and what to do when a member refuses a batch as too large. |
| 03 fetching data | Find by scope and by name, `head`, `scan`, paged reads, indexes. |
| 04 querying | SQL on the server: aggregates, window functions, JSON columns, an index filter. |
| 05 following new rows | A follower with a saved cursor that continues after a restart. |
| 06 market time series | Many namespaces found by scope, analytics on the server, charts. |

Run them against the kind demo or against `local_stack.sh`, a small statefs on 127.0.0.1 with no Kubernetes. The [notebooks README](../../clients/python/notebooks/README.md) shows both.

## The replication demo

```bash
make demo-play     # 4 replicas, no automatic outages: press a replica's number to kill or revive it
make demo-calm     # 2k rows/s, 3 replicas, no outages
make demo-heavy    # 20k rows/s, 4 replicas, outages that include a 12 s blackout
```

One primary engine and real replica engines in one process, connected by gRPC on localhost. Nothing is simulated.

What you will see: a dashboard of the primary's head, append rate and write-ahead log files, each replica's position and delay, and at the end a check such as `VERIFIED: all 1 replicas hold exactly 4410 contiguous rows across 1 namespace(s) - no gaps, no duplicates.` [demos/replication-demo/README.md](../../demos/replication-demo/README.md) lists every preset and flag.

## The cluster demo

```bash
cd cluster && docker compose up -d postgres    # the directory's Postgres on 127.0.0.1:5566
make demo-cluster                              # from the repository root
```

A directory and several members in one process, with a writer and a dashboard. It plays three acts: a planned switchover, a crash of the primary during writes, and the dead member coming back empty.

What you will see: the switchover loses no rows; the crash loses the rows that the old primary acknowledged but did not ship, and the demo says how many; the returned member catches up. At the end the demo reads every member and compares heads and row order. The code is [demos/cluster-demo](../../demos/cluster-demo).

## A cluster by hand

[GETTING-STARTED.md](../cluster/GETTING-STARTED.md) starts Postgres, a directory and members in separate terminals. The member is [demos/cluster-minimal](../../demos/cluster-minimal), the smallest useful member.

What you will see: each member prints one status line per second (role, term, lease, row count). Stop the leader and another member takes over.

## The index benchmark

```bash
make smoke-index   # 200,000 rows through every phase; exits non-zero on any wrong answer
make bench-index   # 2,000,000 rows; writes a CSV and a log to bench-results/
```

What you will see: the cost of appends with no index, with indexes, and as a primary that feeds a replica, and the time of each kind of query. The benchmark checks every answer against what its generator knows. [demos/index-bench/README.md](../../demos/index-bench/README.md) explains the phases.
