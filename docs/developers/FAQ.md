# Developer FAQ

Short answers to the questions developers ask first. Each answer links to the code or the document that has the detail.

**Data model**

- [What is a namespace?](#what-is-a-namespace)
- [How do I choose a namespace id?](#how-do-i-choose-a-namespace-id)
- [What is a scope?](#what-is-a-scope)
- [Do I declare a schema?](#do-i-declare-a-schema)
- [Can I change or delete one row?](#can-i-change-or-delete-one-row)
- [How do I delete a namespace?](#how-do-i-delete-a-namespace)
- [What is the _by column?](#what-is-the-_by-column)

**Writing**

- [How durable is an append?](#how-durable-is-an-append)
- [Can many writers append to one namespace?](#can-many-writers-append-to-one-namespace)
- [Is a retried append safe?](#is-a-retried-append-safe)
- [How big can an append or a read be?](#how-big-can-an-append-or-a-read-be)
- [What happens when the primary fails?](#what-happens-when-the-primary-fails)

**Reading**

- [How do I query with SQL?](#how-do-i-query-with-sql)
- [How do I follow new rows?](#how-do-i-follow-new-rows)
- [Are there indexes and vector search?](#are-there-indexes-and-vector-search)
- [How do I export or copy a namespace?](#how-do-i-export-or-copy-a-namespace)

**Access**

- [How do I sign in?](#how-do-i-sign-in)
- [What are capabilities?](#what-are-capabilities)
- [How do I share a namespace?](#how-do-i-share-a-namespace)
- [Can I use my own identity provider?](#can-i-use-my-own-identity-provider)
- [Why is a key refused when I signed in through my identity provider?](#why-is-a-key-refused-when-i-signed-in-through-my-identity-provider)

**Running it**

- [Where does the data live?](#where-does-the-data-live)
- [How big can a namespace get?](#how-big-can-a-namespace-get)
- [How do I embed the engine in Go, with no server?](#how-do-i-embed-the-engine-in-go-with-no-server)
- [How do I run statefs on DigitalOcean or AWS?](#how-do-i-run-statefs-on-digitalocean-or-aws)
- [Does it run on Windows?](#does-it-run-on-windows)

**Tools and licence**

- [How do I connect from a notebook?](#how-do-i-connect-from-a-notebook)
- [How do I use statefs with AI agents?](#how-do-i-use-statefs-with-ai-agents)
- [What licence applies to my application?](#what-licence-applies-to-my-application)

## Data model

### What is a namespace?

A namespace is an ordered, append-only log of rows. Each row gets the next position (0, 1, 2, ...), and a position never changes. One member group stores each namespace, and the directory knows which group. Every read, write, grant and query names one namespace. See [README.md](namespace-kinds.md).

### How do I choose a namespace id?

Leave the id out, and the directory makes a UUID. If you give your own id, it must be a UUID or at least 22 random characters (letters, digits and `. _ - : @`, up to 255 bytes). The directory refuses an id that looks chosen, such as `alice-1`, because grants and tickets use the id as a handle. For a name that people read, set a display name instead. See [namespacename.go](../../cluster/pkg/api/namespacename.go).

### What is a scope?

A scope is a set of labels (JSON keys and values) on a namespace, for example `{"team": "fx", "kind": "data"}`. You find namespaces by scope: a search matches every namespace whose scope contains all the keys and values you give. `statefs find -s team=fx` and `Client.find({"team": "fx"})` do this. See [README.md](namespace-kinds.md) for the scopes the consoles and parley write.

### Do I declare a schema?

No. Rows are JSON objects, and statefs finds the columns from the data. Two rows in one namespace can have different keys. A key that is missing from a row is null in SQL. See [pkg/engine/README.md](../../pkg/engine/README.md).

### Can I change or delete one row?

Not today. A namespace is append-only: you can append rows, and you can delete the whole namespace. To change a value, append a new row and read the latest row for each key, for example with SQL. See [What statefs does not do](../../README.md#limits).

### How do I delete a namespace?

A delete moves the namespace to the trash. Members refuse writes to it, and it leaves every listing. Its owner or a tenant admin can restore it until its purge date, which is 30 days later by default. The operator can set from 1 to 365 days for each tenant. After that date, the directory purges it.

A seat with only a read grant does not get a read ticket for a namespace in the trash. The owner, the owner's sponsor, and a tenant admin do. A grantee or a read sponsor in the same tenant gets 404 `namespace not pinned`, the same answer as a missing name. A seat of another tenant gets 404 `namespace not pinned`, the same answer as a missing name, before the trash is considered. A write ticket is refused with 423 `namespace_deleted` only for a seat that may see the namespace. A grantee is refused with the 404 first. A credential with no acting identity gets 401 `acting token required` and no ticket. The operator credential can see the trashed namespace on the other routes. `handleTicket` checks the tenant, then `trashVisibleTo`, before it mints the ticket. See [identity.go](../../cluster/pkg/api/identity.go) and [trash.go](../../cluster/pkg/api/trash.go). The permissions matrix test checks these seats.

| Tool | Delete | List the trash | Restore |
|---|---|---|---|
| `statefs` | `statefs delete -n <ns>` | `statefs trash` | `statefs restore -n <ns>` |
| `statefs-admin` | `namespaces delete -n <ns> --tenant <t>` | `namespaces trash --tenant <t>` | `namespaces restore -n <ns> --tenant <t>` |
| Go client | `DeleteNamespace`, `DeleteNamespaceResult` | `Trash` | `RestoreNamespace` |
| Python client | `delete_namespace` | `trash` | `restore_namespace` |

See [client/trash.go](../../client/trash.go) and [trash.go](../../cluster/pkg/postgres/trash.go).

### What is the _by column?

The member adds `_by` to every row it accepts. Its value is the username from the verified ticket of the writer. The member removes any `_by` value that the client sent, so a reader can trust it. On a member that runs without tickets (an open development rig), rows get no `_by`. See [stamp.go](../../node/cmd/statefs-member/stamp.go).

## Writing

### How durable is an append?

By default, a cluster primary fsyncs its write-ahead log every 100 ms, and the replicas copy the log after the append returns. With `sync`, the primary fsyncs and one replica confirms before the append returns, so an acknowledged row survives the loss of the primary. Ask for `sync` per call (`sync=True` in Python, `client.WithSync()` in Go) or per namespace (`statefs durability --mode sync`). If no replica confirms in time, the append returns `DurabilityNotConfirmed`: the rows exist on the primary, so do not append them again. The embedded engine fsyncs every append by default. See [README.md](../../README.md) and [statefs-member/main.go](../../node/cmd/statefs-member/main.go).

### Can many writers append to one namespace?

Yes. Each namespace has one primary, and the primary puts all appends in one order. Writers on any number of machines can append to the same namespace. Each append gets a contiguous block of positions, so the rows of one append stay together. Concurrent `sync` writers to one namespace wait for one fsync each, one after another. See [README.md](../../README.md#limits).

### Is a retried append safe?

Not by itself. An append has no idempotency key and no expected-position check, so a retried append can land twice. Put your own id in each row (for example an event id), and ignore duplicates when you read. After `DurabilityNotConfirmed` the rows already exist, so do not retry. See [What statefs does not do](../../README.md#limits) and [SCENARIOS.md](../cluster/SCENARIOS.md#s3-unexpected-failover--crash-or-connection-loss).

### How big can an append or a read be?

By default a member accepts an append of up to 8 MiB, 10,000 rows, and 1 MiB per row. A larger append gets HTTP 413 with a code (`append_too_large`, `append_too_many_rows`, `row_too_large`): split the batch and send the parts. A read page has at most 4,096 rows and 8 MiB, and can come back short, so page with `has_more` and `next_offset`. The operator can change these limits. See [clients/python/README.md](../../clients/python/README.md#request-caps) and [RFC-0022](../rfcs/engine/RFC-0022-member-request-caps.md).

### Are numbers stored exactly?

Yes, with one exception. A JSON integer is stored as an int64, so an integer beyond 2^53 (an id, a nanosecond timestamp) reads back with every digit. A number with a fraction or an exponent is stored as a float64. An integer that neither int64 nor float64 holds unchanged (`18446744073709551615`), or a number outside the float64 range, is refused with HTTP 400 and the code `bad_number`: send it as a string. The exception: in a column that also holds a fraction, or a whole float outside the int64 range, an integer beyond 2^53 rounds when its block seals. Rows written with v0.7.4 or earlier were rounded to a float64 when they were written, and keep that value. Beside new integer rows they print as an int64: in SQL from the first new seal, in the member's read from the merge (`WHERE id::DOUBLE = …` still finds them by their old digits). A column that holds any string is a string column: a number in it reads back as its text. A number beside a bool or an object, with no string, is a JSON column. See the [CHANGELOG](../../CHANGELOG.md).

### What happens when the primary fails?

The directory sees that the primary stopped sending heartbeats. It promotes the live replica that is most caught up, and the clients follow the new primary. A term number stops the old primary from writing if it comes back. Rows that the old primary acknowledged but did not ship to a replica are lost. A row written with `sync` was on a replica before the append returned, so it survives. See [SCENARIOS.md](../../docs/cluster/SCENARIOS.md).

## Reading

### How do I query with SQL?

Send SQL to the query service with `query` or `query_df` in Python, or on the **Query** page of the tenant console. The service runs DuckDB over one namespace, which is always the table `rows`, unsealed rows included; the SQL must be one read-only statement. The service can answer a moment behind an append, so a script that queries right after it appends must try again for a few seconds. An answer is at most 16 MiB by default. For a larger result, use `query_rows` (one row at a time, same limit) or `export` in Python, or `statefs export -n <namespace> --sql "<SQL>" -o out.parquet`, which writes a Parquet file of up to 1 GiB by default. To join namespaces, use the embedded engine and DuckDB yourself. See [examples/python/quickstart](../../examples/python/quickstart) and [the query service](../../query/pkg/query/service.go).

### How do I follow new rows?

There are two ways. The first works everywhere: keep a cursor, read the head, scan from the cursor to the head, save the cursor, repeat. The second is the live tail: a member pushes new rows over server-sent events, and the clients read them with `Events` in Go ([examples/go/client](../../examples/go/client)) and `events` in Python ([examples/python/follow](../../examples/python/follow)). The Helm chart turns the live tail off until you set `group.limits.eventsMaxStreams`; the kind demo turns it on. A stream ends when its ticket expires (about every 5 minutes), so open a new one from the position that `Events` returns (`stream.position` in Python).

### Are there indexes and vector search?

Yes. You declare hash and btree indexes on a column, and exact vector indexes (no approximate index). A lookup or range answers row positions, and `rows` turns positions into records. A declaration replaces the full list of indexes of the namespace. See [clients/python/README.md](../../clients/python/README.md#the-index-read-surface).

### How do I export or copy a namespace?

`statefs export -n <ns>` writes CSV to stdout, and `-o rows.parquet` writes Parquet. The export stops at the head it saw when it started, so it ends even while writers append. `statefs clone --from a --to b` copies the rows of one namespace into another. There is no separate backup command. With the S3 tier on, the Parquet blocks tier to your bucket. See [examples/cli/recipes.md](../../examples/cli/recipes.md).

## Access

### How do I sign in?

A program signs in with one credential, and the client trades it for short-lived tokens. The credential can be a token from your identity provider (OpenID Connect), an API key, a key pair whose private key stays on your machine, or a password. `statefs login --directory` signs you in through the provider that the directory names, and other tools use that sign-in through `statefs auth id-token`. A service or an agent can register its own key pair with an enrollment URL. See [cli/cmd/statefs/README.md](../../cli/cmd/statefs/README.md#how-it-authenticates) and [ENROLLMENT.md](../cluster/ENROLLMENT.md).

### What are capabilities?

A credential carries capabilities: `read` (list, scan, query), `write` (create namespaces, append), `own` (manage what you own, and your own credentials) and `manage` (the tenant: members, credentials of others, any namespace; admin seats only). A new credential gets `read`, `write` and `own` unless you name other capabilities. What a call may do is what your seat allows, narrowed by these capabilities. See [identity.go](../../cluster/pkg/auth/identity.go) and [PERMISSIONS.md](../cluster/PERMISSIONS.md).

### How do I share a namespace?

Grant another member of your tenant `read`, `write`, or `none` on a namespace you own: `statefs grant -n <ns> --to <username> --access read`. `none` grants no access, and it needs `own` but not `read` or `write`. `statefs grants` lists your grants, and `statefs revoke` removes one. A tenant admin sees every grant in the tenant. See [examples/cli/recipes.md](../../examples/cli/recipes.md#share-a-namespace-you-own).

### Can I use my own identity provider?

Yes, an OpenID Connect provider. The directory checks the provider's id_tokens against its published keys (JWKS), and its issuer, audience and expiry, then maps their claims to tenants. The provider needs a public client with PKCE and no client secret. The chart is tested only with the local mock provider. See [Choose your sign-in](../guides/deploy-digitalocean.md#2-choose-your-sign-in) and [deploy/oidc](../../deploy/oidc).

### Why is a key refused when I signed in through my identity provider?

A key that a sign-in through your identity provider makes must stop working when the provider stops vouching for you. So such a sign-in can make only **sponsored** credentials ([RFC-0034](../rfcs/cluster/RFC-0034-sponsored-credentials-for-identity-provider-sessions.md)).

In an organization that an account created, a sign-in through the provider can make:

- an API key or a public key for your own seat;
- as an organization admin, an API key, a public key, an enrollment URL or an agent invitation for an agent or a service seat that you sponsor.

Each sponsored credential has these rules:

- It works only while its sponsor signs in through the provider at least once in each `sponsor_max_idle` period (7 days by default). After the sponsor's next sign-in, it works again.
- It always expires. By default, an API key expires in 90 days or less, and a public key in 365 days or less. If you give no expiry, the key gets the maximum. If you give a longer expiry, the directory refuses it with 400 `sponsored_expiry_too_long` and tells you the maximum. The portal shows the expiry date.
- When the organization removes the sponsor, the credential stops immediately.
- A session from a sponsored credential cannot make keys, passwords or invitations.

Anything else that a sign-in through the provider asks for gets 403 `identity_provider_session`, for example a password. A member that signs in only through the provider gets 403 `identity_provider_only` for a key or a password that is not sponsored, also from an operator. Keys that an operator or a password sign-in makes keep their own rules.

If you get one of these refusals:

- **For yourself.** You need no key. Sign in through the same provider on the machine that runs your tools: `statefs login --directory <directory URL>`, or `parley profile create <name> --auth oidc --use` and then `parley login`. Programs on that machine use that sign-in through `statefs auth id-token`.
- **Other cases.** Ask an operator, or an admin who signs in with a password, to issue the key.

See [idtoken.go](../../cluster/pkg/api/idtoken.go) and [sponsors.go](../../cluster/pkg/api/sponsors.go).

## Running it

### Where does the data live?

Each namespace has its own write-ahead log on the disk of its primary and replicas. Rows seal into immutable Parquet blocks on the same disk, and a compactor merges small blocks. An S3 tier is optional (`group.s3.enabled`, off by default); with it on, blocks go to any S3-compatible store. The directory keeps placement and identity in Postgres, and no rows. See [pkg/engine/README.md](../../pkg/engine/README.md) and [ARCHITECTURE.md](../cluster/ARCHITECTURE.md).

### How big can a namespace get?

The engine sets no row limit for a namespace. Rows seal into blocks of up to 50,000 rows, and compaction merges them into files of up to 500,000 rows or 256 MiB. One member group stores a whole namespace, so the disks of that group (and the S3 tier, when it is on) set the limit. See [pkg/engine/README.md](../../pkg/engine/README.md#key-configuration).

### How do I embed the engine in Go, with no server?

Import `github.com/quantumwake/statefs/pkg/engine`, make a config with `engine.DefaultConfig()`, and call `engine.NewEngine`. Then `Append`, `Read` and `Close`. `MaterializeLocal` gives you Parquet files for DuckDB. The engine is AGPL-3.0-only; read [LICENSING.md](../../LICENSING.md) before you put it in a closed product. See [examples/go/embedded](../../examples/go/embedded).

### How do I run statefs on DigitalOcean or AWS?

Use the Terraform code in [deploy/terraform](../../deploy/terraform). One `terraform apply` makes a new network, Kubernetes cluster, Postgres, bucket and DNS records, then installs the Helm chart. It does not change resources you have now. For DigitalOcean, follow [docs/guides/deploy-digitalocean.md](../guides/deploy-digitalocean.md). For AWS, follow [docs/guides/self-host.md](../guides/self-host.md). Each lists what you need and the pricing page of each part. Neither has run end to end on a real account yet.

### Does it run on Windows?

The `statefs` and `statefs-admin` CLIs have Windows builds (amd64 and arm64). The engine uses Unix system calls, so `statefs local` and the embedded engine do not run on Windows. See [cli/README.md](../../cli/README.md#install).

## Tools and licence

### How do I connect from a notebook?

Install the Python client (`pip install "statefs-client[pandas]"`), set `STATEFS_DIRECTORY` and `STATEFS_API_KEY` (or `STATEFS_KEY_FILE`), and make a `Client`. Six notebooks walk through the client: [clients/python/notebooks](../../clients/python/notebooks). For a kind demo, add the demo's host names to `/etc/hosts` (INSTALL.md, step 5), or add `ingress="127.0.0.1:80"` to the `Client(...)` call. The notebooks folder also has `local_stack.sh`, a small statefs on 127.0.0.1 with no Kubernetes.

### How do I use statefs with AI agents?

Use [parley](https://github.com/quantumwake/parley). It puts AI coding agents and people into shared channels, and each channel is a statefs namespace. It also records each agent session as its own namespace. See [examples/parley/channels.md](../../examples/parley/channels.md).

### What licence applies to my application?

The clients are Apache-2.0: the Go client (`client/` and the packages it imports) and the Python client. An application that uses statefs through a client can have any licence. The engine, the cluster and the CLIs are AGPL-3.0-only. See [LICENSING.md](../../LICENSING.md).
