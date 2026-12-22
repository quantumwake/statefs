// The Teams section in the shell (RFC-0039): it shows only when the directory
// answers the team routes. A directory with none answers 404 (older, or
// rolled back): no entry in the menu, and the route of the page opens the
// overview. Any other seat sees the entry too, for its own teams.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, cleanup, waitFor, fireEvent } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../api'
import { clear } from '../lib/cache'
import OrgShell from './OrgShell'

vi.mock('../graph/AccessGraph', () => ({ default: () => <div data-testid="graph" /> })) // its canvas needs a real layout
const centredOn = (name) => waitFor(() => expect(screen.getByText(/^Centred on the team/).textContent).toContain(`the team ${name}:`))

const GRAPH = { tenant: { slug: 'acme', display_name: 'Acme' }, members: [], authenticators: [], grants: [], namespace_count: 0, owned_counts: {}, granted_counts: {}, session_counts: {}, page_cap: 1000 }
let teams
function directory(who) {
  global.fetch = vi.fn(async (url) => {
    const u = new URL(url, 'http://x')
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: who === 'alice', caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/teams') return teams ? ok({ teams }) : { ok: false, status: 404, json: async () => ({ error: 'not found' }) }
    if (u.pathname === '/api/v1/tenant/graph') return ok(GRAPH)
    if (u.pathname === '/api/v1/tenant/members') return ok({ members: [] })
    return ok({})
  })
}
const show = async (who, section) => {
  directory(who)
  await api.login(who, 'x', 'acme')
  const activity = { log: vi.fn(), events: [], flash: '' }
  render(<ThemeProvider theme={defaultTheme}><OrgShell config={{ product: {}, plugins: [] }} route={{ section }} activity={activity} onSwitch={vi.fn()} onAccount={vi.fn()} onSignOut={vi.fn()} /></ThemeProvider>)
  await screen.findByRole('button', { name: /^Grants/ })
}

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('the Teams entry of the menu', () => {
  it.each(['alice', 'carol'])('is there for %s when the directory has teams, and opens the page', async (who) => {
    teams = [{ name: 'reviewers', seat_count: 1, grant_count: 0, seats: ['carol'], grants: [] }]
    await show(who, 'teams')
    expect(await screen.findByRole('button', { name: /^Teams/ })).toBeTruthy()
    expect(await screen.findByRole('heading', { name: 'Teams' })).toBeTruthy()
  })

  it('is not there when the directory answers 404, and the route opens the overview', async () => {
    teams = null
    await show('alice', 'teams')
    await waitFor(() => expect(fetch).toHaveBeenCalledWith(expect.stringContaining('/tenant/teams'), expect.anything()))
    expect(screen.queryByRole('button', { name: /^Teams/ })).toBeNull()
    expect(screen.queryByRole('heading', { name: 'Teams' })).toBeNull()
  })
})

describe('the activity log', () => {
  it('takes no line once the person moved, also before the old shell goes', async () => {
    teams = []
    let answer
    directory('alice')
    const plain = global.fetch
    global.fetch = vi.fn((url, init = {}) => (init.method === 'POST' && String(url).endsWith('/tenant/teams') ? new Promise((r) => { answer = r }) : plain(url, init)))
    await api.login('alice', 'x', 'acme')
    const activity = { log: vi.fn(), events: [], flash: '' }
    const make = async (name) => {
      const view = render(<ThemeProvider theme={defaultTheme}><OrgShell config={{ product: {}, plugins: [] }} route={{ section: 'teams' }} activity={activity} onSwitch={vi.fn()} onAccount={vi.fn()} onSignOut={vi.fn()} /></ThemeProvider>)
      fireEvent.click((await screen.findAllByRole('button', { name: 'New team' }))[0])
      fireEvent.change(screen.getByPlaceholderText('reviewers'), { target: { value: name } })
      fireEvent.keyDown(screen.getByPlaceholderText('reviewers'), { key: 'Enter' })
      await waitFor(() => expect(answer).toBeTruthy())
      return view
    }
    const send = async (name) => { answer({ ok: true, status: 200, json: async () => ({ team: { name } }) }); answer = null; await new Promise((r) => setTimeout(r, 20)) }
    await make('one')
    await send('one')
    expect(activity.log).toHaveBeenCalledWith('team one made')
    cleanup(); activity.log.mockClear()
    await make('two')
    await api.switchTenant('lab') // the shell of acme is still there
    await send('two')
    expect(activity.log).not.toHaveBeenCalled()
  })
})

// A rename must not leave the team pages on "This team is gone" while the list is read again.
describe('after a team rename', () => {
  const REVIEWERS = { name: 'reviewers', created_at: '2026-12-01T00:00:00Z', seat_count: 0, grant_count: 0, seats: [], grants: [] }
  let late // the answer of the teams list that follows the rename: held until the test lets it go
  const tree = (route, activity) => (
    <ThemeProvider theme={defaultTheme}>
      <OrgShell config={{ product: {}, plugins: [] }} route={route} activity={activity} onSwitch={vi.fn()} onAccount={vi.fn()} onSignOut={vi.fn()} />
    </ThemeProvider>
  )
  const setup = (who = 'alice') => {
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    let renamed = false
    global.fetch = vi.fn(async (url, init = {}) => {
      const u = new URL(url, 'http://x')
      if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: true, caps: ['read', 'write', 'own', 'manage'] } })
      if (u.pathname === '/api/v1/tenant/teams' && !init.method) {
        if (!renamed) return ok({ teams })
        return new Promise((resolve) => { late = () => resolve(ok({ teams: [{ ...REVIEWERS, name: 'checkers' }] })) })
      }
      if (u.pathname === '/api/v1/tenant/teams/reviewers' && init.method === 'PATCH') { renamed = true; return ok({ name: 'checkers' }) }
      if (u.pathname === '/api/v1/tenant/graph') return ok(GRAPH)
      if (u.pathname === '/api/v1/tenant/members') return ok({ members: [] })
      return ok({})
    })
  }

  it('the team page that a focus limits names the new team at once, and its row stays open', async () => {
    teams = [REVIEWERS]
    setup()
    await api.login('alice', 'x', 'acme')
    const activity = { log: vi.fn(), events: [], flash: '' }
    const view = render(tree({ section: 'teams', id: '' }, activity))
    fireEvent.click(await screen.findByRole('button', { name: /^reviewers/ }))
    fireEvent.click(await screen.findByRole('button', { name: 'Show in graph' })) // focus: reviewers
    view.rerender(tree({ section: 'graph', id: '' }, activity))
    await centredOn('reviewers')
    view.rerender(tree({ section: 'teams', id: '' }, activity)) // the person goes back, and the focus stays
    fireEvent.click(await screen.findByRole('button', { name: /^reviewers/ }))
    fireEvent.click(await screen.findByRole('button', { name: 'Rename' }))
    fireEvent.change(screen.getByPlaceholderText('reviewers'), { target: { value: 'checkers' } })
    fireEvent.click(screen.getAllByRole('button', { name: 'Rename' }).pop())
    await waitFor(() => expect(screen.getByRole('button', { name: /^checkers/ }).getAttribute('aria-expanded')).toBe('true'))
    view.rerender(tree({ section: 'graph', id: '' }, activity)) // before the list is read again
    await centredOn('checkers')
    expect(screen.queryByText('This team is gone')).toBeNull()
    late?.()
  })

  it('focus goes to the renamed row, not to the page', async () => {
    teams = [REVIEWERS]
    setup()
    await api.login('alice', 'x', 'acme')
    render(tree({ section: 'teams', id: '' }, { log: vi.fn(), events: [], flash: '' }))
    fireEvent.click(await screen.findByRole('button', { name: /^reviewers/ }))
    fireEvent.click(await screen.findByRole('button', { name: 'Rename' }))
    fireEvent.change(screen.getByPlaceholderText('reviewers'), { target: { value: 'checkers' } })
    fireEvent.click(screen.getAllByRole('button', { name: 'Rename' }).pop())
    await waitFor(() => expect(screen.getByRole('button', { name: /^checkers/ }).getAttribute('aria-expanded')).toBe('true'))
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('button', { name: /^checkers/ })))
    await new Promise((r) => setTimeout(r, 20))
    expect(document.activeElement).toBe(screen.getByRole('button', { name: /^checkers/ }))
    late?.()
  })
})

// A row that the person closed opens again when the search picks the same item.
describe('picking a member again', () => {
  it('opens its row again after the person closed it', async () => {
    const carol = { id: 'm-carol', identity_id: 'i-carol', username: 'carol', kind: 'person', display_name: 'Carol Diaz', created_at: '2026-12-02T00:00:00Z' }
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    global.fetch = vi.fn(async (url) => {
      const u = new URL(url, 'http://x')
      if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } })
      if (u.pathname === '/api/v1/tenant/graph') return ok({ ...GRAPH, members: [carol] })
      if (u.pathname === '/api/v1/tenant/teams') return ok({ teams: [] })
      return ok({})
    })
    await api.login('alice', 'x', 'acme')
    window.history.replaceState(null, '', '/o/acme/members/m-carol')
    const activity = { log: vi.fn(), events: [], flash: '' }
    render(<ThemeProvider theme={defaultTheme}><OrgShell config={{ product: {}, plugins: [] }} route={{ section: 'members', id: 'm-carol' }} activity={activity} onSwitch={vi.fn()} onAccount={vi.fn()} onSignOut={vi.fn()} /></ThemeProvider>)
    const row = async () => (await screen.findAllByRole('button', { name: /^Carol Diaz/ })).find((b) => b.hasAttribute('aria-expanded'))
    await waitFor(async () => expect((await row()).getAttribute('aria-expanded')).toBe('true'))
    fireEvent.click(await row())
    await waitFor(async () => expect((await row()).getAttribute('aria-expanded')).toBe('false'))
    const search = screen.getByRole('combobox', { name: /Search/ })
    fireEvent.change(search, { target: { value: 'carol' } })
    fireEvent.click(await screen.findByRole('option', { name: /Carol Diaz/ }))
    await waitFor(async () => expect((await row()).getAttribute('aria-expanded')).toBe('true'))
  })
})
