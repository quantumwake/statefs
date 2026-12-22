// The Enrollment page: an agent invitation opens under its row, with its facts
// and Revoke when it is still usable.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { signOut } from '../../api'
import { clear } from '../../lib/cache'
import { login, wrap, revealed } from '../../test/directory'
import Enrollment from './Enrollment'
import { accept } from '../../test/confirm'

const ahead = (d) => new Date(Date.now() + d * 86400e3).toISOString()
const INV = [
  { id: 'g1', name_prefix: 'scout', kind: 'agent', caps: ['read', 'write'], uses_left: -1, uses_total: -1, created_identities: 4, live_identities: 2, expires_at: ahead(30) },
  { id: 'g2', name_prefix: 'old', kind: 'service', caps: ['read'], uses_left: 0, uses_total: 2, created_identities: 2, live_identities: 0, expires_at: ahead(30) },
]
const routes = { '/api/v1/tenant/invitations': { invitations: INV } }
const show = async (over = {}) => {
  const calls = await login('alice', { routes })
  const c = { g: { members: [] }, enrollment: { enroll: null, begin: vi.fn(), dismiss: vi.fn() }, log: vi.fn(), routeId: '', ...over }
  render(wrap(<Enrollment ctx={c} />))
  return { calls }
}
beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('an agent invitation opens under its row', () => {
  it('a click opens it, a second closes it', async () => {
    await show()
    const b = await screen.findByRole('button', { name: /^scout/ })
    expect(b.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(b)
    expect(b.getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByText('4 (2 active)')).toBeTruthy()
    fireEvent.click(b)
    expect(screen.queryByText('4 (2 active)')).toBeNull()
  })

  it('a link opens one; several are open', async () => {
    await show({ routeId: 'g2' })
    const old = await screen.findByRole('button', { name: /^old/ })
    await waitFor(() => expect(old.getAttribute('aria-expanded')).toBe('true'))
    fireEvent.click(screen.getByRole('button', { name: /^scout/ }))
    expect(screen.getAllByText('Members made')).toHaveLength(2)
  })

  it('Revoke is on a usable one only, asks first, then revokes', async () => {
    const { calls } = await show()
    fireEvent.click(await screen.findByRole('button', { name: /^old/ }))
    await screen.findByText('Members made')
    expect(screen.getAllByRole('button', { name: 'Revoke' })).toHaveLength(1) // the form above, not an invitation
    fireEvent.click(screen.getByRole('button', { name: /^scout/ }))
    await waitFor(() => expect(screen.getAllByRole('button', { name: 'Revoke' })).toHaveLength(2))
    fireEvent.click(screen.getAllByRole('button', { name: 'Revoke' })[1])
    accept()
    await waitFor(() => expect(calls).toContainEqual(['DELETE', '/api/v1/tenant/invitations/g1', undefined]))
  })
})

describe('a link brings its row into view', () => {
  it('scrolls the linked row, once the page has drawn it', async () => {
    const seen = await revealed(async (seen) => {
      await show({ routeId: 'g2' })
      await waitFor(() => expect(seen).toContain('agent-invitation-g2'))
    })
    expect(seen).toContain('agent-invitation-g2')
  })
})

describe('the text about the link', () => {
  it('promises one line, and names no command that fails on a new machine', async () => {
    await show()
    expect((await screen.findByText(/^For a service or agent member/)).textContent).toContain('You get one line to run on its machine')
    expect(document.body.textContent).not.toMatch(/statefs (enroll|keygen)/)
  })
})
