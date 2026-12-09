# statefs-group

A statefs replication group: a set of member pods (engine and node) that joins a directory and elects a leader through it. One release makes one group, named after the release, or several when `groups` lists them.

```bash
helm upgrade --install group-a deploy/charts/statefs-group -f my-values.yaml
```

Most installs want the umbrella chart, [`../statefs`](../statefs), which installs this chart with the directory.

## Several groups in one release

```yaml
members: 2            # the default for every group
groups:
  - name: group-a
  - name: group-b
    members: 3        # any value of this chart, for this group only
```

Each entry is merged over the top-level values. `groups: []` (the default) makes one group named after the release, as before. A group's statefs id is `<k8s namespace>.<name>` unless the entry sets `groupId`.

## Secrets

This chart generates nothing. It reads two secrets, each from a Secret made elsewhere or from values:

| Secret | Generated or external | Keys | Option |
|---|---|---|---|
| the operator token | external: the directory chart's `secrets.create` makes it (`statefs-secrets`), or you do | `registerToken` (`clusterTokenSecret.key`) | `clusterTokenSecret.name: <name>`, or the literal `clusterToken` (dev form) |
| `s3.secretName` (`statefs-s3`) | external | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | the existing Secret by default; `s3.credentials.create: true` makes it from `s3.credentials.accessKeyId` / `.secretAccessKey` |

Keys passed as values are also stored in Helm's release record, so prefer an existing Secret where you can make one. The S3 Secret is rendered once per release, not per group. With `s3.credentials.create` off (the default), a Secret named `s3.secretName` that already exists is never touched.

## Values

| Value | Default | What it does |
|---|---|---|
| `groups` | `[]` | Several groups from one release (above). |
| `groupId` | `""` | The group's statefs id; `""` = `<k8s namespace>.<release>`. Ignored when `groups` is set. |
| `members` | `3` | Members per group (one leader, the rest replicas). |
| `directoryUrl` | `http://directory:8090` | The directory's Service. |
| `clusterToken` | `""` | The operator token, literal (dev form). |
| `clusterTokenSecret.name` / `.key` | `""` / `registerToken` | The operator token from an existing Secret; wins over `clusterToken`. |
| `requireTickets` | `true` | A member that gets no ticket verify key refuses to start. |
| `image.repository` / `.tag` / `.pullPolicy` | `statefs-member` / `dev` / `IfNotPresent` | The member image. |
| `imagePullSecrets` | `[]` | Pull secrets for private registries. |
| `httpPort` / `feedPort` | `8080` / `9001` | The member API and the replication feed. |
| `storage` / `storageClass` | `1Gi` / `""` | Per-member volume. |
| `podSecurityContext` | `fsGroup: 10001` | Makes a fresh volume writable by the image's user. |
| `antiAffinity` | `false` | Members of one group never share a node (on for any real cluster). |
| `resources` | `{}` | Container resources. |
| `compaction.interval` / `.maxRowsPerFile` | `5m` / `500000` | Compaction cadence and merged-file cap. |
| `engine.maxRowsPerFile` | `50000` | Rows per block before rotation. |
| `idle.indexIdleClose` / `.feedIdleEvict` | `""` | Idle unload (RFC-0018 §12); `""` = the member's defaults. |
| `admission.*` | `""` | Read/write ceilings, per-IP cap, trusted proxies, exempt identities. |
| `limits.*` | `""` (`eventsMaxStreams: 0`) | Request caps and the live tail's stream count (RFC-0022, RFC-0025). |
| `coverage.hostPath` | `""` | Test clusters only (`make coverage-integration`): a node folder mounted at `/coverage`, with `GOCOVERDIR` set, where a binary built with `go build -cover` writes its coverage counters on exit. |
| `s3.enabled` | `false` | The S3 tier. |
| `s3.bucket` / `.prefix` / `.endpoint` / `.region` / `.pathStyle` | `statefs` / `statefs/{group}/{instance}` / `""` / `us-east-1` / `true` | Where blocks offload. |
| `s3.secretName` | `statefs-s3` | The Secret with the key pair. |
| `s3.credentials.create` / `.accessKeyId` / `.secretAccessKey` | `false` / `""` / `""` | Make that Secret from values. |
| `ingress.enabled` / `.className` / `.domain` / `.scheme` / `.port` | `true` / `nginx` / `statefs.localhost` / `http` / `""` | One host per member, `<pod>.<domain>`. |
| `ingress.tls.enabled` / `.secretName` | `false` / `statefs-wildcard-tls` | A wildcard certificate Secret. |

[values.yaml](values.yaml) has the full reasoning behind each.
