# RFC-0013 — Operator tooling vs user tooling

- **Status:** Draft 2026-09-07; §3–§5 superseded by
  [RFC-0015](RFC-0015-operator-identity.md) (operators become identities
  with a cluster seat; tools `statefsops` / `statefsadm` (operators, split by cap) / `statefsctl` (tenant side), decided 2026-09-07). §1, §2, §6 stand.
  **Problem.** Cluster management verbs on the user client expose risk.
  **Decision.** Operator tooling is separate from user tooling; the name
  statefs stays for the whole system, not only the CLI.

## 1. Terms, so the split is precise

| Name | What it is | Changes here? |
|---|---|---|
| **statefs** | The whole thing: the engine library (`pkg/`), the composition (directory, members, query, consoles), the SDKs, the CLI. | No. The name stays for all of it. |
| `statefs` CLI | One binary in `cli/cmd/statefs`. Today it mixes user verbs and operator verbs. | **Yes — this is what splits.** |
| `client` (Go), `statefs-client` (Python) | The SDKs. Act as an identity in a tenant. | No. |
| cluster plane | `/api/v1/cluster/*` on the directory: tenants, register, promote, evict, delete-everywhere, group listing. Gated by one static `X-Cluster-Token`. | **Yes — where it is served changes.** |
| tenant plane · data plane | `/auth/*`, `/api/v1/tenant/*`, namespace and row verbs. Acting tokens + tickets. | No. |

Nothing in the library, the SDKs, or the server's tenant/data planes is
renamed or split. Two things change: **one binary becomes two**, and
**the cluster plane leaves the public host**.

## 2. Where the risk is

1. The cluster plane is reachable from the internet on
   `directory.example.com`, behind a single static bearer. A leaked token
   is full cluster control from anywhere. Current state: the
   `statefs-directory` chart's ingress (`ingress.enabled`, on by default)
   sends every path on `directory.<domain>`, `/api/v1/cluster/*` included,
   to the directory. To restrict the cluster plane, disable that ingress or
   block `/api/v1/cluster/` at your ingress controller.
2. The mixed binary makes the wrong authority easy: an operator with
   `CLUSTER_TOKEN` in the environment runs `statefs delete` and acts
   cross-tenant, with no ticket and no tenant scoping.

Point 1 is the real exposure and is server-side. Point 2 is hygiene and
is CLI-side. A user holding the mixed binary gains nothing: the server
decides by credential, not by which tool called.

## 3. The two binaries

| | `statefs` (user) | `sfsctl` (operator) |
|---|---|---|
| Who | a person, service, or agent seated in a tenant | whoever runs the installation |
| Credential | identity file (`keygen` → `enroll`), api key, or password → acting token; tickets on the data path | kube access to the cluster; the cluster token read from the `statefs-secrets` Secret, never from a user's env |
| Reaches | the public directory (tenant + data planes) | the cluster plane over a port-forward or the internal Service |
| Verbs | `keygen`, `enroll`, `create`, `find`, `scope`, `durability`, `load`, `export`, `query`, `namespaces` (own tenant) | tenants, seats, members, groups, `promote` / switchover, `evict`, `cordon`, delete-everywhere, `ops secrets`, `ops s3`, plus the namespace verbs across tenants (`--tenant`) |
| Refuses | anything on the cluster plane (no such flag exists) | to run without kube access |
| Ships | release binaries + `make install-cli`, `pip`/Go SDK alongside | release binaries + `make install-ctl`; not in the SDK story |

Same code underneath: one `client` package, one set of verb
implementations, two `main`s that choose the authority.

**Name.** `sfsctl` over `stfsctl`: shorter, says "statefs control" the
way `kubectl` and `doctl` do, and no letter that isn't pronounced. It is
an operator tool for statefs; it is not "statefs".

## 4. The server change

- Serve `/api/v1/cluster/*` on an internal Service (and on the ops
  console's admin host, already behind basic auth). Remove it from the
  public `directory.<domain>` ingress.
- The public host keeps `/auth/*`, `/api/v1/tenant/*`, the namespace and
  data verbs, and the query route.
- Members register and heartbeat on the internal Service (they are
  in-cluster already).
- The smoke's operator steps move to `sfsctl` over a port-forward; the
  tenant steps stay on the public host.

## 5. Order of work

1. Server: internal Service + ingress change + chart values; smoke split.
   This is the risk item; ship it first.
2. CLI: `cli/cmd/sfsctl` (operator `main`), operator verbs and `ops` move
   there; `statefs` keeps user verbs and takes `CredentialsFromEnv`
   (identity file / api key / password) instead of the cluster token.
   Contexts and `login` ship in this step — [RFC-0014](RFC-0014-cli-contexts-and-login.md).
   Release binaries, installer, docs for both.
3. Later: `sfsctl` obtains the cluster token from the Secret itself, so
   `CLUSTER_TOKEN` disappears from every environment.

## 6. Not doing

- Renaming anything else. `statefs` remains the product, the library,
  the SDK prefix, and the user CLI.
- A third tool for tenant admins: tenant administration stays in the
  tenant console and the `statefs` CLI acting as an admin identity.
