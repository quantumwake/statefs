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

// ROUTES: each route type's words and colour token (tailwind midnight).
export const ROUTES = {
  owner: { label: 'owner', tone: 'success-bright' },
  admin: { label: 'administrator', tone: 'accent-bright' },
  sponsor: { label: 'sponsor', tone: 'electric' },
  operator_pin: { label: 'open to the organization', tone: 'text-muted' },
  direct: { label: 'direct grant', tone: 'info-bright' },
  team: { label: 'team', tone: 'warning-bright' },
  join: { label: 'joined', tone: 'text-label' },
}
const known = (t) => (ROUTES[t] ? t : 'direct')

// kindWord: "post.decision" → "decision".
export const kindWord = (k) => String(k).replace(/^post\./, '')

// routeLabel: the words on a route's card.
export function routeLabel(r) {
  if (r.type === 'team') return `team ${r.team}`
  if (r.type === 'sponsor') return r.via ? `sponsor of ${r.via}` : 'sponsor'
  return ROUTES[known(r.type)].label
}

// routeWords: what one route gives: "write · decision", "read".
export function routeWords(r) {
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
const routeKey = (r) => `r:${known(r.type)}:${r.team || r.via || ''}`

const NODE = { seat: { width: 220, height: 52 }, route: { width: 210, height: 52 }, namespace: { width: 280, height: 52 } }
const at = { x: 0, y: 0 }

function edge(id, source, target, r, label) {
  return {
    id, source, target,
    data: { route: known(r.type), replaced: !!r.replaced, label, animation: 'none' },
  }
}

// seatGraph: view A.
export function seatGraph(username, items = []) {
  const seat = `s:${username}`
  const nodes = [{ id: seat, type: 'seat', position: at, ...NODE.seat, data: { label: username, root: true, sub: `${items.length} namespace${items.length === 1 ? '' : 's'}` } }]
  const edges = []
  const routes = new Set()
  for (const it of items) {
    const ns = `n:${it.namespace}`
    nodes.push({ id: ns, type: 'namespace', position: at, ...NODE.namespace, data: { label: it.display_name || it.namespace, kind: it.kind, sub: effectiveShort(it.effective), access: it.effective?.access } })
    for (const r of it.routes || []) {
      const rid = routeKey(r)
      if (!routes.has(rid)) {
        routes.add(rid)
        nodes.push({ id: rid, type: 'route', position: at, ...NODE.route, data: { route: known(r.type), label: routeLabel(r) } })
        edges.push(edge(`${seat}>${rid}`, seat, rid, r))
      }
      edges.push(edge(`${rid}>${ns}`, rid, ns, r, r.replaced ? `${routeWords(r)} · replaced` : routeWords(r)))
    }
  }
  return { nodes, edges }
}

// namespaceGraph: view C.
export function namespaceGraph(namespace, items = [], label = '') {
  const target = `n:${namespace}`
  const nodes = [{ id: target, type: 'namespace', position: at, ...NODE.namespace, data: { label: label || namespace, root: true, sub: `${items.length} seat${items.length === 1 ? '' : 's'} reach it` } }]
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
        nodes.push({ id: rid, type: 'route', position: at, ...NODE.route, data: { route: known(r.type), label: routeLabel(r), sub: r.type === 'team' || r.type === 'direct' ? routeWords(r) : '' } })
        edges.push(edge(`${rid}>${target}`, rid, target, { ...r, replaced: false }))
      }
      edges.push(edge(`${seat}>${rid}`, seat, rid, r, r.replaced ? 'replaced' : undefined))
    }
  }
  return { nodes, edges }
}

// sortItems: write before read, then by name, so the list reads the same
// in every answer page.
export function sortItems(items, key) {
  const rank = (it) => (it.effective?.access === 'write' ? 0 : 1)
  return [...items].sort((a, b) => rank(a) - rank(b) || String(a[key]).localeCompare(String(b[key])))
}
