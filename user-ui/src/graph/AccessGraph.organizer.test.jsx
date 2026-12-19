// The Organizer of the access graph: it lays the cards out, fits the view, and fits it again
// when the area changes size. A fake ResizeObserver and a fake kgraph handle show when.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, cleanup } from '@testing-library/react'
import AccessGraph from './AccessGraph'

const kg = vi.hoisted(() => ({ organize: vi.fn(), fitView: vi.fn(), canvas: null }))
vi.mock('@quantumwake/kgraph', () => ({
  KGraphCanvas: (props) => { kg.canvas = props; return <div data-testid="canvas">{props.children}</div> },
  useKGraph: () => kg,
}))
vi.mock('@quantumwake/kgraph-extended', async (importOriginal) => ({ ...(await importOriginal()), AnimatedEdge: () => null, focusGraph: (nodes, edges) => ({ nodes, edges }) }))
vi.mock('./canvasTheme', () => ({ canvasTheme: {}, miniMapTheme: () => ({}), dotColor: '#000' }))

const observers = []
class FakeObserver {
  constructor(cb) { this.cb = cb; this.live = false; this.els = []; observers.push(this) }
  observe(el) { this.live = true; this.els.push(el) }
  disconnect() { this.live = false }
}
const frame = () => new Promise((r) => requestAnimationFrame(() => r()))
const frames = async (n) => { for (let i = 0; i < n; i++) await frame() }
const graph = { nodes: [{ id: 'a', position: { x: 0, y: 0 }, data: {} }], edges: [] }

beforeEach(() => { observers.length = 0; kg.organize.mockClear(); kg.fitView.mockClear(); global.ResizeObserver = FakeObserver })
afterEach(cleanup)

describe('the Organizer of the access graph', () => {
  it('gives the canvas the fixed anchor', () => {
    render(<AccessGraph graph={graph} />)
    expect(kg.canvas.defaultEdgeOptions.anchor).toBe('fixed')
  })

  it('lays out once the cards are measured, then fits', async () => {
    render(<AccessGraph graph={graph} />)
    await frames(5)
    expect(kg.organize).toHaveBeenCalledTimes(1)
    expect(kg.organize.mock.calls[0][0]).toMatchObject({ direction: 'LR', animate: 0, fitView: false })
    expect(kg.fitView).toHaveBeenCalledTimes(1)
    expect(kg.fitView.mock.calls[0][0]).toMatchObject({ padding: 0.08, maxZoom: 1.25 })
  })

  it('observes the area on mount, and fits once for a burst of resizes in one frame', async () => {
    const { container } = render(<AccessGraph graph={graph} />)
    await frames(5)
    expect(observers).toHaveLength(1)
    expect(observers[0].live).toBe(true)
    expect(observers[0].els).toEqual([container.firstChild])
    const before = kg.fitView.mock.calls.length
    observers[0].cb([]); observers[0].cb([]); observers[0].cb([])
    await frames(2)
    expect(kg.fitView.mock.calls.length - before).toBe(1)
  })

  it('does not observe again when the layout changes', async () => {
    const { rerender } = render(<AccessGraph graph={graph} />)
    await frames(5)
    rerender(<AccessGraph graph={{ nodes: [...graph.nodes, { id: 'b', position: { x: 0, y: 0 }, data: {} }], edges: [] }} />)
    await frames(5)
    expect(observers).toHaveLength(1)
    expect(observers[0].live).toBe(true)
  })

  it('disconnects on unmount, and a fit that was waiting does not run', async () => {
    const { unmount } = render(<AccessGraph graph={graph} />)
    await frames(5)
    const at = kg.fitView.mock.calls.length
    observers[0].cb([])
    unmount()
    await frames(2)
    expect(observers[0].live).toBe(false)
    expect(kg.fitView.mock.calls.length - at).toBe(0)
  })
})
