import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { KGraphCanvas, Handle, LabeledEdge, nodeRects, useKGraph } from '@quantumwake/kgraph'
import { AnimatedEdge, useCompoundView, focusGraph } from '@quantumwake/kgraph-extended'
import { StatusDot, TerminalButton, useAppShell } from '@quantumwake/terminal-ux-components'
import { Building2, Users, User, Cog, Bot, KeyRound, Fingerprint, Lock, Radio, Plus, ChevronRight, ChevronDown, Layers } from 'lucide-react'
import { personName, personParts } from '../lib/people'
import { copyText, only, tidy, useEdgeOverrides, viewOnly } from '../graphkit/canvasMenu'
import { FitButton, LayoutPicker, Organizer, TracePicker } from '../graphkit/canvas'
import { alignEdges, loadPrefs, pickLayout, pickTrace, savePrefs } from '../graphkit/layouts'
import { useCanvasLook } from '../graphkit/theme'
import { RING_LAYOUTS } from './identityLayout'
import { NS_ID, ORG_ID, SIZE, buildIdentity, isDense, memberId, nodeOf, selectionOf, structureKey } from './identityModel'

// IdentityGraph — the organization on the canvas (RFC-0012): its seats in
// frames (the organization, and each team), their credentials and live
// sessions, and what they hold in the namespaces. identityModel.js builds
// the graph; this file draws it the way the operator console draws the
// cluster (ui/src/topology/TopologyGraph.jsx), with the same controls:
//
//   identity graph → buildIdentity (identityModel.js) → positions (this
//     file) → useCompoundView (fold frames, fit frames) → alignEdges (edge
//     ends follow the layout) → focusGraph (hover trace) → KGraphCanvas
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
// Fit: never smaller than MIN_ZOOM, so the cards stay readable; past it
// the view holds the organization and the person pans. On a phone Fit
// shows the whole graph, smaller.
//
// Tracing: hover a node to light what it depends on and what depends on
// it; a frame stands for its seats. A click opens the inspector and pins
// the trace there; a click on the canvas lets go.
//
// Gestures (each routes back to the console):
//   click            → onSelect(selection)    the inspector opens
//   chevron          → onToggle(memberId)     show or hide its credentials
//   `+` organization → onSeat()               seat a member
//   `+` member       → onCredential(memberId) key · public key · enrollment
//   drag a member's right handle onto the namespaces → onGrant(memberId)
// Nothing on the canvas mutates; the `+` and the drag open dialogs.

// The frame's title strip and inside margin: useCompoundView and the
// layout leave this much room.
const FRAME_HEADER = 54
const FRAME_PADDING = 14
const LR = 'LR'
// The columns of the LR layouts are this far apart, so the access labels
// ("owns 2 · granted 1 (1 read)") fit between the cards.
const LAYER_GAP = 170
// FIT: never larger than life, and never so small that a card cannot be
// read: past MIN_ZOOM the view holds the organization and the person pans.
const MIN_ZOOM = 0.7
const DIRECTED = new Set(['layered', 'tree'])
// The radial, concentric and circle choices use the identity graph's own
// ring layouts (identityLayout.js): the library's place the wide cards on
// rings too large for one screen.
// The organization is the place to start where the layout puts it first
// (left) or in the middle (radial, concentric); circle, force and grid
// keep the middle of the picture.
const CENTRED = new Set(['radial', 'concentric'])
const fitFor = (choice, narrow) => {
  // A phone has no room for a readable whole: Fit shows all of it smaller,
  // and the person zooms in.
  if (narrow) return { maxZoom: 1 }
  if (DIRECTED.has(choice)) return { maxZoom: 1, minZoom: MIN_ZOOM, anchor: ORG_ID, anchorAt: 'left' }
  if (CENTRED.has(choice)) return { maxZoom: 1, minZoom: MIN_ZOOM, anchor: ORG_ID, anchorAt: 'center' }
  return { maxZoom: 1, minZoom: MIN_ZOOM }
}
const LABELS_AT = 3

// The handles a grant is dragged with: out of a member on its right, into
// the namespaces on its left. They are the sides the LR layouts join.
const OUT = 'source-3'
const IN = 'target-2'

const ring = (data) => (data.focusColor ? { boxShadow: `0 0 0 2px ${data.focusColor}` } : undefined)
const stop = (fn) => (e) => { e.stopPropagation(); fn() }
const noDrag = (e) => e.stopPropagation()

// tints: the colour of each kind of node, from the theme's series colours
// (state colours carry state only). The trace uses series 0 and 4.
export const tints = (s) => ({ person: s.series[2], service: s.series[3], agent: s.series[6], credential: s.series[1], sessions: s.textQuiet, team: s.link, namespaces: s.accent })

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
  if (data.live) parts.push(`${data.live} live`)
  if (data.owns) parts.push(`owns ${data.owns}`)
  if (data.granted) parts.push(`granted ${data.granted}`)
  const title = [who.name, who.email, who.username, data.kind, data.teams.length ? `teams: ${data.teams.join(', ')}` : ''].filter(Boolean).join(' · ')
  return (
    <Card data={data} tint={data.tints[data.kind]} icon={<Icon size={15} aria-hidden />} title={<>{who.name}{data.self && <span className="font-normal text-studio-faint"> (you)</span>}</>}
      kind={`${data.kind}${data.is_admin ? ' · admin' : ''}`} sub={parts.join(' · ')}>
      <span className="flex flex-none flex-col items-center gap-0.5" title="">
        {data.canAct && <button type="button" aria-label="Add a credential" title="Add a credential" onMouseDown={noDrag} onClick={stop(() => data.onCredential(data.id))} className={iconButton}><Plus size={13} aria-hidden /></button>}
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
  return <Card data={data} tint={data.tints.sessions} icon={<Radio size={15} aria-hidden />} kind="Sessions" title={`${data.count} live`} sub="Click to list" />
}

// NamespacesNode: the organization's namespaces, a count; click opens the
// searchable list. The whole node is a drop target: kgraph resolves a
// drop with closest('[data-handleid]'), so a member dropped on it is a
// grant (the dialog then asks which namespace).
function NamespacesNode({ id, data }) {
  return (
    <Card data={data} tint={data.tints.namespaces} icon={<Layers size={15} aria-hidden />} kind="Namespaces" mono dashed
      title={data.count.toLocaleString()} sub="Click to search · drop a member to grant"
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
  const words = `${data.seats} seat${data.seats === 1 ? '' : 's'} · ${data.grants} team grant${data.grants === 1 ? '' : 's'}`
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

// ROUTED: in the layouts with a direction, the access edges (seat or team
// → namespaces) cross the credential column. They are drawn by kgraph's
// LabeledEdge, which routes round the cards in the way (`route: 'auto'`,
// with every card but the two ends and the open team frames as an
// obstacle), in place of the layout's own bends.
const ROUTED = new Set(['grant', 'teamGrant'])
// An open team frame is a container, not an obstacle, but its title strip
// is: an edge drawn over it hides the team's name.
function route(edges, nodes) {
  const solid = nodes.filter((n) => n.type !== 'frame' || n.data.collapsed)
  const strips = nodes.filter((n) => n.type === 'frame' && !n.data.collapsed && n.width)
    .map((n) => ({ id: n.id, rect: { x: n.position.x, y: n.position.y, width: n.width, height: FRAME_HEADER } }))
  let lane = 0
  return edges.map((e) => {
    if (!ROUTED.has(e.data?.kind)) return e
    const obstacles = [...nodeRects(solid, [e.source, e.target]), ...strips.filter((f) => f.id !== e.source).map((f) => f.rect)]
    return { ...e, type: 'routed', waypoints: undefined, data: { ...e.data, route: 'auto', obstacles, lane: lane++, labelMode: 'always' } }
  })
}

// routedLook: LabeledEdge takes its colour as `stroke` and fades with
// `dim`, so the trace's colour and fade are given to it that way.
const routedLook = (e, focusId) => {
  if (e.type !== 'routed') return e
  const d = e.data
  return { ...e, data: { ...d, stroke: d.focusColor || d.color, dim: !!focusId && !d.focus } }
}

// paint: each edge's colour, width and dash, from its kind. Access edges
// carry the labels; a seat's other teams are dashed; live sessions flow.
function paint(edges, look) {
  const s = look.s
  return edges.map((e) => {
    const d = e.data || {}
    if (d.kind === 'grant' || d.kind === 'teamGrant') return { ...e, data: { ...d, color: s.textQuiet, width: d.kind === 'teamGrant' ? 1.75 : 1.25, animation: 'none' } }
    if (d.kind === 'session') return { ...e, data: { ...d, color: s.link, width: 1.25, animation: { kind: 'particles', speed: 50, count: 2 } } }
    if (d.kind === 'holds') return { ...e, data: { ...d, color: s.dashed, width: 1, dash: '3 4', animation: 'none' } }
    if (d.kind === 'alsoIn') return { ...e, data: { ...d, color: s.dashed, width: 1, dash: '4 4', animation: 'none' } }
    return { ...e, data: { ...d, color: s.dashed, width: 1, animation: 'none' } }
  })
}

// SeatButton frames your own seat and opens it.
function SeatButton({ id, onSelect }) {
  const { fitView } = useKGraph()
  return (
    <TerminalButton size="small" variant="ghost" onClick={() => { onSelect({ type: 'member', id }); fitView({ nodes: [memberId(id)], maxZoom: 1, padding: 0.3, duration: 300 }) }}>
      Find my seat
    </TerminalButton>
  )
}

// Legend: what the colours mean.
function Legend({ look }) {
  const t = tints(look.s)
  const dot = (color, label) => <StatusDot color={color} label={label} size={7} labelTone="text" />
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-1 border-t border-studio-line bg-studio-header px-3 py-2 text-xs text-studio-faint">
      <span className="font-semibold uppercase tracking-[0.06em] text-studio-quiet">Seats</span>
      {dot(t.person, 'Person')}{dot(t.service, 'Service')}{dot(t.agent, 'Agent')}{dot(t.credential, 'Credential')}{dot(t.sessions, 'Live sessions')}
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
  const { compound, handlers, onGrant, say, tidyUp, selfId, viewer, traceFrom } = ctx
  const focus = only(defaults, ['Focus'])
  if (target.kind === 'pane') {
    return tidy([
      { label: 'Tidy up', onSelect: tidyUp },
      { label: 'Fold every team', onSelect: () => compound.collapseAll() },
      { label: 'Unfold every team', onSelect: () => compound.expandAll() },
      { type: 'separator' },
      ...(selfId ? [{ label: 'Find my seat', onSelect: () => handlers.onSelect({ type: 'member', id: selfId }) }] : []),
      ...(viewer.is_admin ? [{ label: 'Seat a member…', icon: '+', onSelect: handlers.onSeat }] : []),
      { label: 'Browse namespaces', onSelect: () => handlers.onSelect({ type: 'namespaces' }) },
      { type: 'separator' },
      ...viewOnly(defaults).filter((i) => i.label !== 'Select all'),
    ])
  }
  if (target.kind === 'edge') {
    const m = target.edge.data?.member
    return tidy([
      ...(m ? [{ label: 'Show what this seat holds', onSelect: () => handlers.onSelect({ type: 'member', id: m }) }, { type: 'separator' }] : []),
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
        { label: 'Grant a namespace…', onSelect: () => onGrant(d.id) },
        ...(d.canAct ? [{ label: 'Add a credential…', icon: '+', onSelect: () => handlers.onCredential(d.id) }] : []),
        { type: 'separator' },
        { label: 'Copy identity id', onSelect: () => copyText(d.identity_id, 'identity id', say) },
        { label: 'Copy username', onSelect: () => copyText(d.username, 'username', say) },
        { type: 'separator' }, ...focus,
      ])
    case 'credential':
      return tidy([
        { label: 'Open credential', onSelect: () => handlers.onSelect(open) },
        { label: 'Copy credential id', onSelect: () => copyText(d.id, 'credential id', say) },
        ...(d.key_prefix ? [{ label: 'Copy key prefix', onSelect: () => copyText(d.key_prefix, 'key prefix', say) }] : []),
        { type: 'separator' }, ...focus,
      ])
    case 'sessions':
      return tidy([{ label: 'List live sessions', onSelect: () => handlers.onSelect(open) }, { type: 'separator' }, ...focus])
    case 'namespaces':
      return tidy([{ label: 'Search namespaces', onSelect: () => handlers.onSelect(open) }, trace, { type: 'separator' }, ...focus])
    default:
      return viewOnly(defaults)
  }
}

export default function IdentityGraph({ graph, teams, selection, open, onSelect, onToggle, onSeat, onCredential, onGrant, onSay }) {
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

  // ── folding: a dense organization starts with its teams folded ──────
  const initiallyCollapsed = useMemo(() => (isDense(graph) ? model.nodes.filter((n) => n.type === 'frame').map((n) => n.id) : []), []) // eslint-disable-line react-hooks/exhaustive-deps
  const compound = useCompoundView(placed, model.edges, { initiallyCollapsed, padding: FRAME_PADDING, header: FRAME_HEADER, minWidth: 248 })

  // ── edges: ends that follow the layout, colours, the viewer's choices
  const edgeView = useEdgeOverrides()
  const painted = useMemo(() => {
    const drawn = edgeView.apply(paint(alignEdges(compound.edges, choice, LR), look))
    if (DIRECTED.has(choice)) return route(drawn, compound.nodes)
    // In the grid every seat's edge from the organization says the same
    // thing, so it is not drawn (it still takes part in the trace), as the
    // topology's grid leaves out the routes that need no attention.
    if (choice === 'grid') return drawn.map((e) => (e.data.kind === 'seat' || e.data.kind === 'holds' ? { ...e, hidden: true } : e))
    return drawn
  }, [compound.edges, compound.nodes, choice, look, edgeView])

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
  const edges = useMemo(() => {
    const all = traced.edges.map((e) => routedLook(e, focusId))
    if (all.filter((e) => e.data?.label).length <= LABELS_AT) return all
    return all.map((e) => (e.data?.label && !e.data.focus ? { ...e, data: { ...e.data, label: undefined } } : e))
  }, [traced.edges, focusId])
  const traceFrom = useCallback((sel) => { setTrace('downstream'); onSelect(sel) }, [onSelect])

  // ── layout runs ──────────────────────────────────────────────────────
  const [tick, setTick] = useState(0)
  const folded = [...compound.collapsed].sort().join('|')
  const layoutKey = `${structureKey(model)}#${folded}#${choice}#${tick}`
  const markReady = useCallback(() => setReady(true), [])
  const narrow = !!useAppShell()?.narrow
  const fit = useMemo(() => fitFor(choice, narrow), [choice, narrow])
  const box = useRef(null)
  const extra = useCallback((c) => {
    const r = box.current?.getBoundingClientRect()
    const base = { direction: LR, layerGap: LAYER_GAP, groupPadding: FRAME_PADDING, groupHeader: FRAME_HEADER, root: ORG_ID, aspect: r && r.height > 0 ? r.width / r.height : 1.6 }
    if (c === 'grid') return { ...base, cellGap: 56 }
    // The force layout keeps the wide cards clear of each other.
    if (c === 'force') return { ...base, padding: 28, collideStrength: 1, linkDistance: 90 }
    if (RING_LAYOUTS[c]) return { ...base, layout: RING_LAYOUTS[c] }
    return base
  }, [])
  // tidyUp: forget the viewer's drags and edge choices, and lay out again.
  const tidyUp = useCallback(() => { setPos({}); edgeView.reset(); setTick((n) => n + 1) }, [edgeView])
  useEffect(() => { setPos({}) }, [choice])

  const self = (graph?.members || []).find((m) => m.username === viewer.username)
  const menu = useCallback((target, defaults) => menuFor(target, defaults, {
    compound, handlers, onGrant, say: onSay, tidyUp, selfId: self?.id, viewer, traceFrom,
  }), [compound, handlers, onGrant, onSay, tidyUp, self?.id, viewer, traceFrom])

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
        <span className="ml-auto hidden text-xs text-studio-faint lg:inline">Hover to trace · click to open · drag a member onto the namespaces to grant · right-click for more</span>
      </div>
      <div ref={box} className="relative min-h-0 flex-1" style={{ opacity: ready ? 1 : 0, transition: 'opacity 200ms' }}>
        <KGraphCanvas
          nodes={traced.nodes} edges={edges} nodeTypes={nodeTypes} edgeTypes={edgeTypes}
          onNodesChange={onNodesChange} onEdgesChange={edgeView.onEdgesChange}
          onNodeMouseEnter={(_, n) => setHovered(n.id)} onNodeMouseLeave={(_, n) => setHovered((h) => (h === n.id ? null : h))}
          onNodeClick={(_, n) => onSelect(selectionOf(n))} onPaneClick={() => onSelect(null)}
          nodesDraggable nodesConnectable elementsSelectable={false} waypointsEditable={false}
          contextMenu={menu} onConnect={connect}
          theme={look.canvas} showMiniMap={!narrow && isDense(graph)} miniMap={miniMap} showBackground backgroundGap={24} dotColor={look.s.line}
          style={{ width: '100%', height: '100%' }}
        >
          <Organizer layoutKey={layoutKey} choice={choice} extra={extra} onDone={markReady} area={box} fit={fit} />
          <div className="pointer-events-none absolute left-3 top-3 z-10">
            <div className="pointer-events-auto flex gap-1"><FitButton fit={fit} area={box} />{self && <SeatButton id={self.id} onSelect={onSelect} />}</div>
          </div>
        </KGraphCanvas>
      </div>
      <div className="flex-none max-md:hidden"><Legend look={look} /></div>
    </div>
  )
}
