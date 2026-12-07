import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'

// The SSO round trip (sso.js): the browser reads discovery for the
// authorization endpoint only, and hands the code to the DIRECTORY
// (POST /auth/oidc/code). It never calls the provider's token endpoint.

const ISSUER = 'https://idp.example.test'
const TOKEN_ENDPOINT = ISSUER + '/oauth2/token'

function fetchStub(routes) {
  const calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const key = `${init.method || 'GET'} ${String(url).split('?')[0]}`
    calls.push({ key, url: String(url), body: init.body })
    const hit = routes[key]
    const [status, body] = hit || [404, { error: 'not found' }]
    return { ok: status < 300, status, json: async () => body }
  })
  return calls
}

const discovery = [200, { issuer: ISSUER, authorization_endpoint: ISSUER + '/authorize', token_endpoint: TOKEN_ENDPOINT }]

// signIn runs start() and comes back on the callback with the code; it
// answers the fresh module (finish() remembers its outcome per load), the
// calls made after the callback, and what start() kept for the round trip.
async function signIn(routes, { code = 'the-code', state } = {}) {
  vi.resetModules()
  const sso = await import('./sso')
  // jsdom cannot navigate (location.assign is not replaceable); it only
  // reports "Not implemented: navigation", which is silenced here.
  vi.spyOn(console, 'error').mockImplementation(() => {})
  fetchStub({ [`GET ${ISSUER}/.well-known/openid-configuration`]: discovery })
  await sso.start({ issuer: ISSUER, client_id: 'statefs' })
  const pending = JSON.parse(sessionStorage.getItem('statefs_sso_pending'))
  window.history.replaceState(null, '', `/sso/callback?code=${code}&state=${state || pending.state}`)
  const calls = fetchStub(routes)
  return { sso, calls, pending }
}

describe('sign in with SSO', () => {
  beforeEach(() => { sessionStorage.clear() })
  afterEach(() => { vi.restoreAllMocks(); window.history.replaceState(null, '', '/') })

  it('keeps a state, a nonce and a PKCE verifier for the round trip, and no token endpoint', async () => {
    const { pending } = await signIn({})
    expect(pending).toMatchObject({ issuer: ISSUER, client_id: 'statefs', redirect_uri: window.location.origin + '/sso/callback' })
    expect(pending.nonce && pending.state && pending.verifier).toBeTruthy()
    expect(pending.token_endpoint).toBeUndefined()
  })

  it('hands the code to the directory and never calls the token endpoint', async () => {
    const answer = { token: 'acting', tenant: 'acme', memberships: ['acme'], claims: { tenant: 'acme' }, id_token: 'id.tok.en' }
    const { sso, calls, pending } = await signIn({ 'POST /auth/oidc/code': [200, answer] })
    const out = await sso.finish()

    expect(out.idToken).toBe('id.tok.en')
    expect(out.exchanged).toEqual({ token: 'acting', tenant: 'acme', memberships: ['acme'], claims: { tenant: 'acme' } })
    expect(calls.map((c) => c.key)).toEqual(['POST /auth/oidc/code'])
    expect(calls.some((c) => c.url.startsWith(TOKEN_ENDPOINT))).toBe(false)

    const body = JSON.parse(calls[0].body)
    expect(body).toMatchObject({ issuer: ISSUER, client_id: 'statefs', code: 'the-code', redirect_uri: window.location.origin + '/sso/callback', nonce: pending.nonce, code_verifier: pending.verifier })
    expect(body.code_verifier).toMatch(/^[A-Za-z0-9_-]{43,128}$/)
    expect(window.location.pathname + window.location.search).toBe('/')
  })

  it('carries on with the id_token when the directory chose no organization', async () => {
    const { sso } = await signIn({ 'POST /auth/oidc/code': [403, { error: 'no seat', code: 'no_seat', id_token: 'id.tok.en' }] })
    expect(await sso.finish()).toEqual({ idToken: 'id.tok.en', exchanged: null })
  })

  it('says why when the provider refused the code', async () => {
    const { sso } = await signIn({ 'POST /auth/oidc/code': [401, { error: 'x', code: 'oidc_code_rejected', provider_error: 'invalid_grant' }] })
    await expect(sso.finish()).rejects.toThrow(/refused the sign-in \(invalid_grant\)/)
  })

  it('says so when the provider is unavailable', async () => {
    const { sso } = await signIn({ 'POST /auth/oidc/code': [502, { error: 'x', code: 'oidc_provider_unavailable' }] })
    await expect(sso.finish()).rejects.toThrow(/unavailable/)
  })

  it('refuses a callback from another tab (state) without calling anybody', async () => {
    const { sso, calls } = await signIn({}, { state: 'forged' })
    await expect(sso.finish()).rejects.toThrow(/state/)
    expect(calls).toHaveLength(0)
  })
})
