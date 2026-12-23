// cache.js — the console's data cache, keyed by ORGANIZATION.
//
// Every entry lives under the organization (tenant) it was read for. The
// cache holds one organization at a time: setScope() to another one — an
// organization switch — and clear() on sign-out drop EVERYTHING, and bump
// a generation so a request still in flight for the old organization can
// never write its answer into the new one. Nothing here touches
// localStorage or sessionStorage: it is memory only, gone with the tab.
//
//   useResource(key, fetcher, {refreshMs})  read through the cache
//   invalidate(prefix)                      re-read after a mutation
//
// The rule: switching organization drops every
// cached query, page and window state of the previous one. The page and
// window state are dropped by remounting the organization's screens
// (OrgShell is keyed by the tenant); the data is dropped here.
import { useCallback, useEffect, useSyncExternalStore } from 'react'

let scope = ''
let generation = 0
let version = 0
const entries = new Map() // key -> { value?, error?, loading, at }
const fetchers = new Map() // key -> the latest fetcher, for invalidate
const listeners = new Set()
const onClear = new Set()
let tick = 0 // orders the starts of reads and the patches
const patched = new Map() // key -> the tick of its last patch: a read that started before it must not undo it

const notify = () => { version++; listeners.forEach((fn) => fn()) }

export const currentScope = () => scope

// clear drops every entry and every in-flight answer; onClearing hooks
// (the activity log, the namespace-meta memo) run too.
export function clear() {
  entries.clear()
  fetchers.clear()
  patched.clear()
  generation++
  onClear.forEach((fn) => fn())
  notify()
}

// setScope switches the cache to another organization, clearing the old.
export function setScope(tenant) {
  if (tenant === scope) return
  clear()
  scope = tenant || ''
}

// onClearing(fn): fn runs on every clear (sign-out, switch). Answers the
// unsubscribe.
export function onClearing(fn) {
  onClear.add(fn)
  return () => onClear.delete(fn)
}

export const peek = (key) => entries.get(key)
export const size = () => entries.size

// load runs the fetcher and stores the answer — only if the cache is
// still in the generation (and organization) the request started in.
export async function load(key, fetcher) {
  const gen = generation
  const started = ++tick
  const prev = entries.get(key)
  fetchers.set(key, fetcher)
  entries.set(key, { ...(prev || {}), loading: true })
  notify()
  try {
    const value = await fetcher()
    if (gen !== generation) return undefined
    // A patch made after this read started is newer than the answer: the answer must not undo it.
    if (patched.get(key) > started) {
      entries.set(key, { ...entries.get(key), error: null, loading: false })
      notify()
      return entries.get(key).value
    }
    entries.set(key, { value, error: null, loading: false, at: Date.now() })
    notify()
    return value
  } catch (error) {
    if (gen !== generation) return undefined
    entries.set(key, { ...(entries.get(key) || prev || {}), error, loading: false, at: Date.now() }) // keeps a patched value
    notify()
    return undefined
  }
}

// invalidate re-reads every cached key that starts with prefix, but not the
// keys that start with `except` (when it is given).
export function invalidate(prefix = '', except = '') {
  for (const [key, fetcher] of [...fetchers]) {
    if (key.startsWith(prefix) && !(except && key.startsWith(except))) load(key, fetcher)
  }
}

// patch(key, fn): change the cached value of `key` now, for a change that the
// server has made and the next read will confirm. A key that is not read yet is left alone.
export function patch(key, fn) {
  const e = entries.get(key)
  if (!e || e.value === undefined) return
  entries.set(key, { ...e, value: fn(e.value) })
  patched.set(key, ++tick)
  notify()
}

function subscribe(fn) {
  listeners.add(fn)
  return () => listeners.delete(fn)
}

const getVersion = () => version

// useResource reads `key` through the cache: the first reader fetches,
// later readers share the answer; refreshMs re-reads on a timer.
// The key must be stable for the same data; pass null to skip.
export function useResource(key, fetcher, { refreshMs = 0 } = {}) {
  useSyncExternalStore(subscribe, getVersion, getVersion)
  const entry = key ? entries.get(key) : undefined
  const reload = useCallback(() => (key ? load(key, fetcher) : undefined), [key]) // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => {
    if (!key) return undefined
    const e = entries.get(key)
    if (!e || (!e.loading && e.value === undefined && !e.error)) load(key, fetcher)
    if (!refreshMs) return undefined
    const t = setInterval(() => load(key, fetcher), refreshMs)
    return () => clearInterval(t)
  }, [key, refreshMs]) // eslint-disable-line react-hooks/exhaustive-deps

  return { data: entry?.value, error: entry?.error || null, loading: !!entry?.loading || (key && !entry), reload }
}
