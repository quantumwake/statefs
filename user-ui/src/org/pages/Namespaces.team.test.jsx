// The Namespaces page limited to one team ("Show namespaces" on a team,
// RFC-0039), and the identity graph centred on one team ("Show in graph"),
// from the shell down to the cards. The route is a real one (lib/router), so
// the test follows the person: a team, its two buttons, then away.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, act } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { useRoute } from '../../lib/router'
import { teamGraph } from '../../lib/accessPaths'
import OrgShell from '../OrgShell'
import Namespaces from './Namespaces'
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

describe('from a team to its namespaces', () => {
  it('limits the Namespaces page to the team, and a click on another section ends it', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<Host />))
    fireEvent.click(await screen.findByText('reviewers'))
    fireEvent.click(await screen.findByRole('button', { name: 'Show namespaces' }))
    expect(window.location.pathname).toBe('/o/acme/namespaces')
    expect(await screen.findByText(/The namespaces that the team reviewers has access to/)).toBeTruthy()
    expect((await screen.findAllByText('trades')).length).toBeGreaterThan(0)
    expect(screen.queryByText('elsewhere')).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Show all namespaces' }))
    expect(await screen.findByText(/in this organization/)).toBeTruthy()
  })

  it('Delete of a namespace in the page of a team: focus goes to Show all namespaces, not to the page', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<Host />))
    fireEvent.click(await screen.findByText('reviewers'))
    fireEvent.click(await screen.findByRole('button', { name: 'Show namespaces' }))
    fireEvent.click((await screen.findAllByText('trades'))[0])
    fireEvent.click(await screen.findByRole('button', { name: 'Delete' }))
    fireEvent.click(screen.getByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))
    await waitFor(() => expect(global.fetch.mock.calls.some(([u, i]) => i?.method === 'DELETE' && String(u).endsWith('/n-trades'))).toBe(true))
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Show all namespaces' })))
  })

  it('ends when the person goes to another section and comes back', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<Host />))
    fireEvent.click(await screen.findByText('reviewers'))
    fireEvent.click(await screen.findByRole('button', { name: 'Show namespaces' }))
    await screen.findByText(/The namespaces that the team reviewers/)
    fireEvent.click(screen.getByRole('button', { name: /^Overview/ }))
    fireEvent.click((await screen.findAllByRole('button', { name: /^Namespaces/ }))[0])
    expect(await screen.findByText(/in this organization/)).toBeTruthy()
  })
})

describe('a rename while a team limits a page', () => {
  // The team opens in its row on the Teams page, and "Show namespaces" leaves that page. The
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

  it('the Namespaces page follows the team to its new name, after the person renames it on the Teams page', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<Host />))
    fireEvent.click(await screen.findByText('reviewers'))
    fireEvent.click(await screen.findByRole('button', { name: 'Show namespaces' }))
    await screen.findByText(/The namespaces that the team reviewers/)
    await rename('Cafe\u0301')
    expect(await screen.findByText(/The namespaces that the team Caf\u00e9 has access to/)).toBeTruthy()
    await waitFor(() => expect(screen.queryByText('This team is gone')).toBeNull())
    expect((await screen.findAllByText('trades')).length).toBeGreaterThan(0)
  })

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
    const row = await screen.findByRole('button', { name: /Caf\u00e9/ })
    expect(row.getAttribute('aria-expanded')).toBe('true')
    expect(screen.getByRole('button', { name: 'Show namespaces' })).toBeTruthy()
  })

  it('the link /teams/<name> moves to the stored name', async () => {
    window.history.replaceState(null, '', '/o/acme/teams/reviewers')
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<Host />))
    await screen.findByRole('button', { name: 'Rename' }) // the link opened the row
    await renameTo('Cafe\u0301')
    await waitFor(() => expect(decodeURIComponent(window.location.pathname)).toBe('/o/acme/teams/Caf\u00e9'))
    expect((await screen.findByRole('button', { name: /Caf\u00e9/ })).getAttribute('aria-expanded')).toBe('true')
  })
})

describe('the Namespaces page of a team', () => {
  const ctx = (over) => ({ g: { namespace_count: 3, members: PEOPLE }, gi: { members: PEOPLE, people: PEOPLE, authenticators: [], grants: [] }, select: vi.fn(), openDialog: vi.fn(), queryNamespace: vi.fn(), share: vi.fn(), changeGrant: vi.fn(), refresh: vi.fn(), log: vi.fn(), grantsTick: 0, routeId: '', nsTick: 0, teams: [REVIEWERS], focus: { namespaces: 'reviewers', graph: '' }, clearFocus: vi.fn(), ...over })

  it('lists the namespaces of the team with the access, and opens one', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    const c = ctx()
    render(wrap(<Namespaces ctx={c} />))
    const orders = (await screen.findByText('orders')).closest('button')
    expect(orders.textContent).toContain('Write')
    expect((await screen.findByText('trades')).closest('button').textContent).toContain('Read')
    fireEvent.click(orders)
    expect(orders.getAttribute('aria-expanded')).toBe('true')
    fireEvent.click(await screen.findByRole('button', { name: 'Query' }))
    expect(c.queryNamespace).toHaveBeenCalledWith('n-orders')
    fireEvent.click(orders)
    expect(orders.getAttribute('aria-expanded')).toBe('false')
  })

  it('says so when the team is gone or has no grant', async () => {
    directory(); await api.login('alice', 'x', 'acme')
    render(wrap(<Namespaces ctx={ctx({ teams: [] })} />))
    expect(await screen.findByText('This team is gone')).toBeTruthy()
    cleanup()
    render(wrap(<Namespaces ctx={ctx({ teams: [{ name: 'reviewers', seats: [], grants: [] }] })} />))
    expect(await screen.findByText('No namespaces')).toBeTruthy()
  })
})

describe('the graph centred on a team', () => {
  it('has the team in the middle, its seats before it and its namespaces after it, with the access on the edges', () => {
    const g = teamGraph(REVIEWERS, { seatKind: (u) => (u === 'coder' ? 'agent' : 'person'), nsName: (id) => id.replace('n-', ''), nsKind: () => 'conversation' })
    expect(g.nodes.map((n) => n.id)).toEqual(['t:reviewers', 's:carol', 's:coder', 'n:n-orders', 'n:n-trades'])
    expect(g.nodes[0].data).toMatchObject({ root: true, label: 'team reviewers', sub: '2 seats · 2 namespaces' })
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
