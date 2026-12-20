// memberList: the Members page's list, as pure functions (memberList.test.js).
//
// The page groups an agent, service or application seat under the seat that
// sponsors it, so an organization with hundreds of machine seats lists its
// people first and their seats one click under each. The filters and the
// sort live in the address:
//
//   kind=person|agent|service|application   one kind
//   sponsor=<username>                       the seats one member sponsors
//   role=admin|member                        admins, or everyone else
//   q=<text>                                 name, email or username
//   sort=name|kind|seated|sponsored          dir=asc|desc
//
// The filters choose the rows; the tree is built from the rows that are left.
// A seat whose sponsor a filter hid is a top-level row, never dropped
// (groupTree). Each level is sorted by the chosen key, then by username, so
// equal rows never trade places.
import { groupTree } from '@quantumwake/terminal-ux-components'
import { personName, matchesMember } from './people'

export const KINDS = ['person', 'agent', 'service', 'application']
export const KIND_PLURAL = { person: 'People', agent: 'Agents', service: 'Services', application: 'Applications' }
const ROLES = ['admin', 'member']
const SORTS = ['name', 'kind', 'seated', 'sponsored']
export const SORT_WORD = { name: 'Name', kind: 'Kind', seated: 'Seated', sponsored: 'Seats sponsored' }

export const NO_FILTERS = { kind: '', sponsor: '', role: '', q: '' }

export function filtersFrom(search) {
  return {
    kind: KINDS.includes(search.kind) ? search.kind : '',
    sponsor: search.sponsor || '',
    role: ROLES.includes(search.role) ? search.role : '',
    q: search.q || '',
  }
}

export const anyFilter = (f) => Object.values(f).some(Boolean)

export function sortFrom(search) {
  return { key: SORTS.includes(search.sort) ? search.sort : 'name', direction: search.dir === 'desc' ? 'desc' : 'asc' }
}

// sponsorOf: the member that sponsors a seat, for the counts, the sponsor
// filter and "on behalf of". A person has no sponsor here; a seat that names
// itself has none.
export function sponsorOf(m) {
  if (!m || m.kind === 'person' || !m.sponsor || m.sponsor === m.username) return ''
  return m.sponsor
}

// parentOf: the row a seat sits under in the tree: its sponsor, except for an
// administrator. A seat with admin rights is never hidden in a closed group: it
// is a top-level row and says "on behalf of …", and its sponsor still counts it.
export const parentOf = (m) => (m?.is_admin ? '' : sponsorOf(m))

// matches: one member against the filters. `skip` leaves one filter out, for
// the counts on that filter's own chips.
export function matches(m, f, skip = '') {
  if (skip !== 'kind' && f.kind && m.kind !== f.kind) return false
  if (skip !== 'sponsor' && f.sponsor && sponsorOf(m) !== f.sponsor) return false
  if (skip !== 'role' && f.role && (f.role === 'admin') !== !!m.is_admin) return false
  return matchesMember(m, f.q)
}

// chips: the chips of one filter, each with how many members it would show
// under the other filters. A chip with no members is left out, except
// "All" and the chip that is chosen.
export function chips(all, f, filter) {
  const pool = all.filter((m) => matches(m, f, filter))
  const values = filter === 'kind' ? KINDS : ROLES
  const count = (v) => pool.filter((m) => (filter === 'kind' ? m.kind === v : (v === 'admin') === !!m.is_admin)).length
  const word = filter === 'kind' ? (v) => KIND_PLURAL[v] : (v) => (v === 'admin' ? 'Admins' : 'Not admins')
  return [
    { key: 'all', name: filter === 'kind' ? 'Every kind' : 'Every role', count: pool.length },
    ...values.map((v) => ({ key: v, name: word(v), count: count(v) })).filter((c) => c.count > 0 || f[filter] === c.key),
  ]
}

// sponsored: how many seats each member sponsors, in the whole organization.
export function sponsored(all) {
  const out = {}
  for (const m of all) {
    const s = sponsorOf(m)
    if (s) out[s] = (out[s] || 0) + 1
  }
  return out
}

// sponsorOptions: "Every sponsor", then each member that sponsors a seat, by name.
export function sponsorOptions(all, f) {
  const counts = sponsored(all)
  const byName = (u) => personName(all.find((m) => m.username === u) || { username: u })
  const names = Object.keys(counts)
  if (f.sponsor && !names.includes(f.sponsor)) names.push(f.sponsor)
  names.sort((a, b) => text(byName(a).toLowerCase(), byName(b).toLowerCase()) || text(a, b))
  return [{ value: '', label: 'Every sponsor' }, ...names.map((u) => ({ value: u, label: `${byName(u)} (${counts[u] || 0})` }))]
}

const text = (a, b) => (a < b ? -1 : a > b ? 1 : 0)
const KIND_RANK = Object.fromEntries(KINDS.map((k, i) => [k, i]))

// compare: the order of two members by the sort, then by username.
export function compare(sort, counts = {}) {
  const sign = sort.direction === 'desc' ? -1 : 1
  const by = {
    name: (a, b) => text(personName(a).toLowerCase(), personName(b).toLowerCase()),
    kind: (a, b) => (KIND_RANK[a.kind] ?? KINDS.length) - (KIND_RANK[b.kind] ?? KINDS.length),
    seated: (a, b) => text(a.created_at || '', b.created_at || ''),
    sponsored: (a, b) => (counts[a.username] || 0) - (counts[b.username] || 0),
  }[sort.key]
  return (a, b) => sign * by(a, b) || text(a.username, b.username)
}

// memberTree: the rows the filters leave, as a tree under their sponsors.
export function memberTree(all, f, sort) {
  const rows = all.filter((m) => matches(m, f))
  const roots = groupTree(rows, { key: (m) => m.username, parent: parentOf, compare: compare(sort, sponsored(all)) })
  return { rows, roots }
}

// sponsorChain: the usernames above a member, nearest first, so a link to a
// seat can open the groups it sits in.
export function sponsorChain(all, username) {
  const out = []
  const byName = new Map(all.map((m) => [m.username, m]))
  let at = byName.get(username)
  while (at && parentOf(at) && !out.includes(parentOf(at)) && parentOf(at) !== username) {
    out.push(parentOf(at))
    at = byName.get(parentOf(at))
  }
  return out
}
