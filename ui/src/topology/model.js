// model.js — the cluster as a graph: pure functions, no React.
//
// The operator console draws the cluster as three levels:
//
//   directory  the cluster's own node; it routes every namespace to a group
//     └─ group     a replication group (a node_id), drawn as a frame that folds
//          ├─ member      one instance: the primary, and its replicas
//          └─ namespaces  what the group holds (an optional layer)
//
// Edges carry the facts an operator reads off the picture:
//
//   route        directory → group. Its colour is the group's status.
//   replication  primary → replica. Particles run along it while the
//                primary takes writes (faster for more rows a second). Its
//                colour and label are the replica's lag in rows.
//   serves       primary → the group's namespaces, so that "what depends on
//                this member" (the hover trace) includes the data it serves.
//
// Node ids: the directory is DIRECTORY_ID, a group is its node_id, a member
// is its instance_id, the namespace layer of a group is `ns:<node_id>`.
// Positions are not set here: the canvas lays the graph out
// (TopologyGraph.jsx). Sizes are, so that a layout can run before the
// browser has measured anything.

import { alignEdges } from '../graphkit/layouts'

export const DIRECTORY_ID = '__cluster__'

// The topology reads top to bottom: directory, groups, members. In the
// layouts with a direction an edge leaves its source at the bottom and
// enters its target at the top (graphkit alignEdges).
export const DIRECTION = 'TB'
export const topologyEnds = (edges, choice) => alignEdges(edges, choice, DIRECTION)

export const SIZE = {
  directory: { width: 232, height: 68 },
  member: { width: 208, height: 66 },
  namespaces: { width: 208 },
}

// The namespace layer shows the largest few namespaces of a group; the
// rest is a count.
export const NAMESPACE_ROWS = 4

// A group with more lag than this is behind; with more than LAG_FAR it is
// far behind. GroupsPanel's switchover dialog uses the same 10,000 rows.
export const LAG_NEAR = 1
export const LAG_FAR = 10_000

// Fold every group once the cluster has more groups than this: 50 open
// frames do not fit on a screen, 50 folded chips do.
export const FOLD_AT = 12

const ALIVE = (m) => m.status !== 'DEAD'

// primaryOf is the group's live primary, or null when it has none.
export function primaryOf(instances) {
  return (instances || []).find((m) => m.role === 'PRIMARY' && ALIVE(m)) || null
}

// memberSizes is a member's footprint: the uncapped totals when the member
// reports them (sizes_total, namespace_count), else the sum of its per
// namespace detail map (older members).
export function memberSizes(m) {
  if (!m) return { rows: 0, bytes: 0, count: 0 }
  if (m.sizes_total) {
    return { rows: m.sizes_total.rows || 0, bytes: m.sizes_total.total_bytes || 0, count: m.namespace_count || 0 }
  }
  let rows = 0
  let bytes = 0
  let count = 0
  for (const ns in m.sizes || {}) {
    rows += m.sizes[ns].rows || 0
    bytes += m.sizes[ns].total_bytes || 0
    count++
  }
  return { rows, bytes, count }
}

// lagOf is how many rows a member is behind its group's head (the most
// written by any live member).
export function lagOf(member, instances) {
  const head = Math.max(0, ...(instances || []).filter(ALIVE).map((m) => m.written_total || 0))
  return Math.max(0, head - (member.written_total || 0))
}

// lagTone names the state a lag is in: 'ok' (caught up), 'near' or 'far'.
export function lagTone(lag) {
  if (lag >= LAG_FAR) return 'far'
  if (lag >= LAG_NEAR) return 'near'
  return 'ok'
}

// statusTone names the state of a group or member status word.
export function statusTone(status) {
  if (status === 'ACTIVE') return 'ok'
  if (status === 'DRAINING' || status === 'SUSPECT') return 'warn'
  return 'bad'
}

// flowRates is rows written a second per instance, from two readings of
// written_total. `prev` and the result are { at, rows: { id: n }, rates }.
export function flowRates(prev, groups, now) {
  const rows = {}
  for (const g of Object.values(groups || {})) {
    for (const m of g.instances || []) rows[m.instance_id] = m.written_total || 0
  }
  const rates = {}
  if (!prev) return { at: now, rows, rates }

  const dt = (now - prev.at) / 1000
  if (dt <= 0) return { at: now, rows, rates: prev.rates || {} }
  for (const id in rows) {
    if (prev.rows[id] == null) continue
    rates[id] = Math.max(0, (rows[id] - prev.rows[id]) / dt)
  }
  return { at: now, rows, rates }
}

// particleSpeed maps rows a second to canvas px a second: a quiet primary
// still visibly moves, a busy one does not blur (log scale, 40–260).
export function particleSpeed(rate) {
  if (!(rate > 0)) return 0
  return Math.round(Math.min(260, 40 + 36 * Math.log10(1 + rate)))
}

export function compact(n) {
  const v = Number(n) || 0
  if (v >= 1e9) return `${(v / 1e9).toFixed(1)}B`
  if (v >= 1e6) return `${(v / 1e6).toFixed(1)}M`
  if (v >= 1e4) return `${Math.round(v / 1e3)}k`
  return v.toLocaleString()
}

const groupSummary = (node, view, counts) => {
  const instances = view?.instances || []
  const primary = primaryOf(instances)
  const canon = memberSizes(primary || instances[0])
  const lags = instances.filter((m) => m !== primary && ALIVE(m)).map((m) => lagOf(m, instances))
  return {
    label: node.node_id,
    status: node.status,
    term: view?.term ?? '—',
    states: (counts && counts[node.node_id]) || 0,
    namespaces: canon.count,
    rows: canon.rows,
    bytes: canon.bytes,
    members: instances.length,
    down: instances.filter((m) => !ALIVE(m) || m.status !== 'ACTIVE').length,
    leaderless: instances.length > 0 && !primary,
    worstLag: lags.length ? Math.max(...lags) : 0,
    baseUrl: node.base_url || '',
  }
}

// buildTopology turns the console's polled state into kgraph nodes and edges.
//
//   nodes      GET /cluster/nodes (one per group)
//   groups     { node_id: GET /cluster/groups/{id}/instances }
//   counts     states per group (GET /cluster/stats)
//   rates      rows a second per instance (flowRates)
//   namespaces { node_id: { count, top: [{ namespace, label, rows, bytes }] } }
//              — the namespace layer; omit it to leave the layer off
export function buildTopology({ nodes, groups, counts, rates, namespaces } = {}) {
  const list = Array.isArray(nodes) ? nodes : []
  const out = { nodes: [], edges: [] }

  out.nodes.push({
    id: DIRECTORY_ID, type: 'directory', position: { x: 0, y: 0 }, ...SIZE.directory,
    data: { label: 'directory', groups: list.length, down: list.filter((n) => n.status !== 'ACTIVE').length },
  })

  for (const node of list) {
    const gid = node.node_id
    const view = groups?.[gid]
    const instances = view?.instances || []
    const summary = groupSummary(node, view, counts)
    const primary = primaryOf(instances)
    const ingest = primary ? rates?.[primary.instance_id] || 0 : 0

    out.nodes.push({ id: gid, type: 'group', position: { x: 0, y: 0 }, data: { ...summary, ingest } })
    out.edges.push({
      id: `route:${gid}`, source: DIRECTORY_ID, target: gid,
      data: { kind: 'route', tone: statusTone(node.status), animation: node.status === 'ACTIVE' ? 'none' : 'dash' },
    })

    for (const m of instances) {
      const sizes = memberSizes(m)
      const lag = m === primary ? 0 : lagOf(m, instances)
      out.nodes.push({
        id: m.instance_id, type: 'member', parentId: gid, position: { x: 0, y: 0 }, ...SIZE.member,
        data: {
          id: m.instance_id, group: gid, role: m.role, status: m.status, lag,
          rows: sizes.rows || m.written_total || 0, bytes: sizes.bytes,
          heartbeat: m.last_heartbeat || null, baseUrl: m.base_url || '',
          rate: rates?.[m.instance_id] || 0,
          tier: m.maintenance?.tier ? `${m.maintenance.tier.bucket}/${m.maintenance.tier.prefix}` : '',
        },
      })
      if (!primary || m === primary || !ALIVE(m)) continue

      const speed = particleSpeed(ingest)
      out.edges.push({
        id: `repl:${m.instance_id}`, source: primary.instance_id, target: m.instance_id,
        data: {
          kind: 'replication', lag, tone: lagTone(lag), rate: ingest,
          label: lag > 0 ? `${compact(lag)} behind` : undefined,
          animation: speed > 0 ? { kind: 'particles', speed, count: ingest > 500 ? 3 : 2 } : 'none',
        },
      })
    }

    const layer = namespaces?.[gid]
    if (!layer) continue
    const shown = (layer.top || []).slice(0, NAMESPACE_ROWS)
    const nsId = `ns:${gid}`
    out.nodes.push({
      id: nsId, type: 'namespaces', parentId: gid, position: { x: 0, y: 0 },
      width: SIZE.namespaces.width, height: 34 + 20 * Math.max(1, shown.length) + (layer.count > shown.length ? 18 : 0),
      data: { group: gid, count: layer.count ?? shown.length, top: shown },
    })
    if (primary) {
      out.edges.push({ id: `serves:${gid}`, source: primary.instance_id, target: nsId, data: { kind: 'serves', animation: 'none', dash: '3 4' } })
    }
  }

  return out
}

// namespaceLayer is what the namespace layer draws: the group's namespace
// count and its largest few by bytes. The count is the TOTAL of the paged
// listing (one row requested, so the cost does not grow with the group);
// the largest few come from the primary's `sizes` map, which the console
// already holds from its 2 s group read. That map is capped by the member's
// heartbeat, so on a very large group "largest" means largest among those
// it reports. Names are the namespace ids: the display name is only on the
// listing rows, which this layer no longer fetches.
export function namespaceLayer({ total, sizes }) {
  const rows = Object.entries(sizes || {}).map(([namespace, n]) => ({
    namespace, label: namespace, rows: n.rows || 0, bytes: n.total_bytes || 0, tenant: '',
  }))
  rows.sort((a, b) => b.bytes - a.bytes || b.rows - a.rows || a.namespace.localeCompare(b.namespace))
  return { count: total ?? rows.length, top: rows.slice(0, NAMESPACE_ROWS) }
}

// structureKey changes when the graph's shape changes (a group or member
// appears or leaves, the namespace layer is switched), not when a number in
// it does. The canvas re-runs its layout on a new key only.
export function structureKey(graph) {
  return graph.nodes.map((n) => `${n.id}<${n.parentId || ''}`).sort().join('|')
}

// A cluster of a few groups reads best top to bottom. More groups than
// that read best as a grid shaped like the screen, with the groups that
// need attention first: in one row (layered) or one ring (concentric),
// even 7 open groups or 50 folded chips are too small to read.
export const GRID_AT = 5
export const defaultLayout = (groups) => (groups >= GRID_AT ? 'grid' : 'layered')

// attentionRank orders the grid: the directory, then groups that are not
// active, have no primary or have a lagging replica, then the rest by name.
export function attentionRank(nodes) {
  const score = (n) => {
    if (n.type === 'directory') return -1
    const d = n.data || {}
    if (d.status && d.status !== 'ACTIVE') return 0
    if (d.leaderless) return 1
    if (d.worstLag > 0) return 2
    return 3
  }
  const rank = new Map(nodes.map((n) => [n.id, score(n)]))
  return (a, b) => (rank.get(a.id) ?? 4) - (rank.get(b.id) ?? 4) || a.id.localeCompare(b.id)
}

