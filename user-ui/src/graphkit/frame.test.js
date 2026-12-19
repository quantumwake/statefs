import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { frame } from './frame'

// fakeKg: a kgraph handle over a ring of nodes round 'org'. A fit of the
// whole ring lands at `wholeZoom`; a fit of a few nodes at 0.9.
function fakeKg(wholeZoom) {
  const rects = { org: { x: 0, y: 0, width: 100, height: 40 } }
  for (let i = 0; i < 20; i++) {
    const a = (2 * Math.PI * i) / 20
    rects['n' + i] = { x: 3000 * Math.cos(a), y: 3000 * Math.sin(a), width: 100, height: 40 }
  }
  rects.n0 = { x: 200, y: 0, width: 100, height: 40 }
  rects.open = { x: -10, y: -10, width: 400, height: 400 }
  const kg = {
    viewport: { x: 0, y: 0, zoom: 1 },
    fits: [],
    fitView(o) { kg.fits.push(o); kg.viewport = { x: 0, y: 0, zoom: o.nodes ? 0.9 : wholeZoom } },
    getViewport: () => kg.viewport,
    setViewport(v) { kg.viewport = v },
    getNodeRect: (id) => rects[id],
    getNodes: () => Object.keys(rects).map((id) => ({ id, type: id === 'open' ? 'frame' : 'card', data: {} })),
  }
  return kg
}
const area = { current: { getBoundingClientRect: () => ({ width: 1200, height: 600 }) } }

describe('frame', () => {
  beforeEach(() => vi.useFakeTimers())
  afterEach(() => vi.useRealTimers())

  it('fits the whole graph when it is readable', () => {
    const kg = fakeKg(0.8)
    frame(kg, area, { minZoom: 0.7, anchor: 'org' })
    vi.runAllTimers()
    expect(kg.fits).toHaveLength(1)
    expect(kg.viewport.zoom).toBe(0.8)
  })

  it('frames the anchor and its nearest nodes when the whole is too small', () => {
    const kg = fakeKg(0.1)
    frame(kg, area, { minZoom: 0.7, anchor: 'org', near: 3, skip: (n) => n.type === 'frame' })
    vi.runAllTimers()
    expect(kg.fits).toHaveLength(2)
    expect(kg.fits[1].nodes[0]).toBe('org')
    expect(kg.fits[1].nodes).toContain('n0')
    expect(kg.fits[1].nodes).not.toContain('open')
    expect(kg.fits[1].nodes).toHaveLength(4)
    expect(kg.viewport.zoom).toBeGreaterThanOrEqual(0.7)
  })

  it('without an anchor, holds the middle at the floor', () => {
    const kg = fakeKg(0.1)
    frame(kg, area, { minZoom: 0.7 })
    vi.runAllTimers()
    expect(kg.viewport.zoom).toBe(0.7)
  })

  it('has no floor when none is asked for', () => {
    const kg = fakeKg(0.1)
    frame(kg, area, { maxZoom: 1 })
    vi.runAllTimers()
    expect(kg.viewport.zoom).toBe(0.1)
  })
})
