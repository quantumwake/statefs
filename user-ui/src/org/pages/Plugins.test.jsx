import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, waitFor, cleanup } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import Plugins from './Plugins'
import { api, signOut } from '../../api'
import { clear, invalidate } from '../../lib/cache'
import * as P from '../../lib/plugins'
import { CHAT, RELAY, HOSTED } from '../../test/pluginFixtures'

const CHAT_URL = 'https://chat-gw.example.com'
const RELAY_URL = 'https://relay.example.com'
const SLACK_URL = 'https://slack-gw.example.com'

// A fake network: the directory (relative URLs) and two plugin services.
// `routes` answers "METHOD url" with [status, body]; every call is kept.
function network(routes) {
  const calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const key = `${init.method || 'GET'} ${String(url).split('?')[0]}`
    calls.push({ key, init, body: init.body ? JSON.parse(init.body) : undefined })
    const hit = typeof routes[key] === 'function' ? routes[key](init) : routes[key]
    const [status, body] = hit || [404, { error: 'not found', code: 'not_found' }]
    return { ok: status < 300, status, json: async () => body }
  })
  return calls
}

const base = (over = {}) => ({
  'POST /auth/token': [200, { token: 'acting-token', tenant: 'acme', memberships: ['acme'], claims: { sub: 'alice', tenant: 'acme', is_admin: true } }],
  [`GET ${CHAT_URL}/v1/plugin`]: [200, CHAT],
  [`GET ${RELAY_URL}/v1/plugin`]: [200, RELAY],
  [`GET ${CHAT_URL}/v1/chat`]: [200, { connected: false }],
  [`GET ${RELAY_URL}/v1/relay`]: [200, { connected: false }],
  'GET /api/v1/tenant/members': [200, { members: [] }],
  'GET /api/v1/cluster/namespaces': [200, { namespaces: [{ namespace: 'ns-1', display_name: 'support', scope: { kind: 'conversation', mode: 'shared' } }] }],
  [`GET ${CHAT_URL}/v1/chat/rooms`]: [200, [{ id: 'C1', name: '#support', member: true }]],
  ...over,
})

const log = vi.fn()
const show = (urls = [CHAT_URL, RELAY_URL]) => render(<ThemeProvider theme={defaultTheme}><Plugins ctx={{ log }} config={{ plugins: urls }} /></ThemeProvider>)
const typeIn = (label, value) => fireEvent.change(screen.getByLabelText(new RegExp('^' + label)), { target: { value } })

describe('Plugins page', () => {
  beforeEach(async () => { signOut(); clear(); log.mockClear() })
  afterEach(cleanup)
  const signIn = async (routes) => { const calls = network(routes); await api.login('alice', 'demo', 'acme'); return calls }

  it('draws one card per plugin from its description', async () => {
    await signIn(base())
    show()
    expect(await screen.findByText('Chat gateway')).toBeTruthy()
    expect(await screen.findByText('Webhook relay')).toBeTruthy()
    expect(screen.getByText(CHAT.description)).toBeTruthy()
    // the list reads only the descriptions: no state, no token (A1)
    expect(screen.getByText('chat-gw.example.com')).toBeTruthy()
    expect(screen.queryByText('Not connected')).toBeNull()
  })

  it('says in words when a plugin cannot be read, and still shows the others', async () => {
    await signIn(base({ [`GET ${RELAY_URL}/v1/plugin`]: [500, { error: 'boom' }] }))
    show()
    expect(await screen.findByText('Chat gateway')).toBeTruthy()
    expect(await screen.findByText(/This plugin could not be read/)).toBeTruthy()
  })

  it('a plugin with no description shows no endless Loading, and its Open button names it', async () => {
    await signIn(base({ [`GET ${RELAY_URL}/v1/plugin`]: [200, { ...RELAY, description: undefined }] }))
    show([RELAY_URL])
    expect(await screen.findByRole('button', { name: `Open ${RELAY.title}` })).toBeTruthy()
    expect(screen.queryByText('Loading…')).toBeNull()
  })

  it('opens a plugin: the steps, the link, password fields and Connect', async () => {
    await signIn(base())
    show([CHAT_URL])
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    expect(await screen.findByText('Create the chat app')).toBeTruthy()
    expect(screen.getByText(/Turn on live mode/)).toBeTruthy()
    expect(screen.getByLabelText(/^Bot token/).type).toBe('password')
    expect(screen.getByLabelText(/^App-level token/).type).toBe('password')
    expect(screen.getByRole('button', { name: 'Connect' })).toBeTruthy()
  })

  it('connects: member with create_only, enrollment, then the plugin, with the Bearer; secrets are cleared and never logged', async () => {
    const calls = await signIn(base({
      'POST /api/v1/tenant/members': [200, { username: 'acme.bridge-acme' }],
      'POST /api/v1/tenant/enroll-tokens': [200, { enroll_url: 'https://dir.example.com/enroll#en_abc' }],
      [`POST ${CHAT_URL}/v1/chat/connect`]: [200, { connected: true, team_name: 'acme.chat.example.com' }],
    }))
    show([CHAT_URL])
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    await screen.findByText('Create the chat app')
    typeIn('Bot token', 'xoxb-SECRET-1'); typeIn('App-level token', 'xapp-SECRET-2')
    calls.length = 0
    fireEvent.click(screen.getByRole('button', { name: 'Connect' }))
    await waitFor(() => expect(calls.some((c) => c.key === `POST ${CHAT_URL}/v1/chat/connect`)).toBe(true))

    const order = calls.map((c) => c.key).filter((k) => /members|enroll-tokens|connect/.test(k))
    expect(order).toEqual(['GET /api/v1/tenant/members', 'POST /api/v1/tenant/members', 'POST /api/v1/tenant/enroll-tokens', `POST ${CHAT_URL}/v1/chat/connect`])
    expect(calls.find((c) => c.key === 'POST /api/v1/tenant/members').body).toMatchObject({ username: 'bridge-acme', kind: 'service', create_only: true })
    expect(calls.find((c) => c.key === 'POST /api/v1/tenant/enroll-tokens').body).toMatchObject({ username: 'acme.bridge-acme', caps: ['read', 'write'] })
    const connect = calls.find((c) => c.key === `POST ${CHAT_URL}/v1/chat/connect`)
    expect(connect.body).toEqual({ bot_token: 'xoxb-SECRET-1', app_token: 'xapp-SECRET-2', enroll_url: 'https://dir.example.com/enroll#en_abc', username: 'acme.bridge-acme' })
    expect(connect.init.headers.Authorization).toBe('Bearer acting-token')

    await waitFor(() => expect(screen.getByLabelText(/^Bot token/).value).toBe(''))
    expect(screen.getByLabelText(/^App-level token/).value).toBe('')
    expect(JSON.stringify(log.mock.calls)).not.toMatch(/SECRET/)
    expect(document.body.innerHTML).not.toMatch(/SECRET/)
  })

  it('stops on identity_exists: says why, makes no enrollment, calls no plugin', async () => {
    const calls = await signIn(base({ 'POST /api/v1/tenant/members': [409, { error: 'exists', code: 'identity_exists' }] }))
    show([CHAT_URL])
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    await screen.findByText('Create the chat app')
    typeIn('Bot token', 'xoxb-SECRET-1'); typeIn('App-level token', 'xapp-SECRET-2')
    fireEvent.click(screen.getByRole('button', { name: 'Connect' }))
    expect((await screen.findByRole('alert')).textContent).toBe('the name bridge-acme is already used by another identity; remove it or ask an operator')
    expect(calls.some((c) => c.key === 'POST /api/v1/tenant/enroll-tokens')).toBe(false)
    expect(calls.some((c) => c.key.includes('/v1/chat/connect'))).toBe(false)
    // nothing was sent, so what the admin typed is still there
    expect(screen.getByLabelText(/^Bot token/).value).toBe('xoxb-SECRET-1')
  })

  it('checks the pattern before anything is sent', async () => {
    const calls = await signIn(base())
    show([CHAT_URL])
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    await screen.findByText('Create the chat app')
    typeIn('Bot token', 'wrong'); typeIn('App-level token', 'xapp-2')
    fireEvent.click(screen.getByRole('button', { name: 'Connect' }))
    expect((await screen.findByRole('alert')).textContent).toMatch(/Bot token does not look right/)
    expect(calls.some((c) => c.key === 'POST /api/v1/tenant/members')).toBe(false)
  })

  it('words a plugin error from the description, and clears the secrets that were sent', async () => {
    await signIn(base({
      'POST /api/v1/tenant/members': [200, { username: 'acme.bridge-acme' }],
      'POST /api/v1/tenant/enroll-tokens': [200, { enroll_url: 'https://dir.example.com/enroll#en_abc' }],
      [`POST ${CHAT_URL}/v1/chat/connect`]: [400, { error: 'raw words', code: 'socket_mode_off' }],
    }))
    show([CHAT_URL])
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    await screen.findByText('Create the chat app')
    typeIn('Bot token', 'xoxb-SECRET-1'); typeIn('App-level token', 'xapp-SECRET-2')
    fireEvent.click(screen.getByRole('button', { name: 'Connect' }))
    expect((await screen.findByRole('alert')).textContent).toBe('Live mode is off: turn it on in the app settings.')
    expect(screen.getByLabelText(/^Bot token/).value).toBe('')
  })

  it('a plugin service that is not running shows as Unavailable, and Retry reads it again', async () => {
    await signIn(base())
    const real = global.fetch
    let down = true
    global.fetch = vi.fn(async (url, init) => { if (down && String(url).startsWith(CHAT_URL)) throw new TypeError('Failed to fetch'); return real(url, init) })
    show([CHAT_URL])
    expect(await screen.findByText('Unavailable')).toBeTruthy()
    expect(screen.getByText(/could not be reached: it may not be running yet/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: /^Open\b/ })).toBeNull()
    down = false
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByRole('button', { name: /^Open\b/ })).toBeTruthy()
    expect(screen.queryByText('Unavailable')).toBeNull()
  })

  it('a re-read that fails hides Open, even when an earlier read succeeded', async () => {
    await signIn(base())
    const real = global.fetch
    show([CHAT_URL])
    expect(await screen.findByRole('button', { name: /^Open\b/ })).toBeTruthy()
    global.fetch = vi.fn(async (url, init) => { if (String(url).startsWith(CHAT_URL)) throw new TypeError('Failed to fetch'); return real(url, init) })
    invalidate('') // what the shell's refresh does after a dialog
    expect(await screen.findByText('Unavailable')).toBeTruthy()
    expect(screen.queryByRole('button', { name: /^Open\b/ })).toBeNull()
  })

  it('a plugin that cannot be reached is a sentence, not a stack', async () => {
    await signIn(base())
    global.fetch = vi.fn(async (url) => { if (String(url).startsWith(CHAT_URL)) throw new TypeError('Failed to fetch'); return { ok: true, status: 200, json: async () => ({ members: [] }) } })
    show([CHAT_URL])
    expect(await screen.findByText(/could not be reached/)).toBeTruthy()
  })

  it('connected: the links, Show a channel (grant first), and Disconnect asks first', async () => {
    const calls = await signIn(base({
      [`GET ${CHAT_URL}/v1/chat`]: [200, { connected: true, team_name: 'acme.chat.example.com', links: [{ conversation: 'support', channel: 'C1', channel_name: '#support', state: 'refused', reason: 'not_member' }] }],
      'GET /api/v1/tenant/members': [200, { members: [{ username: 'acme.bridge-acme', kind: 'service' }] }],
      'POST /api/v1/tenant/grants': [200, {}],
      [`POST ${CHAT_URL}/v1/chat/links`]: [200, { state: 'running' }],
      [`DELETE ${CHAT_URL}/v1/chat`]: [204, null],
    }))
    show([CHAT_URL])
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    expect(await screen.findByText('acme.chat.example.com')).toBeTruthy()
    expect(screen.getByText('support → #support')).toBeTruthy()
    expect(screen.getByText('In the chat app, type /invite @statefs in #support')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Check again' })).toBeTruthy()
    expect(screen.getByText(CHAT.link_actions.add.notice)).toBeTruthy()

    fireEvent.click(screen.getByRole('button', { name: 'Disconnect' }))
    expect(screen.getByText(CHAT.disconnect.confirm)).toBeTruthy()
    expect(calls.some((c) => c.key.startsWith('DELETE'))).toBe(false)
  })

  it('Show a channel grants write to the plugin member, then makes the link', async () => {
    const calls = await signIn(base({
      [`GET ${CHAT_URL}/v1/chat`]: [200, { connected: true, team_name: 'acme.chat.example.com', links: [] }],
      'GET /api/v1/tenant/members': [200, { members: [{ username: 'acme.bridge-acme', kind: 'service' }] }],
      'GET /api/v1/tenant/grants': [200, { grants: [] }],
      'POST /api/v1/tenant/grants': [200, {}],
      [`POST ${CHAT_URL}/v1/chat/links`]: [200, { state: 'running' }],
    }))
    show([CHAT_URL])
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    await screen.findByText(CHAT.link_actions.add.notice)
    await screen.findByRole('option', { name: 'support' })
    await screen.findByRole('option', { name: '#support' })
    const [channel, room] = screen.getAllByRole('combobox')
    fireEvent.change(channel, { target: { value: 'ns-1' } })
    fireEvent.change(room, { target: { value: 'C1' } })
    fireEvent.click(screen.getByRole('button', { name: 'Show a channel' }))
    await waitFor(() => expect(calls.some((c) => c.key === `POST ${CHAT_URL}/v1/chat/links`)).toBe(true))
    const order = calls.map((c) => c.key).filter((k) => /grants|chat\/links/.test(k))
    expect(order).toEqual(['GET /api/v1/tenant/grants', 'POST /api/v1/tenant/grants', `POST ${CHAT_URL}/v1/chat/links`])
    expect(calls.find((c) => c.key === 'POST /api/v1/tenant/grants').body).toEqual({ username: 'acme.bridge-acme', namespace: 'ns-1', access: 'write' })
    expect(calls.find((c) => c.key === `POST ${CHAT_URL}/v1/chat/links`).body).toEqual({ conversation: 'support', conversation_id: 'ns-1', channel: 'C1' })
  })

  it('paused: the description words and Reconnect, which enrolls afresh then calls reconnect', async () => {
    const calls = await signIn(base({
      [`GET ${CHAT_URL}/v1/chat`]: [200, { connected: true, state: 'paused', team_name: 'acme.chat.example.com', links: [] }],
      'GET /api/v1/tenant/members': [200, { members: [{ username: 'acme.bridge-acme', kind: 'service' }] }],
      'POST /api/v1/tenant/enroll-tokens': [200, { enroll_url: 'https://dir.example.com/enroll#en_new' }],
      [`POST ${CHAT_URL}/v1/chat/reconnect`]: [200, { connected: true }],
    }))
    show([CHAT_URL])
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    expect((await screen.findAllByText('Paused')).length).toBeGreaterThan(0)
    expect(screen.getByText(/Reconnect to resume/)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Reconnect' }))
    // the member exists: the admin confirms its reuse first
    await screen.findByText('Use the existing member acme.bridge-acme for Chat gateway?')
    fireEvent.click(screen.getByRole('button', { name: 'Confirm' }))
    await waitFor(() => expect(calls.some((c) => c.key === `POST ${CHAT_URL}/v1/chat/reconnect`)).toBe(true))
    expect(calls.find((c) => c.key === `POST ${CHAT_URL}/v1/chat/reconnect`).body).toEqual({ enroll_url: 'https://dir.example.com/enroll#en_new', username: 'acme.bridge-acme' })
    expect(calls.some((c) => c.key === 'POST /api/v1/tenant/members')).toBe(false)
  })

  it('a second plugin, described differently, renders with no change in the console', async () => {
    const calls = await signIn(base({ [`PUT ${RELAY_URL}/v1/relay`]: [200, { connected: true }] }))
    show([RELAY_URL])
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    expect(await screen.findByText('Copy the signing secret from the relay dashboard.')).toBeTruthy()
    expect(screen.getByLabelText(/^Endpoint/).type).toBe('text')
    expect(screen.getByLabelText(/^Signing secret/).type).toBe('password')
    typeIn('Endpoint', 'https://hook.example.com'); typeIn('Signing secret', 's3cret')
    fireEvent.click(screen.getByRole('button', { name: 'Start relaying' }))
    await waitFor(() => expect(calls.some((c) => c.key === `PUT ${RELAY_URL}/v1/relay`)).toBe(true))
    expect(calls.some((c) => c.key === 'POST /api/v1/tenant/members')).toBe(false)
    expect(calls.find((c) => c.key === `PUT ${RELAY_URL}/v1/relay`).body).toEqual({ endpoint: 'https://hook.example.com', secret: 's3cret' })
  })

  describe('hosted install (Add to Slack)', () => {
    const hosted = (over = {}) => base({
      [`GET ${SLACK_URL}/v1/plugin`]: [200, HOSTED],
      [`GET ${SLACK_URL}/v1/slack`]: [200, { connected: false }],
      [`GET ${SLACK_URL}/v1/slack/channels`]: [200, [{ id: 'C1', name: '#support' }]],
      ...over,
    })
    const install = {
      'POST /api/v1/tenant/members': [200, { username: 'acme.slack-bridge-acme' }],
      'POST /api/v1/tenant/enroll-tokens': [200, { enroll_url: 'https://dir.example.com/enroll#en_abc' }],
    }
    let to
    beforeEach(() => { to = vi.spyOn(P.nav, 'to').mockImplementation(() => {}); P.clearReturn() })
    afterEach(() => to.mockRestore())

    it('shows Add to Slack as the main action, with the own-app form collapsed and expandable', async () => {
      await signIn(hosted())
      show([SLACK_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      expect(await screen.findByRole('button', { name: 'Add to Slack' })).toBeTruthy()
      expect(screen.queryByLabelText(/^Bot User OAuth Token/)).toBeNull()
      expect(screen.queryByRole('button', { name: 'Connect' })).toBeNull()
      const toggle = screen.getByRole('button', { name: 'Use your own Slack app' })
      expect(toggle.getAttribute('aria-expanded')).toBe('false')
      fireEvent.click(toggle)
      expect(toggle.getAttribute('aria-expanded')).toBe('true')
      expect(screen.getByLabelText(/^Bot User OAuth Token/).type).toBe('password')
      expect(screen.getByRole('button', { name: 'Connect' })).toBeTruthy()
      expect(screen.getByText('Create the Slack app')).toBeTruthy()
    })

    it('click: member create_only, enrollment, install call with the Bearer, then navigation', async () => {
      const calls = await signIn(hosted({ ...install, [`POST ${SLACK_URL}/v1/slack/install`]: [200, { authorize_url: 'https://slack.com/oauth/v2/authorize?state=s' }] }))
      show([SLACK_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      await screen.findByRole('button', { name: 'Add to Slack' })
      calls.length = 0
      fireEvent.click(screen.getByRole('button', { name: 'Add to Slack' }))
      await waitFor(() => expect(to).toHaveBeenCalledWith('https://slack.com/oauth/v2/authorize?state=s'))
      expect(calls.map((c) => c.key).filter((k) => /members|enroll-tokens|install/.test(k)))
        .toEqual(['GET /api/v1/tenant/members', 'POST /api/v1/tenant/members', 'POST /api/v1/tenant/enroll-tokens', `POST ${SLACK_URL}/v1/slack/install`])
      expect(calls.find((c) => c.key === 'POST /api/v1/tenant/members').body).toMatchObject({ username: 'slack-bridge-acme', create_only: true })
      const call = calls.find((c) => c.key === `POST ${SLACK_URL}/v1/slack/install`)
      expect(call.body).toEqual({ enroll_url: 'https://dir.example.com/enroll#en_abc', username: 'acme.slack-bridge-acme' })
      expect(call.init.headers.Authorization).toBe('Bearer acting-token')
    })

    it('identity_exists stops it: the words, no enrollment, no install, no navigation', async () => {
      const calls = await signIn(hosted({ 'POST /api/v1/tenant/members': [409, { error: 'exists', code: 'identity_exists' }] }))
      show([SLACK_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      fireEvent.click(await screen.findByRole('button', { name: 'Add to Slack' }))
      expect((await screen.findByRole('alert')).textContent).toBe('the name slack-bridge-acme is already used by another identity; remove it or ask an operator')
      expect(calls.some((c) => /enroll-tokens|install/.test(c.key))).toBe(false)
      expect(to).not.toHaveBeenCalled()
    })

    it('does not navigate to http or another origin, and says so', async () => {
      for (const url of ['http://slack.com/oauth', 'https://evil.example.com/oauth']) {
        cleanup()
        await signIn(hosted({ ...install, [`POST ${SLACK_URL}/v1/slack/install`]: [200, { authorize_url: url }] }))
        show([SLACK_URL])
        fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
        fireEvent.click(await screen.findByRole('button', { name: 'Add to Slack' }))
        expect((await screen.findByRole('alert')).textContent).toMatch(/will not open/)
        expect(to).not.toHaveBeenCalled()
      }
    })

    for (const [result, code, shown] of [
      ['connected', '', 'Slack is connected.'],
      ['cancelled', '', 'You did not allow statefs in Slack. Nothing changed.'],
      ['error', 'invalid_state', 'This install link was used or has expired. Click Add to Slack again.'],
    ]) {
      it(`the return ?result=${result} opens the plugin, shows the words, and is shown once`, async () => {
        await signIn(hosted({ [`GET ${SLACK_URL}/v1/slack`]: [200, result === 'connected' ? { connected: true, team_name: 'acme.slack.com', links: [] } : { connected: false }] }))
        const hist = { replaceState: vi.fn() }
        P.captureReturn({ search: `?plugin=slack&result=${result}${code ? '&code=' + code : ''}`, pathname: '/', hash: '' }, hist)
        expect(hist.replaceState).toHaveBeenCalledWith(null, '', '/')
        show([SLACK_URL, RELAY_URL])
        expect((await screen.findAllByText(shown)).length).toBeGreaterThan(0)
        expect(screen.getByRole('button', { name: 'All plugins' })).toBeTruthy()
        expect(P.heldReturn()).toBeNull()
        cleanup()
        show([SLACK_URL, RELAY_URL])
        expect(await screen.findByText('Webhook relay')).toBeTruthy()
        expect(screen.queryByText(shown)).toBeNull()
      })
    }

    it('an old description without install or advanced still shows the own-app form as the main view', async () => {
      await signIn(base())
      show([CHAT_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      expect(await screen.findByLabelText(/^Bot token/)).toBeTruthy()
      expect(screen.getByRole('button', { name: 'Connect' })).toBeTruthy()
      expect(screen.queryByRole('button', { name: 'Add to Slack' })).toBeNull()
    })

    it('without an install action, a hosted description shows its advanced form as the main view', async () => {
      const { install: _drop, ...noInstall } = HOSTED
      await signIn(hosted({ [`GET ${SLACK_URL}/v1/plugin`]: [200, noInstall] }))
      show([SLACK_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      expect(await screen.findByLabelText(/^Bot User OAuth Token/)).toBeTruthy()
      expect(screen.queryByRole('button', { name: 'Use your own Slack app' })).toBeNull()
    })
  })
})
