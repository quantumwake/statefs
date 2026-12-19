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
  [`GET ${PERMS}`]: [200, { talk: { mode: 'selected', users: [sel('U1', 'Dana', 'dana', 'dana'), sel('U2', 'Eve', 'eve', 'mallory'), sel('U3', 'Ann', null, null)], changed_by: 'alice', changed_at: '2026-12-13T10:00:00Z' }, approve: { mode: 'selected', users: [sel('U1', 'Dana', 'dana', 'dana')] } }],
  [`PUT ${PERMS}`]: [200, {}],
  [`GET ${URL_}/v1/slack/links/01ABC/users?q=bo`]: [200, { users: [{ slack_user: 'U4', name: 'Bob', member: 'bob' }], loading: false }],
  'GET /api/v1/tenant/members': [200, { members: [] }],
  'GET /api/v1/cluster/namespaces': [200, { namespaces: [] }],
  ...over,
})
const log = vi.fn()
const open = async () => {
  render(<ThemeProvider theme={defaultTheme}><Plugins ctx={{ log }} config={{ plugins: [URL_] }} /></ThemeProvider>)
  fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
}

describe('Plugins page: people and permissions (version 3)', () => {
  beforeEach(() => { signOut(); clear(); log.mockClear() })
  afterEach(cleanup)
  const signIn = async (routes) => { const calls = network(routes); await api.login('alice', 'demo', 'acme'); return calls }

  it('shows nothing new for a version 2 plugin', async () => {
    await signIn(base({ [`GET ${URL_}/v1/plugin`]: [200, HOSTED] }))
    await open()
    expect(await screen.findByText('support → #support')).toBeTruthy()
    expect(screen.queryByRole('button', { name: /^support → #support/ })).toBeNull() // no permissions: a plain row, not a button
    expect(screen.queryByText(/^People/)).toBeNull()
  })

  const openGrid = async () => { await open(); fireEvent.click(await screen.findByRole('button', { name: /^support → #support/ })); await screen.findByRole('columnheader', { name: 'Talk' }) }
  const toggle = (name) => screen.getByRole('switch', { name })
  const isOn = (name) => toggle(name).getAttribute('aria-checked') === 'true'
  const puts = (calls) => calls.filter((c) => c.key === `PUT ${PERMS}`).map((c) => c.body)

  it('shows each person once, with a toggle for each permission', async () => {
    await signIn(base())
    await openGrid()
    expect(screen.getAllByText('Dana').length).toBe(2) // the grid, and the People panel
    expect(isOn('Talk: Dana')).toBe(true)
    expect(isOn('Approve: Dana')).toBe(true)
    expect(isOn('Talk: Ann')).toBe(true)
    expect(isOn('Approve: Ann')).toBe(false)
    expect(isOn('Talk: all connected people')).toBe(false)
    expect(screen.getByText('Waiting: not connected')).toBeTruthy()
    expect(screen.getByText('Not active: select again')).toBeTruthy()
    expect(screen.getByText(/Changed by alice/)).toBeTruthy()
  })

  it('a save sends each pair back as it came; only Select again changes the member', async () => {
    const calls = await signIn(base())
    await openGrid()
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await screen.findByText('Saved.')
    expect(puts(calls)[0]).toEqual({
      talk: { mode: 'selected', users: [{ slack_user: 'U1', member: 'dana' }, { slack_user: 'U2', member: 'eve' }, { slack_user: 'U3', member: null }] },
      approve: { mode: 'selected', users: [{ slack_user: 'U1', member: 'dana' }] },
    })
    fireEvent.click(screen.getByRole('button', { name: 'Select again (mallory)' }))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await vi.waitFor(() => expect(puts(calls)).toHaveLength(2))
    expect(puts(calls)[1].talk.users[1]).toEqual({ slack_user: 'U2', member: 'mallory' })
  })

  it('adds a person once, then gives both permissions with two toggles', async () => {
    const calls = await signIn(base())
    await openGrid()
    fireEvent.change(screen.getByLabelText(/^Add a person/), { target: { value: 'bo' } })
    fireEvent.click(await screen.findByRole('button', { name: 'Add' }))
    fireEvent.click(toggle('Talk: Bob'))
    fireEvent.click(toggle('Approve: Bob'))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await vi.waitFor(() => expect(puts(calls)).toHaveLength(1))
    expect(puts(calls)[0].talk.users.at(-1)).toEqual({ slack_user: 'U4', member: 'bob' })
    expect(puts(calls)[0].approve.users.at(-1)).toEqual({ slack_user: 'U4', member: 'bob' })
  })

  it('says when nobody matches, and when the names of a large channel are still being read', async () => {
    const at = (q) => `GET ${URL_}/v1/slack/links/01ABC/users?q=${q}`
    await signIn(base({ [at('zed')]: [200, { users: [], loading: false }], [at('ann')]: [200, { users: [], loading: true }], [at('oops')]: [409, { error: 'x', code: 'not_member' }] }))
    await openGrid()
    const type = (value) => fireEvent.change(screen.getByLabelText(/^Add a person/), { target: { value } })
    type('zed')
    expect(await screen.findByText('Nobody matches “zed”.')).toBeTruthy()
    type('ann')
    expect(await screen.findByText(/still reads the names of this channel/)).toBeTruthy()
    expect(screen.getByText('Nobody found yet.')).toBeTruthy()
    type('oops')
    expect(await screen.findByRole('alert')).toBeTruthy()
    expect(screen.queryByText(/Nobody/)).toBeNull()
  })

  it('a person stays on the page when their last toggle goes off, and Remove takes them off every permission', async () => {
    const calls = await signIn(base())
    await openGrid()
    fireEvent.click(toggle('Talk: Ann'))
    expect(isOn('Talk: Ann')).toBe(false) // the row is still there
    fireEvent.click(screen.getByRole('button', { name: 'Remove Dana' }))
    expect(screen.queryByRole('switch', { name: 'Talk: Dana' })).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await vi.waitFor(() => expect(puts(calls)).toHaveLength(1))
    expect(puts(calls)[0]).toEqual({ talk: { mode: 'selected', users: [{ slack_user: 'U2', member: 'eve' }] }, approve: { mode: 'nobody' } })
  })

  it('everyone on: each person has it and their own toggle is locked', async () => {
    const calls = await signIn(base())
    await openGrid()
    fireEvent.click(toggle('Approve: all connected people'))
    expect(isOn('Approve: Ann')).toBe(true)
    expect(toggle('Approve: Ann').disabled).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await vi.waitFor(() => expect(puts(calls)).toHaveLength(1))
    expect(puts(calls)[0].approve).toEqual({ mode: 'all' })
  })

  it('a changed selection is refused in words, and the settings are read again', async () => {
    const calls = await signIn(base({ [`PUT ${PERMS}`]: [409, { error: 'changed', code: 'selection_changed' }] }))
    await openGrid()
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(await screen.findByText(/connected to another account while you edited/)).toBeTruthy()
    expect(calls.filter((c) => c.key === `GET ${PERMS}`)).toHaveLength(2)
  })

  it('lists the people and removes one after the admin confirms', async () => {
    const calls = await signIn(base())
    await open()
    expect(await screen.findByText('People · 1')).toBeTruthy()
    // a person opens under its row: the user, the member, and Remove
    fireEvent.click(screen.getByRole('button', { name: /U1/ }))
    fireEvent.click(await screen.findByRole('button', { name: 'Remove' }))
    expect(calls.some((c) => c.key.startsWith('DELETE'))).toBe(false)
    fireEvent.click(await screen.findByRole('button', { name: /^(OK|Accept|Confirm|Yes)$/i }))
    await vi.waitFor(() => expect(calls.some((c) => c.key === `DELETE ${URL_}/v1/slack/people/U1`)).toBe(true))
  })
})
