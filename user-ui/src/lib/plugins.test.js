import { describe, it, expect, vi } from 'vitest'
import * as P from './plugins'
import { normalize } from './config'
import { ApiError } from '../api'
import { CHAT, RELAY, HOSTED } from '../test/pluginFixtures'

// fakeApi records every call in order; each can be overridden.
function fakeApi(over = {}) {
  const calls = []
  const rec = (name, fn) => async (...a) => { calls.push(name); return fn(...a) }
  const api = {
    members: rec('members', () => ({ members: [] })),
    addMember: rec('addMember', (b) => ({ username: 'acme.' + b.username })),
    enrollToken: rec('enrollToken', () => ({ enroll_url: 'https://dir.example.com/enroll#en_abc' })),
    grants: rec('grants', () => ({ grants: [] })),
    addGrant: rec('addGrant', () => ({})),
    revokeGrant: rec('revokeGrant', () => ({})),
    namespaceMeta: async (id) => ({ namespace: id }), // live: not in the trash
    trashedNamespaces: async () => ({ namespaces: [] }),
    plugin: { call: rec('plugin.call', () => ({ connected: true })) },
    ...over,
  }
  return { api, calls }
}
const secrets = { bot_token: 'xoxb-SECRET-1', app_token: 'xapp-SECRET-2' }

describe('config: plugins', () => {
  it('is empty by default and for anything but URLs', () => {
    expect(normalize(null).plugins).toEqual([])
    expect(normalize({ plugins: 'nope' }).plugins).toEqual([])
    expect(normalize({ plugins: ['javascript:alert(1)', 'ftp://x', 3, null] }).plugins).toEqual([])
  })
  it('takes a list or a comma or space separated string, once each, without a trailing slash', () => {
    const e = (url) => ({ url, redirectOrigins: ['https://slack.com'] })
    expect(normalize({ plugins: ['https://a.example.com/', 'https://a.example.com'] }).plugins).toEqual([e('https://a.example.com')])
    expect(normalize({ plugins: 'https://a.example.com, https://b.example.com' }).plugins).toEqual([e('https://a.example.com'), e('https://b.example.com')])
  })
})

describe('normalizeDescription', () => {
  it('reads a description, and refuses what is not one', () => {
    expect(P.normalizeDescription(null)).toBeNull()
    expect(P.normalizeDescription({ title: 'x' })).toBeNull()
    const d = P.normalizeDescription(CHAT)
    expect(d.title).toBe('Chat gateway')
    expect(d.settings.map((f) => f.type)).toEqual(['secret', 'secret'])
    expect(d.member).toMatchObject({ template: 'bridge-{tenant}', kind: 'service', caps: ['read', 'write'] })
    expect(d.links.add.fields.map((f) => f.source)).toEqual(['statefs_channels', '/v1/chat/rooms'])
    expect(d.reconnect.path).toBe('/v1/chat/reconnect')
  })
  it('drops a link that is not http(s) and a path that leaves the plugin host', () => {
    const d = P.normalizeDescription({ ...CHAT, create_app: { label: 'x', url: 'javascript:alert(1)', steps: [] }, connect: { ...CHAT.connect, path: 'https://evil.example.com/steal' }, disconnect: { ...CHAT.disconnect, path: '//evil.example.com/x' } })
    expect(d.create).toBeNull()
    expect(d.connect).toBeNull()
    expect(d.disconnect).toBeNull()
  })
  it('renders a second, unrelated description with no member', () => {
    const d = P.normalizeDescription(RELAY)
    expect(d.member).toBeNull()
    expect(d.settings.map((f) => f.type)).toEqual(['text', 'secret'])
    expect(d.links).toEqual({})
  })
})

describe('state words', () => {
  const d = P.normalizeDescription(CHAT)
  it('knows connected, paused and disconnected, and uses the description text', () => {
    expect(P.stateWord(d, 'connected')).toMatchObject({ label: 'Connected', tone: 'ok' })
    expect(P.stateWord(d, 'paused')).toMatchObject({ label: 'Paused', tone: 'warn', text: expect.stringMatching(/Reconnect/) })
    expect(P.stateWord(d, '')).toMatchObject({ label: 'Not connected' })
  })
  it('shows an unknown state as words, never as nothing', () => {
    expect(P.stateWord(d, 'needs_review')).toMatchObject({ label: 'Needs review', tone: 'info' })
  })
  it('derives the state from connected when no word is given', () => {
    expect(P.stateOf({ connected: true })).toBe('connected')
    expect(P.stateOf({ connected: false })).toBe('disconnected')
    expect(P.stateOf({ connected: true, state: 'paused' })).toBe('paused')
  })
})

describe('connect sequence', () => {
  const d = P.normalizeDescription(CHAT)

  it('adds the member with create_only, then enrolls, then connects, in that order', async () => {
    const { api, calls } = fakeApi()
    await P.runAction(d, 'connect', 'https://p.example.com', secrets, { api, tenant: 'acme' })
    expect(calls).toEqual(['members', 'addMember', 'enrollToken', 'plugin.call'])
  })

  it('sends create_only and the template name; enrolls the name the directory answered; connects with it', async () => {
    const { api } = fakeApi()
    const add = vi.spyOn(api, 'addMember'), enroll = vi.spyOn(api, 'enrollToken'), call = vi.spyOn(api.plugin, 'call')
    await P.runAction(d, 'connect', 'https://p.example.com', secrets, { api, tenant: 'acme' })
    expect(add).toHaveBeenCalledWith({ username: 'bridge-acme', kind: 'service', is_admin: false, create_only: true })
    expect(enroll).toHaveBeenCalledWith('acme.bridge-acme', ['read', 'write'])
    expect(call).toHaveBeenCalledWith('https://p.example.com', 'POST', '/v1/chat/connect', {
      bot_token: 'xoxb-SECRET-1', app_token: 'xapp-SECRET-2', enroll_url: 'https://dir.example.com/enroll#en_abc', username: 'acme.bridge-acme',
    })
  })

  it('does not add a member that is already seated, under either name', async () => {
    const { api, calls } = fakeApi({ members: async () => ({ members: [{ username: 'acme.bridge-acme', kind: 'service' }] }) })
    const enroll = vi.spyOn(api, 'enrollToken')
    const confirmReuse = vi.fn(async () => true)
    await P.runAction(d, 'connect', 'https://p.example.com', secrets, { api, tenant: 'acme', confirmReuse })
    expect(confirmReuse).toHaveBeenCalledWith('acme.bridge-acme')
    expect(enroll).toHaveBeenCalledWith('acme.bridge-acme', ['read', 'write'])
    expect(calls).not.toContain('addMember')
  })

  it('stops on identity_exists: no enrollment, no plugin call, the description words', async () => {
    const { api, calls } = fakeApi({ addMember: async () => { throw new ApiError('exists', 409, 'identity_exists') } })
    const err = await P.runAction(d, 'connect', 'https://p.example.com', secrets, { api, tenant: 'acme' }).catch((e) => e)
    expect(err).toBeInstanceOf(P.StepError)
    expect(err.message).toBe('the name bridge-acme is already used by another identity; remove it or ask an operator')
    expect(calls).toEqual(['members'])
  })

  it('calls onSent just before the plugin call, after the member and the enrollment', async () => {
    const order = []
    const { api } = fakeApi({ enrollToken: async () => { order.push('enroll'); return { enroll_url: 'https://dir.example.com/enroll#en_abc' } } })
    api.plugin.call = async () => { order.push('call'); return {} }
    await P.runAction(d, 'connect', 'https://p.example.com', secrets, { api, tenant: 'acme', onSent: () => order.push('sent') })
    expect(order).toEqual(['enroll', 'sent', 'call'])
  })

  it('reconnect enrolls afresh and sends only what its body names, no secrets', async () => {
    const { api } = fakeApi({ members: async () => ({ members: [{ username: 'bridge-acme', kind: 'service' }] }) })
    const call = vi.spyOn(api.plugin, 'call')
    await P.runAction(d, 'reconnect', 'https://p.example.com', secrets, { api, tenant: 'acme', confirmReuse: async () => true })
    expect(call).toHaveBeenCalledWith('https://p.example.com', 'POST', '/v1/chat/reconnect', { enroll_url: 'https://dir.example.com/enroll#en_abc', username: 'bridge-acme' })
    expect(P.neededSettings(d, d.reconnect)).toEqual([])
    expect(P.neededSettings(d, d.connect).map((f) => f.name)).toEqual(['bot_token', 'app_token'])
  })

  it('a plugin with no member skips the directory steps', async () => {
    const r = P.normalizeDescription(RELAY)
    const { api, calls } = fakeApi()
    const call = vi.spyOn(api.plugin, 'call')
    await P.runAction(r, 'connect', 'https://r.example.com', { endpoint: 'https://hook.example.com', secret: 's' }, { api, tenant: 'acme' })
    expect(calls).toEqual(['plugin.call'])
    expect(call).toHaveBeenCalledWith('https://r.example.com', 'PUT', '/v1/relay', { endpoint: 'https://hook.example.com', secret: 's' })
  })
})

describe('validation and error words', () => {
  const d = P.normalizeDescription(CHAT)
  it('checks required fields and patterns before anything is sent', () => {
    expect(P.invalidField(d.settings, {})).toMatch(/Bot token is required/)
    expect(P.invalidField(d.settings, { bot_token: 'nope', app_token: 'xapp-1' })).toMatch(/Bot token does not look right/)
    expect(P.invalidField(d.settings, secrets)).toBe('')
  })
  it('maps an error: the description text, then a common code, then the plugin message', () => {
    expect(P.errorWords(d, new ApiError('whatever', 400, 'socket_mode_off'))).toBe('Live mode is off: turn it on in the app settings.')
    expect(P.errorWords(d, new ApiError('x', 403, 'forbidden'))).toMatch(/Only an admin/)
    expect(P.errorWords(d, new ApiError('that workspace is another organization\'s', 409, 'team_taken'))).toBe('that workspace is another organization\'s')
    expect(P.errorWords(d, new ApiError('', 502, ''))).toBe('The request failed (HTTP 502).')
    expect(P.errorWords(d, new ApiError('x', 0, 'network'))).toMatch(/could not be reached/)
    expect(P.errorWords(null, new ApiError('x', 403, 'plugin_not_enabled'))).toMatch(/not enabled for this organization/)
  })
  it('never puts what was sent into an error', async () => {
    const { api } = fakeApi()
    api.plugin.call = async () => { throw new ApiError('the token was refused', 400, 'token_invalid') }
    const err = await P.runAction(d, 'connect', 'https://p.example.com', secrets, { api, tenant: 'acme' }).catch((e) => e)
    expect(P.errorWords(d, err)).not.toMatch(/SECRET/)
  })
})

describe('links', () => {
  const d = P.normalizeDescription(CHAT)
  it('reads the grant, grants write, then makes the link', async () => {
    const { api, calls } = fakeApi()
    await P.addLink(d, 'https://p.example.com', { conversation: 'ns-1', channel: 'C1' }, { namespace: 'ns-1', display_name: 'support' }, 'acme.bridge-acme', { api, tenant: 'acme' })
    expect(calls).toEqual(['grants', 'addGrant', 'plugin.call'])
  })
  it('does not make the link when the grant fails', async () => {
    const calls = []
    const { api } = fakeApi({ addGrant: async () => { calls.push('addGrant'); throw new ApiError('no', 403, 'forbidden') } })
    await expect(P.addLink(d, 'https://p.example.com', { conversation: 'ns-1', channel: 'C1' }, { namespace: 'ns-1', display_name: 'support' }, 'm', { api, tenant: 'acme' })).rejects.toBeTruthy()
    expect(calls).toEqual(['addGrant'])
  })
  it('removes at the plugin, then revokes the grant it made; the path is encoded', async () => {
    const { api, calls } = fakeApi({ grants: async () => ({ grants: [{ username: 'm', namespace: 'ns-1', access: 'write' }] }) })
    const call = vi.spyOn(api.plugin, 'call')
    const item = { conversation: 'a b', conversation_id: 'ns-1' }
    await P.removeLink(d, 'https://p.example.com', item, 'm', [item], { api, tenant: 'acme' })
    expect(calls).toEqual(['plugin.call', 'revokeGrant'])
    expect(call).toHaveBeenCalledWith('https://p.example.com', 'DELETE', '/v1/chat/links/a%20b')
  })
  const team = (access, source = 'reviewers') => ({ username: 'm', namespace: 'ns-1', source, access })
  const link = (api) => P.addLink(d, 'https://p.example.com', { conversation: 'ns-1', channel: 'C1' }, { namespace: 'ns-1', display_name: 'support' }, 'm', { api, tenant: 'acme' })

  it('a team grant that covers the access is used as it is: no direct grant replaces it', async () => {
    const { api, calls } = fakeApi({ grants: async () => ({ grants: [team('write')] }) })
    await link(api)
    expect(calls).toEqual(['plugin.call'])
  })
  it('a team grant that is narrower stops the step, and nothing is granted', async () => {
    const { api, calls } = fakeApi({ grants: async () => ({ grants: [team('read'), team('read', 'writers')] }) })
    await expect(link(api)).rejects.toMatchObject({ code: 'grant_conflict' })
    expect(calls).toEqual([])
  })
  it('an unlink revokes only the direct grant that home made, never a team row', async () => {
    const item = { conversation: 'a', conversation_id: 'ns-1' }
    const only = fakeApi({ grants: async () => ({ grants: [team('write')] }) })
    await P.removeLink(d, 'https://p.example.com', item, 'm', [item], { api: only.api, tenant: 'acme' })
    expect(only.calls).toEqual(['plugin.call'])
    const both = fakeApi({ grants: async () => ({ grants: [team('write'), { ...team('write'), source: 'direct' }] }) })
    await P.removeLink(d, 'https://p.example.com', item, 'm', [item], { api: both.api, tenant: 'acme' })
    expect(both.calls).toEqual(['plugin.call', 'revokeGrant'])
  })
  it('words a refusal with the description text and the channel name', () => {
    expect(P.reasonText(d, 'not_member', { channel_name: '#support' })).toBe('In the chat app, type /invite @statefs in #support')
    expect(P.reasonText(d, 'private')).toBe('Private')
  })
})

describe('install action (Add to Slack)', () => {
  const d = P.normalizeDescription(HOSTED)
  const AUTH = 'https://slack.com/oauth/v2/authorize?client_id=x&state=y'
  const hostedApi = (over = {}) => fakeApi({ plugin: { call: async () => ({ authorize_url: AUTH }) }, ...over })

  it('reads install and advanced, and keeps the old keys working', () => {
    expect(d.install).toMatchObject({ label: 'Add to Slack', method: 'POST', path: '/v1/slack/install', body: ['enroll_url', 'username'], redirect: 'authorize_url' })
    expect(d.advanced.label).toBe('Use your own Slack app')
    expect(d.settings.map((f) => f.name)).toEqual(['bot_token', 'app_token'])
    expect(d.connect.path).toBe('/v1/slack/connect')
    expect(d.create.url).toMatch(/^https:\/\/api\.slack\.com/)
    const old = P.normalizeDescription(CHAT)
    expect(old.install).toBeNull()
    expect(old.advanced).toBeNull()
    expect(old.connect.path).toBe('/v1/chat/connect')
  })
  it('drops an install with no redirect field or a path off the plugin host', () => {
    expect(P.normalizeDescription({ ...HOSTED, install: { ...HOSTED.install, redirect: '' } }).install).toBeNull()
    expect(P.normalizeDescription({ ...HOSTED, install: { ...HOSTED.install, path: 'https://evil.example.com/x' } }).install).toBeNull()
  })

  it('runs member (create_only) -> enroll -> install -> navigate, in that order', async () => {
    const order = []
    const { api } = hostedApi({
      members: async () => { order.push('members'); return { members: [] } },
      addMember: async (b) => { order.push('addMember'); expect(b).toMatchObject({ username: 'slack-bridge-acme', create_only: true }); return { username: 'acme.slack-bridge-acme' } },
      enrollToken: async (u) => { order.push('enroll ' + u); return { enroll_url: 'https://dir.example.com/enroll#en_1' } },
      plugin: { call: async (base, method, path, body) => { order.push('install'); expect([base, method, path, body]).toEqual(['https://s.example.com', 'POST', '/v1/slack/install', { enroll_url: 'https://dir.example.com/enroll#en_1', username: 'acme.slack-bridge-acme' }]); return { authorize_url: AUTH } } },
    })
    const navigate = (u) => order.push('navigate ' + u)
    await P.runInstall(d, 'https://s.example.com', { api, tenant: 'acme', navigate })
    expect(order).toEqual(['members', 'addMember', 'enroll acme.slack-bridge-acme', 'install', 'navigate ' + AUTH])
  })

  it('stops on identity_exists: no enrollment, no install, no navigation', async () => {
    const { api, calls } = hostedApi({ addMember: async () => { throw new ApiError('exists', 409, 'identity_exists') } })
    const navigate = vi.fn()
    const err = await P.runInstall(d, 'https://s.example.com', { api, tenant: 'acme', navigate }).catch((e) => e)
    expect(err).toBeInstanceOf(P.StepError)
    expect(err.message).toBe('the name slack-bridge-acme is already used by another identity; remove it or ask an operator')
    expect(calls).toEqual(['members'])
    expect(navigate).not.toHaveBeenCalled()
  })

  it('refuses to navigate to http, another origin, a lookalike, credentials or a non-URL', async () => {
    for (const bad of ['http://slack.com/oauth', 'https://evil.example.com/oauth', 'https://slack.com.evil.example.com/x', 'https://slack.com@evil.example.com/x', 'https://user:pw@slack.com/x', 'javascript:alert(1)', 'https://slack.com:8443/x', '', undefined]) {
      const { api } = fakeApi({ plugin: { call: async () => ({ authorize_url: bad }) } })
      const navigate = vi.fn()
      const err = await P.runInstall(d, 'https://s.example.com', { api, tenant: 'acme', navigate }).catch((e) => e)
      expect(err, String(bad)).toBeInstanceOf(P.StepError)
      expect(err.code).toBe('bad_redirect')
      expect(navigate).not.toHaveBeenCalled()
    }
  })
})

describe('the return from an install', () => {
  const d = P.normalizeDescription(HOSTED)
  it('parses ?plugin&result[&code] and nothing else', () => {
    expect(P.parseReturn('?plugin=slack&result=connected')).toEqual({ plugin: 'slack', result: 'connected' })
    expect(P.parseReturn('?plugin=slack&result=error&code=invalid_state')).toEqual({ plugin: 'slack', result: 'error', code: 'invalid_state' })
    expect(P.parseReturn('?plugin=slack&result=weird')).toBeNull()
    expect(P.parseReturn('?result=connected')).toBeNull()
    expect(P.parseReturn('?plugin=<b>&result=connected')).toBeNull()
    expect(P.parseReturn('')).toBeNull()
  })
  it('says cancelled and an error in the description words', () => {
    expect(P.returnWords(d, { plugin: 'slack', result: 'cancelled' })).toEqual({ tone: 'info', text: 'You did not allow statefs in Slack. Nothing changed.' })
    expect(P.returnWords(d, { plugin: 'slack', result: 'error', code: 'oauth_failed' })).toEqual({ tone: 'bad', text: 'Slack did not give statefs the key. Click Add to Slack again.' })
    expect(P.returnWords(d, { plugin: 'slack', result: 'error', code: 'zzz' }).text).toMatch(/zzz/)
  })
  it('captureReturn holds the return and removes the query, keeping path and fragment', () => {
    P.clearReturn()
    const replaceState = vi.fn()
    const r = P.captureReturn({ search: '?plugin=slack&result=cancelled', pathname: '/o/acme/plugins', hash: '#x' }, { replaceState })
    expect(r).toEqual({ plugin: 'slack', result: 'cancelled' })
    expect(replaceState).toHaveBeenCalledWith(null, '', '/o/acme/plugins#x')
    expect(P.heldReturn()).toEqual({ plugin: 'slack', result: 'cancelled' })
    P.clearReturn()
    expect(P.heldReturn()).toBeNull()
    const other = vi.fn()
    expect(P.captureReturn({ search: '?q=1', pathname: '/', hash: '' }, { replaceState: other })).toBeNull()
    expect(other).not.toHaveBeenCalled()
  })
})
