import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { KGraphCanvas, Handle, LabeledEdge, useKGraph } from '@quantumwake/kgraph'
import { AnimatedEdge, useCompoundView, focusGraph } from '@quantumwake/kgraph-extended'
import { StatusDot, TerminalButton, useAppShell } from '@quantumwake/terminal-ux-components'
import { Building2, Users, User, Cog, Bot, KeyRound, Fingerprint, Lock, Radio, Plus, ChevronRight, ChevronDown, Layers } from 'lucide-react'
import { personName, personParts } from '../lib/people'
import { copyText, only, tidy, useEdgeOverrides, viewOnly } from '../graphkit/canvasMenu'
import { FitButton, LayoutPicker, Organizer, TracePicker } from '../graphkit/canvas'
import { loadPrefs, pickLayout, pickTrace, savePrefs } from '../graphkit/layouts'
import { useCanvasLook } from '../graphkit/theme'
import { NS_ID, SIZE, buildIdentity, isDense, memberId, nodeOf, selectionOf, structureKey } from './identityModel'
import { FRAME_HEADER, FRAME_PADDING, drawEdges, fitFor, foldedHome, freshFolds, labelled, organizeExtra, tints } from './identityView'

// IdentityGraph — the organization on the canvas (RFC-0012): its seats in
// frames (the organization, and each team), their credentials and live
// sessions, and what they hold in the namespaces. identityModel.js builds
// the graph; this file draws it the way the operator console draws the
// cluster (ui/src/topology/TopologyGraph.jsx), with the same controls:
//
//   identity graph → buildIdentity (identityModel.js) → positions (this
//     file) → useCompoundView (fold frames, fit frames) → drawEdges
//     (identityView.js: ends, colours, routes) → focusGraph (hover trace)
//     → KGraphCanvas
//
// Layout: the canvas lays the graph out (kgraph `organize`) with the
// layout picked in the toolbar, and again when the shape changes (a seat
// opens or closes, a frame folds). The layered and tree layouts read left
// to right, the way the model reads: organization → credentials →
// namespaces. The choice and the trace mode are kept per viewer in the
// browser (graphkit layouts.js). Dragged positions are kept for the page.
//
// Folding: each team is a frame that folds to a chip with its numbers;
// edges into a folded frame merge onto it. A dense organization
// (identityModel isDense) starts with its teams folded. The organization
// is the root node, as the Directory is in the topology, so the radial
// layouts put it in the centre with the teams and seats round it.
//
// Fit: never smaller than identityView MIN_ZOOM, so the cards stay
// readable; past it the view frames the organization and the nodes
// nearest it, and the person pans. On a phone Fit shows the whole graph,
// smaller. "Find my seat" unfolds the team that holds your seat first.
//
// Edges: their ends follow the layout, and an edge that would run under a
// card is routed round it (identityView drawEdges, graphkit routing).
//
// Tracing: hover a node to light what it depends on and what depends on
// it; a frame stands for its seats. A click opens the inspector and pins
// the trace there; a click on the canvas lets go.
//
// Gestures (each routes back to the console):
//   click            → onSelect(selection)    opens the item in its row (an "open")
//   Find my seat, Trace, a click on the canvas → onPin(selection)  the selection stays
//                                             in the graph and pins the trace
//   chevron          → onToggle(memberId)     show or hide its credentials
//   `+` organization → onSeat()               seat a member
//   `+` member       → onCredential(memberId) key · public key · enrollment
//   drag a member's right handle onto the namespaces → onGrant(memberId)
// Nothing on the canvas mutates; the `+` and the drag open dialogs.

// The handles a grant is dragged with: out of a member on its right, into
// the namespaces on its left. They are the sides the LR layouts join.
const OUT = 'source-3'
const IN = 'target-2'

const ring = (data) => (data.focusColor ? { boxShadow: `0 0 0 2px ${data.focusColor}` } : undefined)
const stop = (fn) => (e) => { e.stopPropagation(); fn() }
const noDrag = (e) => e.stopPropagation()

// ── nodes ───────────────────────────────────────────────────────────────

// Card: an entity node. The coloured left edge says what it is; the trace
// ring comes from focusGraph; the selection lifts the border.
function Card({ data, tint, icon, kind, title, sub, mono, dashed, children, ...rest }) {
  return (
    <div {...rest} className={`flex items-center gap-2.5 border bg-studio-card px-2.5 font-sans ${data.selected ? 'border-studio-accent' : 'border-studio-line'}`}
      style={{ width: SIZE.width, height: SIZE.height, borderLeft: `3px solid ${tint}`, borderStyle: dashed ? 'dashed' : undefined, ...ring(data) }}>
      <span className="grid h-7 w-7 flex-none place-items-center bg-studio-selected" style={{ color: tint }}>{icon}</span>
      <span className="min-w-0 flex-1">
        <span className="block truncate text-[10px] font-semibold uppercase tracking-[0.06em] text-studio-quiet">{kind}</span>
        <span className={`block truncate text-[13px] font-semibold text-studio-text ${mono ? 'font-mono' : ''}`}>{title}</span>
        {sub && <span className="block truncate text-[11px] text-studio-faint">{sub}</span>}
      </span>
      {children}
    </div>
  )
}

const MEMBER_ICON = { person: User, service: Cog, agent: Bot }
const iconButton = 'grid h-5 w-5 place-items-center text-studio-faint hover:bg-studio-selected hover:text-studio-text'

// MemberNode: a seat, named by the console's one rule (lib/people).
function MemberNode({ data }) {
  const who = personParts(data)
  const Icon = MEMBER_ICON[data.kind] || User
  const parts = [`${data.creds} credential${data.creds === 1 ? '' : 's'}`]
  if (data.live) parts.push('recent sign-in')
  if (data.owns) parts.push(`owns ${data.owns}`)
  if (data.granted) parts.push(`granted ${data.granted}`)
  const title = [who.name, who.email, who.username, data.kind, data.teams.length ? `teams: ${data.teams.join(', ')}` : ''].filter(Boolean).join(' · ')
  return (
    <Card data={data} tint={data.tints[data.kind]} icon={<Icon size={15} aria-hidden />} title={<>{who.name}{data.self && <span className="font-normal text-studio-faint"> (you)</span>}</>}
      kind={`${data.kind}${data.is_admin ? ' · admin' : ''}`} sub={parts.join(' · ')}>
      <span className="flex flex-none flex-col items-center gap-0.5" title="">
        {data.canAct && <button type="button" aria-label="Add a sign-in key" title="Add a sign-in key" onMouseDown={noDrag} onClick={stop(() => data.onCredential(data.id))} className={iconButton}><Plus size={13} aria-hidden /></button>}
        {data.creds > 0 && (
          <button type="button" aria-label={data.open ? 'Hide credentials' : 'Show credentials'} aria-expanded={data.open} title={data.open ? 'Hide credentials' : 'Show credentials'}
            onMouseDown={noDrag} onClick={stop(() => data.onToggle(data.id))} className={iconButton}>
            {data.open ? <ChevronDown size={13} aria-hidden /> : <ChevronRight size={13} aria-hidden />}
          </button>
        )}
      </span>
      <span className="sr-only">{title}</span>
      <Handle id={OUT} type="source" position="right" />
    </Card>
  )
}

const CRED_ICON = { password: Lock, api_key: KeyRound, public_key: Fingerprint }

function CredentialNode({ data }) {
  const expired = data.expires_at && new Date(data.expires_at) < new Date()
  const Icon = CRED_ICON[data.kind] || KeyRound
  const caps = data.kind === 'password' ? 'full' : (data.caps || []).join(' · ') || '—'
  return (
    <Card data={data} tint={expired ? 'var(--studio-danger)' : data.tints.credential} icon={<Icon size={15} aria-hidden />} mono
      kind={`${(data.kind || '').replace('_', ' ')}${expired ? ' · expired' : ''}`}
      title={<>{data.label || '—'}{data.key_prefix && <span className="font-normal text-studio-faint"> · {data.key_prefix}…</span>}</>} sub={caps} />
  )
}

function SessionsNode({ data }) {
  return <Card data={data} tint={data.tints.sessions} icon={<Radio size={15} aria-hidden />} kind="Sessions" title={data.count > 0 ? 'Signed in' : 'Not signed in'} sub="In the last 15 minutes" />
}

// NamespacesNode: the organization's namespaces, a count; click opens the
// searchable list. The whole node is a drop target: kgraph resolves a
// drop with closest('[data-handleid]'), so a member dropped on it is a
// grant (the dialog then asks which namespace).
function NamespacesNode({ id, data }) {
  return (
    <Card data={data} tint={data.tints.namespaces} icon={<Layers size={15} aria-hidden />} kind="Namespaces" mono dashed
      title={data.count.toLocaleString()} sub="Click to search · drop a member to give access"
      data-handleid={IN} data-nodeid={id} data-handletype="target">
      <Handle id={IN} type="target" position="left" />
    </Card>
  )
}

// OrgNode: the organization, at the root (the topology's Directory).
// Its `+` seats a member.
function OrgNode({ data }) {
  const words = `${data.members} member${data.members === 1 ? '' : 's'} · ${data.namespaces.toLocaleString()} namespace${data.namespaces === 1 ? '' : 's'}`
  return (
    <Card data={data} tint={data.tints.namespaces} icon={<Building2 size={15} aria-hidden />} kind="Organization" title={data.label} mono sub={words}>
      {data.admin && <button type="button" aria-label="Seat a member" title="Seat a member" onMouseDown={noDrag} onClick={stop(data.onSeat)} className={iconButton}><Plus size={14} aria-hidden /></button>}
    </Card>
  )
}

// FrameNode: a team. Unfolded it is a frame round its seats (sized by
// useCompoundView); folded it is a chip with its numbers.
function FrameNode({ data, width, height }) {
  const tint = data.tints.team
  const words = `${data.seats} member${data.seats === 1 ? '' : 's'} · ${data.grants} namespace${data.grants === 1 ? '' : 's'}`
  const header = (
    <div className="pointer-events-auto flex cursor-grab flex-col gap-1 px-3 pt-2 font-sans" style={{ height: data.collapsed ? undefined : FRAME_HEADER - 6 }}>
      <div className="flex items-center gap-2">
        {data.onToggle && (
          <button type="button" aria-label={data.collapsed ? `Unfold ${data.label}` : `Fold ${data.label}`} aria-expanded={!data.collapsed}
            onMouseDown={noDrag} onClick={stop(data.onToggle)} className={iconButton}>
            <ChevronDown size={14} aria-hidden style={{ transform: data.collapsed ? 'rotate(-90deg)' : 'none', transition: 'transform 150ms' }} />
          </button>
        )}
        <Users size={14} aria-hidden className="flex-none" style={{ color: tint }} />
        <span className="min-w-0 truncate text-[13px] font-semibold text-studio-text">{data.label}</span>
        <span className="text-[10px] font-semibold uppercase tracking-[0.06em] text-studio-quiet">team</span>
      </div>
      <div className="whitespace-nowrap text-[11px] text-studio-faint">{words}</div>
    </div>
  )

  if (data.collapsed) {
    return (
      <div className={`pointer-events-auto border bg-studio-card pb-2 ${data.selected ? 'border-studio-accent' : 'border-studio-line'}`} style={{ minWidth: 248, borderLeft: `3px solid ${tint}`, ...ring(data) }}>
        {header}
      </div>
    )
  }
  return (
    // The body is see-through: the canvas draws edges under the nodes.
    <div className="border border-dashed bg-studio-panel/40" style={{ width, height, borderColor: data.selected ? 'var(--studio-accent)' : 'var(--studio-line)', borderTopWidth: 3, borderTopStyle: 'solid', borderTopColor: tint, ...ring(data) }}>
      <div className="bg-studio-panel">{header}</div>
    </div>
  )
}

const nodeTypes = { org: OrgNode, frame: FrameNode, member: MemberNode, credential: CredentialNode, sessions: SessionsNode, namespaces: NamespacesNode }
const edgeTypes = { default: AnimatedEdge, routed: LabeledEdge }

// SeatButton opens your own seat and frames it. A seat in a folded team
// is not drawn: `onFind` unfolds the team first and the view is framed
// once the layout has run (it returns false then).
function SeatButton({ id, onPin, onFind }) {
  const { fitView } = useKGraph()
  const find = () => {
    onPin({ type: 'member', id })
    if (!onFind()) return
    fitView({ nodes: [memberId(id)], maxZoom: 1, padding: 0.3, duration: 300 })
  }
  return <TerminalButton size="small" variant="ghost" onClick={find}>Find me</TerminalButton>
}

// Legend: what the colours mean.
function Legend({ look }) {
  const t = tints(look.s)
  const dot = (color, label) => <StatusDot color={color} label={label} size={7} labelTone="text" />
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-1 border-t border-studio-line bg-studio-header px-3 py-2 text-xs text-studio-faint">
      <span className="font-semibold uppercase tracking-[0.06em] text-studio-quiet">Members</span>
      {dot(t.person, 'Person')}{dot(t.service, 'Service')}{dot(t.agent, 'Agent')}{dot(t.credential, 'Credential')}{dot(t.sessions, 'Sign-ins, last 15 minutes')}
      <span className="font-semibold uppercase tracking-[0.06em] text-studio-quiet">Trace</span>
      {dot(look.trace.upstream, 'Depends on')}{dot(look.trace.downstream, 'Depended on by')}
    </div>
  )
}

// menuFor builds the right-click menu (kgraph `contextMenu`): each item
// opens something (the inspector, a dialog), folds, or copies; nothing
// mutates. The library's view items are kept, its delete items are not
// (graphkit canvasMenu viewOnly).
function menuFor(target, defaults, ctx) {
  const { compound, handlers, onGrant, say, tidyUp, selfId, viewer, traceFrom, onPin } = ctx
  const focus = only(defaults, ['Focus'])
  if (target.kind === 'pane') {
    return tidy([
      { label: 'Tidy up', onSelect: tidyUp },
      { label: 'Fold every team', onSelect: () => compound.collapseAll() },
      { label: 'Unfold every team', onSelect: () => compound.expandAll() },
      { type: 'separator' },
      ...(selfId ? [{ label: 'Find me', onSelect: () => onPin({ type: 'member', id: selfId }) }] : []),
      ...(viewer.is_admin ? [{ label: 'Seat a member…', icon: '+', onSelect: handlers.onSeat }] : []),
      { label: 'Browse namespaces', onSelect: () => handlers.onSelect({ type: 'namespaces' }) },
      { type: 'separator' },
      ...viewOnly(defaults).filter((i) => i.label !== 'Select all'),
    ])
  }
  if (target.kind === 'edge') {
    const m = target.edge.data?.member
    return tidy([
      ...(m ? [{ label: 'Show what this member has', onSelect: () => handlers.onSelect({ type: 'member', id: m }) }, { type: 'separator' }] : []),
      ...viewOnly(defaults),
    ])
  }

  const n = target.node
  const d = n.data
  const open = selectionOf(n)
  const trace = { label: 'Trace what depends on it', onSelect: () => traceFrom(open) }
  switch (n.type) {
    case 'org':
      return tidy([
        { label: 'Open the organization', onSelect: () => handlers.onSelect(open) },
        ...(d.admin ? [{ label: 'Seat a member…', icon: '+', onSelect: handlers.onSeat }] : []),
        trace,
        { type: 'separator' },
        { label: 'Copy organization short name', onSelect: () => copyText(d.label, 'organization short name', say) },
        { type: 'separator' }, ...focus,
      ])
    case 'frame':
      return tidy([
        { label: `Open the team ${d.label}`, onSelect: () => handlers.onSelect(open) },
        { label: compound.collapsed.has(n.id) ? 'Unfold' : 'Fold', onSelect: () => compound.toggle(n.id) },
        trace,
        { type: 'separator' },
        { label: 'Copy team name', onSelect: () => copyText(d.label, 'team name', say) },
        { type: 'separator' }, ...focus,
      ])
    case 'member':
      return tidy([
        { label: `Open ${personName(d)}`, onSelect: () => handlers.onSelect(open) },
        ...(d.creds > 0 ? [{ label: d.open ? 'Hide credentials' : 'Show credentials', onSelect: () => handlers.onToggle(d.id) }] : []),
        trace,
        { type: 'separator' },
        { label: 'Give access…', onSelect: () => onGrant(d.id) },
        ...(d.canAct ? [{ label: 'Add a sign-in key…', icon: '+', onSelect: () => handlers.onCredential(d.id) }] : []),
        { type: 'separator' },
        { label: 'Copy identity id', onSelect: () => copyText(d.identity_id, 'identity id', say) },
        { label: 'Copy username', onSelect: () => copyText(d.username, 'username', say) },
        { type: 'separator' }, ...focus,
      ])
    case 'credential':
      return tidy([
        { label: 'Open credential', onSelect: () => handlers.onSelect(open) },
        trace,
        { label: 'Copy credential id', onSelect: () => copyText(d.id, 'credential id', say) },
        ...(d.key_prefix ? [{ label: 'Copy key prefix', onSelect: () => copyText(d.key_prefix, 'key prefix', say) }] : []),
        { type: 'separator' }, ...focus,
      ])
    case 'sessions':
      return tidy([{ label: 'List the sign-ins', onSelect: () => handlers.onSelect(open) }, { type: 'separator' }, ...focus])
    case 'namespaces':
      return tidy([{ label: 'Search namespaces', onSelect: () => handlers.onSelect(open) }, trace, { type: 'separator' }, ...focus])
    default:
      return viewOnly(defaults)
  }
}

export default function IdentityGraph({ graph, teams, selection, open, onSelect, onPin, onToggle, onSeat, onCredential, onGrant, onSay }) {
  const look = useCanvasLook()
  const viewer = graph?.viewer || {}
  const prefsKey = `statefs-home:identity-graph:${viewer.username || ''}`
  const prefs = useMemo(() => loadPrefs(prefsKey), [prefsKey])
  const [choice, setChoice] = useState(() => pickLayout(prefs.layout, 'layered'))
  const [trace, setTrace] = useState(() => pickTrace(prefs.trace))
  const [ready, setReady] = useState(false)
  const pickChoice = (c) => { setChoice(c); savePrefs(prefsKey, { layout: c }) }
  const pickTraceMode = (t) => { setTrace(t); savePrefs(prefsKey, { trace: t }) }

  // ── the model, with the gestures and the look on each node ──────────
  const model = useMemo(() => buildIdentity({ g: graph, teams, open }), [graph, teams, open])
  const handlers = useMemo(() => ({ onSelect, onToggle, onSeat, onCredential }), [onSelect, onToggle, onSeat, onCredential])
  const t = useMemo(() => tints(look.s), [look])
  const selectedId = nodeOf(selection)

  // ── positions: the layout's and the viewer's drags, for the page ─────
  const [pos, setPos] = useState({})
  const placed = useMemo(() => model.nodes.map((n) => {
    const p = pos[n.id] || (n.parentId && pos[n.parentId]) || null
    const data = { ...n.data, ...handlers, tints: t, selected: n.id === selectedId }
    return p ? { ...n, position: p, data } : { ...n, data }
  }), [model.nodes, pos, handlers, t, selectedId])
  const onNodesChange = useCallback((changes) => {
    const moves = changes.filter((c) => c.type === 'position' && c.position)
    if (!moves.length) return
    setPos((prev) => {
      const next = { ...prev }
      for (const c of moves) next[c.id] = c.position
      return next
    })
  }, [])

  // ── folding: a dense organization starts with its teams folded, and a
  // team that arrives later (the teams answer after the graph) does too;
  // a team seen before keeps what the person did to it (freshFolds).
  const first = useMemo(() => freshFolds(model, new Set(), isDense(graph)), []) // eslint-disable-line react-hooks/exhaustive-deps
  const seenFrames = useRef(first.seen)
  const compound = useCompoundView(placed, model.edges, { initiallyCollapsed: first.fold, padding: FRAME_PADDING, header: FRAME_HEADER, minWidth: 248 })
  useEffect(() => {
    const next = freshFolds(model, seenFrames.current, isDense(graph))
    seenFrames.current = next.seen
    if (next.fold.length) compound.setCollapsed([...compound.collapsed, ...next.fold])
  }, [model, graph, compound])

  // ── edges: ends that follow the layout, colours, the viewer's choices
  const edgeView = useEdgeOverrides()
  const painted = useMemo(() => drawEdges(compound.edges, compound.nodes, choice, look.s, edgeView.apply), [compound.edges, compound.nodes, choice, look, edgeView])

  // ── tracing: the selection pins it, else the hovered node ───────────
  const [hovered, setHovered] = useState(null)
  const shown = new Set(compound.nodes.map((n) => n.id))
  const focusId = (selectedId && shown.has(selectedId) ? selectedId : null) || hovered
  const traced = useMemo(
    () => focusGraph(compound.nodes, painted, focusId, { mode: trace, compound: true, colors: look.trace, dim: 0.16 }),
    [compound.nodes, painted, focusId, trace, look],
  )
  // Labels: when more than LABELS_AT edges carry one, they cover each
  // other where the edges meet the namespaces; then only the traced
  // edges keep theirs (hover a seat to read what it holds).
  const edges = useMemo(() => labelled(traced.edges, focusId), [traced.edges, focusId])
  const traceFrom = useCallback((sel) => { setTrace('downstream'); onPin(sel) }, [onPin])

  // ── layout runs ──────────────────────────────────────────────────────
  const [tick, setTick] = useState(0)
  const folded = [...compound.collapsed].sort().join('|')
  const layoutKey = `${structureKey(model)}#${folded}#${choice}#${tick}`
  // seek: a node to frame once the next layout has run (your seat, after
  // its team unfolds); otherwise the layout's Fit.
  const [seek, setSeek] = useState(null)
  const markReady = useCallback(() => { setReady(true); setSeek(null) }, [])
  const narrow = !!useAppShell()?.narrow
  const fit = useMemo(() => (seek ? { nodes: [seek], maxZoom: 1, padding: 0.3 } : fitFor(choice, narrow)), [seek, choice, narrow])
  const box = useRef(null)
  const extra = useCallback((c) => {
    const r = box.current?.getBoundingClientRect()
    return organizeExtra(c, r && r.height > 0 ? r.width / r.height : 1.6)
  }, [])
  // tidyUp: forget the viewer's drags and edge choices, and lay out again.
  const tidyUp = useCallback(() => { setPos({}); edgeView.reset(); setTick((n) => n + 1) }, [edgeView])
  useEffect(() => { setPos({}) }, [choice])

  const self = (graph?.members || []).find((m) => m.username === viewer.username)
  // findSeat: unfold the team that hides your seat, and frame the seat
  // after the layout. Returns whether the seat is drawn now.
  const findSeat = useCallback(() => {
    const id = self && memberId(self.id)
    const home = id && foldedHome(model, id, compound.collapsed)
    if (!home) return true
    setSeek(id)
    compound.toggle(home)
    return false
  }, [self, model, compound])
  const menu = useCallback((target, defaults) => menuFor(target, defaults, {
    compound, handlers, onGrant, say: onSay, tidyUp, selfId: self?.id, viewer, traceFrom, onPin,
  }), [compound, handlers, onGrant, onSay, tidyUp, self?.id, viewer, traceFrom, onPin])

  // A drag from a member's right handle dropped on the namespaces = a grant.
  const connect = (c) => {
    if (!c.source.startsWith('m:') || c.target !== NS_ID) return
    onGrant(c.source.slice(2))
  }

  const miniMap = useMemo(() => ({ ...look.miniMap, nodeColor: (n) => (n.type === 'frame' ? 'transparent' : look.s.dashed) }), [look])
  const anyFolded = compound.collapsed.size > 0

  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex flex-none flex-wrap items-center gap-2 border-b border-studio-line bg-studio-header px-3 py-2">
        <LayoutPicker value={choice} onChange={pickChoice} />
        <TracePicker value={trace} onChange={pickTraceMode} />
        <TerminalButton size="small" variant="secondary" onClick={() => (anyFolded ? compound.expandAll() : compound.collapseAll())}>
          {anyFolded ? 'Unfold all' : 'Fold all'}
        </TerminalButton>
        <span className="ml-auto hidden text-xs text-studio-faint lg:inline">Hover to trace · click to open · drag a member onto the namespaces to give access · right-click for more</span>
      </div>
      <div ref={box} className="relative min-h-0 flex-1" style={{ opacity: ready ? 1 : 0, transition: 'opacity 200ms' }}>
        <KGraphCanvas
          nodes={traced.nodes} edges={edges} nodeTypes={nodeTypes} edgeTypes={edgeTypes}
          onNodesChange={onNodesChange} onEdgesChange={edgeView.onEdgesChange}
          onNodeMouseEnter={(_, n) => setHovered(n.id)} onNodeMouseLeave={(_, n) => setHovered((h) => (h === n.id ? null : h))}
          onNodeClick={(_, n) => onSelect(selectionOf(n))} onPaneClick={() => onPin(null)}
          nodesDraggable nodesConnectable elementsSelectable={false} waypointsEditable={false}
          contextMenu={menu} onConnect={connect}
          theme={look.canvas} showMiniMap={!narrow && isDense(graph)} miniMap={miniMap} showBackground backgroundGap={24} dotColor={look.s.line}
          style={{ width: '100%', height: '100%' }}
        >
          <Organizer layoutKey={layoutKey} choice={choice} extra={extra} onDone={markReady} area={box} fit={fit} />
          <div className="pointer-events-none absolute left-3 top-3 z-10">
            <div className="pointer-events-auto flex gap-1"><FitButton fit={fit} area={box} />{self && <SeatButton id={self.id} onPin={onPin} onFind={findSeat} />}</div>
          </div>
        </KGraphCanvas>
      </div>
      <div className="flex-none max-md:hidden"><Legend look={look} /></div>
    </div>
  )
}
