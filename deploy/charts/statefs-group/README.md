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

## NetworkPolicy

Defense in depth: limit who can reach each member port. `networkPolicy.enabled: true` renders one NetworkPolicy per group, over that group's member pods. It is ingress only and off by default: it needs a CNI that enforces NetworkPolicy (Cilium on DigitalOcean does; kind's default CNI does not), and a wrong peer value cuts a member off from a caller it needs.

| Port | Allowed peer | Why |
|---|---|---|
| `feedPort` | members of this group (always) | followers stream from the leader, a new member bootstraps blocks from it, a switchover drains to the candidate (`node/loops.go`, `node/bootstrap.go`) |
| `feedPort` | members of every group in this release, and of `networkPolicy.feedFromGroups` | a move between groups copies the namespace from the source leader's feed into the target leader (`cluster/pkg/api/transferworker.go`, `node/bootstrap.go` `ImportNamespace`) |
| `feedPort` | the query service, when `networkPolicy.query.feed` | its block-cache access layer reads manifests and blocks over the feed (`query/pkg/access/feedsource.go`) |
| `httpPort` | the ingress controller's namespace (`networkPolicy.ingressNamespace`), when `ingress.enabled` | the public data plane and `/health` (`templates/ingress.yaml`) |
| `httpPort` | the directory (`networkPolicy.directory.podSelector`) | the `/admin` fanout: delete, cordon, durability, indexes, schema, switchover, transfer |
| `httpPort` | the query service (`networkPolicy.query.podSelector`) | tail scans and index reads by pod DNS |
| either | `networkPolicy.extraFeedPeers` / `extraHttpPeers` | anything else, as NetworkPolicyPeer objects (the stream proxy with `inCluster` on, a tool pod, a metrics scraper) |

Nothing else may open a connection to a member. Members do not call each other over HTTP, and nothing in this repo reads `/status` from another pod. The kubelet's readiness probe and `kubectl port-forward` are not stopped by a NetworkPolicy. Helm merges your `podSelector` map over the default, so to drop a default label set it to `null` (`app: null`). A `directory.podSelector` or `query.podSelector` left with no labels fails the render, because an empty selector admits every pod.

A cluster with groups in separate releases (one release per group) lists every group in `feedFromGroups`, so a namespace can move between any two of them:

```yaml
networkPolicy:
  enabled: true
  ingressNamespace: ingress-nginx
  feedFromGroups: [group-a, group-b, group-c, group-d]
```

`networkPolicy.enabled`, `query.enabled` and `query.feed` take only `true` or `false` (a boolean, or that exact string); any other value fails the render. The guards also refuse an empty `podSelector` or `namespaceSelector` in `extraFeedPeers` / `extraHttpPeers`, a peer with none of `podSelector`, `namespaceSelector` and `ipBlock`, and a `feedFromGroups` that is not a list of group names.

### Before you turn it on

The readiness probe comes from the node, so it passes even when a peer is blocked. A clean `helm upgrade --wait` does not prove the policy is right. Check:

1. **List the Deployments, StatefulSets and pods in the namespace first.** Look for an in-cluster stream proxy, or any pod installed by hand, that calls a member by pod DNS. Add each one to `extraHttpPeers` or `extraFeedPeers`, or accept that it stops working.
2. **Prove that the directory reaches each member's `/admin` before any promote or switchover.** A directory that cannot reach the leader turns a switchover into a failover against a live leader, which can lose rows. A harmless check is a fanout such as a namespace's columns read (`GET /admin/schema/{ns}` from the directory).
3. **After the turn-on, check what works, not only what is ready:**
   - the followers of each group advance (the directory's view of each group's instances);
   - a write and a read through each group succeed;
   - a directory fanout works (step 2);
   - a query works, through the feed (the access layer, with `query.cacheDir` set) and through HTTP (a tail scan).
4. **Rollback:** set `networkPolicy.enabled: false` and upgrade. Helm deletes the policies.

Check it renders before you apply it:

```bash
helm template group-a deploy/charts/statefs-group -f my-values.yaml --show-only templates/networkpolicy.yaml
```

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
| `podAnnotations` | `{}` | Annotations of the member pods, for example for the cluster autoscaler. Values are strings. A change restarts the members. |
| `disruptionBudget.maxUnavailable` | `1` | A PodDisruptionBudget per group: an eviction (a node drain, a node upgrade, the cluster autoscaler) stops at most this many members of a group at once. Kubernetes waits until the evicted pod is ready again; ready does not prove that a replica is level with its primary, so drain one node and look at the group before the next. A rolling update does not use it. `0` renders no budget. |
| `antiAffinity` | `false` | Members of one group never share a node (on for any real cluster). |
| `resources` | `{}` | Container resources. |
| `compaction.interval` / `.maxRowsPerFile` | `5m` / `500000` | Compaction cadence and merged-file cap. |
| `engine.maxRowsPerFile` | `50000` | Rows per block before rotation. |
| `idle.indexIdleClose` / `.feedIdleEvict` | `""` | Idle unload (RFC-0018 §12); `""` = the member's defaults. |
| `admission.*` | `""` | Read/write ceilings, per-IP cap, trusted proxies, exempt identities. |
| `limits.*` | `""` (`eventsMaxStreams: 0`) | Request caps, the live-tail stream caps (member, identity, tenant), and the read and write budget shares. The member README says what each one does. |
| `coverage.hostPath` | `""` | Test clusters only (`make coverage-integration`): a node folder mounted at `/coverage`, with `GOCOVERDIR` set, where a binary built with `go build -cover` writes its coverage counters on exit. |
| `s3.enabled` | `false` | The S3 tier. |
| `s3.bucket` / `.prefix` / `.endpoint` / `.region` / `.pathStyle` | `statefs` / `statefs/{group}/{instance}` / `""` / `us-east-1` / `true` | Where blocks offload. |
| `s3.secretName` | `statefs-s3` | The Secret with the key pair. |
| `s3.credentials.create` / `.accessKeyId` / `.secretAccessKey` | `false` / `""` / `""` | Make that Secret from values. |
| `ingress.enabled` / `.className` / `.domain` / `.scheme` / `.port` | `true` / `nginx` / `statefs.localhost` / `http` / `""` | One host per member, `<pod>.<domain>`. |
| `ingress.tls.enabled` / `.secretName` | `false` / `statefs-wildcard-tls` | A wildcard certificate Secret. |
| `networkPolicy.enabled` | `false` | One NetworkPolicy per group (above). |
| `networkPolicy.ingressNamespace` | `ingress-nginx` | The ingress controller's namespace; `""` = no rule for it. |
| `networkPolicy.directory.podSelector` / `.namespace` | `app: directory` / `""` | The directory's pods; `""` = this namespace. |
| `networkPolicy.query.enabled` / `.podSelector` / `.namespace` / `.feed` | `true` / `component: query` / `""` / `true` | The query service's pods; `feed` also opens the feed port to them. |
| `networkPolicy.feedFromGroups` | `[]` | Other groups (release names) whose members may open this group's feed. |
| `networkPolicy.extraHttpPeers` / `.extraFeedPeers` | `[]` | More peers, as NetworkPolicyPeer objects. |

[values.yaml](values.yaml) has the full reasoning behind each.
