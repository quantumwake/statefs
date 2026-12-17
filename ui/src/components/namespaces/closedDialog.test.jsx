// The operator closes the dialog while the move goes on (row becomes null, the
// dialog stays mounted in NamespaceViewerTable and its poll goes on). When the
// move ends the effect on [id, state] runs with row === null: it must not
// throw, must clear the moving mark of the namespace, and must never ask the
// api for "undefined".
import { describe, expect, it, vi } from 'vitest'

const calls = { moving: [], history: [], toast: [] }
vi.mock('react', async (orig) => {
  const real = await orig()
  return {
    ...real,
    // the reducer state the poll leaves behind once the transfer is done
    useReducer: () => [{ phase: 'running', target: '', check: null, error: '', transfer: { id: 't1', namespace: 'orders', state: 'done', source_group: 'a', target_group: 'b' } }, () => {}],
    useState: (v) => [typeof v === 'function' ? v() : v, () => {}],
    useRef: (v) => ({ current: v }),
    useEffect: (fn) => { fn() },
  }
})
vi.mock('../../api', () => ({ api: { namespaceTransfers: (ns) => { calls.history.push(ns); return Promise.resolve({ transfers: [] }) }, transfer: vi.fn() } }))

import MoveToGroupDialog from './MoveToGroupDialog'

describe('the dialog was closed while the move ran', () => {
  it('does not throw when the move ends, clears the moving mark, and asks the api for the real namespace', () => {
    MoveToGroupDialog({
      row: null, nodes: [], groups: {}, onClose() {}, onChanged() {},
      onToast: (m) => calls.toast.push(m),
      onMoving: (ns, on) => calls.moving.push([ns, on]),
    })
    expect(calls.moving).toEqual([['orders', false]])
    expect(calls.history).toEqual(['orders'])
    expect(calls.toast).toEqual(['orders moved to b'])
  })
})
