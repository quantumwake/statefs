import { describe, expect, it } from 'vitest'
import { treeLayout, radialLayout, concentricLayout, forceLayout, circleLayout, gridLayout } from '@quantumwake/kgraph-extended'
import { LAYOUTS, LAYOUT_OPTIONS, TRACE_OPTIONS, alignEdges, edgeEnds, loadPrefs, organizeWith, pickLayout, pickTrace, savePrefs } from './layouts'

// memory: a storage that works; closed: one that refuses, as a private
// window can.
const memory = () => {
  const m = new Map()
  return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)) }
}
const closed = { getItem: () => { throw new Error('closed') }, setItem: () => { throw new Error('closed') } }

describe('the layout table', () => {
  it('offers the seven layouts in the picker order', () => {
    expect(LAYOUT_OPTIONS.map((o) => o.value)).toEqual(['layered', 'tree', 'radial', 'concentric', 'force', 'circle', 'grid'])
    expect(LAYOUT_OPTIONS.every((o) => o.label === LAYOUTS[o.value].label)).toBe(true)
    expect(TRACE_OPTIONS.map((o) => o.value)).toEqual(['lineage', 'downstream', 'upstream'])
  })

  it('names each layout\'s own function', () => {
    expect(LAYOUTS.layered.options.layout).toBeUndefined()
    expect(LAYOUTS.tree.options.layout).toBe(treeLayout)
    expect(LAYOUTS.radial.options.layout).toBe(radialLayout)
    expect(LAYOUTS.concentric.options.layout).toBe(concentricLayout)
    expect(LAYOUTS.force.options.layout).toBe(forceLayout)
    expect(LAYOUTS.circle.options.layout).toBe(circleLayout)
    expect(LAYOUTS.grid.options.layout).toBe(gridLayout)
  })

  it('gives organize the layout function and the gaps', () => {
    expect(organizeWith('tree')).toMatchObject({ layout: treeLayout, direction: 'TB', nodeGap: 28, layerGap: 72, cellGap: 24 })
    expect(organizeWith('layered').layout).toBeUndefined()
    expect(organizeWith('grid', { aspect: 2 })).toMatchObject({ layout: gridLayout, aspect: 2 })
  })

  it('lets the console set the direction and the frame sizes', () => {
    expect(organizeWith('layered', { direction: 'LR', groupPadding: 14 })).toMatchObject({ direction: 'LR', groupPadding: 14 })
  })

  it('gives the root to the radial layout only', () => {
    expect(organizeWith('radial', { root: 'r' })).toMatchObject({ layout: radialLayout, root: 'r' })
    expect(organizeWith('tree', { root: 'r' }).root).toBeUndefined()
    expect(organizeWith('grid', { root: 'r' }).root).toBeUndefined()
  })

  it('falls back to layered for a layout it does not know', () => {
    expect(organizeWith('spiral')).toMatchObject({ direction: 'TB' })
    expect(pickLayout('spiral', 'grid')).toBe('grid')
    expect(pickLayout('force', 'grid')).toBe('force')
    expect(pickLayout(undefined, 'layered')).toBe('layered')
    expect(pickTrace('upstream')).toBe('upstream')
    expect(pickTrace('sideways')).toBe('lineage')
  })
})

describe('the stored choices', () => {
  it('keep each viewer\'s choices under the key given, merged', () => {
    const s = memory()
    savePrefs('k:alice', { layout: 'radial' }, s)
    savePrefs('k:alice', { trace: 'upstream' }, s)
    expect(loadPrefs('k:alice', s)).toEqual({ layout: 'radial', trace: 'upstream' })
    expect(loadPrefs('k:bob', s)).toEqual({})
  })

  it('read as nothing when the stored text is not an object', () => {
    const s = memory()
    s.setItem('k', 'not json')
    expect(loadPrefs('k', s)).toEqual({})
    s.setItem('k', 'null')
    expect(loadPrefs('k', s)).toEqual({})
  })

  it('work without storage: nothing is kept and nothing throws', () => {
    expect(() => savePrefs('k', { layout: 'grid' }, closed)).not.toThrow()
    expect(loadPrefs('k', closed)).toEqual({})
  })
})

describe('the edge ends', () => {
  it('join the sides that face along a layout with a direction', () => {
    expect(edgeEnds('layered')).toEqual({ anchor: 'fixed', path: 'bezier', sourceHandle: 'source-4', targetHandle: 'target-1' })
    expect(edgeEnds('tree', 'LR')).toEqual({ anchor: 'fixed', path: 'bezier', sourceHandle: 'source-3', targetHandle: 'target-2' })
  })

  it('join the facing sides with a straight line in the other layouts', () => {
    for (const c of ['radial', 'concentric', 'force', 'circle', 'grid']) expect(edgeEnds(c, 'LR')).toEqual({ anchor: 'floating', path: 'straight' })
  })

  it('are set on every edge and keep the rest of it', () => {
    const [e] = alignEdges([{ id: 'e', source: 'a', target: 'b', data: { label: 'x' } }], 'layered', 'LR')
    expect(e).toMatchObject({ id: 'e', source: 'a', target: 'b', data: { label: 'x' }, anchor: 'fixed', sourceHandle: 'source-3', targetHandle: 'target-2' })
  })
})
