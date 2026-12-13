import { describe, it, expect, beforeEach, vi } from 'vitest'
import { api, session, signOut, setIdToken, joinLink, noSeat, personName } from './api'
import * as cache from './lib/cache'

// fetchStub answers by "METHOD path" with [status, body].
function fetchStub(routes) {
  const calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const path = String(url).replace(/^https?:\/\/[^/]+/, '').split('?')[0]
    const key = `${init.method || 'GET'} ${path}`
    calls.push({ key, init })
    const hit = typeof routes[key] === 'function' ? routes[key](init) : routes[key]
    const [status, body] = hit || [404, { error: 'not found', code: 'not_found' }]
    return { ok: status < 300, status, json: async () => body }
  })
  return calls
}

// A localStorage that records every write: the console must never make one
// (tokens live in memory or sessionStorage only). Stubbed, because some
// Node versions shadow jsdom's storage with their own.
function trapStorage() {
  const writes = []
  const store = { setItem: (k, v) => writes.push([k, v]), getItem: () => null, removeItem: () => {}, clear: () => {}, key: () => null, get length() { return 0 } }
  vi.stubGlobal('localStorage', store)
  return writes
}

const tokenFor = (tenant, is_admin = true) => [200, { token: 'tok-' + tenant, tenant, memberships: ['acme', 'lab'], claims: { sub: 'alice', tenant, is_admin } }]

describe('api: organizations and the cache', () => {
  let writes
  beforeEach(() => { writes = trapStorage(); signOut(); sessionStorage.clear() })

  it('switching organization drops every cached read of the previous one', async () => {
    fetchStub({ 'POST /auth/token': (init) => tokenFor(JSON.parse(init.body).tenant || 'acme') })
    await api.login('alice', 'demo', 'acme')
    expect(session.tenant()).toBe('acme')
    await cache.load('graph', async () => ({ tenant: 'acme', members: ['acme-only'] }))
    await cache.load('person-invitations', async () => ({ invitations: [{ id: 'acme-invite' }] }))
    expect(cache.size()).toBe(2)

    await api.switchTenant('lab')
    expect(session.tenant()).toBe('lab')
    expect(cache.currentScope()).toBe('lab')
    expect(cache.size()).toBe(0)
  })

  it('sign-out clears the tokens, the id_token and the cache, and never used localStorage', async () => {
    fetchStub({ 'POST /auth/token': tokenFor('acme') })
    setIdToken('header.payload.sig')
    await api.loginWithIdToken('header.payload.sig', 'acme')
    await cache.load('graph', async () => 1)
    expect(sessionStorage.getItem('statefs_token')).toBe('tok-acme')

    signOut()
    expect(session.active()).toBe(false)
    expect(session.hasAccount()).toBe(false)
    expect(cache.size()).toBe(0)
    expect(sessionStorage.getItem('statefs_token')).toBeNull()
    expect(writes).toEqual([])
  })

  it('sign-out forgets the identity graph layouts this console saved', () => {
    const data = { 'kgraph:positions:statefs:acme': '{}', 'kgraph:positions:other': '{}', unrelated: 'x' }
    const removed = []
    vi.stubGlobal('localStorage', {
      get length() { return Object.keys(data).length }, key: (i) => Object.keys(data)[i] ?? null,
      removeItem: (k) => { removed.push(k); delete data[k] }, getItem: (k) => data[k] ?? null, setItem: () => {}, clear: () => {},
    })
    signOut()
    expect(removed).toEqual(['kgraph:positions:statefs:acme'])
  })

  it('keeps the id_token out of every storage', async () => {
    fetchStub({ 'POST /auth/token': tokenFor('acme'), 'POST /api/v1/account': [200, { tenants: [] }] })
    setIdToken('the.id.token')
    await api.account.ensure()
    await api.enter('acme')
    const stored = JSON.stringify({ ...sessionStorage }) + JSON.stringify(writes)
    expect(stored).not.toContain('the.id.token')
  })

  it('sends the id_token on the account plane and the acting token on the tenant plane', async () => {
    const calls = fetchStub({
      'POST /auth/token': tokenFor('acme'),
      'GET /api/v1/account': [200, { tenants: [] }],
      'GET /api/v1/tenant/person-invitations': [200, { invitations: [] }],
    })
    setIdToken('the.id.token')
    await api.account.get()
    await api.enter('acme')
    await api.personInvitations()
    expect(calls.find((c) => c.key === 'GET /api/v1/account').init.headers.Authorization).toBe('Bearer the.id.token')
    expect(calls.find((c) => c.key === 'GET /api/v1/tenant/person-invitations').init.headers.Authorization).toBe('Bearer tok-acme')
  })

  it('names the person by the account email, not the generated handle, and forgets it on sign-out', async () => {
    fetchStub({
      'POST /api/v1/account': [200, { email: 'ana@example.test', username: 'acct-ana-1f2e', tenants: [{ slug: 'acme-7k2p', display_name: 'Acme' }] }],
      'POST /auth/token': [200, { token: 't', tenant: 'acme-7k2p', memberships: ['acme-7k2p'], claims: { sub: 'acct-ana-1f2e', tenant: 'acme-7k2p' } }],
    })
    setIdToken('id')
    await api.account.ensure()
    await api.enter('acme-7k2p')
    expect(session.displayName()).toBe('ana@example.test')
    expect(session.orgName('acme-7k2p')).toBe('Acme')
    signOut()
    expect(session.displayName()).toBe('')
    expect(session.account()).toBeNull()
  })

  it('names a person by email first, the handle only without one', () => {
    expect(personName({ email: 'ana@example.test', username: 'acct-localdev-3f2a', subject: 'ana' })).toBe('ana@example.test')
    expect(personName({ email: '', username: 'acct-localdev-3f2a', subject: 'ana' })).toBe('acct-localdev-3f2a')
    expect(personName({ email: '', username: '', subject: 'user_01H' })).toBe('user_01H')
    expect(personName(null, 'alice')).toBe('alice')
  })

  it('reads no_seat from the exchange as "no organization yet"', async () => {
    fetchStub({ 'POST /auth/token': [403, { error: 'no organization', code: 'no_seat' }] })
    setIdToken('t')
    const e = await api.enter('').catch((x) => x)
    expect(noSeat(e)).toBe(true)
  })

  it('builds the join link with the token in the fragment', () => {
    expect(joinLink('pi_abc', 'https://home.example.test')).toBe('https://home.example.test/join#pi_abc')
  })
})

// C6 (PR #5 review): a plugin's 401 re-exchanges the credential only when
// the acting token is about to expire; any other 401 is the plugin's own
// answer, shown as its error, and the credential is not presented again.
describe('api: a plugin 401', () => {
  beforeEach(() => { trapStorage(); signOut(); sessionStorage.clear() })
  const PLUGIN = 'https://plugin.example.com'
  const routes = (expires_in) => ({
    'POST /auth/token': [200, { token: 'tok', tenant: 'acme', memberships: ['acme'], claims: { sub: 'alice', tenant: 'acme', is_admin: true }, expires_in }],
    'GET /v1/chat': [401, { error: 'not yours', code: 'install_not_yours' }],
  })

  it('does not re-exchange when the token has more than 60 s left', async () => {
    const calls = fetchStub(routes(900))
    await api.login('alice', 'demo', 'acme')
    calls.length = 0
    const err = await api.plugin.call(PLUGIN, 'GET', '/v1/chat').catch((e) => e)
    expect(err.code).toBe('install_not_yours')
    expect(calls.map((c) => c.key)).toEqual(['GET /v1/chat'])
    expect(session.active()).toBe(true)
  })

  it('re-exchanges once when the token is within 60 s of expiry', async () => {
    const calls = fetchStub(routes(30))
    await api.login('alice', 'demo', 'acme')
    calls.length = 0
    await api.plugin.call(PLUGIN, 'GET', '/v1/chat').catch((e) => e)
    expect(calls.map((c) => c.key)).toEqual(['GET /v1/chat', 'POST /auth/token', 'GET /v1/chat'])
  })
})

// N3 (re-check of PR #5): a pending plugin install and a held return
// belong to the signed-in organization: sign-out and an organization
// switch drop them; the first sign-in after a return keeps them.
describe('api: the plugin hand-off is dropped on sign-out and on a switch', () => {
  beforeEach(() => { trapStorage(); signOut(); sessionStorage.clear() })
  const hold = async () => {
    const P = await import('./lib/plugins')
    P.holdPending({ plugin: 'slack', url: 'https://p.example.com', tenant: 'acme', enroll_token: 'en_1' })
    P.captureReturn({ search: '?plugin=slack&finish=h', pathname: '/', hash: '' }, { replaceState: () => {} })
    return P
  }

  it('the first sign-in keeps it; sign-out drops it', async () => {
    fetchStub({ 'POST /auth/token': tokenFor('acme') })
    const P = await hold()
    await api.login('alice', 'demo', 'acme')
    expect(P.heldPending('slack')).not.toBeNull()
    expect(P.heldReturn()).not.toBeNull()
    signOut()
    expect(P.heldPending('slack')).toBeNull()
    expect(P.heldReturn()).toBeNull()
  })

  it('switching organization drops it', async () => {
    fetchStub({ 'POST /auth/token': (init) => tokenFor(JSON.parse(init.body).tenant || 'acme') })
    await api.login('alice', 'demo', 'acme')
    const P = await hold()
    await api.switchTenant('lab')
    expect(P.heldPending('slack')).toBeNull()
    expect(P.heldReturn()).toBeNull()
  })
})
