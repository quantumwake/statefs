// The Members page: a click opens a seat under its row, a second click closes
// it, the keyboard does the same, a link opens one, and the actions work from
// the open row.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { signOut } from '../../api'
import { clear } from '../../lib/cache'
import { login, wrap, revealed } from '../../test/directory'
import Members from './Members'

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

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('a seat opens under its row', () => {
  it('a click opens it, a second click closes it; aria-expanded says which', async () => {
    await show()
    expect(row('Carol Diaz').getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(row('Carol Diaz'))
    expect(row('Carol Diaz').getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByRole('button', { name: 'Add a grant' })).toBeTruthy()
    fireEvent.click(row('Carol Diaz'))
    expect(screen.queryByRole('button', { name: 'Add a grant' })).toBeNull()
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
    fireEvent.click(row('Carol Diaz')); fireEvent.click(row('coder'))
    expect(await screen.findAllByRole('button', { name: 'Add a grant' })).toHaveLength(2)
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
    expect(await screen.findByText(/^Teams:/)).toBeTruthy()
    fireEvent.click(await screen.findByRole('button', { name: 'reviewers' }))
    expect(c.openTeam).toHaveBeenCalledWith('reviewers')
    fireEvent.click(screen.getByRole('button', { name: '2 live sessions' }))
    expect(c.select).toHaveBeenCalledWith({ type: 'sessions', id: 'm-carol' })
  })
})

describe('the actions of an open seat', () => {
  it('Add a grant, Add a credential and Enrollment URL (a machine) call the page', async () => {
    const { c } = await show()
    fireEvent.click(row('Carol Diaz'))
    fireEvent.click(await screen.findByRole('button', { name: 'Add a grant' }))
    expect(c.grant).toHaveBeenCalledWith('m-carol')
    fireEvent.click(screen.getByRole('button', { name: 'Add a credential' }))
    expect(c.credential).toHaveBeenCalledWith('m-carol')
    expect(screen.queryByRole('button', { name: 'Enrollment URL' })).toBeNull() // a person has none
    fireEvent.click(row('coder'))
    fireEvent.click(await screen.findByRole('button', { name: 'Enrollment URL' }))
    expect(c.enrollment.begin).toHaveBeenCalledWith(expect.objectContaining({ username: 'coder' }))
  })

  it('Remove from organization asks, then removes; a seat cannot remove itself', async () => {
    const { calls, c } = await show()
    fireEvent.click(row('Alice Moreau'))
    await screen.findByRole('button', { name: 'Add a credential' })
    expect(screen.queryByRole('button', { name: 'Remove from organization' })).toBeNull()
    fireEvent.click(row('Carol Diaz'))
    fireEvent.click(await screen.findByRole('button', { name: 'Remove from organization' }))
    fireEvent.click(screen.getByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))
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
    expect(await screen.findByRole('button', { name: 'Add a credential' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Add a grant' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Remove from organization' })).toBeNull()
  })

  it('a seat that is not an administrator sees no way to remove another seat', async () => {
    await show('carol', { g: { ...graph, members: [MEMBERS[1], MEMBERS[2]] } })
    fireEvent.click(row('coder'))
    expect(await screen.findByRole('button', { name: 'Add a credential' })).toBeTruthy() // the row is open
    expect(screen.queryByRole('button', { name: 'Remove from organization' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Enrollment URL' })).toBeNull()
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
