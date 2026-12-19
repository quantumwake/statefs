// AccessGraph.test.jsx — the edges of the access graph follow the layout:
// left to right, each edge leaves its source on the right and enters its
// target on the left, whatever the two cards' heights.
import { it, expect } from 'vitest'
import { resolveEdgeEnds } from '@quantumwake/kgraph'
import { paint, defaultEdgeOptions } from './AccessGraph'
import { noneColor } from '../lib/accessPaths'

const edges = [
  { id: 'e1', source: 'seat', target: 'route', data: {} },
  { id: 'e2', source: 'route', target: 'ns', data: { label: 'write', route: 'owner' } },
  { id: 'e3', source: 'route', target: 'ns2', data: { label: 'read', route: 'team', replaced: true } },
]

it('paints every edge right → left in the left-to-right layout', () => {
  for (const e of paint(edges)) {
    expect(e.sourceHandle).toBe('source-3')
    expect(e.targetHandle).toBe('target-2')
  }
})

it('keeps the route colours and the dashed replaced edge', () => {
  const [plain, owner, replaced] = paint(edges)
  expect(plain.data.width).toBe(1)
  expect(owner.data.width).toBe(1.75)
  expect(replaced.data.dash).toBe('5 5')
})

it('draws a direct none dashed in the danger colour, apart from a replaced edge', () => {
  const [none, replaced] = paint([
    { id: 'n', source: 'route', target: 'ns', data: { label: 'no access (overrides teams)', route: 'direct', none: true } },
    { id: 'r', source: 'route', target: 'ns', data: { label: 'read', route: 'team', replaced: true } },
  ])
  expect(none.data.dash).toBe('9 4')
  expect(none.data.width).toBe(1.75)
  expect(none.data.color).toBe(noneColor)
  expect(none.data.color).not.toBe(replaced.data.color)
  expect(replaced.data.dash).toBe('5 5')
})

it('a top-to-bottom layout goes bottom → top', () => {
  const [e] = paint(edges, 'TB')
  expect(e.sourceHandle).toBe('source-4')
  expect(e.targetHandle).toBe('target-1')
})

// The defect it fixes: a card well above the next one. With the floating
// anchor kgraph picked the top side; with these ends it is right → left.
it('an edge to a card far above still leaves right and enters left', () => {
  const [e] = paint(edges)
  const source = { id: 'seat', x: 0, y: 400, width: 300, height: 70, handles: [] }
  const target = { id: 'route', x: 460, y: 0, width: 300, height: 70, handles: [] }
  const ends = resolveEdgeEnds({ source, target, sourceHandle: e.sourceHandle, targetHandle: e.targetHandle, anchor: 'fixed' })
  expect(ends.sourcePosition).toBe('right')
  expect(ends.targetPosition).toBe('left')
  expect(ends.sourceX).toBe(300)
  expect(ends.targetX).toBe(460)
  const floating = resolveEdgeEnds({ source, target, anchor: 'floating' })
  expect(floating.sourcePosition).toBe('top')
})

// paint names the handles. The canvas draws none, so the edge needs the fixed anchor to end there.
// With the floating anchor the edge would take the nearest side again.
it('the canvas uses the fixed anchor, so the ends sit where paint puts them', () => {
  expect(defaultEdgeOptions.anchor).toBe('fixed')
})
