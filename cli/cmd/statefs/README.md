# statefs: the CLI for developers and tenant users

`statefs` is the command line for someone acting inside one tenant: a person at a terminal, a service, or an agent. It works with the tenant's own namespaces and rows (create, find, load, export, clone). It also shares namespaces you own with other members of your tenant. It holds no cluster credential and cannot reach the cluster plane; that is [`statefs-admin`](../statefs-admin/README.md).

It also runs the storage engine in-process on a local data directory, with no server and no login: `statefs local` (below).

It replaces `statefsctl` / `sfsctl` and the root module's old `cmd/statefs`. The installers remove the old names `statefsctl` and `sfsctl`. Use `statefs`. A link that you make by hand to an old name still works: it prints `sfsctl is now `statefs`; this name is removed in the next release` on stderr and runs the same verb.

## How it authenticates

It acts as one tenant identity, chosen by a **context** of kind `tenant` in `~/.statefs/config.json` (`$STATEFS_HOME` moves the directory). `statefs` and `statefs-admin` share that file, unchanged from the retired tools, so a context made by `sfsctl login` keeps working. Given a `cluster` or `surface` context, `statefs` stops with `context "<name>" is a cluster context; this tool needs a tenant context`.

`statefs login` creates the context in one of six ways:

| Login | What it stores |
|---|---|
| `login --directory <url>` | A sign-in at the identity provider that the directory names. The refresh token and the last id_token go in `~/.statefs/contexts/<name>/tokens/oidc.json`, mode 0600. The context holds only public values: the issuer, the client id, the scopes and the flow. |
| `login <enrollment-url>` | A new keypair made on this machine. Its public half is registered with the single-use URL (`en_…`). An invitation URL (`in_…`) has the directory create the identity, so `--username` is optional. The private key never leaves the machine. |
| `login --identity <file>` | The path of an identity file you already have. |
| `login --api-key` | An API key, read from a hidden prompt and never from argv, stored in the context file (mode 0600). |
| `login --password --username <u>` | Nothing from the password: it is used once to register a new keypair, then discarded. |
| `login --id-token-command "<cmd>"` | The command, never a token. The command prints an OpenID Connect id_token; `statefs` runs it on every token exchange and presents what it prints. Login runs it once to check it and to name the context after the account. |

### Sign in with the directory's identity provider

Give the directory URL. Nothing else is necessary:

```bash
statefs login --directory https://directory.<domain>
statefs whoami
```

1. `statefs` reads `GET <directory>/auth/providers`. The directory's operator sets the issuer and the public client id there. `statefs` contains no provider values.
2. `statefs` shows a code and a link (the device grant). Open the link on any device, sign in, and enter the code. To use the browser on this machine, add `--flow pkce_loopback`.
3. `statefs` asks the directory for your account and uses its organization. If the account has more than one organization, give `--org <slug>`. On a terminal, `statefs` lets you choose.
4. `statefs` writes the context and makes it current. The context name is `<directory host>/<you>`. To set a different name, give `--name`.

The sign-in refreshes itself under a lock that all processes share. No token is printed. The context also keeps the command `statefs auth id-token --context <name>` in `id_token_command`, so other tools and the Go and Python clients can use the same sign-in.

| Command | What it does |
|---|---|
| `statefs auth id-token [--context <c>]` | Prints one current id_token and a newline. If a sign-in is necessary, it prints one line on stderr and exits 3. It never prompts. |
| `statefs auth status` | Shows the context, the issuer, the client id and the sign-in state. It never shows a token. |
| `statefs org list` | Lists the account's organizations. `*` marks the one in use. |
| `statefs org use <slug>` | Uses another organization of the account. |
| `statefs org create <name> [--slug s]` | Creates an organization. You become its admin. |
| `statefs org join <link or code>` | Redeems an invitation. |
| `statefs org invite [--email e] [--admin] [--uses n]` | Makes an invitation (admins only). The code is shown once. |
| `statefs logout [name]` | Revokes the refresh token at the provider (when the provider can revoke), deletes the token store and forgets the context. |

If the directory lists no provider, give `--issuer <url>` and `--client-id <id>`. The client id is a public client id, never a secret.

### Use a sign-in from another tool

An id token command lets a sign-in tool you already use keep `statefs` signed in. With parley, sign in once (`parley --profile <p> login`), then:

```bash
statefs login --directory https://directory.<domain> --id-token-command "parley --profile <p> auth id-token"
statefs whoami
```

parley refreshes the id_token by itself, so the context keeps working until the parley sign-in ends. When the command fails, every verb stops with the command's own error text (for parley: `run: parley login --profile <p>`), never with a token. The same command works as `STATEFS_ID_TOKEN_COMMAND` for the Go and Python clients.

Identity files live under `~/.statefs/identities/<installation>/<username>`, mode 0600. A legacy `~/.statefs/identity` still works as an implicit context named `default`. If an enrollment URL needs a passphrase, you are prompted on a terminal; a script can use `--passphrase-file` or `STATEFS_ENROLL_PASSPHRASE`. What a call may do is the seat (member or admin, ownership, grants) narrowed by the credential's capabilities (`read`, `write`, `own`, `manage`).

`statefs local` authenticates nothing: it opens the files under its data directory directly, with your file permissions.

## Build and run

From the repository root ([`go.work`](../../../go.work) ties the modules together):

```bash
go build -o bin/statefs ./cli/cmd/statefs
make build                  # statefs and statefs-admin into bin/
make install-cli            # both CLIs into ~/.local/bin; removes the retired names
make install-cli-release    # the latest release instead (scripts/install-cli.sh)
```

`make install-cli` honours `STATEFS_INSTALL_DIR` (default `~/.local/bin`) and `CLI_DEFAULT_DOMAIN`. That variable bakes a default installation into the binary (`-X github.com/quantumwake/statefs/cli/internal/verbs.DefaultDomain=...`); the open-source build has none.

`statefs version` (or `statefs --version`) prints the version, the commit and the build date on one line. Each `v*` tag releases it as `statefs-<os>-<arch>` (`.exe` on Windows) for linux, darwin and windows on amd64 and arm64, with a `SHA256SUMS`. [`deploy/ci/build-clis.sh`](../../../deploy/ci/build-clis.sh) is the build the release runs. On Windows `statefs local` refuses: the engine uses Unix syscalls.

## Configuration

Flags on every verb:

| Flag | Meaning |
|---|---|
| `--context` | the context to act as (default `$STATEFS_CONTEXT`, then the config's current one) |
| `--directory` | directory URL; overrides the context |
| `-m`, `--member` | read from this member URL directly, skipping routing |
| `--domain` | ingress hostname suffix (kind rigs) |
| `--ingress` | address serving `*.<domain>` hosts (kind: `127.0.0.1:80`) |

The directory is taken from the first of these that is set: `--directory`, the context, `DIRECTORY_URL`, `https://directory.$STATEFS_DOMAIN`, the build's default domain, or the directory that `~/.statefs/identity` enrolled with. With none, every verb except `login`, `keygen`, `enroll`, `context` and `local` refuses to run. `enroll` takes the directory from its enrollment URL; a `--directory` that names another one is refused, and so is a key file of another directory. An enrollment needs `https://`; `http://` works for this machine, and with `--allow-http` on a private network.

| Environment | Meaning |
|---|---|
| `STATEFS_CONTEXT` | context name, ahead of the config's current one |
| `STATEFS_HOME` | config directory (default `~/.statefs`) |
| `DIRECTORY_URL` | directory URL when the context names none |
| `STATEFS_DOMAIN` | installation domain; the directory becomes `https://directory.<domain>` |
| `STATEFS_ENROLL_PASSPHRASE` | passphrase for a protected enrollment URL (`login`, `enroll`) |
| `STATEFS_SESSION` | a fixed session id for this process (`pkg/procsession`; then `PARLEY_SESSION`, then the agent host's own variable) |

Verbs: `login`, `logout`, `auth {id-token,status}`, `org {list,use,create,join,invite}`, `context {list,use,current,rm}`, `whoami`, `keygen`, `enroll`, `create`, `find`, `scope`, `durability`, `delete`, `trash`, `restore`, `load`, `export`, `clone`, `route`, `grant`, `revoke`, `grants`, `local {append,read,schema,compact}`. Each verb's flags are in `statefs <verb> --help`.

### Delete and restore a namespace

| Command | What it does |
|---|---|
| `statefs delete -n <ns>` | Moves the namespace to the trash. It asks you to type the namespace again; `--yes` skips the question. Members refuse writes to the namespace, and it leaves every listing. The answer gives the purge date and the restore command. |
| `statefs trash [--json]` | Lists the deleted namespaces that you can restore, soonest purge first. A tenant admin sees the tenant's whole trash. Other seats see what they own. |
| `statefs restore -n <ns>` | Takes the namespace out of the trash before its purge date. The namespace takes writes again. If it was cordoned before the delete, it stays cordoned. |

The namespace's owner and a tenant admin can delete and restore. The directory refuses all other seats. After the purge date, the directory removes the data from every member, and a restore is not possible. A directory with no trash store (the in-memory development directory) removes the data at once; `delete` then says that it cannot be restored.

### statefs local

| Command | What it does |
|---|---|
| `statefs local append <namespace>` | append records from stdin (a JSON array of objects); prints the append result |
| `statefs local read <namespace> [offset] [limit]` | read rows (default offset `0`, limit `100`) |
| `statefs local schema <namespace>` | the discovered schema |
| `statefs local compact <namespace>` | compact the namespace's blocks |

`--data-dir` (`-d`) names the data directory, which holds `blocks/` and `statefs.db`. It defaults to `./data`, where the old `cmd/statefs` wrote, so the old commands work with `local` added. The directory is created when missing; the old tool failed in a fresh folder with `ping sqlite: unable to open database file: out of memory (14)` until `./data` existed. A directory that cannot be created is refused by name. The command is parsed before the engine opens, so `--help` and argument errors never touch the disk. Results go to stdout as JSON; engine logs go to stderr at debug level.

The engine still reads its other environment variables (`engine.ApplyEnv`). Without `--data-dir`, `STATEFS_LOCAL_PATH` and `STATEFS_MANIFEST_PATH` still move the block directory and the SQLite file, as before; with it, the flag wins. The rest:

| Variable | Default | Meaning |
|---|---|---|
| `STATEFS_MAX_ROWS_PER_FILE` | `50000` | rows per block |
| `STATEFS_FLUSH_THRESHOLD` | `1000` | rows an age-triggered rotation needs before it seals |
| `STATEFS_WAL_ENABLED` | `false` | group-commit appends in a write-ahead log (`1`, `true`, `yes`, `on`) |
| `STATEFS_WAL_SYNC` | `always` | `always`, `interval`, `rotate` or `off` (WAL only) |
| `STATEFS_WAL_SYNC_INTERVAL` | unset (`1s` is used) | fsync cadence when `interval` |
| `STATEFS_SEGMENT_MAX_BYTES` | `64MiB` | WAL segment size before rotation |
| `STATEFS_SEGMENT_MAX_AGE` | `30s` | WAL segment age before rotation |
| `STATEFS_MEMTABLE_MAX_BYTES` | `128MiB` | in-memory tail bound |
| `STATEFS_MATERIALIZE_INCLUDE_TAIL` | `true` | include unsealed rows when materializing for queries |

## Export the rows of SQL

`statefs export -n <namespace> --sql "<SQL>" -o <file>.parquet` runs the SQL on your tenant's query service and writes the result as one Parquet file.

- The SQL is one read-only statement over the table `rows`, as for a query.
- There is no row cap. The query service limits the file size (`QUERY_MAX_EXPORT_BYTES`, 1 GiB by default) and refuses an export when its disk is low.
- The command writes to `<file>.partial` and renames it to `<file>` when the export is complete. When the export fails, it deletes the partial file.
- It prints the bytes received to stderr every 2 seconds.
- `--query-url` names the query service. Without it, the command asks the directory.

Without `--sql`, `statefs export` reads the namespace's rows from its members, as before.

## Examples

```bash
statefs login --directory https://directory.example.com
statefs login 'https://directory.example.com/enroll#en_…' --username alice
statefs login --api-key --directory https://directory.example.com
statefs login --directory https://directory.example.com --id-token-command "parley --profile example auth id-token"
statefs whoami
ns=$(statefs create -s team=fx --durability sync)   # prints the new namespace id
statefs load -n "$ns" rows.csv
statefs export -n "$ns" -o rows.parquet
statefs export -n "$ns" --sql "SELECT sym, px FROM rows WHERE px > 100" -o big.parquet
statefs grant -n "$ns" --to bob --access read
statefs delete -n "$ns"                             # type the namespace to confirm
statefs trash
statefs restore -n "$ns"

echo '[{"sym":"AAPL","px":191.2},{"sym":"MSFT","px":415.0}]' | statefs local append trades
statefs local read trades 0 10
statefs local schema trades
statefs local read --data-dir /tmp/sfs trades
```

On the kind demo, `--ingress 127.0.0.1:80 --domain statefs.localhost` on `login` is remembered in the context.

## Related

- [`cli/README.md`](../../README.md): both CLIs together, contexts, the retired names, and export and load notes.
- [`statefs-admin`](../statefs-admin/README.md): operators — tenants, namespaces in any tenant, groups.
- [`pkg/engine/README.md`](../../../pkg/engine/README.md): the engine `statefs local` runs.
- [`INSTALL.md`](../../../INSTALL.md): the kind demo, and installing the CLIs against it.
