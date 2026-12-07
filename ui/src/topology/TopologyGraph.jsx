import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { KGraphCanvas, useKGraph } from '@quantumwake/kgraph'
import {
  AnimatedEdge, useCompoundView, focusGraph,
  treeLayout, radialLayout, concentricLayout, forceLayout, circleLayout, gridLayout,
} from '@quantumwake/kgraph-extended'
import { TerminalButton, TerminalSelect, TerminalToggle, StatusDot } from '@quantumwake/terminal-ux-components'
import { copyText, tidy, viewOnly } from '../components/canvasMenu'
import { DIRECTORY_ID, FOLD_AT, attentionRank, buildTopology, defaultLayout, structureKey } from './model'
import { nodeTypes, GROUP_HEADER, GROUP_PADDING } from './nodes'
import { toneColor, useCanvasLook } from './theme'

// TopologyGraph — the cluster on the canvas: directory → groups → members,
// with the namespace layer inside each group.
//
// The pipeline is the one kgraph-extended documents ("views are layered
// hooks, applied in order"):
//
//   polled state → buildTopology (model.js) → positions (this file)
//     → useCompoundView (fold groups, fit frames) → focusGraph (hover
//     trace) → KGraphCanvas
//
// Layout: the canvas lays the graph out (kgraph `organize`) with the layout
// picked in the toolbar, and again whenever the shape changes (a member
// joins or leaves, a group folds, the namespace layer is switched). A poll
// that only changes numbers moves nothing. Dragged positions are kept for
// the session.
//
// Folding: past FOLD_AT groups every group starts folded; a folded group is
// a chip with its numbers. Edges into a folded group merge onto it.
//
// Tracing: hover a node to light what it depends on (blue) and what depends
// on it (magenta); a group stands for its members (focusGraph `compound`).
// A click opens the inspector and pins the trace; a click on the canvas
// lets go.
//
// The canvas is a reading surface: nothing mutates from it. Cordon, evict
// and promote are in the inspector, behind a confirmation dialog.

const LAYOUTS = {
  layered: { label: 'Layered', options: { direction: 'TB' } },
  tree: { label: 'Tree', options: { layout: treeLayout, direction: 'TB' } },
  radial: { label: 'Radial', options: { layout: radialLayout, root: DIRECTORY_ID } },
  concentric: { label: 'Concentric', options: { layout: concentricLayout } },
  force: { label: 'Force', options: { layout: forceLayout } },
  circle: { label: 'Circle', options: { layout: circleLayout } },
  grid: { label: 'Grid', options: { layout: gridLayout } },
}
const LAYOUT_OPTIONS = Object.entries(LAYOUTS).map(([value, l]) => ({ value, label: l.label }))
const TRACE_OPTIONS = [
  { value: 'lineage', label: 'Both ways' },
  { value: 'downstream', label: 'What depends on it' },
  { value: 'upstream', label: 'What it depends on' },
]

const organizeWith = (choice, extra) => ({
  ...LAYOUTS[choice].options, nodeGap: 28, layerGap: 72, cellGap: 24, groupPadding: GROUP_PADDING, groupHeader: GROUP_HEADER, ...extra,
})

// Per-viewer conveniences: the layout and the namespace layer. Storage may
// be closed (a private window); the console works the same without it.
const PREFS_KEY = 'statefs-ops:topology'
function loadPrefs() {
  try { return JSON.parse(localStorage.getItem(PREFS_KEY) || '{}') || {} } catch { return {} }
}
function savePrefs(p) {
  try { localStorage.setItem(PREFS_KEY, JSON.stringify(p)) } catch { /* storage closed */ }
}

const edgeTypes = { default: AnimatedEdge }
const defaultEdgeOptions = { anchor: 'floating', path: 'bezier' }
const isGroup = (n) => n.type === 'group'

// Organizer runs the layout from inside the canvas (useKGraph only works
// there): on the first paint without animation, then animated whenever the
// shape or the layout changes.
function Organizer({ layoutKey, choice, extra, onDone }) {
  const { organize, fitView } = useKGraph()
  const latest = useRef({ organize, fitView, choice, extra })
  useEffect(() => { latest.current = { organize, fitView, choice, extra } })
  const first = useRef(true)

  useEffect(() => {
    // Two frames on: the new nodes have been measured by then. The view is
    // framed once the nodes have arrived, from their measured boxes.
    let timer
    let raf = requestAnimationFrame(() => {
      raf = requestAnimationFrame(() => {
        const { organize: run, choice: c, extra: x } = latest.current
        const animate = first.current ? 0 : 500
        run({ ...organizeWith(c, x()), animate, fitView: false })
        timer = setTimeout(() => {
          latest.current.fitView({ padding: 0.06, duration: first.current ? 0 : 300 })
          first.current = false
          onDone?.()
        }, animate + 60)
      })
    })
    return () => { cancelAnimationFrame(raf); clearTimeout(timer) }
  }, [layoutKey, onDone])
  return null
}

function FitButton() {
  const { fitView } = useKGraph()
  return <TerminalButton size="small" variant="ghost" onClick={() => fitView({ padding: 0.08, duration: 300 })}>Fit</TerminalButton>
}

// Legend: what the colours and the motion mean. A state is a dot and a word.
function Legend({ look }) {
  const s = look.s
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-1 border-t border-studio-line bg-studio-header px-3 py-2 text-xs text-studio-faint">
      <span className="font-semibold uppercase tracking-[0.06em] text-studio-quiet">Replica lag</span>
      <StatusDot color={toneColor(s, 'ok')} label="Caught up" size={7} labelTone="text" />
      <StatusDot color={toneColor(s, 'near')} label="Behind" size={7} labelTone="text" />
      <StatusDot color={toneColor(s, 'far')} label="Over 10k rows" size={7} labelTone="text" />
      <span className="hidden sm:inline">Dots move while the primary takes writes.</span>
      <span className="font-semibold uppercase tracking-[0.06em] text-studio-quiet">Trace</span>
      <StatusDot color={look.trace.upstream} label="Depends on" size={7} labelTone="text" />
      <StatusDot color={look.trace.downstream} label="Depended on by" size={7} labelTone="text" />
    </div>
  )
}

export default function TopologyGraph({ nodes, groups, counts, rates, namespaces, layer, onLayer, onSelect, onToast, onExpandedChange }) {
  const look = useCanvasLook()
  const prefs = useMemo(loadPrefs, [])
  const groupCount = (nodes || []).length
  const [choice, setChoice] = useState(() => (LAYOUTS[prefs.layout] ? prefs.layout : defaultLayout(groupCount)))
  const [trace, setTrace] = useState('lineage')
  const [ready, setReady] = useState(false)

  // ── the model ────────────────────────────────────────────────────────
  const graph = useMemo(() => buildTopology({ nodes, groups, counts, rates, namespaces: layer ? namespaces : undefined }), [nodes, groups, counts, rates, namespaces, layer])

  // ── positions: the layout's and the viewer's drags, for the session ──
  const [pos, setPos] = useState({})
  const placed = useMemo(() => graph.nodes.map((n) => {
    const p = pos[n.id] || (n.parentId && pos[n.parentId]) || null
    return p ? { ...n, position: p } : n
  }), [graph.nodes, pos])
  const onNodesChange = useCallback((changes) => {
    const moves = changes.filter((c) => c.type === 'position' && c.position)
    if (!moves.length) return
    setPos((prev) => {
      const next = { ...prev }
      for (const c of moves) next[c.id] = c.position
      return next
    })
  }, [])

  // ── folding ──────────────────────────────────────────────────────────
  const initiallyCollapsed = useMemo(() => (groupCount > FOLD_AT ? (nodes || []).map((n) => n.node_id) : []), []) // eslint-disable-line react-hooks/exhaustive-deps
  const compound = useCompoundView(placed, graph.edges, { initiallyCollapsed, padding: GROUP_PADDING, header: GROUP_HEADER, minWidth: 248 })
  // A group that joins a cluster already past FOLD_AT starts folded too.
  const seen = useRef(new Set((nodes || []).map((n) => n.node_id)))
  useEffect(() => {
    const fresh = (nodes || []).map((n) => n.node_id).filter((id) => !seen.current.has(id))
    fresh.forEach((id) => seen.current.add(id))
    if (fresh.length && groupCount > FOLD_AT) compound.setCollapsed([...compound.collapsed, ...fresh])
  }, [nodes, groupCount, compound])
  // The namespace layer is read for unfolded groups only.
  const expanded = useMemo(() => (nodes || []).map((n) => n.node_id).filter((id) => !compound.collapsed.has(id)), [nodes, compound.collapsed])
  const expandedKey = expanded.join('|')
  useEffect(() => { onExpandedChange?.(expandedKey ? expandedKey.split('|') : []) }, [expandedKey, onExpandedChange])

  // ── colours: the edges' tone in the current theme ────────────────────
  const coloured = useMemo(() => compound.edges.map((e) => {
    const d = e.data || {}
    if (d.kind === 'replication') return { ...e, data: { ...d, color: toneColor(look.s, d.tone), width: 1.75 } }
    if (d.kind === 'serves') return { ...e, data: { ...d, color: look.s.dashed, width: 1 } }
    const tone = d.tone === 'ok' ? null : d.tone
    // In the grid, every active group's route says the same thing (the
    // directory routes to it), so only the routes that need attention draw.
    // They still take part in the trace.
    return { ...e, hidden: choice === 'grid' && !tone, data: { ...d, color: tone ? toneColor(look.s, tone) : look.s.textQuiet, width: 1.25 } }
  }), [compound.edges, look, choice])

  // ── tracing ──────────────────────────────────────────────────────────
  const [hovered, setHovered] = useState(null)
  const [pinned, setPinned] = useState(null)
  const focusId = pinned || hovered
  const traced = useMemo(
    () => focusGraph(compound.nodes, coloured, focusId, { mode: trace, compound: true, colors: look.trace, dim: 0.16 }),
    [compound.nodes, coloured, focusId, trace, look],
  )

  const onNodeClick = useCallback((_, node) => {
    setPinned((p) => (p === node.id ? null : node.id))
    if (node.type === 'directory') return onSelect(DIRECTORY_ID)
    if (node.type === 'group') return onSelect(node.id)
    if (node.data?.group) onSelect(node.data.group)
  }, [onSelect])

  // ── layout runs ──────────────────────────────────────────────────────
  const shape = structureKey(graph)
  const folded = [...compound.collapsed].sort().join('|')
  const layoutKey = `${shape}#${folded}#${choice}`
  const markReady = useCallback(() => setReady(true), [])
  // The grid takes the canvas's shape and the attention order; read when
  // the layout runs, so a resize alone does not re-run it.
  const box = useRef(null)
  const latestNodes = useRef(graph.nodes)
  latestNodes.current = graph.nodes
  const extra = useCallback(() => {
    const r = box.current?.getBoundingClientRect()
    return { aspect: r && r.height > 0 ? r.width / r.height : 1.6, sort: attentionRank(latestNodes.current) }
  }, [])
  const pick = (c) => { setChoice(c); savePrefs({ ...loadPrefs(), layout: c }) }

  // ── the right-click menu: view items and copies, never a mutation ───
  const menu = useCallback((target, defaults) => {
    if (target.kind === 'pane') {
      return tidy([
        { label: 'Fold every group', onSelect: () => compound.collapseAll() },
        { label: 'Unfold every group', onSelect: () => compound.expandAll() },
        { type: 'separator' },
        ...viewOnly(defaults).filter((i) => i.label !== 'Select all'),
      ])
    }
    if (target.kind !== 'node') return viewOnly(defaults)
    const n = target.node
    const groupId = n.type === 'group' ? n.id : n.data?.group
    const items = []
    if (groupId) items.push({ label: `Open ${groupId}`, onSelect: () => onSelect(groupId) })
    if (n.type === 'directory') items.push({ label: 'Open the cluster', onSelect: () => onSelect(DIRECTORY_ID) })
    if (n.type === 'group') items.push({ label: compound.collapsed.has(n.id) ? 'Unfold' : 'Fold', onSelect: () => compound.toggle(n.id) })
    items.push({ label: 'Trace what depends on it', onSelect: () => { setTrace('downstream'); setPinned(n.id) } })
    items.push({ type: 'separator' })
    if (n.type === 'member') items.push({ label: 'Copy instance id', onSelect: () => copyText(n.id, 'instance id', onToast) })
    if (n.type === 'group') items.push({ label: 'Copy group id', onSelect: () => copyText(n.id, 'group id', onToast) })
    if (n.data?.baseUrl) items.push({ label: 'Copy address', onSelect: () => copyText(n.data.baseUrl, 'address', onToast) })
    return tidy(items)
  }, [compound, onSelect, onToast])

  const miniMap = useMemo(() => ({ ...look.miniMap, nodeColor: (n) => (isGroup(n) ? 'transparent' : look.s.dashed) }), [look])
  const anyFolded = compound.collapsed.size > 0

  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex flex-none flex-wrap items-center gap-2 border-b border-studio-line bg-studio-header px-3 py-2">
        <label className="flex items-center gap-2 text-xs text-studio-faint">
          <span className="font-semibold uppercase tracking-[0.06em] text-studio-quiet">Layout</span>
          <TerminalSelect size="small" value={choice} onChange={pick} options={LAYOUT_OPTIONS} />
        </label>
        <label className="flex items-center gap-2 text-xs text-studio-faint">
          <span className="font-semibold uppercase tracking-[0.06em] text-studio-quiet">Trace</span>
          <TerminalSelect size="small" value={trace} onChange={setTrace} options={TRACE_OPTIONS} />
        </label>
        <TerminalButton size="small" variant="secondary" onClick={() => (anyFolded ? compound.expandAll() : compound.collapseAll())}>
          {anyFolded ? 'Unfold all' : 'Fold all'}
        </TerminalButton>
        <div className="ml-1"><TerminalToggle size="small" checked={!!layer} onChange={onLayer} label="Namespaces" /></div>
        <span className="ml-auto hidden text-xs text-studio-faint lg:inline">Hover to trace · click to open · right-click for more</span>
      </div>
      <div ref={box} className="relative min-h-0 flex-1" style={{ opacity: ready ? 1 : 0, transition: 'opacity 200ms' }}>
        <KGraphCanvas
          nodes={traced.nodes} edges={traced.edges} nodeTypes={nodeTypes} edgeTypes={edgeTypes}
          onNodesChange={onNodesChange}
          onNodeMouseEnter={(_, n) => setHovered(n.id)} onNodeMouseLeave={(_, n) => setHovered((h) => (h === n.id ? null : h))}
          onNodeClick={onNodeClick} onPaneClick={() => setPinned(null)}
          nodesDraggable nodesConnectable={false} elementsSelectable={false} waypointsEditable={false}
          defaultEdgeOptions={defaultEdgeOptions} contextMenu={menu}
          theme={look.canvas} showMiniMap={groupCount > 3} miniMap={miniMap} showBackground backgroundGap={24} dotColor={look.s.line}
          style={{ width: '100%', height: '100%' }}
        >
          <Organizer layoutKey={layoutKey} choice={choice} extra={extra} onDone={markReady} />
          <div className="pointer-events-none absolute left-3 top-3 z-10"><div className="pointer-events-auto"><FitButton /></div></div>
        </KGraphCanvas>
      </div>
      <div className="flex-none max-md:hidden"><Legend look={look} /></div>
    </div>
  )
}
