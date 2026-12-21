// The App shows a stopped action (ui/Stopped.jsx) in the organization that the
// person switched to.
import { it, expect, vi, afterEach } from 'vitest'
import { render, screen, cleanup, act } from '@testing-library/react'
import App from './App'
import { api, session, signOut } from './api'
import { inOneOrg } from './lib/oneOrg'

vi.mock('./org/OrgShell', () => ({ default: () => <p>the shell of {session.tenant()}</p> }))
afterEach(() => { cleanup(); signOut(); window.history.replaceState(null, '', '/') })

it('says what stopped, and which steps are done', async () => {
  global.fetch = vi.fn(async (url, init = {}) => {
    const tenant = String(url) === '/auth/token' ? JSON.parse(init.body).tenant : ''
    return { ok: true, status: 200, json: async () => (tenant ? { token: 't-' + tenant, tenant, memberships: ['acme', 'lab'], claims: { sub: 'alice', tenant } } : {}) }
  })
  await api.login('alice', 'x', 'acme')
  window.history.replaceState(null, '', '/o/acme')
  render(<App />)
  expect(await screen.findByText('the shell of acme')).toBeTruthy()
  await act(async () => {
    const err = await inOneOrg('Creating talk', async (a) => {
      await a.createNamespace('talk')
      await api.switchTenant('lab')
      await a.addGrant('bob', 'n1', 'read')
    }).catch((e) => e)
    expect(err.message).toBe('Creating talk stopped, because you left acme. Done before that: “talk” was created.')
  })
  expect(screen.getByText('An action stopped')).toBeTruthy()
  expect(screen.getByRole('listitem').textContent).toBe('“talk” was created')
})
