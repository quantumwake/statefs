import { describe, it, expect, beforeEach } from 'vitest'
import { render, screen, act, cleanup } from '@testing-library/react'
import * as cache from './cache'

const deferred = () => { let ok; let fail; const p = new Promise((r, j) => { ok = r; fail = j }); return { p, ok, fail } }

describe('cache: keyed by organization', () => {
  beforeEach(() => { cleanup(); cache.setScope(''); cache.clear() })

  it('drops every entry when the organization changes', async () => {
    cache.setScope('acme')
    await cache.load('graph', async () => ({ members: ['alice'] }))
    await cache.load('ns:1', async () => ({ namespace: '1' }))
    expect(cache.size()).toBe(2)
    cache.setScope('lab')
    expect(cache.size()).toBe(0)
    expect(cache.peek('graph')).toBeUndefined()
  })

  it('never writes an old organization\'s in-flight answer into the new one', async () => {
    cache.setScope('acme')
    const slow = deferred()
    const pending = cache.load('graph', () => slow.p)
    cache.setScope('lab') // the switch happens while acme's read is in flight
    slow.ok({ members: ['acme-secret'] })
    await pending
    expect(cache.peek('graph')).toBeUndefined()
  })

  it('keeps the entries when the same organization is set again', async () => {
    cache.setScope('acme')
    await cache.load('graph', async () => 1)
    cache.setScope('acme')
    expect(cache.peek('graph').value).toBe(1)
  })

  it('runs the clearing hooks on a switch and on clear()', () => {
    let n = 0
    const off = cache.onClearing(() => { n++ })
    cache.setScope('acme')
    cache.setScope('lab')
    cache.clear()
    off()
    expect(n).toBe(3)
  })

  it('re-reads on invalidate, by prefix', async () => {
    cache.setScope('acme')
    let calls = 0
    await cache.load('grants:0', async () => ++calls)
    cache.invalidate('grants')
    await new Promise((r) => setTimeout(r, 0))
    expect(cache.peek('grants:0').value).toBe(2)
  })

  it('a screen reading through the cache shows the new organization\'s data only', async () => {
    const data = { acme: 'acme members', lab: 'lab members' }
    function Members() {
      const org = cache.currentScope()
      const { data: d } = cache.useResource('graph', async () => data[org])
      return <div>{d || 'loading'}</div>
    }
    cache.setScope('acme')
    const { rerender } = render(<Members key="acme" />)
    expect(await screen.findByText('acme members')).toBeTruthy()

    await act(async () => { cache.setScope('lab') })
    rerender(<Members key="lab" />) // App remounts the organization's screens keyed by it
    expect(screen.queryByText('acme members')).toBeNull()
    expect(await screen.findByText('lab members')).toBeTruthy()
  })
})

// patch: the page shows the new value at once. A read that started before the patch carries the old
// value: it must not put it back, and a read that fails must not restore it.
describe('cache: patch wins over an older read', () => {
  beforeEach(() => { cleanup(); cache.setScope(''); cache.clear() })
  const rename = (v) => ({ ...v, name: 'new' })

  it('a slow, older read that lands after the patch does not undo it', async () => {
    cache.setScope('acme')
    await cache.load('team', async () => ({ name: 'old' }))
    const slow = deferred()
    const pending = cache.load('team', () => slow.p) // starts before the patch
    cache.patch('team', rename)
    slow.ok({ name: 'old' })
    await pending
    expect(cache.peek('team').value.name).toBe('new')
    expect(cache.peek('team').loading).toBe(false)
  })

  it('a read that starts after the patch still replaces it', async () => {
    cache.setScope('acme')
    await cache.load('team', async () => ({ name: 'old' }))
    cache.patch('team', rename)
    await cache.load('team', async () => ({ name: 'server', extra: 1 }))
    expect(cache.peek('team').value).toEqual({ name: 'server', extra: 1 })
  })

  it('a failed re-read keeps the patched value', async () => {
    cache.setScope('acme')
    await cache.load('team', async () => ({ name: 'old' }))
    const slow = deferred()
    const pending = cache.load('team', () => slow.p)
    cache.patch('team', rename)
    slow.fail(new Error('down'))
    await pending
    expect(cache.peek('team').value.name).toBe('new')
    expect(cache.peek('team').error).toBeTruthy()
  })
})
