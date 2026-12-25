# statefs docs

| Doc | What it covers |
|---|---|
| [developers/](developers/README.md) | Start here to build on statefs: the ways in, the [FAQ](developers/FAQ.md) and the [demos](developers/demos.md). |
| [architecture.md](architecture.md) | How statefs works in pictures, the live tail, the repository layout and screenshots. |
| [cluster/ARCHITECTURE.md](cluster/ARCHITECTURE.md) | How the directory, the groups and the members fit together. |
| [cluster/SCENARIOS.md](cluster/SCENARIOS.md) | What happens to writes, replicas and clients when the primary moves. |
| [guides/quickstart-digitalocean.md](guides/quickstart-digitalocean.md) | The shortest path to a DigitalOcean instance with the guided setup: tokens, images, setup, plan, apply, check. |
| [guides/deploy-digitalocean.md](guides/deploy-digitalocean.md) | Run statefs on DigitalOcean, step by step: tokens, sign-in (WorkOS or another OpenID Connect provider), the database, first sign-in. |
| [guides/self-host.md](guides/self-host.md) | Run statefs in your own cloud account: the overview for DigitalOcean and AWS, and the AWS steps. |
| [guides/missing-rows.md](guides/missing-rows.md) | What a member does, and what you do, when its blocks do not have each row one time. |
| [Member shares and caps](../node/cmd/statefs-member/README.md#shares-and-caps) | What each live-tail cap and each read or write share does, and who is still served when one of them is full. |
| [guides/local-dev-idp.md](guides/local-dev-idp.md) | The development identity provider for local sign-in. |
| [guides/damaged-wal-file.md](guides/damaged-wal-file.md) | Repair a namespace that takes no new rows because a WAL file is damaged. |
| [cluster/ARCHITECTURE-C4.md](cluster/ARCHITECTURE-C4.md) | The platform architecture, from one picture (C0) to code (C4). |
| [cluster/GETTING-STARTED.md](cluster/GETTING-STARTED.md) | A statefs cluster on your machine, step by step. |
| [cluster/PERMISSIONS.md](cluster/PERMISSIONS.md) | Who may do what to a namespace, and where the check is. Teams and team grants are in §5.8; the design is [RFC-0039](rfcs/cluster/RFC-0039-teams.md). |
| [Permission matrix](https://statefs.io/developers/security/) | The permission matrix, generated from these tests, on statefs.io: each actor, namespace situation and operation, with the expected answer and its rule. The data is in [cluster/permission-matrix.json](cluster/permission-matrix.json). |
| [user-console-plugins.md](user-console-plugins.md) | The Plugins section of the user console: the `plugins` setting and the description format for plugin authors. |
| [cluster/UPGRADE-CREDENTIAL-HOME.md](cluster/UPGRADE-CREDENTIAL-HOME.md) | For the operator, before the first upgrade past v0.7.5: find who needs a new way to sign in, and give it. |
| [cluster/ENROLLMENT.md](cluster/ENROLLMENT.md) | How a service or an agent registers its own public key. |
| [rfcs/](rfcs) | The design records (RFCs) that code comments cite. |
| [phases/](phases) | Two phase records that code comments cite: replication (P3) and indexing (P15). |
| [evals/performance.md](evals/performance.md) | Performance results and how to reproduce them. |
| [archive/](archive) | Early design records that later RFCs replaced. |

An SR-NN ID in these docs or in code comments names a security review that
is not public. See [Security review IDs](../SECURITY.md#security-review-ids).
