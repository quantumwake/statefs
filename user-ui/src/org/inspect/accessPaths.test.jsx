// The access sections (identity views A and C): the paths as a list, a
// replaced route struck through, and nothing at all on 404 (a caller who may
// not read the answer, or a directory without the route).
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'

// The canvas needs a real layout engine; jsdom has none. The window's list
// and its More are what these tests read.
vi.mock('../../graph/AccessGraph', () => ({ default: () => null }))
import { render, screen, cleanup, waitFor, fireEvent, act } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear, invalidate } from '../../lib/cache'
import { SeatAccess, NamespaceAccess, rowOf } from './accessPaths'
import { MemberDetails, NamespaceDetails } from './inspect'

const dee = {
  items: [{
    namespace: 'orders', display_name: 'orders',
    effective: { access: 'write', kinds: ['post.comment'] },
    routes: [{ type: 'direct', access: 'write', kinds: [] }, { type: 'team', team: 'reviewers', access: 'write', kinds: ['post.decision'], replaced: true }],
  }],
  next: '',
}

// answer: fetch that signs in, then answers path with status and body.
function answer(path, status, body) {
  global.fetch = vi.fn(async (url) => {
    const u = String(url)
    if (u.includes('/auth/token')) return { ok: true, status: 200, json: async () => ({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } }) }
    if (u.includes(path)) return { ok: status < 400, status, json: async () => body }
    return { ok: true, status: 200, json: async () => ({}) }
  })
}

const show = (ui) => render(<ThemeProvider theme={defaultTheme}>{ui}</ThemeProvider>)

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

it('view A: an administrator with a direct none is listed, the none stays a route, the team route is struck through', async () => {
  // The directory lists a seat that reaches the namespace: here as an administrator.
  answer('/api/v1/tenant/access/seat', 200, { items: [{
    namespace: 'orders', display_name: 'orders', effective: { access: 'write', kinds: null },
    routes: [{ type: 'admin', access: 'write', replaced: false }, { type: 'direct', access: 'none', replaced: false }, { type: 'team', team: 'reviewers', access: 'write', kinds: ['post.decision'], replaced: true }],
  }], next: '' })
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'kay' }} />)
  expect(await screen.findByText('Access · 1')).toBeTruthy()
  expect(screen.getByText('set for this member: no access (overrides teams)')).toBeTruthy()
  expect(screen.getByText('team reviewers: write · decision').className).toContain('line-through')
  expect(screen.getByText('(replaced by what is set for this member)')).toBeTruthy()
})

// The real directory lists only the seats that reach the namespace (cluster/pkg/postgres/access.go:147-175),
// so a seat with a direct none over a team is NOT in the access views. The grants list has it.
const NONE_ROWS = { grants: [
  { membership_id: 'm-kay', username: 'kay', namespace: 'orders', source: 'direct', access: 'none', kinds: [], replaces_team: true },
  { membership_id: 'm-kay', username: 'kay', namespace: 'orders', source: 'reviewers', access: 'write', kinds: [] },
] }
function answerNone(listed) {
  global.fetch = vi.fn(async (url) => {
    const u = String(url)
    const ok = (body) => ({ ok: true, status: 200, json: async () => body })
    if (u.includes('/auth/token')) return ok({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } })
    if (u.includes('/api/v1/tenant/access/')) return ok({ items: listed, next: '' })
    if (u.includes('/api/v1/tenant/grants')) return ok(NONE_ROWS)
    if (u.includes('/api/v1/cluster/namespaces/')) return ok({ namespace: 'orders', display_name: 'Orders' })
    return ok({})
  })
}

it('view A: a seat with a direct none over a team is not in the view; the list says "No access: a direct none over team reviewers" and links to the grant', async () => {
  answerNone([])
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'kay' }} />)
  expect(await screen.findByText('No access: a direct none over team reviewers')).toBeTruthy()
  expect(screen.getByText('Orders')).toBeTruthy()
  expect(screen.getByText('Access · 0')).toBeTruthy()
  expect(screen.getByText('Reaches no namespace.')).toBeTruthy()
  // no path, so no graph to show
  expect(screen.queryByRole('button', { name: 'Show as a graph' })).toBeNull()
  fireEvent.click(screen.getByRole('button', { name: 'Open the grant' }))
  expect(window.location.pathname).toBe('/o/acme/grants/m-kay%3Aorders')
})

it('view C: a seat with a direct none is a line of the list, with the same words and link', async () => {
  answerNone([])
  await api.login('alice', 'x', 'acme')
  show(<NamespaceAccess ns={{ namespace: 'orders', display_name: 'orders' }} />)
  expect(await screen.findByText('No access: a direct none over team reviewers')).toBeTruthy()
  expect(screen.getByText('kay')).toBeTruthy()
  expect(screen.getByRole('button', { name: 'Open the grant' })).toBeTruthy()
})

it('a seat that the view lists (an administrator with a none) is not shown twice', async () => {
  answerNone([{ username: 'kay', member_kind: 'person', is_admin: true, effective: { access: 'write', kinds: null }, routes: [{ type: 'admin', access: 'write', replaced: false }, { type: 'direct', access: 'none', replaced: false }] }])
  await api.login('alice', 'x', 'acme')
  show(<NamespaceAccess ns={{ namespace: 'orders', display_name: 'orders' }} />)
  expect(await screen.findByText('Who has access · 1')).toBeTruthy()
  await waitFor(() => expect(global.fetch.mock.calls.some(([u]) => String(u).includes('/api/v1/tenant/grants'))).toBe(true))
  expect(screen.queryByText('No access: a direct none over team reviewers')).toBeNull()
})

it('a caller who may not read the grants list sees the access view as before', async () => {
  global.fetch = vi.fn(async (url) => {
    const u = String(url)
    if (u.includes('/auth/token')) return { ok: true, status: 200, json: async () => ({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } }) }
    if (u.includes('/api/v1/tenant/grants')) return { ok: false, status: 403, json: async () => ({ error: 'no' }) }
    if (u.includes('/api/v1/tenant/access/')) return { ok: true, status: 200, json: async () => ({ items: [], next: '' }) }
    return { ok: true, status: 200, json: async () => ({}) }
  })
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'kay' }} />)
  expect(await screen.findByText('Reaches no namespace.')).toBeTruthy()
})

it('view A lists what a seat gets and every route, with the replaced one marked', async () => {
  answer('/api/v1/tenant/access/seat', 200, dee)
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'dee' }} />)
  expect(await screen.findByText('Access · 1')).toBeTruthy()
  expect(screen.getByText('may write: comment')).toBeTruthy()
  expect(screen.getByText('set for this member: write')).toBeTruthy()
  const replaced = screen.getByText('team reviewers: write · decision')
  expect(replaced.className).toContain('line-through')
  expect(screen.getByText('(replaced by what is set for this member)')).toBeTruthy()
  expect(screen.getByRole('button', { name: 'Show as a graph' })).toBeTruthy()
  expect(global.fetch.mock.calls.some(([u]) => String(u).includes('/api/v1/tenant/access/seat?username=dee'))).toBe(true)
})

it('view C names each seat', async () => {
  answer('/api/v1/tenant/access/namespace', 200, { items: [{ username: 'dee', member_kind: 'person', ...dee.items[0] }], next: 'c2' })
  await api.login('alice', 'x', 'acme')
  show(<NamespaceAccess ns={{ namespace: 'orders', display_name: 'orders' }} />)
  expect(await screen.findByText('Who has access · 1+')).toBeTruthy()
  expect(screen.getByText('dee')).toBeTruthy()
  expect(screen.getByRole('button', { name: 'More' })).toBeTruthy()
})

it('shows nothing on 404', async () => {
  answer('/api/v1/tenant/access/seat', 404, { error: 'no such seat' })
  await api.login('alice', 'x', 'acme')
  const { container } = show(<SeatAccess member={{ username: 'carol' }} />)
  await waitFor(() => expect(global.fetch.mock.calls.some(([u]) => String(u).includes('/access/seat'))).toBe(true))
  await waitFor(() => expect(container.textContent).toBe(''))
})

it('says so when a seat reaches nothing', async () => {
  answer('/api/v1/tenant/access/seat', 200, { items: [], next: '' })
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'fay' }} />)
  expect(await screen.findByText('Reaches no namespace.')).toBeTruthy()
  expect(screen.queryByRole('button', { name: 'Show as a graph' })).toBeNull()
})

// pages: fetch that signs in as who, then answers the seat route from a
// list of pages by cursor ('' = the first), counting the reads.
function pages(who, admin, byCursor) {
  const reads = []
  global.fetch = vi.fn(async (url) => {
    const u = String(url)
    if (u.includes('/auth/token')) return { ok: true, status: 200, json: async () => ({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: admin, caps: ['read', 'write', 'own', 'manage'] } }) }
    if (!u.includes('/access/')) return { ok: true, status: 200, json: async () => ({ namespaces: [], grants: [] }) }
    const cursor = new URL(u, 'http://x').searchParams.get('cursor') || ''
    reads.push(cursor)
    const page = typeof byCursor === 'function' ? byCursor(cursor, reads) : byCursor[cursor]
    if (page instanceof Error) return { ok: false, status: 500, json: async () => ({ error: page.message }) }
    return { ok: true, status: 200, json: async () => page }
  })
  return reads
}
const row = (namespace) => ({ namespace, effective: { access: 'read', kinds: null }, routes: [{ type: 'direct', access: 'read' }] })

it('reads the next page, and ends More on an empty last page', async () => {
  const reads = pages('alice', true, { '': { items: [row('a')], next: 'c2' }, c2: { items: [row('b')], next: 'c3' }, c3: { items: [], next: '' } })
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'dee' }} />)
  expect(await screen.findByText('Access · 1+')).toBeTruthy()
  fireEvent.click(screen.getByRole('button', { name: 'More' }))
  expect(await screen.findByText('Access · 2+')).toBeTruthy()
  fireEvent.click(screen.getByRole('button', { name: 'More' }))
  expect(await screen.findByText('Access · 2')).toBeTruthy()
  expect(screen.queryByRole('button', { name: 'More' })).toBeNull()
  expect(reads).toEqual(['', 'c2', 'c3'])
})

it('ends More when the first extra page is empty', async () => {
  const reads = pages('alice', true, { '': { items: [row('a')], next: 'c2' }, c2: { items: [], next: '' } })
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'dee' }} />)
  fireEvent.click(await screen.findByRole('button', { name: 'More' }))
  expect(await screen.findByText('Access · 1')).toBeTruthy()
  expect(screen.queryByRole('button', { name: 'More' })).toBeNull()
  expect(reads).toEqual(['', 'c2'])
})

it('drops the extra pages when the first page is read again, so no row shows twice', async () => {
  pages('alice', true, (cursor, reads) => {
    if (cursor === 'c2') return { items: [row('b')], next: '' }
    return reads.filter((c) => c === '').length === 1 ? { items: [row('a')], next: 'c2' } : { items: [row('a'), row('b')], next: '' }
  })
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'dee' }} />)
  expect(await screen.findByText('Access · 1+')).toBeTruthy()
  fireEvent.click(screen.getByRole('button', { name: 'More' }))
  expect(await screen.findByText('Access · 2')).toBeTruthy()
  await act(async () => { invalidate('') })
  await waitFor(() => expect(screen.getAllByRole('button', { name: 'b' })).toHaveLength(1))
  expect(screen.getByText('Access · 2')).toBeTruthy()
})

it('says when More fails, and keeps the rows', async () => {
  pages('alice', true, { '': { items: [row('a')], next: 'c2' }, c2: new Error('boom') })
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'dee' }} />)
  fireEvent.click(await screen.findByRole('button', { name: 'More' }))
  expect(await screen.findByText('More failed: boom')).toBeTruthy()
  expect(screen.getByRole('button', { name: 'a' })).toBeTruthy()
})

it('opens nothing for the card the graph is about, or a route card', () => {
  expect(rowOf({ id: 's:bob', data: { root: true } })).toBeNull()
  expect(rowOf({ id: 'n:orders', data: { root: true } })).toBeNull()
  expect(rowOf({ id: 'r:team:writers', data: {} })).toBeNull()
  expect(rowOf({ id: 'n:orders', data: {} })).toEqual({ namespace: 'orders' })
  expect(rowOf({ id: 's:bob', data: {} })).toEqual({ username: 'bob' })
})

// Who sees the sections in the inspector (RFC-0039 §6.3 readers): the
// seat itself or an administrator for view A; the owner or an
// administrator for view C. The directory still answers 404 to anyone else.
const carol = { id: 'm-carol', username: 'carol', kind: 'person', created_at: '2026-12-01T00:00:00Z' }
const member = (m) => <MemberDetails member={m} graph={{ members: [carol], people: [carol], authenticators: [], grants: [] }} grantsTick={0} onGrant={vi.fn()} onCredential={vi.fn()} onSelect={vi.fn()} onRefresh={vi.fn()} onClear={vi.fn()} onShare={vi.fn()} onChangeGrant={vi.fn()} log={vi.fn()} enrollment={{ url: null }} />

it.each([['alice', true, true], ['carol', false, true], ['bob', false, false]])('view A for %s (admin %s): shown %s', async (who, admin, shown) => {
  pages(who, admin, { '': { items: [], next: '' } })
  await api.login(who, 'x', 'acme')
  show(member(carol))
  await waitFor(() => expect(screen.getByText(/^Sign-in keys · /)).toBeTruthy())
  // the access paths are long: one click deeper
  expect(!!screen.queryByRole('button', { name: 'See all access' })).toBe(shown)
})

it.each([['alice', true, 'm-bob', true], ['bob', false, 'm-bob', true], ['carol', false, 'm-bob', false]])('view C for %s (admin %s): shown %s', async (who, admin, owner, shown) => {
  pages(who, admin, { '': { items: [], next: '' } })
  await api.login(who, 'x', 'acme')
  const ns = { namespace: 'orders', display_name: 'orders', owner_membership_id: owner, scope: {} }
  show(<NamespaceDetails ns={ns} graph={{ members: [carol], people: [carol], authenticators: [], grants: [] }} grantsTick={0} onQuery={vi.fn()} onSelect={vi.fn()} onRefresh={vi.fn()} onClear={vi.fn()} onShare={vi.fn()} onChangeGrant={vi.fn()} log={vi.fn()} />)
  await waitFor(() => expect(screen.getByRole('button', { name: 'Query' })).toBeTruthy())
  // the access paths are long: one click deeper, for the owner and an administrator only
  expect(!!screen.queryByRole('button', { name: 'Who has access' })).toBe(shown)
  if (shown) {
    fireEvent.click(screen.getByRole('button', { name: 'Who has access' }))
    await waitFor(() => expect(screen.getAllByText(/^Who has access/).length).toBeGreaterThan(0))
  }
})

it('marks the graph window partial, and its More reads the next page', async () => {
  pages('alice', true, { '': { items: [row('a')], next: 'c2' }, c2: { items: [row('b')], next: '' } })
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'dee' }} />)
  fireEvent.click(await screen.findByRole('button', { name: 'Show as a graph' }))
  expect((await screen.findAllByText('Access · 1+')).length).toBeGreaterThan(1)
  // The page behind the window is hidden from assistive tech: the window's More is the one a reader can reach.
  expect(screen.getAllByRole('button', { name: 'More', hidden: true })).toHaveLength(2)
  fireEvent.click(screen.getByRole('button', { name: 'More' }))
  expect((await screen.findAllByText('Access · 2')).length).toBeGreaterThan(1)
  expect(screen.queryAllByRole('button', { name: 'More', hidden: true })).toHaveLength(0)
})

// R1: the heading of Granted counts the rows that the list shows: a direct
// none and a team grant too, not only the read and write grants.
it('R1: the Granted heading counts the rows of the list under it, a none included', async () => {
  const kay = { id: 'm-kay', username: 'kay', kind: 'person', created_at: '2026-12-01T00:00:00Z' }
  const rows = [
    { membership_id: 'm-kay', username: 'kay', namespace: 'n-a', source: 'direct', access: 'read', kinds: [] },
    { membership_id: 'm-kay', username: 'kay', namespace: 'n-b', source: 'direct', access: 'write', kinds: [] },
    { membership_id: 'm-kay', username: 'kay', namespace: 'n-c', source: 'direct', access: 'none', kinds: [] },
    { membership_id: 'm-kay', username: 'kay', namespace: 'n-d', source: 'reviewers', access: 'read', kinds: [] },
  ]
  global.fetch = vi.fn(async (url) => {
    const u = String(url)
    const ok = (body) => ({ ok: true, status: 200, json: async () => body })
    if (u.includes('/auth/token')) return ok({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } })
    if (u.includes('/api/v1/tenant/grants')) return ok({ grants: rows })
    if (u.includes('/api/v1/cluster/namespaces/')) return ok({ namespace: 'n-a', display_name: 'a' })
    return ok({ namespaces: [], grants: [] })
  })
  await api.login('alice', 'x', 'acme')
  // the directory's counts hold the read and write grants only: 2 of the 4 rows
  show(<MemberDetails member={kay} graph={{ members: [kay], people: [kay], authenticators: [], grants: [], granted_counts: { 'm-kay': { read: 1, write: 1 } } }} grantsTick={0} onGrant={vi.fn()} onCredential={vi.fn()} onSelect={vi.fn()} onRefresh={vi.fn()} onClear={vi.fn()} onShare={vi.fn()} onChangeGrant={vi.fn()} log={vi.fn()} enrollment={{ url: null }} />)
  expect(await screen.findByText('Shared with them · 4')).toBeTruthy()
  expect(screen.queryByText(/direct$/)).toBeNull()
})

// R3: a seat with a direct none that is an administrator (an owner, a sponsor)
// is in the view, but maybe on a page that is not loaded. It must not show as
// "no access".
describe('R3: a none seat that the loaded pages do not list', () => {
  const NONE = { grants: [{ membership_id: 'm-adm', username: 'adm', namespace: 'orders', source: 'direct', access: 'none', kinds: [] }] }
  const own = { username: 'adm', member_kind: 'person', is_admin: true, effective: { access: 'write', kinds: null }, routes: [{ type: 'admin', access: 'write', replaced: false }, { type: 'direct', access: 'none', replaced: false }] }
  function world({ ownAnswer, next = 'c2' }) {
    global.fetch = vi.fn(async (url) => {
      const u = new URL(String(url), 'http://x')
      const ok = (body) => ({ ok: true, status: 200, json: async () => body })
      if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } })
      if (u.pathname === '/api/v1/tenant/access/namespace') {
        if (u.searchParams.get('username') === 'adm') return ownAnswer()
        return ok({ items: [{ username: 'dee', member_kind: 'person', ...dee.items[0] }], next })
      }
      if (u.pathname === '/api/v1/tenant/grants') return ok(NONE)
      return ok({})
    })
  }

  it('reads its own row of the view, and shows it with its routes', async () => {
    world({ ownAnswer: () => ({ ok: true, status: 200, json: async () => ({ items: [own], next: '' }) }) })
    await api.login('alice', 'x', 'acme')
    show(<NamespaceAccess ns={{ namespace: 'orders', display_name: 'orders' }} />)
    expect(await screen.findByText('administrator: write access')).toBeTruthy()
    expect(screen.getByText('set for this member: no access (overrides teams)')).toBeTruthy()
    expect(screen.queryByText('no access')).toBeNull()
    expect(screen.queryByText('not loaded yet')).toBeNull()
    expect(global.fetch.mock.calls.some(([u]) => String(u).includes('access/namespace?namespace=orders&username=adm'))).toBe(true)
  })

  it('says "not loaded yet", not "no access", while the row is read and when the read fails', async () => {
    let release
    world({ ownAnswer: () => new Promise((r) => { release = () => r({ ok: false, status: 500, json: async () => ({ error: 'down' }) }) }) })
    await api.login('alice', 'x', 'acme')
    show(<NamespaceAccess ns={{ namespace: 'orders', display_name: 'orders' }} />)
    expect(await screen.findByText('not loaded yet')).toBeTruthy()
    expect(screen.queryByText('no access')).toBeNull()
    await act(async () => { release() })
    expect(screen.getByText('not loaded yet')).toBeTruthy()
    expect(screen.queryByText('no access')).toBeNull()
  })

  it('a seat that reaches nothing is "no access", once the read says it has no row', async () => {
    world({ ownAnswer: () => ({ ok: true, status: 200, json: async () => ({ items: [], next: '' }) }) })
    await api.login('alice', 'x', 'acme')
    show(<NamespaceAccess ns={{ namespace: 'orders', display_name: 'orders' }} />)
    expect(await screen.findByText('no access')).toBeTruthy()
    expect(screen.queryByText('not loaded yet')).toBeNull()
  })

  it('with every page loaded, no extra read is made: the none is "no access" at once', async () => {
    world({ next: '', ownAnswer: () => { throw new Error('must not be read') } })
    await api.login('alice', 'x', 'acme')
    show(<NamespaceAccess ns={{ namespace: 'orders', display_name: 'orders' }} />)
    expect(await screen.findByText('no access')).toBeTruthy()
    expect(global.fetch.mock.calls.some(([u]) => String(u).includes('username=adm'))).toBe(false)
  })

  it('view A reads the same row for a seat that the loaded pages do not list', async () => {
    global.fetch = vi.fn(async (url) => {
      const u = new URL(String(url), 'http://x')
      const ok = (body) => ({ ok: true, status: 200, json: async () => body })
      if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } })
      if (u.pathname === '/api/v1/tenant/access/seat') return ok({ items: [{ ...dee.items[0], namespace: 'other', display_name: 'other' }], next: 'c2' })
      if (u.pathname === '/api/v1/tenant/access/namespace') return ok({ items: [own], next: '' })
      if (u.pathname === '/api/v1/tenant/grants') return ok(NONE)
      if (u.pathname.startsWith('/api/v1/cluster/namespaces/')) return ok({ namespace: 'orders', display_name: 'Orders' })
      return ok({})
    })
    await api.login('alice', 'x', 'acme')
    show(<SeatAccess member={{ username: 'adm' }} />)
    expect(await screen.findByText('administrator: write access')).toBeTruthy()
    expect(screen.queryByText('no access')).toBeNull()
  })
})
