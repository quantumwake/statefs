# statefs-admin: the CLI for operators

`statefs-admin` is the command line an operator uses to administer an installation. It lists, creates and deletes tenants; it finds, creates, scopes, deletes, restores, cordons and uncordons namespaces in any tenant, and lists a tenant's trash; and it lists the groups that store them with their storage totals. It never holds a tenant identity: a tenant's own work goes through [`statefs`](../statefs/README.md).

It replaces `statefsadm` / `sfsadm` and `statefsops` / `sfsops`. The installers remove those four names. Use `statefs-admin`. A link that you make by hand to an old name still works: run under one, it prints one line on stderr (`sfsadm is now `statefs-admin` (`sfsadm find` is `statefs-admin namespaces find`); this name is removed in the next release`) and runs the same verb at its old path. The old `sfsops secrets …` and `sfsops s3 …` verbs are removed: the cluster's Kubernetes Secrets belong to the Helm chart now and are set as chart values ([`deploy/charts`](../../../deploy/charts)) at install or upgrade. Run under an old name, they refuse and say so.

## How it authenticates

Two **doors** reach an installation, and each verb declares the one it needs. A verb run with the other door's context is refused before anything is sent, with the login that opens the right door.

| Door | Context kind | What it holds | Verbs |
|---|---|---|---|
| console | `cluster` | the console host and a basic-auth user and password | `tenants`; `namespaces find`, `create`, `scope`, `durability`, `route`, `delete`, `restore`, `trash` |
| kube | `surface` | a kube context, a Kubernetes namespace, an optional helm release prefix, an optional kubeconfig file, and the directory URL; no credential | `namespaces cordon`, `uncordon`; `groups` |

**The console door.** `statefs-admin login <console-url> --user <name>` asks for the password at a hidden prompt, checks it against the console, and stores the user and password in a `cluster` context in `~/.statefs/config.json` (mode 0600). Every request carries that basic auth and the `X-Requested-With: statefs-console` header the console requires on mutating calls. The console's nginx adds the cluster token on its own proxy hop, so this door never holds the cluster token.

**The kube door.** `statefs-admin login --kube-context <ctx>` (or `--kube`, to choose from kubectl's contexts and then that context's namespaces) records where the cluster is installed. The verbs that use it need the cluster token, and read it at run time with `kubectl --context <kube-context> -n <namespace>` from the `registerToken` key of the chart's `statefs-secrets` Secret; on a rig installed without that Secret, from the directory Deployment's `CLUSTER_REGISTER_TOKEN` env. The token is held in memory for the one call and never written to the context or your shell. It can do exactly what your kubeconfig allows, and it only reads.

`--kubeconfig <file>` pins the kubeconfig file of the context. Login stores the absolute path. Every kubectl call of that context then uses `kubectl --kubeconfig <file>`, so `KUBECONFIG` and `~/.kube/config` are not read. Login refuses a path that does not exist. If the file moves after login, a kube-door verb stops before kubectl runs and names the context, the path and the login that fixes it. Without `--kubeconfig`, kubectl uses its default kubeconfig, as before.

`statefs` and `statefs-admin` share the contexts file, unchanged from the retired tools, so contexts made by `sfsadm login` and `sfsops login` keep working. A `tenant` context is refused with `context "<name>" is a tenant seat — tenant work is `statefs``. Keep one context per door and pick per call with `--context`, or switch with `statefs-admin context use`.

## Several installations

Make two contexts for each installation: one for the console door and one for the kube door. Name each installation by its domain. Give each installation its own kubeconfig file. Do not merge a new cluster into your default kubeconfig: a stray current-context can then send a kube-door verb to the wrong cluster.

`--domain <domain>` on `login` names the hosts of the installation:

| Door | Host | Default context name |
|---|---|---|
| console | `https://console.<domain>` | `console.<domain>/<user>` |
| kube | directory `https://directory.<domain>` | `<domain>/kube` |

A `*.localhost` domain (a kind rig) uses plain `http`, through `127.0.0.1:80`. A console URL argument wins over `--domain`. `--directory` wins over `--domain` on the kube door. Without `--domain`, the kube door reads the directory host from the namespace's ingresses, and the context name is `<kube-context>/<namespace>`.

Example with two installations: the kind demo, and a new installation from [`deploy/terraform`](../../../deploy/terraform). Terraform gives the new installation the domain `<id>.inst.example.com` and writes its kubeconfig to `./kubeconfig`.

```bash
# The kind demo. deploy/kind/up.sh writes its kubeconfig to .statefs/<name>/kubeconfig.
statefs-admin login --domain statefs.localhost --user ops
statefs-admin login --domain statefs.localhost --kubeconfig .statefs/statefs-demo/kubeconfig \
    --kube-context kind-statefs-demo --namespace default

# The new installation.
statefs-admin login --domain <id>.inst.example.com --user ops
statefs-admin login --domain <id>.inst.example.com --kubeconfig ./kubeconfig --namespace statefs

statefs-admin context list
```

`context list` shows the door, the installation URL and the credential of each context. For the kube door it also shows the kube context, the namespace and the kubeconfig file:

```
* console.<id>.inst.example.com/ops      console  https://console.<id>.inst.example.com · basic auth ops
  <id>.inst.example.com/kube             kube     https://directory.<id>.inst.example.com · kube my-cluster/statefs · kubeconfig /home/ops/<id>/kubeconfig
  console.statefs.localhost/ops          console  http://console.statefs.localhost · basic auth ops
  statefs.localhost/kube                 kube     http://directory.statefs.localhost · kube kind-statefs-demo/default · kubeconfig /home/ops/statefs/.statefs/statefs-demo/kubeconfig
```

A kube context without a kubeconfig file shows `kubeconfig (kubectl default)`. Pick the installation for each call with `--context`:

```bash
statefs-admin --context statefs.localhost/kube groups
statefs-admin --context console.<id>.inst.example.com/ops tenants
```

## Build and run

From the repository root ([`go.work`](../../../go.work) ties the modules together):

```bash
go build -o bin/statefs-admin ./cli/cmd/statefs-admin
make install-cli            # both CLIs into ~/.local/bin; removes the retired names
make install-cli-release    # the latest release instead (scripts/install-cli.sh)
```

The kube door needs `kubectl` on `PATH`. `statefs-admin version` (or `--version`) prints the version, the commit and the build date on one line. Each `v*` tag releases it as `statefs-admin-<os>-<arch>` (`.exe` on Windows) for linux, darwin and windows on amd64 and arm64, with a `SHA256SUMS` ([`deploy/ci/build-clis.sh`](../../../deploy/ci/build-clis.sh)).

## Configuration

Flags on every verb:

| Flag | Meaning |
|---|---|
| `--context` | the context to act as (default `$STATEFS_CONTEXT`, then the config's current one) |
| `--directory` | console URL (console door) or directory URL (kube door); overrides the context |
| `--tenant` | act inside this tenant on namespace verbs (default: the context's); sent as `?tenant=` through the console |
| `--domain` | installation domain. On `login`: the console door uses `console.<domain>`, the kube door uses `directory.<domain>`. With `--ingress`: the `*.<domain>` hosts to dial through it |
| `--ingress` | address serving `*.<domain>` hosts (kind: `127.0.0.1:80`) |

`login` flags:

| Flag | Door | Meaning |
|---|---|---|
| `[console-url]` | console | the console host; else `https://console.<domain>` from `--domain`, else `CONSOLE_URL`, else `https://console.$STATEFS_DOMAIN` |
| `--user` | console | the basic-auth user (required for this door) |
| `--tenant` | console | the context's default tenant |
| `--domain` | both | installation domain (see [Several installations](#several-installations)) |
| `--kubeconfig` | kube | kubeconfig file of this installation; stored as an absolute path; every kubectl call of the context reads it only. With `--kube` or without `--kube-context`, the list of kube contexts comes from this file |
| `--kube-context` | kube | kubectl context the cluster runs in |
| `--kube` | kube | choose the kube context (then the namespace) from a list |
| `--namespace` | kube | Kubernetes namespace the charts live in (default `statefs`) |
| `--release` | kube | helm release prefix |
| `--directory` | kube | directory URL for the kube-door verbs; without it, `https://directory.<domain>` from `--domain`, else read from the namespace's ingresses |
| `--name` | both | context name (default `<console-host>/<user>`; kube door: `<domain>/kube` with `--domain`, else `<kube-context>/<namespace>`) |

Any of `--kube`, `--kube-context`, `--kubeconfig`, `--namespace` or `--release` picks the kube door. Mixing them with a console URL, `--user` or `--tenant` is refused: log in to one door at a time. Under the retired `sfsops` names a bare `login` takes the kube door, as it did, and the old root flags `--kube-context` and `--namespace` are accepted and ignored on every verb (only the removed `secrets` and `s3` read them).

| Environment | Meaning |
|---|---|
| `STATEFS_CONTEXT` | context name, ahead of the config's current one |
| `STATEFS_HOME` | config directory (default `~/.statefs`) |
| `CONSOLE_URL` | console host for `login` when no URL is given |
| `STATEFS_DOMAIN` | installation domain; the console becomes `https://console.<domain>`. `--domain` wins. The kube door does not read it |

Verbs:

| Verb | Door | What it does |
|---|---|---|
| `login`, `context {list,use,current,rm}` | none | record and choose operator contexts |
| `tenants` | console | list tenants; `tenants create --slug --name [--admin]` (the admin's password is prompted); `tenants delete <slug> --yes` |
| `namespaces find` | console | by name (`--name`, prefix or display name) or scope (`-s k=v`, containment); `--tenant` |
| `namespaces create`, `scope`, `durability`, `route` | console | as `statefs`, in any tenant (`--tenant`) |
| `namespaces delete -n <ns>` | console | moves a namespace to the trash, where it can be restored until its purge date; asks you to type the namespace (`--yes` skips) |
| `namespaces trash` | console | lists the tenant's deleted namespaces, soonest purge first (`--tenant`, `--json`) |
| `namespaces restore -n <ns>` | console | takes a namespace out of the trash before its purge date (`--tenant`) |
| `namespaces cordon -n <ns>`, `uncordon -n <ns>` | kube | freeze or thaw writes to a namespace; reads are untouched |
| `groups` | kube | one row per group: namespaces, rows, blocks, size, WAL (`--json`) |

There is no "list every namespace": find by tenant, name or scope.

## Examples

```bash
statefs-admin login https://console.example.com --user ops
statefs-admin login --kube-context my-cluster --namespace statefs --directory https://directory.example.com
statefs-admin login --domain example.com --kubeconfig ./kubeconfig --kube-context my-cluster --namespace statefs
statefs-admin context list

statefs-admin --context console.example.com/ops tenants
statefs-admin tenants create --slug acme --name "Acme" --admin alice
statefs-admin namespaces find --name orders --tenant demo
statefs-admin namespaces find -s team=fx --tenant demo --json
statefs-admin namespaces delete -n <namespace> --tenant demo
statefs-admin namespaces trash --tenant demo
statefs-admin namespaces restore -n <namespace> --tenant demo

statefs-admin --context my-cluster/statefs groups
statefs-admin --context my-cluster/statefs namespaces cordon -n <namespace>
```

## Related

- [`cli/README.md`](../../README.md): both CLIs together, how contexts work, and the retired names.
- [`statefs`](../statefs/README.md): a tenant seat, and the engine on a local data directory.
- [`ui/`](../../../ui/README.md): the operator console whose host the console door goes through.
- [`deploy/README.md`](../../../deploy/README.md) and [`deploy/charts/`](../../../deploy/charts): the charts, whose values now hold the Secrets `sfsops secrets` / `s3` used to set.
