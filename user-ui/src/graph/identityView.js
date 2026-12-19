// identityView.js — how the identity graph is drawn, as pure functions:
// the fit, the layout options, the edges' ends, colours and routes, and
// which team to unfold. IdentityGraph.jsx is the React wiring round them;
// keeping them here lets the tests hold each choice in place.
import { alignEdges } from '../graphkit/layouts'
import { routeAround, routedLook } from '../graphkit/routing'
import { RING_LAYOUTS } from './identityLayout'
import { ORG_ID } from './identityModel'

// The frame's title strip and inside margin: useCompoundView and the
// layout leave this much room.
export const FRAME_HEADER = 54
export const FRAME_PADDING = 14

// The identity graph reads left to right, the way the model reads:
// organization → seats → credentials → namespaces.
export const DIRECTION = 'LR'

// The columns of the LR layouts are this far apart, so the access labels
// ("owns 2 · granted 1 (1 read)") fit between the cards.
export const LAYER_GAP = 170

// MIN_ZOOM: never frame so small that a card cannot be read. Past it the
// view holds the organization and the nodes round it, and the person pans.
export const MIN_ZOOM = 0.7

// The layouts with a direction draw curves; the others straight lines.
export const DIRECTED = new Set(['layered', 'tree'])

// LABELS_AT: past this many labelled edges only the traced ones keep their
// labels (they cover each other where they meet the namespaces).
export const LABELS_AT = 3

// tints: the colour of each kind of node, from the theme's series colours
// (state colours carry state only). The trace uses series 0 and 4.
export const tints = (s) => ({ person: s.series[2], service: s.series[3], agent: s.series[6], credential: s.series[1], sessions: s.textQuiet, team: s.link, namespaces: s.accent })

// An open team frame is a container, not a card.
const openFrame = (n) => n.type === 'frame' && !n.data?.collapsed

// fitFor is the Fit of a layout. On a phone there is no room for a
// readable whole: Fit shows all of it smaller, and the person zooms in.
// Elsewhere Fit never goes below MIN_ZOOM; past it, it frames the
// organization and its nearest nodes (graphkit frame).
export function fitFor(choice, narrow) {
  if (narrow) return { maxZoom: 1 }
  return { maxZoom: 1, minZoom: MIN_ZOOM, anchor: ORG_ID, near: 8, skip: openFrame }
}

// organizeExtra is the identity graph's own part of the organize options
// for a layout (graphkit organizeWith adds the rest). `aspect` is the
// canvas's width over its height.
export function organizeExtra(choice, aspect = 1.6) {
  const base = { direction: DIRECTION, layerGap: LAYER_GAP, groupPadding: FRAME_PADDING, groupHeader: FRAME_HEADER, root: ORG_ID, aspect }
  if (choice === 'grid') return { ...base, cellGap: 56 }
  // The force layout keeps the wide cards clear of each other.
  if (choice === 'force') return { ...base, padding: 28, collideStrength: 1, linkDistance: 90 }
  // The ring choices use the identity graph's own layouts: the library's
  // place the wide cards on rings too large for one screen.
  if (RING_LAYOUTS[choice]) return { ...base, layout: RING_LAYOUTS[choice] }
  return base
}

// paint: each edge's colour, width and dash, from its kind. Access edges
// carry the labels; a seat's other teams are dashed; live sessions flow.
export function paint(edges, s) {
  return edges.map((e) => {
    const d = e.data || {}
    if (d.kind === 'grant' || d.kind === 'teamGrant') return { ...e, data: { ...d, color: s.textQuiet, width: d.kind === 'teamGrant' ? 1.75 : 1.25, animation: 'none' } }
    if (d.kind === 'session') return { ...e, data: { ...d, color: s.link, width: 1.25, animation: { kind: 'particles', speed: 50, count: 2 } } }
    if (d.kind === 'holds') return { ...e, data: { ...d, color: s.dashed, width: 1, dash: '3 4', animation: 'none' } }
    if (d.kind === 'alsoIn') return { ...e, data: { ...d, color: s.dashed, width: 1, dash: '4 4', animation: 'none' } }
    return { ...e, data: { ...d, color: s.dashed, width: 1, animation: 'none' } }
  })
}

// The access edges (seat or team → namespaces) cross the credential column
// in the layouts with a direction, as curves: they are always routed there.
const ACCESS = new Set(['grant', 'teamGrant'])

// drawEdges turns the compound view's edges into what the canvas draws:
//   1. ends that follow the layout (graphkit alignEdges, left to right)
//   2. colours by kind (paint)
//   3. the viewer's own edge choices (`overrides`, from the edge menu)
//   4. in the grid, the organization's spokes hidden (each says the same
//      thing; they still take part in the trace, as in the topology)
//   5. any edge that would run under a card routed round it (graphkit
//      routeAround); in the directed layouts the access edges always
export function drawEdges(edges, nodes, choice, s, overrides = (x) => x) {
  // A seat's edge to its other team joins the sides that face each other:
  // the two are often in one column, where right → left would loop round
  // the whole column.
  const ends = alignEdges(edges, choice, DIRECTION).map((e) => (e.data?.kind === 'alsoIn' ? { ...e, anchor: 'floating' } : e))
  let drawn = overrides(paint(ends, s))
  if (choice === 'grid') drawn = drawn.map((e) => (e.data.kind === 'seat' || e.data.kind === 'holds' ? { ...e, hidden: true } : e))
  const always = DIRECTED.has(choice) ? (e) => ACCESS.has(e.data?.kind) : undefined
  return routeAround(drawn, nodes, { always, container: openFrame, strip: FRAME_HEADER })
}

// labelled: the trace's look on routed edges, and past LABELS_AT labels
// only the traced edges keep theirs.
export function labelled(edges, focusId) {
  const all = edges.map((e) => routedLook(e, focusId))
  if (all.filter((e) => e.data?.label).length <= LABELS_AT) return all
  return all.map((e) => (e.data?.label && !e.data.focus ? { ...e, data: { ...e.data, label: undefined } } : e))
}

// foldedHome is the folded frame that hides a node (to unfold before the
// view can show it), or null when the node is drawn.
export function foldedHome(graph, nodeId, collapsed) {
  const n = graph.nodes.find((x) => x.id === nodeId)
  const home = n?.parentId
  return home && collapsed.has(home) ? home : null
}

// freshFolds: the frames to fold now. A dense organization starts with its
// teams folded, and so does a team that arrives later (the teams answer
// after the graph); a frame seen before keeps what the person did to it.
// Returns the frames to fold, and the frames seen.
export function freshFolds(graph, seen, dense) {
  const frames = graph.nodes.filter((n) => n.type === 'frame').map((n) => n.id)
  const fresh = frames.filter((id) => !seen.has(id))
  return { fold: dense ? fresh : [], seen: new Set([...seen, ...fresh]) }
}
