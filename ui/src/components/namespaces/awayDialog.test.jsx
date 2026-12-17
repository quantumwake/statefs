// The operator closes the dialog while X moves, then opens the dialog of Y.
// The open effect resets the dialog and X's poll stops. X's "moving" mark must
// still clear when X ends.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const moving = []
vi.mock('react', async (orig) => {
  const real = await orig()
  return {
    ...real,
    useReducer: () => [{ phase: 'running', target: '', check: null, error: '', transfer: { id: 'tx', namespace: 'x', state: 'copying', source_group: 'a', target_group: 'b' } }, () => {}],
    useState: (v) => [typeof v === 'function' ? v() : v, () => {}],
    useRef: (v) => ({ current: v }),
    useEffect: (fn) => { fn() },
  }
})
vi.mock('../../api', () => ({
  api: {
    namespaceTransfers: () => Promise.resolve({ transfers: [] }),
    transfer: vi.fn(async () => ({ id: 'tx', namespace: 'x', state: 'done' })),
  },
}))

import MoveToGroupDialog from './MoveToGroupDialog'
import { watchAway } from './transfers'

beforeEach(() => vi.useFakeTimers())
afterEach(() => vi.useRealTimers())

describe('a move whose dialog was left', () => {
  it('clears its moving mark when it ends', async () => {
    MoveToGroupDialog({ row: { namespace: 'y', node_id: 'a' }, nodes: [], groups: {}, onClose() {}, onChanged() {}, onToast() {}, onMoving: (ns, on) => moving.push([ns, on]) })
    await vi.advanceTimersByTimeAsync(2100)
    expect(moving).toContainEqual(['x', false])
  })

  it('watchAway calls onEnded once, at the final state only', async () => {
    let n = 0
    const ended = []
    const stop = watchAway({ transfer: { id: 't' }, every: 100, load: async () => ({ id: 't', state: ++n < 3 ? 'copying' : 'failed' }), onEnded: (t) => ended.push(t.state) })
    await vi.advanceTimersByTimeAsync(1000)
    expect(ended).toEqual(['failed'])
    stop()
  })
})
