// The statefs operator console, on the library's shell
// (@quantumwake/terminal-ux-components, docs/STYLE-GUIDE.md):
//
//   TopMenu    the brand, the last action's outcome, the theme switch
//   SideMenu   the console's sections (sections.js), each with a second
//              line; it folds to an icon rail, and below 760px it is a
//              drawer
//   content    the section's page
//   Window     the inspector: the cluster, or one replication group,
//              floating beside the page (maximized on a phone)
//   StatusBar  the connection and the cluster-wide numbers
//
// Nothing of the shell is drawn here: the layout, the drawer, the windows
// and the themes are the library's. The theme is the person's choice
// (light, dark, or the device's), saved in this browser only.
//
// Data: one 2s refresh loop reads stats, groups (nodes), metrics and
// events, then every group's instances. Each page reads what it needs from
// that; the Tenants, Applications and Namespaces pages load their own.
// Every mutation opens a dialog; the pages and the canvas only show state.
import { useEffect, useRef, useState, useCallback, useMemo } from 'react'
import {
  ThemeProvider, defaultTheme, AppShell, TopMenu, SideMenu, StatusBar, ThemeSwitch, WindowManager, Window, useAppShell,
  TerminalDialogConfirmation, TerminalErrorBoundary,
} from '@quantumwake/terminal-ux-components'
import { api } from './api'
import { fmtBytes } from './components/GroupsPanel'
import TenantsPanel from './components/TenantsPanel'
import ApplicationsPanel from './components/ApplicationsPanel'
import NamespacesPanel from './components/NamespacesPanel'
import HealthPage from './health/HealthPage'
import TopologyGraph from './topology/TopologyGraph'
import { DIRECTORY_ID, flowRates, namespaceLayer, primaryOf } from './topology/model'
import { GroupInspector, ClusterInspector } from './inspect/Inspectors'
import { SECTIONS, sectionOf, describe, useSection } from './shell/sections'

const POLL_MS = 2000
const NS_POLL_MS = 30000
const HIST = 40
const TOAST_MS = 4000
const LAYER_KEY = 'statefs-ops:topology:namespaces'

const readLayer = () => { try { return localStorage.getItem(LAYER_KEY) !== 'off' } catch { return true } }
const writeLayer = (on) => { try { localStorage.setItem(LAYER_KEY, on ? 'on' : 'off') } catch { /* storage closed */ } }

const fmtUp = (s) => (s >= 3600 ? `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m` : s >= 60 ? `${Math.floor(s / 60)}m ${s % 60}s` : `${s}s`)

// The confirmation each operator verb opens: what happens, in words.
const CONFIRM = {
  cordon: (id) => ({ title: `Cordon ${id}?`, content: `New namespaces stop being placed on ${id}. What it holds stays where it is and keeps serving. Uncordon to take new namespaces again.` }),
  uncordon: (id) => ({ title: `Uncordon ${id}?`, content: `${id} takes new namespaces again.` }),
  evict: (id) => ({ title: `Evict ${id}?`, content: `${id} is removed from the directory. If it still owns states, they are force-removed from the directory too. The group's members keep their data on disk.` }),
}

function InspectorWindow({ title, onClose, children }) {
  const shell = useAppShell()
  return (
    <Window id="inspector" title={title} titleText={typeof title === 'string' ? title : 'Inspector'} onClose={onClose}
      defaultAnchor="end" defaultRect={{ x: 12, y: 12, width: 640, height: '94%' }}
      defaultMaximized={!!shell?.narrow} minimizable maximizable padding={0}>
      {children}
    </Window>
  )
}

export default function App() {
  return (
    // choice: the library's named themes; Graphite unless the person picks
    // another. Only the theme id is saved in the browser.
    <ThemeProvider theme={defaultTheme} choice={{ storageKey: 'statefs.ops.theme', allowSystem: true }}>
      <Console />
    </ThemeProvider>
  )
}

function Console() {
  const [stats, setStats] = useState({ active_nodes: 0, total_states: 0, states_per_node: {} })
  const [nodes, setNodes] = useState([])
  const [metrics, setMetrics] = useState(null)
  const [events, setEvents] = useState([])
  const [rps, setRps] = useState([])
  const [p95hist, setP95hist] = useState([])
  const [nodeMetrics, setNodeMetrics] = useState({})
  const [groups, setGroups] = useState({})
  const [flow, setFlow] = useState(null)
  const [error, setError] = useState(null)
  const [loaded, setLoaded] = useState(false)
  const [selected, setSelected] = useState(null)
  const [detail, setDetail] = useState(null)
  const [toast, setToast] = useState(null)
  const [confirm, setConfirm] = useState(null) // { verb, id }
  const [section, go] = useSection()
  const prev = useRef(null)
  const prevNodes = useRef(null)

  const refresh = useCallback(async () => {
    try {
      const [s, n, m, ev] = await Promise.all([api.stats(), api.nodes(), api.metrics(), api.events()])
      setStats(s); setNodes(n || []); setMetrics(m); setEvents(ev || []); setError(null); setLoaded(true)

      // Every node_id IS a replication group.
      const views = await Promise.allSettled((n || []).map((x) => api.group(x.node_id)))
      const gv = {}
      views.forEach((r) => {
        if (r.status !== 'fulfilled' || !r.value) return
        // Display order is BY NAME, always: the API answers in written_total
        // order (the reaper's candidate order), which shuffles every poll
        // under load and makes rows bounce around.
        const v = r.value
        v.instances = [...(v.instances || [])].sort((a, b) => a.instance_id.localeCompare(b.instance_id))
        gv[v.node_id] = v
      })
      setGroups(gv)
      const now = Date.now()
      setFlow((f) => flowRates(f, gv, now))
      if (prev.current) {
        const dt = (now - prev.current.t) / 1000
        setRps((h) => [...h.slice(-(HIST - 1)), dt > 0 ? Math.max(0, (m.requests_total - prev.current.req) / dt) : 0])
      }
      prev.current = { t: now, req: m.requests_total }
      setP95hist((h) => [...h.slice(-(HIST - 1)), (m.request_latency_ms && m.request_latency_ms.p95) || 0])

      const pn = m.per_node || {}
      const nm = {}
      for (const id in pn) {
        const requests = pn[id].requests_total || 0
        const errs = pn[id].errors || 0
        let rate = 0
        if (prevNodes.current && prevNodes.current.data[id] != null) {
          const dt = (now - prevNodes.current.t) / 1000
          rate = dt > 0 ? Math.max(0, (requests - prevNodes.current.data[id]) / dt) : 0
        }
        nm[id] = { requests, errRate: requests ? (errs / requests) * 100 : 0, p95: pn[id].latency_ms ? pn[id].latency_ms.p95 : null, rps: rate, reported: pn[id].reported || {} }
      }
      prevNodes.current = { t: now, data: Object.fromEntries(Object.entries(pn).map(([id, v]) => [id, v.requests_total || 0])) }
      setNodeMetrics(nm)
    } catch (e) {
      setError(String(e.message || e))
    }
  }, [])

  useEffect(() => {
    refresh()
    const t = setInterval(refresh, POLL_MS)
    return () => clearInterval(t)
  }, [refresh])

  // showToast keeps ONE identity for the life of the page. The identity
  // panels hang their loaders off this prop through useCallback, so a fresh
  // lambda here would re-run every one of their effects on each poll tick.
  const toastTimer = useRef(null)
  const showToast = useCallback((message) => {
    setToast(message)
    clearTimeout(toastTimer.current)
    toastTimer.current = setTimeout(() => setToast(null), TOAST_MS)
  }, [])
  useEffect(() => () => clearTimeout(toastTimer.current), [])

  // ── the namespace layer of the topology: unfolded groups only ─────────
  const [layer, setLayer] = useState(readLayer)
  const [expanded, setExpanded] = useState([])
  // Per group: the namespace COUNT, from a one-row page of the listing
  // (its `total`). The largest few come from `groups` (the 2 s read) at
  // render, so this slow poll never lists a group's namespaces.
  const [nsCounts, setNsCounts] = useState({})
  const nsLayer = useMemo(() => {
    const out = {}
    for (const id of Object.keys(nsCounts)) {
      out[id] = namespaceLayer({ total: nsCounts[id], sizes: primaryOf(groups[id]?.instances)?.sizes })
    }
    return out
  }, [nsCounts, groups])
  const onLayer = useCallback((on) => { setLayer(on); writeLayer(on) }, [])
  const expandedKey = expanded.join('|')
  useEffect(() => {
    if (!layer || section.id !== 'topology' || !expandedKey) return undefined
    let live = true
    const load = async () => {
      const ids = expandedKey.split('|')
      const got = await Promise.allSettled(ids.map((id) => api.namespacesFind({ group: id, limit: 1 })))
      if (!live) return
      setNsCounts((prev) => {
        const next = { ...prev }
        got.forEach((r, i) => { if (r.status === 'fulfilled' && r.value?.total != null) next[ids[i]] = r.value.total })
        return next
      })
    }
    load()
    const t = setInterval(load, NS_POLL_MS)
    return () => { live = false; clearInterval(t) }
  }, [layer, section.id, expandedKey])

  // ── the inspector ─────────────────────────────────────────────────────
  const openDetail = useCallback(async (id) => {
    setSelected(id)
    setDetail(null)
    if (id === DIRECTORY_ID) {
      try { setDetail(await api.info()) } catch (e) { setDetail({ error: String(e.message || e) }) }
      return
    }
    // A group: node detail + the primary's sizes for the footprint chart.
    // NOT the namespace listing: a group holds tens of thousands, so the
    // inspector links to the Namespaces page, which searches and pages
    // them on the server.
    try {
      const [d, gv] = await Promise.all([
        api.nodeDetail(id),
        api.group(id).catch(() => null),
      ])
      const primary = gv && (gv.instances || []).find((i) => i.role === 'PRIMARY' && i.status !== 'DEAD')
      setDetail({ ...d, primary_sizes: primary ? primary.sizes : {} })
    } catch (e) { setDetail({ error: String(e.message || e) }) }
  }, [])
  const closeDetail = useCallback(() => { setSelected(null); setDetail(null) }, [])
  // The group a "Namespaces in this group" click hands to the Namespaces
  // page as its starting filter. Any other way into the page starts clean:
  // it is cleared whenever the page is not Namespaces, so Back/Forward or a
  // typed #/namespaces never replays an old group.
  const [nsGroup, setNsGroup] = useState('')
  useEffect(() => { if (section.id !== 'namespaces') setNsGroup('') }, [section.id])
  const openNamespaces = useCallback((group) => { setNsGroup(group); go('namespaces') }, [go])
  // The inspector belongs to the topology: it closes when the page changes.
  useEffect(() => { if (section.id !== 'topology') closeDetail() }, [section.id, closeDetail])

  // ── operator verbs: each one confirmed first ──────────────────────────
  const ask = useCallback((verb) => (id) => setConfirm({ verb, id }), [])
  const run = useCallback(async () => {
    const { verb, id } = confirm
    setConfirm(null)
    const call = verb === 'cordon' ? () => api.cordon(id) : verb === 'uncordon' ? () => api.uncordon(id) : () => api.evict(id, true)
    try { await call(); showToast(`${verb} ${id}: done`) } catch (e) { showToast(`${verb} ${id} failed: ${e.message || e}`) }
    if (verb === 'evict' && selected === id) closeDetail()
    else if (selected === id) openDetail(id)
    refresh()
  }, [confirm, selected, showToast, closeDetail, openDetail, refresh])

  // ── the shell ─────────────────────────────────────────────────────────
  const perNode = useMemo(() => stats.states_per_node || {}, [stats])
  const lat = metrics?.request_latency_ms || {}
  const byStatus = metrics?.by_status || {}
  const totalReq = metrics?.requests_total || 0
  const errRate = totalReq ? (((byStatus['4xx'] || 0) + (byStatus['5xx'] || 0)) / totalReq) * 100 : 0
  const dirRes = metrics?.directory?.resources
  const memberCount = Object.values(groups).reduce((a, g) => a + (g.instances || []).length, 0)
  const facts = { groups: nodes.length, members: memberCount, states: stats.total_states, rps: rps.length ? rps[rps.length - 1] : 0, p95: lat.p95 }

  const top = (
    <TopMenu size="large" brand={{ mark: 'S', name: 'statefs' }}
      lead={<span className="hidden whitespace-nowrap border border-studio-line px-2 py-0.5 text-xs text-studio-faint sm:inline">Operator console</span>}
      trailing={(
        <div className="flex items-center gap-3 text-[13px]">
          {toast && <span className="hidden max-w-[22rem] truncate text-studio-notice lg:inline" role="status">{toast}</span>}
          <ThemeSwitch />
        </div>
      )} />
  )
  const side = (
    <SideMenu label="Console sections" current={section.id} onSelect={(id) => go(id)}
      groups={SECTIONS.map((g) => ({
        id: g.id, label: g.label,
        items: g.items.map((s) => { const Icon = s.icon; return { id: s.id, label: s.label, description: describe(s.id, facts), icon: <Icon className="h-4 w-4" aria-hidden /> } }),
      }))} />
  )
  const connection = error ? { state: 'error', label: 'Directory unreachable', title: error } : loaded ? { state: 'connected', label: 'Connected' } : { state: 'connecting', label: 'Connecting…' }
  const status = (
    <StatusBar connection={connection} label="Cluster status" segments={[
      { id: 'groups', label: 'Groups', value: stats.active_nodes },
      { id: 'states', label: 'States', value: Number(stats.total_states || 0).toLocaleString() },
      { id: 'rps', label: 'Req/s', value: facts.rps.toFixed(1) },
      { id: 'err', label: 'Errors', value: `${errRate.toFixed(1)}%`, tone: errRate > 1 ? 'danger' : undefined, optional: true },
      { id: 'p95', label: 'p95', value: lat.p95 != null ? `${lat.p95} ms` : '—', optional: true },
      { id: 'p99', label: 'p99', value: lat.p99 != null ? `${lat.p99} ms` : '—', optional: true },
      { id: 'uptime', label: 'Up', value: fmtUp(metrics?.uptime_seconds || 0), optional: true },
      { id: 'dir', label: 'Directory', value: dirRes ? `${dirRes.cpu_percent_core.toFixed(1)}% cpu · ${fmtBytes(dirRes.heap_alloc_bytes)}` : '—', align: 'end', optional: true },
    ]} />
  )

  let page
  if (section.id === 'tenants') page = <div className="h-full min-h-0 overflow-auto p-3"><TenantsPanel onToast={showToast} /></div>
  else if (section.id === 'applications') page = <div className="h-full min-h-0 overflow-auto p-3"><ApplicationsPanel onToast={showToast} /></div>
  // Namespaces is a fixed-height workbench that scrolls inside its own
  // panels (a table under a pinned pager, a wizard step under a pinned
  // footer), so its frame does not scroll.
  else if (section.id === 'namespaces') page = <div className="h-full min-h-0 overflow-hidden"><NamespacesPanel onToast={showToast} nodes={nodes} groups={groups} initialGroup={nsGroup} /></div>
  else if (section.id === 'health') page = <div className="h-full min-h-0 overflow-auto"><HealthPage nodes={nodes} perNode={perNode} nodeMetrics={nodeMetrics} groups={groups} events={events} rps={rps} p95hist={p95hist} metrics={metrics} /></div>
  else if (!loaded && !error) page = <Centered>Connecting to the directory…</Centered>
  else if (nodes.length === 0) page = <Centered>{error ? 'The directory is not answering. The console retries every 2 seconds.' : 'No groups are registered. Start a statefs member with CLUSTER_URL set.'}</Centered>
  else page = <TopologyGraph nodes={nodes} groups={groups} counts={perNode} rates={flow?.rates} namespaces={nsLayer} layer={layer} onLayer={onLayer} onSelect={openDetail} onToast={showToast} onExpandedChange={setExpanded} />

  const c = confirm ? CONFIRM[confirm.verb](confirm.id) : null
  return (
    <AppShell height="100vh" top={top} side={side} status={status} sideWidth={232} contentPadding={0} contentLabel={section.label}>
      <WindowManager>
        <div className="h-full min-h-0">
          <TerminalErrorBoundary label={section.label} resetKey={section.id}>{page}</TerminalErrorBoundary>
        </div>
        {selected && (
          <InspectorWindow title={selected === DIRECTORY_ID ? 'Cluster' : selected} onClose={closeDetail}>
            <TerminalErrorBoundary label="the inspector" resetKey={selected}>
              {selected === DIRECTORY_ID
                ? <ClusterInspector detail={detail} />
                : <GroupInspector id={selected} detail={detail} instances={groups[selected]?.instances || []}
                  onCordon={ask('cordon')} onUncordon={ask('uncordon')} onEvict={ask('evict')} onToast={showToast} onOpenNamespaces={openNamespaces} />}
            </TerminalErrorBoundary>
          </InspectorWindow>
        )}
      </WindowManager>
      <TerminalDialogConfirmation isOpen={!!confirm} onClose={() => setConfirm(null)} title={c?.title || ''} content={c?.content || ''}
        onCancel={() => setConfirm(null)} onAccept={run} />
    </AppShell>
  )
}

function Centered({ children }) {
  return <div className="flex h-full items-center justify-center p-6 text-center text-sm text-studio-faint">{children}</div>
}

// exported for tests
export { sectionOf }
