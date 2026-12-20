// The review findings of the Plugins page (PR #5), on the screen. Each
// test was written first and failed on the reviewed head.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, waitFor, cleanup, act } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import Plugins, { PluginScreen } from './Plugins'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import * as P from '../../lib/plugins'
import { CHAT, HOSTED, HOSTED_ID_FIELD } from '../../test/pluginFixtures'

const CHAT_URL = 'https://chat-gw.example.com'
const SLACK_URL = 'https://slack-gw.example.com'
const SLACK_2 = 'https://slack-two.example.com'

// A fake network: "METHOD url-without-query" answers [status, body]; every
// call is kept with its full URL and its Authorization header.
function network(routes) {
  const calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const key = `${init.method || 'GET'} ${String(url).split('?')[0]}`
    calls.push({ key, url: String(url), auth: init.headers?.Authorization || '', body: init.body ? JSON.parse(init.body) : undefined })
    const hit = await (typeof routes[key] === 'function' ? routes[key](init, String(url)) : routes[key])
    const [status, body] = hit || [404, { error: 'not found', code: 'not_found' }]
    return { ok: status < 300, status, json: async () => body }
  })
  return calls
}
const ns = (id, name) => ({ namespace: id, display_name: name, scope: { kind: 'conversation', mode: 'shared' } })
const base = (over = {}) => ({
  'POST /auth/token': [200, { token: 'acting-token', tenant: 'acme', memberships: ['acme'], claims: { sub: 'alice', tenant: 'acme', is_admin: true }, expires_in: 900 }],
  [`GET ${CHAT_URL}/v1/plugin`]: [200, CHAT],
  [`GET ${CHAT_URL}/v1/chat`]: [200, { connected: false }],
  [`GET ${SLACK_URL}/v1/plugin`]: [200, HOSTED],
  [`GET ${SLACK_URL}/v1/slack`]: [200, { connected: false }],
  [`GET ${SLACK_URL}/v1/slack/channels`]: [200, [{ id: 'C1', name: '#support' }]],
  'GET /api/v1/tenant/members': [200, { members: [] }],
  'GET /api/v1/tenant/grants': [200, { grants: [] }],
  'GET /api/v1/cluster/namespaces': [200, { namespaces: [ns('ns-1', 'support'), ns('ns-2', 'support-old')] }],
  [`GET ${CHAT_URL}/v1/chat/rooms`]: [200, [{ id: 'C1', name: '#support', member: true }]],
  ...over,
})

const log = vi.fn()
const entry = (url) => ({ url, redirectOrigins: ['https://slack.com'] })
const show = (urls) => render(<ThemeProvider theme={defaultTheme}><Plugins ctx={{ log }} config={{ plugins: urls.map(entry) }} /></ThemeProvider>)
const signIn = async (routes) => { const calls = network(routes); await api.login('alice', 'demo', 'acme'); return calls }
const pluginCalls = (calls) => calls.filter((c) => /^\w+ https:/.test(c.key))
const setVisible = (v) => { Object.defineProperty(document, 'visibilityState', { value: v, configurable: true }); document.dispatchEvent(new Event('visibilitychange')) }

describe('Plugins page: review fixes', () => {
  let to
  beforeEach(() => { signOut(); clear(); log.mockClear(); P.clearReturn(); P.clearPending?.(); to = vi.spyOn(P.nav, 'to').mockImplementation(() => {}); setVisible('visible') })
  afterEach(() => { cleanup(); to.mockRestore(); vi.useRealTimers() })

  describe('A1: the token goes to a plugin only on its own page', () => {
    it('the list reads only the public descriptions: no state call, no token, and shows each host', async () => {
      const calls = await signIn(base())
      show([CHAT_URL, SLACK_URL])
      expect(await screen.findByText('Chat gateway')).toBeTruthy()
      expect(await screen.findByText('Slack')).toBeTruthy()
      expect(screen.getByText('chat-gw.example.com')).toBeTruthy()
      expect(screen.getByText('slack-gw.example.com')).toBeTruthy()
      await new Promise((r) => setTimeout(r, 30))
      expect(pluginCalls(calls).map((c) => c.key).sort()).toEqual([`GET ${CHAT_URL}/v1/plugin`, `GET ${SLACK_URL}/v1/plugin`])
      expect(pluginCalls(calls).every((c) => !c.auth)).toBe(true)
      expect(screen.queryByText('Not connected')).toBeNull()
    })

    it('the open page reads the state with the token, and polls only while visible, every 30 s', async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true })
      const calls = await signIn(base())
      show([CHAT_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      await screen.findByText('Create the chat app')
      const states = () => calls.filter((c) => c.key === `GET ${CHAT_URL}/v1/chat`)
      expect(states().length).toBe(1)
      expect(states()[0].auth).toBe('Bearer acting-token')
      await act(async () => { await vi.advanceTimersByTimeAsync(29_000) })
      expect(states().length).toBe(1)
      await act(async () => { await vi.advanceTimersByTimeAsync(2_000) })
      expect(states().length).toBe(2)
      act(() => setVisible('hidden'))
      await act(async () => { await vi.advanceTimersByTimeAsync(95_000) })
      expect(states().length).toBe(2)
      act(() => setVisible('visible'))
      await waitFor(() => expect(states().length).toBe(3))
      fireEvent.click(screen.getByRole('button', { name: /All plugins/ }))
      await act(async () => { await vi.advanceTimersByTimeAsync(95_000) })
      expect(states().length).toBe(3)
    })
  })

  describe('B2: connect and install only on a known state', () => {
    it('a state error shows the error and Retry, never Add to Slack or Connect', async () => {
      let fail = true
      await signIn(base({ [`GET ${SLACK_URL}/v1/slack`]: () => (fail ? [502, { error: 'down', code: 'internal' }] : [200, { connected: false }]) }))
      show([SLACK_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      expect(await screen.findByRole('button', { name: 'Retry' })).toBeTruthy()
      expect(screen.getByText(/had a problem of its own/)).toBeTruthy()
      expect(screen.queryByRole('button', { name: 'Add to Slack' })).toBeNull()
      expect(screen.queryByRole('button', { name: 'Connect' })).toBeNull()
      expect(screen.queryByRole('button', { name: 'Use your own Slack app' })).toBeNull()
      fail = false
      fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
      expect(await screen.findByRole('button', { name: 'Add to Slack' })).toBeTruthy()
    })
  })

  describe('B3: the install finish step', () => {
    const finishRoutes = (answer, state) => base({
      [`POST ${SLACK_URL}/v1/slack/install/finish`]: answer,
      [`GET ${SLACK_URL}/v1/slack`]: state,
      'POST /api/v1/tenant/enroll-tokens/revoke': [200, {}],
    })

    it('?finish=: opens the plugin, calls finish with the token and {finish: handle}, confirms with the state', async () => {
      let connected = false
      const calls = await signIn(finishRoutes(() => { connected = true; return [200, { connected: true, team_name: 'acme.slack.com' }] }, () => [200, connected ? { connected: true, team_name: 'acme.slack.com', links: [] } : { connected: false }]))
      P.holdPending({ plugin: 'slack', url: SLACK_URL, tenant: 'acme', enroll_token: 'en_held' })
      const hist = { replaceState: vi.fn() }
      P.captureReturn({ search: '?plugin=slack&finish=h_123', pathname: '/o/acme/plugins', hash: '' }, hist)
      expect(hist.replaceState).toHaveBeenCalledWith(null, '', '/o/acme/plugins')
      show([SLACK_URL])
      expect(await screen.findByText(/Finished for acme\.slack\.com/)).toBeTruthy()
      const fin = calls.find((c) => c.key === `POST ${SLACK_URL}/v1/slack/install/finish`)
      expect(fin.body).toEqual({ finish: 'h_123' })
      expect(fin.auth).toBe('Bearer acting-token')
      const iFin = calls.indexOf(fin)
      expect(calls.slice(iFin + 1).some((c) => c.key === `GET ${SLACK_URL}/v1/slack`)).toBe(true)
      // "Connected" shows once: the state tag
      expect(screen.getAllByText('Connected').length).toBe(1)
      expect(P.heldReturn()).toBeNull()
    })

    it('shows "Finishing…" while the finish call runs', async () => {
      let release
      await signIn(finishRoutes(() => new Promise((r) => { release = () => r([200, { connected: true }]) }), [200, { connected: false }]))
      P.holdPending({ plugin: 'slack', url: SLACK_URL, tenant: 'acme', enroll_token: 'en_held' })
      P.captureReturn({ search: '?plugin=slack&finish=h1', pathname: '/', hash: '' }, { replaceState: vi.fn() })
      show([SLACK_URL])
      expect(await screen.findByText(/Finishing the install/)).toBeTruthy()
      expect(screen.queryByRole('button', { name: 'Add to Slack' })).toBeNull()
      await act(async () => { release() })
    })

    it('a refused finish shows the description words, no "Connected", and revokes the held enrollment', async () => {
      const calls = await signIn(finishRoutes([403, { error: 'not yours', code: 'install_not_yours' }], [200, { connected: false }]))
      P.holdPending({ plugin: 'slack', url: SLACK_URL, tenant: 'acme', enroll_token: 'en_held' })
      P.captureReturn({ search: '?plugin=slack&finish=h-refused', pathname: '/', hash: '' }, { replaceState: vi.fn() })
      show([SLACK_URL])
      expect(await screen.findByText('This install was started by another admin. Click Add to Slack again.')).toBeTruthy()
      expect(screen.queryByText('Connected')).toBeNull()
      await waitFor(() => expect(calls.find((c) => c.key === 'POST /api/v1/tenant/enroll-tokens/revoke')?.body).toEqual({ token: 'en_held' }))
    })

    it('?result=connected never shows "Connected" when the state does not say so', async () => {
      await signIn(base({ [`GET ${SLACK_URL}/v1/slack`]: [200, { connected: false }] }))
      P.captureReturn({ search: '?plugin=slack&result=connected', pathname: '/', hash: '' }, { replaceState: vi.fn() })
      show([SLACK_URL])
      expect(await screen.findByRole('button', { name: 'Add to Slack' })).toBeTruthy()
      expect(screen.queryByText('Connected')).toBeNull()
      expect(screen.queryByText(/is connected/)).toBeNull()
    })

    it('two plugins with one name: the return opens the one the install started from (C8)', async () => {
      const calls = await signIn(base({
        [`GET ${SLACK_2}/v1/plugin`]: [200, HOSTED],
        [`GET ${SLACK_2}/v1/slack`]: [200, { connected: false }],
        [`POST ${SLACK_2}/v1/slack/install/finish`]: [200, { connected: true }],
      }))
      P.holdPending({ plugin: 'slack', url: SLACK_2, tenant: 'acme', enroll_token: 'en_2' })
      P.captureReturn({ search: '?plugin=slack&finish=h2', pathname: '/', hash: '' }, { replaceState: vi.fn() })
      show([SLACK_URL, SLACK_2])
      await waitFor(() => expect(calls.some((c) => c.key === `POST ${SLACK_2}/v1/slack/install/finish`)).toBe(true))
      expect(calls.some((c) => c.key === `POST ${SLACK_URL}/v1/slack/install/finish`)).toBe(false)
      expect(screen.getAllByText('slack-two.example.com').length).toBeGreaterThan(0)
    })
  })

  describe('N1, N3, N4 (re-check)', () => {
    it('a forged ?finish (no install started here) calls no finish and says so', async () => {
      const calls = await signIn(base({ [`POST ${SLACK_URL}/v1/slack/install/finish`]: [200, { connected: true }] }))
      P.captureReturn({ search: '?plugin=slack&finish=forged', pathname: '/', hash: '' }, { replaceState: vi.fn() })
      show([SLACK_URL])
      expect(await screen.findByText('This install was not started here.')).toBeTruthy()
      expect(calls.some((c) => c.key === `POST ${SLACK_URL}/v1/slack/install/finish`)).toBe(false)
    })

    it('a return for a plugin that is not configured is dropped', async () => {
      await signIn(base())
      P.captureReturn({ search: '?plugin=nope&result=cancelled', pathname: '/', hash: '' }, { replaceState: vi.fn() })
      show([SLACK_URL])
      expect(await screen.findByText('Slack')).toBeTruthy()
      await waitFor(() => expect(P.heldReturn()).toBeNull())
    })

    it('asks before it reuses an existing member; Confirm goes on, Discard stops', async () => {
      const calls = await signIn(base({
        'GET /api/v1/tenant/members': [200, { members: [{ username: 'acme.slack-bridge-acme', kind: 'service', is_admin: false }] }],
        'POST /api/v1/tenant/enroll-tokens': [200, { enroll_url: 'https://dir.example.com/enroll#en_abc', token: 'en_abc' }],
        [`POST ${SLACK_URL}/v1/slack/install`]: [200, { authorize_url: 'https://slack.com/oauth/v2/authorize?state=s' }],
      }))
      show([SLACK_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      fireEvent.click(await screen.findByRole('button', { name: 'Add to Slack' }))
      expect(await screen.findByText('Use the existing member acme.slack-bridge-acme for Slack?')).toBeTruthy()
      fireEvent.click(screen.getByRole('button', { name: 'Discard' }))
      expect((await screen.findByRole('alert')).textContent).toMatch(/not used/)
      expect(calls.some((c) => c.key === 'POST /api/v1/tenant/enroll-tokens')).toBe(false)
      fireEvent.click(screen.getByRole('button', { name: 'Add to Slack' }))
      await screen.findByText('Use the existing member acme.slack-bridge-acme for Slack?')
      fireEvent.click(screen.getByRole('button', { name: 'Confirm' }))
      await waitFor(() => expect(to).toHaveBeenCalled())
      expect(calls.find((c) => c.key === 'POST /api/v1/tenant/enroll-tokens').body).toMatchObject({ username: 'acme.slack-bridge-acme' })
    })
  })

  describe('B4: the channel picker, by id', () => {
    const connected = (over = {}) => base({
      [`GET ${CHAT_URL}/v1/chat`]: [200, { connected: true, team_name: 'acme.chat.example.com', links: [] }],
      'GET /api/v1/tenant/members': [200, { members: [{ username: 'acme.bridge-acme', kind: 'service', is_admin: false }] }],
      'POST /api/v1/tenant/grants': [200, {}],
      [`POST ${CHAT_URL}/v1/chat/links`]: [200, { state: 'running' }],
      ...over,
    })

    it('the option value is the namespace id; the plugin gets the name and the id; the grant is by id', async () => {
      const calls = await signIn(connected())
      show([CHAT_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      const opt = await screen.findByRole('option', { name: 'support' })
      expect(opt.value).toBe('ns-1')
      await screen.findByRole('option', { name: '#support' })
      const [channel, room] = screen.getAllByRole('combobox')
      fireEvent.change(channel, { target: { value: 'ns-1' } })
      fireEvent.change(room, { target: { value: 'C1' } })
      fireEvent.click(screen.getByRole('button', { name: 'Show a channel' }))
      await waitFor(() => expect(calls.some((c) => c.key === `POST ${CHAT_URL}/v1/chat/links`)).toBe(true))
      expect(calls.find((c) => c.key === `POST ${CHAT_URL}/v1/chat/links`).body).toEqual({ conversation: 'support', conversation_id: 'ns-1', channel: 'C1' })
      expect(calls.find((c) => c.key === 'POST /api/v1/tenant/grants').body).toEqual({ username: 'acme.bridge-acme', namespace: 'ns-1', access: 'write' })
    })

    it('the gateway shape (conversation_id as its own field): two pickers, and the id is sent', async () => {
      const calls = await signIn(base({
        [`GET ${SLACK_URL}/v1/plugin`]: [200, HOSTED_ID_FIELD],
        [`GET ${SLACK_URL}/v1/slack`]: [200, { connected: true, team_name: 'acme.slack.com', links: [] }],
        'GET /api/v1/tenant/members': [200, { members: [{ username: 'acme.slack-bridge-acme', kind: 'service', is_admin: false }] }],
        'POST /api/v1/tenant/grants': [200, {}],
        [`POST ${SLACK_URL}/v1/slack/links`]: [200, { state: 'running' }],
      }))
      show([SLACK_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      await screen.findByRole('option', { name: 'support' })
      await screen.findByRole('option', { name: '#support' })
      const selects = screen.getAllByRole('combobox')
      expect(selects.length).toBe(2)
      fireEvent.change(selects[0], { target: { value: 'ns-1' } })
      fireEvent.change(selects[1], { target: { value: 'C1' } })
      fireEvent.click(screen.getByRole('button', { name: 'Show a channel' }))
      await waitFor(() => expect(calls.some((c) => c.key === `POST ${SLACK_URL}/v1/slack/links`)).toBe(true))
      expect(calls.find((c) => c.key === `POST ${SLACK_URL}/v1/slack/links`).body).toEqual({ conversation: 'support', conversation_id: 'ns-1', channel: 'C1' })
    })

    it('searches the channels on the server, and pages past the first page', async () => {
      const page = (q, offset) => Array.from({ length: offset === 0 ? 50 : 3 }, (_, i) => ns(`ns-${q}-${offset + i}`, `${q || 'chan'}-${offset + i}`))
      const calls = await signIn(connected({
        'GET /api/v1/cluster/namespaces': (init, url) => { const u = new URL(url, 'http://x'); return [200, { namespaces: page(u.searchParams.get('q'), Number(u.searchParams.get('offset'))) }] },
      }))
      show([CHAT_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      await screen.findByRole('option', { name: 'chan-0' })
      fireEvent.click(screen.getByRole('button', { name: 'More channels' }))
      await screen.findByRole('option', { name: 'chan-52' })
      expect(calls.some((c) => c.key === 'GET /api/v1/cluster/namespaces' && /offset=50/.test(c.url))).toBe(true)
      fireEvent.change(screen.getByLabelText(/^Find a channel/), { target: { value: 'ops' } })
      await screen.findByRole('option', { name: 'ops-0' })
      expect(calls.some((c) => /q=ops/.test(c.url))).toBe(true)
    })
  })

  describe('C8', () => {
    it('a description that fails on the page shows an error, not Loading forever', async () => {
      await signIn(base({ [`GET ${CHAT_URL}/v1/plugin`]: [500, { error: 'boom' }] }))
      render(<ThemeProvider theme={defaultTheme}><PluginScreen entry={entry(CHAT_URL)} onBack={() => {}} log={log} ret={null} /></ThemeProvider>)
      expect(await screen.findByText(/This plugin could not be read/)).toBeTruthy()
      expect(screen.queryByText('Loading…')).toBeNull()
    })

    it('the busy state is reset on pageshow (back from the authorize page)', async () => {
      await signIn(base({
        'POST /api/v1/tenant/members': [200, { username: 'acme.slack-bridge-acme' }],
        'POST /api/v1/tenant/enroll-tokens': [200, { enroll_url: 'https://dir.example.com/enroll#en_abc' }],
        [`POST ${SLACK_URL}/v1/slack/install`]: [200, { authorize_url: 'https://slack.com/oauth/v2/authorize?state=s' }],
      }))
      show([SLACK_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      fireEvent.click(await screen.findByRole('button', { name: 'Add to Slack' }))
      await waitFor(() => expect(to).toHaveBeenCalled())
      expect(screen.getByRole('button', { name: 'Add to Slack' }).disabled).toBe(true)
      act(() => { window.dispatchEvent(Object.assign(new Event('pageshow'), { persisted: true })) })
      await waitFor(() => expect(screen.getByRole('button', { name: 'Add to Slack' }).disabled).toBe(false))
    })

    it('an install plus a top-level connect with no advanced shows both', async () => {
      const both = { ...CHAT, install: HOSTED.install }
      await signIn(base({ [`GET ${CHAT_URL}/v1/plugin`]: [200, both] }))
      show([CHAT_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      expect(await screen.findByRole('button', { name: 'Add to Slack' })).toBeTruthy()
      expect(screen.getByRole('button', { name: 'Connect' })).toBeTruthy()
      expect(screen.getByLabelText(/^Bot token/)).toBeTruthy()
    })

    it('secret inputs turn autocomplete off', async () => {
      await signIn(base())
      show([CHAT_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      const input = await screen.findByLabelText(/^Bot token/)
      expect(input.type).toBe('password')
      expect(input.getAttribute('autocomplete')).toBe('off')
    })

    it('the page shows the plugin host, and the install help from the description', async () => {
      await signIn(base())
      show([SLACK_URL])
      fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
      await screen.findByRole('button', { name: 'Add to Slack' })
      expect(screen.getAllByText('slack-gw.example.com').length).toBeGreaterThan(0)
      expect(screen.getByText(HOSTED.install.help)).toBeTruthy()
    })
  })
})

describe('Plugins page: a link whose channel ID the plugin does not give', () => {
  beforeEach(() => { signOut(); clear(); log.mockClear(); P.clearReturn(); P.clearPending?.() })
  afterEach(cleanup)
  const member = 'acme.bridge-acme'
  const open = async (over = {}, link = {}) => {
    let state = { connected: true, team_name: 'acme.chat.example.com', links: [{ conversation: 'support', channel: 'C1', channel_name: '#support', state: 'running', ...link }] }
    const calls = await signIn(base({
      [`GET ${CHAT_URL}/v1/chat`]: () => [200, state],
      'GET /api/v1/tenant/members': [200, { members: [{ username: member, kind: 'service' }] }],
      'GET /api/v1/cluster/namespaces/ns-2': [200, ns('ns-2', 'support')],
      'GET /api/v1/tenant/grants': [200, { grants: [{ username: member, namespace: 'ns-2', access: 'write', source: 'direct' }] }],
      [`DELETE ${CHAT_URL}/v1/chat/links/support`]: () => { state = { ...state, links: [] }; return [204, null] },
      [`DELETE ${CHAT_URL}/v1/chat`]: () => { state = { connected: false }; return [204, null] },
      ...over,
    }))
    show([CHAT_URL])
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    await screen.findByText('support → #support')
    return calls
  }
  const accept = () => fireEvent.click(screen.getByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))
  const kept = async (calls) => {
    await waitFor(() => expect(screen.queryByText('support → #support')).toBeNull())
    expect(screen.getByText(/still has write access to: support \(ns-2\)/)).toBeTruthy() // the words stay after the new read
    expect(calls.some((c) => c.key === 'DELETE /api/v1/tenant/grants')).toBe(false)
  }

  it('Stop showing: the link goes from the list, the grant stays, the page says where, and the log has a line', async () => {
    const calls = await open()
    fireEvent.click(screen.getByRole('button', { name: 'Stop showing' }))
    expect(screen.getByText(/does not say which channel it is on, so the access stays/)).toBeTruthy()
    accept()
    expect(await screen.findByText(/^The link is removed, but check the access in Grants\./)).toBeTruthy()
    await kept(calls)
    expect(log).toHaveBeenCalledWith(expect.stringMatching(/link removed; check the plugin's access in Grants/))
  })

  it('F9: an administrator whose sign-in has no manage reads that the check is partial', async () => {
    await open({
      'POST /auth/token': [200, { token: 'acting-token', tenant: 'acme', memberships: ['acme'], claims: { sub: 'alice', tenant: 'acme', is_admin: true, caps: ['read', 'write', 'own'] }, expires_in: 900 }],
      'GET /api/v1/tenant/grants': [200, { grants: [] }],
    })
    fireEvent.click(screen.getByRole('button', { name: 'Stop showing' }))
    accept()
    expect(await screen.findByText(/Your sign-in shows only a part of the grants/)).toBeTruthy()
  })

  it('N18b: a link with an ID: the question says that the access is taken back, and it is', async () => {
    const calls = await open({ 'DELETE /api/v1/tenant/grants': [200, {}] }, { conversation_id: 'ns-2' })
    fireEvent.click(screen.getByRole('button', { name: 'Stop showing' }))
    expect(screen.getByText(/access given to the plugin for it is taken back when no other link uses the channel/)).toBeTruthy()
    accept()
    await waitFor(() => expect(calls.some((c) => c.key === 'DELETE /api/v1/tenant/grants' && c.url.includes('namespace=ns-2'))).toBe(true))
    await waitFor(() => expect(screen.queryByText('support → #support')).toBeNull())
    expect(screen.queryByText(/check the access in Grants/)).toBeNull()
  })

  it('N3: the page reads the links again after the unlink: a link made in another tab keeps its access', async () => {
    let unlinked = false
    const one = { conversation: 'support', conversation_id: 'ns-2', channel: 'C1', channel_name: '#support', state: 'running' }
    const calls = await open({
      [`GET ${CHAT_URL}/v1/chat`]: () => [200, { connected: true, team_name: 'acme.chat.example.com', links: unlinked ? [{ ...one, channel: 'C2', channel_name: '#help' }] : [one] }],
      [`DELETE ${CHAT_URL}/v1/chat/links/support`]: () => { unlinked = true; return [204, null] },
      'DELETE /api/v1/tenant/grants': [200, {}],
    })
    fireEvent.click(screen.getByRole('button', { name: 'Stop showing' }))
    accept()
    expect(await screen.findByText('support → #help')).toBeTruthy()
    await waitFor(() => expect(log).toHaveBeenCalledWith(expect.stringMatching(/link removed$/)))
    expect(calls.some((c) => c.key === 'DELETE /api/v1/tenant/grants')).toBe(false)
  })

  it('N3: Disconnect takes back the access of a link that another tab made', async () => {
    const one = { conversation: 'support', conversation_id: 'ns-2', channel: 'C1', channel_name: '#support', state: 'running' }
    let state = { connected: true, team_name: 'acme.chat.example.com', links: [one] }
    const calls = await open({
      [`GET ${CHAT_URL}/v1/chat`]: () => [200, state],
      [`DELETE ${CHAT_URL}/v1/chat`]: () => { state = { connected: false }; return [204, null] },
      'GET /api/v1/tenant/grants': (init, url) => [200, { grants: ['ns-2', 'ns-9'].filter((id) => url.includes('namespace=' + id)).map((namespace) => ({ username: member, namespace, access: 'write', source: 'direct' })) }],
      'DELETE /api/v1/tenant/grants': [200, {}],
    })
    state = { ...state, links: [one, { conversation: 'ops', conversation_id: 'ns-9', channel: 'C2', state: 'running' }] } // the other tab
    fireEvent.click(screen.getByRole('button', { name: 'Disconnect' }))
    accept()
    const back = () => calls.filter((c) => c.key === 'DELETE /api/v1/tenant/grants').map((c) => new URL(c.url, 'http://x').searchParams.get('namespace'))
    await waitFor(() => expect(back()).toEqual(['ns-2', 'ns-9']))
  })

  it('F4: Disconnect: the page shows the plugin as disconnected, with the words, and the log has a line', async () => {
    const calls = await open()
    fireEvent.click(screen.getByRole('button', { name: 'Disconnect' }))
    accept()
    expect(await screen.findByText(/^Disconnected, but check the access in Grants\./)).toBeTruthy()
    await kept(calls)
    expect(screen.queryByRole('button', { name: 'Disconnect' })).toBeNull()
    expect(log).toHaveBeenCalledWith(expect.stringMatching(/disconnected; check the plugin's access in Grants/))
  })
})
