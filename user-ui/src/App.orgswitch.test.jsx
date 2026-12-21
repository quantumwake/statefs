// Two addresses one after the other (Back, Forward, a link): the App ends in the
// organization of the last one, in whatever order the directory answers.
import { it, expect, vi, afterEach } from 'vitest'
import { render, screen, cleanup, act } from '@testing-library/react'
import App from './App'
import { api, session, signOut } from './api'

vi.mock('./org/OrgShell', () => ({ default: ({ activity }) => <p>the shell of {session.tenant()}{activity.events.map((e) => e.m).join()}</p> }))
afterEach(() => { cleanup(); signOut(); window.history.replaceState(null, '', '/') })

const waiting = {}
const ok = (body) => ({ ok: true, status: 200, json: async () => body })
const tokenFor = (tenant) => ok({ token: 't-' + tenant, tenant, memberships: ['acme', 'lab', 'zed'], claims: { sub: 'alice', tenant } })
const go = (path) => act(async () => { window.history.pushState(null, '', path); window.dispatchEvent(new PopStateEvent('popstate')) })
const answer = (tenant, res = tokenFor(tenant)) => act(async () => { waiting[tenant](res); await new Promise((r) => setTimeout(r, 0)) })

const start = async () => {
  global.fetch = vi.fn((url, init = {}) => {
    if (String(url) !== '/auth/token') return Promise.resolve(ok({}))
    const { tenant } = JSON.parse(init.body)
    return new Promise((r) => { waiting[tenant] = r })
  })
  const signedIn = api.login('alice', 'x', 'acme')
  waiting.acme(tokenFor('acme'))
  await signedIn
  window.history.replaceState(null, '', '/o/acme')
  render(<App />)
  await screen.findByText('the shell of acme')
}

it.each([['lab', 'zed'], ['zed', 'lab']])('answers in the order %s, %s', async (first, second) => {
  await start()
  await go('/o/lab')
  await go('/o/zed')
  await answer(first)
  await answer(second)
  expect(screen.getByText('the shell of zed')).toBeTruthy()
  expect(window.location.pathname).toBe('/o/zed')
  expect(global.fetch.mock.calls.filter(([u]) => String(u) === '/auth/token')).toHaveLength(3) // no way back to acme
})

it('an organization that refuses puts the address back', async () => {
  await start()
  await go('/o/lab')
  await answer('lab', { ok: false, status: 403, json: async () => ({ error: 'no seat', code: 'no_seat' }) })
  expect(window.location.pathname).toMatch(/^\/o\/acme/)
  expect(screen.getByText('the shell of acme')).toBeTruthy()
})
