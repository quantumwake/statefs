// accessPaths.jsx — the identity view in the inspector: a seat's access
// (view A) and who can reach a namespace (view C), as a list of paths, and
// as a graph in a window.
//
// Each row names the namespace (or the seat), what it gets in the end, and
// every route that leads there. A replaced route stays in the list, struck
// through: a team grant under a direct grant does not count, and the row
// says so. The directory decides all of it (RFC-0039 §6.3); the console
// only reads GET /api/v1/tenant/access/{seat,namespace}.
//
// The section hides itself on 404: the caller may not read this answer,
// or the directory has no such route yet.
import { lazy, Suspense, useMemo, useState } from 'react'
import { TerminalButton, TerminalTabViewSection, TerminalDialog } from '@quantumwake/terminal-ux-components'
import { Waypoints } from 'lucide-react'
import { api } from '../../api'
import { useResource } from '../../lib/cache'
import { Empty, Actions, muted } from '../../ui/bits'
import tailwind from '../../../tailwind.config.js'
import { ROUTES, routeLabel, routeWords, kindWord, seatGraph, namespaceGraph, sortItems } from '../../lib/accessPaths'

const AccessGraph = lazy(() => import('../../graph/AccessGraph'))

const palette = tailwind.theme.extend.colors.midnight
const routeColor = (type) => palette[ROUTES[type]?.tone] || palette['text-muted']

// rowOf: the row a graph card stands for ("n:orders" → {namespace}).
const rowOf = (node) => (node.id.startsWith('n:') ? { namespace: node.id.slice(2) } : node.id.startsWith('s:') ? { username: node.id.slice(2) } : null)

// useAccess: the first page of an answer, then more on request.
function useAccess(key, fetch) {
  const first = useResource(key, () => fetch(''))
  const [more, setMore] = useState({ key: '', items: [], next: '' })
  const extra = more.key === key ? more : { items: [], next: '' }
  const items = [...(first.data?.items || []), ...extra.items]
  const next = extra.next || (extra.items.length ? '' : first.data?.next || '')
  const loadMore = async () => {
    const page = await fetch(next)
    setMore({ key, items: [...extra.items, ...(page.items || [])], next: page.next || '' })
  }
  const hidden = first.error?.status === 404
  return { items, next, loadMore, loading: first.loading, error: hidden ? null : first.error, hidden }
}

// Route: one line of a path: "● team reviewers: write · decision".
function Route({ r }) {
  return (
    <div className={`text-[12px] ${r.replaced ? 'text-studio-faint' : 'text-studio-text'}`}>
      <span aria-hidden style={{ color: routeColor(r.type) }}>●</span>{' '}
      <span className={r.replaced ? 'line-through' : ''}>{routeLabel(r)}: {r.type === 'team' || r.type === 'direct' ? routeWords(r) : `${r.access} access`}</span>
      {r.replaced && <span> (replaced by the direct grant)</span>}
    </div>
  )
}

// PathRows: the list form, the one a screen reader and a phone use.
function PathRows({ items, name, onOpen }) {
  return items.map((it) => (
    <div key={it[name]} className="border-b border-studio-rule px-4 py-2">
      <div className="flex items-baseline gap-2">
        <button type="button" onClick={() => onOpen?.(it)} className="min-w-0 truncate text-left font-mono text-[13px] text-studio-text hover:text-studio-link">{name === 'namespace' ? it.display_name || it.namespace : it.username}</button>
        <span className="ml-auto flex-none text-[12px] text-studio-faint">{it.effective?.access || 'no access'}</span>
      </div>
      {Array.isArray(it.effective?.kinds) && it.effective.access === 'write' && (
        <div className="text-[12px] text-studio-faint">may write: {it.effective.kinds.length ? it.effective.kinds.map(kindWord).join(', ') : 'no kinds'}</div>
      )}
      <div className="mt-1 grid gap-0.5">{(it.routes || []).map((r, i) => <Route key={i} r={r} />)}</div>
    </div>
  ))
}

// Legend: the colour of each route, in the graph window.
function Legend() {
  return (
    <div className="flex flex-wrap gap-x-4 gap-y-1 border-t border-studio-line px-3 py-2 text-[12px] text-studio-faint">
      {Object.entries(ROUTES).map(([type, r]) => (
        <span key={type} className="inline-flex items-center gap-1.5"><span aria-hidden className="inline-block w-5 border-t-2" style={{ borderColor: routeColor(type) }} />{r.label}</span>
      ))}
      <span className="inline-flex items-center gap-1.5"><span aria-hidden className="inline-block w-5 border-t-2 border-dashed border-studio-faint" />replaced: does not count</span>
    </div>
  )
}

// AccessSection: the shared frame of views A and C.
function AccessSection({ title, access, name, graph, onOpen, emptyText }) {
  const [open, setOpen] = useState(false)
  if (access.hidden) return null
  const body = access.loading ? <div className={`px-4 py-2 ${muted}`}>Reading…</div>
    : access.error ? <div className="px-4 py-2 text-[13px] text-studio-danger">{String(access.error.message || access.error)}</div>
      : access.items.length === 0 ? <Empty>{emptyText}</Empty>
        : <div className="flex max-h-80 flex-col overflow-auto"><PathRows items={access.items} name={name} onOpen={onOpen} /></div>
  return (
    <>
      <TerminalTabViewSection look="studio" title={`${title} · ${access.items.length}${access.next ? '+' : ''}`} depth={1} items={{
        list: { content: body },
        actions: { content: !access.loading && !access.error && access.items.length > 0 && (
          <Actions>
            <TerminalButton size="small" icon={<Waypoints className="h-4 w-4" />} onClick={() => setOpen(true)}>Show as a graph</TerminalButton>
            {access.next && <TerminalButton size="small" variant="ghost" onClick={access.loadMore}>More</TerminalButton>}
          </Actions>
        ) },
      }} />
      <TerminalDialog isOpen={open} onClose={() => setOpen(false)} title={title} width="min(96vw, 84rem)">
        <div className="flex h-[70vh] min-h-0 flex-col md:flex-row">
          <div className="flex min-h-0 min-w-0 flex-1 flex-col">
            <div className="min-h-0 flex-1 bg-midnight-base">
              <Suspense fallback={<div className={`p-4 ${muted}`}>Drawing…</div>}>{open && <AccessGraph graph={graph} onOpen={(n) => { const row = rowOf(n); if (row) { setOpen(false); onOpen?.(row) } }} />}</Suspense>
            </div>
            <Legend />
          </div>
          <div className="max-h-[30vh] min-h-0 overflow-auto border-studio-line md:max-h-none md:w-96 md:border-l"><PathRows items={access.items} name={name} onOpen={onOpen} /></div>
        </div>
      </TerminalDialog>
    </>
  )
}

// SeatAccess: view A, on a member's page.
export function SeatAccess({ member, onSelectNamespace }) {
  const access = useAccess(`access:seat:${member.username}`, (cursor) => api.seatAccess(member.username, cursor))
  const items = useMemo(() => sortItems(access.items, 'namespace'), [access.items])
  const graph = useMemo(() => seatGraph(member.username, items), [member.username, items])
  return <AccessSection title="Access" access={{ ...access, items }} name="namespace" graph={graph}
    onOpen={(it) => it.namespace && onSelectNamespace?.(it.namespace)} emptyText="Reaches no namespace." />
}

// NamespaceAccess: view C, on a namespace's page.
export function NamespaceAccess({ ns, onSelectMember }) {
  const access = useAccess(`access:ns:${ns.namespace}`, (cursor) => api.namespaceAccess(ns.namespace, cursor))
  const items = useMemo(() => sortItems(access.items, 'username'), [access.items])
  const graph = useMemo(() => namespaceGraph(ns.namespace, items, ns.display_name), [ns.namespace, ns.display_name, items])
  return <AccessSection title="Who has access" access={{ ...access, items }} name="username" graph={graph}
    onOpen={(it) => it.username && onSelectMember?.(it.username)} emptyText="No seat reaches it." />
}
