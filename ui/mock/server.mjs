#!/usr/bin/env node
// mock/server.mjs — a DEV-ONLY fake of the cluster directory, for visual
// checks of the namespaces tab against something that looks like a real
// deployment (25k namespaces, three tenants, four groups) since the real
// RFC-0023 backend is not deployed anywhere reachable. Plain node:http,
// no dependency, never bundled or added to ui/package.json — wired to
// Vite's dev proxy via CLUSTER_PROXY (see ui/vite.config.js).
//
// Not a store: everything lives in memory and resets on restart. It is
// deliberately loose about backend invariants that do not matter for a
// screenshot (row locking, transactions, real display-name collisions
// against a schema) and deliberately faithful about the ones that do
// (refusal vocabulary, status codes, plan shape, pagination totals).
import http from 'node:http'

const PORT = Number(process.env.MOCK_PORT || 9000)

// ---- fixtures ----------------------------------------------------------

const TENANTS = [
  { id: 't-dev', slug: 'dev.example', display_name: 'dev.example (legacy)', created_at: '2025-11-01T00:00:00Z', application: 'statefs-legacy' },
  { id: 't-qw', slug: 'quantumwake', display_name: 'Quantumwake', created_at: '2025-06-01T00:00:00Z', application: 'acme-portal' },
  { id: 't-acme', slug: 'acme-corp', display_name: 'Acme Corp', created_at: '2025-08-15T00:00:00Z' },
  // A SMALL tenancy — small enough to sit under MaxMoveBatch, so the
  // "all in this tenancy" path (and with it the concurrent-run race that
  // answers 200 with an EMPTY plan) is reachable at all.
  { id: 't-pilot', slug: 'pilot-corp', display_name: 'Pilot Corp', created_at: '2026-01-05T00:00:00Z' },
]

// Deliberate overlap: 'alice'/'bob'/'carol' hold a seat in BOTH
// dev.example and quantumwake — the "same-username prefill" the owners
// map editor is meant to demonstrate. 'erin' exists only in dev — an
// owner the operator must map explicitly or fall back to a default.
const MEMBERS = {
  't-dev': [
    { id: 'm-dev-alice', username: 'alice', kind: 'person', is_admin: true },
    { id: 'm-dev-bob', username: 'bob', kind: 'person', is_admin: false },
    { id: 'm-dev-carol', username: 'carol', kind: 'person', is_admin: false },
    { id: 'm-dev-erin', username: 'erin', kind: 'person', is_admin: false },
    { id: 'm-dev-frank', username: 'frank', kind: 'agent', is_admin: false, sponsor: 'alice' },
    { id: 'm-dev-grace', username: 'grace', kind: 'service', is_admin: false, sponsor: 'bob' },
    // seats that sponsors own: the member table lists them under their sponsor
    { id: 'm-dev-scout', username: 'scout', kind: 'agent', is_admin: false, sponsor: 'alice' },
    { id: 'm-dev-review', username: 'review-bot', kind: 'agent', is_admin: false, sponsor: 'alice' },
    { id: 'm-dev-sub', username: 'scout-helper', kind: 'agent', is_admin: false, sponsor: 'scout' },
    { id: 'm-dev-etl', username: 'nightly-etl', kind: 'service', is_admin: false },
  ],
  't-qw': [
    { id: 'm-qw-alice', username: 'alice', kind: 'person', is_admin: true },
    { id: 'm-qw-bob', username: 'bob', kind: 'person', is_admin: false },
    { id: 'm-qw-carol', username: 'carol', kind: 'person', is_admin: false },
    { id: 'm-qw-henry', username: 'henry', kind: 'person', is_admin: false },
  ],
  't-acme': [
    { id: 'm-acme-owner', username: 'acme-owner', kind: 'person', is_admin: true },
  ],
  't-pilot': [
    { id: 'm-pilot-alice', username: 'alice', kind: 'person', is_admin: true },
  ],
}

const GROUPS = ['group-a', 'group-b', 'group-c', 'group-d']
const KINDS = ['session', 'dataset', 'agent', 'workspace']

function seededRandom(seed) {
  let s = seed
  return () => { s = (s * 1103515245 + 12345) & 0x7fffffff; return s / 0x7fffffff }
}

const NAMESPACES = []
{
  const rnd = seededRandom(42)
  const N = 25000
  for (let i = 0; i < N; i++) {
    const tenant = TENANTS[i % 3] // the three BIG tenancies; pilot-corp is seeded separately below
    const group = GROUPS[i % 4]
    const members = MEMBERS[tenant.id]
    const hasOwner = rnd() > 0.08
    const owner = hasOwner ? members[Math.floor(rnd() * members.length)] : null
    const kind = KINDS[i % KINDS.length]
    const named = rnd() > 0.3
    const id = `ns-${tenant.slug.replace(/\./g, '-')}-${i.toString(36)}`
    const daysAgo = Math.floor(rnd() * 240)
    // The key set mirrors postgres.NamespaceListingRow + NamespaceMeta
    // (cluster/pkg/postgres/scopes.go) INCLUDING its omitempty: an absent
    // key and an empty one are different answers on the wire, and the
    // console reads three states off `head` alone (absent = never
    // reported, 0 = no rise yet, n = the head).
    const reportedHead = rnd() > 0.06
    NAMESPACES.push({
      namespace: id,
      node_id: group,
      pinned_at: new Date(Date.now() - daysAgo * 86400000).toISOString(),
      scope: { kind, agent: `agent-${1 + (i % 12)}`, tenant: tenant.slug, ...(rnd() > 0.6 ? { firm: ['acme', 'globex', 'initech'][i % 3] } : {}) },
      cordoned: rnd() > 0.985,
      durability: rnd() > 0.5 ? 'async' : 'sync',
      display_name: named ? `${kind}-${i}` : '',
      tenant_id: tenant.id,
      tenant_slug: tenant.slug,
      ...(owner ? { owner_membership_id: owner.id, owner_username: owner.username } : {}),
      application_created: rnd() > 0.97,
      indexes: null,
      ...(reportedHead ? { head: Math.floor(rnd() * 5_000_000) } : {}),
      ...(reportedHead && rnd() > 0.05 ? { last_append_at: new Date(Date.now() - Math.floor(rnd() * 5_000_000)).toISOString() } : {}),
    })
  }
  // One deliberate display-name collision target in quantumwake, for the
  // dry-run screenshot's name_collision row.
  NAMESPACES.push({
    namespace: 'ns-quantumwake-collision-target', node_id: 'group-b', pinned_at: new Date().toISOString(),
    scope: { kind: 'workspace', tenant: 'quantumwake' }, cordoned: false, durability: 'sync',
    display_name: 'shared-workspace', tenant_id: 't-qw', tenant_slug: 'quantumwake',
    owner_membership_id: 'm-qw-alice', owner_username: 'alice',
    application_created: false, indexes: null, head: 42, last_append_at: new Date().toISOString(),
  })
  NAMESPACES.push({
    namespace: 'ns-dev-collision-source', node_id: 'group-a', pinned_at: new Date().toISOString(),
    scope: { kind: 'workspace', tenant: 'dev.example' }, cordoned: false, durability: 'sync',
    display_name: 'shared-workspace', tenant_id: 't-dev', tenant_slug: 'dev.example',
    owner_membership_id: 'm-dev-alice', owner_username: 'alice',
    application_created: false, indexes: null, head: 7, last_append_at: new Date().toISOString(),
  })
}

// pilot-corp's 40 namespaces: the small tenancy the "all in this tenancy"
// path and the empty-plan race are demonstrated on.
for (let i = 0; i < 40; i++) {
  NAMESPACES.push({
    namespace: `ns-pilot-${i}`, node_id: GROUPS[i % 4], pinned_at: new Date(Date.now() - i * 3600000).toISOString(),
    scope: { kind: 'session', tenant: 'pilot-corp' }, cordoned: false, durability: 'async',
    display_name: `pilot-${i}`, tenant_id: 't-pilot', tenant_slug: 'pilot-corp',
    owner_membership_id: 'm-pilot-alice', owner_username: 'alice',
    application_created: false, indexes: null, head: i * 17, last_append_at: new Date(Date.now() - i * 60000).toISOString(),
  })
}

// A handful of otherwise-ordinary, owned dev.example/workspace
// namespaces play "the new owner's seat vanished under lock" for the
// dry-run screenshot's owner_not_seated row — see planMove.
const OWNER_NOT_SEATED_DEMO_NAMES = new Set(
  NAMESPACES.filter((n) => n.tenant_slug === 'dev.example' && n.scope.kind === 'workspace' && n.owner_username).slice(0, 3).map((n) => n.namespace)
)

// ORPHANED_OWNER_DEMO: a handful of dev.example namespaces whose owner
// SEAT was removed after the pin was made. The pin keeps its
// owner_membership_id (no FK, RFC-0023 §1), so it still LOOKS owned at
// this layer, but the join to a live identity answers nothing — mirroring
// postgres.seatRefOf's no-rows branch (namespacemove.go:451) and
// FindNamespaces' own `coalesce(oi.username, '')` (scopes.go:441).
const ORPHANED_OWNER_DEMO = NAMESPACES
  .filter((n) => n.tenant_slug === 'dev.example' && n.owner_username && !OWNER_NOT_SEATED_DEMO_NAMES.has(n.namespace))
  .slice(0, 4)
ORPHANED_OWNER_DEMO.forEach((ns, i) => {
  ns.owner_membership_id = 'm-dev-removed-ghost'
  delete ns.owner_username
  // A findable display name — screenshot/QA tooling filters by `q` to
  // select exactly this set rather than fishing a random 4 of 25k rows.
  ns.display_name = `orphan-owner-demo-${i + 1}`
})

const GRANTS = new Map() // namespace -> [{username, access}]
for (const ns of NAMESPACES) {
  if (Math.random() > 0.85) {
    const tenant = TENANTS.find((t) => t.id === ns.tenant_id)
    const members = MEMBERS[tenant.id]
    const grantee = members[Math.floor(Math.random() * members.length)]
    if (grantee.username !== ns.owner_username) GRANTS.set(ns.namespace, [{ username: grantee.username, access: 'read' }])
  }
}

// GRANTEE_IS_OWNER_DEMO: a deterministic namespace owned by 'bob' with a
// grant already held by 'alice' — so that mapping bob to a DIFFERENT seat
// named alice (the differing-username mapping the identity-map screenshot
// wants anyway) makes alice the new owner AND a mapped grantee of the same
// namespace, exercising the "can read after" column's de-duplication
// (canReadAfter, ui/src/components/namespaces/shared.js) without depending
// on the unseeded grants loop above landing that combination by chance.
const GRANTEE_IS_OWNER_DEMO_NS = 'ns-dev-grantee-is-owner-demo'
NAMESPACES.push({
  namespace: GRANTEE_IS_OWNER_DEMO_NS, node_id: 'group-a', pinned_at: new Date().toISOString(),
  scope: { kind: 'workspace', tenant: 'dev.example' }, cordoned: false, durability: 'sync',
  display_name: 'grantee-becomes-owner-demo', tenant_id: 't-dev', tenant_slug: 'dev.example',
  owner_membership_id: 'm-dev-bob', owner_username: 'bob',
  application_created: false, indexes: null, head: 3, last_append_at: new Date().toISOString(),
})
GRANTS.set(GRANTEE_IS_OWNER_DEMO_NS, [{ username: 'alice', access: 'write' }])

// DROPPED_GRANT_DEMO_NS: owner 'carol' (seated in both dev.example and
// quantumwake, so ownership carries over on a same-username move) with a
// grant held by 'erin', who has NO seat in quantumwake at all — so the
// grant drops and, since erin is granted nothing else in this curated demo
// set, she reads as an identity who loses access entirely.
const DROPPED_GRANT_DEMO_NS = 'ns-dev-dropped-grant-demo'
NAMESPACES.push({
  namespace: DROPPED_GRANT_DEMO_NS, node_id: 'group-c', pinned_at: new Date().toISOString(),
  scope: { kind: 'session', tenant: 'dev.example' }, cordoned: false, durability: 'sync',
  display_name: 'dropped-grant-demo', tenant_id: 't-dev', tenant_slug: 'dev.example',
  owner_membership_id: 'm-dev-carol', owner_username: 'carol',
  application_created: false, indexes: null, head: 5, last_append_at: new Date().toISOString(),
})
GRANTS.set(DROPPED_GRANT_DEMO_NS, [{ username: 'erin', access: 'read' }])

// LIMITS_DEMO_NS: a channel with allowed kinds (RFC-0035), findable with
// ?q=limits-demo. 'alice' has two by_grant kinds, 'erin' has one that is not
// in the list now (no effect). LIMITS_OPEN_NS is the same with no limits.
const LIMITS_DEMO_NS = 'ns-dev-limits-demo'
const LIMITS_OPEN_NS = 'ns-dev-limits-demo-open'
for (const [id, name, rules] of [
  [LIMITS_DEMO_NS, 'limits-demo', {
    everyone: ['post.comment', 'post.question', 'post.answer', 'post.status', 'post.report', 'post.artifact', 'post.request', 'post.claim', 'post.move', 'post.close'],
    by_grant: ['post.ask_approval', 'post.ask_merge', 'post.ask_release', 'post.instruct', 'post.decision', 'post.deploy'],
  }],
  [LIMITS_OPEN_NS, 'limits-demo-open', undefined],
]) {
  NAMESPACES.push({
    namespace: id, node_id: 'group-a', pinned_at: new Date().toISOString(),
    scope: { kind: 'conversation', mode: 'shared', name }, cordoned: false, durability: 'sync',
    display_name: name, tenant_id: 't-dev', tenant_slug: 'dev.example',
    owner_membership_id: 'm-dev-bob', owner_username: 'bob',
    application_created: false, indexes: null, head: 412, last_append_at: new Date().toISOString(),
    ...(rules ? { allowed_kinds: rules } : {}),
  })
  // Teams (RFC-0039): each row has `source`, "direct" or the team. carol is in
  // reviewers, which gives the decisions: her own grant (write, no types)
  // replaces it, so the team row does not count. frank gets his types from
  // two teams, which add up.
  GRANTS.set(id, [
    { username: 'alice', access: 'write', kinds: rules ? ['post.ask_merge', 'post.deploy'] : [], source: 'direct', replaces_team: false },
    { username: 'carol', access: 'write', kinds: [], source: 'direct', replaces_team: true },
    { username: 'carol', access: 'write', kinds: rules ? ['post.decision'] : [], source: 'reviewers' },
    { username: 'erin', access: 'write', kinds: rules ? ['post.ask_delete'] : [], source: 'direct', replaces_team: false },
    { username: 'frank', access: 'write', kinds: rules ? ['post.decision'] : [], source: 'reviewers' },
    { username: 'frank', access: 'write', kinds: rules ? ['post.instruct'] : [], source: 'ops' },
  ])
}

// MERGED_GRANTS_DEMO_NS: two grants that resolve to ONE target seat —
// 'alice' (read) already, and 'bob' (write) once the identity map sends bob
// to alice. The server writes them as a single grant row and the HIGHER
// access wins (upsertGrantKeepingHigherAccess,
// cluster/pkg/postgres/namespacemove.go:761), so alice comes out with
// WRITE even though the plan lists her own grant first, in username order.
// Without a fixture the console could render the first of the two and look
// right on every screenshot ever taken.
const MERGED_GRANTS_DEMO_NS = 'ns-dev-merged-grants-demo'
NAMESPACES.push({
  namespace: MERGED_GRANTS_DEMO_NS, node_id: 'group-d', pinned_at: new Date().toISOString(),
  scope: { kind: 'dataset', tenant: 'dev.example' }, cordoned: false, durability: 'sync',
  display_name: 'merged-grants-demo', tenant_id: 't-dev', tenant_slug: 'dev.example',
  owner_membership_id: 'm-dev-carol', owner_username: 'carol',
  application_created: false, indexes: null, head: 11, last_append_at: new Date().toISOString(),
})
// ORDER BY i.username, exactly as planGrantsForMove reads them.
GRANTS.set(MERGED_GRANTS_DEMO_NS, [{ username: 'alice', access: 'read' }, { username: 'bob', access: 'write' }])

// UNOWNED_DEMO_NS: a findable-by-name unowned namespace. ~8% of the
// generated set is already unowned by chance (`hasOwner` above), which is
// enough for the tenancy-wide totals but not for reliably picking ONE by
// name in a screenshot script — this one is.
const UNOWNED_DEMO_NS = 'ns-dev-unowned-demo'
NAMESPACES.push({
  namespace: UNOWNED_DEMO_NS, node_id: 'group-b', pinned_at: new Date().toISOString(),
  scope: { kind: 'session', tenant: 'dev.example' }, cordoned: false, durability: 'async',
  display_name: 'unowned-demo-1', tenant_id: 't-dev', tenant_slug: 'dev.example',
  // head 0 = pinned but no rise yet; last_append_at is simply absent, the
  // way an omitempty key is when nothing was ever appended.
  application_created: false, indexes: null, head: 0,
})

// ---- P15/RFC-0018 index visibility demo fixtures (console indexes tab) --
//
// HONESTY RULE for this block: the mock may only send what a real
// directory can send. A member reports "ready" or "building" (pkg/index
// StateBuilding: a background build is filling the index). There is no
// "failed": a failed step is retried and its error rides on building.
// The directory adds "unreported" for a member that reported nothing.
// "behind" is still the derived row count for a member that reports
// ready while a vector block has not sealed.
//
// Eight deterministic, findable-by-name (?q=idx-demo) namespaces, all
// pinned to group-a, covering every cell the column and the panel can
// render. The per-MEMBER state is attached once GROUP_INSTANCES exists,
// further down.
const IDX_NONE_NS = 'ns-idx-demo-none'
const IDX_DROPPED_NS = 'ns-idx-demo-dropped'
const IDX_READY_NS = 'ns-idx-demo-ready'
const IDX_BEHIND_NS = 'ns-idx-demo-behind'
const IDX_NOTOPEN_NS = 'ns-idx-demo-not-open'
const IDX_CAPPED_NS = 'ns-idx-demo-capped'
const IDX_BUILDING_NS = 'ns-idx-demo-building'
const IDX_OLD_NS = 'ns-idx-demo-old'

function pushIdxDemo(ns, displayName, indexes, head) {
  NAMESPACES.push({
    namespace: ns, node_id: 'group-a', pinned_at: new Date().toISOString(),
    scope: { kind: 'dataset', tenant: 'dev.example' }, cordoned: false, durability: 'sync',
    display_name: displayName, tenant_id: 't-dev', tenant_slug: 'dev.example',
    owner_membership_id: 'm-dev-alice', owner_username: 'alice',
    application_created: false, indexes, head, last_append_at: new Date().toISOString(),
  })
}

// 1. Never declared — the column's plain "—".
pushIdxDemo(IDX_NONE_NS, 'idx-demo-none', null, 1200)
// 2. Declared once, then every index dropped (indexes_json '[]') — the
// column reads exactly like "never declared", but the panel says which.
pushIdxDemo(IDX_DROPPED_NS, 'idx-demo-dropped', [], 800)
// 3. One hash index, every live member ready AND caught up. head is a row
// COUNT and built_through is the last 0-based POSITION, so caught up means
// built_through == head - 1 (4999 of 5000 rows) and `behind` reads 0.
pushIdxDemo(IDX_READY_NS, 'idx-demo-ready', [{ name: 'by_user', type: 'hash', column: 'user' }], 5000)
// 4. A search twin's vector index: every member reports "ready" while one
// is genuinely far behind, because a vector index's mark only advances
// when a BLOCK SEALS (pkg/index/vector_index.go). That gap is `behind`,
// not the state word `building`.
pushIdxDemo(IDX_BEHIND_NS, 'idx-demo-behind',
  [{ name: 'by_embedding', type: 'vector', column: 'embedding', dimensions: 384, metric: 'cosine', model: 'text-embed-3' }], 900000)
// 5. Declared, and every member reported the NAMESPACE but no state for
// the index: the engine reports only indexes currently OPEN on it, so an
// idle namespace says nothing even when its index is built on disk.
pushIdxDemo(IDX_NOTOPEN_NS, 'idx-demo-not-open', [{ name: 'by_region', type: 'hash', column: 'region' }], 300)
// 6. The real-deployment case: one member never reported this namespace at all,
// because its heartbeat detail list is full of larger namespaces
// (node/loops.go buildHeartbeat's MarksCap, 64 by footprint). Nothing is
// wrong with the index; the directory simply cannot see it from there.
pushIdxDemo(IDX_CAPPED_NS, 'idx-demo-capped', [{ name: 'by_user', type: 'hash', column: 'user' }], 42000)
// 7. A background build. One member's last step failed and is retried;
// the error rides on state "building". There is no "failed" word.
pushIdxDemo(IDX_BUILDING_NS, 'idx-demo-building', [{ name: 'by_user', type: 'hash', column: 'user' }], 10000)
// 8. One member still reports the index from before a rebuild (epoch 0).
// The directory treats that report as unreported, reason older_declaration,
// and omits the numbers so the old index is not shown as ready.
pushIdxDemo(IDX_OLD_NS, 'idx-demo-old', [{ name: 'by_user', type: 'hash', column: 'user' }], 100)

const MOVES = [] // NamespaceMoveAudit rows
let consoleEnabled = true
// Armed by /__mock__/gateway-timeout; consumed by the next move POST.
let pending504 = false

// ---- replication groups (instances + the D4-13 promotion floor) --------
//
// GROUP_INSTANCES mirrors cluster.Instance's wire shape closely enough to
// drive the group panel end to end (cluster/pkg/cluster/types.go:86):
// instance_id, node_id, role, status, written_total and marks (namespace
// -> {heard, written}, coord.Marks — the same pair FloorShortfall compares,
// cluster/pkg/cluster/promotion.go:165). Kept mutable (promote below edits
// it in place) since, unlike NAMESPACES, a group's member state is exactly
// what the promote routes are meant to change.
//
// group-b is the deterministic D4-13 fixture the override dialog drives
// against: its primary is DEAD but keeps its PRIMARY role — a dead leader
// never re-registers, so the row stays the group's reference primary
// (cluster.ReferencePrimary) — and neither ACTIVE replica clears the floor
// on ns-quantumwake-checkout-events. group-b-1 is the BEST candidate (the
// primary wrote 72,000, group-b-1 holds 71,960 — 40 short, the
// worked example) and group-b-2 is further behind still (71,500), so
// promoting group-b-2 exercises the dialog's "shortfall shown is the best
// candidate's, not this one's" branch. Members are kept in written_total
// DESC order — GroupsPanel's own comment ("members is written_total DESC")
// and computeBlocked below both rely on it, same as the real handler.
const BLOCKED_NAMESPACE = 'ns-quantumwake-checkout-events'

function makeResources(seed) {
  return {
    cpu_percent_core: Number((6 + seed * 2.7).toFixed(1)),
    memory_used_bytes: 180_000_000 + seed * 35_000_000,
    memory_limit_bytes: 2_000_000_000,
    disk_total_bytes: 500_000_000_000,
    disk_free_bytes: 500_000_000_000 - (30_000_000_000 + seed * 18_000_000_000),
    pressure: { cpu_some_avg10: Number((seed * 0.3).toFixed(1)), memory_some_avg10: Number((seed * 0.15).toFixed(1)), io_some_avg10: Number((seed * 0.1).toFixed(1)) },
    cpu_steal_percent: 0.1,
    tcp_send_queue_bytes: 512 * (seed + 1),
    tcp_receive_queue_bytes: 256 * (seed + 1),
    tcp_queues_sampled_at: new Date().toISOString(),
    tcp_sockets_established_own: 3 + seed,
    tcp_sockets_close_wait: 0,
    tcp_current_established: 8 + seed,
    tcp_sockets_orphaned: 0,
    tcp_sockets_time_wait: 1,
  }
}

// nsSize mirrors cluster.NamespaceSize (types.go:222) — the shape both
// `sizes` (per namespace) and `sizes_total` (the aggregate) carry.
function nsSize(rows) {
  return { rows, blocks: Math.round(rows / 200), block_bytes: rows * 180, wal_bytes: rows * 24, total_bytes: rows * 204, avg_row_bytes: 204 }
}

function makeInstance({ id, group, role, status, written, marksWritten, ago, resSeed }) {
  return {
    instance_id: id,
    node_id: group,
    role,
    status,
    base_url: `http://${id}.mock`,
    control_url: `http://${id}.mock`,
    last_heartbeat: new Date(Date.now() - (ago || 0) * 1000).toISOString(),
    registered_at: new Date(Date.now() - 30 * 86400000).toISOString(),
    written_total: written,
    marks: marksWritten != null ? { [BLOCKED_NAMESPACE]: { heard: marksWritten, written: marksWritten } } : undefined,
    // sizes is the PER-NAMESPACE footprint the member last reported;
    // memberSizes (GroupsPanel) sums it for the card's "N namespaces · N
    // rows · N B" header, so a fixture without it reads as all zeros.
    // sizes_total is the uncapped aggregate, a separate field on the wire.
    sizes: { [BLOCKED_NAMESPACE]: nsSize(written) },
    sizes_total: nsSize(written),
    namespace_count: 1,
    resources: makeResources(resSeed || 0),
  }
}

const GROUP_INSTANCES = {
  // Healthy: live primary, one caught-up replica, one far-behind replica
  // (>10,000 rows) — the ORDINARY switchover dialog's demo target.
  'group-a': [
    makeInstance({ id: 'statefs.group-a-0', group: 'group-a', role: 'PRIMARY', status: 'ACTIVE', written: 500_000, marksWritten: 500_000, ago: 2, resSeed: 1 }),
    makeInstance({ id: 'statefs.group-a-1', group: 'group-a', role: 'REPLICA', status: 'ACTIVE', written: 499_980, marksWritten: 499_980, ago: 3, resSeed: 2 }),
    makeInstance({ id: 'statefs.group-a-2', group: 'group-a', role: 'REPLICA', status: 'ACTIVE', written: 486_000, marksWritten: 486_000, ago: 4, resSeed: 3 }),
  ],
  // Blocked: dead primary, no replica clears the freshness floor — the
  // OVERRIDE dialog's demo target (see the block comment above).
  'group-b': [
    makeInstance({ id: 'statefs.group-b-0', group: 'group-b', role: 'PRIMARY', status: 'DEAD', written: 72_000, marksWritten: 72_000, ago: 900, resSeed: 0 }),
    makeInstance({ id: 'statefs.group-b-1', group: 'group-b', role: 'REPLICA', status: 'ACTIVE', written: 71_960, marksWritten: 71_960, ago: 5, resSeed: 2 }),
    makeInstance({ id: 'statefs.group-b-2', group: 'group-b', role: 'REPLICA', status: 'ACTIVE', written: 71_500, marksWritten: 71_500, ago: 6, resSeed: 4 }),
  ],
  'group-c': [
    makeInstance({ id: 'statefs.group-c-0', group: 'group-c', role: 'PRIMARY', status: 'ACTIVE', written: 210_000, marksWritten: 210_000, ago: 2, resSeed: 1 }),
    makeInstance({ id: 'statefs.group-c-1', group: 'group-c', role: 'REPLICA', status: 'ACTIVE', written: 209_950, marksWritten: 209_950, ago: 3, resSeed: 2 }),
  ],
  'group-d': [
    makeInstance({ id: 'statefs.group-d-0', group: 'group-d', role: 'PRIMARY', status: 'ACTIVE', written: 95_000, marksWritten: 95_000, ago: 2, resSeed: 1 }),
    makeInstance({ id: 'statefs.group-d-1', group: 'group-d', role: 'REPLICA', status: 'ACTIVE', written: 95_000, marksWritten: 95_000, ago: 2, resSeed: 2 }),
  ],
}

// Per-member index state for the IDX_* demo namespaces above. Two maps
// per member, because the DIRECTORY needs both to tell the two silences
// apart (cluster/pkg/api's indexReportOf):
//
//   sizes[ns] present  -> the namespace made this member's capped
//                         heartbeat detail list
//   indexes[ns][name]  -> a genuine report for that index
//
// so "sizes has it, indexes does not" is index_not_open, and "sizes lacks
// it" is namespace_not_in_heartbeat. group-a's three members are all
// ACTIVE, so nothing here is masked by a dead member being ignored.
{
  const [a0, a1, a2] = GROUP_INSTANCES['group-a']
  const ready = (builtThrough) => ({ state: 'ready', built_through: builtThrough, epoch: 1 })
  const building = (builtThrough, error) => ({
    state: 'building', built_through: builtThrough, epoch: 1, ...(error ? { error } : {}),
  })
  const sized = (...namespaces) => Object.fromEntries(namespaces.map((ns) => [ns, nsSize(1)]))

  // Every member reports the demo namespaces EXCEPT a2, which is the
  // capped one: it never reports IDX_CAPPED_NS at all.
  const reportedByAll = [IDX_NONE_NS, IDX_DROPPED_NS, IDX_READY_NS, IDX_BEHIND_NS, IDX_NOTOPEN_NS, IDX_BUILDING_NS, IDX_OLD_NS]
  a0.sizes = { ...a0.sizes, ...sized(...reportedByAll, IDX_CAPPED_NS) }
  a1.sizes = { ...a1.sizes, ...sized(...reportedByAll, IDX_CAPPED_NS) }
  // a2's detail list is FULL: 64 namespaces by footprint, and
  // IDX_CAPPED_NS lost the race. The filler is what makes the panel's
  // explanation ("64 of the 3412 namespaces it holds") true here.
  const filler = Array.from({ length: 64 - reportedByAll.length - 1 }, (_, i) => `ns-someone-elses-big-${i}`)
  a2.sizes = { ...a2.sizes, ...sized(...reportedByAll, ...filler) }
  // a2 holds far more namespaces than its heartbeat reports — the numbers
  // the panel quotes when it explains the silence.
  a0.namespace_count = Object.keys(a0.sizes).length
  a1.namespace_count = Object.keys(a1.sizes).length
  a2.namespace_count = 3412

  // IDX_NOTOPEN_NS is deliberately absent from all three `indexes` maps.
  a0.indexes = {
    [IDX_READY_NS]: { by_user: ready(4999) },
    [IDX_BEHIND_NS]: { by_embedding: ready(899999) },
    [IDX_CAPPED_NS]: { by_user: ready(41999) },
    [IDX_BUILDING_NS]: { by_user: building(4000) },
    [IDX_OLD_NS]: { by_user: ready(99) },
  }
  a1.indexes = {
    [IDX_READY_NS]: { by_user: ready(4999) },
    // The deliberate gap: sealed through 120,000 of 900,000 rows.
    [IDX_BEHIND_NS]: { by_embedding: ready(119999) },
    [IDX_CAPPED_NS]: { by_user: ready(41999) },
    // The last step failed. The state stays building, and the error rides on it.
    [IDX_BUILDING_NS]: { by_user: building(2500, 'disk full') },
    // Epoch 0 is the index from before this declaration. The cell must
    // not show those numbers as ready.
    [IDX_OLD_NS]: { by_user: { state: 'ready', built_through: 40, epoch: 0 } },
  }
  a2.indexes = {
    [IDX_READY_NS]: { by_user: ready(4999) },
    [IDX_BEHIND_NS]: { by_embedding: ready(879999) },
    [IDX_BUILDING_NS]: { by_user: building(8000) },
    [IDX_OLD_NS]: { by_user: ready(99) },
    // IDX_CAPPED_NS: absent from `indexes` AND from `sizes` above.
  }
}

// MOCK_GROUPS=<n> adds groups past the four above, up to n in all, for
// the topology's large-cluster view (folding, layouts at 50+ groups).
// They hold no namespaces from the fixture above. Their primaries take
// writes at a steady rate (written_total grows with the clock), so the
// replication edges move; some replicas fall behind, a few groups are
// cordoned or down.
const EXTRA_GROUPS = []
{
  const total = Number(process.env.MOCK_GROUPS || GROUPS.length)
  const rnd = seededRandom(7)
  const started = Date.now()
  for (let i = GROUPS.length; i < total; i++) {
    const g = `group-${String(i + 1).padStart(2, '0')}`
    const replicas = 1 + Math.floor(rnd() * 3)
    const rate = rnd() > 0.25 ? Math.round(20 + rnd() * 4000) : 0
    const base = Math.round(50_000 + rnd() * 5_000_000)
    const status = i % 17 === 5 ? 'DRAINING' : i % 23 === 9 ? 'DOWN' : 'ACTIVE'
    EXTRA_GROUPS.push({ id: g, status })
    const lags = Array.from({ length: replicas }, () => (rnd() > 0.8 ? Math.round(rnd() * 40_000) : 0))
    const members = [{ id: `statefs.${g}-0`, role: 'PRIMARY', lag: 0 }, ...lags.map((lag, j) => ({ id: `statefs.${g}-${j + 1}`, role: 'REPLICA', lag }))]
    GROUP_INSTANCES[g] = members.map((mm, j) => {
      const inst = makeInstance({ id: mm.id, group: g, role: mm.role, status: status === 'DOWN' && j === 0 ? 'DEAD' : 'ACTIVE', written: base, ago: 2 + j, resSeed: j })
      inst.namespace_count = 5 + Math.floor(rnd() * 400)
      Object.defineProperty(inst, 'written_total', {
        enumerable: true,
        get: () => Math.max(0, base + Math.round(((Date.now() - started) / 1000) * rate) - mm.lag),
      })
      return inst
    })
  }
}
const ALL_GROUPS = [...GROUPS.map((id) => ({ id, status: 'ACTIVE' })), ...EXTRA_GROUPS]

const GROUP_TERMS = Object.fromEntries(ALL_GROUPS.map((g) => [g.id, 1]))

// The index-visibility helpers below mirror cluster/pkg/api/indexes.go —
// indexStateSeverity, worstIndexState, indexReportOf, indexRowsBehind,
// summarizeIndexAcrossLive and namespaceIndexSummary — closely enough to
// drive the console against real shapes. A member sends "ready" or
// "building". The directory adds "unreported". Anything else ranks worst.

// indexSeverity matches indexStateSeverity: ready, then unreported, then
// building (expected, and the index does not answer yet), then a word
// this build does not recognise.
function indexSeverity(state) {
  if (state === 'ready') return 0
  if (state === 'unreported') return 1
  if (state === 'building') return 2
  return 3
}
function worstIndexState(a, b) { return indexSeverity(b) > indexSeverity(a) ? b : a }

// indexRowsBehind: positions are 0-based and head is a row COUNT, so a
// fully built index sits at head - 1. Null when there is nothing to
// measure against — head NULL (a repin) or head 0 (the pin column's
// DEFAULT: no rise has ever been recorded) — because "behind 0" there
// would read as "caught up".
function indexRowsBehind(head, builtThrough) {
  if (head == null || head <= 0) return null
  return Math.max(0, head - 1 - builtThrough)
}

// indexReportOf classifies one member's report for (ns, name) as the
// directory does. sizes[ns] separates the two silences. A report whose
// epoch is not the declaration's generation plus one is older_declaration,
// and its numbers are dropped.
function indexReportOf(ns, name, member, generation = 0) {
  const reported = (member.indexes || {})[ns]?.[name]
  if (reported) {
    const epoch = reported.epoch == null ? 1 : reported.epoch
    if (epoch !== generation + 1) return { reported: false, reason: 'older_declaration' }
    return { reported: true, ...reported }
  }
  if ((member.sizes || {})[ns]) return { reported: false, reason: 'index_not_open' }
  return { reported: false, reason: 'namespace_not_in_heartbeat' }
}

// liveMembersOf answers a group's non-DEAD members — the same "a DEAD
// member reports nothing anyone should wait on" rule the real aggregation
// applies.
function liveMembersOf(groupId) {
  return (GROUP_INSTANCES[groupId] || []).filter((m) => m.status !== 'DEAD')
}

// summarizeIndexAcrossLive: worst state, the smallest built_through among
// the members that actually REPORTED (a silent member never contributes a
// 0), and how many reported.
function summarizeIndexAcrossLive(ns, name, live, generation = 0) {
  if (live.length === 0) return { state: 'unreported', built: null, reporting: 0 }
  let worst = 'ready'
  let built = null
  let reporting = 0
  for (const m of live) {
    const report = indexReportOf(ns, name, m, generation)
    worst = worstIndexState(worst, report.reported ? report.state : 'unreported')
    if (!report.reported) continue
    if (built == null || report.built_through < built) built = report.built_through
    reporting++
  }
  return { state: worst, built, reporting }
}

// computeIndexSummary is the listing column's one-cell answer: null when
// nothing is declared. `behind` is filled only when the head is known AND
// every live member reported every declared index — cluster.IndexSummary's
// shape exactly.
function computeIndexSummary(row) {
  const declared = row.indexes || []
  if (declared.length === 0) return null

  const live = liveMembersOf(row.node_id)
  let worst = 'ready'
  let lowest = null
  let reporting = live.length
  for (const def of declared) {
    const got = summarizeIndexAcrossLive(row.namespace, def.name, live, def.generation || 0)
    worst = worstIndexState(worst, got.state)
    if (got.reporting < reporting) reporting = got.reporting
    if (got.built != null && (lowest == null || got.built < lowest)) lowest = got.built
  }

  const summary = { declared: declared.length, worst_state: worst, reporting, members: live.length }
  if (lowest != null) summary.built_through = lowest
  if (lowest != null && live.length > 0 && reporting === live.length) {
    const behind = indexRowsBehind(row.head ?? null, lowest)
    if (behind != null) summary.behind = behind
  }
  return summary
}

// floorShortfall mirrors cluster.FloorShortfall (promotion.go:165): the
// first namespace (sorted) where the candidate's written mark falls short
// of the primary's — `ok: true` when none does.
function floorShortfall(primaryMarks, candidateMarks) {
  const namespaces = Object.keys(primaryMarks || {}).sort()
  for (const ns of namespaces) {
    const pm = primaryMarks[ns] || { written: 0 }
    const cm = (candidateMarks || {})[ns] || { written: 0 }
    if (cm.written < pm.written) return { ok: false, ns, primaryWritten: pm.written, candidateWritten: cm.written }
  }
  return { ok: true }
}

// computeBlocked mirrors promotionBlockedReason (cluster/pkg/api/groups.go)
// closely enough for the console to drive against: nil (here, null) on a
// live primary, no candidate, or a candidate that clears the floor;
// otherwise the first (best, by written_total DESC) candidate's shortfall.
// Recomputed fresh on every read, exactly like the real handler — a
// promote in this file mutates GROUP_INSTANCES, and the next GET reflects
// it immediately.
function computeBlocked(members) {
  for (const m of members) {
    if (m.role === 'PRIMARY' && m.status !== 'DEAD') return null // live primary: not leaderless
  }
  const candidates = members.filter((m) => m.role === 'REPLICA' && m.status === 'ACTIVE')
  if (candidates.length === 0) return null // nothing to promote

  const primary = members.find((m) => m.role === 'PRIMARY')
  if (!primary) return null // vacuous floor

  let best = null
  for (const m of candidates) {
    const r = floorShortfall(primary.marks, m.marks)
    if (r.ok) return null // a qualifying candidate exists
    if (!best) best = { best_candidate: m.instance_id, namespace: r.ns, primary_written: r.primaryWritten, candidate_written: r.candidateWritten }
  }
  return best
}

// ---- helpers ------------------------------------------------------------

function json(res, status, body) {
  const buf = Buffer.from(JSON.stringify(body))
  res.writeHead(status, { 'Content-Type': 'application/json', 'Content-Length': buf.length })
  res.end(buf)
}

function readBody(req) {
  return new Promise((resolve) => {
    let data = ''
    req.on('data', (c) => { data += c })
    req.on('end', () => { try { resolve(data ? JSON.parse(data) : {}) } catch { resolve({}) } })
  })
}

function newBatchId() { return 'batch-' + Math.random().toString(36).slice(2, 10) }

function scopeContains(scope, want) {
  for (const [k, v] of Object.entries(want)) if (scope[k] !== v) return false
  return true
}

function liveMember(tenantId, username) {
  return (MEMBERS[tenantId] || []).find((m) => m.username === username) || null
}

// planMove mirrors postgres.planNamespaceMove's OUTPUT shape closely
// enough for a screenshot: refusal vocabulary, totals, grants outcomes —
// not its locking or its exact collision rules.
function planMove(body) {
  const from = TENANTS.find((t) => t.slug === body.from_tenant)
  const to = TENANTS.find((t) => t.slug === body.to_tenant)
  const batchId = newBatchId()
  const items = []

  const blanket = (!from || !to || body.from_tenant === '_cluster' || body.to_tenant === '_cluster') ? 'target_is_cluster_tenant'
    : (from && to && from.id === to.id) ? 'same_tenant' : null

  const candidates = body.all
    ? NAMESPACES.filter((n) => n.tenant_id === from?.id)
    : (body.namespaces || []).map((id) => NAMESPACES.find((n) => n.namespace === id)).filter(Boolean)

  const foundIds = new Set(candidates.map((c) => c.namespace))
  for (const id of (body.namespaces || [])) {
    if (!foundIds.has(id)) items.push({ namespace: id, refusal: 'not_found' })
  }

  candidates.forEach((ns, i) => {
    const item = { namespace: ns.namespace, display_name: ns.display_name, cordoned: ns.cordoned, application_created: ns.application_created }
    if (blanket) { item.refusal = blanket; items.push(item); return }
    if (!to || ns.tenant_id !== from.id) { item.refusal = 'not_in_from_tenant'; items.push(item); return }

    // old_owner is present whenever the pin carries an owner_membership_id
    // at all — even one an orphaned seat has since made unresolvable — and
    // ABSENT only when the namespace was never owned. Mirrors
    // planNamespaceMove's `pin.OwnerMembershipID.Valid` check
    // (namespacemove.go:268), which is a different question from whether
    // seatRefOf could resolve a username for it.
    //
    // An unresolvable one is `{"username":"","tenant":""}` — BOTH empty:
    // seatRefOf's no-rows branch answers a ref with no tenant either, "to
    // be honest that it no longer resolves" (namespacemove.go:460). The
    // source slug here would be a tenancy the seat is not in.
    if (ns.owner_membership_id) {
      item.old_owner = ns.owner_username ? { username: ns.owner_username, tenant: from.slug } : { username: '', tenant: '' }
    }

    // The owners map is consulted ONLY when there is an old owner to look
    // up (namespacemove.go:278) — a never-owned pin goes straight to
    // default_owner, and never through an owners[""] entry.
    let newOwnerUsername = (item.old_owner ? (body.owners || {})[item.old_owner.username] : '') || body.default_owner || ''
    if (item.old_owner || newOwnerUsername) {
      if (!newOwnerUsername) { item.refusal = 'no_owner'; items.push(item); return }
      // OWNER_NOT_SEATED_DEMO_NAMES (below) forces a few otherwise-mapped
      // namespaces to look like the new owner's seat vanished between the
      // list loading and the dry run — a real console can't provoke this
      // through its own owners-map UI (it only offers live seats), so the
      // fixture manufactures a few by namespace id instead of by request
      // shape, which stayed unpredictable across differently sized moves.
      const seated = liveMember(to.id, newOwnerUsername) && !OWNER_NOT_SEATED_DEMO_NAMES.has(ns.namespace)
      if (!seated) { item.refusal = 'owner_not_seated'; items.push(item); return }
      item.new_owner = { username: newOwnerUsername, tenant: to.slug }
    }

    if (ns.display_name) {
      const collides = NAMESPACES.some((o) => o.tenant_id === to.id && o.display_name === ns.display_name && o.namespace !== ns.namespace)
      if (collides) { item.refusal = 'name_collision'; items.push(item); return }
    }

    const grants = (GRANTS.get(ns.namespace) || []).map((g) => {
      if (body.grants === 'drop') return { username: g.username, access: g.access, dropped: true }
      const mapped = (body.owners || {})[g.username] || g.username
      const seated = liveMember(to.id, mapped)
      // `dropped` carries NO omitempty on GrantOutcome (namespacemove.go:41),
      // so the real answer always has the key, false included.
      if (!seated) return { username: g.username, access: g.access, dropped: true }
      return { username: g.username, access: g.access, mapped_to: { username: mapped, tenant: to.slug }, dropped: false }
    })
    // `grants` is omitempty on NamespaceMoveItem (namespacemove.go:52): a
    // namespace with none omits the key rather than sending [].
    if (grants.length > 0) item.grants = grants
    items.push(item)
  })

  items.sort((a, b) => a.namespace.localeCompare(b.namespace))
  const totals = { namespaces: items.length, movable: 0, refused: 0, grants_mapped: 0, grants_dropped: 0 }
  for (const it of items) {
    if (it.refusal) { totals.refused++; continue }
    totals.movable++
    for (const g of it.grants || []) (g.dropped ? totals.grants_dropped++ : totals.grants_mapped++)
  }

  // `namespaces` has no omitempty but IS a nil slice when a plan found
  // nothing, so Go marshals it as JSON `null`, not `[]` (namespacemove.go:74).
  // The console's own null-guards are only exercised if the fake sends it.
  return {
    batch_id: batchId, from_tenant: body.from_tenant, to_tenant: body.to_tenant, dry_run: !!body.dry_run,
    namespaces: items.length > 0 ? items : null, totals,
  }
}

// ---- route table ---------------------------------------------------------

const routes = []
const on = (method, re, fn) => routes.push({ method, re, fn })

on('GET', /^\/api\/v1\/cluster\/stats$/, (req, res) => json(res, 200, { active_nodes: ALL_GROUPS.length, total_states: NAMESPACES.length, states_per_node: Object.fromEntries(ALL_GROUPS.map((g) => [g.id, NAMESPACES.filter((n) => n.node_id === g.id).length])) }))
on('GET', /^\/api\/v1\/cluster\/info$/, (req, res) => json(res, 200, { config: { mode: 'mock' }, store: { backend: 'mock', tables: [] } }))
on('GET', /^\/api\/v1\/cluster\/nodes$/, (req, res) => json(res, 200, ALL_GROUPS.map((g) => ({ node_id: g.id, status: g.status, base_url: `http://${g.id}.mock`, last_heartbeat: new Date().toISOString() }))))
// A little traffic, so the Health page has figures to show.
let metricsCalls = 0
on('GET', /^\/api\/v1\/cluster\/metrics$/, (req, res) => {
  metricsCalls += 1
  const per_node = Object.fromEntries(ALL_GROUPS.map((g, i) => [g.id, { requests_total: metricsCalls * (40 + 12 * i), errors: i === 1 ? metricsCalls : 0, latency_ms: { p95: 6 + 3 * i }, reported: { appends: 48210 + metricsCalls * 30 * (i + 1) } }]))
  const total = Object.values(per_node).reduce((a, n) => a + n.requests_total, 0)
  json(res, 200, { requests_total: total, by_status: { '2xx': total, '4xx': 0, '5xx': 0 }, uptime_seconds: 3600, request_latency_ms: { p50: 3, p95: 9, p99: 21 }, per_node })
})
on('GET', /^\/api\/v1\/cluster\/events$/, (req, res) => json(res, 200, []))
// handleNodeDetail's mock (cluster/pkg/api/server.go:588): just enough to
// unblock NodeDetailDrawer's `n = detail?.node` — the group panel and its
// promote dialogs are the point of this fixture, not node-level telemetry,
// so `reported` and `recent_events` stay empty rather than faked further.
on('GET', /^\/api\/v1\/cluster\/nodes\/([^/]+)$/, (req, res, m) => {
  const groupId = m[1]
  if (!ALL_GROUPS.some((g) => g.id === groupId)) return json(res, 404, { error: 'unknown node' })
  json(res, 200, {
    node: { node_id: groupId, base_url: `http://${groupId}.mock`, status: 'ACTIVE', last_heartbeat: new Date().toISOString(), registered_at: new Date(Date.now() - 30 * 86400000).toISOString() },
    pinned_states: NAMESPACES.filter((n) => n.node_id === groupId).length,
    reported: { appends: 48210 },
    recent_events: [
      { time: new Date(Date.now() - 4 * 60000).toISOString(), kind: 'promotion', message: `${groupId}-1 promoted at term 3 (switchover)` },
      { time: new Date(Date.now() - 41 * 60000).toISOString(), kind: 'heartbeat_gap', message: `${groupId}-2 missed 2 heartbeats, then caught up` },
    ],
  })
})

// The group's namespaces (cluster/pkg/api's handleGroupNamespaces): the
// ones pinned to it, with the sizes the fixture gives them.
on('GET', /^\/api\/v1\/cluster\/groups\/([^/]+)\/namespaces$/, (req, res, m) => {
  const groupId = decodeURIComponent(m[1])
  const list = NAMESPACES.filter((n) => n.node_id === groupId).map((n) => ({ namespace: n.namespace, display_name: n.display_name, sized: true, tenant: n.tenant_slug, ...nsSize(n.head || 1000) }))
  json(res, 200, { count: list.length, namespaces: list })
})

on('GET', /^\/api\/v1\/cluster\/groups\/([^/]+)\/instances$/, (req, res, m) => {
  const groupId = m[1]
  const members = GROUP_INSTANCES[groupId] || []
  const blocked = computeBlocked(members)
  json(res, 200, { node_id: groupId, term: GROUP_TERMS[groupId] || 1, instances: members, ...(blocked ? { promotion_blocked: blocked } : {}) })
})

// handlePromote mirrors cluster/pkg/api/groups.go's handlePromote closely
// enough to drive the console's two dialogs end to end: a live, reachable
// primary drains first (mode "switchover", the candidate's written_total
// catches up to the primary's — zero loss); no live primary falls back to
// the raw CAS (mode "failover" — whatever the candidate was missing stays
// missing, which is the whole point of the D4-13 override demo). `reason`
// is accepted and only echoed into the event log below, exactly as the
// real route treats it — the console's "console override: ..." string has
// no special handling here beyond that, same as the real handler.
on('POST', /^\/api\/v1\/cluster\/groups\/([^/]+)\/promote$/, async (req, res, m) => {
  const groupId = m[1]
  const members = GROUP_INSTANCES[groupId] || []
  const body = await readBody(req)
  // Same two refusals, with the same status codes and the same bodies the
  // real route writes (writeError → {"error": …}): a missing instance_id
  // is a 400 before anything is looked up, and a candidate that is not a
  // live replica is the promotion CAS's 409.
  if (!body.instance_id) return json(res, 400, { error: 'instance_id is required' })

  const candidate = members.find((mm) => mm.instance_id === body.instance_id)
  if (!candidate || candidate.role !== 'REPLICA' || candidate.status !== 'ACTIVE') {
    return json(res, 409, { error: 'promotion refused: candidate not a live replica, or a live primary exists' })
  }

  const livePrimary = members.find((mm) => mm.role === 'PRIMARY' && mm.status !== 'DEAD')
  const mode = livePrimary ? 'switchover' : 'failover'
  if (mode === 'switchover') {
    // The leader drains before handing off: the candidate catches up to
    // exactly what the leader held, so nothing is lost.
    candidate.written_total = livePrimary.written_total
    candidate.marks = { ...livePrimary.marks }
    candidate.sizes_total = { ...livePrimary.sizes_total }
  }
  for (const mm of members) if (mm.role === 'PRIMARY') mm.role = 'REPLICA'
  candidate.role = 'PRIMARY'
  candidate.status = 'ACTIVE'
  candidate.last_heartbeat = new Date().toISOString()

  GROUP_TERMS[groupId] = (GROUP_TERMS[groupId] || 1) + 1
  json(res, 200, { node_id: groupId, promoted: candidate.instance_id, term: GROUP_TERMS[groupId], mode, at: new Date().toISOString() })
})

on('GET', /^\/api\/v1\/cluster\/tenants$/, (req, res) => json(res, 200, { tenants: TENANTS }))
// The applications seated in the reserved cluster tenant (RFC-0019), and the
// credentials of a seat: fixtures for the pictures of the Applications page
// and of an open member.
const APPLICATIONS = [
  { id: 'a-portal', username: 'acme-portal', kind: 'application', is_admin: false, created_at: '2026-03-02T09:00:00Z', act_as: false },
  { id: 'a-legacy', username: 'statefs-legacy', kind: 'application', is_admin: false, created_at: '2025-10-11T09:00:00Z', act_as: true },
  { id: 'a-old', username: 'retired-importer', kind: 'application', is_admin: false, created_at: '2025-04-01T09:00:00Z', retired_at: '2026-06-01T09:00:00Z' },
]
const CREDENTIALS = [
  { id: 'c-1', kind: 'password', created_at: '2026-01-05T10:00:00Z', last_used_at: '2026-12-18T08:30:00Z' },
  { id: 'c-2', kind: 'api_key', label: 'notebooks', key_prefix: 'sk_4f9a', caps: ['read', 'write'], created_at: '2026-02-01T10:00:00Z', last_used_at: '2026-12-17T15:00:00Z' },
  { id: 'c-3', kind: 'public_key', label: 'laptop', alg: 'ed25519', fingerprint: 'SHA256:9fQ2…c1', caps: ['read', 'write', 'own'], created_at: '2026-03-12T10:00:00Z', last_used_at: null },
]
on('GET', /^\/api\/v1\/tenant\/authenticators$/, (req, res, m, url) => json(res, 200, { authenticators: url.searchParams.get('tenant') === '_cluster' ? CREDENTIALS.filter((c) => c.kind === 'public_key') : CREDENTIALS }))
on('GET', /^\/api\/v1\/tenant\/members$/, (req, res, m, url) => {
  if (url.searchParams.get('tenant') === '_cluster') return json(res, 200, { members: APPLICATIONS })
  const tenant = TENANTS.find((t) => t.slug === url.searchParams.get('tenant'))
  json(res, 200, { members: tenant ? MEMBERS[tenant.id].map((m, i) => ({ created_at: `2026-0${1 + (i % 9)}-1${i % 9}T09:00:00Z`, ...m })) : [] })
})

on('GET', /^\/api\/v1\/cluster\/namespaces$/, (req, res, m, url) => {
  const q = url.searchParams
  const tenantSlug = q.get('tenant') || ''
  const groupId = q.get('group') || ''
  const text = (q.get('q') || '').toLowerCase()
  const ownerId = q.get('owner') || ''
  const order = q.get('order') || ''
  if (order !== '' && order !== 'last_append') return json(res, 400, { error: 'order must be "" or "last_append"' })
  let scope = {}
  try { scope = q.get('scope') ? JSON.parse(q.get('scope')) : {} } catch { /* ignore */ }
  const limit = Math.min(500, Math.max(1, parseInt(q.get('limit') || '100', 10) || 100))
  const offset = Math.max(0, parseInt(q.get('offset') || '0', 10) || 0)

  let rows = NAMESPACES
  if (tenantSlug) rows = rows.filter((n) => n.tenant_slug === tenantSlug)
  if (groupId) rows = rows.filter((n) => n.node_id === groupId)
  if (text) rows = rows.filter((n) => n.namespace.toLowerCase().includes(text) || (n.display_name || '').toLowerCase().includes(text))
  if (ownerId) rows = rows.filter((n) => (n.owner_membership_id || '') === ownerId)
  if (Object.keys(scope).length) rows = rows.filter((n) => scopeContains(n.scope, scope))

  rows = [...rows].sort((a, b) => order === 'last_append'
    ? new Date(b.last_append_at || 0) - new Date(a.last_append_at || 0)
    : new Date(b.pinned_at) - new Date(a.pinned_at))

  const total = rows.length
  const page = rows.slice(offset, offset + limit).map((n) => {
    const summary = computeIndexSummary(n)
    return summary ? { ...n, index_summary: summary } : n
  })
  json(res, 200, { count: page.length, total, namespaces: page, tenant: tenantSlug, group: groupId })
})

// One namespace record, the grants of a tenancy on one namespace, and the
// allowed kinds (RFC-0035; cluster/pkg/api/allowedkinds.go). The checks and
// the words of the errors are the directory's.
on('GET', /^\/api\/v1\/cluster\/namespaces\/(?!moves$)([^/]+)$/, (req, res, m) => {
  const row = NAMESPACES.find((n) => n.namespace === decodeURIComponent(m[1]))
  if (!row) return json(res, 404, { error: 'namespace not pinned' })
  json(res, 200, row)
})

on('GET', /^\/api\/v1\/tenant\/grants$/, (req, res, m, url) => {
  const ns = url.searchParams.get('namespace')
  if (!url.searchParams.get('tenant')) return json(res, 400, { error: 'operator calls must name ?tenant=<slug>' })
  json(res, 200, { grants: (GRANTS.get(ns) || []).map((g) => ({ namespace: ns, kinds: [], ...g })) })
})

const ALLOWED_KINDS = /^\/api\/v1\/cluster\/namespaces\/([^/]+)\/allowed-kinds$/
on('PUT', ALLOWED_KINDS, async (req, res, m) => {
  const row = NAMESPACES.find((n) => n.namespace === decodeURIComponent(m[1]))
  if (!row) return json(res, 404, { error: 'namespace not pinned' })
  const b = await readBody(req)
  if (!Array.isArray(b?.everyone) || !Array.isArray(b?.by_grant)) return json(res, 400, { error: 'body must be {everyone: [kinds], by_grant: [kinds]}' })
  const all = [...b.everyone, ...b.by_grant]
  if (all.length > 32) return json(res, 400, { error: `${all.length} kinds is too many: the limit is 32` })
  if (all.some((k) => !/^[A-Za-z0-9._:/-]{1,64}$/.test(k))) return json(res, 400, { error: 'a kind has a character that is not allowed' })
  if (new Set(all).size !== all.length) return json(res, 400, { error: 'a kind is there two times' })
  row.allowed_kinds = { everyone: b.everyone, by_grant: b.by_grant }
  json(res, 200, { namespace: row.namespace, allowed_kinds: row.allowed_kinds })
})
on('DELETE', ALLOWED_KINDS, (req, res, m) => {
  const row = NAMESPACES.find((n) => n.namespace === decodeURIComponent(m[1]))
  if (!row) return json(res, 404, { error: 'namespace not pinned' })
  delete row.allowed_kinds
  json(res, 200, { namespace: row.namespace, allowed_kinds: null })
})

// handleNamespaceIndexesDetail's mock: GET .../namespaces/{ns}/indexes —
// the declaration joined with every group member's report, the namespace's
// head, and how far behind that head each member is. Unlike the listing
// summary, EVERY member is listed here, dead ones included (see
// cluster/pkg/api's namespaceIndexDetailMember doc comment). A member that
// reported nothing carries a REASON and no numbers at all — built_through,
// behind and epoch are omitted rather than sent as 0, because a printed 0
// reads as a fact.
on('GET', /^\/api\/v1\/cluster\/namespaces\/([^/]+)\/indexes$/, (req, res, m) => {
  const ns = decodeURIComponent(m[1])
  const row = NAMESPACES.find((n) => n.namespace === ns)
  if (!row) return json(res, 404, { error: 'namespace not pinned' })

  const declared = row.indexes || []
  const members = GROUP_INSTANCES[row.node_id] || []
  const head = row.head ?? null
  const indexes = declared.map((def) => ({
    ...def,
    members: members.map((mem) => {
      const report = indexReportOf(ns, def.name, mem, def.generation || 0)
      const cell = {
        instance_id: mem.instance_id, role: mem.role, status: mem.status,
        state: report.reported ? report.state : 'unreported', reported_at: mem.last_heartbeat,
      }
      if (report.reported) {
        cell.built_through = report.built_through
        cell.epoch = report.epoch
        if (report.error) cell.error = report.error
        const behind = indexRowsBehind(head, report.built_through)
        if (behind != null) cell.behind = behind
        return cell
      }

      cell.reason = report.reason
      if (report.reason === 'namespace_not_in_heartbeat') {
        cell.reported_namespaces = Object.keys(mem.sizes || {}).length
        cell.held_namespaces = mem.namespace_count
      }
      return cell
    }),
  }))

  json(res, 200, { namespace: ns, node_id: row.node_id, ...(head != null ? { head } : {}), indexes })
})

// MAX_MOVE_BATCH and the 400s below mirror cluster/pkg/api/namespacemove.go's
// moveRequestFromWire exactly, in its order: both tenancies, then the
// exactly-one-of rule, then the batch cap, then the grants vocabulary.
// Anything looser here would let the console pass a body the real
// directory refuses.
const MAX_MOVE_BATCH = 5000
const MAX_NOTE_LEN = 200

on('POST', /^\/api\/v1\/cluster\/namespaces\/move$/, async (req, res) => {
  if (pending504) {
    pending504 = false
    res.writeHead(504, { 'Content-Type': 'text/html' })
    res.end('<html><head><title>504 Gateway Time-out</title></head><body><center><h1>504 Gateway Time-out</h1></center></body></html>')
    return
  }
  if (!consoleEnabled) return json(res, 503, { error: 'namespace move is not enabled on this directory', code: 'console_credential_unset' })
  const body = await readBody(req)
  if ((body.note || '').length > MAX_NOTE_LEN) return json(res, 400, { error: 'note must be at most 200 characters' })
  if (!body.from_tenant || !body.to_tenant) return json(res, 400, { error: 'from_tenant and to_tenant are required' })
  // `req.All == (len(req.Namespaces) > 0)` — both or neither is a 400.
  if (!!body.all === ((body.namespaces || []).length > 0)) return json(res, 400, { error: 'exactly one of namespaces or all must be given' })
  if ((body.namespaces || []).length > MAX_MOVE_BATCH) return json(res, 400, { error: 'refuses more than 5,000 namespaces in one call' })
  if (body.grants != null && body.grants !== '' && body.grants !== 'map' && body.grants !== 'drop') {
    return json(res, 400, { error: 'grants must be "map" or "drop"' })
  }
  const dryRun = body.dry_run !== false
  const plan = planMove({ ...body, dry_run: dryRun })

  if (dryRun) return json(res, 200, plan)
  if (plan.totals.refused > 0) return json(res, 409, plan)

  const movedAt = new Date().toISOString()
  for (const item of plan.namespaces || []) {
    MOVES.push({
      id: 'audit-' + Math.random().toString(36).slice(2, 10), batch_id: plan.batch_id, namespace: item.namespace,
      from_tenant_id: TENANTS.find((t) => t.slug === body.from_tenant)?.id, to_tenant_id: TENANTS.find((t) => t.slug === body.to_tenant)?.id,
      from_tenant_slug: body.from_tenant, to_tenant_slug: body.to_tenant,
      from_owner_membership_id: item.old_owner ? liveMember(TENANTS.find((t) => t.slug === body.from_tenant)?.id, item.old_owner.username)?.id : null,
      to_owner_membership_id: item.new_owner ? liveMember(TENANTS.find((t) => t.slug === body.to_tenant)?.id, item.new_owner.username)?.id : null,
      from_scope: NAMESPACES.find((n) => n.namespace === item.namespace)?.scope || {},
      grants_before: [], grants_after: [], moved_by: 'console', note: body.note || '',
      moved_at: movedAt, reversed_at: null, reversed_by: null,
    })
    const ns = NAMESPACES.find((n) => n.namespace === item.namespace)
    if (ns) { ns.tenant_slug = body.to_tenant; ns.tenant_id = TENANTS.find((t) => t.slug === body.to_tenant)?.id }
  }
  json(res, 200, plan)
})

on('POST', /^\/api\/v1\/cluster\/namespaces\/move\/([^/]+)\/reverse$/, async (req, res, m) => {
  if (!consoleEnabled) return json(res, 503, { error: 'namespace move is not enabled on this directory', code: 'console_credential_unset' })
  const batchId = m[1]
  const rows = MOVES.filter((r) => r.batch_id === batchId)
  if (rows.length === 0) return json(res, 404, { error: 'unknown batch' })
  if (rows.some((r) => r.reversed_at)) return json(res, 409, { batch_id: batchId, namespaces: rows.map((r) => ({ namespace: r.namespace, refusal: 'already_reversed' })) })
  const now = new Date().toISOString()
  for (const r of rows) { r.reversed_at = now; r.reversed_by = 'console' }
  json(res, 200, { batch_id: batchId, namespaces: rows.map((r) => ({ namespace: r.namespace })), reversed_at: now })
})

on('GET', /^\/api\/v1\/cluster\/namespaces\/moves$/, (req, res) => {
  if (!consoleEnabled) return json(res, 503, { error: 'namespace move is not enabled on this directory', code: 'console_credential_unset' })
  json(res, 200, { count: MOVES.length, moves: [...MOVES].sort((a, b) => new Date(b.moved_at) - new Date(a.moved_at)) })
})

// Seed one already-completed, already-reversed batch so the history
// screenshot has something to show without driving the UI through a real
// move first.
{
  const seedRows = NAMESPACES.slice(500, 503)
  const batchId = newBatchId()
  const movedAt = new Date(Date.now() - 5 * 86400000).toISOString()
  const reversedAt = new Date(Date.now() - 4 * 86400000).toISOString()
  for (const ns of seedRows) {
    MOVES.push({
      id: 'audit-seed-' + ns.namespace, batch_id: batchId, namespace: ns.namespace,
      from_tenant_id: 't-dev', to_tenant_id: 't-qw', from_tenant_slug: 'dev.example', to_tenant_slug: 'quantumwake',
      from_owner_membership_id: 'm-dev-alice', to_owner_membership_id: 'm-qw-alice',
      from_scope: ns.scope, grants_before: [], grants_after: [],
      moved_by: 'console', note: 'pilot move, low-value namespace first',
      moved_at: movedAt, reversed_at: reversedAt, reversed_by: 'console',
    })
  }
  const seedRows2 = NAMESPACES.slice(600, 650)
  const batchId2 = newBatchId()
  const movedAt2 = new Date(Date.now() - 2 * 86400000).toISOString()
  for (const ns of seedRows2) {
    MOVES.push({
      id: 'audit-seed2-' + ns.namespace, batch_id: batchId2, namespace: ns.namespace,
      from_tenant_id: 't-dev', to_tenant_id: 't-qw', from_tenant_slug: 'dev.example', to_tenant_slug: 'quantumwake',
      from_owner_membership_id: 'm-dev-bob', to_owner_membership_id: 'm-qw-bob',
      from_scope: ns.scope, grants_before: [], grants_after: [],
      moved_by: 'console', note: '', moved_at: movedAt2, reversed_at: null, reversed_by: null,
    })
  }
}

// Two hidden levers the screenshot script uses; never real backend routes,
// and both live under /__mock__/ so they can never be mistaken for one.
//
//  console-enabled  the console_credential_unset (feature-not-enabled)
//                   state, without a second server process.
//  empty-tenancy    re-tenants everything OUT of a tenancy behind the
//                   console's back, which is what another operator (or a
//                   concurrent identical `all: true` call) does in the
//                   race the real backend answers with 200 and an EMPTY
//                   plan. It is the only way to reach that state from the
//                   UI, since a clean dry run is what unlocks the real run.
on('POST', /^\/__mock__\/console-enabled\/(true|false)$/, (req, res, m) => { consoleEnabled = m[1] === 'true'; json(res, 200, { console_enabled: consoleEnabled }) })
// gateway-timeout: the next move POST answers like the console's nginx
// does when a long batch outruns its proxy_read_timeout (180s) — a 504
// with an HTML body, NOT JSON. The transaction is still the directory's,
// so the console must say the outcome is unknown rather than "failed".
on('POST', /^\/__mock__\/gateway-timeout$/, (req, res) => { pending504 = true; json(res, 200, { armed: true }) })

// heal-group: a blocked group's best candidate catches up, exactly as it
// would in a live deployment the moment the ex-primary's process came back and
// re-fed it (RFC-0005 §14 point 4) — the next group-view read computes no
// `promotion_blocked` at all. It is the only way to reach the console's
// "healed while the override dialog was open" path from the UI, since a
// blocked group is by definition one nothing is advancing.
on('POST', /^\/__mock__\/heal-group\/([^/]+)$/, (req, res, m) => {
  const members = GROUP_INSTANCES[decodeURIComponent(m[1])] || []
  const primary = members.find((mm) => mm.role === 'PRIMARY')
  const candidate = members.find((mm) => mm.role === 'REPLICA' && mm.status === 'ACTIVE')
  if (!primary || !candidate) return json(res, 404, { error: 'no blocked group by that name' })

  candidate.marks = { ...primary.marks }
  candidate.written_total = primary.written_total
  json(res, 200, { healed: candidate.instance_id })
})

on('POST', /^\/__mock__\/empty-tenancy\/([^/]+)\/([^/]+)$/, (req, res, m) => {
  const from = TENANTS.find((t) => t.slug === decodeURIComponent(m[1]))
  const to = TENANTS.find((t) => t.slug === decodeURIComponent(m[2]))
  let moved = 0
  for (const ns of NAMESPACES) {
    if (ns.tenant_id !== from?.id) continue
    ns.tenant_id = to.id; ns.tenant_slug = to.slug; moved++
  }
  json(res, 200, { moved })
})

// ---- RFC-0036: move a namespace to another group ------------------------
//
// A fake of the directory's transfer routes. A transfer advances one state
// every 2 s: checking, copying, comparing, switching, done. At `done` the
// namespace's group changes. The dry run refuses for the same group, a group
// that is not ACTIVE (the mock's "cordoned"), and a namespace that already
// has a transfer that runs. MOCK_TRANSFER_FAIL=1 makes each transfer fail
// while copying, to see the error line.
const TRANSFERS = new Map() // id -> transfer
const TRANSFER_ORDER = ['checking', 'copying', 'comparing', 'switching', 'done']
const transferFinal = (st) => ['done', 'failed', 'cancelled'].includes(st)
const transferLive = (ns) => [...TRANSFERS.values()].find((t) => t.namespace === ns && !transferFinal(t.state))
let transferSeq = 0

setInterval(() => {
  for (const t of TRANSFERS.values()) {
    if (transferFinal(t.state)) continue
    const now = new Date().toISOString()
    t.updated_at = now
    if (t.cancel_requested) { t.state = 'cancelled'; t.finished_at = now; continue }
    if (process.env.MOCK_TRANSFER_FAIL && t.state === 'copying') {
      t.state = 'failed'; t.error = 'the new group ran out of disk space'; t.finished_at = now
      continue
    }
    t.state = TRANSFER_ORDER[TRANSFER_ORDER.indexOf(t.state) + 1]
    if (t.state === 'copying') t.head = 1_000_000
    if (t.state !== 'done') continue
    t.finished_at = now
    const row = NAMESPACES.find((n) => n.namespace === t.namespace)
    if (row) row.node_id = t.target_group
  }
}, 2000)

on('POST', /^\/api\/v1\/cluster\/namespaces\/([^/]+)\/transfers$/, async (req, res, m) => {
  const ns = decodeURIComponent(m[1])
  const row = NAMESPACES.find((n) => n.namespace === ns)
  if (!row) return json(res, 404, { error: 'namespace not pinned' })
  const b = await readBody(req)
  const target = ALL_GROUPS.find((g) => g.id === b.target_group)
  if (!target) return json(res, 400, { error: 'target_group names no group' })
  if (transferLive(ns)) return json(res, 409, { error: 'a transfer of this namespace runs', code: 'transfer_running' })

  const reasons = []
  if (target.id === row.node_id) reasons.push({ code: 'same_group', message: 'The namespace is in this group already.' })
  if (target.status !== 'ACTIVE' || target.id === 'group-d') reasons.push({ code: 'target_cordoned', message: `The group ${target.id} is cordoned. It takes no new namespaces.` })
  const check = {
    ok: reasons.length === 0, refusals: reasons, namespace: ns, source_group: row.node_id, target_group: target.id,
    size_known: true, size_bytes: (row.head ?? 0) * 180, needed_bytes: Math.ceil((row.head ?? 0) * 180 * 1.2),
    ...(target.id === 'group-c' ? {} : { target_free_bytes: 40 * 1024 ** 3 }),
  }
  // The directory's shape: the dry run is the default; answers wrap the check.
  if (b.dry_run !== false) return json(res, 200, { dry_run: true, check })
  if (!check.ok) return json(res, 409, { dry_run: false, check })

  const now = new Date().toISOString()
  const t = {
    id: `tr-${++transferSeq}`, namespace: ns, kind: 'move', source_group: row.node_id, target_group: target.id,
    state: 'checking', head: null, error: '', created_by: 'operator', created_at: now, updated_at: now, finished_at: null,
  }
  TRANSFERS.set(t.id, t)
  json(res, 202, { dry_run: false, check, transfer: t })
})

on('GET', /^\/api\/v1\/cluster\/namespaces\/([^/]+)\/transfers$/, (req, res, m) => {
  const ns = decodeURIComponent(m[1])
  if (!NAMESPACES.some((n) => n.namespace === ns)) return json(res, 404, { error: 'namespace not pinned' })
  const list = [...TRANSFERS.values()].filter((t) => t.namespace === ns).sort((a, b) => b.created_at.localeCompare(a.created_at) || b.id.localeCompare(a.id))
  json(res, 200, { transfers: list })
})

on('GET', /^\/api\/v1\/cluster\/transfers\/([^/]+)$/, (req, res, m) => {
  const t = TRANSFERS.get(decodeURIComponent(m[1]))
  if (!t) return json(res, 404, { error: 'no such transfer' })
  json(res, 200, t)
})

on('POST', /^\/api\/v1\/cluster\/transfers\/([^/]+)\/cancel$/, (req, res, m) => {
  const t = TRANSFERS.get(decodeURIComponent(m[1]))
  if (!t) return json(res, 404, { error: 'no such transfer' })
  if (transferFinal(t.state) || t.state === 'switching') return json(res, 409, { error: `a transfer in state ${t.state} cannot be cancelled` })
  // Like the directory: the route marks the transfer; the worker ends it.
  t.cancel_requested = true; t.updated_at = new Date().toISOString()
  json(res, 202, t)
})

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url, `http://localhost:${PORT}`)
  for (const r of routes) {
    if (r.method !== req.method) continue
    const m = url.pathname.match(r.re)
    if (!m) continue
    try { await r.fn(req, res, m, url) } catch (e) { json(res, 500, { error: String(e) }) }
    return
  }
  json(res, 404, { error: 'not found (mock)' })
})

// MOCK_HOST=127.0.0.1 keeps the mock on this machine only.
server.listen(PORT, process.env.MOCK_HOST, () => console.log(`[mock] statefs directory fake listening on :${PORT} — ${NAMESPACES.length} namespaces, ${TENANTS.length} tenants, ${GROUPS.length} groups`))
