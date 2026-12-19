// The access sections (identity views A and C): the paths as a list, a
// replaced route struck through, and nothing at all on 404 (a caller who may
// not read the answer, or a directory without the route).
import { it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, cleanup, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { SeatAccess, NamespaceAccess } from './accessPaths'

const dee = {
  items: [{
    namespace: 'orders', display_name: 'orders',
    effective: { access: 'write', kinds: ['post.comment'] },
    routes: [{ type: 'direct', access: 'write', kinds: [] }, { type: 'team', team: 'reviewers', access: 'write', kinds: ['post.decision'], replaced: true }],
  }],
  next: '',
}

// answer: fetch that signs in, then answers path with status and body.
function answer(path, status, body) {
  global.fetch = vi.fn(async (url) => {
    const u = String(url)
    if (u.includes('/auth/token')) return { ok: true, status: 200, json: async () => ({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } }) }
    if (u.includes(path)) return { ok: status < 400, status, json: async () => body }
    return { ok: true, status: 200, json: async () => ({}) }
  })
}

const show = (ui) => render(<ThemeProvider theme={defaultTheme}>{ui}</ThemeProvider>)

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

it('view A lists what a seat gets and every route, with the replaced one marked', async () => {
  answer('/api/v1/tenant/access/seat', 200, dee)
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'dee' }} />)
  expect(await screen.findByText('Access · 1')).toBeTruthy()
  expect(screen.getByText('may write: comment')).toBeTruthy()
  expect(screen.getByText('direct grant: write')).toBeTruthy()
  const replaced = screen.getByText('team reviewers: write · decision')
  expect(replaced.className).toContain('line-through')
  expect(screen.getByText('(replaced by the direct grant)')).toBeTruthy()
  expect(screen.getByRole('button', { name: 'Show as a graph' })).toBeTruthy()
  expect(global.fetch.mock.calls.some(([u]) => String(u).includes('/api/v1/tenant/access/seat?username=dee'))).toBe(true)
})

it('view C names each seat', async () => {
  answer('/api/v1/tenant/access/namespace', 200, { items: [{ username: 'dee', member_kind: 'person', ...dee.items[0] }], next: 'c2' })
  await api.login('alice', 'x', 'acme')
  show(<NamespaceAccess ns={{ namespace: 'orders', display_name: 'orders' }} />)
  expect(await screen.findByText('Who has access · 1+')).toBeTruthy()
  expect(screen.getByText('dee')).toBeTruthy()
  expect(screen.getByRole('button', { name: 'More' })).toBeTruthy()
})

it('shows nothing on 404', async () => {
  answer('/api/v1/tenant/access/seat', 404, { error: 'no such seat' })
  await api.login('alice', 'x', 'acme')
  const { container } = show(<SeatAccess member={{ username: 'carol' }} />)
  await waitFor(() => expect(global.fetch.mock.calls.some(([u]) => String(u).includes('/access/seat'))).toBe(true))
  await waitFor(() => expect(container.textContent).toBe(''))
})

it('says so when a seat reaches nothing', async () => {
  answer('/api/v1/tenant/access/seat', 200, { items: [], next: '' })
  await api.login('alice', 'x', 'acme')
  show(<SeatAccess member={{ username: 'fay' }} />)
  expect(await screen.findByText('Reaches no namespace.')).toBeTruthy()
  expect(screen.queryByRole('button', { name: 'Show as a graph' })).toBeNull()
})
