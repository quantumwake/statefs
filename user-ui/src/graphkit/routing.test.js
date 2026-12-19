import { describe, expect, it } from 'vitest'
import { crosses, routeAround, routedLook } from './routing'

const node = (id, x, y, extra = {}) => ({ id, position: { x, y }, width: 100, height: 40, ...extra })

describe('crosses', () => {
  it('sees a line through a box, and not one beside it', () => {
    const r = { x: 100, y: 0, width: 100, height: 40 }
    expect(crosses({ x: 0, y: 20 }, { x: 300, y: 20 }, r)).toBe(true)
    expect(crosses({ x: 0, y: 100 }, { x: 300, y: 100 }, r)).toBe(false)
    expect(crosses({ x: 0, y: 20 }, { x: 90, y: 20 }, r)).toBe(false)
    // along the top edge, within the margin, counts as crossing
    expect(crosses({ x: 0, y: -3 }, { x: 300, y: -3 }, r)).toBe(true)
  })
})

describe('routeAround', () => {
  // a → c straight through b; a → d clear below.
  const nodes = [node('a', 0, 0), node('b', 200, 0), node('c', 400, 0), node('d', 0, 200)]
  const edges = [{ id: 'ac', source: 'a', target: 'c', data: {} }, { id: 'ad', source: 'a', target: 'd', data: { animation: 'particles' } }]

  it('routes an edge that would run under a card, round it', () => {
    const [ac, ad] = routeAround(edges, nodes)
    expect(ac).toMatchObject({ type: 'routed', data: { route: 'auto' } })
    expect(ac.data.obstacles).toEqual([{ x: 200, y: 0, width: 100, height: 40 }, { x: 0, y: 200, width: 100, height: 40 }])
    expect(ad).toBe(edges[1])
  })

  it('routes an edge always when asked, and skips hidden edges', () => {
    const [, ad] = routeAround(edges, nodes, { always: (e) => e.id === 'ad' })
    expect(ad.type).toBe('routed')
    const hidden = { ...edges[0], hidden: true }
    expect(routeAround([hidden], nodes)[0]).toBe(hidden)
  })

  it('lets a line through an open frame but not through its title strip', () => {
    const frame = node('f', 150, -100, { width: 200, height: 300, frame: true })
    const open = (n) => !!n.frame
    const through = [node('a', 0, 100), node('c', 400, 100), frame]
    expect(routeAround([edges[0]], through, { container: open, strip: 50 })[0].type).toBeUndefined()
    const overStrip = [node('a', 0, -80), node('c', 400, -80), frame]
    expect(routeAround([edges[0]], overStrip, { container: open, strip: 50 })[0].type).toBe('routed')
  })

  it('gives a routed edge the trace colour and fade', () => {
    const e = { id: 'x', type: 'routed', data: { color: 'grey', focusColor: 'blue', focus: 'self' } }
    expect(routedLook(e, 'n').data).toMatchObject({ stroke: 'blue', dim: false })
    expect(routedLook({ ...e, data: { color: 'grey' } }, 'n').data).toMatchObject({ stroke: 'grey', dim: true })
    expect(routedLook({ id: 'y', data: {} }, null)).toEqual({ id: 'y', data: {} })
  })
})
