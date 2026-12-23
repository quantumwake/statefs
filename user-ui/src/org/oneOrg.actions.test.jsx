// Every action of many steps, with a switch of the organization in the middle:
// the rest must not run in the new organization, and the person must read which
// steps are done. The directory answers each call at once; just before it
// answers the call named by `moveAt`, the person is in the other organization.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, act } from '@testing-library/react'
import { useState } from 'react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, session, signOut } from '../api'
import { clear } from '../lib/cache'
import * as P from '../lib/plugins'
import Stopped from '../ui/Stopped'
import { CHAT, HOSTED, POSTS } from '../test/pluginFixtures'
import { NewNamespaceDialog } from './dialogs/dialogs'
import { GrantDialog } from './dialogs/GrantDialog'
import { TeamSeatDialog } from './dialogs/TeamDialogs'
import Plugins from './pages/Plugins'
import { accept } from '../test/confirm'

const CHAT_URL = 'https://chat-gw.example.com'
const SLACK_URL = 'https://slack-gw.example.com'
const PEOPLE = [
  { id: 'm-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' },
  { id: 'm-bob', username: 'bob', kind: 'person', display_name: 'Bob Stone' },
  { id: 'm-carol', username: 'carol', kind: 'person', display_name: 'Carol Diaz' },
]
const TALK = { namespace: 'n-talk', display_name: 'talk', owner_membership_id: 'm-alice', scope: { kind: 'conversation', mode: 'shared' } }
const claims = (tenant, sub) => ({ sub, tenant, membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] })

let calls, moveAt, leave, retick
const log = vi.fn()

function network(routes) {
  calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const key = `${init.method || 'GET'} ${String(url).split('?')[0]}`
    if (key === 'POST /auth/token') {
      const { tenant, username } = JSON.parse(init.body)
      return { ok: true, status: 200, json: async () => ({ token: 'tok-' + tenant, tenant, memberships: ['acme', 'lab'], claims: claims(tenant, username) }) }
    }
    calls.push({ key, org: (init.headers?.Authorization || '').replace('Bearer tok-', '') })
    if (key === moveAt) { moveAt = ''; await leave() }
    if (routes[key] === 'lost') throw new TypeError('Failed to fetch')
    const hit = typeof routes[key] === 'function' ? routes[key](init) : routes[key]
    const [status, body] = hit || (init.method && init.method !== 'GET' ? [200, {}] : [200, { members: [], namespaces: [], grants: [], items: [] }])
    return { ok: status < 300, status, json: async () => body }
  })
}

// The console in short: the screens of one organization go when it changes.
function Shell({ children }) {
  const [, tick] = useState(0)
  retick = () => act(async () => tick((n) => n + 1))
  return <ThemeProvider theme={defaultTheme}>{session.tenant() === 'acme' && children}<Stopped /></ThemeProvider>
}
const show = async (el, routes = {}) => { network(routes); await api.login('alice', 'x', 'acme'); render(<Shell>{el}</Shell>) }
const toLab = async () => { await api.switchTenant('lab'); await retick() }
const click = (name) => fireEvent.click(screen.getByRole('button', { name }))
const changes = () => calls.filter((c) => !c.key.startsWith('GET')).map((c) => `${c.org}: ${c.key}`)
// stopped: the dialog that stays, and nothing written in the other organization.
const listed = (name) => { const l = screen.queryByRole('list', { name }); return l ? [...l.children].map((x) => x.textContent) : [] }
const stopped = async (title, steps, unclear = []) => {
  expect(await screen.findByText('An action stopped')).toBeTruthy()
  const text = screen.getByRole('dialog').textContent
  expect(text).toContain(`${title} did not finish, because you left acme while it ran.`)
  expect(listed(/^These steps are done in acme/)).toEqual(steps)
  expect(listed(/^It is not known/)).toEqual(unclear)
  expect(text.includes('Nothing was changed.')).toBe(!steps.length && !unclear.length)
  await act(async () => { await new Promise((r) => setTimeout(r, 20)) })
  expect(changes().filter((c) => !c.startsWith('acme:'))).toEqual([])
  expect(session.tenant()).toBe('lab')
}

beforeEach(() => { signOut(); clear(); log.mockClear(); moveAt = ''; leave = toLab; P.clearReturn(); P.clearPending() })
afterEach(cleanup)

describe('a new namespace', () => {
  const CREATE = 'POST /api/v1/cluster/namespaces'
  const LIMITS = 'PUT /api/v1/cluster/namespaces/n1/allowed-kinds'
  const start = async ({ limits, routes = {} }) => {
    const p = { onClose: vi.fn(), onDone: vi.fn() }
    await show(<NewNamespaceDialog open members={PEOPLE} log={log} {...p} />, { [CREATE]: [200, { namespace: 'n1' }], ...routes })
    fireEvent.click(screen.getByText('Conversation channel'))
    fireEvent.change(screen.getByPlaceholderText('design-review'), { target: { value: 'talk' } })
    fireEvent.change(screen.getByRole('dialog').querySelector('select'), { target: { value: 'write' } })
    if (limits) fireEvent.click(screen.getByRole('switch'))
  }

  it('runs to its end when nobody moves, and no stop shows', async () => {
    await start({ limits: true })
    click('Create')
    await waitFor(() => expect(changes()).toHaveLength(4))
    expect(changes()).toEqual([`acme: ${CREATE}`, `acme: ${LIMITS}`, 'acme: POST /api/v1/tenant/grants', 'acme: POST /api/v1/tenant/grants'])
    expect(screen.queryByText('An action stopped')).toBeNull()
  })

  it('a switch during the create: no limits and no grants in the new organization', async () => {
    await start({ limits: true })
    moveAt = CREATE
    click('Create')
    await stopped('Creating talk', ['“talk” was created'])
    expect(changes()).toEqual([`acme: ${CREATE}`])
  })

  it('a switch during the limits: nothing is shared', async () => {
    await start({ limits: true })
    moveAt = LIMITS
    click('Create')
    await stopped('Creating talk', ['“talk” was created', 'The limits of talk were set'])
  })

  it('a switch during the sharing: the rest is not shared', async () => {
    await start({ limits: false })
    moveAt = 'POST /api/v1/tenant/grants'
    click('Create')
    await stopped('Creating talk', ['“talk” was created', 'Bob Stone got write access to talk'])
    expect(log).not.toHaveBeenCalledWith(expect.stringMatching(/shared with/))
  })

  it('a new try of the limits, with a switch during it: nothing is shared', async () => {
    let tries = 0
    await start({ limits: true, routes: { [LIMITS]: () => (++tries === 1 ? [500, { error: 'boom' }] : [200, {}]) } })
    click('Create')
    await screen.findByText('“talk” exists, but it has no limits yet.')
    moveAt = LIMITS
    click('Try again')
    await stopped('Creating talk', ['The limits of talk were set'])
    expect(changes()).toEqual([`acme: ${CREATE}`, `acme: ${LIMITS}`, `acme: ${LIMITS}`])
  })

  it('the dialog stays until it is closed', async () => {
    await start({ limits: false })
    moveAt = CREATE
    click('Create')
    await stopped('Creating talk', ['“talk” was created'])
    fireEvent.click(screen.getByText('Close')) // the word, not the cross of the dialog
    expect(screen.queryByText('An action stopped')).toBeNull()
  })

  it('a sign-out in the middle: the rest does not run, and the next person sees nothing of it', async () => {
    await start({ limits: false })
    leave = async () => { signOut(); await retick() }
    moveAt = CREATE
    click('Create')
    await act(async () => { await new Promise((r) => setTimeout(r, 20)) })
    expect(changes()).toEqual([`acme: ${CREATE}`])
    expect(screen.queryByText('An action stopped')).toBeNull()
  })

  it('a stop that shows goes with a sign-out', async () => {
    await start({ limits: false })
    moveAt = CREATE
    click('Create')
    await stopped('Creating talk', ['“talk” was created'])
    signOut(); await retick()
    expect(screen.queryByText('An action stopped')).toBeNull()
  })
})

describe('access for several accounts, and seats for a team', () => {
  const GRANT = 'POST /api/v1/tenant/grants'
  const share = async (routes = {}) => {
    const f = { onClose: vi.fn(), onDone: vi.fn() }
    await show(<GrantDialog target={{ kind: 'grant', username: '', namespace: 'n-talk', label: 'talk' }} members={PEOPLE} log={log} {...f} />, { 'GET /api/v1/cluster/namespaces/n-talk': [200, TALK], ...routes })
    for (const n of [/^Bob Stone/, /^Carol Diaz/]) fireEvent.click(await screen.findByRole('checkbox', { name: n }))
    click('Next')
    await waitFor(() => expect(screen.getByRole('button', { name: 'Save' }).disabled).toBe(false))
    moveAt = GRANT
    click('Save')
  }

  it('to lab and back to acme between two steps: the second does not run', async () => {
    leave = async () => { await toLab(); await api.switchTenant('acme') }
    await share()
    expect(await screen.findByText('An action stopped')).toBeTruthy()
    expect(session.tenant()).toBe('acme')
    expect(listed(/^These steps are done in acme/)).toEqual(['Bob Stone got read access to talk'])
    expect(screen.getByRole('dialog').textContent).toContain('Do the rest in acme.')
    expect(changes()).toHaveLength(1)
  })

  it('another person signs in to the same organization between two steps: the second does not run as them, and they see nothing', async () => {
    leave = async () => { signOut(); await retick(); await api.login('bob', 'x', 'acme') }
    await share()
    await act(async () => { await new Promise((r) => setTimeout(r, 30)) })
    expect(session.username()).toBe('bob')
    expect(changes()).toHaveLength(1)
    expect(screen.queryByText('An action stopped')).toBeNull()
  })

  it.each([['the connection drops', 'lost'], ['a proxy gives up', [504, null]]])('a step with no answer (%s) is shown as not known', async (_name, res) => {
    await share({ [GRANT]: res })
    await stopped('Sharing talk', [], ['Bob Stone got read access to talk'])
    expect(changes()).toHaveLength(1)
  })

  it('a step that the directory refuses is not shown as done or not known', async () => {
    await share({ [GRANT]: [403, { error: 'no' }] })
    await stopped('Sharing talk', [])
  })

  it('a grant for two accounts: the second is not saved', async () => {
    await share()
    await stopped('Sharing talk', ['Bob Stone got read access to talk'])
    expect(changes()).toHaveLength(1)
    expect(log).not.toHaveBeenCalledWith(expect.stringMatching(/failed/))
  })

  it('two seats for a team: the second is not added', async () => {
    const f = { onClose: vi.fn(), onDone: vi.fn() }
    await show(<TeamSeatDialog target={{ team: 'writers' }} team={{ name: 'writers', seats: [], grants: [] }} people={PEOPLE} log={log} {...f} />)
    for (const n of [/^Bob Stone/, /^Carol Diaz/]) fireEvent.click(screen.getByRole('checkbox', { name: n }))
    moveAt = 'PUT /api/v1/tenant/teams/writers/members/bob'
    click(/^Add/)
    await stopped('Adding members to writers', ['Bob Stone was added to team writers'])
    expect(changes()).toHaveLength(1)
    expect(log).not.toHaveBeenCalledWith(expect.stringMatching(/failed/))
  })
})

describe('a plugin', () => {
  const MEMBER = 'acme.bridge-acme'
  const LINK = { conversation: 'support', conversation_id: 'ns-1', channel: 'C1', channel_name: '#support', state: 'running' }
  const ENROLL = { 'POST /api/v1/tenant/enroll-tokens': [200, { enroll_url: 'https://dir.example.com/enroll#en_abc', token: 'en_abc' }] }
  const open = async (url, desc, routes) => {
    await show(<Plugins ctx={{ log }} config={{ plugins: [url] }} />, { [`GET ${url}/v1/plugin`]: [200, desc], ...routes })
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
  }
  const linked = (links) => ({
    [`GET ${CHAT_URL}/v1/chat`]: [200, { connected: true, team_name: 'Acme', links }],
    [`GET ${CHAT_URL}/v1/chat/rooms`]: [200, [{ id: 'C1', name: '#support', member: true }]],
    'GET /api/v1/cluster/namespaces': [200, { namespaces: [{ namespace: 'ns-1', display_name: 'support', scope: { kind: 'conversation', mode: 'shared' } }] }],
    'GET /api/v1/tenant/members': [200, { members: [{ username: MEMBER, kind: 'service' }] }],
  })

  it('connect: a switch while the member is added: no enrollment, no call to the plugin', async () => {
    await open(CHAT_URL, CHAT, { ...ENROLL, [`GET ${CHAT_URL}/v1/chat`]: [200, { connected: false }], 'POST /api/v1/tenant/members': [200, { username: MEMBER }] })
    await screen.findByText('Create the chat app')
    fireEvent.change(screen.getByLabelText(/^Bot token/), { target: { value: 'xoxb-SECRET-1' } })
    fireEvent.change(screen.getByLabelText(/^App-level token/), { target: { value: 'xapp-SECRET-2' } })
    moveAt = 'POST /api/v1/tenant/members'
    click('Connect')
    await stopped('Connecting Chat gateway', [`The member ${MEMBER} was added`])
    expect(changes()).toHaveLength(1)
  })

  describe('an install', () => {
    let to
    beforeEach(() => { to = vi.spyOn(P.nav, 'to').mockImplementation(() => {}) })
    afterEach(() => to.mockRestore())
    const routes = {
      ...ENROLL,
      [`GET ${SLACK_URL}/v1/slack`]: [200, { connected: false }],
      'POST /api/v1/tenant/members': [200, { username: 'acme.slack-bridge-acme' }],
      [`POST ${SLACK_URL}/v1/slack/install`]: [200, { authorize_url: 'https://slack.com/oauth/v2/authorize?state=s' }],
      [`POST ${SLACK_URL}/v1/slack/install/finish`]: [500, { error: 'boom' }],
    }

    it('a switch during the last call: this tab does not leave the new organization', async () => {
      await open(SLACK_URL, HOSTED, routes)
      await screen.findByRole('button', { name: 'Add to Slack' })
      moveAt = `POST ${SLACK_URL}/v1/slack/install`
      click('Add to Slack')
      await stopped('Installing Slack', ['The member acme.slack-bridge-acme was added', 'An enrollment URL was made for acme.slack-bridge-acme. It expires if it is not used', 'Slack started the install'])
      expect(to).not.toHaveBeenCalled()
      expect(P.heldPending('slack')).toBeNull()
    })

    it('a switch while a finish fails: the enrollment is not revoked in the new organization', async () => {
      network({ ...routes, [`GET ${SLACK_URL}/v1/plugin`]: [200, HOSTED] })
      await api.login('alice', 'x', 'acme')
      P.holdPending({ plugin: 'slack', url: SLACK_URL, tenant: 'acme', enroll_token: 'en_held' })
      P.captureReturn({ search: '?plugin=slack&finish=h_1', pathname: '/', hash: '' }, { replaceState: () => {} })
      moveAt = `POST ${SLACK_URL}/v1/slack/install/finish`
      render(<Shell><Plugins ctx={{ log }} config={{ plugins: [SLACK_URL] }} /></Shell>)
      await stopped('Finishing the install of Slack', [])
    })
  })

  it('a link: a switch during the grant: the plugin is not called', async () => {
    await open(CHAT_URL, CHAT, linked([]))
    await screen.findByRole('option', { name: 'support' })
    await screen.findByRole('option', { name: '#support' })
    const [channel, room] = screen.getAllByRole('combobox')
    fireEvent.change(channel, { target: { value: 'ns-1' } })
    fireEvent.change(room, { target: { value: 'C1' } })
    moveAt = 'POST /api/v1/tenant/grants'
    click('Show a channel')
    await stopped('Adding a link to Chat gateway', [`${MEMBER} got write access to support`])
    expect(changes()).toHaveLength(1)
  })

  it('a link: the plugin refuses it after the switch: the grant is not undone in the new organization', async () => {
    await open(CHAT_URL, CHAT, { ...linked([]), [`POST ${CHAT_URL}/v1/chat/links`]: [500, { error: 'boom' }] })
    await screen.findByRole('option', { name: 'support' })
    await screen.findByRole('option', { name: '#support' })
    const [channel, room] = screen.getAllByRole('combobox')
    fireEvent.change(channel, { target: { value: 'ns-1' } })
    fireEvent.change(room, { target: { value: 'C1' } })
    moveAt = `POST ${CHAT_URL}/v1/chat/links`
    click('Show a channel')
    await stopped('Adding a link to Chat gateway', [`${MEMBER} got write access to support`])
    expect(changes()).toHaveLength(2) // the grant, and the link that the plugin refused
  })

  it('a link: a switch while the member is read: nothing changes', async () => {
    await open(CHAT_URL, CHAT, linked([]))
    await screen.findByRole('option', { name: 'support' })
    await screen.findByRole('option', { name: '#support' })
    const [channel, room] = screen.getAllByRole('combobox')
    fireEvent.change(channel, { target: { value: 'ns-1' } })
    fireEvent.change(room, { target: { value: 'C1' } })
    moveAt = 'GET /api/v1/tenant/members'
    click('Show a channel')
    await stopped('Adding a link to Chat gateway', [])
    expect(screen.getByText(/Nothing was changed\./)).toBeTruthy()
    expect(changes()).toEqual([])
  })

  it('an unlink: a switch during the unlink: no grant is taken back', async () => {
    await open(CHAT_URL, CHAT, { ...linked([LINK]), [`DELETE ${CHAT_URL}/v1/chat/links/support`]: [204, null] })
    await screen.findByText('support → #support')
    click('Stop showing')
    moveAt = `DELETE ${CHAT_URL}/v1/chat/links/support`
    accept()
    await stopped('Removing a link of Chat gateway', ['Chat gateway removed the link'])
    expect(log).not.toHaveBeenCalled()
  })

  it('a disconnect: a switch during it: no grant is taken back', async () => {
    await open(CHAT_URL, CHAT, { ...linked([LINK]), [`DELETE ${CHAT_URL}/v1/chat`]: [204, null] })
    await screen.findByText('support → #support')
    click('Disconnect')
    moveAt = `DELETE ${CHAT_URL}/v1/chat`
    accept()
    await stopped('Disconnecting Chat gateway', ['Chat gateway was disconnected'])
  })

  it('the types of posts: the plugin answers "refused" after the switch: not known, not done', async () => {
    const state = [200, { connected: true, team_name: 'Acme', links: [{ ...LINK, kinds: [] }] }]
    await open(SLACK_URL, POSTS, { [`GET ${SLACK_URL}/v1/slack`]: state, [`POST ${SLACK_URL}/v1/slack/links`]: [200, { state: 'refused' }] })
    fireEvent.click(await screen.findByRole('button', { name: /^support → #support/ }))
    fireEvent.click(await screen.findByRole('checkbox', { name: 'Claims' }))
    moveAt = `POST ${SLACK_URL}/v1/slack/links`
    click('Save')
    await stopped('Saving the types of posts of support → #support', [], ['Slack saved the types of posts'])
  })

  it('the types of posts: a switch while the link is read again: nothing is saved', async () => {
    const state = [200, { connected: true, team_name: 'Acme', links: [{ ...LINK, kinds: [] }] }]
    await open(SLACK_URL, POSTS, { [`GET ${SLACK_URL}/v1/slack`]: state })
    fireEvent.click(await screen.findByRole('button', { name: /^support → #support/ }))
    fireEvent.click(await screen.findByRole('checkbox', { name: 'Claims' }))
    moveAt = `GET ${SLACK_URL}/v1/slack`
    click('Save')
    await stopped('Saving the types of posts of support → #support', [])
    expect(changes()).toEqual([])
  })
})
