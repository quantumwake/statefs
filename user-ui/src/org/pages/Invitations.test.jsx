// The Invitations page: an invitation opens under its row, with its facts and
// Revoke when it is still usable.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { signOut } from '../../api'
import { clear } from '../../lib/cache'
import { login, wrap, revealed } from '../../test/directory'
import Invitations from './Invitations'

const ahead = (d) => new Date(Date.now() + d * 86400e3).toISOString()
const INV = [
  { id: 'i1', email: 'dana@example.com', is_admin: false, uses_left: 1, uses_total: 1, expires_at: ahead(3), created_by: 'alice' },
  { id: 'i2', email: '', is_admin: true, uses_left: 0, uses_total: 1, expires_at: ahead(3), created_by: 'alice' },
]
const routes = { '/api/v1/tenant/person-invitations': { invitations: INV } }
const show = async (over = {}) => {
  const calls = await login('alice', { routes })
  const c = { g: { members: [{ username: 'alice', display_name: 'Alice Moreau' }] }, people: [{ username: 'alice', display_name: 'Alice Moreau' }], openDialog: vi.fn(), log: vi.fn(), routeId: '', ...over }
  render(wrap(<Invitations ctx={c} />))
  return { c, calls }
}
beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('an invitation opens under its row', () => {
  it('a click opens it, a second closes it', async () => {
    await show()
    const b = await screen.findByRole('button', { name: /dana@example.com/ })
    expect(b.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(b)
    expect(b.getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByText('Made by')).toBeTruthy()
    fireEvent.click(b)
    expect(screen.queryByText('Made by')).toBeNull()
  })

  it('several are open; a link opens one', async () => {
    await show({ routeId: 'i2' })
    const second = await screen.findByRole('button', { name: /Anyone with the link/ })
    await waitFor(() => expect(second.getAttribute('aria-expanded')).toBe('true'))
    fireEvent.click(screen.getByRole('button', { name: /dana@example.com/ }))
    expect(screen.getAllByText('Made by')).toHaveLength(2)
  })

  it('Revoke is only on an invitation that is still usable, asks first, then revokes it', async () => {
    const { calls } = await show()
    fireEvent.click(await screen.findByRole('button', { name: /Anyone with the link/ }))
    await screen.findByText('Made by')
    expect(screen.queryByRole('button', { name: 'Revoke' })).toBeNull() // used: no uses left
    fireEvent.click(screen.getByRole('button', { name: /dana@example.com/ }))
    fireEvent.click(await screen.findByRole('button', { name: 'Revoke' }))
    fireEvent.click(screen.getByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))
    await waitFor(() => expect(calls).toContainEqual(['DELETE', '/api/v1/tenant/person-invitations/i1', undefined]))
  })

  it('shows why there is no list for a seat that may not read it', async () => {
    await login('carol', { routes: { '/api/v1/tenant/person-invitations': { status: 403, body: { error: 'no' } } } })
    render(wrap(<Invitations ctx={{ g: { members: [] }, openDialog: vi.fn(), log: vi.fn() }} />))
    expect(await screen.findByText('Invitations are for admins')).toBeTruthy()
  })
})

describe('a link brings its row into view', () => {
  it('scrolls the linked row, once the page has drawn it', async () => {
    const seen = await revealed(async (seen) => {
      await show({ routeId: 'i2' })
      await waitFor(() => expect(seen).toContain('invitation-i2'))
    })
    expect(seen).toContain('invitation-i2')
  })
})
