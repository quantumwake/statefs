import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, within } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import Plugins from './Plugins'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { TALK, HOSTED } from '../../test/pluginFixtures'

const URL_ = 'https://slack-gw.example.com'
const PERMS = `${URL_}/v1/slack/links/01ABC/permissions`

function network(routes) {
  const calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const key = `${init.method || 'GET'} ${String(url)}`
    calls.push({ key, init, body: init.body ? JSON.parse(init.body) : undefined })
    const r = routes[key] ?? routes[key.split('?')[0]]
    const hit = typeof r === 'function' ? r(init) : r
    const [status, body] = hit || [404, { error: 'not found', code: 'not_found' }]
    return { ok: status < 300, status, json: async () => body }
  })
  return calls
}
const sel = (slack_user, name, member, connected) => ({ slack_user, name, member, connected })
const base = (over = {}) => ({
  'POST /auth/token': [200, { token: 'acting-token', tenant: 'acme', memberships: ['acme'], claims: { sub: 'alice', tenant: 'acme', is_admin: true } }],
  [`GET ${URL_}/v1/plugin`]: [200, TALK],
  [`GET ${URL_}/v1/slack`]: [200, { connected: true, team_name: 'Acme', links: [{ conversation: '01ABC', conversation_name: 'support', channel: 'C1', channel_name: '#support', state: 'connected' }] }],
  [`GET ${URL_}/v1/slack/channels`]: [200, []],
  [`GET ${URL_}/v1/slack/people`]: [200, [{ slack_user: 'U1', name: 'Dana', member: 'dana', connected_at: '2026-12-13T10:00:00Z' }]],
  [`DELETE ${URL_}/v1/slack/people/U1`]: [204, null],
  [`GET ${PERMS}`]: [200, { talk: { mode: 'selected', users: [sel('U1', 'Dana', 'dana', 'dana'), sel('U2', 'Eve', 'eve', 'mallory'), sel('U3', 'Ann', null, null)], changed_by: 'alice', changed_at: '2026-12-13T10:00:00Z' } }],
  [`PUT ${PERMS}`]: [200, {}],
  [`GET ${URL_}/v1/slack/users?q=bo`]: [200, [{ slack_user: 'U4', name: 'Bob', member: 'bob' }]],
  'GET /api/v1/tenant/members': [200, { members: [] }],
  'GET /api/v1/cluster/namespaces': [200, { namespaces: [] }],
  ...over,
})
const log = vi.fn()
const open = async () => {
  render(<ThemeProvider theme={defaultTheme}><Plugins ctx={{ log }} config={{ plugins: [URL_] }} /></ThemeProvider>)
  fireEvent.click(await screen.findByRole('button', { name: 'Open' }))
}

describe('Plugins page: people and permissions (version 3)', () => {
  beforeEach(() => { signOut(); clear(); log.mockClear() })
  afterEach(cleanup)
  const signIn = async (routes) => { const calls = network(routes); await api.login('alice', 'demo', 'acme'); return calls }

  it('shows nothing new for a version 2 plugin', async () => {
    await signIn(base({ [`GET ${URL_}/v1/plugin`]: [200, HOSTED] }))
    await open()
    expect(await screen.findByText('support → #support')).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Permissions' })).toBeNull()
    expect(screen.queryByText(/^People/)).toBeNull()
  })

  it('a link shows its Talk setting and the state of each selected person', async () => {
    await signIn(base())
    await open()
    fireEvent.click(await screen.findByRole('button', { name: 'Permissions' }))
    expect(await screen.findByText('Waiting: not connected')).toBeTruthy()
    expect(screen.getByText('Active')).toBeTruthy()
    expect(screen.getByText('Not active: select again')).toBeTruthy()
    expect(screen.getByText(/Changed by alice/)).toBeTruthy()
  })

  it('a save sends each pair back as it came; only Select again changes the member', async () => {
    const calls = await signIn(base())
    await open()
    fireEvent.click(await screen.findByRole('button', { name: 'Permissions' }))
    await screen.findByText('Active')
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await screen.findByText('Saved.')
    const first = calls.filter((c) => c.key === `PUT ${PERMS}`)[0].body
    expect(first).toEqual({ talk: { mode: 'selected', users: [{ slack_user: 'U1', member: 'dana' }, { slack_user: 'U2', member: 'eve' }, { slack_user: 'U3', member: null }] } })
    fireEvent.click(screen.getByRole('button', { name: 'Select again (mallory)' }))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await vi.waitFor(() => expect(calls.filter((c) => c.key === `PUT ${PERMS}`)).toHaveLength(2))
    expect(calls.filter((c) => c.key === `PUT ${PERMS}`)[1].body.talk.users[1]).toEqual({ slack_user: 'U2', member: 'mallory' })
  })

  it('selects a person from the search', async () => {
    const calls = await signIn(base())
    await open()
    fireEvent.click(await screen.findByRole('button', { name: 'Permissions' }))
    await screen.findByText('Active')
    fireEvent.change(screen.getByLabelText(/^Find a person/), { target: { value: 'bo' } })
    fireEvent.click(await screen.findByRole('button', { name: 'Select' }))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await vi.waitFor(() => expect(calls.some((c) => c.key === `PUT ${PERMS}`)).toBe(true))
    expect(calls.find((c) => c.key === `PUT ${PERMS}`).body.talk.users.at(-1)).toEqual({ slack_user: 'U4', member: 'bob' })
  })

  it('a changed selection is refused in words, and the settings are read again', async () => {
    const calls = await signIn(base({ [`PUT ${PERMS}`]: [409, { error: 'changed', code: 'selection_changed' }] }))
    await open()
    fireEvent.click(await screen.findByRole('button', { name: 'Permissions' }))
    await screen.findByText('Active')
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(await screen.findByText(/connected to another account while you edited/)).toBeTruthy()
    expect(calls.filter((c) => c.key === `GET ${PERMS}`)).toHaveLength(2)
  })

  it('lists the people and removes one after the admin confirms', async () => {
    const calls = await signIn(base())
    await open()
    expect(await screen.findByText('People · 1')).toBeTruthy()
    const row = screen.getByText('U1').closest('div.flex')
    fireEvent.click(within(row).getByRole('button', { name: 'Remove' }))
    expect(calls.some((c) => c.key.startsWith('DELETE'))).toBe(false)
    fireEvent.click(await screen.findByRole('button', { name: /^(OK|Accept|Confirm|Yes)$/i }))
    await vi.waitFor(() => expect(calls.some((c) => c.key === `DELETE ${URL_}/v1/slack/people/U1`)).toBe(true))
  })
})
