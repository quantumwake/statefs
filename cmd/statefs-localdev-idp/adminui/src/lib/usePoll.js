// usePoll keeps the admin page's lists current without a reload: a
// sign-up or a sign-in elsewhere shows within one interval.
//
//   - While the tab is visible, it calls load every `interval` ms. The
//     next call waits for the last one to finish, so calls never overlap.
//   - While the tab is hidden (document.hidden), it does not call load.
//     When the tab shows again, it calls load at once and polls again.
//   - refresh() calls load now: call it after every change the page makes.
//     If a call is in flight, refresh() runs one more call after it, so
//     the answer always comes from after the change.
//
// It answers { refresh, lastAt, failed, paused }: lastAt is the time
// (ms) of the last call that succeeded, failed is true when the last call
// threw, paused is true while the tab is hidden. load reports its own
// errors to the page; it throws so usePoll knows the data is old.
import { useCallback, useEffect, useRef, useState } from 'react'

export const POLL_INTERVAL = 5000

export function usePoll(load, { interval = POLL_INTERVAL } = {}) {
  const [lastAt, setLastAt] = useState(null)
  const [failed, setFailed] = useState(false)
  const [paused, setPaused] = useState(() => typeof document !== 'undefined' && document.hidden)
  const loadRef = useRef(load)
  loadRef.current = load
  const poller = useRef(null)
  if (!poller.current) poller.current = createPoller()
  const p = poller.current
  p.interval = interval
  p.load = () => loadRef.current()
  p.onDone = (ok) => { if (ok) setLastAt(Date.now()); setFailed(!ok) }

  useEffect(() => {
    const onVisibility = () => {
      setPaused(document.hidden)
      if (document.hidden) { p.stop(); return }
      p.run()
    }
    p.live = true
    document.addEventListener('visibilitychange', onVisibility)
    if (!document.hidden) p.run()
    return () => {
      p.live = false
      p.stop()
      document.removeEventListener('visibilitychange', onVisibility)
    }
  }, [p])

  const refresh = useCallback(() => p.run(), [p])
  return { refresh, lastAt, failed, paused }
}

// createPoller is usePoll's timer and its one-call-at-a-time rule, apart
// from React. load, onDone and interval are set by the hook each render.
function createPoller() {
  const p = {
    live: false, running: null, again: false, timer: null, interval: POLL_INTERVAL,
    load: async () => {}, onDone: () => {},
    stop() { clearTimeout(p.timer); p.timer = null },
    schedule() {
      p.stop()
      if (!p.live || document.hidden) return
      p.timer = setTimeout(() => { p.timer = null; p.run() }, p.interval)
    },
    run() {
      if (p.running) { p.again = true; return p.running }
      p.stop()
      p.running = (async () => {
        do {
          p.again = false
          let ok = true
          try { await p.load() } catch { ok = false }
          if (p.live) p.onDone(ok)
        } while (p.again && p.live)
        p.running = null
        p.schedule()
      })()
      return p.running
    },
  }
  return p
}

// sinceText is "updated Ns ago" in words for the live indicator.
export function sinceText(lastAt, now = Date.now()) {
  if (lastAt == null) return 'loading…'
  const s = Math.max(0, Math.round((now - lastAt) / 1000))
  if (s < 60) return `updated ${s}s ago`
  const m = Math.floor(s / 60)
  return `updated ${m}m ago`
}
