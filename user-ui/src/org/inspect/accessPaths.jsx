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
import { TerminalButton, TerminalTabViewSection, TerminalDialog, StatusDot } from '@quantumwake/terminal-ux-components'
import { Waypoints } from 'lucide-react'
import { api, session } from '../../api'
import { effectiveGrants } from '../../lib/allowedKinds'
import { noneLine } from '../../lib/access'
import { navigate, orgPath } from '../../lib/router'
import { useResource } from '../../lib/cache'
import { Empty, Actions, muted } from '../../ui/bits'
import { ROUTES, routeColor, replacedColor, routeLabel, routeWords, replacedNote, noneColor, kindWord, seatGraph, namespaceGraph, sortItems } from '../../lib/accessPaths'

const AccessGraph = lazy(() => import('../../graph/AccessGraph'))

// rowOf: the row a graph card stands for ("n:orders" → {namespace}). The
// card the graph is about, and a route card, open nothing.
export function rowOf(node) {
  if (node.data?.root) return null
  if (node.id.startsWith('n:')) return { namespace: node.id.slice(2) }
  if (node.id.startsWith('s:')) return { username: node.id.slice(2) }
  return null
}

// useAccess: the first page of an answer, then more on request. id names
// the field that makes a row unique (namespace or username).
//
// The pages from "More" belong to the first page they followed. When the
// cache reads the first page again (a refresh after a grant changes), they
// are dropped, so no row shows twice. The cursor of the last page read
// decides "More": an empty last page ends it.
export function useAccess(key, fetch, id) {
  const first = useResource(key, () => fetch(''))
  const [more, setMore] = useState({ base: null })
  const extra = more.base && more.base === first.data ? more : { items: [], next: '', loaded: false, error: null }
  const seen = new Set()
  const items = []
  for (const it of [...(first.data?.items || []), ...extra.items]) {
    if (seen.has(it[id])) continue
    seen.add(it[id])
    items.push(it)
  }
  const next = extra.loaded ? extra.next : first.data?.next || ''
  const loadMore = async () => {
    const base = first.data
    try {
      const page = await fetch(next)
      setMore({ base, items: [...extra.items, ...(page.items || [])], next: page.next || '', loaded: true, error: null })
    } catch (e) {
      setMore({ ...extra, base, error: e })
    }
  }
  const hidden = first.error?.status === 404
  return { items, next, loadMore, moreError: extra.error, loading: first.loading, error: hidden ? null : first.error, hidden }
}

// useNoneRows: the seats that hold a direct none and reach nothing. The
// access views do not list them (the directory lists a seat only when it
// reaches the namespace: cluster/pkg/postgres/access.go:147-175), so they come
// from the grants list, which carries the row (access none, source direct,
// replaces_team) and the team rows of the seat. `listed(row)` says that the access view
// has the row already (an administrator with a none, for one): it is shown
// with its routes, not here. A caller who may not read the
// grants list gets no rows. Never an error: this part is an addition.
// `label(row)` names the row. The key starts with "access" so a change of grants reads it again.
//
// A view is read in pages. While `more` is true (a page is still to come), a
// seat that is not in the loaded pages may still be in the view: an
// administrator, an owner or a sponsor with a direct none reaches the namespace
// and sits in a later page. So its own row of the view is read
// (`readOwn(row)`: the item of that seat, or null when it has none). Each row
// then has `own` (the item), or `pending` (the read has not answered, or
// failed): the list says "not loaded yet", never "no access".
export function useNoneRows(key, fetchRows, listed, label, { more = false, readOwn } = {}) {
  const res = useResource(key, async () => {
    try {
      const rows = effectiveGrants((await fetchRows()).grants).filter((g) => g.access === 'none')
      return await Promise.all(rows.map(async (g) => ({ ...g, label: await label(g) })))
    } catch { return [] }
  })
  const rows = (res.data || []).filter((g) => !listed(g))
  const idOf = (g) => `${g.membership_id}:${g.namespace}`
  const ask = more && readOwn && rows.length ? rows.map(idOf).join(',') : null
  const own = useResource(ask && `${key}:own:${ask}`, async () => Object.fromEntries(await Promise.all(rows.map(async (g) => [idOf(g), await readOwn(g).catch(() => undefined)]))))
  if (!ask) return rows
  return rows.map((g) => {
    const item = own.data?.[idOf(g)]
    return item === undefined ? { ...g, pending: true } : { ...g, own: item && { username: g.username, namespace: g.namespace, display_name: g.label, ...item } }
  })
}

// openGrant: the row of the grant on the Grants page.
const openGrant = (g) => navigate(orgPath(session.tenant(), 'grants', `${g.membership_id}:${g.namespace}`))

// NoneRows: the seats with a direct none, as lines of the list. They have no
// edge in the graph: the seat reaches nothing. A seat whose own row of the view
// was read (it reaches the namespace after all) shows with its routes, as the
// other rows of the view do.
function NoneRows({ rows, name, onOpen }) {
  return rows.map((g) => {
    if (g.own) return <PathRows key={`${g.membership_id}:${g.namespace}`} items={[g.own]} name={name} onOpen={onOpen} />
    return (
      <div key={`${g.membership_id}:${g.namespace}`} className="border-b border-studio-rule px-4 py-2">
        <div className="flex items-baseline gap-2">
          <span className="min-w-0 truncate font-mono text-[13px] text-studio-text">{g.label}</span>
          <span className="ml-auto flex-none text-[12px] text-studio-faint">{g.pending ? 'not loaded yet' : 'no access'}</span>
        </div>
        <div className="mt-1 flex flex-wrap items-baseline gap-x-3 gap-y-0.5 text-[12px] text-studio-text">
          <span><span className="inline-block align-middle"><StatusDot color={noneColor} size={7} /></span> {noneLine(g)}</span>
          <button type="button" onClick={() => openGrant(g)} className="text-studio-link hover:underline">Open the grant</button>
        </div>
      </div>
    )
  })
}

// Route: one line of a path: "● team reviewers: write · decision".
function Route({ r, note }) {
  return (
    <div className={`text-[12px] ${r.replaced ? 'text-studio-faint' : 'text-studio-text'}`}>
      <span className="inline-block align-middle"><StatusDot color={r.access === 'none' ? noneColor : routeColor(r.type)} size={7} /></span>{' '}
      <span className={r.replaced ? 'line-through' : ''}>{routeLabel(r)}: {r.type === 'team' || r.type === 'direct' ? routeWords(r) : `${r.access} access`}</span>
      {r.replaced && <span> {note}</span>}
    </div>
  )
}

// PathRows: the list form, the one a screen reader and a phone use.
export function PathRows({ items, name, onOpen }) {
  return items.map((it) => (
    <div key={it[name]} className="border-b border-studio-rule px-4 py-2">
      <div className="flex items-baseline gap-2">
        <button type="button" onClick={() => onOpen?.(it)} className="min-w-0 truncate text-left font-mono text-[13px] text-studio-text hover:text-studio-link">{name === 'namespace' ? it.display_name || it.namespace : it.username}</button>
        <span className="ml-auto flex-none text-[12px] text-studio-faint">{it.effective?.access || 'no access'}</span>
      </div>
      {Array.isArray(it.effective?.kinds) && it.effective.access === 'write' && (
        <div className="text-[12px] text-studio-faint">may write: {it.effective.kinds.length ? it.effective.kinds.map(kindWord).join(', ') : 'no kinds'}</div>
      )}
      <div className="mt-1 grid gap-0.5">{(it.routes || []).map((r, i) => <Route key={i} r={r} note={replacedNote(it, r)} />)}</div>
    </div>
  ))
}

// Legend: the colour of each route, in the graph window, drawn with the
// library's StatusDot as the topology's legend is.
function Legend() {
  return (
    <div className="flex flex-wrap gap-x-4 gap-y-1 border-t border-studio-line px-3 py-2 text-[12px] text-studio-faint">
      {Object.entries(ROUTES).map(([type, r]) => <StatusDot key={type} color={routeColor(type)} label={r.label} size={7} labelTone="text" />)}
      <StatusDot color={replacedColor} label="dashed: replaced, does not count" size={7} labelTone="text" />
      <StatusDot color={noneColor} label="dashed red: no access, overrides teams" size={7} labelTone="text" />
    </div>
  )
}

// SectionBody: the list, or why there is none.
function SectionBody({ access, name, onOpen, emptyText, none = [] }) {
  if (access.loading && access.items.length === 0) return <div className={`px-4 py-2 ${muted}`}>Reading…</div>
  if (access.error) return <div className="px-4 py-2 text-[13px] text-studio-danger">{String(access.error.message || access.error)}</div>
  if (access.items.length === 0 && none.length === 0) return <Empty>{emptyText}</Empty>
  return (
    <div className="flex max-h-80 flex-col overflow-auto">
      {access.items.length === 0 && <Empty>{emptyText}</Empty>}
      <PathRows items={access.items} name={name} onOpen={onOpen} />
      <NoneRows rows={none} name={name} onOpen={onOpen} />
    </div>
  )
}

// More: the next page, and why it failed if it did.
function More({ access }) {
  return (
    <>
      {access.next && <TerminalButton size="small" variant="ghost" onClick={access.loadMore}>More</TerminalButton>}
      {access.moreError && <span className="self-center text-[12px] text-studio-danger">More failed: {String(access.moreError.message || access.moreError)}</span>}
    </>
  )
}

// AccessSection: the shared frame of views A and C.
function AccessSection({ title, access, name, graph, onOpen, emptyText, none = [] }) {
  const [open, setOpen] = useState(false)
  if (access.hidden) return null
  const counted = access.loading && access.items.length === 0 ? title : `${title} · ${access.items.length}${access.next ? '+' : ''}`
  const openCard = (node) => {
    const row = rowOf(node)
    if (!row) return
    setOpen(false)
    onOpen?.(row)
  }
  return (
    <>
      <TerminalTabViewSection look="studio" title={counted} depth={1} items={{
        list: { content: <SectionBody access={access} name={name} onOpen={onOpen} emptyText={emptyText} none={none} /> },
        actions: { content: !access.error && access.items.length > 0 && (
          <Actions>
            <TerminalButton size="small" icon={<Waypoints className="h-4 w-4" />} onClick={() => setOpen(true)}>Show as a graph</TerminalButton>
            <More access={access} />
          </Actions>
        ) },
      }} />
      <TerminalDialog isOpen={open} onClose={() => setOpen(false)} title={counted} width="min(96vw, 84rem)">
        <div className="flex h-[70vh] min-h-0 flex-col md:flex-row">
          <div className="flex min-h-0 min-w-0 flex-1 flex-col">
            <div className="min-h-0 flex-1 bg-midnight-base">
              <Suspense fallback={<div className={`p-4 ${muted}`}>Drawing…</div>}>{open && <AccessGraph graph={graph} onOpen={openCard} />}</Suspense>
            </div>
            <Legend />
          </div>
          <div className="flex max-h-[30vh] min-h-0 flex-col overflow-auto border-studio-line md:max-h-none md:w-96 md:border-l">
            <PathRows items={access.items} name={name} onOpen={(it) => { setOpen(false); onOpen?.(it) }} />
            <NoneRows rows={none} name={name} onOpen={onOpen} />
            {(access.next || access.moreError) && <Actions><More access={access} /></Actions>}
          </div>
        </div>
      </TerminalDialog>
    </>
  )
}

// ownRow: the row of one seat on one namespace in the access view, or null
// when the seat has none (it reaches nothing).
const ownRow = async (g) => ((await api.namespaceAccess(g.namespace, '', g.username)).items || []).find((it) => it.username === g.username) || null

// SeatAccess: view A, on a member's page.
export function SeatAccess({ member, title = 'Access', onSelectNamespace }) {
  const access = useAccess(`access:seat:${member.username}`, (cursor) => api.seatAccess(member.username, cursor), 'namespace')
  const items = useMemo(() => sortItems(access.items, 'namespace'), [access.items])
  const graph = useMemo(() => seatGraph(member.username, items, !!access.next), [member.username, items, access.next])
  const none = useNoneRows(`access:none:seat:${member.username}`, () => api.grants('', member.username), (g) => items.some((it) => it.namespace === g.namespace),
    async (g) => { const meta = await api.namespaceMeta(g.namespace).catch(() => null); return meta?.display_name || g.namespace },
    { more: !!access.next, readOwn: ownRow })
  return <AccessSection title={title} access={{ ...access, items }} name="namespace" graph={graph} none={none}
    onOpen={(it) => it.namespace && onSelectNamespace?.(it.namespace)} emptyText="Reaches no namespace." />
}

// NamespaceAccess: view C, on a namespace's page.
export function NamespaceAccess({ ns, onSelectMember }) {
  const access = useAccess(`access:ns:${ns.namespace}`, (cursor) => api.namespaceAccess(ns.namespace, cursor), 'username')
  const items = useMemo(() => sortItems(access.items, 'username'), [access.items])
  const graph = useMemo(() => namespaceGraph(ns.namespace, items, ns.display_name, !!access.next), [ns.namespace, ns.display_name, items, access.next])
  const none = useNoneRows(`access:none:ns:${ns.namespace}`, () => api.grants(ns.namespace), (g) => items.some((it) => it.username === g.username), (g) => g.username,
    { more: !!access.next, readOwn: ownRow })
  return <AccessSection title="Who has access" access={{ ...access, items }} name="username" graph={graph} none={none}
    onOpen={(it) => it.username && onSelectMember?.(it.username)} emptyText="No member has access to it." />
}
