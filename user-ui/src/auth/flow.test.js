import { describe, it, expect, beforeEach, vi } from 'vitest'
import { afterIdToken, holdJoin, pendingJoin, candidates, joinError, byInvitation } from './flow'
import { signOut, session } from '../api'

function fetchStub(routes) {
  const calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const key = `${init.method || 'GET'} ${String(url).split('?')[0]}`
    calls.push({ key, body: init.body ? JSON.parse(init.body) : null })
    const hit = typeof routes[key] === 'function' ? routes[key](init) : routes[key]
    const [status, body] = hit || [404, { error: 'not found', code: 'not_found' }]
    return { ok: status < 300, status, json: async () => body }
  })
  return calls
}

const account = (tenants, extra = {}) => [200, { exists: true, tenants, mapped_tenants: [], can_create: true, quota: { used: 0, limit: 3 }, ...extra }]
const token = (tenant) => [200, { token: 't-' + tenant, tenant, memberships: [tenant], claims: { sub: 'ana', tenant } }]

describe('after sign-in at the provider', () => {
  beforeEach(() => { signOut(); sessionStorage.clear() })

  it('ensures the account first, then enters the only organization', async () => {
    const calls = fetchStub({ 'POST /api/v1/account': account([{ slug: 'acme', is_admin: true }]), 'POST /auth/token': token('acme') })
    const out = await afterIdToken('id')
    expect(calls[0].key).toBe('POST /api/v1/account')
    expect(out).toEqual({ to: 'org', tenant: 'acme' })
    expect(session.tenant()).toBe('acme')
  })

  it('lands on the account screen with no organization', async () => {
    fetchStub({ 'POST /api/v1/account': account([]) })
    expect((await afterIdToken('id')).to).toBe('account')
  })

  it('lands on the account screen to pick one of several', async () => {
    fetchStub({ 'POST /api/v1/account': account([{ slug: 'a' }], { mapped_tenants: ['ops'] }) })
    expect((await afterIdToken('id')).to).toBe('account')
  })

  it('redeems a waiting invitation and enters its organization', async () => {
    holdJoin('pi_x')
    const calls = fetchStub({
      'POST /api/v1/account': account([]),
      'POST /api/v1/account/invitations/redeem': [200, { tenant: { slug: 'lab', is_admin: false } }],
      'POST /auth/token': token('lab'),
    })
    const out = await afterIdToken('id')
    expect(calls.find((c) => c.key.endsWith('/redeem')).body).toEqual({ token: 'pi_x' })
    expect(out).toEqual({ to: 'org', tenant: 'lab' })
    expect(pendingJoin()).toBe('')
  })

  it('says why a refused invitation failed, and forgets it', async () => {
    holdJoin('pi_bad')
    fetchStub({ 'POST /api/v1/account': account([]), 'POST /api/v1/account/invitations/redeem': [404, { error: 'x', code: 'invitation_not_found' }] })
    const out = await afterIdToken('id')
    expect(out.to).toBe('account')
    expect(out.error).toMatch(/not valid/)
    expect(pendingJoin()).toBe('')
  })

  it('enters the configured organization (OIDC_TENANT) directly', async () => {
    fetchStub({ 'POST /api/v1/account': account([{ slug: 'a' }, { slug: 'b' }]), 'POST /auth/token': token('b') })
    expect(await afterIdToken('id', { configTenant: 'b' })).toEqual({ to: 'org', tenant: 'b' })
  })

  it('lands on the account screen when the configured organization is not one of the account\'s', async () => {
    fetchStub({ 'POST /api/v1/account': account([{ slug: 'a' }]), 'POST /auth/token': [401, { error: 'invalid credentials' }] })
    expect((await afterIdToken('id', { configTenant: 'demo' })).to).toBe('account')
  })

  // The code exchange (POST /auth/oidc/code) already minted an acting
  // token: entering that organization reuses it, no second exchange.
  it('reuses the code exchange\'s acting token for the organization it entered', async () => {
    const calls = fetchStub({ 'POST /api/v1/account': account([{ slug: 'acme', is_admin: true }]) })
    const out = await afterIdToken('id', { exchanged: token('acme')[1] })
    expect(out).toEqual({ to: 'org', tenant: 'acme' })
    expect(calls.map((c) => c.key)).toEqual(['POST /api/v1/account'])
    expect(session.tenant()).toBe('acme')
    expect(session.idToken()).toBe('id')
  })

  it('drops the code exchange\'s acting token when the person lands on the account screen', async () => {
    fetchStub({ 'POST /api/v1/account': account([{ slug: 'a' }, { slug: 'b' }]) })
    const out = await afterIdToken('id', { exchanged: token('a')[1] })
    expect(out.to).toBe('account')
    expect(session.active()).toBe(false)
    expect(session.hasAccount()).toBe(true)
  })

  it('exchanges again for another organization than the code exchange picked', async () => {
    const calls = fetchStub({ 'POST /api/v1/account': account([{ slug: 'a' }, { slug: 'b' }]), 'POST /auth/token': token('b') })
    expect(await afterIdToken('id', { configTenant: 'b', exchanged: token('a')[1] })).toEqual({ to: 'org', tenant: 'b' })
    expect(calls.find((c) => c.key === 'POST /auth/token').body).toEqual({ id_token: 'id', tenant: 'b' })
  })

  it('falls back to the plain exchange on a directory without accounts', async () => {
    fetchStub({ 'POST /auth/token': [400, { error: 'choose a tenant', memberships: ['a', 'b'] }] })
    expect(await afterIdToken('id')).toEqual({ to: 'choose', memberships: ['a', 'b'] })
  })

  it('falls back when the directory has no account store (503 accounts_disabled)', async () => {
    fetchStub({ 'POST /api/v1/account': [503, { code: 'accounts_disabled' }], 'POST /auth/token': token('demo') })
    expect(await afterIdToken('id')).toEqual({ to: 'org', tenant: 'demo' })
  })

  it('invitation-only sign-up, no account yet: the account screen asks for the invitation', async () => {
    const calls = fetchStub({ 'POST /api/v1/account': [403, { error: 'by invitation', code: 'signup_closed', signup: 'invite' }] })
    expect(await afterIdToken('id')).toEqual({ to: 'account' })
    expect(calls.map((c) => c.key)).toEqual(['POST /api/v1/account'])
    expect(session.hasAccount()).toBe(true)
  })

  it('invitation-only sign-up with a waiting invitation link: redeeming it creates the account and enters', async () => {
    holdJoin('pi_x')
    const calls = fetchStub({
      'POST /api/v1/account': [403, { error: 'by invitation', code: 'signup_closed', signup: 'invite' }],
      'POST /api/v1/account/invitations/redeem': [200, { tenant: { slug: 'lab', is_admin: false } }],
      'GET /api/v1/account': account([{ slug: 'lab' }]),
      'POST /auth/token': token('lab'),
    })
    expect(await afterIdToken('id')).toEqual({ to: 'org', tenant: 'lab' })
    expect(calls.find((c) => c.key.endsWith('/redeem')).body).toEqual({ token: 'pi_x' })
    expect(pendingJoin()).toBe('')
  })

  it('invitation-only sign-up, a refused invitation: the account screen with the reason', async () => {
    holdJoin('pi_bad')
    fetchStub({
      'POST /api/v1/account': [403, { error: 'by invitation', code: 'signup_closed', signup: 'invite' }],
      'POST /api/v1/account/invitations/redeem': [404, { error: 'x', code: 'invitation_not_found' }],
    })
    const out = await afterIdToken('id')
    expect(out.to).toBe('account')
    expect(out.error).toMatch(/not valid/)
  })

  it('closed sign-up, no account: the refusal is the sign-in error', async () => {
    fetchStub({ 'POST /api/v1/account': [403, { error: 'closed', code: 'signup_closed', signup: 'closed' }] })
    await expect(afterIdToken('id')).rejects.toMatchObject({ code: 'signup_closed', signup: 'closed' })
  })

  it('treats no_seat from the exchange as "no organization yet"', async () => {
    fetchStub({ 'POST /api/v1/account': account([{ slug: 'gone' }]), 'POST /auth/token': [403, { code: 'no_seat' }] })
    expect((await afterIdToken('id')).to).toBe('account')
  })
})

describe('helpers', () => {
  it('merges own seats and mapped tenants without duplicates', () => {
    expect(candidates({ tenants: [{ slug: 'a' }], mapped_tenants: ['a', 'ops'] }).map((t) => t.slug)).toEqual(['a', 'ops'])
  })
  it('words the email mismatch', () => {
    expect(joinError({ code: 'invitation_email_mismatch' })).toMatch(/another email/)
  })
  it('words sign-up by its policy', () => {
    expect(joinError({ code: 'signup_closed', signup: 'invite' })).toBe('Sign-up is by invitation. Paste your invitation link or code')
    expect(joinError({ code: 'signup_closed', signup: 'closed' })).toMatch(/closed/)
    expect(byInvitation({ code: 'signup_closed', signup: 'invite' })).toBe(true)
    expect(byInvitation({ code: 'signup_closed', signup: 'closed' })).toBe(false)
    expect(byInvitation({ code: 'signup_closed' })).toBe(false)
  })
})
