// The "Shared with" list of an open namespace takes access away as the Grants
// page does (same actions, same confirmations, same line after), and the row
// stays in view. A directory fake with state, as in Grants.remove.test.jsx.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, within, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { choices, openChange, revoke, stopSharing } from '../../test/changeAccess'
import { clear } from '../../lib/cache'
import { NamespaceDetails } from './inspect'
import { accept } from '../../test/confirm'

const NS = { namespace: 'n-orders', display_name: 'orders', owner_membership_id: 'm-bob', scope: { kind: 'data' }, pinned_at: '2026-01-01T00:00:00Z' }
const PEOPLE = ['ana', 'cy', 'bob', 'alice'].map((u) => ({ id: 'm-' + u, username: u, kind: 'person' }))
let dir
let who
const calls = []
const routesOf = (u) => [
  ...(dir.direct[u] ? [{ type: 'direct', access: dir.direct[u] }] : []),
  ...dir.teams.filter((t) => t.seats.includes(u) && t.granted).map((t) => ({ type: 'team', team: t.name, access: 'write', replaced: !!dir.direct[u] })),
]
const itemOf = (u) => {
  const routes = routesOf(u)
  const counted = routes.filter((r) => !r.replaced && r.access !== 'none')
  return { username: u, routes, effective: { access: counted.length ? (counted.some((r) => r.access === 'write') ? 'write' : 'read') : 'none' } }
}
// The real access view lists only the seats that REACH the namespace (cluster/pkg/postgres/access.go:147-175).
const reaches = (it) => it.routes.some((r) => !r.replaced && r.access !== 'none')
const rows = () => [
  ...Object.entries(dir.direct).map(([u, access]) => ({ membership_id: 'm-' + u, username: u, namespace: 'n-orders', source: 'direct', access, kinds: [], ...(routesOf(u).some((r) => r.type === 'team') ? { replaces_team: true } : {}) })),
  ...dir.teams.filter((t) => t.granted).flatMap((t) => t.seats.map((u) => ({ membership_id: 'm-' + u, username: u, namespace: 'n-orders', source: t.name, access: 'write', kinds: [] }))),
]
beforeEach(async () => {
  signOut(); clear(); calls.length = 0; who = 'alice'
  dir = { direct: { cy: 'read' }, teams: [{ name: 'reviewers', seats: ['ana', 'cy'], granted: true }] }
  Element.prototype.scrollIntoView = vi.fn()
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const m = init.method || 'GET'
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (m !== 'GET' && u.pathname !== '/auth/token') calls.push(`${m} ${u.pathname}${u.search}`)
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: who === 'alice', caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/grants' && m === 'GET') return ok({ grants: rows() })
    if (u.pathname === '/api/v1/tenant/grants' && m === 'DELETE') { delete dir.direct[u.searchParams.get('username')]; return ok({}) }
    if (u.pathname === '/api/v1/tenant/access/namespace') {
      const only = u.searchParams.get('username')
      return ok({ items: ['ana', 'cy'].filter((x) => !only || x === only).map(itemOf).filter(reaches), next: '' })
    }
    if (u.pathname === '/api/v1/tenant/teams') return ok({ teams: dir.teams.map((t) => ({ name: t.name, seats: t.seats, grants: t.granted ? [{ namespace: 'n-orders', access: 'write' }] : [] })) })
    const tg = /^\/api\/v1\/tenant\/teams\/([^/]+)\/grants$/.exec(u.pathname)
    if (tg && m === 'DELETE') { dir.teams[0].granted = false; return ok({}) }
    return ok({ ...NS, items: [], grants: [], indexes: [] })
  })
  await api.login('alice', 'x', 'acme')
})
afterEach(cleanup)
const as = async (name) => { signOut(); clear(); who = name; await api.login(name, 'x', 'acme') }
const show = ({ people = PEOPLE, onRefresh = vi.fn() } = {}) => {
  const graph = { members: people, grants: rows() }
  render(<ThemeProvider theme={defaultTheme}><NamespaceDetails ns={NS} graph={graph} grantsTick={0} onQuery={vi.fn()} onSelect={vi.fn()} onRefresh={onRefresh} onShare={vi.fn()} onChangeGrant={vi.fn()} log={vi.fn()} /></ThemeProvider>)
}
const rowOf = async (name) => (await screen.findByRole('button', { name })).closest('[id^="shared-"]')

describe('Shared with, in an open namespace', () => {
  it('a team row offers the same actions as the Grants page, to an administrator', async () => {
    show()
    const ana = (await screen.findAllByText('ana'))[0].closest('[id^="shared-"]')
    expect(ana.textContent).not.toContain('An administrator changes this')
    const win = await openChange(ana)
    expect(choices(win)).toEqual(['Same as the team', 'Read', 'Read and write', 'No access'])
    await waitFor(() => expect(win.getByRole('button', { name: 'Take ana out of the team reviewers' })).toBeTruthy())
    expect(win.getByRole('button', { name: 'Stop sharing orders with the team reviewers' })).toBeTruthy()
  })

  it('revoke over a team grant: the confirm calls out the rise; then a line says what is left, in the namespace, and the row is scrolled to', async () => {
    show()
    const cy = (await screen.findAllByText('cy'))[0].closest('[id^="shared-"]')
    await revoke(cy)
    expect(await screen.findByText('cy then has write access through team reviewers (more than now).')).toBeTruthy()
    accept()
    await waitFor(() => expect(calls).toContain('DELETE /api/v1/tenant/grants?username=cy&namespace=n-orders'))
    const line = await screen.findByRole('status')
    expect(line.textContent).toContain('cy no longer has a direct grant here. cy has write access here through team reviewers.')
    await waitFor(() => expect(Element.prototype.scrollIntoView).toHaveBeenCalled())
    // the row stays, now a team row
    const again = (await screen.findAllByText('cy'))[0].closest('[id^="shared-"]')
    expect(again.textContent).toContain('through the team “reviewers”')
  })

  it('revoke of a direct none (the access view does not list the seat): the confirm reads the grants list and calls out the rise', async () => {
    dir.direct.ana = 'none'
    show()
    const ana = (await screen.findAllByText('ana'))[0].closest('[id^="shared-"]')
    await revoke(ana)
    expect(await screen.findByText(/^ana gets write access through team reviewers \(more than now\)\./)).toBeTruthy()
    accept()
    await waitFor(() => expect(calls).toContain('DELETE /api/v1/tenant/grants?username=ana&namespace=n-orders'))
    expect((await screen.findByRole('status')).textContent).toContain('ana no longer has a direct grant here. ana has write access here through team reviewers.')
  })

  it('removing the team grant lists the seats and ends with the line', async () => {
    show()
    await stopSharing((await screen.findAllByText('ana'))[0].closest('[id^="shared-"]'), 'orders', 'reviewers')
    expect(await screen.findByText(/It ends for 2 members of the team\./)).toBeTruthy()
    expect(screen.getByText('ana loses access.')).toBeTruthy()
    expect(screen.getByText('cy keeps read access through the direct grant.')).toBeTruthy()
    accept()
    expect((await screen.findByRole('status')).textContent).toContain('Team reviewers no longer gives access on orders. 1 member lost access.')
  })

  it('a change is sent one time, and asks for no record of a namespace again', async () => {
    const onRefresh = vi.fn()
    show({ onRefresh })
    await revoke((await screen.findAllByText('cy'))[0].closest('[id^="shared-"]'))
    await screen.findByText(/more than now/)
    accept('Save “Same as the team”')
    await screen.findByRole('status') // the line comes after the change
    expect(calls).toEqual(['DELETE /api/v1/tenant/grants?username=cy&namespace=n-orders'])
    expect(onRefresh.mock.calls).toEqual([[{ records: false }]])
  })

  it('a seat that ended is in the list, says so, and is not in the count', async () => {
    show({ people: PEOPLE.map((p) => (p.username === 'cy' ? { ...p, retired_at: '2026-12-01T00:00:00Z' } : p)) })
    const cy = (await screen.findAllByText('cy'))[0].closest('[id^="shared-"]')
    expect(cy.textContent).toContain('no access · the seat ended')
    expect(screen.getByRole('heading', { name: /^Shared with/ }).textContent).toMatch(/1$/)
  })

  it('an owner without manage: the locked words and the team-grant removal only', async () => {
    await as('bob')
    show()
    const ana = (await screen.findAllByText('ana'))[0].closest('[id^="shared-"]')
    const win = await openChange(ana)
    expect(win.getByText('An administrator changes this. You can remove the team grant on orders.')).toBeTruthy()
    expect(choices(win)).toEqual([])
    expect(win.queryByRole('button', { name: /^Take/ })).toBeNull()
    expect(win.getByRole('button', { name: 'Stop sharing orders with the team reviewers' })).toBeTruthy()
  })
})
