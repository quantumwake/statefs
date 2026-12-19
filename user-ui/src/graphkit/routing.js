// routing.js — keep edges from running under cards. Pure functions.
//
// kgraph draws an edge as a curve or a straight line between its two
// ends, under the nodes. When a card stands between the ends, the edge
// disappears under it and two unrelated cards read as a chain. routeAround
// hands such an edge to kgraph's LabeledEdge with `route: 'auto'`, which
// plans a path round the cards (kgraph routeEdge). An edge with a clear
// line keeps its own look (and its animation).
//
// See layouts.js for why the two consoles each have a copy. This belongs
// in kgraph (obstacle routing for floating edges); move it there in the
// next library release.
import { nodeRects } from '@quantumwake/kgraph'

// MARGIN: a box is grown this much before the test: a line that runs
// along a card's edge reads as touching it, and a stroke has a width.
const MARGIN = 6

// crosses reports whether the segment a → b passes through the rect
// (Liang–Barsky clipping).
export function crosses(a, b, r) {
  const x0 = r.x - MARGIN
  const y0 = r.y - MARGIN
  const x1 = r.x + r.width + MARGIN
  const y1 = r.y + r.height + MARGIN
  if (x1 <= x0 || y1 <= y0) return false
  const dx = b.x - a.x
  const dy = b.y - a.y
  let t0 = 0
  let t1 = 1
  for (const [p, q] of [[-dx, a.x - x0], [dx, x1 - a.x], [-dy, a.y - y0], [dy, y1 - a.y]]) {
    if (p === 0) {
      if (q < 0) return false
      continue
    }
    const t = q / p
    if (p < 0) t0 = Math.max(t0, t)
    else t1 = Math.min(t1, t)
    if (t0 > t1) return false
  }
  return true
}

const centre = (n) => ({ x: n.position.x + (n.width || 0) / 2, y: n.position.y + (n.height || 0) / 2 })

// routeAround returns the edges with each one that would cross a card
// turned into a routed LabeledEdge (edge type `routed`). Options:
//
//   always(edge)     route this edge even when its straight line is clear
//                    (a layout that draws curves, whose bend can still
//                    cross a card)
//   container(node)  an open frame: a container, not an obstacle
//   strip            the height of a container's title strip, which is an
//                    obstacle (an edge over it hides the frame's name)
export function routeAround(edges, nodes, { always = () => false, container = () => false, strip = 0 } = {}) {
  const byId = new Map(nodes.map((n) => [n.id, n]))
  const shown = nodes.filter((n) => !n.hidden)
  const solid = shown.filter((n) => !container(n))
  const strips = strip ? shown.filter((n) => container(n) && n.width).map((n) => ({ id: n.id, rect: { x: n.position.x, y: n.position.y, width: n.width, height: strip } })) : []
  let lane = 0
  return edges.map((e) => {
    if (e.hidden) return e
    const a = byId.get(e.source)
    const b = byId.get(e.target)
    if (!a || !b) return e
    const obstacles = [...nodeRects(solid, [e.source, e.target]), ...strips.filter((s) => s.id !== e.source && s.id !== e.target).map((s) => s.rect)]
    if (!always(e) && !obstacles.some((r) => crosses(centre(a), centre(b), r))) return e
    return { ...e, type: 'routed', waypoints: undefined, data: { ...e.data, route: 'auto', obstacles, lane: lane++, labelMode: 'always' } }
  })
}

// routedLook: LabeledEdge takes its colour as `stroke` and fades with
// `dim`, so a routed edge gets the trace's colour and fade that way.
export function routedLook(e, focusId) {
  if (e.type !== 'routed') return e
  const d = e.data
  return { ...e, data: { ...d, stroke: d.focusColor || d.color, dim: !!focusId && !d.focus } }
}
