import { useCallback, useEffect, useState } from 'react'
import { Network, Activity, Database, Building2, AppWindow } from 'lucide-react'

// sections.js — the console's sections, as the side menu lists them, and
// the address of each (#/<id>), so a reload or a shared link opens the same
// page.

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

const fromHash = () => {
  try { return sectionOf((window.location.hash || '').replace(/^#\/?/, '').split('/')[0]) } catch { return ALL[0] }
}

// useSection is the current section and a way to go to another; the
// browser's back and forward buttons move between them.
export function useSection() {
  const [section, setSection] = useState(fromHash)
  useEffect(() => {
    const on = () => setSection(fromHash())
    window.addEventListener('hashchange', on)
    return () => window.removeEventListener('hashchange', on)
  }, [])
  const go = useCallback((id) => {
    const s = sectionOf(id)
    if (window.location.hash !== `#/${s.id}`) window.location.hash = `/${s.id}`
    setSection(s)
  }, [])
  return [section, go]
}
