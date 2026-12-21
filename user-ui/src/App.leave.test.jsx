// Leave, through the whole app: the person lands on the account screen, and the
// token of the organization is gone.
import { it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import App from './App'
import { api, session, setIdToken, signOut } from './api'

let calls
beforeEach(() => {
  signOut(); calls = []
  let mine = [{ slug: 'acme', display_name: 'Acme Research', is_admin: true }, { slug: 'lab', display_name: 'Lab', is_admin: false }]
  global.fetch = vi.fn(async (url, init = {}) => {
    const p = new URL(url, 'http://x').pathname
    const ok = (out, status = 200) => ({ ok: true, status, json: async () => out })
    calls.push(`${init.method || 'GET'} ${p}`)
    if (p === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true } })
    if (p === '/api/v1/account/tenants/acme') { mine = mine.slice(1); return ok(null, 204) }
    if (p === '/api/v1/account') return ok({ exists: true, signup: 'open', tenants: mine, mapped_tenants: [] })
    return ok({})
  })
})
afterEach(() => { cleanup(); signOut() })

it('leaves for the account screen, says so, and holds no token of that organization', async () => {
  setIdToken('id-token')
  await api.login('alice', 'x', 'acme')
  window.history.replaceState(null, '', '/o/acme/organization/leave')
  render(<App />)
  fireEvent.click(await screen.findByRole('button', { name: 'Leave…' }))
  fireEvent.change(await screen.findByPlaceholderText('acme'), { target: { value: 'acme' } })
  calls.length = 0
  fireEvent.click(screen.getByRole('button', { name: 'Leave' }))
  expect(await screen.findByText('You left acme.')).toBeTruthy()
  expect(window.location.pathname).toBe('/account')
  expect(session.active()).toBe(false)
  expect(session.hasAccount()).toBe(true)
  expect(await screen.findByRole('button', { name: 'Open Lab' })).toBeTruthy()
  expect(screen.queryByRole('button', { name: /^Open Acme/ })).toBeNull()
  await waitFor(() => expect(calls.filter((c) => c.startsWith('GET /api/v1/tenant'))).toEqual([]))
})
