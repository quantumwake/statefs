import { describe, expect, it } from 'vitest'
import {
  DIRECTORY_ID, buildTopology, topologyEnds, flowRates, lagOf, lagTone, memberSizes, namespaceLayer, particleSpeed, attentionRank, defaultLayout, primaryOf, statusTone, structureKey,
} from './model'

const inst = (id, role, written, extra = {}) => ({
  instance_id: id, node_id: id.split('-').slice(0, -1).join('-'), role, status: 'ACTIVE', written_total: written,
  sizes_total: { rows: written, total_bytes: written * 10 }, namespace_count: 3, ...extra,
})

const nodes = [
  { node_id: 'g-a', status: 'ACTIVE', base_url: 'http://a' },
  { node_id: 'g-b', status: 'DRAINING', base_url: 'http://b' },
]
const groups = {
  'g-a': { term: 4, instances: [inst('g-a-0', 'PRIMARY', 1000), inst('g-a-1', 'REPLICA', 1000), inst('g-a-2', 'REPLICA', 400)] },
  'g-b': { term: 1, instances: [inst('g-b-0', 'PRIMARY', 50, { status: 'DEAD' }), inst('g-b-1', 'REPLICA', 40)] },
}

describe('buildTopology', () => {
  const g = buildTopology({ nodes, groups, counts: { 'g-a': 7 }, rates: { 'g-a-0': 120 } })
  const node = (id) => g.nodes.find((n) => n.id === id)
  const edge = (id) => g.edges.find((e) => e.id === id)

  it('draws the directory, every group and its members inside it', () => {
    expect(node(DIRECTORY_ID).data.groups).toBe(2)
    expect(node(DIRECTORY_ID).data.down).toBe(1)
    expect(node('g-a').type).toBe('group')
    expect(node('g-a-1').parentId).toBe('g-a')
    expect(node('g-a').data).toMatchObject({ term: 4, states: 7, namespaces: 3, rows: 1000, members: 3, worstLag: 600, ingest: 120 })
  })

  it('routes the directory to each group, coloured by status', () => {
    expect(edge('route:g-a').data).toMatchObject({ kind: 'route', tone: 'ok', animation: 'none' })
    expect(edge('route:g-b').data).toMatchObject({ tone: 'warn', animation: 'dash' })
  })

  it('runs replication from the live primary, with lag and flow', () => {
    expect(edge('repl:g-a-1').source).toBe('g-a-0')
    expect(edge('repl:g-a-1').data).toMatchObject({ lag: 0, tone: 'ok' })
    expect(edge('repl:g-a-2').data).toMatchObject({ lag: 600, tone: 'near', label: '600 behind' })
    expect(edge('repl:g-a-2').data.animation.kind).toBe('particles')
  })

  it('draws no replication for a group without a live primary', () => {
    expect(node('g-b').data.leaderless).toBe(true)
    expect(g.edges.filter((e) => e.id.startsWith('repl:g-b'))).toHaveLength(0)
  })

  it('adds the namespace layer only when it is given', () => {
    expect(node('ns:g-a')).toBeUndefined()
    const withLayer = buildTopology({ nodes, groups, namespaces: { 'g-a': { count: 9, top: [{ namespace: 'n1', label: 'n1', rows: 1, bytes: 2 }] } } })
    const ns = withLayer.nodes.find((n) => n.id === 'ns:g-a')
    expect(ns.parentId).toBe('g-a')
    expect(ns.data.count).toBe(9)
    expect(withLayer.edges.find((e) => e.id === 'serves:g-a').source).toBe('g-a-0')
  })

  it('keys the layout on shape, not numbers', () => {
    const again = buildTopology({ nodes, groups: { ...groups, 'g-a': { ...groups['g-a'], instances: groups['g-a'].instances.map((m) => ({ ...m, written_total: m.written_total + 5 })) } } })
    expect(structureKey(again)).toBe(structureKey(g))
    const fewer = buildTopology({ nodes: nodes.slice(0, 1), groups })
    expect(structureKey(fewer)).not.toBe(structureKey(g))
  })

  it('copes with nothing at all', () => {
    expect(buildTopology().nodes).toHaveLength(1)
  })
})

describe('helpers', () => {
  it('finds the live primary', () => {
    expect(primaryOf(groups['g-a'].instances).instance_id).toBe('g-a-0')
    expect(primaryOf(groups['g-b'].instances)).toBeNull()
  })

  it('prefers the uncapped totals, else sums the detail map', () => {
    expect(memberSizes(inst('x-0', 'PRIMARY', 5))).toEqual({ rows: 5, bytes: 50, count: 3 })
    expect(memberSizes({ sizes: { a: { rows: 2, total_bytes: 3 }, b: { rows: 1, total_bytes: 1 } } })).toEqual({ rows: 3, bytes: 4, count: 2 })
    expect(memberSizes(null)).toEqual({ rows: 0, bytes: 0, count: 0 })
  })

  it('measures lag from the live head and names its tone', () => {
    expect(lagOf(groups['g-a'].instances[2], groups['g-a'].instances)).toBe(600)
    expect([lagTone(0), lagTone(1), lagTone(10_000)]).toEqual(['ok', 'near', 'far'])
    expect([statusTone('ACTIVE'), statusTone('DRAINING'), statusTone('DOWN')]).toEqual(['ok', 'warn', 'bad'])
  })

  it('turns two readings into rows a second', () => {
    const first = flowRates(null, groups, 1000)
    expect(first.rates).toEqual({})
    const later = { 'g-a': { instances: [{ ...groups['g-a'].instances[0], written_total: 1200 }] } }
    expect(flowRates(first, later, 3000).rates['g-a-0']).toBe(100)
  })

  it('maps flow to a particle speed that is still for an idle primary', () => {
    expect(particleSpeed(0)).toBe(0)
    expect(particleSpeed(10)).toBeGreaterThan(40)
    expect(particleSpeed(1e9)).toBe(260)
  })

  it('takes the count from the listing total and the largest few from the primary sizes', () => {
    const layer = namespaceLayer({ total: 40000, sizes: {
      a: { total_bytes: 1 }, b: { total_bytes: 9 }, c: { total_bytes: 5 }, d: { total_bytes: 3 }, e: { total_bytes: 4 },
    } })
    expect(layer.count).toBe(40000)
    expect(layer.top.map((n) => n.label)).toEqual(['b', 'c', 'e', 'd'])
  })

  it('falls back to the sizes count when the listing gave no total', () => {
    expect(namespaceLayer({ sizes: { a: {}, b: {} } }).count).toBe(2)
  })
})

describe('layout choice', () => {
  it('lays a small cluster out in layers and a large one in a grid', () => {
    expect(defaultLayout(3)).toBe('layered')
    expect(defaultLayout(7)).toBe('grid')
    expect(defaultLayout(60)).toBe('grid')
  })

  it('puts the directory first, then groups that need attention', () => {
    const g = buildTopology({ nodes: [...nodes, { node_id: 'g-0', status: 'ACTIVE' }], groups })
    const order = g.nodes.filter((n) => !n.parentId).map((n) => ({ id: n.id })).sort(attentionRank(g.nodes)).map((n) => n.id)
    expect(order).toEqual([DIRECTORY_ID, 'g-b', 'g-a', 'g-0'])
  })
})

describe('topologyEnds', () => {
  it('joins an edge bottom to top in the layered and tree layouts', () => {
    for (const choice of ['layered', 'tree']) {
      const [e] = topologyEnds([{ id: 'e', source: 'a', target: 'b' }], choice)
      expect(e).toMatchObject({ anchor: 'fixed', sourceHandle: 'source-4', targetHandle: 'target-1' })
    }
  })
})
