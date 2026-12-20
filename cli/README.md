# statefs CLIs

Two tools. Both share the [`client`](../client) package and one context file,
`~/.statefs/config.json` (RFC-0014); each refuses a context it cannot
use, so the tenant tool can never speak the cluster plane.

| Tool | For | Credential |
|---|---|---|
| [`statefs`](cmd/statefs/README.md) | developers and tenant users: services, agents, tenant admins | a tenant seat: identity file, api key, id token command, or a password used once. `statefs local` needs none: it runs the engine on a data directory |
| [`statefs-admin`](cmd/statefs-admin/README.md) | operators of an installation: tenants, namespaces in any tenant, groups | an operator door: the console (basic auth at its ingress) or the kube surface (a kube context; the cluster token is read from the chart's Secret, never from your shell) |

Earlier, unpublished builds had four tools. The table maps each old name and
verb to the new one. The installers remove the old names from the install
directory. A link that you make by hand to an old name still works: it
prints one line on stderr that names the replacement, then runs the same
verb.

| Retired name | Now | Verbs that moved |
|---|---|---|
| `statefsctl`, `sfsctl` | `statefs` | none |
| `statefsadm`, `sfsadm` | `statefs-admin` | `find`, `create`, `scope`, `durability`, `route`, `delete` → `namespaces <verb>` |
| `statefsops`, `sfsops` | `statefs-admin` | `cordon`, `uncordon` → `namespaces <verb>`. `secrets` and `s3` are removed: the Secrets are Helm chart values now ([`deploy/charts`](../deploy/charts)) |
| `statefs` (root `cmd/statefs`) | `statefs local` | `append`, `read`, `schema`, `compact`, same arguments; the data directory is `--data-dir` (default `./data`, created when missing) |

## Install

    make install-cli            # from this tree → ~/.local/bin (removes the retired names)
    make install-cli-release    # from the latest GitHub release (scripts/install-cli.sh)
    make test-install-cli       # proves the install on linux/arm64 + linux/amd64 images

Release assets are `statefs-<os>-<arch>` and `statefs-admin-<os>-<arch>`
(`.exe` on Windows). Update scripts that use a retired name to the new
name. `statefs local` is not available on Windows (the engine uses Unix
syscalls).

To see the version of a binary, run `statefs version` or `statefs
--version` (also `statefs-admin`). It prints one line:

    statefs v0.7.0 (commit abc1234, built 2026-12-05)

A release binary prints its tag. `make install-cli` prints `git describe
--tags --always --dirty`. A plain `go build` prints `dev`.

## Which installation

The open-source build assumes no installation: name one the first time,
and the context remembers it.

    statefs login --api-key --directory https://directory.example.com
    statefs-admin login https://console.example.com --user ops
    export STATEFS_DOMAIN=example.com     # or: directory.<domain> and console.<domain>
    export DIRECTORY_URL=https://…        # CONSOLE_URL for statefs-admin's console login

A distribution build may bake a default domain in at link time:

    go build -ldflags "-X github.com/quantumwake/statefs/cli/internal/verbs.DefaultDomain=example.com" ./cmd/statefs
    make install-cli CLI_DEFAULT_DOMAIN=example.com

`STATEFS_DOMAIN`, `DIRECTORY_URL` and `CONSOLE_URL` still override it at
run time.

## Contexts

A context names an installation and the credential that opens it. Several
clusters, tenants, or identities are several contexts. Selection, first
hit wins: `--context`, `$STATEFS_CONTEXT`, the config's current.
`$STATEFS_HOME` moves the whole directory (default `~/.statefs`).

    statefs context list          # door, installation, credential; * marks current;
                                  # operator contexts are marked "not for statefs"
    statefs context use <name>
    statefs context current
    statefs logout [name]         # forgets the context and its identity file

There are three kinds, and the file is the one the retired tools wrote,
unchanged: `tenant` (statefs), `cluster` (statefs-admin's console door)
and `surface` (statefs-admin's kube door). Identity files live under
`~/.statefs/identities/<installation>/<username>`; the legacy single
`~/.statefs/identity` still works as the implicit context `default`.

`context list` shows one line for each context. The line names the door
(`tenant`, `console` or `kube`) and the installation URL. For the kube
door, the line also names the kube context, the namespace and the
kubeconfig file.

## statefs — a tenant seat

    statefs login --directory https://directory.example.com                   # sign in at the provider the
                                                                              # directory names (a device code)
    statefs login https://directory.example.com/enroll#en_…  --username alice   # new key, enrolled
    statefs login --identity ~/.statefs/identity                              # an existing identity file
    statefs login --api-key --directory https://directory.example.com         # key prompted, never argv
    statefs login --password --username alice --directory https://…           # used once: a keypair is
                                                                              # registered, the password discarded
    statefs login --directory https://… --id-token-command "parley --profile p auth id-token"
                                                                              # a command that prints an id_token,
                                                                              # run on every exchange; no token stored
    statefs whoami                       # identity, tenant, caps, seats
    statefs auth id-token                # one current id_token, for other tools (exit 3: sign in again)
    statefs auth status                  # the sign-in, never a token
    statefs org list|use|create|join|invite   # the signed-in account's organizations

    statefs create -s team=fx            # a namespace (UUID) with a scope
    statefs find -s team=fx
    statefs scope -n <ns> [-s k=v]
    statefs durability -n <ns> --mode sync
    statefs delete -n <ns>               # to the trash; type the namespace to confirm
    statefs trash                        # deleted namespaces you can restore
    statefs restore -n <ns>              # before the purge date
    statefs load -n <ns> rows.csv        # CSV / Parquet, files or directories
    statefs export -n <ns> -o rows.parquet
    statefs clone --from a --to b
    statefs route -n <ns>
    statefs grant -n <ns> --to bob --access read     # read, write, or none (cap own)
    statefs revoke -n <ns> --from bob
    statefs grants                                   # on what you own; admins see the tenant's

What a token may do = the seat (member | admin; ownership; grants) ∩ the
credential's caps (read · write · own · manage). With an admin seat the
tenant's members, keys, and enrollment tokens are managed in the tenant
console today.

`login --directory` reads the issuer and the public client id from the
directory (`GET /auth/providers`); the CLI holds no provider values. The
sign-in lives in `~/.statefs/contexts/<name>/tokens/oidc.json`, mode
0600, and refreshes itself. Details: [cmd/statefs/README.md](cmd/statefs/README.md).

Kind rigs: `--ingress 127.0.0.1:80 --domain statefs.localhost` on login
is remembered in the context. The kind demo's directory lists the mock
provider's native client, so this works there:

    statefs login --directory http://directory.statefs.localhost --ingress 127.0.0.1:80 --domain statefs.localhost

### statefs local — the engine on a data directory

    echo '[{"sym":"AAPL","px":191.2}]' | statefs local append trades
    statefs local read trades [offset] [limit]
    statefs local schema trades
    statefs local compact trades
    statefs local read -d /tmp/elsewhere trades     # --data-dir, default ./data

No server, no context. The data directory holds `blocks/` and
`statefs.db`; it defaults to `./data`, where the old root `cmd/statefs`
wrote, and is created when missing (the old tool failed in a fresh folder
until `./data` existed). `--help` and argument errors never open the
engine.

## statefs-admin — operators

Two doors reach an installation, and each verb needs one of them:

| Door | Context kind | Login | Verbs |
|---|---|---|---|
| console | `cluster` | `statefs-admin login https://console.example.com --user ops` | `tenants`; `namespaces find\|create\|scope\|durability\|route\|delete\|restore\|trash` |
| kube | `surface` | `statefs-admin login --kubeconfig <file> --kube-context <ctx>` (or `--kube` to choose) | `namespaces cordon\|uncordon`; `groups` |

A verb run with the other door's context is refused by name, with the
login that opens the right one. Keep one context per door and pick with
`--context`:

    statefs-admin tenants
    statefs-admin tenants create --slug acme --name "Acme" --admin alice
    statefs-admin tenants delete acme --yes
    statefs-admin namespaces find --name orders --tenant demo     # name search (prefix or display name)
    statefs-admin namespaces find -s team=fx --tenant demo        # scope containment
    statefs-admin namespaces delete -n <ns> --tenant demo         # to the trash, restorable until purge
    statefs-admin namespaces trash --tenant demo                  # the tenant's deleted namespaces
    statefs-admin namespaces restore -n <ns> --tenant demo
    statefs-admin --context my-cluster/statefs namespaces cordon -n <ns>
    statefs-admin --context my-cluster/statefs groups             # one row per group: namespaces, rows, blocks, size, WAL

There is no "list every namespace": tens of thousands of rows tell an
operator nothing. Find by tenant, name, or scope; the result is capped
per page.

### Several installations

Name each installation by its domain. Give each installation its own
kubeconfig file. Do not merge a new cluster into your default
kubeconfig: a stray current-context can then send a kube-door verb to
the wrong cluster.

    # the kind demo (deploy/kind/up.sh writes its kubeconfig to .statefs/<name>/kubeconfig)
    statefs-admin login --domain statefs.localhost --user ops
    statefs-admin login --domain statefs.localhost --kubeconfig .statefs/statefs-demo/kubeconfig \
        --kube-context kind-statefs-demo --namespace default

    # a new installation from deploy/terraform (domain <id>.inst.example.com, kubeconfig ./kubeconfig)
    statefs-admin login --domain <id>.inst.example.com --user ops
    statefs-admin login --domain <id>.inst.example.com --kubeconfig ./kubeconfig --namespace statefs

    statefs-admin context list
    statefs-admin --context <id>.inst.example.com/kube groups

`--domain` names `console.<domain>` on the console door and
`directory.<domain>` on the kube door. The context names are
`console.<domain>/<user>` and `<domain>/kube`. `--kubeconfig` stores the
absolute path of the file, and every kubectl call of that context reads
that file only.

## Export notes

- `--end 0` (default) pins the range to the namespace head at scan
  start, so exports terminate under live writes.
- The output schema (CSV header / Parquet columns) comes from the FIRST
  page of rows; later rows' extra keys are dropped.
- Nested values render as JSON strings in CSV.
- `load`: CSV cells parse to the tightest type (exact int64 first);
  `{…}`/`[…]` cells parse as JSON; empty cells are omitted.
- `load` progress: a live line on stderr shows the percentage of the
  file size, the bytes, the rows, the rates and an ETA. It is drawn only
  when stderr is a terminal. `--progress always` also writes a plain
  line every 10 seconds when stderr is not a terminal; `--progress never`
  turns the line off. One summary line is always printed on stderr. On a
  failure or a Ctrl-C, it also gives the file, the line where the load
  stopped and the last batch that succeeded.
- `load --batch N` sends N rows in each request (default 1000), one
  request at a time. Each request waits for its answer, so a small
  batch is slower on a remote cluster.

## HTML answers

The statefs API never answers with an HTML page. When an HTML page comes
back (a web console at the directory URL, or an error page from an
ingress or a proxy), the CLI does not print the page. It prints the
status, the host and path, the page title and a hint:

```text
statefs: rows.csv: append <ns>: HTTP 413: an HTML page ("413 Request Entity Too Large") from member-0.example.com/api/v1/state/<ns>, not a statefs answer; a proxy in front of statefs refused the request as too large (for load, lower --batch)
```
