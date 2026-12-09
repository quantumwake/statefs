# RFC-0015 — Operator identity, and what is what

- **Status:** Draft 2026-09-07 for the operator-identity model (§3–§4);
  **§6 tooling split DECIDED 2026-09-07** — three tools, recorded as
  decisions D-T1…D-T4.
  Supersedes RFC-0013 §3–§5 and RFC-0014 §5. Rough by design; the names
  and the model are the point.
- **Partly built (2026-09-13):** [RFC-0019](RFC-0019-applications-and-application-keys.md)
  built §3's `_cluster` tenant row, the cluster seat, the operator token
  by assertion at `/auth/token` with `tenant: _cluster`, and the bearer
  door on `authorizeCluster` (`write` or `manage`), for the new identity
  kind `application`, whose keys carry scopes narrower than `manage`.
  Person operators, console login, and bootstrap (§4, §7 steps 1, 2, 4)
  stay here; a person seated in `_cluster` today passes the node plane on
  `write` and holds no tenancy scope — **except** a NON-ADMIN person there
  (RFC-0019 §14 amendment, D-A7, `exchangeCaps`): a password on that seat
  now carries `read` alone, closing a second-review defect where such a
  person could mint themselves a `manage` key elsewhere and exchange it
  into an unconfined `_cluster` seat. Only an admin (`manage`-holding)
  `_cluster` seat keeps the node plane on a password.

## 1. What is what (as the repo stands, verified 2026-09-07)

| Name | Is | Module / path | Contains |
|---|---|---|---|
| **statefs** | the product | everything below | — |
| statefs engine | the library | `github.com/quantumwake/statefs` (root module, `pkg/`) | WAL, blocks, parquet, manifest, compaction scheduler, **S3 tiering** (`pkg/tier`), disk cache, identity file format. **Not** replication, coordination, or the directory. |
| `cmd/statefs` | the engine binary | root module | opens an engine on disk; no network. Keeps the name `statefs`. |
| coord | the coordination library | `coord/` | leases, terms, group membership |
| replication | the replica feed | `replication/` | RFC-0004/0006 |
| statefs-member | a node | `node/cmd/statefs-member` | engine + replication + coord, registers with the directory |
| directory | the control plane | `cluster/cmd/statefs-node-cluster` | tenants, identities, routing, groups, the cluster plane |
| query | the query service | `query/` | SQL over members |
| consoles | operator (`ui/`) and tenant (`user-ui/`) SPAs | — | static files behind a token-injecting nginx |
| `cli/cmd/statefs` | the cluster CLI | `cli/` | operator verbs on the cluster token, plus `keygen`/`enroll`; becomes `statefsadm` (§6) |

So "statefs as a binary" is not one thing: the engine alone is a
library plus a local CLI; the cluster is a composition of member,
directory, query, and consoles. Tiering is in the engine; replication
and coordination are not.

## 2. The three planes and who acts on them

| Plane | Routes | Actor today | Actor after this RFC |
|---|---|---|---|
| data | namespace and row verbs on members | tenant identity (acting token + ticket) | unchanged |
| tenant | `/auth/*`, `/api/v1/tenant/*` | tenant identity; admin seat for management | unchanged |
| cluster | `/api/v1/cluster/*` | **the cluster token** — one static secret, held by members, the query service, the console pod's nginx, and any human with `CLUSTER_TOKEN` | an **operator identity**; the cluster token becomes a machine credential for members and the query service only |

Today an operator is nobody: one htpasswd user `ops` at the console
ingress, then the console pod's nginx adds `X-Cluster-Token` on the
proxy hop (`ui/nginx.conf.template`). The directory never learns who
acted.

## 3. Operators are identities with a cluster seat

RFC-0011: an IDENTITY (person | service | agent) holds AUTHENTICATORS
and is seated by a MEMBERSHIP in a tenant. This RFC adds one seat
location: **the cluster**.

- `statefs_membership.tenant_id` gains a reserved value for the
  cluster (implementation: a row in `statefs_tenant` with slug `_cluster`,
  never routable, never listed as a tenant). No new table.
- A **cluster seat** carries `is_admin` (may seat other operators) and
  the token carries caps: `read` (see everything), `write` (promote,
  evict, cordon, switchover), `manage` (tenants, operators, delete
  everywhere, secrets). Same three words as the tenant plane.
- The exchange is the existing `POST /auth/token` with `tenant: _cluster`;
  the result is an **operator token**: an acting token whose seat is the
  cluster. `statefs_token_issue` records it like any other.
- The cluster plane accepts `Authorization: Bearer <operator token>` or
  `X-Cluster-Token` (machine). Every cluster event records the identity
  and `jti`; machine calls record `cluster-token`.
- Kinds apply: a person operator logs in with a password once and then
  a keypair (RFC-0014 §4); a service or agent operator enrolls. The
  persons-only rule on `is_admin` is lifted for the cluster seat, so an
  automation may provision tenants.

### 3.1 Several ways in (2026-09-07)

The cluster plane is reached through **doors**, and a tool holds
whichever credential the door takes. Not one is removed by this RFC.

| Door | Credential | Works | Attribution | For |
|---|---|---|---|---|
| console host (`console.<domain>`) | basic auth at the ingress; the console pod's nginx adds the cluster token on the proxy hop | **today** | ingress log (basic-auth user) | `sfsadm`, the operator console |
| directory, in-cluster Service | cluster token (`X-Cluster-Token`) | today | none ("cluster-token") | members, the query service, `sfsops` from inside a port-forward |
| directory, `/auth/token` with `tenant: _cluster` | operator token (§3) | future | identity + `jti` in the directory's own log | `sfsadm`, the operator console, agents |
| kubeconfig | kube RBAC | today | kube audit log | `sfsops` (charts, rollouts, secrets) |

- `sfsadm` therefore ships with **basic auth to the console host as its
  first credential**: a context whose `directory` is the console URL and
  whose credential is a basic-auth user, stored like a password (keyring
  or 0600). No `CLUSTER_TOKEN` in a human's environment from day one.
  The cluster token stays a valid door for in-cluster callers.
- Adding operator tokens later is one more credential kind on the same
  context; the verbs do not change.
- `sfsops` is kubeconfig-shaped: its context is a kube context; it uses
  the cluster-token door only through a port-forward for the few
  cluster-plane verbs it owns (promote, evict, cordon).

## 4. Bootstrap

The first operator cannot be seated by an operator. `POST
/api/v1/cluster/bootstrap {username, password | public_key}` succeeds
exactly once, only with `X-Cluster-Token`, only while no cluster seat
exists. `statefsops init` wraps it (§6) and is run once with kube access
to read the token. After that, operators seat operators.

## 5. Where each capability lives

The system as a whole, one row per capability, and the one place it runs.

| Capability | Runs in | Binary / module | Reached through | Who calls it | Credential |
|---|---|---|---|---|---|
| append, read, iterate, WAL, blocks, parquet | engine | `statefs` (`cmd/statefs`, root module `pkg/`) | Go library; local CLI on a disk path | embedders, members | none (local) |
| compaction, S3 tiering, disk cache | engine | same | engine config | members (scheduled), operators via `/admin/compact` | none / cluster token |
| replication feed, bootstrap from peer | member | `statefs-member` (`node/` + `replication/`) | member gRPC/HTTP | other members | machine (cluster token) |
| leases, terms, promotion, group membership | member + directory | `coord/`, `cluster/` | directory cluster plane | directory, operators | cluster token / operator token |
| tenants, identities, seats, authenticators, grants, enrollment tokens | directory | `statefs-node-cluster` (`cluster/`) | `/auth/*`, `/api/v1/tenant/*` | tenant users and admins; operators for create/delete tenant | acting token (tenant seat) / operator token |
| namespace routing, create, find, scope, durability, delete-everywhere | directory | same | `/api/v1/cluster/namespaces*` | tenant users (own tenant) ; operators (any tenant) | acting token + ticket / operator token |
| groups, promote, switchover, evict, cordon, telemetry, events | directory | same | `/api/v1/cluster/*` | operators | operator token |
| register, heartbeat | directory | same | `/api/v1/cluster/register`, heartbeat | members, query service | machine (cluster token) |
| SQL over members | query service | `query/` | `/api/v1/query` | tenant users | acting token |
| secrets, S3 credentials, rollouts | Kubernetes | charts, `deploy/` | kubectl / helm | operators with kube access | kube RBAC |

Three credentials, three holders: **acting token** (a tenant seat),
**operator token** (a cluster seat), **cluster token** (machines only).

## 6. Tools — DECIDED 2026-09-07, BUILT the same day

> **Changed 2026-12-05.** The
> three tools below became two: `statefs` (every `statefsctl` verb, plus
> `statefs local`, which replaced the engine binary `cmd/statefs`) and
> `statefs-admin` (the `statefsadm` and `statefsops` verbs in one tool
> that takes both operator doors; each verb declares the door it needs).
> `sfsops secrets` / `s3` were removed: the Secrets are Helm chart values.
> The context file and its kinds did not change. The old names are
> symlinks for one release. See `cli/README.md` in quantumwake/statefs.
> The rest of this section is the record as decided and is left as it was.

As built: `cli/cmd/{statefsctl,statefsadm,statefsops}` over one
`cli/internal/verbs` package and `pkg/contexts`; `make install-cli`
installs the three with `sfs*` symlinks and removes the retired mixed
`statefs` CLI; release binaries `<tool>-<os>-<arch>`; proven on the kind
rig (tenant login by enrollment URL → whoami → create/load/export/find;
console-door login → tenants/namespaces; surface login → secrets,
cordon with the token read from the rig; wrong-kind contexts refused).
Not yet: tenant-admin verbs in `sfsctl` (members, keys, grants), chart
and rollout verbs in `sfsops`, operator tokens (§3), console login.

Three tools, one per credential. The engine binary is a fourth thing and
is not a tool for the cluster.

| Tool | Short | Source | Credential | Plane | Verbs |
|---|---|---|---|---|---|
| `statefs` | — | `cmd/statefs`, **unchanged** | none | the engine on a disk path | open, append, read, compact — local only |
| `statefsops` | `sfsops` | `cli/cmd/statefsops` (from today's `cli/cmd/statefs`: groups, promote, cordon, evict, switchover, `ops`) | kubeconfig (kube RBAC) for deployment verbs; cluster-token door via port-forward for promote/evict/cordon | infrastructure | members, replicas, groups, promote, switchover, evict, cordon, telemetry, events; **deployment**: helm chart installs and upgrades, rollouts and restarts, `secrets`, `s3`, `init` (bootstrap) — the kube-shaped half is why this is its own tool |
| `statefsadm` | `sfsadm` | `cli/cmd/statefsadm` (from today's tenants/namespace-across-tenants verbs) | any cluster-plane door (§3.1): basic auth to the console host **now**, operator token later, cluster token for in-cluster use | tenancy | tenants (create, delete, first admin), operators (seat, caps, revoke), delete-everywhere, namespace administration in any tenant (`--tenant`), enrollment tokens for any tenant |
| `statefsctl` | `sfsctl` | `cli/cmd/statefsctl` (**new**; takes `keygen`, `enroll`, `load`, `export`, `create`, `find`, `scope`, `durability`, `namespaces` rewired onto an acting token) | tenant seat (acting token; admin seat for management) | tenant + data | `login`, `context`, `whoami`, `keygen`, `enroll`, namespaces, create, find, scope, durability, load, export, append, scan, query; with an admin seat: members, keys, enrollment tokens, grants |

Rules:

- One `client` package under all three; a context (RFC-0014) names the
  seat; the server decides what the seat may do. Each tool refuses a
  context of the wrong seat kind (`sfsctl` a cluster seat; `sfsops` /
  `sfsadm` a tenant seat).
- `sfsops` and `sfsadm` are the same cluster seat split by cap: `write`
  is infrastructure, `manage` is tenancy. An operator with both caps
  installs both tools; a release engineer holds `write` only.
- Tenant-internal administration (seats, grants inside one tenant) is
  `sfsctl` with an admin seat — an acting token, never an operator one.
- Long names are the binaries; the installer adds the short forms as
  symlinks. `CLUSTER_TOKEN` is not a human credential in any of the
  three: `sfsadm` uses the console door (basic auth), `sfsops` uses
  kubeconfig, `sfsctl` an identity.
- The `cli/` module keeps one `go.mod`; three `main`s.

### 6.1 What it was chosen over

| Rejected | Why |
|---|---|
| One mixed `statefs` CLI (today) | a user's tool must not be able to speak the cluster plane; and `statefs` is the engine binary |
| Two tools, `ops` as a verb group inside `sfsadm` (the first recommendation) | the split is done now rather than later; the `write`/`manage` cap boundary already separates the two roles, so the third binary costs an installer entry, not a model |
| Names `sfs`, `stfsctl` | `statefs` is taken by the engine; one spelling per tool, short forms as symlinks |
| Kube RBAC as the operator identity | kube stays the way to edit Secrets and roll pods (`sfsops ops`), not the way to promote a group |

## 6a. Consequences

1. The operator console gets a login screen; basic auth and the nginx
   token injection go. The console holds an operator token in the
   browser session, like the tenant console holds an acting token.
2. `/api/v1/cluster/*` leaves the public directory host except
   `/auth/token` and the bootstrap route; members and the query service
   reach it on the in-cluster Service (RFC-0013 §4, unchanged).
3. `CLUSTER_TOKEN` disappears from every human environment and from the
   `cli/` module once operator tokens ship. It remains in member, query, and directory charts.
4. RFC-0014 contexts hold operator seats too: `example.com/_cluster/ops`
   is a context like any other.

## 7. Order

1. Schema + exchange: `_cluster` tenant row, operator tokens, bootstrap
   route, cluster plane accepts bearer operator tokens alongside the
   machine token; events record the actor.
2. Console login replaces basic auth.
3. The three-way CLI split (§6): `statefsops`, `statefsadm`,
   `statefsctl`, contexts (RFC-0014), installer with short forms. This
   step does not wait for 1–2: the two operator tools run on the cluster
   token until operator tokens exist.
4. Cluster plane off the public host.

## 8. Not doing

- Operator accounts outside the identity model (a separate operators
  table, OIDC-only operators). One model, one exchange.
- Kube RBAC as the operator identity: kube access stays what it is, the
  way to edit Secrets and roll pods, not the way to promote a group.
