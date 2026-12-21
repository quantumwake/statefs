// The review findings of the Plugins section (PR #5), one block per
// finding. Each test was written first and failed on the reviewed head.
import { describe, it, expect, vi, beforeEach } from 'vitest'
import * as P from './plugins'
import { normalize, pluginURL, pluginEntries } from './config'
import { ApiError } from '../api'
import { CHAT, HOSTED, RELAY, HOSTED_ID_FIELD } from '../test/pluginFixtures'

const BASE = 'https://p.example.com'
const ENROLL = 'https://dir.example.com/enroll#en_abc'
const TOKEN = 'en_abc'
const secrets = { bot_token: 'xoxb-SECRET-1', app_token: 'xapp-SECRET-2' }
const conv = (over = {}) => ({ namespace: 'ns-1', display_name: 'support', scope: { kind: 'conversation', mode: 'shared' }, ...over })

// fakeApi records each call (name and arguments) in order.
function fakeApi(over = {}) {
  const calls = []
  const rec = (name, fn) => async (...a) => { calls.push([name, ...a]); return fn(...a) }
  const api = {
    members: rec('members', () => ({ members: [] })),
    addMember: rec('addMember', (b) => ({ username: 'acme.' + b.username })),
    enrollToken: rec('enrollToken', () => ({ enroll_url: ENROLL, token: TOKEN })),
    revokeEnrollToken: rec('revokeEnrollToken', (t) => { if (!/^en_\w+$/.test(t)) throw new Error('the directory takes the token, not ' + t); return {} }),
    grants: rec('grants', () => ({ grants: [] })),
    addGrant: rec('addGrant', () => ({})),
    revokeGrant: rec('revokeGrant', () => ({})),
    namespaces: rec('namespaces', () => ({ namespaces: [] })),
    namespaceMeta: rec('namespaceMeta', (id) => ({ namespace: id })),
    trashedNamespaces: rec('trashedNamespaces', () => ({ namespaces: [] })),
    plugin: { call: rec('plugin.call', () => ({ connected: true })) },
  }
  // an override is recorded too (the plugin object is taken as given)
  for (const [k, fn] of Object.entries(over)) api[k] = k === 'plugin' ? fn : rec(k, fn)
  const names = () => calls.map((c) => c[0])
  return { api, calls, names }
}
const desc = (raw) => P.normalizeDescription(raw)

beforeEach(() => { P.clearReturn(); P.clearPending?.() })

describe('A2: the description cannot choose the directory writes', () => {
  it('refuses a member kind other than service or agent, before any call', async () => {
    for (const kind of ['person', 'human', 'admin']) {
      const d = desc({ ...CHAT, member: { ...CHAT.member, kind } })
      const { api, names } = fakeApi()
      const err = await P.runAction(d, 'connect', BASE, secrets, { api, tenant: 'acme', confirmReuse: async () => true }).catch((e) => e)
      expect(err, kind).toBeInstanceOf(P.StepError)
      expect(err.code).toBe('bad_member')
      expect(names()).toEqual([])
    }
  })

  it('accepts an agent member', async () => {
    const d = desc({ ...CHAT, member: { ...CHAT.member, kind: 'agent' } })
    const { api, calls } = fakeApi()
    await P.runAction(d, 'connect', BASE, secrets, { api, tenant: 'acme', confirmReuse: async () => true })
    expect(calls.find((c) => c[0] === 'addMember')[1]).toMatchObject({ kind: 'agent' })
  })

  it('reuses only the derived name or its <slug>. form: the description names list cannot add another', async () => {
    const d = desc({ ...CHAT, member: { ...CHAT.member, names: ['alice', 'ops-bot', 'bridge-{tenant}'] } })
    const { api, calls } = fakeApi({ members: async () => ({ members: [{ username: 'alice', kind: 'service', is_admin: false }, { username: 'ops-bot', kind: 'service', is_admin: false }] }) })
    await P.runAction(d, 'connect', BASE, secrets, { api, tenant: 'acme', confirmReuse: async () => true })
    expect(calls.find((c) => c[0] === 'addMember')[1]).toEqual({ username: 'bridge-acme', kind: 'service', is_admin: false, create_only: true })
    expect(P.memberOf(d, [{ username: 'alice', kind: 'service', is_admin: false }], 'acme')).toBeNull()
    expect(P.memberOf(d, [{ username: 'acme.bridge-acme', kind: 'service', is_admin: false }], 'acme')?.username).toBe('acme.bridge-acme')
  })

  it('refuses to reuse an admin member, or a member of another kind, under the derived name', async () => {
    for (const m of [{ username: 'acme.bridge-acme', kind: 'service', is_admin: true }, { username: 'bridge-acme', kind: 'person', is_admin: false }]) {
      const d = desc(CHAT)
      const { api, names } = fakeApi({ members: async () => ({ members: [m] }) })
      const err = await P.runAction(d, 'connect', BASE, secrets, { api, tenant: 'acme', confirmReuse: async () => true }).catch((e) => e)
      expect(err, JSON.stringify(m)).toBeInstanceOf(P.StepError)
      expect(err.code).toBe('member_refused')
      expect(names()).toEqual(['members'])
      expect(P.memberOf(d, [m], 'acme')).toBeNull()
    }
  })

  it('refuses a template without {tenant}, or with characters a username does not take', async () => {
    for (const t of ['alice', 'bridge-{tenant}/x', '../{tenant}', '']) {
      const d = desc({ ...CHAT, member: { ...CHAT.member, username_template: t } })
      const { api, names } = fakeApi()
      const err = await P.runAction(d, 'connect', BASE, secrets, { api, tenant: 'acme', confirmReuse: async () => true }).catch((e) => e)
      expect(err, t).toBeInstanceOf(P.StepError)
      expect(err.code).toBe('bad_member')
      expect(names()).toEqual([])
    }
  })

  it('caps must be a subset of read and write', async () => {
    const d = desc({ ...CHAT, member: { ...CHAT.member, caps: ['read', 'manage'] } })
    const { api, names } = fakeApi()
    const err = await P.runAction(d, 'connect', BASE, secrets, { api, tenant: 'acme', confirmReuse: async () => true }).catch((e) => e)
    expect(err.code).toBe('bad_member')
    expect(names()).toEqual([])
    const ro = desc({ ...CHAT, member: { ...CHAT.member, caps: ['read'] } })
    const ok = fakeApi()
    await P.runAction(ro, 'connect', BASE, secrets, { api: ok.api, tenant: 'acme' })
    expect(ok.calls.find((c) => c[0] === 'enrollToken')[2]).toEqual(['read'])
  })

  it('always sends create_only, whatever the description says', async () => {
    const d = desc({ ...CHAT, member: { ...CHAT.member, create_only: false } })
    const { api, calls } = fakeApi()
    await P.runAction(d, 'connect', BASE, secrets, { api, tenant: 'acme', confirmReuse: async () => true })
    expect(calls.find((c) => c[0] === 'addMember')[1].create_only).toBe(true)
  })

  it('a link grants only read or write', () => {
    const d = desc({ ...CHAT, link_actions: { add: { ...CHAT.link_actions.add, grant: 'manage' }, remove: { ...CHAT.link_actions.remove, revoke: 'own' } } })
    expect(d.links.add.grant).toBe('')
    expect(d.links.remove.revoke).toBe('')
    expect(desc(CHAT).links.add.grant).toBe('write')
  })

  it('revokes the minted enrollment URL when the plugin call fails (C7)', async () => {
    const { api, calls } = fakeApi()
    api.plugin.call = async () => { throw new ApiError('no', 400, 'token_invalid') }
    await expect(P.runAction(desc(CHAT), 'connect', BASE, secrets, { api, tenant: 'acme', confirmReuse: async () => true })).rejects.toBeTruthy()
    expect(calls.filter((c) => c[0] === 'revokeEnrollToken')).toEqual([['revokeEnrollToken', TOKEN]])
  })

  it('revokes the minted enrollment URL when an install answers an address it will not open (C7)', async () => {
    const { api, calls } = fakeApi({ plugin: { call: async () => ({ authorize_url: 'https://evil.example.com/x' }) } })
    await expect(P.runInstall(desc(HOSTED), BASE, { api, tenant: 'acme', navigate: vi.fn() })).rejects.toBeTruthy()
    expect(calls.filter((c) => c[0] === 'revokeEnrollToken')).toEqual([['revokeEnrollToken', TOKEN]])
    expect(P.heldPending('slack')).toBeNull()
  })

  it('revokes the held enrollment URL when the install comes back cancelled or with an error (C7)', async () => {
    for (const ret of [{ plugin: 'slack', result: 'cancelled' }, { plugin: 'slack', result: 'error', code: 'oauth_failed' }]) {
      P.clearPending()
      const d = desc(HOSTED)
      const { api } = fakeApi({ plugin: { call: async () => ({ authorize_url: 'https://slack.com/oauth/v2/authorize?x=1' }) } })
      await P.runInstall(d, BASE, { api, tenant: 'acme', navigate: vi.fn() })
      expect(P.heldPending('slack')).toMatchObject({ url: BASE })
      const back = fakeApi()
      await P.settleReturn(d, BASE, ret, { api: back.api, tenant: 'acme', readState: async () => ({ connected: false }) })
      expect(back.calls.filter((c) => c[0] === 'revokeEnrollToken'), ret.result).toEqual([['revokeEnrollToken', TOKEN]])
      expect(P.heldPending('slack')).toBeNull()
    }
  })
})

describe('B1: the redirect allowlist is the operator config, not the description', () => {
  it('reads plugins as strings or {url, redirectOrigins}; the default allowlist is https://slack.com', () => {
    expect(pluginEntries(['https://a.example.com', { url: 'https://b.example.com', redirectOrigins: ['https://auth.example.com', 'http://plain.example.com', 'https://u:p@x.example.com'] }])).toEqual([
      { url: 'https://a.example.com', redirectOrigins: ['https://slack.com'] },
      { url: 'https://b.example.com', redirectOrigins: ['https://auth.example.com'] },
    ])
    // the container string: entries by comma, origins after a |
    expect(pluginEntries('https://a.example.com|https://auth.example.com|https://slack.com, https://b.example.com')).toEqual([
      { url: 'https://a.example.com', redirectOrigins: ['https://auth.example.com', 'https://slack.com'] },
      { url: 'https://b.example.com', redirectOrigins: ['https://slack.com'] },
    ])
    expect(normalize({ plugins: ['https://a.example.com'] }).plugins).toEqual([{ url: 'https://a.example.com', redirectOrigins: ['https://slack.com'] }])
  })

  it('a description redirect_origins opens nothing', () => {
    const d = desc({ ...HOSTED, redirect_origins: ['https://evil.example.com'] })
    expect(P.safeRedirect(['https://slack.com'], 'https://evil.example.com/x')).toBe('')
    expect(d.redirectOrigins).toBeUndefined()
  })

  it('keeps the https and no-userinfo checks for a configured origin', () => {
    const allowed = ['https://auth.example.com']
    expect(P.safeRedirect(allowed, 'https://auth.example.com/a?b=1')).toBe('https://auth.example.com/a?b=1')
    expect(P.safeRedirect(allowed, 'http://auth.example.com/a')).toBe('')
    expect(P.safeRedirect(allowed, 'https://u:p@auth.example.com/a')).toBe('')
    expect(P.safeRedirect(allowed, 'https://slack.com/a')).toBe('')
  })

  it('runInstall navigates only to an origin of the entry it was given', async () => {
    const d = desc(HOSTED)
    const { api } = fakeApi({ plugin: { call: async () => ({ authorize_url: 'https://auth.example.com/go' }) } })
    const navigate = vi.fn()
    await P.runInstall(d, BASE, { api, tenant: 'acme', navigate, redirectOrigins: ['https://auth.example.com'] })
    expect(navigate).toHaveBeenCalledWith('https://auth.example.com/go')
  })
})

describe('B3: the finish step, and never "connected" from the address', () => {
  it('parses ?plugin&finish, and the result form', () => {
    expect(P.parseReturn('?plugin=slack&finish=h_1-2.x')).toEqual({ plugin: 'slack', finish: 'h_1-2.x' })
    expect(P.parseReturn('?plugin=slack&finish=<x>')).toBeNull()
    expect(P.parseReturn('?plugin=slack&result=cancelled')).toEqual({ plugin: 'slack', result: 'cancelled' })
    expect(P.parseReturn('?plugin=slack&result=error&code=finish_expired')).toEqual({ plugin: 'slack', result: 'error', code: 'finish_expired' })
  })

  it('reads install.finish and install.help; a finish off the plugin host is dropped', () => {
    const d = desc(HOSTED)
    expect(d.install.finish).toEqual({ method: 'POST', path: '/v1/slack/install/finish', param: 'finish' })
    expect(d.install.help).toBe('Allow statefs in Slack. You come back here when it is done.')
    expect(desc({ ...HOSTED, install: { ...HOSTED.install, finish: { method: 'POST', path: 'https://evil.example.com/f', param: 'finish' } } }).install.finish).toBeNull()
    expect(desc({ ...HOSTED, install: { ...HOSTED.install, finish: { method: 'POST', path: '/f', param: '' } } }).install.finish).toBeNull()
  })

  it('holds a finish for 5 minutes, not longer', () => {
    const now = vi.spyOn(Date, 'now')
    now.mockReturnValue(1_000_000)
    P.captureReturn({ search: '?plugin=slack&finish=h1', pathname: '/', hash: '' }, { replaceState: vi.fn() })
    P.forgetHeldInMemory()
    now.mockReturnValue(1_000_000 + 4 * 60 * 1000)
    expect(P.heldReturn()).toEqual({ plugin: 'slack', finish: 'h1' })
    P.forgetHeldInMemory()
    now.mockReturnValue(1_000_000 + 6 * 60 * 1000)
    expect(P.heldReturn()).toBeNull()
    now.mockRestore()
  })

  it('finish: calls the finish path with {param: handle} and the token, then confirms with the state', async () => {
    const d = desc(HOSTED)
    P.holdPending({ plugin: 'slack', url: BASE, tenant: 'acme', enroll_token: TOKEN })
    const { api, calls } = fakeApi({ plugin: { call: async (...a) => { calls.push(['plugin.call', ...a]); return { connected: true, team_name: 'acme.slack.com' } } } })
    const readState = vi.fn(async () => ({ connected: true, team_name: 'acme.slack.com' }))
    const out = await P.settleReturn(d, BASE, { plugin: 'slack', finish: 'h1' }, { api, tenant: 'acme', readState })
    expect(calls.find((c) => c[0] === 'plugin.call')).toEqual(['plugin.call', BASE, 'POST', '/v1/slack/install/finish', { finish: 'h1' }])
    expect(readState).toHaveBeenCalled()
    expect(out).toMatchObject({ tone: 'ok', connected: true })
    expect(out.text).toMatch(/acme\.slack\.com/)
  })

  it('finish answered, but the state does not say connected: no "connected"', async () => {
    const d = desc(HOSTED)
    P.holdPending({ plugin: 'slack', url: BASE, tenant: 'acme', enroll_token: TOKEN })
    const { api } = fakeApi({ plugin: { call: async () => ({ connected: true, team_name: 'acme.slack.com' }) } })
    const out = await P.settleReturn(d, BASE, { plugin: 'slack', finish: 'h1' }, { api, tenant: 'acme', readState: async () => ({ connected: false }) })
    expect(out.connected).toBe(false)
    expect(out.text).not.toMatch(/connected/i)
  })

  it('finish refused: the description words for the code, and the held enrollment is revoked', async () => {
    const d = desc(HOSTED)
    P.holdPending({ plugin: 'slack', url: BASE, tenant: 'acme', enroll_token: TOKEN })
    const { api, calls } = fakeApi({ plugin: { call: async () => { throw new ApiError('not yours', 403, 'install_not_yours') } } })
    const out = await P.settleReturn(d, BASE, { plugin: 'slack', finish: 'h1' }, { api, tenant: 'acme', readState: async () => ({ connected: false }) })
    expect(out).toMatchObject({ tone: 'bad', connected: false, text: 'This install was started by another admin. Click Add to Slack again.' })
    expect(calls.filter((c) => c[0] === 'revokeEnrollToken')).toEqual([['revokeEnrollToken', TOKEN]])
  })

  it('a ?result=connected (an old plugin) is confirmed by the state, never by the address', async () => {
    const d = desc(HOSTED)
    const { api } = fakeApi()
    const no = await P.settleReturn(d, BASE, { plugin: 'slack', result: 'connected' }, { api, tenant: 'acme', readState: async () => ({ connected: false }) })
    expect(no.connected).toBe(false)
    expect(no.text).not.toMatch(/connected/i)
    const yes = await P.settleReturn(d, BASE, { plugin: 'slack', result: 'connected' }, { api, tenant: 'acme', readState: async () => ({ connected: true, team_name: 'w' }) })
    expect(yes.connected).toBe(true)
  })

  it('the pending install chooses between two plugins of one name (C8)', () => {
    P.holdPending({ plugin: 'slack', url: 'https://two.example.com', tenant: 'acme', enroll_token: TOKEN })
    const entries = [{ url: 'https://one.example.com', name: 'slack' }, { url: 'https://two.example.com', name: 'slack' }]
    expect(P.returnTarget(entries, { plugin: 'slack', finish: 'h' })).toBe('https://two.example.com')
    P.clearPending()
    expect(P.returnTarget(entries, { plugin: 'slack', finish: 'h' })).toBe('https://one.example.com')
    expect(P.returnTarget(entries, { plugin: 'other', finish: 'h' })).toBe('')
  })
})

describe('B4: channels by id', () => {
  const d = desc(CHAT)

  it('sends the display name AND the id, and grants by id', async () => {
    const { api, calls } = fakeApi()
    await P.addLink(d, BASE, { conversation: 'ns-1', channel: 'C1' }, conv(), 'acme.bridge-acme', { api, tenant: 'acme', confirmReuse: async () => true })
    expect(calls.find((c) => c[0] === 'addGrant')).toEqual(['addGrant', 'acme.bridge-acme', 'ns-1', 'write'])
    expect(calls.find((c) => c[0] === 'plugin.call')[4]).toEqual({ conversation: 'support', conversation_id: 'ns-1', channel: 'C1' })
  })

  it('fills a statefs_channel_id field with the picked channel id; it is not a picker and not in the label', async () => {
    const h = desc(HOSTED_ID_FIELD)
    expect(P.pickerFields(h).map((f) => f.name)).toEqual(['conversation', 'channel'])
    expect(P.linkLabel(h, { conversation: 'support', conversation_id: 'ns-1', channel: 'C1', channel_name: '#help' })).toBe('support → #help')
    const { api, calls } = fakeApi()
    await P.addLink(h, BASE, { conversation: 'ns-1', channel: 'C1' }, conv(), 'acme.slack-bridge-acme', { api, tenant: 'acme', confirmReuse: async () => true })
    expect(calls.find((c) => c[0] === 'plugin.call')[4]).toEqual({ conversation: 'support', conversation_id: 'ns-1', channel: 'C1' })
  })

  it('stops with a plain error when the channel is not found', async () => {
    const { api, names } = fakeApi()
    const err = await P.addLink(d, BASE, { conversation: 'ns-404', channel: 'C1' }, null, 'acme.bridge-acme', { api, tenant: 'acme', confirmReuse: async () => true }).catch((e) => e)
    expect(err).toBeInstanceOf(P.StepError)
    expect(err.message).toMatch(/channel was not found/)
    expect(names()).toEqual([])
  })

  it('searches the channels on the server, a page at a time', async () => {
    const { api, calls } = fakeApi({ namespaces: async (...a) => { calls.push(['namespaces', ...a]); return { namespaces: [conv(), conv({ namespace: 'ns-2', display_name: 'data', scope: { kind: 'data' } })] } } })
    const page = await P.findChannels(api, 'sup', 50)
    expect(calls.find((c) => c[0] === 'namespaces')).toEqual(['namespaces', 'sup', 50, 50])
    expect(page.channels.map((c) => c.namespace)).toEqual(['ns-1'])
    expect(page.more).toBe(false)
  })
})

describe('B5: grants', () => {
  const d = desc(CHAT)
  const picked = { conversation: 'ns-1', channel: 'C1' }

  it('rolls the grant back when the link call fails', async () => {
    const { api, names } = fakeApi()
    api.plugin.call = async () => { throw new ApiError('taken', 409, 'channel_taken') }
    await expect(P.addLink(d, BASE, picked, conv(), 'acme.bridge-acme', { api, tenant: 'acme', confirmReuse: async () => true })).rejects.toBeTruthy()
    expect(names()).toEqual(['grants', 'addGrant', 'revokeGrant'])
  })

  it('never raises a read grant it did not make (N4): it stops, and calls nothing', async () => {
    const { api, names } = fakeApi({ grants: async () => ({ grants: [{ username: 'acme.bridge-acme', namespace: 'ns-1', access: 'read' }] }) })
    const err = await P.addLink(d, BASE, picked, conv(), 'acme.bridge-acme', { api, tenant: 'acme' }).catch((e) => e)
    expect(err).toBeInstanceOf(P.StepError)
    expect(err.code).toBe('grant_conflict')
    expect(names()).toEqual(['grants'])
  })

  it('does not grant again, or roll back, a write grant that was there before', async () => {
    const { api, names } = fakeApi({ grants: async () => ({ grants: [{ username: 'acme.bridge-acme', namespace: 'ns-1', access: 'write' }] }) })
    api.plugin.call = async () => { throw new ApiError('taken', 409, 'channel_taken') }
    await expect(P.addLink(d, BASE, picked, conv(), 'acme.bridge-acme', { api, tenant: 'acme', confirmReuse: async () => true })).rejects.toBeTruthy()
    expect(names()).toEqual(['grants'])
  })

  it('Stop showing revokes only when no other link of the plugin uses the channel', async () => {
    const links = [{ conversation: 'support', conversation_id: 'ns-1', channel: 'C1' }, { conversation: 'support', conversation_id: 'ns-1', channel: 'C2' }]
    const { api, names } = fakeApi({ grants: async () => ({ grants: [{ username: 'acme.bridge-acme', namespace: 'ns-1', access: 'write' }] }) })
    await P.removeLink(d, BASE, links[0], 'acme.bridge-acme', links, { api, tenant: 'acme', confirmReuse: async () => true })
    expect(names()).toEqual(['plugin.call'])
  })

  it('Stop showing revokes only a grant home made (the access it granted), after reading it', async () => {
    const links = [{ conversation: 'support', conversation_id: 'ns-1', channel: 'C1' }]
    const own = fakeApi({ grants: async () => ({ grants: [{ username: 'acme.bridge-acme', namespace: 'ns-1', access: 'write' }] }) })
    await P.removeLink(d, BASE, links[0], 'acme.bridge-acme', links, { api: own.api, tenant: 'acme' })
    expect(own.names()).toEqual(['plugin.call', 'grants', 'revokeGrant'])
    const other = fakeApi({ grants: async () => ({ grants: [{ username: 'acme.bridge-acme', namespace: 'ns-1', access: 'read' }] }) })
    await P.removeLink(d, BASE, links[0], 'acme.bridge-acme', links, { api: other.api, tenant: 'acme' })
    expect(other.names()).toEqual(['plugin.call', 'grants', 'namespaceMeta']) // no grant of home: is the channel in the trash?
    const none = fakeApi()
    await P.removeLink(d, BASE, links[0], 'acme.bridge-acme', links, { api: none.api, tenant: 'acme' })
    expect(none.names()).toEqual(['plugin.call', 'grants', 'namespaceMeta'])
  })

  it('Disconnect revokes the member grants for the plugin links; disconnect.revoke: false keeps them', async () => {
    const links = [{ conversation: 'support', conversation_id: 'ns-1', channel: 'C1' }, { conversation: 'support', conversation_id: 'ns-1', channel: 'C2' }, { conversation: 'ops', conversation_id: 'ns-2', channel: 'C3' }]
    const g = { grants: [{ username: 'acme.bridge-acme', namespace: 'ns-1', access: 'write' }, { username: 'acme.bridge-acme', namespace: 'ns-2', access: 'write' }] }
    const { api, calls } = fakeApi({ grants: async (ns, user) => ({ grants: g.grants.filter((x) => x.namespace === ns && x.username === user) }) })
    await P.disconnect(d, BASE, links, 'acme.bridge-acme', { api, tenant: 'acme', confirmReuse: async () => true })
    expect(calls[0]).toEqual(['plugin.call', BASE, 'DELETE', '/v1/chat'])
    expect(calls.filter((c) => c[0] === 'revokeGrant')).toEqual([['revokeGrant', 'acme.bridge-acme', 'ns-1'], ['revokeGrant', 'acme.bridge-acme', 'ns-2']])
    const keep = desc({ ...CHAT, disconnect: { ...CHAT.disconnect, revoke: false } })
    const k = fakeApi({ grants: async () => g })
    await P.disconnect(keep, BASE, links, 'acme.bridge-acme', { api: k.api, tenant: 'acme' })
    expect(k.names()).toEqual(['plugin.call'])
  })
})

describe('B6: plugin URLs', () => {
  it('https only, except http on localhost and 127.0.0.1; no userinfo, query or fragment', () => {
    expect(pluginURL('https://gw.example.com/')).toBe('https://gw.example.com')
    expect(pluginURL('https://gw.example.com/base/')).toBe('https://gw.example.com/base')
    expect(pluginURL('http://localhost:9151')).toBe('http://localhost:9151')
    expect(pluginURL('http://127.0.0.1:9151')).toBe('http://127.0.0.1:9151')
    for (const bad of ['http://gw.example.com', 'http://localhost.evil.example.com', 'https://u:p@gw.example.com', 'https://gw.example.com/?a=1', 'https://gw.example.com/#x', 'https://gw.example.com?', 'ftp://gw.example.com', 'javascript:alert(1)', 'gw.example.com']) {
      expect(pluginURL(bad), bad).toBe('')
    }
  })
})

describe('C1: an empty optional field does not end the checks', () => {
  it('checks the fields after it', () => {
    const fields = [{ name: 'a', label: 'A', required: false, pattern: '', help: '' }, { name: 'b', label: 'B', required: true, pattern: '^x', help: '' }]
    expect(P.invalidField(fields, { b: 'nope' })).toMatch(/B does not look right/)
    expect(P.invalidField(fields, {})).toMatch(/B is required/)
  })
})

describe('C2: plugin patterns are safe', () => {
  const f = (pattern) => [{ name: 'v', label: 'V', required: true, pattern, help: '' }]
  it('a backtracking pattern runs in no time', () => {
    const t = performance.now()
    P.invalidField(f('^(a+)+$'), { v: 'a'.repeat(25) + '!' })
    P.invalidField(f('(x+x+)+y'), { v: 'x'.repeat(22) })
    expect(performance.now() - t).toBeLessThan(100)
  })
  it('supports a prefix and a suffix', () => {
    expect(P.invalidField(f('^xoxb-'), { v: 'xoxb-1' })).toBe('')
    expect(P.invalidField(f('^xoxb-'), { v: 'xapp-1' })).toMatch(/does not look right/)
    expect(P.invalidField(f('\\.json$'), { v: 'a.json' })).toBe('')
    expect(P.invalidField(f('\\.json$'), { v: 'ajson' })).toMatch(/does not look right/)
    expect(P.invalidField(f('^https://'), { v: 'https://x' })).toBe('')
  })
  it('caps the pattern at 200 characters and the input at 512', () => {
    expect(P.invalidField(f('^' + 'a'.repeat(250)), { v: 'b' })).toBe('')
    expect(P.invalidField(f('^x'), { v: 'x'.repeat(513) })).toMatch(/too long/)
  })
})

describe('C3: input keys never reach the prototype', () => {
  const d = desc(CHAT)
  it('fill, states, reasons, errors', () => {
    expect(P.fill('{constructor}{toString}', {})).toBe('{constructor}{toString}')
    expect(P.stateWord(d, 'constructor')).toMatchObject({ label: 'Constructor', tone: 'info', text: '' })
    expect(P.stateWord(d, '__proto__')).toMatchObject({ label: 'Proto', tone: 'info', text: '' })
    expect(P.reasonText(d, 'toString')).toBe('ToString')
    expect(P.errorWords(d, { code: 'constructor', message: 'plain' })).toBe('plain')
    expect(P.errorWords(d, { code: 'hasOwnProperty', message: 'plain' })).toBe('plain')
  })
  it('a description with __proto__ keys adds nothing', () => {
    const raw = JSON.parse('{"name":"x","states":{"__proto__":{"label":"P"}},"errors":{"__proto__":"E"},"link_actions":{"__proto__":{"path":"/x"}}}')
    const x = desc(raw)
    expect(Object.getPrototypeOf(x.states)).toBeNull()
    expect(Object.getPrototypeOf(x.errors)).toBeNull()
    expect(Object.getPrototypeOf(x.links)).toBeNull()
    expect(P.errorWords(x, { code: 'toString', message: 'm' })).toBe('m')
  })
})

describe('C5: paths', () => {
  it('safePath refuses .. segments and encoded forms', () => {
    for (const bad of ['/v1/../admin', '/v1/..', '/..', '/v1/%2e%2e/x', '/v1/%2E%2e/x', '/v1/.%2e/x', '/v1/a%2fb', '/v1/a%5Cb', '/v1\\x', '/v1/./x']) {
      expect(P.safePath(bad), bad).toBe('')
    }
    expect(P.safePath('/v1/chat/links/{conversation}')).toBe('/v1/chat/links/{conversation}')
  })
  it('a filled path with a .. value is refused before any call', async () => {
    const d = desc(CHAT)
    const { api, names } = fakeApi()
    const err = await P.removeLink(d, BASE, { conversation: '..' }, 'm', [], { api, tenant: 'acme', confirmReuse: async () => true }).catch((e) => e)
    expect(err).toBeInstanceOf(P.StepError)
    expect(names()).toEqual([])
  })
})

describe('C8: an install and a top-level connect with no advanced', () => {
  it('keeps both', () => {
    const d = desc({ ...CHAT, install: HOSTED.install })
    expect(d.install).toBeTruthy()
    expect(d.connect.path).toBe('/v1/chat/connect')
    expect(d.advanced).toBeNull()
    expect(desc(RELAY).install).toBeNull()
  })
})

// The re-check of c35034e: N1-N4, written first.
describe('N1: the member name is the plugin\'s own', () => {
  const agentTemplate = { ...CHAT, name: 'ci', member: { ...CHAT.member, username_template: '{tenant}.ci-agent', kind: 'agent' } }

  it('refuses a template that does not start with the description name (no adopting acme.ci-agent)', async () => {
    const { api, names } = fakeApi({ members: async () => ({ members: [{ username: 'acme.ci-agent', kind: 'agent', is_admin: false }] }) })
    const err = await P.runAction(desc(agentTemplate), 'connect', BASE, secrets, { api, tenant: 'acme', confirmReuse: async () => true }).catch((e) => e)
    expect(err).toBeInstanceOf(P.StepError)
    expect(err.code).toBe('bad_member')
    expect(names()).toEqual([])
    expect(P.memberOf(desc(agentTemplate), [{ username: 'acme.ci-agent', kind: 'agent', is_admin: false }], 'acme')).toBeNull()
  })

  it('takes <name>[-word...]-{tenant}: slack-bridge-{tenant} for the plugin slack', () => {
    expect(P.memberRules(desc(HOSTED), 'acme').names).toEqual(['slack-bridge-acme', 'acme.slack-bridge-acme'])
    expect(P.memberRules(desc({ ...HOSTED, member: { ...HOSTED.member, username_template: 'slack-{tenant}' } }), 'acme').wanted).toBe('slack-acme')
    for (const t of ['bridge-{tenant}', 'slackbridge-{tenant}', 'slack-bridge', 'slack-{tenant}-x', 'slack-{tenant}.x', '{tenant}-slack', 'slack--{tenant}', 'slack-Bridge-{tenant}']) {
      expect(() => P.memberRules(desc({ ...HOSTED, member: { ...HOSTED.member, username_template: t } }), 'acme'), t).toThrow(P.StepError)
    }
  })

  it('cleans the description name to [a-z0-9-], at most 30 characters', () => {
    expect(P.memberPrefix('Slack Gateway!')).toBe('slack-gateway')
    expect(P.memberPrefix('a'.repeat(40))).toBe('a'.repeat(30))
    const d = desc({ ...HOSTED, name: 'Slack', member: { ...HOSTED.member, username_template: 'slack-bridge-{tenant}' } })
    expect(P.memberRules(d, 'acme').wanted).toBe('slack-bridge-acme')
  })

  it('asks before it reuses an existing member; a no stops before the enrollment', async () => {
    const seated = { members: async () => ({ members: [{ username: 'acme.slack-bridge-acme', kind: 'service', is_admin: false }] }) }
    const asked = []
    const no = fakeApi(seated)
    const err = await P.runInstall(desc(HOSTED), BASE, { api: no.api, tenant: 'acme', navigate: vi.fn(), confirmReuse: async (n) => { asked.push(n); return false } }).catch((e) => e)
    expect(asked).toEqual(['acme.slack-bridge-acme'])
    expect(err).toBeInstanceOf(P.StepError)
    expect(err.code).toBe('cancelled')
    expect(no.names()).toEqual(['members'])
    const none = fakeApi(seated)
    const err2 = await P.runInstall(desc(HOSTED), BASE, { api: none.api, tenant: 'acme', navigate: vi.fn() }).catch((e) => e)
    expect(err2.code).toBe('cancelled')
    expect(none.names()).toEqual(['members'])
  })

  it('does not ask for the member this flow just added', async () => {
    const confirmReuse = vi.fn(async () => true)
    const { api } = fakeApi({ plugin: { call: async () => ({ authorize_url: 'https://slack.com/oauth' }) } })
    await P.runInstall(desc(HOSTED), BASE, { api, tenant: 'acme', navigate: vi.fn(), confirmReuse })
    expect(confirmReuse).not.toHaveBeenCalled()
  })
})

describe('N2: the revoke sends the token, not the URL', () => {
  it('uses the token of the enroll answer', async () => {
    const { api, calls } = fakeApi()
    api.plugin.call = async () => { throw new ApiError('no', 400, 'token_invalid') }
    await P.runAction(desc(CHAT), 'connect', BASE, secrets, { api, tenant: 'acme' }).catch(() => {})
    expect(calls.filter((c) => c[0] === 'revokeEnrollToken')).toEqual([['revokeEnrollToken', 'en_abc']])
  })
  it('takes the token from the URL fragment when the answer has none', async () => {
    const { api, calls } = fakeApi({ enrollToken: async () => ({ enroll_url: 'https://dir.example.com/enroll#en_frag' }) })
    api.plugin.call = async () => { throw new ApiError('no', 400, 'token_invalid') }
    await P.runAction(desc(CHAT), 'connect', BASE, secrets, { api, tenant: 'acme' }).catch(() => {})
    expect(calls.filter((c) => c[0] === 'revokeEnrollToken')).toEqual([['revokeEnrollToken', 'en_frag']])
  })
  it('the pending install holds the token, never the URL', async () => {
    const { api } = fakeApi({ plugin: { call: async () => ({ authorize_url: 'https://slack.com/oauth' }) } })
    await P.runInstall(desc(HOSTED), BASE, { api, tenant: 'acme', navigate: vi.fn() })
    expect(P.heldPending('slack')).toEqual({ plugin: 'slack', url: BASE, tenant: 'acme', enroll_token: 'en_abc' })
    expect(JSON.stringify(sessionStorage)).not.toMatch(/dir\.example\.com/)
  })
})

describe('N3: finish only for an install started here', () => {
  const d = desc(HOSTED)
  const readState = async () => ({ connected: true })
  const notHere = async (setup) => {
    P.clearPending()
    setup()
    const { api, names } = fakeApi()
    const out = await P.settleReturn(d, BASE, { plugin: 'slack', finish: 'forged' }, { api, tenant: 'acme', readState })
    expect(out).toMatchObject({ tone: 'bad', connected: false, text: 'This install was not started here.' })
    expect(names()).not.toContain('plugin.call')
  }
  it('a forged ?finish with no pending install', () => notHere(() => {}))
  it('a pending install of another organization', () => notHere(() => P.holdPending({ plugin: 'slack', url: BASE, tenant: 'lab', enroll_token: TOKEN })))
  it('a pending install of another plugin URL', () => notHere(() => P.holdPending({ plugin: 'slack', url: 'https://other.example.com', tenant: 'acme', enroll_token: TOKEN })))
  it('an expired pending install, which is removed (N4)', async () => {
    const now = vi.spyOn(Date, 'now').mockReturnValue(1_000_000)
    P.holdPending({ plugin: 'slack', url: BASE, tenant: 'acme', enroll_token: TOKEN })
    now.mockReturnValue(1_000_000 + 16 * 60 * 1000)
    expect(P.heldPending('slack')).toBeNull()
    expect(sessionStorage.getItem('statefs.console.plugin-pending')).toBeNull()
    now.mockRestore()
  })
  it('clearHandoff drops the pending install and the held return', () => {
    P.holdPending({ plugin: 'slack', url: BASE, tenant: 'acme', enroll_token: TOKEN })
    P.captureReturn({ search: '?plugin=slack&finish=h', pathname: '/', hash: '' }, { replaceState: vi.fn() })
    P.clearHandoff()
    expect(P.heldPending('slack')).toBeNull()
    expect(P.heldReturn()).toBeNull()
  })
})

describe('N4', () => {
  it('Disconnect keeps revoking after a failure, and reports every failure', async () => {
    const d = desc(CHAT)
    const links = [{ conversation: 'a', conversation_id: 'ns-1', channel: 'C1' }, { conversation: 'b', conversation_id: 'ns-2', channel: 'C2' }, { conversation: 'c', conversation_id: 'ns-3', channel: 'C3' }]
    const { api, calls } = fakeApi({
      grants: async (ns, user) => ({ grants: [{ username: user, namespace: ns, access: 'write' }] }),
      revokeGrant: async (user, ns) => { if (ns !== 'ns-2') throw new ApiError('boom', 500, 'internal') },
    })
    const err = await P.disconnect(d, BASE, links, 'acme.bridge-acme', { api, tenant: 'acme' }).catch((e) => e)
    expect(calls.filter((c) => c[0] === 'revokeGrant').map((c) => c[2])).toEqual(['ns-1', 'ns-2', 'ns-3'])
    expect(err).toBeInstanceOf(P.StepError)
    expect(err.message).toMatch(/a/)
    expect(err.message).toMatch(/c/)
    expect(err.message).toMatch(/2 channels/)
  })

  it('redirectOrigins: [] or only bad origins allow none; only an absent key means the default', () => {
    expect(pluginEntries([{ url: 'https://a.example.com', redirectOrigins: [] }])[0].redirectOrigins).toEqual([])
    expect(pluginEntries([{ url: 'https://a.example.com', redirectOrigins: ['http://x.example.com'] }])[0].redirectOrigins).toEqual([])
    expect(pluginEntries([{ url: 'https://a.example.com' }])[0].redirectOrigins).toEqual(['https://slack.com'])
    expect(pluginEntries('https://a.example.com|')[0].redirectOrigins).toEqual([])
    expect(pluginEntries('https://a.example.com')[0].redirectOrigins).toEqual(['https://slack.com'])
  })
})

describe('only a channel ID takes a grant back', () => {
  const d = desc(CHAT)
  const M = 'acme.bridge-acme'
  const NAMES = { 'ns-1': 'support-old', 'ns-2': 'support', 'ns-9': 'ops' }
  const own = (namespace, over = {}) => ({ username: M, namespace, access: 'write', source: 'direct', ...over })
  const world = (grants, over = {}) => fakeApi({
    grants: async (ns) => ({ grants: grants.filter((g) => !ns || g.namespace === ns) }), // not narrowed by user: home checks it too
    namespaceMeta: async (id) => { if (!NAMES[id]) throw new ApiError('no', 404, 'not_found'); return { namespace: id, display_name: NAMES[id] } },
    ...over,
  })
  const bare = (name, channel = 'C1') => ({ conversation: name, channel })
  const withId = (name, id, channel = 'C1') => ({ conversation: name, conversation_id: id, channel })
  const remove = (w, links, deps = {}, dd = d) => P.removeLink(dd, BASE, links[0], M, links, { api: w.api, tenant: 'acme', ...deps }).then(() => '', (e) => { expect(e).toBeInstanceOf(P.StepError); expect(e.code).toBe('access_left'); return e.message })
  const leave = (w, links, deps = {}) => P.disconnect(d, BASE, links, M, { api: w.api, tenant: 'acme', ...deps }).then(() => '', (e) => { expect(e.code).toBe('access_left'); return e.message })
  const revoked = (w) => w.calls.filter((c) => c[0] === 'revokeGrant').map((c) => c[2])

  it('F1: the channel was renamed and a new one has the name: nothing is taken back, and the real access is shown', async () => {
    const w = world([own('ns-1'), own('ns-2')])
    const said = await remove(w, [bare('support')])
    expect(revoked(w)).toEqual([])
    // the one with the name of the link leads; both are there with their ids
    expect(said).toBe('The link is removed, but check the access in Grants. The plugin gave no channel ID for “support”, so nothing was taken back for it. acme.bridge-acme still has write access to: support (ns-2), support-old (ns-1).')
  })

  it('never searches by name, also when only one channel could match', async () => {
    const w = world([own('ns-2')])
    await remove(w, [bare('support')])
    expect(w.names()).not.toContain('namespaces')
    expect(revoked(w)).toEqual([])
  })

  it('a channel ID in a statefs_channel_id field counts the same (M18)', async () => {
    const h = desc(HOSTED_ID_FIELD)
    const w = world([own('ns-2')])
    expect(await remove(w, [{ conversation: 'support', conversation_id: 'ns-2', channel: 'C1' }], {}, h)).toBe('')
    expect(revoked(w)).toEqual(['ns-2'])
    const named = desc(JSON.parse(JSON.stringify(HOSTED_ID_FIELD).replaceAll('conversation_id', 'room_ns')))
    const v = world([own('ns-2')])
    expect(await remove(v, [{ conversation: 'support', room_ns: 'ns-2', channel: 'C1' }], {}, named)).toBe('')
    expect(revoked(v)).toEqual(['ns-2'])
  })

  it('says nothing when nothing can be left: no grant, another access, a team row, another member (M22)', async () => {
    for (const g of [[], [own('ns-1', { access: 'read' })], [own('ns-1', { source: 'reviewers' })], [own('ns-1', { username: 'someone' })]]) {
      expect(await remove(world(g), [bare('support')])).toBe('')
      expect(await leave(world(g), [bare('support')])).toBe('') // M14
    }
  })

  it('F7: the access another live link needs is no news', async () => {
    const w = world([own('ns-9')])
    expect(await remove(w, [bare('gone'), withId('ops', 'ns-9', 'C2')])).toBe('')
  })

  it('a link with the same labels but with an ID is another link: its access is no news either', async () => {
    expect(await remove(world([own('ns-2')]), [bare('support'), withId('support', 'ns-2')])).toBe('')
  })

  it('a link that stays and has no ID is named as a possible user', async () => {
    const said = await remove(world([own('ns-1')]), [bare('support'), bare('support', 'C2')])
    expect(said).toMatch(/still has write access to: support-old \(ns-1\)\. Another link without a channel ID may still need one of them\./)
  })

  it('F6: a link with an ID beside a same-named link without one: the access stays, and it is said', async () => {
    const w = world([own('ns-2')])
    expect(await remove(w, [withId('support', 'ns-2'), bare('support', 'C2')])).toBe('The link is removed, but check the access in Grants. Another link has no channel ID and may need the access to support (ns-2), so it stays.')
    expect(revoked(w)).toEqual([])
    expect(await remove(world([]), [withId('support', 'ns-2'), bare('support', 'C2')])).toBe('')
  })

  it('two channels of one name, both with IDs: removing one takes back its grant only', async () => {
    const w = world([own('ns-1'), own('ns-2')])
    expect(await remove(w, [withId('support', 'ns-1'), withId('support', 'ns-2', 'C1')])).toBe('')
    expect(revoked(w)).toEqual(['ns-1'])
  })

  it('the same link in a newer answer is not another link', async () => {
    const w = world([own('ns-2')])
    const item = withId('support', 'ns-2')
    await P.removeLink(d, BASE, item, M, [{ ...item }], { api: w.api, tenant: 'acme' })
    expect(revoked(w)).toEqual(['ns-2'])
  })

  it('F8: shows ten channels, then how many more; a channel it cannot read shows its ID', async () => {
    const said = await remove(world(Array.from({ length: 40 }, (_, i) => own('x-' + i))), [bare('support')])
    expect(said).toMatch(/access to: x-0, x-1, .*x-9 and 30 more\./)
    expect(said.length).toBeLessThan(400)
  })

  it('says so when the grants cannot be read, and when the take-back fails; the link is gone in both', async () => {
    const down = world([], { grants: async () => { throw new ApiError('down', 503, 'x') } })
    expect(await remove(down, [bare('support')])).toMatch(/grants of acme\.bridge-acme could not be read, so it may still have write access/)
    expect(await remove(down, [withId('support', 'ns-2')])).toMatch(/access on 1 channel could not be taken back: support \(ns-2\)\./) // N5: the ID too
  })

  it('F9: a sign-in that sees only a part of the grants says so, with an ID and without', async () => {
    const part = { seesAllGrants: false }
    expect(await remove(world([]), [bare('support')], part)).toMatch(/shows only a part of the grants/)
    expect(await remove(world([]), [withId('support', 'ns-2')], part)).toMatch(/shows only a part of the grants/)
    expect(await remove(world([own('ns-2')]), [withId('support', 'ns-2')], part)).toBe('') // seen, and taken back
    expect(await remove(world([]), [withId('support', 'ns-2')])).toBe('')
  })

  it('F10: disconnect takes back by ID, reads the grants once for all the rest, and names it all in one message', async () => {
    const w = world([own('ns-9'), own('ns-1')])
    const links = [withId('ops', 'ns-9', 'C0'), ...Array.from({ length: 20 }, (_, i) => bare(i % 2 ? 'support' : 'sales', 'C' + i))]
    expect(await leave(w, links)).toBe('Disconnected, but check the access in Grants. The plugin gave no channel ID for “sales”, “support”, so nothing was taken back for it. acme.bridge-acme still has write access to: support-old (ns-1).')
    expect(revoked(w)).toEqual(['ns-9'])
    expect(w.calls.filter((c) => c[0] === 'grants' && !c[1])).toHaveLength(1)
  })

  describe('a channel in the trash (N1): the directory hides its grants, and a restore brings them back', () => {
    const TRASH = { namespace: 'ns-1', display_name: 'support', deleted_at: '2026-12-19T00:00:00Z' }
    const deleted = (over = {}) => world([], { namespaceMeta: async () => TRASH, trashedNamespaces: async () => ({ namespaces: [TRASH, { ...TRASH, namespace: 'ns-8', display_name: 'other' }, { namespace: 'ns-2', display_name: 'support' }] }), ...over })
    const words = 'In the trash: support (ns-1). If it is restored, acme.bridge-acme can have access there again: check it in Grants then.'

    it('a link with the ID, at remove and at disconnect', async () => {
      const w = deleted()
      expect(await remove(w, [withId('support', 'ns-1')])).toBe('The link is removed, but check the access in Grants. ' + words)
      expect(revoked(w)).toEqual([])
      expect(w.names()).not.toContain('trashedNamespaces') // the ID is asked for itself
      expect(await leave(deleted(), [withId('support', 'ns-1')])).toBe('Disconnected, but check the access in Grants. ' + words)
    })

    it('a link without one: a deleted channel with its name is shown, another is not', async () => {
      const said = await remove(deleted(), [bare('support')])
      expect(said).toContain(words)
      expect(said).not.toContain('ns-8')
      expect(said).not.toContain('ns-2') // no deleted_at: live
    })

    it('also beside a link that goes on without an ID', async () => {
      expect(await remove(deleted(), [withId('support', 'ns-1'), bare('ops', 'C2')])).toContain(words)
    })

    it('a live channel and one that is gone for good are no news; an answer that fails is', async () => {
      expect(await remove(world([]), [withId('support', 'ns-2')])).toBe('')
      expect(await remove(world([]), [withId('support', 'ns-404')])).toBe('') // 404
      const down = { namespaceMeta: async () => { throw new ApiError('down', 503, 'x') }, trashedNamespaces: async () => { throw new ApiError('down', 503, 'x') } }
      expect(await remove(world([], down), [withId('support', 'ns-2')])).toMatch(/Home could not check for channels in the trash/)
      expect(await remove(world([], down), [bare('support')])).toMatch(/Home could not check for channels in the trash/)
    })
  })

  it('N2: a link that goes on without an ID, under another name, stops the take-back too', async () => {
    const w = world([own('ns-1')])
    expect(await remove(w, [withId('support', 'ns-1'), bare('support-old', 'C2')])).toBe('The link is removed, but check the access in Grants. Another link has no channel ID and may need the access to support-old (ns-1), so it stays.')
    expect(revoked(w)).toEqual([])
  })

  it('N4: a grant that somebody took back a moment before is gone, not a failure', async () => {
    const gone = world([own('ns-2')], { revokeGrant: async () => { throw new ApiError('unknown grant', 404, 'not_found') } })
    expect(await remove(gone, [withId('support', 'ns-2')])).toBe('')
  })

  it('N6: the channel with the name of the link leads, also as number 56 of 60', async () => {
    const w = world(Array.from({ length: 60 }, (_, i) => own('x-' + i)), { namespaceMeta: async (id) => ({ namespace: id, display_name: id === 'x-55' ? 'support' : '' }) })
    expect(await remove(w, [bare('support')])).toMatch(/access to: support \(x-55\), x-0, .* and 50 more\./)
  })

  it('N7: says it when the member of the plugin is not found; a plugin without a member has nothing to say', async () => {
    const { api, names } = fakeApi()
    const go = (dd, links) => P.removeLink(dd, BASE, links[0], '', links, { api, tenant: 'acme' }).then(() => '', (e) => e.message)
    expect(await go(d, [withId('support', 'ns-2')])).toBe('The link is removed, but check the access in Grants. The member of this plugin was not found, so its access was not checked.')
    expect(await go(desc({ ...CHAT, member: undefined }), [withId('support', 'ns-2')])).toBe('')
    const off = (links) => P.disconnect(d, BASE, links, '', { api, tenant: 'acme' }).then(() => '', (e) => e.message)
    expect(await off([withId('support', 'ns-2')])).toMatch(/^Disconnected, .*was not found, so its access was not checked/)
    expect(await off([])).toBe('')
    expect(names()).not.toContain('grants')
  })

  it('N8: a partial check without an ID says first that nothing was taken back', async () => {
    expect(await remove(world([]), [bare('support')], { seesAllGrants: false })).toBe('The link is removed, but check the access in Grants. The plugin gave no channel ID for “support”, so nothing was taken back for it. Your sign-in shows only a part of the grants (it has no “manage” right), so there may be more.')
  })

  describe('N3: another tab changed the links since this page read them', () => {
    const now = (links) => ({ readLinks: vi.fn(async () => links) })

    it('remove: a second link on the channel, made in another tab, keeps its access; the links are read after the unlink', async () => {
      const w = world([own('ns-2')])
      const order = []
      w.api.plugin = { call: async () => { order.push('unlink') } }
      const deps = { readLinks: async () => { order.push('read'); return [withId('support', 'ns-2', 'C2')] } }
      expect(await remove(w, [withId('support', 'ns-2')], deps)).toBe('')
      expect(order).toEqual(['unlink', 'read'])
      expect(revoked(w)).toEqual([])
    })

    it('remove: a link that another tab removed holds nothing back', async () => {
      const w = world([own('ns-2')])
      expect(await remove(w, [withId('support', 'ns-2'), withId('support', 'ns-2', 'C2')], now([]))).toBe('')
      expect(revoked(w)).toEqual(['ns-2'])
    })

    it('remove: links that cannot be read again stop the take-back, and it is said', async () => {
      const w = world([own('ns-2')])
      const down = { readLinks: async () => { throw new ApiError('down', 503, 'x') } }
      expect(await remove(w, [withId('support', 'ns-2')], down)).toBe('The link is removed, but check the access in Grants. The links of this plugin could not be read again, so nothing was taken back.')
      expect(revoked(w)).toEqual([])
    })

    it('disconnect: takes back the access of a link made in another tab too; the links are read before', async () => {
      const w = world([own('ns-2'), own('ns-9')])
      const deps = now([withId('support', 'ns-2'), withId('ops', 'ns-9', 'C2')])
      const call = vi.spyOn(w.api.plugin, 'call')
      expect(await leave(w, [withId('support', 'ns-2')], deps)).toBe('')
      expect(revoked(w)).toEqual(['ns-2', 'ns-9'])
      expect(deps.readLinks.mock.invocationCallOrder[0]).toBeLessThan(call.mock.invocationCallOrder[0])
    })

    it('disconnect: goes on with the links of the page when they cannot be read again', async () => {
      const w = world([own('ns-2')])
      expect(await leave(w, [withId('support', 'ns-2')], { readLinks: async () => { throw new ApiError('down', 503, 'x') } })).toBe('')
      expect(revoked(w)).toEqual(['ns-2'])
    })
  })
})
