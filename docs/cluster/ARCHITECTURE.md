# statefs/cluster — Architecture

> **Vocabulary first:** the CLUSTER is the whole
> operation — the directory, the node groups, the console, and the
> management of all of it. What THIS module implements is one component of
> that whole: the **directory**. Nodes join the directory as members of a
> node group (statefs engine → node → group). The module keeps the name
> `cluster/` for historical reasons.
>
> The **directory** of a statefs deployment: it knows every node instance, its
> role, liveness, and replication marks; it places states at birth; it referees
> leadership (promotion). It is **never a data hop** — data flows client↔node
> and node↔node (the WAL-ship feed), full stop.
>
> Library-first: `pkg/cluster` (router, registry ports, placement, promotion
> semantics) and `pkg/postgres` (referee + ledger) are the embeddable core —
> `cluster.NewRouter(...)` in your own process, no sockets. `pkg/api` is the
> OPTIONAL HTTP shell for deployments that want a standalone directory.
> Nested module of the statefs monorepo: `github.com/quantumwake/statefs/cluster`.

## 1. The three directory tiers (D4-8)

One `Store` interface, three kinds of data with different scale/consistency
needs — Postgres plays both server tiers in v1; the split to etcd (referee) +
a DynamoDB-class store (ledger) is a swap, not a redesign:

| Tier | Data | Consistency | Scale | v1 / later |
|---|---|---|---|---|
| **Referee** | membership, roles, terms, promotions | linearizable CAS | tiny, write-rare | PG → etcd |
| **Pin ledger** | namespace → node group | per-key OCC, write-once at birth | billions, read-heavy | PG → DynamoDB-class |
| **Routing cache** | pins + group map + roles + terms | stale-tolerant (fencing catches wrong answers) | everywhere | client/node memory |

CAP posture, deliberately split: **births are CP** (the OCC pin write can
stall in a partition — retryable, harmless); **everything in flight is AP**
(cached routes keep working through a total directory outage; fencing at the
data plane converts staleness into a retryable error, never corruption).

## 2. Domain model

The short form:

- **NodeGroup** (`node_id`): the unit of replication AND placement — one
  primary + replicas (+ witness) behind one id; owns `current_term`.
- **Instance**: one member — role (PRIMARY/REPLICA/WITNESS), liveness
  (ACTIVE/SUSPECT/DEAD), endpoints, per-namespace marks (its heads).
- **NamespacePin**: namespace → node_id, written ONCE at birth. Immutable;
  migration = explicit data move + Repin. Pins bind to the GROUP, never an
  instance — failover touches zero pins.
- **TermRecord**: append-only promotion event (term, promoted_instance_id,
  fork_positions_json = the fork point).

Invariants (enforced by tests): ≤1 live PRIMARY per group (partial unique
index) · pins write-once · terms gapless-monotonic per group · fork geometry
(replica heads ≤ fork point ≤ deposed heads; surplus archived, never merged)
· **directory is belief, engines are truth** (no correctness ever depends on
directory freshness — only on fencing).

## 3. Placement (D4-6) — strategy at birth, pin forever

Consistent hashing is NOT the placement mechanism (demoted): data
gravity forces a stored map anyway, so computability buys nothing and CH is
blind to load/region/tenancy. Placement runs ONCE, at namespace birth, via a
pluggable strategy — round-robin | least-namespaces | least-traffic |
region/capacity — using signals the directory already holds (marks,
written_total, telemetry). The pin is the answer forever; rebalancing is an
explicit, rare migration.

> As-built honesty: the strategy interface exists (`Placement` port); CH is
> currently still the only registered implementation [built, pre-D4-6]. The
> strategy set + selector is open work.

## 4. Leadership: the promotion trilogy

All three ways leadership changes converge on ONE serializable transaction
(`Store.Promote`): demote dead → CAS candidate onto the unique live-primary
index → term+1 → ledger row.

- **Failover (reaper)**: heartbeat stale → SUSPECT → DEAD → promote the most
  caught-up ACTIVE replica. Concurrent reapers are race-safe (the CAS admits
  one winner per term). [built + wired: `ReapInstances`, driven by
  `instanceReapLoop` in `cmd/statefs-node-cluster`]
- **D4-9 candidate poll**: before promoting, poll live replicas for ACTUAL
  per-namespace heads (believed marks are up to a heartbeat stale); polled
  heads become the fork positions — no longer provisional. [not built]
- **D4-10 group-corroborated death**: witness-view staleness alone NEVER
  promotes — a quorum of replicas must confirm feed-heartbeat loss, or a live
  leader would be executed (false death). Symmetric on the primary's side:
  self-fence on majority-loss of the VOTING GROUP, never observer-loss. No
  partition shape yields two writers. [not built: the reaper promotes on
  heartbeat staleness alone; the lease in SCENARIOS S9 stops two writers]
- **D4-11 manual switchover (zero loss)**: cooperating old primary closes its
  write door (typed REDIRECT marker: "moved → new primary + term"), drains
  the feed to mark-equality, THEN the CAS runs — fork suffix empty by
  construction. Failover is the degenerate case. Node write door states:
  OPEN | DRAINING | FOLLOWER | SELF-FENCED (`node/door`). Client-side the switchover is TRANSPARENT
  (redirect handling lives in the client library); consumers may optionally
  register a route-change callback hook — observational only, never
  load-bearing [not built].

Scenario-level walkthroughs — graceful switchover vs crash failover vs
flip-flop vs last-survivor vs rejoin, with mermaid flows and the
reconnection/discovery channels: [SCENARIOS.md](SCENARIOS.md).

## 5. Schema

Authoritative: [`pkg/postgres/schema.sql`](../../cluster/pkg/postgres/schema.sql)
(embedded; `Store.Migrate` applies it idempotently). Tables:
`statefs_cluster_node` (group + current_term) · `statefs_cluster_namespace_pin` ·
`statefs_cluster_node_instance` (role/status/marks/written_total; partial
unique index = ≤1 live primary) · `statefs_cluster_term_ledger`. The same file also
holds the identity and tenancy tables.

## 6. Ports and the embeddable core

`pkg/cluster` is stdlib-only (enforced posture — the core embeds anywhere,
CGO-free). Ports: `Directory` (pins: Lookup/Pin/Unpin/Repin/counts),
`NodeRegistry` (Register/Heartbeat/Get/ListActive/Reap/SetStatus/Remove),
`Placement` (Place), `InstanceDirectory` (PrimaryOf/CurrentTerm — the
instance-level routing port). `Router.Resolve` answers group-level;
`Router.ResolveRoute` answers instance-level: `Route{Group, Primary, Term}` —
the object clients cache indefinitely (fencing makes stale caches safe).

Implementations: `pkg/postgres` (production: referee + ledger + instances),
`pkg/inmem` (dev/tests; group support pending), `pkg/cluster/clustertest`
(fakes).

## 7. HTTP shell (`pkg/api`) — the optional service face

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /health`, `GET /readyz` | none | liveness/readiness |
| `GET /api/v1/version` | none | built-from release tag + per-client version floors (`min_clients`) — see §7a |
| `POST /api/v1/cluster/register`, `/heartbeat`, `/telemetry` | node token | node membership + signals |
| `GET /api/v1/cluster/nodes[/{id}]`, `/stats`, `/metrics`, `/events` | read | console surface |
| `GET /api/v1/cluster/route/{id}` | read | resolve (with groups enabled, attaches the instance-level answer: primary direct path + term, and `replicas`: the group's live replicas, freshest first, each with its `position` on THIS namespace only — a hint as old as that member's last heartbeat; see *Reading from a replica* below) |
| `GET /api/v1/cluster/groups/{id}/instances` | read | group view (roles, marks, term) |
| `POST /api/v1/cluster/groups/{id}/promote` | cluster token | manual promotion (D4-11 entry) |
| `POST /api/v1/cluster/instances/register`, `/{id}/heartbeat` | cluster token | group-member lifecycle |
| `POST /api/v1/cluster/nodes/{id}/cordon`, `/uncordon`, `DELETE /{id}` | cluster token | admin |
| `POST /api/v1/state/{id}` (proxy) | — | **REMOVED** (`resolve/{id}` replaced placement; the route no longer exists) — violates directory-not-a-hop; do not build on it |

### Reading from a replica

The route answer names the group's primary and, since the replica list was
added, its live replicas (`replicas`: `instance_id`, `base_url`,
`control_url`, `role`, `status`, `position`). A DEAD replica is left out; a
SUSPECT one stays and says so, because liveness belief never re-routes.
`position` is that replica's progress on the resolved namespace and nothing
else — the entry is the same narrow view as `primary`, never the
member's record — and it is a HINT: as old as the member's last heartbeat.
A store error while listing replicas drops the list and never fails the
route, which is first of all how a client finds its primary.

The Go client decides where to read (`Target.ReadURLFor(mode, atLeast)`):

| Mode | Reads |
|---|---|
| `primary-only` (default) | the leader: read-your-writes with no help from the member |
| `replica-first` | a replica at or past `atLeast`, chosen at random; the leader only when none qualifies |
| `any` | the leader or any qualifying replica, chosen at random |

**Random, not round-robin**, because most readers are short-lived processes:
each would restart a round-robin counter at the same member, and the fleet
would pile onto one replica. Random needs no state that outlives a process.

**What this does not give yet.** A replica mode trades freshness for spread.
`atLeast` narrows the choice by the hinted position, which can be stale, so
it does not make a read safe on its own; only the member can enforce "at
least position N" at read time (not built). Until it does, a
caller that must see its own writes stays on `primary-only`.

Auth model: control verbs need `X-Cluster-Token`, or a bearer token of the
cluster tenant with the write or manage capability (`authorizeCluster`).
Console reads need the read token.

### 7a. `GET /api/v1/version`

Unauthenticated by construction —
it does not call `authorizeRead`, the same as `/health` — cheap, and
cacheable (`Cache-Control: public, max-age=300`). Answers:

```json
{"version": "v0.7.0", "min_clients": {"acme-app": "1.2.0"}}
```

- `version`: the release tag this binary was built from
  (`pkg/buildinfo.Version`, set at image build time with
  `-ldflags -X …buildinfo.Version=<tag>`); an untagged/local build answers
  `"dev"`.
- `min_clients`: the per-client version floor from `MIN_CLIENT_VERSIONS`
  (`name=version` pairs, comma-separated — see §8), parsed once at
  startup. **An absent key means no floor** — a client not named here has
  none set, not "floor zero." Unset/empty env answers `"min_clients": {}`
  (an empty object, never `null`).
- A directory older than this route has no such handler, so it answers
  **404**. A client must treat that 404 the same as "older server, say
  nothing" — never as an error, and never as "floor met."

Field order is part of the contract (`version` first): the body is a
struct, not a map, and is marshalled **once when `Handler()` runs** — the
route then serves the same bytes to every caller and allocates nothing
per request. Raising a floor therefore takes a pod restart, which
a `helm upgrade` of the value causes. `HEAD` answers the same status and headers with no
body (Go's mux matches `HEAD` on a `GET` pattern).

The parser's rules, so nobody has to read `ParseMinClientVersions` to
predict them: whitespace around a pair, name or version is trimmed;
**names are case-sensitive** and pass through verbatim, as do versions (a
leading `v` is kept — the client compares; the directory compares only
for parley, below); only the
first `=` splits a pair, so a version may contain `=`; a repeated name
means the **last** one wins; a malformed entry is skipped with a `Warn`
and never fails startup (an advisory floor must not be able to keep the
directory down); and the value is bounded at 64 client names and 256
bytes per entry, because this map becomes the body of an open route.

**The parley floor is also refused by the directory.** A parley older
than its floor does not know to read the floor, so a request whose
`User-Agent` starts with `parley/<version>`, with `<version>` below
`min_clients.parley`, answers **426** and does nothing else:

```json
{"error": "client_too_old", "client": "parley", "version": "0.9.3", "min": "0.10.0",
 "message": "parley 0.9.3 is older than 0.10.0, … (the same commands as text)",
 "upgrade": ["parley upgrade", "curl -fsSL …/install.sh | sh", "claude plugin update parley@parley"]}
```

- The order is the order of semantic versions 2.0.0, and a leading `v` on
  either side is allowed. A pre-release is below its release
  (`0.10.0-rc.1` < `0.10.0`). Build metadata (`+…`) must be valid, and has
  no order. A number with a leading zero is not a version.
- It stops parley 0.10.0 and later only: an earlier parley sends
  `parley/<v>` on almost no call (its directory calls go out as
  `Go-http-client/1.1`), so it sees the floor only as a warning at the
  start of a session.
- Never refused: `GET`/`HEAD /api/v1/version`, `/health`, `/readyz` and a
  CORS preflight; a request with no user agent or another first product; a
  version that is not a semantic version, such as a development build.
- A parley floor that is not a semantic version refuses nothing, and is logged once
  with a `Warn` at startup.
- The check (`clientFloor`, `cluster/pkg/api/clientfloor.go`) runs after
  admission control and CORS, before any credential check. The answer has
  `Cache-Control: no-store`.

## 8. Configuration

Authoritative list: [`pkg/config/config.go`](../../cluster/pkg/config/config.go) (env-
driven). Highlights: `DSN` (empty ⇒ in-memory dev mode, groups
disabled), tokens, reap TTLs (node TTL + instance suspect/dead TTLs, consumed
by the reaper loop), CORS, `MIN_CLIENT_VERSIONS` (§7a's per-client version
floor).
