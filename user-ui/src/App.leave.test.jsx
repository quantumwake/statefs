// Leave, through the whole app: the person lands on the account screen, and the
// token of the organization is gone.
import { it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import App from './App'
import { api, session, setIdToken, signOut } from './api'

let calls, hold, gone
beforeEach(() => {
  signOut(); calls = []; hold = null; gone = false
  let mine = [{ slug: 'acme', display_name: 'Acme Research', is_admin: true }, { slug: 'lab', display_name: 'Lab', is_admin: false }]
  global.fetch = vi.fn(async (url, init = {}) => {
    const p = new URL(url, 'http://x').pathname
    const want = p === '/auth/token' ? JSON.parse(init.body).tenant || 'acme' : ''
    const ok = (out, status = 200) => ({ ok: true, status, json: async () => out })
    calls.push(`${init.method || 'GET'} ${p}`)
    if (p === '/auth/token') return ok({ token: 't', tenant: want, claims: { sub: 'alice', tenant: want, membership: 'm-alice', is_admin: true } })
    if (p === '/api/v1/account/tenants/acme') { if (hold) await hold; if (gone) return { ok: false, status: 404, json: async () => ({ error: 'not a member of that tenant', code: 'not_a_member' }) }; mine = mine.slice(1); return ok(null, 204) }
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

it('Back into another organization before the answer: the person stays there, with its token', async () => {
  setIdToken('id-token')
  await api.login('alice', 'x', 'acme')
  window.history.replaceState(null, '', '/o/acme/organization/leave')
  render(<App />)
  fireEvent.click(await screen.findByRole('button', { name: 'Leave…' }))
  fireEvent.change(await screen.findByPlaceholderText('acme'), { target: { value: 'acme' } })
  let answer
  hold = new Promise((r) => { answer = r })
  fireEvent.click(screen.getByRole('button', { name: 'Leave' }))
  window.history.pushState(null, '', '/o/lab')
  window.dispatchEvent(new PopStateEvent('popstate'))
  await waitFor(() => expect(session.tenant()).toBe('lab'))
  answer()
  expect((await screen.findAllByText('left acme')).length).toBeGreaterThan(0)
  expect(window.location.pathname).toBe('/o/lab')
  expect(session.tenant()).toBe('lab')
})

it('the account screen reads "not a member" as left, too', async () => {
  gone = true
  setIdToken('id-token')
  window.history.replaceState(null, '', '/account')
  render(<App />)
  fireEvent.click(await screen.findByRole('button', { name: 'Leave an organization…' }))
  fireEvent.click(await screen.findByRole('button', { name: 'Leave' }))
  expect(await screen.findByText(/^You left acme/)).toBeTruthy()
})
