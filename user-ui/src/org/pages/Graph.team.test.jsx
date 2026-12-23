// The identity graph centred on one team ("Show in graph", RFC-0039), from the
// shell down to the cards. The route is a real one (lib/router), so the test
// follows the person: a team, its link, then away.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, act } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { useRoute } from '../../lib/router'
import { teamGraph } from '../../lib/accessPaths'
import OrgShell from '../OrgShell'
import { TeamGraph } from './Graph'

const shown = vi.hoisted(() => ({ graph: null, open: null }))
vi.mock('../../graph/AccessGraph', () => ({ default: ({ graph, onOpen }) => { shown.graph = graph; shown.open = onOpen; return <div data-testid="graph" /> } }))

const PEOPLE = [
  { id: 'm-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' },
  { id: 'm-carol', username: 'carol', kind: 'person', display_name: 'Carol Diaz' },
  { id: 'm-coder', username: 'coder', kind: 'agent' },
]
const SPACE = { namespace: 'n-orders', display_name: 'orders', scope: { kind: 'conversation', mode: 'shared', class: ['shared'] } }
const TRADES = { namespace: 'n-trades', display_name: 'trades', scope: {} }
const REVIEWERS = { name: 'reviewers', created_at: '2026-12-01T00:00:00Z', seats: ['carol', 'coder'], grants: [{ namespace: 'n-orders', access: 'write', kinds: [] }, { namespace: 'n-trades', access: 'read', kinds: [] }] }
// The shell measures its panels.
global.ResizeObserver = global.ResizeObserver || class { observe() {} unobserve() {} disconnect() {} }

const wrap = (el) => <ThemeProvider theme={defaultTheme}>{el}</ThemeProvider>

let teamsNow = [REVIEWERS] // a rename changes the name the directory lists
function directory() {
  teamsNow = [REVIEWERS]
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (init.method === 'PATCH' && u.pathname.startsWith('/api/v1/tenant/teams/')) {
      const name = JSON.parse(init.body).name.trim().normalize('NFC')
      teamsNow = [{ ...REVIEWERS, name }]
      return ok({ name })
    }
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/teams') return ok({ teams: teamsNow })
    if (u.pathname === '/api/v1/tenant/graph') return ok({ tenant: { slug: 'acme' }, members: PEOPLE, authenticators: [], grants: [], namespace_count: 2, owned_counts: {}, granted_counts: {}, session_counts: {}, page_cap: 1000 })
    if (u.pathname === '/api/v1/cluster/namespaces/n-orders') return ok(SPACE)
    if (u.pathname === '/api/v1/cluster/namespaces/n-trades') return ok(TRADES)
    if (u.pathname === '/api/v1/cluster/namespaces') return ok({ namespaces: [SPACE, TRADES, { namespace: 'n-other', display_name: 'elsewhere', scope: {} }], page_cap: 1000, total: 3, counts: { all: 3, unclassified: 2, classes: [] } })
    if (u.pathname === '/api/v1/tenant/members') return ok({ members: PEOPLE })
    return ok({})
  })
}

function Host() {
  const r = useRoute()
  const activity = { log: vi.fn(), events: [], flash: '' }
  return <OrgShell config={{ product: {}, plugins: [] }} route={r} activity={activity} onSwitch={vi.fn()} onAccount={vi.fn()} onSignOut={vi.fn()} />
}

beforeEach(() => { signOut(); clear(); shown.graph = null; window.history.replaceState(null, '', '/o/acme/teams') })
afterEach(cleanup)

describe('a rename while a team limits a page', () => {
  // The team opens in its row on the Teams page, and "Show in graph" leaves that page. The
  // person comes back with the browser's Back button, renames the team there, and goes forward.
  const rename = async (to) => {
    act(() => window.history.back())
    await waitFor(() => expect(window.location.pathname).toBe('/o/acme/teams'))
    fireEvent.click(await screen.findByText('reviewers')) // the page is new, so its row is closed
    await screen.findByRole('button', { name: 'Rename' })
    fireEvent.click(await screen.findByRole('button', { name: 'Rename' }))
    fireEvent.change(await screen.findByPlaceholderText('reviewers'), { target: { value: to } })
    const buttons = await screen.findAllByRole('button', { name: 'Rename' })
    fireEvent.click(buttons[buttons.length - 1])
    await waitFor(() => expect(screen.queryByText('Rename the team')).toBeNull())
    act(() => window.history.forward())
  }

  it('the graph page follows the team to its new name', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<Host />))
    fireEvent.click(await screen.findByText('reviewers'))
    fireEvent.click(await screen.findByRole('button', { name: 'Show in graph' }))
    await screen.findByText(/Centred on the team/)
    await rename('checkers')
    await waitFor(() => expect(screen.getAllByText(/checkers/).length).toBeGreaterThan(0))
    expect(screen.queryByText('This team is gone')).toBeNull()
    expect(await screen.findByText(/Centred on the team/)).toBeTruthy()
  })
})

describe('a rename of a team that is open in its row', () => {
  const renameTo = async (to) => {
    fireEvent.click(await screen.findByRole('button', { name: 'Rename' }))
    fireEvent.change(await screen.findByPlaceholderText('reviewers'), { target: { value: to } })
    const buttons = await screen.findAllByRole('button', { name: 'Rename' })
    fireEvent.click(buttons[buttons.length - 1])
    await waitFor(() => expect(screen.queryByText('Rename the team')).toBeNull())
  }

  it('the row stays open under the stored name', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<Host />))
    fireEvent.click(await screen.findByText('reviewers'))
    await renameTo('Cafe\u0301')
    const row = await screen.findByRole('button', { name: /^Caf\u00e9/ })
    expect(row.getAttribute('aria-expanded')).toBe('true')
    expect(screen.getByRole('button', { name: 'Show in graph' })).toBeTruthy()
  })

  it('the link /teams/<name> moves to the stored name', async () => {
    window.history.replaceState(null, '', '/o/acme/teams/reviewers')
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<Host />))
    await screen.findByRole('button', { name: 'Rename' }) // the link opened the row
    await renameTo('Cafe\u0301')
    await waitFor(() => expect(decodeURIComponent(window.location.pathname)).toBe('/o/acme/teams/Caf\u00e9'))
    expect((await screen.findByRole('button', { name: /^Caf\u00e9/ })).getAttribute('aria-expanded')).toBe('true')
  })
})

describe('the graph centred on a team', () => {
  it('has the team in the middle, its seats before it and its namespaces after it, with the access on the edges', () => {
    const g = teamGraph(REVIEWERS, { seatKind: (u) => (u === 'coder' ? 'agent' : 'person'), nsName: (id) => id.replace('n-', ''), nsKind: () => 'conversation' })
    expect(g.nodes.map((n) => n.id)).toEqual(['t:reviewers', 's:carol', 's:coder', 'n:n-orders', 'n:n-trades'])
    expect(g.nodes[0].data).toMatchObject({ root: true, label: 'team reviewers', sub: '2 members · 2 namespaces' })
    expect(g.nodes.find((n) => n.id === 's:coder').data.kind).toBe('agent')
    const edge = (id) => g.edges.find((e) => e.id === id)
    expect(edge('s:carol>t:reviewers')).toMatchObject({ source: 's:carol', target: 't:reviewers' })
    expect(edge('t:reviewers>n:n-orders').data.label).toBe('write')
    expect(edge('t:reviewers>n:n-trades').data.label).toBe('read')
  })

  it('is empty and does not crash for a bare team', () => {
    expect(teamGraph({ name: 'bare' }).nodes).toHaveLength(1)
  })

  it('draws the cards, and a click on a seat or a namespace opens it; the root opens nothing', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    const select = vi.fn()
    const onAll = vi.fn()
    render(wrap(<TeamGraph team={REVIEWERS} people={PEOPLE} select={select} onAll={onAll} />))
    await screen.findByTestId('graph')
    await waitFor(() => expect(shown.graph.nodes.find((n) => n.id === 'n:n-orders').data.label).toBe('orders'))
    shown.open({ id: 's:carol', data: {} })
    expect(select).toHaveBeenLastCalledWith({ type: 'member', id: 'm-carol' })
    shown.open({ id: 'n:n-orders', data: {} })
    expect(select).toHaveBeenLastCalledWith({ type: 'namespace', id: 'n-orders' })
    select.mockClear()
    shown.open({ id: 't:reviewers', data: { root: true } })
    expect(select).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('button', { name: 'Show the whole graph' }))
    expect(onAll).toHaveBeenCalled()
  })

  it('from a team in the shell: the graph page is centred on it, and "Show the whole graph" ends it', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<Host />))
    fireEvent.click(await screen.findByText('reviewers'))
    fireEvent.click(await screen.findByRole('button', { name: 'Show in graph' }))
    expect(window.location.pathname).toBe('/o/acme/graph')
    expect(await screen.findByText(/Centred on the team/)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Show the whole graph' }))
    await waitFor(() => expect(screen.queryByText(/Centred on the team/)).toBeNull())
  })

  it('says so when the team is gone', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<TeamGraph team={undefined} people={PEOPLE} select={vi.fn()} onAll={vi.fn()} />))
    expect(await screen.findByText('This team is gone')).toBeTruthy()
  })
})
