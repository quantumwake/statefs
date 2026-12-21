// accessPaths.js — the access paths of a seat, and of a namespace (RFC-0039
// §6.3 Routes: GET /api/v1/tenant/access/seat and …/access/namespace).
//
// The directory answers, for each (seat, namespace) pair, the effective
// grant and every ROUTE that leads to it: owner, administrator, sponsor,
// an operator pin (open to the organization), a direct grant, a team grant,
// a join. A route can be `replaced` (a team grant under a direct grant):
// it is shown, dashed, because it says what the seat would get without the
// direct grant. This module only shapes that answer for the screen; it
// decides nothing about access. The directory is the one rule set.
//
//   seatGraph(username, items)    view A: seat → routes → namespaces
//   namespaceGraph(ns, items)     view C: seats → routes → namespace

import tailwind from '../../tailwind.config.js'

// ROUTES: each route type's words and colour token (tailwind midnight).
export const ROUTES = {
  owner: { label: 'owner', tone: 'success-bright' },
  admin: { label: 'administrator', tone: 'accent-bright' },
  sponsor: { label: 'sponsor', tone: 'electric' },
  operator_pin: { label: 'open to the organization', tone: 'text-muted' },
  direct: { label: 'set for this member', tone: 'info-bright' },
  team: { label: 'team', tone: 'warning-bright' },
  join: { label: 'joined', tone: 'text-label' },
}
const palette = tailwind.theme.extend.colors.midnight

// routeColor: the one colour rule for a route, in the list, the legend and
// the graph. A type this console does not know gets the muted colour.
export const routeColor = (type) => palette[ROUTES[type]?.tone] || palette['text-muted']

// replacedColor: the one colour of a route that does not count, for the
// dashed edge and its legend entry.
export const replacedColor = palette['text-subdued']

// noneColor: the colour of a direct none, for its dashed edge and legend entry.
export const noneColor = palette.danger

// kindWord: "post.decision" → "decision".
export const kindWord = (k) => String(k).replace(/^post\./, '')

// routeLabel: the words on a route's card.
// A type this console does not know keeps its own name, so it is never
// mistaken for a direct grant.
export function routeLabel(r) {
  if (r.type === 'team') return `team ${r.team}`
  if (r.type === 'sponsor') return r.via ? `sponsor of ${r.via}` : 'sponsor'
  if (!ROUTES[r.type]) return `other route (${r.type})`
  return ROUTES[r.type].label
}

// replacedNote: why a route does not count. Only a direct grant replaces
// a team grant today (RFC-0039 §6.3 rule 3); any other replaced route
// says only that it is replaced.
export function replacedNote(item, r) {
  if (!r.replaced) return ''
  const direct = (item.routes || []).some((x) => x.type === 'direct' && !x.replaced)
  return r.type !== 'direct' && direct ? '(replaced by what is set for this member)' : '(replaced)'
}

// NONE_WORDS: a direct grant of access none. It takes the seat out of what
// its teams give (RFC-0039 §6.3 rule 3).
export const NONE_WORDS = 'no access (overrides teams)'

// routeWords: what one route gives: "write · decision", "read".
export function routeWords(r) {
  if (r.access === 'none') return NONE_WORDS
  const kinds = r.access === 'write' && r.kinds?.length ? ' · ' + r.kinds.map(kindWord).join(', ') : ''
  return `${r.access}${kinds}`
}

// effectiveWords: what the seat gets in the end. kinds is the ticket's
// list, or null when the namespace has no rules (then any kind goes).
export function effectiveWords(eff) {
  if (!eff?.access) return 'no access'
  if (eff.access !== 'write' || !Array.isArray(eff.kinds)) return eff.access
  return `${eff.access} · ${eff.kinds.length ? eff.kinds.map(kindWord).join(', ') : 'no kinds'}`
}

// effectiveShort: effectiveWords for a card: at most two kinds, then a
// count ("write · comment, question +8"). The list shows them all.
export function effectiveShort(eff) {
  if (!eff?.access || eff.access !== 'write' || !Array.isArray(eff.kinds) || eff.kinds.length <= 3) return effectiveWords(eff)
  return `write · ${eff.kinds.slice(0, 2).map(kindWord).join(', ')} +${eff.kinds.length - 2}`
}

// routeKey: one card per route on a seat's graph; on a namespace's graph,
// a team or a direct route is per team or per seat.
const routeKey = (r) => `r:${r.type}:${r.team || r.via || ''}`

const NODE = { seat: { width: 220, height: 52 }, route: { width: 210, height: 52 }, namespace: { width: 280, height: 52 } }
const at = { x: 0, y: 0 }

function edge(id, source, target, r, label) {
  return {
    id, source, target,
    data: { route: r.type, replaced: !!r.replaced, ...(r.access === 'none' ? { none: true } : {}), label, animation: 'none' },
  }
}

// count: "50 namespaces", or "50+ namespaces" when more pages exist.
const count = (n, word, more) => `${n}${more ? '+' : ''} ${word}${n === 1 && !more ? '' : 's'}`

// seatGraph: view A. more: the answer has more pages than these items.
export function seatGraph(username, items = [], more = false) {
  const seat = `s:${username}`
  const nodes = [{ id: seat, type: 'seat', position: at, ...NODE.seat, data: { label: username, root: true, sub: count(items.length, 'namespace', more) } }]
  const edges = []
  const cards = new Map() // route card id -> does every route behind it not count?
  const nones = new Set() // route cards of a direct none
  for (const it of items) {
    const ns = `n:${it.namespace}`
    nodes.push({ id: ns, type: 'namespace', position: at, ...NODE.namespace, data: { label: it.display_name || it.namespace, kind: it.kind, sub: effectiveShort(it.effective), access: it.effective?.access } })
    for (const r of it.routes || []) {
      const rid = routeKey(r)
      if (!cards.has(rid)) nodes.push({ id: rid, type: 'route', position: at, ...NODE.route, data: { route: r.type, label: routeLabel(r) } })
      cards.set(rid, (cards.get(rid) ?? true) && !!r.replaced)
      if (r.access === 'none') nones.add(rid)
      edges.push(edge(`${rid}>${ns}`, rid, ns, r, r.replaced ? `${routeWords(r)} · replaced` : routeWords(r)))
    }
  }
  for (const [rid, replaced] of cards) edges.push(edge(`${seat}>${rid}`, seat, rid, { type: rid.split(':')[1], replaced, access: nones.has(rid) ? 'none' : undefined }))
  return { nodes, edges }
}

// namespaceGraph: view C.
export function namespaceGraph(namespace, items = [], label = '', more = false) {
  const target = `n:${namespace}`
  const nodes = [{ id: target, type: 'namespace', position: at, ...NODE.namespace, data: { label: label || namespace, root: true, sub: `${count(items.length, 'member', more)} can open it` } }]
  const edges = []
  const routes = new Set()
  for (const it of items) {
    const seat = `s:${it.username}`
    nodes.push({ id: seat, type: 'seat', position: at, ...NODE.seat, data: { label: it.username, kind: it.member_kind, admin: it.is_admin, sub: effectiveShort(it.effective) } })
    for (const r of it.routes || []) {
      const shared = r.type === 'team' || r.type === 'admin' || r.type === 'operator_pin'
      const rid = shared ? routeKey(r) : `${routeKey(r)}:${it.username}`
      if (!routes.has(rid)) {
        routes.add(rid)
        nodes.push({ id: rid, type: 'route', position: at, ...NODE.route, data: { route: r.type, label: routeLabel(r), sub: r.type === 'team' || r.type === 'direct' ? routeWords(r) : '' } })
        edges.push(edge(`${rid}>${target}`, rid, target, { ...r, replaced: false }))
      }
      edges.push(edge(`${seat}>${rid}`, seat, rid, r, r.replaced ? 'replaced' : undefined))
    }
  }
  return { nodes, edges }
}

// teamGraph: the identity graph centred on one team (RFC-0039): its seats at
// the left, the team, then the namespaces that it has grants on, each edge
// saying the access. `seatKind(username)` gives person, agent or service;
// `nsName(id)` and `nsKind(id)` the words and the kind of a namespace.
export function teamGraph(team, { seatKind = () => '', nsName = (id) => id, nsKind = () => '' } = {}) {
  const seats = team?.seats || []
  const grants = team?.grants || []
  const root = `t:${team?.name}`
  const nodes = [{ id: root, type: 'route', position: at, ...NODE.route, data: { route: 'team', label: `team ${team?.name}`, root: true, sub: `${count(seats.length, 'member')} · ${count(grants.length, 'namespace')}` } }]
  const edges = []
  for (const u of seats) {
    nodes.push({ id: `s:${u}`, type: 'seat', position: at, ...NODE.seat, data: { label: u, kind: seatKind(u), sub: '' } })
    edges.push(edge(`s:${u}>${root}`, `s:${u}`, root, { type: 'team', replaced: false }))
  }
  for (const g of grants) {
    const words = routeWords({ access: g.access, kinds: g.kinds })
    nodes.push({ id: `n:${g.namespace}`, type: 'namespace', position: at, ...NODE.namespace, data: { label: nsName(g.namespace), kind: nsKind(g.namespace), sub: words, access: g.access } })
    edges.push(edge(`${root}>n:${g.namespace}`, root, `n:${g.namespace}`, { type: 'team', replaced: false }, words))
  }
  return { nodes, edges }
}

// sortItems: write before read, then by name, so the list reads the same
// in every answer page.
export function sortItems(items, key) {
  const rank = (it) => (it.effective?.access === 'write' ? 0 : 1)
  return [...items].sort((a, b) => rank(a) - rank(b) || String(a[key]).localeCompare(String(b[key])))
}
