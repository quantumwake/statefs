// The App shows a stopped action (ui/Stopped.jsx) in the organization that the
// person switched to.
import { it, expect, vi, afterEach } from 'vitest'
import { render, screen, cleanup, act, fireEvent } from '@testing-library/react'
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

  // A second stop waits for the first to be closed.
  await act(async () => {
    await inOneOrg('Adding members to writers', async (a) => { await api.switchTenant('acme'); await a.addTeamSeat('writers', 'bob') }).catch(() => {})
  })
  const dialog = () => screen.getByRole('dialog').textContent
  const close = () => fireEvent.click(screen.getByText('Close')) // the word, not the cross of the dialog
  expect(dialog()).toContain('Creating talk')
  close()
  expect(dialog()).toContain('Adding members to writers')
  close()
  expect(screen.queryByRole('dialog')).toBeNull()
})

it('a last step that gets its 401 after the switch is a stop too, when the action hides the error', async () => {
  global.fetch = vi.fn(async (url, init = {}) => {
    if (String(url) === '/auth/token') {
      const { tenant } = JSON.parse(init.body)
      return { ok: true, status: 200, json: async () => ({ token: 't-' + tenant, tenant, memberships: ['acme', 'lab'], claims: { sub: 'alice', tenant } }) }
    }
    await api.switchTenant('lab')
    return { ok: false, status: 401, json: async () => ({ error: 'token expired' }) }
  })
  await api.login('alice', 'x', 'acme')
  const err = await inOneOrg('Sharing talk', async (a) => { try { await a.addGrant('bob', 'n1', 'read') } catch { /* it goes on */ } }).catch((e) => e)
  expect(err.code).toBe('org_changed')
  expect(err.message).toBe('Sharing talk stopped, because you left acme. Nothing was changed.')
  expect(session.tenant()).toBe('lab')
})

it('an error of the action itself, and its answer, pass through', async () => {
  global.fetch = vi.fn(async () => ({ ok: true, status: 200, json: async () => ({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme' } }) }))
  await api.login('alice', 'x', 'acme')
  const own = new Error('refused')
  await expect(inOneOrg('x', async () => { throw own })).rejects.toBe(own)
  await expect(inOneOrg('x', async () => 7)).resolves.toBe(7)
})
