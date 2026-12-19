// identityLayout.js — the identity graph's own ring layouts: pure
// functions, no React.
//
// kgraph-extended's radial, concentric and circle layouts place every node
// by its bounding circle, in wedges shared by leaf count. With the
// identity graph's wide cards (268 × 58) that made rings 1,000 canvas px
// across: at a readable zoom only the organization showed. These layouts
// place boxes on an ELLIPSE shaped like the canvas, and grow it only until
// no two boxes overlap, so the mock organization (8 seats, 2 teams) fits
// on one 1440 px screen at zoom 0.7.
//
//   radial      the organization in the centre; its teams and seats round
//               it, in rings of RING, RING + GROW, … items (a large
//               organization gets several rings); each seat's credentials and sessions in a tight stack
//               next to it, on the side away from the centre; the
//               namespaces on the same ring, between the seats that reach
//               them, so those edges are short
//   concentric  the organization in the centre; teams and seats on the
//               inner ring; credentials, sessions and the namespaces on
//               the outer ring, each at the angle of its seat
//   circle      every top-level node on one ring
//
// Each is a kgraph LayoutFunction. In a nested graph kgraph's compound
// layout calls it once per frame: a team frame (no organization in it) is
// laid out left to right, a seat with its credentials beside it.
import { layoutGraph } from '@quantumwake/kgraph'
import { NS_ID, ORG_ID } from './identityModel'

const GAP = 16 // clear space between two boxes, canvas px
const STACK = 8 // between a seat and its credentials

// overlaps: whether two centred boxes come closer than GAP.
const overlaps = (a, b) => Math.abs(a.x - b.x) < (a.w + b.w) / 2 + GAP && Math.abs(a.y - b.y) < (a.h + b.h) / 2 + GAP

// spread re-spaces the boxes' angles (the first stays where it is, the
// order is kept) so that each gets a share of the ellipse's length as big
// as its extent along it: a wide card at the top takes more of the ring
// than at the sides, a tall stack more at the sides than at the top.
export function spread(boxes, aspect) {
  const n = boxes.length
  if (n < 2) return boxes
  const steps = 720
  const len = [0]
  for (let i = 1; i <= steps; i++) {
    const a = (2 * Math.PI * (i - 1)) / steps
    const b = (2 * Math.PI * i) / steps
    len.push(len[i - 1] + Math.hypot(aspect * (Math.cos(b) - Math.cos(a)), Math.sin(b) - Math.sin(a)))
  }
  const total = len[steps]
  const tAt = (frac) => {
    const want = (((frac % 1) + 1) % 1) * total
    let i = 1
    while (i < steps && len[i] < want) i++
    return (2 * Math.PI * i) / steps
  }
  const start = boxes[0].angle
  const startFrac = len[Math.round(((((start / (2 * Math.PI)) % 1) + 1) % 1) * steps)] / total
  let out = boxes
  for (let round = 0; round < 3; round++) {
    const extent = out.map((b) => {
      const tx = -aspect * Math.sin(b.angle)
      const ty = Math.cos(b.angle)
      const k = Math.hypot(tx, ty) || 1
      return Math.abs(b.w * tx / k) + Math.abs(b.h * ty / k) + GAP
    })
    const share = extent.map((e, i) => (e + extent[(i + 1) % n]) / 2)
    const sum = share.reduce((a, b) => a + b, 0)
    let at = 0
    out = out.map((b, i) => {
      const angle = i === 0 ? start : tAt(startFrac + at / sum)
      at += share[i]
      return { ...b, angle }
    })
  }
  return out
}

// onEllipse places `boxes` ({w, h, angle}) round an ellipse with axes in
// the ratio `aspect` : 1, the smallest that keeps every box clear of the
// others and of `fixed` (boxes already placed). The angles are first
// re-spaced by the boxes' sizes (spread). Returns the centres.
export function onEllipse(input, aspect, fixed = [], from = 0, keep = false) {
  const boxes = keep ? input : spread(input, aspect)
  const at = (s) => boxes.map((b) => ({ ...b, x: s * aspect * Math.cos(b.angle), y: s * Math.sin(b.angle) }))
  const clear = (placed) => placed.every((p, i) => fixed.every((f) => !overlaps(p, f)) && placed.every((q, j) => j <= i || !overlaps(p, q)))
  let s = Math.max(from, 40)
  for (let i = 0; i < 400; i++) {
    const placed = at(s)
    if (clear(placed)) return placed
    s *= 1.04
  }
  return at(s)
}

// angles spreads n items evenly round the ring, the first at `start`.
const angles = (n, start = -Math.PI / 2) => Array.from({ length: n }, (_, i) => start + (2 * Math.PI * i) / Math.max(1, n))

// shape reads one block of the graph: the organization, the namespaces,
// the ring items (what the organization joins to: teams and seats) and
// each ring item's stack (credentials and sessions only it joins to).
function shape(items, edges) {
  const byId = new Map(items.map((n) => [n.id, n]))
  const out = (id) => edges.filter((e) => e.source === id).map((e) => e.target).filter((t) => byId.has(t))
  const ins = (id) => edges.filter((e) => e.target === id).map((e) => e.source)
  const ring = items.filter((n) => n.id !== ORG_ID && n.id !== NS_ID && ins(n.id).includes(ORG_ID))
  const taken = new Set([ORG_ID, NS_ID, ...ring.map((n) => n.id)])
  const stacks = new Map(ring.map((r) => [r.id, out(r.id).filter((t) => !taken.has(t) && ins(t).length === 1).map((t) => byId.get(t))]))
  for (const list of stacks.values()) list.forEach((n) => taken.add(n.id))
  // Anything else (a node the organization does not reach) joins the ring.
  for (const n of items) if (!taken.has(n.id)) { ring.push(n); stacks.set(n.id, []); taken.add(n.id) }
  const reach = new Set(ins(NS_ID))
  return { org: byId.get(ORG_ID), ns: byId.get(NS_ID), ring, stacks, reach }
}

// aroundNs orders the ring so the items that reach the namespaces sit
// next to them (slot 0), nearest first, alternating sides.
export function aroundNs(ring, reach) {
  const near = ring.filter((n) => reach.has(n.id))
  const far = ring.filter((n) => !reach.has(n.id))
  const order = [...near, ...far]
  const slots = new Array(order.length + 1)
  slots[0] = null
  let lo = 1
  let hi = order.length
  order.forEach((n, i) => { if (i % 2 === 0) slots[lo++] = n; else slots[hi--] = n })
  return slots
}

// block: a ring item with its stack, as one box. The stack sits on the
// side away from the centre: below the item in the lower half, above it in
// the upper half. `place` gives the members' centres from the box centre.
function block(item, stack, angle) {
  const down = Math.sin(angle) >= 0
  const h = item.height + stack.reduce((sum, n) => sum + n.height + STACK, 0)
  const w = Math.max(item.width, ...stack.map((n) => n.width))
  const place = (cx, cy) => {
    const top = cy - h / 2
    const out = []
    let y = down ? top + item.height + STACK : top
    for (const n of stack) { out.push([n, cx, y + n.height / 2]); y += n.height + STACK }
    out.push([item, cx, down ? top + item.height / 2 : top + h - item.height / 2])
    return out
  }
  return { w, h, angle, place }
}

// finish turns centres into kgraph's GraphLayout: top-left positions from
// the origin, and the block's size.
function finish(centres) {
  const tl = centres.map(([n, x, y]) => ({ id: n.id, x: x - n.width / 2, y: y - n.height / 2, w: n.width, h: n.height }))
  if (!tl.length) return { positions: {}, waypoints: {}, width: 0, height: 0 }
  const x0 = Math.min(...tl.map((p) => p.x))
  const y0 = Math.min(...tl.map((p) => p.y))
  const positions = Object.fromEntries(tl.map((p) => [p.id, { x: p.x - x0, y: p.y - y0 }]))
  return {
    positions, waypoints: {},
    width: Math.max(...tl.map((p) => p.x + p.w)) - x0,
    height: Math.max(...tl.map((p) => p.y + p.h)) - y0,
  }
}

const centre = (n) => ({ x: 0, y: 0, w: n.width, h: n.height })
const aspectOf = (options) => Math.min(2.2, Math.max(1, options.aspect || 1.6))

// inside lays out a team frame: left to right, a seat and its stack.
const inside = (items, edges) => layoutGraph(items, edges, { direction: 'LR', nodeGap: 12, layerGap: 40 })

// RING: how many items the first ring holds; each ring out holds GROW
// more. A large organization gets several rings, so the organization's
// nearest neighbours stay close to it and Fit can frame them readably.
export const RING = 10
export const GROW = 6

// ringsOf splits the ring items into rings. The first ring holds the
// namespaces and the items that reach them, round them (aroundNs); the
// rest follow in order. Returns one list of slots per ring (null is the
// namespaces' slot).
export function ringsOf(ring, reach, hasNs) {
  const near = ring.filter((n) => reach.has(n.id))
  const far = ring.filter((n) => !reach.has(n.id))
  const order = [...near, ...far]
  const out = []
  let size = RING - (hasNs ? 1 : 0)
  let at = 0
  while (at < order.length || (hasNs && !out.length)) {
    const part = order.slice(at, at + size)
    out.push(out.length === 0 && hasNs ? aroundNs(part, reach) : part)
    at += size
    size = RING + GROW * out.length
  }
  return out
}

// placeRings places ring after ring round the organization, each clear of
// everything inside it. `boxOf(slot, angle)` is the box of a slot. Returns
// the placed boxes, ring by ring, flat, with the slot each is for.
function placeRings(rings, aspect, org, boxOf) {
  const fixed = [centre(org)]
  const out = []
  let from = 0
  rings.forEach((slots, k) => {
    const turn = angles(slots.length, k % 2 ? Math.PI / Math.max(1, slots.length) : 0)
    const boxes = slots.map((slot, i) => ({ ...boxOf(slot, turn[i]), slot }))
    const placed = onEllipse(boxes, aspect, fixed, from)
    placed.forEach((b) => { fixed.push(b); out.push(b) })
    from = Math.max(from, ...placed.map((b) => Math.hypot(b.x / aspect, b.y)))
  })
  return out
}

export function radialIdentity(items, edges, options = {}) {
  if (!items.some((n) => n.id === ORG_ID)) return inside(items, edges)
  const { org, ns, ring, stacks, reach } = shape(items, edges)
  const rings = ringsOf(ring, reach, !!ns)
  const boxOf = (n, angle) => (n ? block(n, stacks.get(n.id), angle) : { w: ns.width, h: ns.height, angle, ns: true })
  const out = [[org, 0, 0]]
  for (const b of placeRings(rings, aspectOf(options), org, boxOf)) {
    if (b.ns) out.push([ns, b.x, b.y])
    else out.push(...b.place(b.x, b.y))
  }
  return finish(out)
}

export function concentricIdentity(items, edges, options = {}) {
  if (!items.some((n) => n.id === ORG_ID)) return inside(items, edges)
  const { org, ns, ring, stacks, reach } = shape(items, edges)
  const aspect = aspectOf(options)
  // The inner rings: the teams and seats (the namespaces' slot is kept, so
  // the seats that reach them sit together, and the namespaces go on the
  // outer ring at that angle).
  const rings = ringsOf(ring, reach, !!ns)
  const innerAt = placeRings(rings, aspect, org, (n, angle) => (n ? { w: n.width, h: n.height, angle, n } : { w: 0, h: 0, angle, hole: true }))
  // The outer ring: each seat's stack at its seat's angle, and the
  // namespaces.
  const outer = []
  for (const b of innerAt) {
    if (b.hole) { outer.push({ w: ns.width, h: ns.height, angle: b.angle, n: ns }); continue }
    const stack = stacks.get(b.n.id)
    if (!stack.length) continue
    const k = block({ id: '', width: 0, height: -STACK }, stack, b.angle)
    outer.push({ w: k.w, h: k.h, angle: b.angle, place: k.place })
  }
  const solid = innerAt.filter((b) => !b.hole)
  const reachOut = Math.max(0, ...solid.map((b) => Math.hypot(b.x / aspect, b.y)))
  const outerAt = onEllipse(outer, aspect, [centre(org), ...solid], reachOut, true)
  const out = [[org, 0, 0], ...solid.map((b) => [b.n, b.x, b.y])]
  outerAt.forEach((b, i) => {
    if (!outer[i].place) return out.push([outer[i].n, b.x, b.y])
    out.push(...outer[i].place(b.x, b.y).filter(([n]) => n.id))
  })
  return finish(out)
}

export function circleIdentity(items, edges, options = {}) {
  if (!items.some((n) => n.id === ORG_ID)) return inside(items, edges)
  const { org, ns, ring, stacks, reach } = shape(items, edges)
  const slots = ns ? aroundNs(ring, reach) : ring
  const all = [org, ...slots.filter(Boolean), ...(ns ? [ns] : [])]
  const turn = angles(all.length)
  const blocks = all.map((n, i) => (n === org || n === ns ? { w: n.width, h: n.height, angle: turn[i], n } : { ...block(n, stacks.get(n.id), turn[i]), n }))
  const placed = onEllipse(blocks, aspectOf(options))
  const out = []
  placed.forEach((b, i) => {
    if (!blocks[i].place) return out.push([blocks[i].n, b.x, b.y])
    out.push(...blocks[i].place(b.x, b.y))
  })
  return finish(out)
}

// RING_LAYOUTS: the identity graph's layout for each ring choice of the
// shared picker (graphkit LAYOUTS keeps the library's for other graphs).
export const RING_LAYOUTS = { radial: radialIdentity, concentric: concentricIdentity, circle: circleIdentity }
