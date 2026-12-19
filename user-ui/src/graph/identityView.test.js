import { describe, expect, it } from 'vitest'
import { LAYOUT_OPTIONS } from '../graphkit/layouts'
import { circleIdentity, concentricIdentity, radialIdentity } from './identityLayout'
import { ORG_ID, buildIdentity } from './identityModel'
import { MIN_ZOOM, drawEdges, fitFor, foldedHome, freshFolds, labelled, organizeExtra } from './identityView'

const s = { textQuiet: 'q', link: 'l', dashed: 'd', series: [] }
const seat = (id, username) => ({ id, identity_id: 'i-' + id, username, kind: 'person' })
const g = { tenant: { slug: 'acme' }, viewer: { username: 'alice' }, members: [seat('1', 'alice'), seat('2', 'bob')], owned_counts: { 1: 1, 2: 1 } }
const teams = [{ name: 'writers', seats: ['bob'], grants: [] }]
const at = (n, x, y) => ({ ...n, position: { x, y }, width: n.width || 268, height: n.height || 58 })

describe('fitFor', () => {
  it('in every layout, never frames below a readable zoom and holds the organization', () => {
    for (const { value } of LAYOUT_OPTIONS) {
      const f = fitFor(value, false)
      expect(f.minZoom, value).toBe(MIN_ZOOM)
      expect(f.anchor, value).toBe(ORG_ID)
    }
    expect(MIN_ZOOM).toBeGreaterThanOrEqual(0.6)
  })

  it('does not count an open frame as near, but a folded one', () => {
    const { skip } = fitFor('circle', false)
    expect(skip({ type: 'frame', data: {} })).toBe(true)
    expect(skip({ type: 'frame', data: { collapsed: true } })).toBe(false)
    expect(skip({ type: 'member', data: {} })).toBe(false)
  })

  it('on a phone shows the whole graph', () => {
    expect(fitFor('radial', true)).toEqual({ maxZoom: 1 })
  })
})

describe('organizeExtra', () => {
  it('lays the ring choices out with the identity graph\'s own ring layouts', () => {
    expect(organizeExtra('radial').layout).toBe(radialIdentity)
    expect(organizeExtra('concentric').layout).toBe(concentricIdentity)
    expect(organizeExtra('circle').layout).toBe(circleIdentity)
    expect(organizeExtra('layered').layout).toBeUndefined()
  })

  it('reads left to right, with room for the labels', () => {
    expect(organizeExtra('layered')).toMatchObject({ direction: 'LR', root: ORG_ID })
    expect(organizeExtra('layered').layerGap).toBeGreaterThanOrEqual(150)
  })
})

describe('drawEdges', () => {
  const graph = buildIdentity({ g, teams, open: new Set() })
  const nodes = graph.nodes.map((n, i) => at(n, i * 400, 0))

  it('joins the edges right to left in the layered layout', () => {
    const seatEdge = drawEdges(graph.edges, nodes, 'layered', s).find((e) => e.data.kind === 'seat')
    expect(seatEdge).toMatchObject({ anchor: 'fixed', sourceHandle: 'source-3', targetHandle: 'target-2' })
  })

  it('joins a seat to its other team by the facing sides', () => {
    const also = drawEdges([{ id: 'a', source: 'm:1', target: 'team:writers', data: { kind: 'alsoIn' } }], nodes, 'layered', s)[0]
    expect(also.anchor).toBe('floating')
  })

  it('always routes the access edges in the layered layout', () => {
    const grant = drawEdges(graph.edges, nodes, 'layered', s).find((e) => e.data.kind === 'grant')
    expect(grant.type).toBe('routed')
  })

  it('routes an edge in the grid when it would run under a card, and hides the spokes', () => {
    // three in a row: the organization, a card, the namespaces.
    const row = graph.nodes.map((n) => {
      if (n.id === ORG_ID) return at(n, 0, 0)
      if (n.id === 'n:all') return at(n, 900, 0)
      if (n.id === 'm:1') return at(n, 450, 0)
      return at(n, 450, 400)
    })
    const edges = [{ id: 'x', source: ORG_ID, target: 'n:all', data: { kind: 'holds' } }, { id: 'y', source: 'm:2', target: 'n:all', data: { kind: 'grant' } }]
    const [x] = drawEdges(edges, row, 'grid', s)
    expect(x.hidden).toBe(true)
    const crossing = drawEdges([{ id: 'z', source: ORG_ID, target: 'n:all', data: { kind: 'alsoIn' } }], row, 'grid', s)[0]
    expect(crossing.type).toBe('routed')
  })

  it('keeps the trace on routed edges and hides labels past three', () => {
    const many = Array.from({ length: 5 }, (_, i) => ({ id: 'e' + i, data: { label: 'owns 1' } }))
    expect(labelled(many, null).every((e) => e.data.label === undefined)).toBe(true)
    expect(labelled(many.slice(0, 3), null).every((e) => e.data.label === 'owns 1')).toBe(true)
  })
})

describe('folding', () => {
  const graph = buildIdentity({ g, teams, open: new Set() })

  it('names the folded team that hides a seat', () => {
    expect(foldedHome(graph, 'm:2', new Set(['team:writers']))).toBe('team:writers')
    expect(foldedHome(graph, 'm:2', new Set())).toBeNull()
    expect(foldedHome(graph, 'm:1', new Set(['team:writers']))).toBeNull()
  })

  it('folds the teams of a dense organization, also when they arrive late, once', () => {
    const none = buildIdentity({ g, open: new Set() })
    const a = freshFolds(none, new Set(), true)
    expect(a.fold).toEqual([])
    const b = freshFolds(graph, a.seen, true)
    expect(b.fold).toEqual(['team:writers'])
    expect(freshFolds(graph, b.seen, true).fold).toEqual([])
    expect(freshFolds(graph, new Set(), false).fold).toEqual([])
  })
})
