# statefs-directory

The directory: the cluster's referee. One release per cluster. It runs N directory instances on one Postgres (bundled and dev-grade, or your own), the query service, the operator console and the tenant console. The instances elect one background sweeper among themselves with a Postgres advisory lock, so every instance serves the API and exactly one runs the reapers.

```bash
helm upgrade --install directory deploy/charts/statefs-directory -f my-values.yaml
```

Most installs want the umbrella chart, [`../statefs`](../statefs), which installs this chart with the groups and generates the secrets.

On its own, with `devMode: false` (the default), this chart refuses to render until it has an operator token and a JWT signing secret: set `secrets.create: true`, `secrets.existingSecret`, or `registerToken` and `auth.secretName`. With the ingress and the operator console on, it also needs basic auth on the console's Ingress: `ingress.consoleBasicAuth.create: true`, or `ingress.consoleBasicAuthSecret`. `devMode: true` lets it run without any of these, for a local dev cluster only.

## Secrets

With the shipped values this chart creates no Secret: each secret comes from its own setting, as it always has (a literal for development, or the name of a Secret made outside the chart). Two settings move them into one Secret, `statefs-secrets`:

- `secrets.create: true`: the chart makes the Secret. It generates every key on the first install, reuses each key it finds on every upgrade (Helm `lookup`), and keeps the Secret on `helm uninstall` (`helm.sh/resource-policy: keep`), because the vault secret seals the directory's signing key in the database (RFC-0011) and a new one would orphan it.
- `secrets.existingSecret: <name>`: a Secret someone else manages (External Secrets, a cloud secret manager, or one made by hand) with the same keys. It wins over `create`, and the chart creates nothing.

| Key | Read as | Literal (dev form) it replaces | Per-key Secret that still wins |
|---|---|---|---|
| `registerToken` | `CLUSTER_REGISTER_TOKEN`, `CLUSTER_READ_TOKEN`; the console's `CLUSTER_TOKEN` | `registerToken` | |
| `jwtSecret` | `AUTH_JWT_SECRET` | `auth.jwtSecret` | `auth.secretName` / `auth.secretKey` |
| `queryClusterToken` | `CLUSTER_SERVICE_TOKEN`; the query pods' `CLUSTER_TOKEN` | `query.clusterToken` | |
| `vaultSecret` | `CLUSTER_VAULT_SECRET` (turns data-plane tickets on) | `vault.secret` | `vault.secretName` / `vault.secretKey` |
| `consoleToken` | `CONSOLE_TOKEN` (directory and console) | none | `consoleCredential.secretName` / `consoleCredential.secretKey` |
| `postgresPassword` | the bundled Postgres's `POSTGRES_PASSWORD`, and the DSN | `postgres.password` | |

The members read `registerToken` from the same Secret: set the group chart's `clusterTokenSecret.name` to it.

Two more Secrets:

| Secret | Generated or external | Keys | Option |
|---|---|---|---|
| `<release>-console-basic-auth` | generated when `ingress.consoleBasicAuth.create`, kept | `auth` (htpasswd), `username`, `password` | `ingress.consoleBasicAuthSecret: <name>` uses an existing one (wins) |
| the external DSN | external | `externalDSN` (or `externalDSNSecret.key`) | `externalDSNSecret.name: <name>`, or the literal `externalDSN` |

`helm template` and a client-side `--dry-run` can't read the cluster, so `lookup` finds nothing there and generated Secrets render with new random values on every run. That output is for reading. Don't `kubectl apply` it: it would replace the live secrets.

A Secret that `secrets.create` would make must not already exist outside Helm: Helm refuses to adopt it, and the install stops. Use `existingSecret` for that one.

## Values

| Value | Default | What it does |
|---|---|---|
| `fullnameOverride` | `""` | The name every object is called after; `""` = the release name. The umbrella chart sets `directory`. |
| `secrets.create` | `false` | Generate and keep `statefs-secrets` (above). |
| `secrets.existingSecret` | `""` | Read the cluster's secrets from this Secret instead; wins over `create`. |
| `secrets.name` | `statefs-secrets` | The Secret `create` makes. |
| `replicas` | `2` | Directory instances on the one database. |
| `strategy` | `""` | How a new image replaces the directory pods. Empty leaves the field off, which is today's render. `Recreate` stops every old pod before the first new one starts. `RollingUpdate` names today's behavior. |
| `podAnnotations` | `{}` | Annotations on the directory pod. A change replaces the pods. Empty adds none. |
| `disruptionBudget.maxUnavailable` | `1` | A PodDisruptionBudget: an eviction stops at most this many directory pods at once. A rolling update does not use it. `0` renders no budget. The query service (one replica by default) and the consoles (one replica each) have none. |
| `image.repository` / `image.tag` / `image.pullPolicy` | `statefs-directory` / `dev` / `IfNotPresent` | The directory image. |
| `service.port` | `8090` | The directory Service's port. |
| `imagePullSecrets` | `[]` | Pull secrets for private registries. |
| `devMode` | `false` | `true` allows an open control plane and sign-in off, for a local dev cluster only. With `false` the chart refuses to render without an operator token and a JWT signing secret. |
| `allowPrivateNodes` | `true` | Accept members on private addresses. |
| `registerToken` | `""` | The operator token, literal (dev form). |
| `readToken` | unset | A separate read token; defaults to the register token. |
| `minClientVersions` | `""` | Per-client version floor, `name=version` pairs (set it in a values file; see [values.yaml](values.yaml)). |
| `sweepInterval` / `instanceSuspectTTL` / `instanceDeadTTL` | `5s` / `15s` / `45s` | Liveness timers. Members' lease TTL must stay below `instanceDeadTTL`. |
| `postgres.enabled` | `true` | The bundled dev Postgres. |
| `postgres.image` / `user` / `password` / `database` / `storage` | `postgres:16-alpine` / `postgres` / `postgres` / `statefs_cluster` / `1Gi` | Its settings; `password` is ignored with `secrets.*`. |
| `externalDSN` | `""` | Your own Postgres's DSN, literal (with `postgres.enabled: false`). |
| `externalDSNSecret.name` / `.key` | `""` / `externalDSN` | The DSN from an existing Secret; wins over `externalDSN`. |
| `dbMaxOpenConns` | `10` | Postgres pool per pod. |
| `console.enabled` | `true` | The operator console. |
| `console.image.*` | `statefs-console:dev` | Its image. |
| `console.networkPolicy.enabled` / `.ingressNamespace` | `false` / `ingress-nginx` | Only the ingress controller may reach the console pod (SR-40). |
| `ingress.enabled` | `true` | Ingresses for `directory.`, `query.`, `home.` and `console.<domain>`. |
| `ingress.className` / `.domain` / `.port` | `nginx` / `statefs.localhost` / `""` | Ingress class, the domain, and a port for URLs when it isn't the scheme's default. |
| `ingress.tls.enabled` / `.secretName` | `false` / `statefs-wildcard-tls` | A wildcard certificate Secret for `*.<domain>`. |
| `ingress.consoleBasicAuthSecret` | `""` | An existing htpasswd Secret gating the operator console. |
| `ingress.consoleBasicAuth.create` / `.username` | `false` / `ops` | Generate that Secret instead (above). |
| `ingress.consoleRateLimit` | `{}` | Opt-in rate limit on the console host (SR-28; see values.yaml). |
| `auth.jwtSecret` | `""` | HS256 signing secret, literal (dev form). |
| `auth.usersJSON` | `"[]"` | Break-glass users, as JSON; `"[]"` for none. |
| `auth.secretName` / `.secretKey` | `""` / `jwtSecret` | The signing secret from an existing Secret. |
| `auth.oidc` | `{}` | Trusted OpenID Connect issuers (file format: [`cluster/pkg/auth/oidcconfig.go`](../../../cluster/pkg/auth/oidcconfig.go)). |
| `consoleCredential.secretName` / `.secretKey` | `""` / `consoleToken` | The operator console's own credential (it gates the namespace-move routes). |
| `vault.secret` | `""` | The vault KEK, literal (dev form). |
| `vault.secretName` / `.secretKey` | `""` / `vaultSecret` | The vault KEK from an existing Secret. |
| `query.enabled` | `true` | The query service. |
| `query.replicas` / `.image` | `1` / `statefs-query:dev` | Its replicas and image. |
| `query.clusterToken` | `""` | Its limited token, literal (dev form). |
| `query.tenants` | `[]` | One query service per tenant; `[]` = one shared service. |
| `query.tenantClaim` | `tenant` | The identity claim naming the tenant. |
| `query.cacheDir` / `.cacheSize` | `""` / `8Gi` | Block cache (the P14 access layer). |
| `query.resources` | `limits: {cpu: "1", memory: 768Mi}` | The query container's resources. |
| `query.gvisor` / `.networkPolicy` | `false` / `false` | gVisor runtime class; egress NetworkPolicy. |
| `query.corsOrigins` | `""` | Browser origins allowed to call it cross-origin. |
| `userConsole.enabled` / `.image` | `true` / `statefs-user-console:dev` | The tenant console. |
| `userConsole.cspConnectSrc` | `""` | The query origin its CSP must allow. |
| `coverage.hostPath` | `""` | Test clusters only (`make coverage-integration`): a node folder mounted at `/coverage`, with `GOCOVERDIR` set, where a binary built with `go build -cover` writes its coverage counters on exit. |
| `userConsole.product.*` | `""` | The name and links it shows. |
| `userConsole.oidc.*` | `""` | "Sign in with SSO" (issuer, clientId, tenant, label, scope, connectSrc). |
| `admission.perIP` / `.trustedProxies` | `""` | Per-caller admission control (see values.yaml before setting it). |

values.yaml has the full reasoning behind each.
