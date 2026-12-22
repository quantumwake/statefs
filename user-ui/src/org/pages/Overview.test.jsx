// The overview guides; it does not count. These tests keep it short: the
// title, one action, the guide with the next step, and the five newest
// namespaces. They also check the two ways the guide goes away (hidden, or
// every job done) and that "Show the guide" brings it back, for an
// administrator (alice) and for a member (bob).
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, within, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import Overview from './Overview'

const NS = (i, scope = { kind: 'data' }) => ({ namespace: `n${i}`, display_name: `space-${i}`, scope, pinned_at: '2026-12-01T00:00:00Z' })
const CHANNEL = { ...NS(9, { kind: 'conversation', mode: 'shared', class: ['shared'] }), display_name: 'support' }
let shared

// find answers as the directory does: ?scope= (without q) keeps the namespaces
// whose scope holds every pair, ?class= those of a class; then the limit cuts.
function find(p) {
  const limit = Number(p.get('limit') || 100)
  if (!p.has('q')) {
    const want = Object.entries(JSON.parse(p.get('scope') || '{}'))
    return shared.filter((n) => want.every(([k, v]) => n.scope[k] === v)).slice(0, limit)
  }
  return (p.get('class') ? shared.filter((n) => n.scope.class?.includes(p.get('class'))) : [1, 2, 3, 4, 5].map((i) => NS(i))).slice(0, limit)
}

function directory(who) {
  const admin = who === 'alice'
  const routes = {
    'POST /auth/token': () => [200, { token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: admin, caps: ['read', 'write', 'own', 'manage'] } }],
    'GET /api/v1/cluster/namespaces/n1': () => [200, { ...NS(1), owner: 'm-alice' }],
    'DELETE /api/v1/cluster/namespaces/n1': () => [200, {}],
    'GET /api/v1/cluster/namespaces': (url) => [200, { namespaces: find(new URL(url, 'http://x').searchParams) }],
  }
  global.fetch = vi.fn(async (url, init = {}) => {
    const r = routes[`${init.method || 'GET'} ${String(url).split('?')[0]}`]
    const [status, body] = r ? r(String(url)) : [404, { error: 'not found' }]
    return { ok: status < 300, status, json: async () => body }
  })
}
const kept = new Map()
const GRAPH = { tenant: { display_name: 'Acme Research' }, members: [], grants: [], authenticators: [], people: [] }
const ctx = () => ({ g: GRAPH, gi: GRAPH, grantsTick: 0, refresh: vi.fn(), share: vi.fn(), changeGrant: vi.fn(), queryNamespace: vi.fn(), go: vi.fn(), select: vi.fn(), openDialog: vi.fn(), loaded: true, log: vi.fn() })
const show = async (who) => {
  directory(who)
  await api.login(who, 'x', 'acme')
  const c = ctx()
  render(<ThemeProvider theme={defaultTheme}><Overview ctx={c} config={{}} /></ThemeProvider>)
  await screen.findByText('space-1')
  return c
}
const buttons = () => screen.getAllByRole('button').map((b) => b.textContent)

beforeEach(() => {
  signOut(); clear(); kept.clear(); shared = [CHANNEL]
  vi.stubGlobal('localStorage', { getItem: (k) => kept.get(k) ?? null, setItem: (k, v) => kept.set(k, v), removeItem: (k) => kept.delete(k) })
})
afterEach(() => { cleanup(); vi.unstubAllGlobals() })

describe('the overview', () => {
  it('Delete of a newest namespace moves focus to a control that stays, not to the page', async () => {
    await show('alice')
    fireEvent.click(screen.getByText('space-1'))
    fireEvent.click(await screen.findByRole('button', { name: 'Delete the namespace' }))
    fireEvent.click(screen.getByRole('button', { name: 'Delete the namespace' }))
    await waitFor(() => expect(global.fetch.mock.calls.some(([u, i]) => i?.method === 'DELETE' && String(u).endsWith('/n1'))).toBe(true))
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('button', { name: 'New namespace' })))
  })

  it.each(['alice', 'bob'])('%s sees the title, one action, the next step and five namespaces; no counts', async (who) => {
    const c = await show(who)
    expect(screen.getByRole('heading', { name: 'Acme Research' })).toBeTruthy()
    expect(await screen.findByRole('region', { name: 'Connect your agents' })).toBeTruthy()
    expect(within(screen.getByRole('list', { name: 'Newest namespaces' })).getAllByRole('listitem')).toHaveLength(5)
    const asked = global.fetch.mock.calls.map(([u]) => String(u)).filter((u) => u.includes('/api/v1/cluster/namespaces') && !u.includes('class='))
    expect(asked.length).toBeGreaterThan(0)
    expect(asked.every((u) => /[?&]limit=5(&|$)/.test(u))).toBe(true)
    for (const gone of [/This session/, /Members by kind/, /Credentials by kind/, /You here/, /Live sessions/, /Invite a person/]) expect(document.body.textContent).not.toMatch(gone)
    // One button in the header: New namespace. Show the guide is not there while the guide shows.
    expect(buttons().filter((b) => b === 'New namespace')).toHaveLength(1)
    expect(buttons()).not.toContain('Show the guide')
    fireEvent.click(screen.getByRole('button', { name: 'New namespace' }))
    expect(c.openDialog).toHaveBeenCalledWith('namespace')
    fireEvent.click(screen.getByRole('button', { name: 'All namespaces' }))
    expect(c.go).toHaveBeenCalledWith('namespaces')
  })

  it('an administrator finds "Invite a person" in the step "Let others in"', async () => {
    const c = await show('alice')
    fireEvent.click(await screen.findByRole('button', { name: /Let others in/ }))
    fireEvent.click(screen.getByRole('button', { name: 'Invite a person' }))
    expect(c.openDialog).toHaveBeenCalledWith('invite')
  })

  it('a member has no step that only an administrator can do', async () => {
    await show('bob')
    const steps = await screen.findByRole('list', { name: 'All steps' })
    // The next step is the focal block; the others are row buttons. Together they are every step a member has.
    const focal = screen.getByRole('region', { name: /^Next: / })
    expect(within(focal).getByRole('heading').textContent).toBe('Connect your agents')
    expect(within(steps).getAllByRole('button').filter((b) => b.hasAttribute('aria-expanded')).map((b) => b.textContent.replace(/^\d/, ''))).toEqual(['Make a channelDone', 'Let others in'])
  })

  it('hides the guide, and "Show the guide" brings it back', async () => {
    await show('bob')
    fireEvent.click(await screen.findByRole('button', { name: 'Hide the guide' }))
    expect(screen.queryByRole('region', { name: 'Connect your agents' })).toBeNull()
    expect(screen.getByText('space-1')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Show the guide' }))
    expect(screen.getByRole('region', { name: 'Connect your agents' })).toBeTruthy()
  })

  it('a step marked as done moves the guide on; when all are done the guide goes away', async () => {
    await show('bob')
    fireEvent.click(await screen.findByRole('button', { name: 'Mark as done' }))
    expect(screen.getByRole('region', { name: 'Let others in' })).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Mark as done' }))
    expect(screen.queryByRole('list', { name: 'All steps' })).toBeNull()
    expect(screen.getByText('space-1')).toBeTruthy()
    expect(JSON.parse(kept.get([...kept.keys()].find((k) => k.startsWith('statefs-home-guide-done:'))))).toEqual(['agent', 'people'])
    fireEvent.click(screen.getByRole('button', { name: 'Show the guide' }))
    expect(screen.getByRole('list', { name: 'All steps' })).toBeTruthy()
  })

  it('opens on "Make a channel" while there is no channel, and cannot mark it as done', async () => {
    shared = []
    await show('alice')
    const step = await screen.findByRole('region', { name: 'Make a channel' })
    expect(within(step).queryByRole('button', { name: 'Mark as done' })).toBeNull()
    expect(within(step).getByRole('button', { name: 'New namespace' })).toBeTruthy()
  })
})

describe('the channels of the guide', () => {
  it('finds an older channel behind five newer shared namespaces that are not channels', async () => {
    const other = (i) => ({ ...NS(20 + i, { kind: 'data', class: ['shared'] }), display_name: `shared-data-${i}` })
    shared = [1, 2, 3, 4, 5].map(other).concat(CHANNEL)
    await show('alice')
    // the channel job is done, so the next step is the agents
    expect(await screen.findByRole('region', { name: 'Connect your agents' })).toBeTruthy()
  })

  it('asks the directory for channels only, five at most, and keeps none back itself', async () => {
    await show('alice')
    const asked = global.fetch.mock.calls.map(([u]) => new URL(String(u), 'http://x')).filter((u) => u.pathname.endsWith('/cluster/namespaces') && u.searchParams.has('scope'))
    expect(asked).toHaveLength(1)
    expect(JSON.parse(asked[0].searchParams.get('scope'))).toEqual({ kind: 'conversation', mode: 'shared' })
    expect(asked[0].searchParams.get('limit')).toBe('5')
    expect(asked[0].searchParams.has('q')).toBe(false) // with q the directory ignores scope
  })
})
