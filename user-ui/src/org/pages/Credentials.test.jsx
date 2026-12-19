// The Credentials page: a credential opens under its row, with its facts, the
// sessions it minted and revoke.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, within } from '@testing-library/react'
import { signOut } from '../../api'
import { clear } from '../../lib/cache'
import { login, wrap, revealed } from '../../test/directory'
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
  it('lists the sessions it minted, and a click on one opens it in the card, from the object', async () => {
    const { c } = await show()
    fireEvent.click(row('Carol Diaz'))
    const b = (await screen.findByText('jti-1234…')).closest('button')
    expect(b.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(b)
    expect(b.getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByText('jti-123456789')).toBeTruthy() // the Jti line
    expect(screen.queryByText('Minted by')).toBeNull() // the card is the credential
    expect(c.select).not.toHaveBeenCalled()
    fireEvent.click(b)
    expect(screen.queryByText('jti-123456789')).toBeNull()
  })

  it('a session past the first 50 opens too: the card holds the object', async () => {
    const ALL = Array.from({ length: 120 }, (_, i) => ({ ...SESSION, jti: 'jti-' + String(i).padStart(4, '0') + '-long' }))
    cleanup(); signOut(); clear()
    await login('alice', { routes: { '/api/v1/tenant/sessions': ({ url }) => { const l = +url.searchParams.get('limit'), o = +url.searchParams.get('offset'); return { sessions: ALL.slice(o, o + l), page_cap: 1000 } } } })
    render(wrap(<Credentials ctx={{ g: graph, gi: { ...graph, people: MEMBERS }, loaded: true, routeId: '', select: vi.fn(), credential: vi.fn(), refresh: vi.fn(), log: vi.fn() }} />))
    fireEvent.click(row('Carol Diaz'))
    await screen.findByText('jti-0000…')
    for (const last of ['jti-0099…', 'jti-0100…']) {
      if (screen.queryByText(last)) continue
      const card = screen.getByText('jti-0000…').closest('button').parentElement.parentElement
      fireEvent.click(within(card).getByRole('button', { name: /more/i }))
      await screen.findByText(last)
    }
    fireEvent.click((await screen.findByText('jti-0100…')).closest('button'))
    expect(await screen.findByText('jti-0100-long')).toBeTruthy()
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

describe('a link brings its row into view', () => {
  it('scrolls the linked row, once the page has drawn it', async () => {
    const seen = await revealed(async (seen) => {
      await show({ routeId: 'a-key' })
      await waitFor(() => expect(seen).toContain('credential-a-key'))
    })
    expect(seen).toContain('credential-a-key')
  })
})
