// router.js — the console's routes, on the browser's own history (no
// router dependency). nginx answers every path with index.html
// (try_files), so a reload or a pasted link lands on the same screen.
//
//   /signin                        sign in: the identity provider when one is
//                                  configured; otherwise password and API key
//   /signin/key                    sign in with a password or an API key (the
//                                  front page never links here when SSO is on)
//   /sso/callback                  the identity provider sends the person back
//   /join#<token>                  an invitation link (the token stays in the
//                                  fragment, so it never reaches a server log)
//   /account                       the person: organizations, create, redeem
//   /plugins/<name>/connect#code=  a plugin's connect link: a person connects
//                                  their user in the plugin's tool to their
//                                  member (the code stays in the fragment)
//   /o/<org>/<section>[/<id>]      inside one organization
//
// parse() is pure (tested); useRoute() re-renders on navigation.
import { useEffect, useRef, useState, useSyncExternalStore } from 'react'

const CONNECT = /^\/plugins\/([a-z0-9][a-z0-9-]{0,63})\/connect$/
const ORG = /^\/o\/([^/]+)(?:\/([^/]+))?(?:\/([^/]+))?\/?$/

// parse(pathname) → { name, org?, section?, id? }
export function parse(pathname) {
  const p = (pathname || '/').replace(/\/+$/, '') || '/'
  if (p === '/signin') return { name: 'signin' }
  if (p === '/signin/key') return { name: 'signin', keys: true }
  if (p === '/sso/callback') return { name: 'callback' }
  if (p === '/join') return { name: 'join' }
  if (p === '/account') return { name: 'account' }
  const c = CONNECT.exec(p)
  if (c) return { name: 'connect', plugin: c[1] }
  const m = ORG.exec(p)
  if (m) return { name: 'org', org: decodeURIComponent(m[1]), section: m[2] ? decodeURIComponent(m[2]) : 'overview', id: m[3] ? decodeURIComponent(m[3]) : '' }
  return { name: 'home' }
}

// orgPath builds /o/<org>/<section>[/<id>].
export function orgPath(org, section = 'overview', id = '') {
  return `/o/${encodeURIComponent(org)}/${encodeURIComponent(section)}${id ? '/' + encodeURIComponent(id) : ''}`
}

const listeners = new Set()
const notify = () => listeners.forEach((fn) => fn())

function subscribe(fn) {
  listeners.add(fn)
  window.addEventListener('popstate', fn)
  return () => { listeners.delete(fn); window.removeEventListener('popstate', fn) }
}

// navigate(path, {replace}) moves without a reload. The address is then `path`
// and nothing else: a query string (a filter, a view) does not stay.
export function navigate(path, { replace = false } = {}) {
  if (path === window.location.pathname + window.location.search + window.location.hash) return
  if (replace) window.history.replaceState(null, '', path)
  else window.history.pushState(null, '', path)
  notify()
}

const snapshot = () => window.location.pathname

// The query string of the address: a list keeps its filters and its sort here,
// so Back, Forward and a reload keep them. `useSearch` answers the parameters
// as an object; `setSearch(values)` writes them (an empty value leaves the
// parameter out) and keeps the path and the fragment. A push adds a step to the
// history; `replace` does not (typing in a text box).
const searchNow = () => window.location.search
export function useSearch() {
  const search = useSyncExternalStore(subscribe, searchNow, searchNow)
  return Object.fromEntries(new URLSearchParams(search))
}

export function setSearch(values, { replace = false } = {}) {
  const q = new URLSearchParams()
  for (const [k, v] of Object.entries(values)) if (v) q.set(k, v)
  const text = q.toString()
  const path = window.location.pathname + (text ? '?' + text : '') + window.location.hash
  if (path === window.location.pathname + window.location.search + window.location.hash) return
  // A browser limits history calls (Safari: 100 in 30 seconds) and throws past
  // the limit. The address then keeps its old value; the page goes on.
  try {
    if (replace) window.history.replaceState(null, '', path)
    else window.history.pushState(null, '', path)
  } catch { return }
  notify()
}

// useQueryText: a text box whose value lives in the address. Typing updates the
// box at once and writes the address `wait` ms after the last key (`write`), so
// a fast typist makes one history call, not one per key. A change of the
// address from elsewhere (Back, Clear filters) sets the box.
export function useQueryText(value, write, wait = 250) {
  const [text, setText] = useState(value)
  const written = useRef(value)
  // The timer calls the newest `write`: one made before a chip click would put
  // the old filters back.
  const latest = useRef(write)
  latest.current = write
  useEffect(() => {
    if (value === written.current) return
    written.current = value
    setText(value)
  }, [value])
  useEffect(() => {
    if (text === written.current) return
    const t = setTimeout(() => { written.current = text; latest.current(text) }, wait)
    return () => clearTimeout(t)
  }, [text]) // eslint-disable-line react-hooks/exhaustive-deps
  return [text, setText]
}

// useRoute: the parsed current route.
export function useRoute() {
  const pathname = useSyncExternalStore(subscribe, snapshot, snapshot)
  return parse(pathname)
}
