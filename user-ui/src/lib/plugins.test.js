import { describe, it, expect, vi } from 'vitest'
import * as P from './plugins'
import { normalize } from './config'
import { ApiError } from '../api'
import { CHAT, RELAY } from '../test/pluginFixtures'

// fakeApi records every call in order; each can be overridden.
function fakeApi(over = {}) {
  const calls = []
  const rec = (name, fn) => async (...a) => { calls.push(name); return fn(...a) }
  const api = {
    members: rec('members', () => ({ members: [] })),
    addMember: rec('addMember', (b) => ({ username: 'acme.' + b.username })),
    enrollToken: rec('enrollToken', () => ({ enroll_url: 'https://dir.example.com/enroll#en_abc' })),
    addGrant: rec('addGrant', () => ({})),
    revokeGrant: rec('revokeGrant', () => ({})),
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
    expect(normalize({ plugins: ['https://a.example.com/', 'https://a.example.com'] }).plugins).toEqual(['https://a.example.com'])
    expect(normalize({ plugins: 'https://a.example.com, https://b.example.com' }).plugins).toEqual(['https://a.example.com', 'https://b.example.com'])
  })
})

describe('normalizeDescription', () => {
  it('reads a description, and refuses what is not one', () => {
    expect(P.normalizeDescription(null)).toBeNull()
    expect(P.normalizeDescription({ title: 'x' })).toBeNull()
    const d = P.normalizeDescription(CHAT)
    expect(d.title).toBe('Chat gateway')
    expect(d.settings.map((f) => f.type)).toEqual(['secret', 'secret'])
    expect(d.member.createOnly).toBe(true)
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
    await P.runAction(d, 'connect', 'https://p.example.com', secrets, { api, tenant: 'acme' })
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
    await P.runAction(d, 'reconnect', 'https://p.example.com', secrets, { api, tenant: 'acme' })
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
  it('grants write, then makes the link', async () => {
    const { api, calls } = fakeApi()
    await P.addLink(d, 'https://p.example.com', { conversation: 'support', channel: 'C1' }, { namespace: 'ns-1' }, 'acme.bridge-acme', { api, tenant: 'acme' })
    expect(calls).toEqual(['addGrant', 'plugin.call'])
  })
  it('does not make the link when the grant fails', async () => {
    const calls = []
    const { api } = fakeApi({ addGrant: async () => { calls.push('addGrant'); throw new ApiError('no', 403, 'forbidden') } })
    await expect(P.addLink(d, 'https://p.example.com', { conversation: 'support', channel: 'C1' }, { namespace: 'ns-1' }, 'm', { api, tenant: 'acme' })).rejects.toBeTruthy()
    expect(calls).toEqual(['addGrant'])
  })
  it('removes at the plugin, then revokes the grant; the path is encoded', async () => {
    const { api, calls } = fakeApi()
    const call = vi.spyOn(api.plugin, 'call')
    await P.removeLink(d, 'https://p.example.com', { conversation: 'a b' }, { namespace: 'ns-1' }, 'm', { api, tenant: 'acme' })
    expect(calls).toEqual(['plugin.call', 'revokeGrant'])
    expect(call).toHaveBeenCalledWith('https://p.example.com', 'DELETE', '/v1/chat/links/a%20b')
  })
  it('words a refusal with the description text and the channel name', () => {
    expect(P.reasonText(d, 'not_member', { channel_name: '#support' })).toBe('In the chat app, type /invite @statefs in #support')
    expect(P.reasonText(d, 'private')).toBe('Private')
  })
})
