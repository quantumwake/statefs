import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { usePoll, sinceText } from './usePoll'

globalThis.IS_REACT_ACT_ENVIRONMENT = true

// setHidden flips document.hidden and fires visibilitychange, as a
// browser does when the tab is hidden or shown.
function setHidden(hidden) {
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => hidden })
  document.dispatchEvent(new Event('visibilitychange'))
}

// mount renders a component that calls usePoll(load) and answers the
// hook's latest result.
function mount(load, opts) {
  const out = { current: null }
  function Probe() { out.current = usePoll(load, opts); return null }
  const el = document.createElement('div')
  const root = createRoot(el)
  act(() => root.render(createElement(Probe)))
  out.unmount = () => act(() => root.unmount())
  return out
}

// tick advances fake time and lets the load promises settle.
const tick = (ms) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

describe('usePoll', () => {
  let probe
  beforeEach(() => { vi.useFakeTimers(); setHidden(false) })
  afterEach(() => { probe?.unmount(); probe = null; vi.useRealTimers(); setHidden(false) })

  it('loads at once, then every interval while the tab is visible', async () => {
    const load = vi.fn(async () => {})
    probe = mount(load, { interval: 5000 })
    await tick(0)
    expect(load).toHaveBeenCalledTimes(1)
    expect(probe.current.lastAt).not.toBeNull()
    await tick(5000)
    expect(load).toHaveBeenCalledTimes(2)
    await tick(5000)
    expect(load).toHaveBeenCalledTimes(3)
  })

  it('pauses while the tab is hidden, and loads at once when it shows again', async () => {
    const load = vi.fn(async () => {})
    probe = mount(load, { interval: 5000 })
    await tick(0)
    act(() => setHidden(true))
    expect(probe.current.paused).toBe(true)
    await tick(30000)
    expect(load).toHaveBeenCalledTimes(1)
    act(() => setHidden(false))
    await tick(0)
    expect(probe.current.paused).toBe(false)
    expect(load).toHaveBeenCalledTimes(2)
    await tick(5000)
    expect(load).toHaveBeenCalledTimes(3)
  })

  it('does not load on mount while the tab is hidden', async () => {
    setHidden(true)
    const load = vi.fn(async () => {})
    probe = mount(load, { interval: 5000 })
    await tick(20000)
    expect(load).not.toHaveBeenCalled()
  })

  it('refreshes at once after a change, and restarts the interval', async () => {
    const load = vi.fn(async () => {})
    probe = mount(load, { interval: 5000 })
    await tick(3000)
    await act(() => probe.current.refresh())
    expect(load).toHaveBeenCalledTimes(2)
    await tick(4000)
    expect(load).toHaveBeenCalledTimes(2)
    await tick(1000)
    expect(load).toHaveBeenCalledTimes(3)
  })

  it('runs one more load when a refresh comes during a load, never two at once', async () => {
    let inFlight = 0
    let most = 0
    let release
    const load = vi.fn(() => {
      inFlight++; most = Math.max(most, inFlight)
      return new Promise((resolve) => { release = () => { inFlight--; resolve() } })
    })
    probe = mount(load, { interval: 5000 })
    expect(load).toHaveBeenCalledTimes(1)
    act(() => { probe.current.refresh(); probe.current.refresh() })
    expect(load).toHaveBeenCalledTimes(1)
    await act(async () => { release() })
    expect(load).toHaveBeenCalledTimes(2)
    await act(async () => { release() })
    expect(load).toHaveBeenCalledTimes(2)
    expect(most).toBe(1)
  })

  it('marks a failed load, and clears the mark when a load succeeds', async () => {
    let fail = true
    const load = vi.fn(async () => { if (fail) throw new Error('down') })
    probe = mount(load, { interval: 5000 })
    await tick(0)
    expect(probe.current.failed).toBe(true)
    expect(probe.current.lastAt).toBeNull()
    fail = false
    await tick(5000)
    expect(probe.current.failed).toBe(false)
    expect(probe.current.lastAt).not.toBeNull()
  })

  it('stops after unmount', async () => {
    const load = vi.fn(async () => {})
    probe = mount(load, { interval: 5000 })
    await tick(0)
    probe.unmount(); probe = null
    await tick(20000)
    expect(load).toHaveBeenCalledTimes(1)
  })
})

describe('sinceText', () => {
  it('says how long ago', () => {
    expect(sinceText(null)).toBe('loading…')
    expect(sinceText(10_000, 13_400)).toBe('updated 3s ago')
    expect(sinceText(0, 125_000)).toBe('updated 2m ago')
  })
})
