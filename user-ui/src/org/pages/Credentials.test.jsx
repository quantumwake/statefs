// The Credentials page: a credential opens under its row, with its facts, the
// sessions it minted and revoke.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { signOut } from '../../api'
import { clear } from '../../lib/cache'
import { login, wrap } from '../../test/directory'
import Credentials from './Credentials'

const MEMBERS = [
  { id: 'm-alice', identity_id: 'i-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' },
  { id: 'm-carol', identity_id: 'i-carol', username: 'carol', kind: 'person', display_name: 'Carol Diaz' },
]
const AUTH = [
  { id: 'a-key', identity_id: 'i-carol', username: 'carol', kind: 'api_key', label: 'ci', caps: ['read', 'write'], key_prefix: 'sk_ab12', created_at: '2026-12-01T00:00:00Z', last_used_at: '2026-12-02T00:00:00Z' },
  { id: 'a-pw', identity_id: 'i-alice', username: 'alice', kind: 'password', caps: [], created_at: '2026-12-01T00:00:00Z' },
]
const graph = { members: MEMBERS, authenticators: AUTH, grants: [], session_counts: {} }
const SESSION = { jti: 'jti-123456789', authenticator_id: 'a-key', membership_id: 'm-carol', username: 'carol', kind: 'api_key', expires_at: '2026-12-20T00:00:00Z' }
const routes = { '/api/v1/tenant/sessions': { sessions: [SESSION], page_cap: 1000 } }
const show = async (over = {}) => {
  const calls = await login('alice', { routes })
  const c = { g: graph, gi: { ...graph, people: MEMBERS }, loaded: true, routeId: '', select: vi.fn(), credential: vi.fn(), refresh: vi.fn(), log: vi.fn(), ...over }
  render(wrap(<Credentials ctx={c} />))
  return { c, calls }
}
const row = (name) => screen.getByRole('button', { name: new RegExp('^' + name) })

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('a credential opens under its row', () => {
  it('a click opens it, a second closes it; the row is a button with aria-expanded (so Enter and Space work)', async () => {
    await show()
    const b = row('Carol Diaz')
    expect(b.tagName).toBe('BUTTON')
    expect(b.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(b)
    expect(b.getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByText('sk_ab12…')).toBeTruthy()
    fireEvent.click(b)
    expect(screen.queryByText('sk_ab12…')).toBeNull()
  })

  it('several are open at once; a link opens one', async () => {
    await show()
    fireEvent.click(row('Carol Diaz')); fireEvent.click(row('Alice Moreau'))
    expect(row('Carol Diaz').getAttribute('aria-expanded')).toBe('true')
    expect(row('Alice Moreau').getAttribute('aria-expanded')).toBe('true')
    cleanup(); signOut(); clear()
    await show({ routeId: 'a-pw' })
    expect(row('Alice Moreau').getAttribute('aria-expanded')).toBe('true')
    expect(row('Carol Diaz').getAttribute('aria-expanded')).toBe('false')
  })
})

describe('the actions of an open credential', () => {
  it('lists the sessions it minted, and a click on one opens it', async () => {
    const { c } = await show()
    fireEvent.click(row('Carol Diaz'))
    fireEvent.click(await screen.findByText('jti-1234…'))
    expect(c.select).toHaveBeenCalledWith({ type: 'session', id: 'jti-123456789', session: SESSION })
  })

  it('Revoke asks, then revokes the key; a password has none', async () => {
    const { calls, c } = await show()
    fireEvent.click(row('Alice Moreau'))
    await screen.findByText('Capabilities')
    expect(screen.queryByRole('button', { name: 'Revoke' })).toBeNull()
    fireEvent.click(row('Carol Diaz'))
    fireEvent.click(await screen.findByRole('button', { name: 'Revoke' }))
    fireEvent.click(screen.getByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))
    await waitFor(() => expect(calls.some(([m, p]) => m === 'DELETE' && p.startsWith('/api/v1/tenant/authenticators/a-key'))).toBe(true))
    expect(c.refresh).toHaveBeenCalled()
  })
})
