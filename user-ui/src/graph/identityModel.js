// identityModel.js — the organization as a graph: pure functions, no React.
//
// The identity graph (RFC-0012) draws the organization the way the
// operator console draws the cluster (ui/src/topology): one node at the
// root, frames that fold around it, the data last.
//
//   organization   the root node (the topology's Directory)
//     ├─ team        a frame round its seats (RFC-0039); folds to a chip
//     │    └─ member     a seat: a person, a service or an agent
//     │         ├─ credential   its password, keys and enrollments (when open)
//     │         └─ sessions     how many tokens are live (when open)
//     └─ member      a seat in no team hangs off the organization itself
//   namespaces     the organization's namespaces, a count, reached through
//                  the seats' and the teams' access
//
// A frame holds each node once, so a seat in several teams sits in the
// first of them by name, and an "also in" edge joins it to each other one
// that is drawn. A team is drawn when it is the first team of a seat: one
// with no seats, or whose every seat sits in another team first, has
// nothing to frame (the member's tooltip still names all its teams).
//
// Edges carry what a person reads off the picture:
//
//   seat       organization → team, organization → a seat in no team
//   cred       member → credential
//   session    member → sessions
//   grant      member → namespaces, labelled in the inspector's words
//              ("owns 2 · granted 1 (1 read)")
//   teamGrant  team → namespaces, labelled the same way
//   alsoIn     member → another team of the seat
//   holds      organization → namespaces, only when no access edge reaches
//              them (so the namespaces still sit in the picture's flow)
//
// Node ids: the organization is ORG_ID, the namespaces node NS_ID, a team
// `team:<name>`, a member `m:<membership id>`, a credential `a:<id>`, a
// sessions node `s:<membership id>`. Positions are not set here: the
// canvas lays the graph out (IdentityGraph.jsx). Sizes are, so a layout
// can run before the browser has measured anything.
import { liveTeam } from '../lib/seated'
import { seated } from '../lib/seated'
import { grantedTotal, holdsAnything, ownershipWords } from './ownership'

export const ORG_ID = 't'
export const NS_ID = 'n:all'
export const SIZE = { width: 268, height: 58 }

const at = { x: 0, y: 0 }
export const teamId = (name) => `team:${name}`
export const memberId = (id) => `m:${id}`

// Beyond these the organization is DENSE: the team frames start folded.
export const DENSE_MEMBERS = 8
export const DENSE_CREDENTIALS = 24
export const isDense = (g) => (g?.members?.length || 0) > DENSE_MEMBERS || (g?.authenticators?.length || 0) > DENSE_CREDENTIALS

// The kinds of seat. A member of an unknown kind is drawn as a person.
export const KINDS = ['person', 'service', 'agent']
export const kindOf = (m) => (KINDS.includes(m.kind) ? m.kind : 'person')

// orderMembers: you first, then admins, then by name, so the eye finds
// itself and the seats that matter first.
export function orderMembers(members, viewer) {
  const rank = (m) => (m.username === viewer?.username ? 0 : m.is_admin ? 1 : 2)
  return [...members].sort((a, b) => rank(a) - rank(b) || a.username.localeCompare(b.username))
}

// teamsOf maps each member id to the names of its teams, sorted: the
// first is the frame it sits in. Teams name their seats by username.
export function teamsOf(teams, members) {
  const byUser = new Map(members.map((m) => [m.username, m.id]))
  const out = new Map()
  const sorted = [...(teams || [])].sort((a, b) => a.name.localeCompare(b.name))
  for (const t of sorted) {
    for (const u of t.seats || []) {
      const id = byUser.get(u)
      if (!id) continue
      out.set(id, [...(out.get(id) || []), t.name])
    }
  }
  return out
}

// accessCounts is a team's grants as {read, write}, for ownershipWords.
const accessCounts = (grants) => ({
  read: (grants || []).filter((g) => g.access === 'read').length,
  write: (grants || []).filter((g) => g.access === 'write').length,
})

// buildIdentity turns the console's identity graph into kgraph nodes and
// edges.
//
//   g      GET /api/v1/tenant/graph (members, authenticators, counts, viewer)
//   teams  GET /api/v1/tenant/teams (omit it when the directory has none)
//   open   the member ids whose credentials and sessions are shown
export function buildIdentity({ g, teams, open } = {}) {
  const out = { nodes: [], edges: [] }
  const viewer = g?.viewer || {}
  const members = orderMembers(g?.members || [], viewer)
  const creds = g?.authenticators || []
  const owned = g?.owned_counts || {}
  const granted = g?.granted_counts || {}
  const live = g?.session_counts || {}
  const homes = teamsOf(teams, members)
  const edge = (id, source, target, kind, data = {}) => out.edges.push({ id, source, target, data: { kind, ...data } })

  out.nodes.push({
    id: ORG_ID, type: 'org', position: at, ...SIZE,
    data: { label: g?.tenant?.slug || 'organization', members: seated(members).length, namespaces: g?.namespace_count || 0, admin: !!viewer.is_admin },
  })

  const framed = new Set([...homes.values()].map((names) => names[0]))
  for (const t of [...(teams || [])].sort((a, b) => a.name.localeCompare(b.name))) {
    if (!framed.has(t.name)) continue
    out.nodes.push({
      id: teamId(t.name), type: 'frame', position: at,
      data: { kind: 'team', label: t.name, seats: liveTeam(t, g?.members).seats.length, grants: (t.grants || []).length },
    })
    edge(`seat:${t.name}`, ORG_ID, teamId(t.name), 'seat')
    const counts = accessCounts(t.grants)
    if (!grantedTotal(counts)) continue
    edge(`tg:${t.name}`, teamId(t.name), NS_ID, 'teamGrant', { label: ownershipWords(0, counts) })
  }

  for (const m of members) {
    const names = homes.get(m.id) || []
    const parentId = names.length ? teamId(names[0]) : undefined
    const mid = memberId(m.id)
    const mine = creds.filter((a) => a.identity_id === m.identity_id)
    const expanded = !!open?.has(m.id)
    out.nodes.push({
      id: mid, type: 'member', ...(parentId ? { parentId } : {}), position: at, ...SIZE,
      data: {
        ...m, kind: kindOf(m), self: m.username === viewer.username, teams: names,
        creds: mine.length, live: live[m.id] || 0, open: expanded,
        owns: owned[m.id] || 0, granted: grantedTotal(granted[m.id]),
        canAct: !!viewer.is_admin || m.username === viewer.username,
      },
    })
    if (!parentId) edge(`seat:m:${m.id}`, ORG_ID, mid, 'seat')
    for (const other of names.slice(1).filter((n) => framed.has(n))) edge(`also:${m.id}:${other}`, mid, teamId(other), 'alsoIn')
    if (holdsAnything(owned[m.id], granted[m.id])) {
      edge(`grant:${m.id}`, mid, NS_ID, 'grant', { label: ownershipWords(owned[m.id], granted[m.id]), member: m.id })
    }
    if (!expanded) continue

    for (const a of mine) {
      out.nodes.push({ id: `a:${a.id}`, type: 'credential', ...(parentId ? { parentId } : {}), position: at, ...SIZE, data: { ...a, member: m.id } })
      edge(`cred:${a.id}`, mid, `a:${a.id}`, 'cred')
    }
    if (!live[m.id]) continue
    out.nodes.push({ id: `s:${m.id}`, type: 'sessions', ...(parentId ? { parentId } : {}), position: at, ...SIZE, data: { memberId: m.id, count: live[m.id] } })
    edge(`session:${m.id}`, mid, `s:${m.id}`, 'session')
  }

  out.nodes.push({ id: NS_ID, type: 'namespaces', position: at, ...SIZE, data: { count: g?.namespace_count || 0 } })
  if (!out.edges.some((e) => e.target === NS_ID)) edge('holds', ORG_ID, NS_ID, 'holds')
  return out
}

// nodeOf is the node a selection of the console's inspector stands for,
// or null when the canvas does not draw it.
export function nodeOf(sel) {
  if (!sel) return null
  switch (sel.type) {
    case 'tenant': return ORG_ID
    case 'namespaces': return NS_ID
    case 'team': return teamId(sel.id)
    case 'member': return memberId(sel.id)
    case 'credential': return `a:${sel.id}`
    case 'sessions': return `s:${sel.id}`
    default: return null
  }
}

// selectionOf is what the inspector opens for a node: the inverse of nodeOf.
export function selectionOf(node) {
  if (!node) return null
  const d = node.data || {}
  if (node.id === ORG_ID) return { type: 'tenant' }
  if (node.id === NS_ID) return { type: 'namespaces' }
  if (node.type === 'frame') return { type: 'team', id: d.label }
  if (node.type === 'member') return { type: 'member', id: d.id }
  if (node.type === 'credential') return { type: 'credential', id: d.id }
  if (node.type === 'sessions') return { type: 'sessions', id: d.memberId }
  return null
}

// structureKey changes when the graph's shape changes (a node appears or
// leaves, or moves to another frame), not when a number in it does. The
// canvas lays the graph out again on a new key only.
export function structureKey(graph) {
  return graph.nodes.map((n) => `${n.id}<${n.parentId || ''}`).sort().join('|')
}
