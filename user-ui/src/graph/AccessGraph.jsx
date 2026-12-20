// AccessGraph.jsx — the access paths as a graph (views A and C of the
// identity view): seat → route → namespace, laid out left to right.
//
// @quantumwake/kgraph draws the canvas and lays it out (layered, LR, or
// the layout the caller picks: graphkit, shared with the other graphs);
// @quantumwake/kgraph-extended labels the edges (AnimatedEdge) and traces
// a hovered card's paths (focusGraph). The shapes come from
// lib/accessPaths.js. A replaced route is drawn dashed and grey: it does
// not count, but it says what the seat would get without its direct grant.
// A direct none is dashed in the danger colour: it counts, and it gives nothing.
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { KGraphCanvas } from '@quantumwake/kgraph'
import { AnimatedEdge, focusGraph } from '@quantumwake/kgraph-extended'
import { User, Bot, Cog, Users, Crown, ShieldCheck, KeyRound, Globe, Link2, LogIn, Database, CircleHelp } from 'lucide-react'
import tailwind from '../../tailwind.config.js'
import { canvasTheme, miniMapTheme, dotColor } from './canvasTheme'
import { routeColor as tone, replacedColor, noneColor } from '../lib/accessPaths'
import { Organizer } from '../graphkit/canvas'
import { edgeEnds } from '../graphkit/layouts'

const c = tailwind.theme.extend.colors.midnight
const ROUTE_ICON = { owner: Crown, admin: ShieldCheck, sponsor: Link2, operator_pin: Globe, direct: KeyRound, team: Users, join: LogIn }
const SEAT_ICON = { person: User, agent: Bot, service: Cog }

// Card: one node. The coloured left edge says what it is; the focus ring
// comes from focusGraph.
function Card({ icon: Icon, color, title, sub, width, height, data, mono }) {
  return (
    <div className="flex items-center gap-2.5 border border-studio-line bg-studio-card px-2.5 font-sans"
      style={{ width, height, borderLeft: `3px solid ${color}`, boxShadow: data.focusColor ? `0 0 0 2px ${data.focusColor}` : undefined }}>
      <span className="grid h-7 w-7 flex-none place-items-center bg-studio-selected" style={{ color }}><Icon size={15} aria-hidden /></span>
      <span className="min-w-0">
        <span className={`block truncate text-[13px] text-studio-text ${data.root ? 'font-bold' : 'font-semibold'} ${mono ? 'font-mono' : ''}`}>{title}</span>
        {sub && <span className="block truncate text-[11px] text-studio-faint">{sub}</span>}
      </span>
    </div>
  )
}

const SeatNode = ({ data, width, height }) => <Card icon={SEAT_ICON[data.kind] || User} color={data.admin ? tone('admin') : c['text-secondary']} title={data.label} sub={data.sub} width={width} height={height} data={data} />
const RouteNode = ({ data, width, height }) => <Card icon={ROUTE_ICON[data.route] || CircleHelp} color={tone(data.route)} title={data.label} sub={data.sub} width={width} height={height} data={data} />
// nsColor: the card the graph is about is the accent; another namespace
// is coloured by what the seat gets there.
function nsColor(data) {
  if (data.root) return c['accent-bright']
  if (data.access === 'write') return tone('owner')
  if (data.access === 'read') return tone('direct')
  return c.border
}

const NamespaceNode = ({ data, width, height }) => <Card icon={Database} color={nsColor(data)} title={data.label} sub={data.sub} width={width} height={height} data={data} mono />

const nodeTypes = { seat: SeatNode, route: RouteNode, namespace: NamespaceNode }
const edgeTypes = { default: AnimatedEdge }

// DIRECTION: the layout runs left to right, so every edge leaves its
// source on the side the flow goes to and enters its target on the side
// the flow comes from: right → left. graphkit edgeEnds names those sides
// in kgraph's handle ids, with the `fixed` anchor (an end sits at that
// side's midpoint). A floating anchor took the nearest side instead, so an
// edge to a card above left from the top and curved into the next card's
// side. A layout with no direction (radial, grid…) joins the facing sides.
const DIRECTION = 'LR'
export const defaultEdgeOptions = { anchor: 'fixed', path: 'bezier' }

// paint: the ends of each edge from the layout (`choice`, default the
// layered one) and its direction, and its colour, width and dash from its
// route.
export function paint(edges, direction = DIRECTION, choice = 'layered') {
  const ends = edgeEnds(choice, direction)
  return edges.map((e) => {
    const d = e.data || {}
    const placed = { ...e, ...ends }
    // a direct none: dashed in the danger colour, with a longer dash than a replaced edge
    if (d.none) return { ...placed, data: { ...d, color: noneColor, width: 1.75, dash: '9 4' } }
    if (d.replaced) return { ...placed, data: { ...d, color: replacedColor, width: 1, dash: '5 5' } }
    if (!d.label) return { ...placed, data: { ...d, color: c['border-glow'], width: 1 } }
    return { ...placed, data: { ...d, color: tone(d.route), width: 1.75 } }
  })
}

// FIT: the frame of a fit. A small graph is not blown up past 1.25.
const FIT = { padding: 0.08, maxZoom: 1.25 }

// The graph is laid out by graphkit's Organizer once its cards are
// measured, then fitted, and fitted again each time its area changes size
// (a page or a window that settles after the first paint).
//
// `layout` (optional) is a graphkit layout (layered, tree, radial…) and
// `trace` a focusGraph mode; the team view passes the viewer's choices.
// Without them the graph is layered left to right, as it always was, and a
// hover lights both ways. The radial layouts centre on the card the graph
// is about (data.root).
export default function AccessGraph({ graph, onOpen, layout, trace = 'lineage' }) {
  const choice = layout || 'layered'
  const [pos, setPos] = useState({})
  const [hovered, setHovered] = useState(null)
  const area = useRef(null)
  const layoutKey = graph.nodes.map((n) => n.id).join('|') + '#' + choice
  useEffect(() => setPos({}), [layoutKey])
  const placed = useMemo(() => graph.nodes.map((n) => (pos[n.id] ? { ...n, position: pos[n.id] } : n)), [graph.nodes, pos])
  const shown = useMemo(() => focusGraph(placed, paint(graph.edges, DIRECTION, choice), hovered, { mode: trace, dim: 0.18 }), [placed, graph.edges, hovered, choice, trace])
  const onNodesChange = (changes) => setPos((p) => {
    const next = { ...p }
    for (const ch of changes) if (ch.type === 'position' && ch.position) next[ch.id] = ch.position
    return next
  })
  const latestNodes = useRef(graph.nodes)
  latestNodes.current = graph.nodes
  const extra = useCallback(() => {
    const r = area.current?.getBoundingClientRect()
    const root = latestNodes.current.find((n) => n.data?.root)?.id
    return { direction: DIRECTION, nodeGap: 18, layerGap: 190, root, aspect: r && r.height > 0 ? r.width / r.height : 1.6 }
  }, [])
  return (
    <div ref={area} className="h-full w-full">
    <KGraphCanvas nodes={shown.nodes} edges={shown.edges} onNodesChange={onNodesChange}
      nodeTypes={nodeTypes} edgeTypes={edgeTypes} defaultEdgeOptions={defaultEdgeOptions}
      theme={canvasTheme} showMiniMap={false} miniMap={miniMapTheme()} showBackground backgroundGap={24} dotColor={dotColor} nodesConnectable={false} style={{ width: '100%', height: '100%' }}
      onNodeMouseEnter={(_, n) => setHovered(n.id)} onNodeMouseLeave={() => setHovered(null)}
      onNodeClick={(_, n) => onOpen?.(n)}>
      <Organizer layoutKey={layoutKey} choice={choice} extra={extra} area={area} fit={FIT} animate={layout ? 500 : 0} settle={layout ? 60 : 0} />
    </KGraphCanvas>
    </div>
  )
}
