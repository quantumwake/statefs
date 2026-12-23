// The Members page: a click opens a seat under its row, a second click closes
// it, the keyboard does the same, a link opens one, and the actions work from
// the open row.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, within } from '@testing-library/react'
import { signOut } from '../../api'
import { clear } from '../../lib/cache'
import { login, wrap, revealed } from '../../test/directory'
import Members from './Members'
import { OpenNonce } from '../../lib/openRows'
import { accept } from '../../test/confirm'

const MEMBERS = [
  { id: 'm-alice', identity_id: 'i-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau', created_at: '2026-12-01T00:00:00Z' },
  { id: 'm-carol', identity_id: 'i-carol', username: 'carol', kind: 'person', display_name: 'Carol Diaz', created_at: '2026-12-02T00:00:00Z' },
  { id: 'm-coder', identity_id: 'i-coder', username: 'coder', kind: 'agent', sponsor: 'alice', created_at: '2026-12-03T00:00:00Z' },
]
const OTHER = { username: 'dee', kind: 'person', display_name: 'Dee Park' } // listed by the directory, not in the graph
const graph = { members: MEMBERS, authenticators: [{ id: 'a1', identity_id: 'i-carol', kind: 'api_key', label: 'ci', caps: ['read'] }], grants: [], session_counts: { 'm-carol': 2 }, owned_counts: {}, granted_counts: {}, namespace_count: 0 }

const routes = { '/api/v1/tenant/teams': { teams: [{ name: 'reviewers', seats: ['carol'], grants: [] }] }, '/api/v1/tenant/grants': { grants: [] } }
const ctx = (over = {}) => ({
  g: graph, gi: { ...graph, people: [...MEMBERS, OTHER] }, people: [...MEMBERS, OTHER], loaded: true, routeId: '', grantsTick: 0,
  openDialog: vi.fn(), credential: vi.fn(), grant: vi.fn(), changeGrant: vi.fn(), share: vi.fn(), openTeam: vi.fn(), refresh: vi.fn(), log: vi.fn(), select: vi.fn(),
  enrollment: { enroll: null, begin: vi.fn() }, ...over,
})
const show = async (who = 'alice', over = {}) => {
  const calls = await login(who, { routes })
  const c = ctx(over)
  const r = render(wrap(<Members ctx={c} />))
  return { c, calls, ...r }
}
const row = (name) => screen.getByRole('button', { name: new RegExp('^' + name) })
// openGroup: shows the seats alice sponsors (coder sits under her).
const openGroup = () => fireEvent.click(screen.getByRole('button', { name: /sponsored by Alice Moreau$/ }))

beforeEach(() => { signOut(); clear(); window.history.replaceState(null, '', '/') })
afterEach(cleanup)

describe('a seat opens under its row', () => {
  it('a click opens it, a second click closes it; aria-expanded says which', async () => {
    await show()
    expect(row('Carol Diaz').getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(row('Carol Diaz'))
    expect(row('Carol Diaz').getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByRole('button', { name: 'Give access' })).toBeTruthy()
    fireEvent.click(row('Carol Diaz'))
    expect(screen.queryByRole('button', { name: 'Give access' })).toBeNull()
  })

  it('the keyboard opens it: the row is a button, and Enter and Space click it', async () => {
    await show()
    const b = row('Carol Diaz')
    expect(b.tagName).toBe('BUTTON')
    b.focus()
    fireEvent.keyDown(b, { key: 'Enter' }); fireEvent.click(b) // a browser turns Enter and Space into a click
    expect(b.getAttribute('aria-expanded')).toBe('true')
  })

  it('several seats are open at once', async () => {
    await show()
    fireEvent.click(row('Carol Diaz')); openGroup(); fireEvent.click(row('coder'))
    expect(await screen.findAllByRole('button', { name: 'Give access' })).toHaveLength(2)
  })

  it('a link opens the seat, by id or by username, and a seat the directory lists opens as a card', async () => {
    await show('alice', { routeId: 'm-carol' })
    expect(row('Carol Diaz').getAttribute('aria-expanded')).toBe('true')
    cleanup(); signOut(); clear()
    await show('alice', { routeId: 'coder' })
    expect(row('coder').getAttribute('aria-expanded')).toBe('true')
    cleanup(); signOut(); clear()
    await show('alice', { routeId: 'dee' })
    expect(screen.getAllByRole('button', { name: /^Dee Park/ })[0].getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByText(/shown to admins only/)).toBeTruthy()
  })

  it('shows the facts, the teams and the sessions in the open row', async () => {
    const { c } = await show()
    fireEvent.click(row('Carol Diaz'))
    expect(await screen.findByText(/^In the team/)).toBeTruthy()
    fireEvent.click(await screen.findByRole('button', { name: 'reviewers' }))
    expect(c.openTeam).toHaveBeenCalledWith('reviewers')
    fireEvent.click(screen.getByRole('button', { name: 'Signed in during the last 15 minutes' }))
    expect(c.select).toHaveBeenCalledWith({ type: 'sessions', id: 'm-carol' })
  })
})

describe('the actions of an open seat', () => {
  it('Give access and Add a sign-in key call the page; one filled button, and the removal is last', async () => {
    const { c } = await show()
    fireEvent.click(row('Carol Diaz'))
    fireEvent.click(await screen.findByRole('button', { name: 'Give access' }))
    expect(c.grant).toHaveBeenCalledWith('m-carol')
    fireEvent.click(screen.getByRole('button', { name: 'Add a sign-in key' }))
    expect(c.credential).toHaveBeenCalledWith('m-carol')
    const panel = document.getElementById(row('Carol Diaz').getAttribute('aria-controls'))
    const buttons = [...panel.querySelectorAll('button[data-variant]')]
    expect(buttons.filter((b) => b.dataset.variant === 'primary').map((b) => b.textContent)).toEqual(['Give access'])
    expect(buttons.at(-1).textContent).toBe('Remove from organization')
    expect(buttons.at(-1).dataset.variant).toBe('danger-quiet')
  })

  it('the closed row starts with the e-mail, and shows no count of sessions or keys', async () => {
    const two = [{ ...MEMBERS[1], email: 'kim@home.example' }, { ...MEMBERS[1], id: 'm-k2', identity_id: 'i-k2', username: 'carol2', email: 'kim@work.example' }]
    const people = [MEMBERS[0], ...two, { ...MEMBERS[2], sponsor: 'carol' }]
    await show('alice', { g: { ...graph, members: people }, gi: { ...graph, members: people, people }, people })
    expect(screen.getByText('kim@home.example · sponsors 1 member')).toBeTruthy()
    expect(screen.getByText('kim@work.example')).toBeTruthy()
    expect(document.body.textContent).not.toMatch(/\d+ (session|credential)/)
  })

  it('Remove from organization asks, then removes; a seat cannot remove itself', async () => {
    const { calls, c } = await show()
    fireEvent.click(row('Alice Moreau'))
    await screen.findByRole('button', { name: 'Add a sign-in key' })
    expect(screen.queryByRole('button', { name: 'Remove from organization' })).toBeNull()
    fireEvent.click(row('Carol Diaz'))
    fireEvent.click(await screen.findByRole('button', { name: 'Remove from organization' }))
    accept('Remove from organization')
    await waitFor(() => expect(calls).toContainEqual(['DELETE', '/api/v1/tenant/members/carol', undefined]))
    expect(c.refresh).toHaveBeenCalled()
  })

  it('the admin switch changes the role of a person', async () => {
    const { calls } = await show()
    fireEvent.click(row('Carol Diaz'))
    fireEvent.click(await screen.findByRole('switch'))
    await waitFor(() => expect(calls).toContainEqual(['PATCH', '/api/v1/tenant/members/carol', { is_admin: true }]))
  })

  it('a seat that is not an administrator sees its own seat in full and no change of others', async () => {
    await show('carol', { g: { ...graph, members: [MEMBERS[1]] } })
    fireEvent.click(row('Carol Diaz'))
    expect(await screen.findByRole('button', { name: 'Add a sign-in key' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Give access' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Remove from organization' })).toBeNull()
  })

  it('a seat that is not an administrator sees no way to remove another seat', async () => {
    await show('carol', { g: { ...graph, members: [MEMBERS[1], MEMBERS[2]] } })
    openGroup(); fireEvent.click(row('coder'))
    expect(await screen.findByRole('button', { name: 'Add a sign-in key' })).toBeTruthy() // the row is open
    expect(screen.queryByRole('button', { name: 'Remove from organization' })).toBeNull()
  })
})

describe('a link brings its row into view', () => {
  it('scrolls the linked row, once the page has drawn it', async () => {
    const seen = await revealed(async (seen) => {
      await show('alice', { routeId: 'm-carol' })
      await waitFor(() => expect(seen).toContain('member-m-carol'))
    })
    expect(seen).toContain('member-m-carol')
  })
})

describe('sponsored seats sit under their sponsor', () => {
  it('lists coder under alice, behind a count button that never opens alice', async () => {
    await show()
    expect(screen.queryByRole('button', { name: /^coder/ })).toBeNull()
    const toggle = screen.getByRole('button', { name: '1 member sponsored by Alice Moreau' })
    expect(toggle.textContent).toBe('1 sponsored')
    expect(toggle.getAttribute('aria-expanded')).toBe('false')
    expect(screen.getByText(/sponsors 1 member/)).toBeTruthy()

    fireEvent.click(toggle)
    expect(toggle.getAttribute('aria-expanded')).toBe('true')
    const group = screen.getByRole('list', { name: 'Sponsored by Alice Moreau' })
    expect(group.textContent).toContain('coder')
    // under its sponsor, a seat does not repeat "on behalf of"
    expect(group.textContent).not.toContain('on behalf of')
    expect(row('Alice Moreau').getAttribute('aria-expanded')).toBe('false')
  })

  it('Open every group, then Close every group', async () => {
    await show()
    fireEvent.click(screen.getByRole('button', { name: 'Open every group' }))
    expect(row('coder')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Close every group' }))
    expect(screen.queryByRole('button', { name: /^coder/ })).toBeNull()
  })
})

describe('the filters live in the address, and the line counts what they show', () => {
  it('People is one click: only people, kind=person in the address, the count says so', async () => {
    await show()
    expect(screen.getByRole('status').textContent).toBe('4 members')
    fireEvent.click(screen.getByRole('button', { name: /^People/ }))
    expect(new URLSearchParams(window.location.search).get('kind')).toBe('person')
    expect(screen.getByRole('status').textContent).toBe('3 of 4 members')
    expect(screen.queryByRole('button', { name: /sponsored by/ })).toBeNull()
    // a sponsor still shows what it sponsors
    expect(screen.getByText(/sponsors 1 member/)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }))
    expect(window.location.search).toBe('')
  })

  it('Agents: a seat whose sponsor is filtered out is a top-level row and names its sponsor', async () => {
    await show()
    fireEvent.click(screen.getByRole('button', { name: /^Agents/ }))
    expect(row('coder').textContent).toContain('on behalf of Alice')
    expect(screen.getByRole('status').textContent).toBe('1 of 4 members')
  })

  it('the chips count under the other filters', async () => {
    await show()
    const kinds = screen.getByRole('group', { name: 'Kind' })
    expect(kinds.textContent).toBe('Every kind 4People 3Agents 1')
    fireEvent.click(screen.getByRole('button', { name: /^Admins/ }))
    expect(screen.getByRole('group', { name: 'Kind' }).textContent).toBe('Every kind 1People 1')
    expect(new URLSearchParams(window.location.search).get('role')).toBe('admin')
  })

  it('reads the filters and the sort from the address', async () => {
    window.history.replaceState(null, '', '/?sponsor=alice')
    await show()
    expect(row('coder')).toBeTruthy()
    expect(screen.queryByRole('button', { name: /^Carol Diaz/ })).toBeNull()
    expect(screen.getByRole('status').textContent).toBe('1 of 4 members')
    cleanup(); signOut(); clear()
    window.history.replaceState(null, '', '/?kind=person&sort=name&dir=desc')
    await show()
    const names = screen.getAllByRole('button', { name: /^(Alice|Carol|Dee)/ }).map((b) => b.textContent.match(/Dee|Carol|Alice/)[0])
    expect(names).toEqual(['Dee', 'Carol', 'Alice'])
  })
})

describe('the sort control and the search write the address', () => {
  it('the library sort control sets sort and dir; the search writes q after typing stops', async () => {
    await show()
    fireEvent.change(screen.getByLabelText('Sort by').querySelector('select') || screen.getByLabelText('Sort by'), { target: { value: 'seated' } })
    expect(new URLSearchParams(window.location.search).get('sort')).toBe('seated')
    fireEvent.click(screen.getByRole('button', { name: 'Ascending' }))
    expect(new URLSearchParams(window.location.search).get('dir')).toBe('desc')
    fireEvent.change(screen.getByLabelText('Search the members'), { target: { value: 'car' } })
    await waitFor(() => expect(new URLSearchParams(window.location.search).get('q')).toBe('car'))
    expect(screen.getByRole('status').textContent).toBe('1 of 4 members')
  })
})

describe('the review of #73 (B2, B3, B7, B8)', () => {
  it('B2: a link to a seat inside a group scrolls to it on a cold load, once the group is open', async () => {
    const seen = await revealed(async (seen) => {
      await login('alice', { routes })
      // the first render has no members yet (a cold load); they arrive later
      const r = render(wrap(<Members ctx={ctx({ routeId: 'coder', people: [], g: { ...graph, members: [] }, loaded: false })} />))
      expect(seen).toEqual([])
      r.rerender(wrap(<Members ctx={ctx({ routeId: 'coder' })} />))
      await waitFor(() => expect(seen).toContain('member-m-coder'))
    })
    expect(seen).toContain('member-m-coder')
    expect(screen.getByRole('button', { name: '1 member sponsored by Alice Moreau' }).getAttribute('aria-expanded')).toBe('true')
  })

  it('B3: a refresh of the list does not open again a group that the person closed', async () => {
    await login('alice', { routes })
    const r = render(wrap(<Members ctx={ctx({ routeId: 'coder' })} />))
    const toggle = () => screen.getByRole('button', { name: '1 member sponsored by Alice Moreau' })
    expect(toggle().getAttribute('aria-expanded')).toBe('true')
    fireEvent.click(toggle())
    expect(toggle().getAttribute('aria-expanded')).toBe('false')
    // the 30-second refresh: a new list with the same members
    r.rerender(wrap(<Members ctx={ctx({ routeId: 'coder', people: [...MEMBERS.map((m) => ({ ...m })), { ...OTHER }] })} />))
    expect(toggle().getAttribute('aria-expanded')).toBe('false')
  })

  it('B7: each row shows its role tag and its kind', async () => {
    await show()
    openGroup()
    expect(row('Alice Moreau').textContent).toContain('Admin')
    expect(row('Alice Moreau').textContent).toContain('Person')
    expect(row('Carol Diaz').textContent).toContain('Member')
    expect(row('Carol Diaz').textContent).not.toContain('Admin')
    expect(row('coder').textContent).toContain('Agent')
  })

  it('B8: a link to a seat that the filters hide says so, and Clear filters shows it', async () => {
    window.history.replaceState(null, '', '/?kind=person')
    await show('alice', { routeId: 'coder' })
    expect(screen.getByRole('note').textContent).toContain('coder is hidden by the filters.')
    fireEvent.click(within(screen.getByRole('note')).getByRole('button', { name: 'Clear filters' }))
    expect(screen.queryByRole('note')).toBeNull()
    expect(row('coder').getAttribute('aria-expanded')).toBe('true')
  })
})

describe('the re-check of #73 (N-B1, the scroll latch, B7, the counts)', () => {
  const toggle = () => screen.getByRole('button', { name: '1 member sponsored by Alice Moreau' })
  const page = (c, n = 0) => wrap(<OpenNonce.Provider value={n}><Members ctx={c} /></OpenNonce.Provider>)

  it('N-B1: a link opens its groups again after the person went elsewhere and came back', async () => {
    const seen = await revealed(async (seen) => {
      await login('alice', { routes })
      const r = render(page(ctx({ routeId: 'coder' })))
      await waitFor(() => expect(seen).toContain('member-m-coder'))
      fireEvent.click(toggle())
      r.rerender(page(ctx({ routeId: '' })))
      expect(toggle().getAttribute('aria-expanded')).toBe('false')
      seen.length = 0
      r.rerender(page(ctx({ routeId: 'coder' })))
      await waitFor(() => expect(seen).toContain('member-m-coder'))
      expect(toggle().getAttribute('aria-expanded')).toBe('true')
    })
    expect(seen).toContain('member-m-coder')
  })

  it('N-B1: picking the same seat again (the nonce) opens its group and scrolls again', async () => {
    await revealed(async (seen) => {
      await login('alice', { routes })
      const r = render(page(ctx({ routeId: 'coder' }), 1))
      await waitFor(() => expect(seen).toContain('member-m-coder'))
      fireEvent.click(toggle())
      seen.length = 0
      r.rerender(page(ctx({ routeId: 'coder' }), 2))
      await waitFor(() => expect(seen).toContain('member-m-coder'))
      expect(toggle().getAttribute('aria-expanded')).toBe('true')
    })
  })

  it('opening the group again by hand does not scroll back to the linked seat', async () => {
    await revealed(async (seen) => {
      await login('alice', { routes })
      render(page(ctx({ routeId: 'coder' })))
      await waitFor(() => expect(seen).toContain('member-m-coder'))
      const n = seen.length
      fireEvent.click(toggle())
      fireEvent.click(toggle())
      await new Promise((r) => setTimeout(r, 20))
      expect(seen.length).toBe(n)
    })
  })

  it('B7: an administrator that is not a person shows the Admin tag; the sponsor line says why it is not in the group', async () => {
    const admin = { id: 'm-ops', identity_id: 'i-ops', username: 'ops-bot', kind: 'agent', sponsor: 'alice', is_admin: true, created_at: '2026-12-04T00:00:00Z' }
    await show('alice', { people: [...MEMBERS, admin, OTHER], g: { ...graph, members: [...MEMBERS, admin] } })
    expect(row('ops-bot').textContent).toContain('Admin')
    expect(row('ops-bot').textContent).toContain('Agent')
    expect(row('Alice Moreau').textContent).toContain('sponsors 2 members (1 administrator listed on its own)')
    expect(toggle().textContent).toBe('1 sponsored')
  })
})

describe('the count of administrators a member sponsors', () => {
  it('a sponsor named constructor, with no administrator, shows only its seats', async () => {
    const seat = (username, kind, more = {}) => ({ id: 'm-' + username, identity_id: 'i-' + username, username, kind, created_at: '2026-12-04T00:00:00Z', ...more })
    const people = [...MEMBERS,
      seat('constructor', 'person'), seat('c-bot', 'agent', { sponsor: 'constructor' }),
      seat('ops-bot', 'agent', { sponsor: 'alice', is_admin: true })] // an administrator elsewhere: the map is not empty
    await show('alice', { people, g: { ...graph, members: people } })
    expect(row('constructor').textContent).toContain('sponsors 1 member')
    expect(row('constructor').textContent).not.toContain('listed on')
    expect(row('Alice Moreau').textContent).toContain('(1 administrator listed on its own)')
  })
})
