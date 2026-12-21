// A change of access changes no record of a namespace. A member can have 250
// namespaces, so a save must not read all their records again; a real refresh does.
import { it, expect, beforeEach, afterEach, vi } from 'vitest'
import { act, render, renderHook, screen, cleanup, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../api'
import { clear, invalidate } from '../lib/cache'
import { openChange, saveChoice } from '../test/changeAccess'
import { useNamespaceMetas } from './inspect/inspect'
import OrgShell from './OrgShell'

vi.mock('../graph/AccessGraph', () => ({ default: () => null }))

const MEMBERS = [{ id: 'm-alice', identity_id: 'i-1', username: 'alice', kind: 'person', is_admin: true }, { id: 'm-coder', identity_id: 'i-2', username: 'coder', kind: 'agent' }]
let records
let access
beforeEach(async () => {
  signOut(); clear(); records = []; access = { 'n-1': 'read', 'n-2': 'read', 'n-3': 'read' }
  Element.prototype.scrollIntoView = vi.fn()
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    const one = /\/cluster\/namespaces\/([^/]+)$/.exec(u.pathname)
    if (one) { records.push(one[1]); return ok({ namespace: one[1], display_name: 'name-' + one[1], owner_membership_id: 'm-alice' }) }
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/graph') return ok({ tenant: { slug: 'acme' }, members: MEMBERS, authenticators: [], grants: [], namespace_count: 3, owned_counts: {}, granted_counts: {}, session_counts: {}, page_cap: 1000 })
    if (u.pathname === '/api/v1/tenant/teams') return ok({ teams: [] })
    if (u.pathname === '/api/v1/tenant/grants' && init.method === 'POST') { const b = JSON.parse(init.body); access[b.namespace] = b.access; return ok({}) }
    if (u.pathname === '/api/v1/tenant/grants') return ok({ grants: Object.entries(access).map(([namespace, a]) => ({ membership_id: 'm-coder', username: 'coder', namespace, source: 'direct', access: a, kinds: [] })) })
    if (u.pathname === '/api/v1/tenant/access/namespace') { const a = access[u.searchParams.get('namespace')]; return ok({ items: [{ username: 'coder', routes: [{ type: 'direct', access: a }], effective: { access: a } }], next: '' }) }
    return ok({})
  })
  await api.login('alice', 'x', 'acme')
})
afterEach(cleanup)

it('a save on the Members page reads no record', async () => {
  render(<ThemeProvider theme={defaultTheme}><OrgShell config={{ product: {}, plugins: [] }} route={{ section: 'members', id: 'm-coder' }} activity={{ log: vi.fn(), events: [], flash: '' }} onSwitch={vi.fn()} onAccount={vi.fn()} onSignOut={vi.fn()} /></ThemeProvider>)
  const row = (await screen.findByText('name-n-2')).closest('[id^="granted-"]')
  expect(records.sort()).toEqual(['n-1', 'n-2', 'n-3'])
  records.length = 0
  await saveChoice(await openChange(row), 'Read and write')
  await waitFor(() => expect(screen.getByText('name-n-2').closest('[id^="granted-"]').textContent).toContain('can write'))
  expect(records).toEqual([])
})

it('a list that gets a row reads only the new record, and a refresh reads each one time', async () => {
  const { result, rerender } = renderHook(({ ids }) => useNamespaceMetas(ids), { initialProps: { ids: ['n-1', 'n-2'] } })
  await waitFor(() => expect(result.current['n-2']?.display_name).toBe('name-n-2'))
  records.length = 0
  rerender({ ids: ['n-1', 'n-2', 'n-3'] })
  await waitFor(() => expect(result.current['n-3']?.display_name).toBe('name-n-3'))
  expect(records).toEqual(['n-3'])
  records.length = 0
  await act(async () => { invalidate(''); await new Promise((r) => setTimeout(r, 20)) })
  expect(records.sort()).toEqual(['n-1', 'n-2', 'n-3'])
})
