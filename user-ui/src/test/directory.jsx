// A small fake directory for the tests of the list pages. `routes` maps a
// path to an answer (a value or a function of the request); a path that is not
// there answers an empty object. login() signs in through the real api.
import { vi } from 'vitest'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api } from '../api'

export const wrap = (el) => <ThemeProvider theme={defaultTheme}>{el}</ThemeProvider>

export function directory(who, { admin = who === 'alice', caps = ['read', 'write', 'own', 'manage'], routes = {} } = {}) {
  const calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const body = init.body ? JSON.parse(init.body) : undefined
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: admin, caps } })
    calls.push([init.method || 'GET', u.pathname + u.search, body])
    const hit = routes[u.pathname + u.search] ?? routes[u.pathname]
    if (typeof hit === 'function') {
      const out = await hit({ url: u, body, init }) // a route may answer later (a request that is still running)
      return out && out.status ? { ok: out.status < 400, status: out.status, json: async () => out.body } : ok(out ?? {})
    }
    if (hit && hit.status) return { ok: hit.status < 400, status: hit.status, json: async () => hit.body }
    return ok(hit ?? {})
  })
  return calls
}

export async function login(who, opts) {
  const calls = directory(who, opts)
  await api.login(who, 'x', 'acme')
  return calls
}

// revealed(run) runs `run` with scrollIntoView recorded; it answers the ids
// of the elements that were scrolled to (the pages' linked rows).
export async function revealed(run) {
  const seen = []
  const was = Element.prototype.scrollIntoView
  Element.prototype.scrollIntoView = function scroll() { seen.push(this.id) }
  try { await run(seen) } finally { Element.prototype.scrollIntoView = was }
  return seen
}
