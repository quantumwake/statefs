// AccessGraph.jsx — the access paths as a graph (views A and C of the
// identity view): seat → route → namespace, laid out left to right.
//
// @quantumwake/kgraph draws the canvas and lays it out (layered, LR);
// @quantumwake/kgraph-extended labels the edges (AnimatedEdge) and traces
// a hovered card's paths (focusGraph). The shapes come from
// lib/accessPaths.js. A replaced route is drawn dashed and grey: it does
// not count, but it says what the seat would get without its direct grant.
import { useEffect, useMemo, useRef, useState } from 'react'
import { KGraphCanvas, useKGraph } from '@quantumwake/kgraph'
import { AnimatedEdge, focusGraph } from '@quantumwake/kgraph-extended'
import { User, Bot, Cog, Users, Crown, ShieldCheck, KeyRound, Globe, Link2, LogIn, Database, CircleHelp } from 'lucide-react'
import tailwind from '../../tailwind.config.js'
import { canvasTheme, miniMapTheme, dotColor } from './canvasTheme'
import { routeColor as tone, replacedColor } from '../lib/accessPaths'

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
// the flow comes from: right → left. ENDS names those sides in kgraph's
// handle ids (`*-2` left, `*-3` right, `*-4` bottom, `*-1` top); with the
// `fixed` anchor and no handle drawn, an end sits at that side's midpoint.
// A floating anchor took the nearest side instead, so an edge to a card
// above left from the top and curved into the next card's side.
const DIRECTION = 'LR'
const ENDS = { LR: { sourceHandle: 'source-3', targetHandle: 'target-2' }, TB: { sourceHandle: 'source-4', targetHandle: 'target-1' } }
export const defaultEdgeOptions = { anchor: 'fixed', path: 'bezier' }

// paint: the ends of each edge from the layout direction, and its
// colour, width and dash from its route.
export function paint(edges, direction = DIRECTION) {
  const ends = ENDS[direction]
  return edges.map((e) => {
    const d = e.data || {}
    const placed = { ...e, ...ends }
    if (d.replaced) return { ...placed, data: { ...d, color: replacedColor, width: 1, dash: '5 5' } }
    if (!d.label) return { ...placed, data: { ...d, color: c['border-glow'], width: 1 } }
    return { ...placed, data: { ...d, color: tone(d.route), width: 1.75 } }
  })
}

// FIT: the frame of a fit. A small graph is not blown up past 1.25.
const FIT = { padding: 0.08, duration: 0, maxZoom: 1.25 }

// Organizer: lays the graph out once its cards are measured, then fits
// it, and fits it again each time its area changes size (a page or a
// window that settles after the first paint). It goes through the latest
// kgraph handle, as the topology does: a handle kept from the first render
// fits nothing.
function Organizer({ layoutKey, area }) {
  const kg = useKGraph()
  const latest = useRef(kg)
  latest.current = kg
  useEffect(() => {
    let raf = requestAnimationFrame(() => {
      raf = requestAnimationFrame(() => {
        latest.current.organize({ direction: DIRECTION, nodeGap: 18, layerGap: 190, animate: 0, fitView: false })
        raf = requestAnimationFrame(() => latest.current.fitView(FIT))
      })
    })
    return () => cancelAnimationFrame(raf)
  }, [layoutKey])
  useEffect(() => {
    const el = area.current
    if (!el || typeof ResizeObserver === 'undefined') return undefined
    let raf = 0
    const refit = new ResizeObserver(() => {
      cancelAnimationFrame(raf)
      raf = requestAnimationFrame(() => latest.current.fitView(FIT))
    })
    refit.observe(el)
    return () => { refit.disconnect(); cancelAnimationFrame(raf) }
  }, [area])
  return null
}

export default function AccessGraph({ graph, onOpen }) {
  const [pos, setPos] = useState({})
  const [hovered, setHovered] = useState(null)
  const area = useRef(null)
  const layoutKey = graph.nodes.map((n) => n.id).join('|')
  useEffect(() => setPos({}), [layoutKey])
  const placed = useMemo(() => graph.nodes.map((n) => (pos[n.id] ? { ...n, position: pos[n.id] } : n)), [graph.nodes, pos])
  const shown = useMemo(() => focusGraph(placed, paint(graph.edges), hovered, { mode: 'lineage', dim: 0.18 }), [placed, graph.edges, hovered])
  const onNodesChange = (changes) => setPos((p) => {
    const next = { ...p }
    for (const ch of changes) if (ch.type === 'position' && ch.position) next[ch.id] = ch.position
    return next
  })
  return (
    <div ref={area} className="h-full w-full">
    <KGraphCanvas nodes={shown.nodes} edges={shown.edges} onNodesChange={onNodesChange}
      nodeTypes={nodeTypes} edgeTypes={edgeTypes} defaultEdgeOptions={defaultEdgeOptions}
      theme={canvasTheme} showMiniMap={false} miniMap={miniMapTheme()} showBackground backgroundGap={24} dotColor={dotColor} nodesConnectable={false} style={{ width: '100%', height: '100%' }}
      onNodeMouseEnter={(_, n) => setHovered(n.id)} onNodeMouseLeave={() => setHovered(null)}
      onNodeClick={(_, n) => onOpen?.(n)}>
      <Organizer layoutKey={layoutKey} area={area} />
    </KGraphCanvas>
    </div>
  )
}
