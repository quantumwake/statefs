import { describe, expect, it } from 'vitest'
import { layoutCompound } from '@quantumwake/kgraph'
import { buildIdentity, NS_ID, ORG_ID } from './identityModel'
import { aroundNs, circleIdentity, concentricIdentity, onEllipse, radialIdentity, ringsOf } from './identityLayout'

// The mock organization: 8 seats, 2 teams, your own seat open (2
// credentials and its sessions).
const seat = (id, username, kind = 'person') => ({ id, identity_id: 'i-' + id, username, kind })
const g = {
  tenant: { slug: 'acme' }, viewer: { username: 'alice', is_admin: true }, namespace_count: 48,
  members: [seat('1', 'alice'), seat('2', 'bob'), seat('3', 'carol'), seat('4', 'coder', 'agent'), seat('5', 'ingest', 'service'), seat('6', 'nightly', 'service'), seat('7', 'scout', 'agent'), seat('8', 'slack', 'service')],
  authenticators: [{ id: 'k1', identity_id: 'i-1', kind: 'password' }, { id: 'k2', identity_id: 'i-1', kind: 'api_key' }],
  owned_counts: { 1: 4, 2: 2, 3: 1, 5: 41 }, granted_counts: { 4: { write: 3 }, 8: { write: 1 } }, session_counts: { 1: 1 },
}
const teams = [{ name: 'reviewers', seats: ['carol', 'coder'], grants: [] }, { name: 'writers', seats: ['bob', 'carol'], grants: [] }]
const graph = buildIdentity({ g, teams, open: new Set(['1']) })
const nodes = graph.nodes.map((n) => ({ id: n.id, width: n.width || 0, height: n.height || 0, parentId: n.parentId }))

function run(layout) {
  const r = layoutCompound(nodes, graph.edges, { layout, groupPadding: 14, groupHeader: 54, aspect: 1.9 })
  const box = (id) => {
    const n = nodes.find((x) => x.id === id)
    const size = r.sizes?.[id] || n
    return { id, ...r.positions[id], w: size.width, h: size.height, parentId: n.parentId }
  }
  return { r, boxes: nodes.map((n) => box(n.id)) }
}

// clash: two top-level boxes (or two in one frame) that overlap.
const clash = (boxes) => {
  for (const a of boxes) for (const b of boxes) {
    if (a.id >= b.id || a.parentId !== b.parentId) continue
    if (a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h) return [a.id, b.id]
  }
  return null
}

describe('the identity ring layouts', () => {
  for (const [name, layout] of [['radial', radialIdentity], ['concentric', concentricIdentity], ['circle', circleIdentity]]) {
    it(`${name}: no card overlaps another, and the whole fits one 1440 px screen at zoom 0.7`, () => {
      const { r, boxes } = run(layout)
      expect(clash(boxes)).toBeNull()
      // 1440 px less the menu is about 1225 × 640 px of canvas; at 0.7
      // with the fit's 6% margins that is 1540 × 800 canvas px.
      expect(r.width).toBeLessThanOrEqual(1540)
      expect(r.height).toBeLessThanOrEqual(900)
    })
  }

  it('radial: the organization is in the middle, a credential is next to its seat', () => {
    const { r, boxes } = run(radialIdentity)
    const at = (id) => boxes.find((b) => b.id === id)
    const mid = (b) => ({ x: b.x + b.w / 2, y: b.y + b.h / 2 })
    const org = mid(at(ORG_ID))
    expect(Math.abs(org.x - r.width / 2)).toBeLessThan(r.width * 0.2)
    const seatAt = mid(at('m:1'))
    const keyAt = mid(at('a:k1'))
    expect(Math.hypot(seatAt.x - keyAt.x, seatAt.y - keyAt.y)).toBeLessThan(200)
  })

  it('puts the seats that reach the namespaces next to them', () => {
    const ring = ['a', 'b', 'c', 'd'].map((id) => ({ id }))
    const slots = aroundNs(ring, new Set(['c', 'd']))
    expect(slots[0]).toBeNull()
    expect([slots[1].id, slots[4].id].sort()).toEqual(['c', 'd'])
  })

  it('grows the ellipse only until the boxes are clear', () => {
    const boxes = [0, Math.PI].map((angle) => ({ w: 100, h: 50, angle }))
    const [a, b] = onEllipse(boxes, 2)
    expect(a.x - b.x).toBeGreaterThanOrEqual(116)
    expect(a.x - b.x).toBeLessThan(200)
  })

  it('lays a team frame out left to right', () => {
    const { boxes } = run(radialIdentity)
    const carol = boxes.find((b) => b.id === 'm:3')
    const coder = boxes.find((b) => b.id === 'm:4')
    expect(carol.parentId).toBe('team:reviewers')
    expect(Math.abs(carol.x - coder.x)).toBeLessThan(1)
    expect(NS_ID).toBe('n:all')
  })
})

describe('a large organization', () => {
  // 200 seats, 20 teams of 9, 20 seats in no team, every seat with access.
  const many = Array.from({ length: 200 }, (_, i) => seat(String(100 + i), 'user' + i))
  const big = { ...g, members: [...g.members, ...many], owned_counts: Object.fromEntries(many.map((m) => [m.id, 1])) }
  const squads = Array.from({ length: 20 }, (_, t) => ({ name: 'squad' + t, seats: many.filter((_, i) => i % 10 !== 9 && i % 20 === t).map((m) => m.username), grants: [] }))
  const graphBig = buildIdentity({ g: big, teams: squads, open: new Set() })
  // As a dense organization opens: its teams folded to chips, their seats
  // hidden (organize lays out the drawn nodes only).
  const nodesBig = graphBig.nodes.filter((n) => !n.parentId).map((n) => ({ id: n.id, width: n.width || 248, height: n.height || 60 }))

  for (const [name, layout] of [['radial', radialIdentity], ['concentric', concentricIdentity]]) {
    it(`${name}: the organization's nearest ring fits one screen round it at zoom 0.7`, () => {
      const r = layoutCompound(nodesBig, graphBig.edges, { layout, groupPadding: 14, groupHeader: 54, aspect: 1.9 })
      const box = (id) => ({ ...r.positions[id], ...(r.sizes?.[id] || nodesBig.find((n) => n.id === id)) })
      const mid = (b) => ({ x: b.x + b.width / 2, y: b.y + b.height / 2 })
      const org = mid(box(ORG_ID))
      const top = nodesBig.filter((n) => !n.parentId && n.id !== ORG_ID).map((n) => mid(box(n.id)))
      const nearest = top.map((p) => Math.hypot((p.x - org.x) / 1.9, p.y - org.y)).sort((a, b) => a - b).slice(0, 8)
      // 8 nodes within half a 1540 × 800 window of the organization
      expect(nearest[7]).toBeLessThan(400)
    })
  }

  it('splits the seats into rings that grow outward', () => {
    const r = Array.from({ length: 40 }, (_, i) => ({ id: 'r' + i }))
    const rings = ringsOf(r, new Set(['r0']), true)
    expect(rings[0]).toHaveLength(10)
    expect(rings[0][0]).toBeNull()
    expect(rings[1]).toHaveLength(16)
    expect(rings.flat().filter(Boolean)).toHaveLength(40)
  })
})
