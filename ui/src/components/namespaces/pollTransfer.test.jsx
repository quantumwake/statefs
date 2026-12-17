// RFC-0036 step 4: the dialog polls a transfer until it ends. The poll is a
// plain function (pollTransfer in transfers.js), so fake timers can drive it
// without a DOM.
import { renderToStaticMarkup } from 'react-dom/server'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { CheckResult } from './MoveToGroupDialog'
import { REASON_FALLBACK, pollTransfer, toCheck } from './transfers'

const text = (el) => renderToStaticMarkup(el).replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim()

beforeEach(() => vi.useFakeTimers())
afterEach(() => vi.useRealTimers())

describe('pollTransfer', () => {
  it('keeps asking while the state stays the same, and stops at a final state', async () => {
    const seen = []
    let calls = 0
    const stop = pollTransfer({
      id: 't1', every: 2000,
      load: async () => { calls++; return { id: 't1', state: calls >= 4 ? 'done' : 'copying' } },
      onTransfer: (t) => seen.push(t.state), onError: () => { throw new Error('no error expected') },
    })
    for (let i = 0; i < 10; i++) await vi.advanceTimersByTimeAsync(2000)
    expect(seen).toEqual(['copying', 'copying', 'copying', 'done'])
    expect(calls).toBe(4) // no ask after the final state
    stop()
  })

  it('shows a transient error and goes on; the next answer clears it', async () => {
    const events = []
    let calls = 0
    const stop = pollTransfer({
      id: 't1', every: 2000,
      load: async () => { calls++; if (calls === 2) throw new Error('network down'); return { id: 't1', state: calls >= 3 ? 'done' : 'copying' } },
      onTransfer: (t) => events.push('transfer:' + t.state), onError: (e) => events.push('error:' + e.message),
    })
    for (let i = 0; i < 6; i++) await vi.advanceTimersByTimeAsync(2000)
    expect(events).toEqual(['transfer:copying', 'error:network down', 'transfer:done'])
    stop()
  })

  it('asks every 2 seconds, not faster', async () => {
    let calls = 0
    const stop = pollTransfer({ id: 't1', load: async () => { calls++; return { state: 'copying' } }, onTransfer: () => {}, onError: () => {} })
    await vi.advanceTimersByTimeAsync(1999)
    expect(calls).toBe(0)
    await vi.advanceTimersByTimeAsync(1)
    expect(calls).toBe(1)
    stop()
  })

  it('the stop function ends it, also while a request is in flight', async () => {
    let calls = 0
    let release
    const stop = pollTransfer({
      id: 't1', every: 1000,
      load: () => { calls++; return new Promise((r) => { release = r }) },
      onTransfer: () => { throw new Error('answered after stop') }, onError: () => {},
    })
    await vi.advanceTimersByTimeAsync(1000)
    stop()
    release({ state: 'copying' })
    await vi.advanceTimersByTimeAsync(10000)
    expect(calls).toBe(1)
  })
})

describe('the words for what the directory sends', () => {
  it('has a fallback for every refusal code the directory sends', () => {
    // The codes of cluster/pkg/api/transfer.go.
    const sent = ['namespace_deleted', 'transfer_running', 'same_group', 'target_unknown', 'target_cordoned', 'target_no_leader',
      'source_no_leader', 'target_no_space', 'target_has_old_copy', 'tickets_off']
    expect(Object.keys(REASON_FALLBACK).sort()).toEqual([...sent].sort())
  })

  it('an unknown size is shown as unknown, with what is needed and the gaps', () => {
    const c = toCheck({ check: { ok: true, size_known: false, size_bytes: 0, needed_bytes: 0, refusals: [], gaps: ['the source leader has reported no size'] } })
    expect(c).toMatchObject({ bytes: null, needed_bytes: null, gaps: ['the source leader has reported no size'] })
    const out = text(<CheckResult check={c} />)
    expect(out).toContain('Size unknown')
    expect(out).toContain('the source leader has reported no size')
  })

  it('a known size shows the size and the space the new group needs', () => {
    const c = toCheck({ check: { ok: true, size_known: true, size_bytes: 1024, needed_bytes: 1229, refusals: [] } })
    const out = text(<CheckResult check={c} />)
    expect(out).toContain('Size 1.0 KiB')
    expect(out).toContain('Needed in the new group (size + 20%) 1.2 KiB')
  })
})
