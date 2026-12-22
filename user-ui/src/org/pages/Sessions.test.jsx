// The Sessions page: a live token opens under its row; a link opens one; the
// member filter follows "Signed in …" on a member.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { signOut } from '../../api'
import { clear } from '../../lib/cache'
import { login, wrap, revealed } from '../../test/directory'
import Sessions from './Sessions'

const MEMBERS = [
  { id: 'm-alice', identity_id: 'i-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' },
  { id: 'm-carol', identity_id: 'i-carol', username: 'carol', kind: 'person', display_name: 'Carol Diaz' },
]
const AUTH = [{ id: 'a-key', identity_id: 'i-carol', username: 'carol', kind: 'api_key', label: 'ci' }]
const graph = { members: MEMBERS, authenticators: AUTH, grants: [], session_counts: { 'm-alice': 1, 'm-carol': 2 } }
const S = (jti, membership_id, username) => ({ jti, authenticator_id: 'a-key', membership_id, username, kind: 'api_key', issued_at: '2026-12-19T00:00:00Z', expires_at: '2026-12-19T01:00:00Z' })
let asked
const routes = { '/api/v1/tenant/sessions': ({ url }) => { asked.push(url.searchParams.get('membership') || ''); const m = url.searchParams.get('membership'); return { sessions: [S('jti-aaaaaaaa', 'm-alice', 'alice'), S('jti-bbbbbbbb', 'm-carol', 'carol')].filter((x) => !m || x.membership_id === m), page_cap: 1000 } } }
const show = async (over = {}) => {
  await login('alice', { routes })
  const c = { g: graph, gi: { ...graph, people: MEMBERS }, routeId: '', focus: { sessions: '' }, select: vi.fn(), ...over }
  const r = render(wrap(<Sessions ctx={c} />))
  return { c, ...r }
}
const row = (name) => screen.getByRole('button', { name: new RegExp(name) })

beforeEach(() => { signOut(); clear(); asked = [] })
afterEach(cleanup)

it('counts the members that signed in, not their tokens', async () => {
  await show({ g: { ...graph, session_counts: { 'm-alice': 1, 'm-carol': 17, 'm-x': 0 } } })
  expect(await screen.findByText(/^2 members signed in during the last 15 minutes\./)).toBeTruthy()
  expect(document.body.textContent).not.toMatch(/18 (live|members|session)/)
})

describe('a session opens under its row', () => {
  it('a click opens it, a second closes it', async () => {
    await show()
    const b = await screen.findByRole('button', { name: /Carol Diaz/ })
    expect(b.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(b)
    expect(b.getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByText('jti-bbbbbbbb')).toBeTruthy()
    fireEvent.click(b)
    expect(screen.queryByText('jti-bbbbbbbb')).toBeNull()
  })

  it('several are open; a link opens one', async () => {
    await show({ routeId: 'jti-bbbbbbbb' })
    await screen.findByRole('button', { name: /Alice Moreau/ })
    await waitFor(() => expect(screen.getByRole('button', { name: /Carol Diaz/ }).getAttribute('aria-expanded')).toBe('true'))
    expect(row('Alice Moreau').getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(row('Alice Moreau'))
    expect(screen.getByRole('button', { name: /Carol Diaz/ }).getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByText('jti-aaaaaaaa')).toBeTruthy()
  })

  it('the credential that minted it is a link to the credential', async () => {
    const { c } = await show()
    fireEvent.click(await screen.findByRole('button', { name: /Carol Diaz/ }))
    fireEvent.click(await screen.findByRole('button', { name: 'api key · ci' }))
    expect(c.select).toHaveBeenCalledWith({ type: 'credential', id: 'a-key' })
  })

  it('the list is limited to the member that was asked for', async () => {
    await show({ focus: { sessions: 'm-carol' } })
    await screen.findByRole('button', { name: /Carol Diaz/ })
    expect(asked).toContain('m-carol')
    expect(screen.queryByRole('button', { name: /Alice Moreau/ })).toBeNull()
  })
})

describe('the member that a page asks for', () => {
  it('a page that is already open follows a new "live sessions" of a member', async () => {
    const { c, rerender } = await show()
    await screen.findByRole('button', { name: /Alice Moreau/ })
    expect(asked).toEqual([''])
    rerender(wrap(<Sessions ctx={{ ...c, focus: { sessions: 'm-carol' } }} />))
    await waitFor(() => expect(asked).toContain('m-carol'))
    await waitFor(() => expect(screen.queryByRole('button', { name: /Alice Moreau/ })).toBeNull())
    expect(screen.getByRole('button', { name: /Carol Diaz/ })).toBeTruthy()
  })
})

describe('a link brings its row into view', () => {
  it('scrolls the linked row, once the page has drawn it', async () => {
    const seen = await revealed(async (seen) => {
      await show({ routeId: 'jti-bbbbbbbb' })
      await waitFor(() => expect(seen).toContain('session-jti-bbbbbbbb'))
    })
    expect(seen).toContain('session-jti-bbbbbbbb')
  })
})
