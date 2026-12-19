// The Plugins list opens in place: a click on a plugin opens its summary
// under the row (state, connect or reconnect, counts, "Open plugin"); its page
// is one click deeper. Inside the page the people and the links open under
// their rows too.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import Plugins from './Plugins'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { TALK, HOSTED, CHAT } from '../../test/pluginFixtures'

const URL_ = 'https://slack-gw.example.com'
const PERMS = `${URL_}/v1/slack/links/01ABC/permissions`
const LINK = { conversation: '01ABC', conversation_name: 'support', channel: 'C1', channel_name: '#support', state: 'connected' }
const PEOPLE = [{ slack_user: 'U1', name: 'Dana', member: 'dana', connected_at: '2026-12-13T10:00:00Z' }, { slack_user: 'U2', name: 'Eve', member: 'eve', connected_at: '2026-12-14T10:00:00Z' }]
let calls

function network(routes) {
  calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const key = `${init.method || 'GET'} ${String(url)}`
    calls.push(key)
    const r = routes[key] ?? routes[key.split('?')[0]]
    const [status, body] = r || [404, { error: 'not found', code: 'not_found' }]
    return { ok: status < 300, status, json: async () => body }
  })
}
const base = (over = {}) => ({
  'POST /auth/token': [200, { token: 'acting-token', tenant: 'acme', memberships: ['acme'], claims: { sub: 'alice', tenant: 'acme', is_admin: true } }],
  [`GET ${URL_}/v1/plugin`]: [200, TALK],
  [`GET ${URL_}/v1/slack`]: [200, { connected: true, team_name: 'Acme', links: [LINK] }],
  [`GET ${URL_}/v1/slack/channels`]: [200, []],
  [`GET ${URL_}/v1/slack/people`]: [200, PEOPLE],
  [`DELETE ${URL_}/v1/slack/people/U1`]: [204, null],
  [`GET ${PERMS}`]: [200, { talk: { mode: 'selected', users: [], changed_by: 'alice' }, approve: { mode: 'selected', users: [] } }],
  'GET /api/v1/tenant/members': [200, { members: [] }],
  'GET /api/v1/cluster/namespaces': [200, { namespaces: [] }],
  ...over,
})
const show = async (routes, ctx = {}, plugins = [URL_]) => {
  network(routes)
  await api.login('alice', 'demo', 'acme')
  render(<ThemeProvider theme={defaultTheme}><Plugins ctx={{ log: vi.fn(), routeId: '', ...ctx }} config={{ plugins }} /></ThemeProvider>)
}
// the row of the only plugin: the one button that discloses
const head = async () => { await screen.findAllByRole('button'); return (await screen.findAllByRole('button')).find((b) => b.hasAttribute('aria-expanded')) }

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('a plugin opens under its row', () => {
  it('a click opens its summary, a second closes it; the row is a button with aria-expanded; the state is read only when it opens', async () => {
    await show(base())
    const b = await head()
    expect(b.tagName).toBe('BUTTON')
    expect(b.getAttribute('aria-expanded')).toBe('false')
    expect(calls).not.toContain(`GET ${URL_}/v1/slack`)
    fireEvent.click(b)
    expect(b.getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByText('Connected')).toBeTruthy()
    expect(calls).toContain(`GET ${URL_}/v1/slack`)
    fireEvent.click(b)
    expect(screen.queryByText('Connected')).toBeNull()
  })

  it('shows the state, what the plugin holds, and Open plugin', async () => {
    await show(base())
    fireEvent.click(await head())
    expect(await screen.findByText('Connected')).toBeTruthy()
    expect(await screen.findByText('1 link · 2 people')).toBeTruthy()
  })

  it('Open plugin opens its page, and the quick Open does too', async () => {
    await show(base())
    fireEvent.click(await head())
    fireEvent.click(await screen.findByRole('button', { name: 'Open plugin' }))
    expect(await screen.findByRole('button', { name: /All plugins/ })).toBeTruthy()
    cleanup(); signOut(); clear()
    await show(base())
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    expect(await screen.findByRole('button', { name: /All plugins/ })).toBeTruthy()
  })

  it('a link opens a plugin by its host or its name', async () => {
    await show(base(), { routeId: 'slack-gw.example.com' })
    expect((await head()).getAttribute('aria-expanded')).toBe('true')
    cleanup(); signOut(); clear()
    await show(base(), { routeId: TALK.name })
    await waitFor(async () => expect((await head()).getAttribute('aria-expanded')).toBe('true'))
    cleanup(); signOut(); clear()
    await show(base(), { routeId: 'another-plugin' })
    expect((await head()).getAttribute('aria-expanded')).toBe('false')
  })

  it('a plugin that is not connected offers Connect, which opens its page; one with an install action shows it in the row', async () => {
    await show({ ...base(), [`GET ${URL_}/v1/plugin`]: [200, CHAT], [`GET ${URL_}/v1/chat`]: [200, { connected: false }] })
    fireEvent.click(await head())
    const connect = await screen.findByRole('button', { name: 'Connect' })
    fireEvent.click(connect)
    expect(await screen.findByRole('button', { name: /All plugins/ })).toBeTruthy()
    cleanup(); signOut(); clear()
    await show(base({ [`GET ${URL_}/v1/plugin`]: [200, HOSTED], [`GET ${URL_}/v1/slack`]: [200, { connected: false }] }))
    fireEvent.click(await head())
    expect(await screen.findByRole('button', { name: 'Add to Slack' })).toBeTruthy()
  })

  it('a plugin that cannot be read shows no row to open', async () => {
    await show({ ...base(), [`GET ${URL_}/v1/plugin`]: [503, { error: 'down' }] })
    expect(await screen.findByText('Unavailable')).toBeTruthy()
    expect(screen.queryByRole('button', { name: /^Plugin/ })).toBeNull()
  })
})

describe('inside the page of a plugin: people and links open under their rows', () => {
  const page = async (routes = base()) => {
    await show(routes)
    fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
    await screen.findByText('People · 2')
  }

  it('a person opens, closes, and several are open; Remove is in the open person', async () => {
    await page()
    const dana = screen.getByRole('button', { name: /Dana/ })
    expect(dana.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(dana)
    expect(dana.getAttribute('aria-expanded')).toBe('true')
    fireEvent.click(screen.getByRole('button', { name: /Eve/ }))
    expect(screen.getAllByRole('button', { name: 'Remove' })).toHaveLength(2)
    fireEvent.click(dana)
    expect(screen.getAllByRole('button', { name: 'Remove' })).toHaveLength(1)
  })

  it('the keyboard works on a person: the row is a button', async () => {
    await page()
    expect(screen.getByRole('button', { name: /Dana/ }).tagName).toBe('BUTTON')
  })

  it('Remove asks, then removes the person', async () => {
    await page()
    fireEvent.click(screen.getByRole('button', { name: /Dana/ }))
    fireEvent.click(await screen.findByRole('button', { name: 'Remove' }))
    fireEvent.click(await screen.findByRole('button', { name: /^(OK|Accept|Confirm|Yes)$/i }))
    await waitFor(() => expect(calls).toContain(`DELETE ${URL_}/v1/slack/people/U1`))
  })

  it('a link opens under its row to its permissions; a second click closes it', async () => {
    await page()
    const link = screen.getByRole('button', { name: /^support/ })
    expect(link.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(link)
    expect(link.getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByRole('columnheader', { name: 'Talk' })).toBeTruthy()
    fireEvent.click(link)
    expect(screen.queryByRole('columnheader', { name: 'Talk' })).toBeNull()
  })
})
