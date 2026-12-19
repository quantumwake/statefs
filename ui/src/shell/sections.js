import { useCallback, useEffect, useState } from 'react'
import { Network, Activity, Database, Building2, AppWindow } from 'lucide-react'

// sections.js — the console's sections, as the side menu lists them, and
// the address of each (#/<id>), so a reload or a shared link opens the same
// page. A list names a row after its section (#/<id>/<item>[/<sub>]): the
// page opens that row. See linkOf.

export const SECTIONS = [
  {
    id: 'cluster', label: 'Cluster',
    items: [
      { id: 'topology', label: 'Topology', icon: Network },
      { id: 'health', label: 'Health', icon: Activity },
    ],
  },
  { id: 'data', label: 'Data', items: [{ id: 'namespaces', label: 'Namespaces', icon: Database }] },
  {
    id: 'identity', label: 'Identity',
    items: [
      { id: 'tenants', label: 'Tenants', icon: Building2 },
      { id: 'applications', label: 'Applications', icon: AppWindow },
    ],
  },
]

const ALL = SECTIONS.flatMap((g) => g.items)

// sectionOf is the section with this id, or the first one.
export function sectionOf(id) {
  return ALL.find((s) => s.id === id) || ALL[0]
}

const plural = (n, one, many = `${one}s`) => `${n} ${n === 1 ? one : many}`

// describe is the second line under a section in the side menu.
export function describe(id, f = {}) {
  switch (id) {
    case 'topology': return f.groups ? `${plural(f.groups, 'group')} · ${plural(f.members || 0, 'member')}` : 'Groups and members'
    case 'health': return f.p95 != null ? `${(f.rps || 0).toFixed(1)} req/s · p95 ${f.p95} ms` : 'Requests and replication'
    case 'namespaces': return f.states ? `${Number(f.states).toLocaleString()} placed` : 'Browse and move'
    case 'tenants': return 'Members and keys'
    case 'applications': return 'Callers with keys'
    default: return ''
  }
}

// linkOf reads an address: the section, and the item a link names.
//   #/health/group-a                 the row of group-a
//   #/tenants/acme/alice             the tenant acme, the row of its member alice
// `id` is the first item, `sub` the second; both are '' when the address has
// none. An address for an unknown section opens the first one, with no item.
export function linkOf(hash = '') {
  const parts = String(hash).replace(/^#\/?/, '').split('/').filter(Boolean)
  const known = ALL.some((s) => s.id === parts[0])
  const part = (i) => { try { return known && parts[i] ? decodeURIComponent(parts[i]) : '' } catch { return '' } }
  return { section: sectionOf(parts[0]), id: part(1), sub: part(2) }
}

// hashOf writes the address of a section and, with items, a row in it.
export function hashOf(section, id = '', sub = '') {
  return ['', section, id, sub].reduce((out, p, i) => (i === 0 || !p ? out : `${out}/${encodeURIComponent(p)}`), '#')
}

const fromHash = () => {
  try { return linkOf(window.location.hash) } catch { return linkOf('') }
}

// useSection is the current section and a way to go to another; the
// browser's back and forward buttons move between them. `go(id, item, sub)`
// can name a row in the section. The third value is the link now in the
// address: `{ id, sub }`, the row a page opens.
export function useSection() {
  const [now, setNow] = useState(fromHash)
  useEffect(() => {
    const on = () => setNow(fromHash())
    window.addEventListener('hashchange', on)
    return () => window.removeEventListener('hashchange', on)
  }, [])
  const go = useCallback((id, item = '', sub = '') => {
    const next = linkOf(hashOf(sectionOf(id).id, item, sub))
    if (window.location.hash !== hashOf(next.section.id, next.id, next.sub)) window.location.hash = hashOf(next.section.id, next.id, next.sub).slice(1)
    setNow(next)
  }, [])
  return [now.section, go, { id: now.id, sub: now.sub }]
}
