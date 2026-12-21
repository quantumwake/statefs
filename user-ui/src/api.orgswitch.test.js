// A request belongs to the organization it started in. The directory answers
// late in these tests, and the person moves in between: the request must not
// run in the new organization, and a late renewal must not move the session.
import { describe, it, expect, beforeEach, vi } from 'vitest'
import { adoptIdTokenExchange, api, session, setIdToken, signOut, onSessionEnd } from './api'

const PATH = '/api/v1/tenant/person-invitations'
const answer = (status, body) => ({ ok: status < 300, status, json: async () => body })
const tokenFor = (tenant, n = '') => answer(200, { token: 'tok-' + tenant + n, tenant, memberships: ['acme', 'lab'], claims: { sub: 'alice', tenant, is_admin: true }, expires_in: 900 })
const expired = () => answer(401, { error: 'token expired', code: 'invalid_credentials' })
const settle = () => new Promise((r) => setTimeout(r, 0))

// directory: every fetch waits until the test answers it. `sent` holds the
// calls in order, each with the token (or the tenant asked for) it carried.
function directory() {
  const sent = []
  global.fetch = vi.fn((url, init = {}) => new Promise((resolve) => {
    const path = String(url).split('?')[0]
    sent.push({
      what: `${init.method || 'GET'} ${path}`,
      token: init.headers?.Authorization || '',
      tenant: path === '/auth/token' ? JSON.parse(init.body).tenant : undefined,
      answer: async (res) => { resolve(res); await settle() },
    })
  }))
  return sent
}

const requests = (sent) => sent.filter((c) => c.what.endsWith(PATH)).map((c) => c.token)

const KINDS = [
  ['GET', () => api.personInvitations()],
  ['POST', () => api.createPersonInvitation({ email: 'ana@example.test' })],
]

describe.each(KINDS)('api: a %s stays in the organization it started in', (_method, call) => {
  let sent, ended, stop
  beforeEach(async () => {
    vi.stubGlobal('localStorage', { setItem: () => {}, getItem: () => null, removeItem: () => {}, clear: () => {}, key: () => null, length: 0 })
    signOut(); sessionStorage.clear()
    sent = directory()
    ended = vi.fn()
    stop?.()
    stop = onSessionEnd(ended)
    const signedIn = api.login('alice', 'demo', 'acme')
    await sent[0].answer(tokenFor('acme'))
    await signedIn
    sent.length = 0
  })

  const last = () => sent[sent.length - 1]
  const start = () => { const p = call().then((v) => ({ value: v }), (e) => ({ error: e })); return p }
  const switchToLab = async () => {
    const p = api.switchTenant('lab')
    await last().answer(tokenFor('lab'))
    await p
  }
  const inLab = () => {
    expect(session.tenant()).toBe('lab')
    expect(sessionStorage.getItem('statefs_token')).toBe('tok-lab')
    expect(ended).not.toHaveBeenCalled()
  }

  it('renews an expired token and sends it again when nothing moved', async () => {
    const p = start()
    await sent[0].answer(expired())
    expect(last()).toMatchObject({ what: 'POST /auth/token', tenant: 'acme' })
    await last().answer(tokenFor('acme', '-2'))
    await last().answer(answer(200, { ok: 1 }))
    expect(await p).toEqual({ value: { ok: 1 } })
    expect(requests(sent)).toEqual(['Bearer tok-acme', 'Bearer tok-acme-2'])
  })

  it('is not sent again after A to B to A, when the 401 comes late', async () => {
    const p = start()
    const first = sent[0]
    await switchToLab()
    const back = api.switchTenant('acme')
    await last().answer(tokenFor('acme', '-back'))
    await back
    const before = sent.length
    await first.answer(expired())
    expect((await p).error.code).toBe('org_changed')
    expect(sent.length).toBe(before)
    expect(sessionStorage.getItem('statefs_token')).toBe('tok-acme-back')
    expect(ended).not.toHaveBeenCalled()
  })

  it('a late renewal does not replace the token after A to B to A', async () => {
    const p = start()
    await sent[0].answer(expired())
    const renewal = last()
    await switchToLab()
    const back = api.switchTenant('acme')
    await last().answer(tokenFor('acme', '-back'))
    await back
    await renewal.answer(tokenFor('acme', '-old'))
    expect((await p).error.code).toBe('org_changed')
    expect(requests(sent)).toEqual(['Bearer tok-acme'])
    expect(sessionStorage.getItem('statefs_token')).toBe('tok-acme-back')
  })

  it('is not sent again as the next person of the same organization', async () => {
    const p = start()
    const first = sent[0]
    signOut()
    const bob = api.login('bob', 'demo', 'acme')
    await last().answer(answer(200, { token: 'tok-bob', tenant: 'acme', memberships: ['acme'], claims: { sub: 'bob', tenant: 'acme' } }))
    await bob
    const before = sent.length
    await first.answer(expired())
    expect((await p).error.code).toBe('org_changed')
    expect(sent.length).toBe(before)
    expect(session.username()).toBe('bob')
    expect(sessionStorage.getItem('statefs_token')).toBe('tok-bob')
    expect(ended).not.toHaveBeenCalled()
  })

  it('two requests that expire together both renew and both run', async () => {
    const both = [start(), start()]
    await sent[0].answer(expired())
    await sent[1].answer(expired())
    const [one, two] = sent.slice(2)
    await one.answer(tokenFor('acme', '-2'))
    await last().answer(answer(200, { ok: 1 }))
    await two.answer(tokenFor('acme', '-3'))
    await last().answer(answer(200, { ok: 2 }))
    expect(await Promise.all(both)).toEqual([{ value: { ok: 1 } }, { value: { ok: 2 } }])
  })

  it('is not sent again when the 401 comes after the switch', async () => {
    const p = start()
    const first = sent[0]
    await switchToLab()
    const before = sent.length
    await first.answer(expired())
    expect(sent.length).toBe(before) // no renewal, no second request
    expect((await p).error.code).toBe('org_changed')
    expect(requests(sent)).toEqual(['Bearer tok-acme'])
    inLab()
  })

  it('is not sent again when the renewal ends after the switch, and the session stays', async () => {
    const p = start()
    await sent[0].answer(expired())
    const renewal = last()
    await switchToLab()
    await renewal.answer(tokenFor('acme', '-2'))
    expect((await p).error.code).toBe('org_changed')
    expect(requests(sent)).toEqual(['Bearer tok-acme'])
    inLab()
  })

  it('a renewal that is refused after the switch does not end the new session', async () => {
    const p = start()
    await sent[0].answer(expired())
    const renewal = last()
    await switchToLab()
    await renewal.answer(expired())
    expect((await p).error.code).toBe('org_changed')
    inLab()
  })

  it('a second 401 that comes after the switch does not end the new session', async () => {
    const p = start()
    await sent[0].answer(expired())
    await last().answer(tokenFor('acme', '-2'))
    const second = last()
    await switchToLab()
    await second.answer(expired())
    expect((await p).error.code).toBe('org_changed')
    inLab()
  })

  it('runs in its own organization when the renewal ends before the switch does', async () => {
    const p = start()
    await sent[0].answer(expired())
    const renewal = last()
    const moving = api.switchTenant('lab')
    const change = last()
    await renewal.answer(tokenFor('acme', '-2'))
    const second = last()
    expect(second.token).toBe('Bearer tok-acme-2')
    await change.answer(tokenFor('lab'))
    await moving
    await second.answer(answer(200, { ok: 1 }))
    expect(await p).toEqual({ value: { ok: 1 } })
    inLab()
  })

  it('carries its own token when the renewal and the switch end at the same moment', async () => {
    const p = start()
    await sent[0].answer(expired())
    const renewal = last()
    const moving = api.switchTenant('lab')
    const change = last()
    await Promise.all([renewal.answer(tokenFor('acme', '-2')), change.answer(tokenFor('lab'))])
    await moving
    expect(requests(sent)).toEqual(['Bearer tok-acme', 'Bearer tok-acme-2'])
    await last().answer(answer(200, { ok: 1 }))
    expect(await p).toEqual({ value: { ok: 1 } })
    inLab()
  })

  it('a renewal that ends after the sign-out does not sign the person in again', async () => {
    const p = start()
    await sent[0].answer(expired())
    signOut()
    await last().answer(tokenFor('acme', '-2'))
    expect((await p).error.code).toBe('org_changed')
    expect(session.active()).toBe(false)
    expect(session.canEnter()).toBe(false)
    expect(sessionStorage.getItem('statefs_token')).toBeFalsy()
    expect(requests(sent)).toEqual(['Bearer tok-acme'])
  })

  it('is not sent again after the person left for the account screen', async () => {
    const p = start()
    api.leaveActing()
    await sent[0].answer(expired())
    expect((await p).error.code).toBe('org_changed')
    expect(sent.length).toBe(1)
    expect(session.canEnter()).toBe(true) // still signed in
  })

  it('does not enter an organization by itself when none is open', async () => {
    api.leaveActing()
    const p = start()
    await sent[0].answer(expired())
    expect((await p).error.code).toBe('org_changed')
    expect(sent.length).toBe(1)
    expect(session.active()).toBe(false)
  })
})

describe('api: the last thing that the person asked for wins', () => {
  let sent
  const caught = (p) => p.then(() => null, (e) => e)
  beforeEach(async () => {
    signOut(); sessionStorage.clear()
    sent = directory()
    const signedIn = api.login('alice', 'demo', 'acme')
    await sent[0].answer(tokenFor('acme'))
    await signedIn
    sent.length = 0
  })

  it.each([['the last answers first', [1, 0]], ['the first answers first', [0, 1]]])('two switches: %s', async (_name, order) => {
    const asked = [caught(api.switchTenant('lab')), caught(api.switchTenant('zed'))]
    for (const i of order) await sent[i].answer(tokenFor(sent[i].tenant))
    expect((await asked[0]).code).toBe('org_changed')
    expect(await asked[1]).toBeNull()
    expect(session.tenant()).toBe('zed')
  })

  it('a switch that ends after the sign-out does not sign the person in again', async () => {
    const moving = caught(api.switchTenant('lab'))
    signOut()
    await sent[0].answer(tokenFor('lab'))
    expect((await moving).code).toBe('org_changed')
    expect(session.active()).toBe(false)
    expect(session.canEnter()).toBe(false)
  })

  it('a switch that ends after the person left for the account screen does not enter', async () => {
    const moving = caught(api.switchTenant('lab'))
    api.leaveActing()
    await sent[0].answer(tokenFor('lab'))
    expect((await moving).code).toBe('org_changed')
    expect(session.active()).toBe(false)
  })

  it('a switch that ends after a sign-in at the provider does not replace it', async () => {
    const moving = caught(api.switchTenant('lab'))
    adoptIdTokenExchange('id', { token: 'tok-sso', tenant: 'zed', memberships: ['zed'], claims: { sub: 'bob', tenant: 'zed' } })
    await sent[0].answer(tokenFor('lab'))
    expect((await moving).code).toBe('org_changed')
    expect(session.username()).toBe('bob')
  })

  it('a renewal is not a thing that the person asked for: it does not stop a switch', async () => {
    const p = api.personInvitations()
    await sent[0].answer(expired())
    const moving = api.switchTenant('lab')
    await sent[1].answer(tokenFor('acme', '-2'))
    await sent[2].answer(tokenFor('lab'))
    await moving
    await sent[3].answer(answer(200, {}))
    await p
    expect(session.tenant()).toBe('lab')
  })

  it('"choose an organization" keeps the credential of the open session', async () => {
    const other = caught(api.signIn({ username: 'bob', password: 'demo' }, ''))
    await sent[0].answer(answer(400, { memberships: ['acme', 'lab'] }))
    expect((await other).memberships).toEqual(['acme', 'lab'])
    const p = api.personInvitations()
    await sent[1].answer(expired())
    expect(JSON.parse(global.fetch.mock.calls.at(-1)[1].body).username).toBe('alice')
    await sent[2].answer(tokenFor('acme', '-2'))
    await sent[3].answer(answer(200, {}))
    await p
  })

  it('an account answer that ends after the sign-out is not kept for the next person', async () => {
    setIdToken('id')
    const reads = [api.account.get(), api.account.ensure()]
    signOut()
    for (const c of [...sent]) await c.answer(answer(200, { email: 'alice@example.test', tenants: [{ slug: 'acme', display_name: 'Acme' }] }))
    await Promise.all(reads)
    expect(session.account()).toBeNull()
    expect(session.displayName()).toBe('')
  })
})
