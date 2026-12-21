// The "Granted" list in a member's open row takes access away as the Grants
// page does: the same actions, confirmations and line after, in that area, and
// the row stays in view. A directory fake with state; the host re-reads the
// grants on onRefresh, as the shell does.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { useState } from 'react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { changeButton, choices, openChange, revoke } from '../../test/changeAccess'
import { clear } from '../../lib/cache'
import { GrantedList } from './inspect'

const PEOPLE = ['ana', 'cy', 'bob', 'alice'].map((u) => ({ id: 'm-' + u, username: u, kind: 'person' }))
const NSMETA = { 'n-orders': { namespace: 'n-orders', display_name: 'orders', owner_membership_id: 'm-bob' }, 'n-solo': { namespace: 'n-solo', display_name: 'solo', owner_membership_id: 'm-bob' } }
let dir
let who
let caps
const calls = []
const routesOf = (u, ns) => [
  ...(dir.direct.find((d) => d.u === u && d.ns === ns) ? [{ type: 'direct', access: dir.direct.find((d) => d.u === u && d.ns === ns).access }] : []),
  ...dir.teams.filter((t) => t.seats.includes(u) && t.ns.includes(ns)).map((t) => ({ type: 'team', team: t.name, access: 'write', replaced: dir.direct.some((d) => d.u === u && d.ns === ns) })),
]
const itemOf = (u, ns) => {
  const routes = routesOf(u, ns)
  const counted = routes.filter((r) => !r.replaced && r.access !== 'none')
  return { username: u, routes, effective: { access: counted.some((r) => r.access === 'write') ? 'write' : counted.length ? 'read' : 'none' } }
}
// The real access view lists only the seats that REACH the namespace (cluster/pkg/postgres/access.go:147-175).
const reaches = (it) => it.routes.some((r) => !r.replaced && r.access !== 'none')
const rows = () => [
  ...dir.direct.map((d) => ({ membership_id: 'm-' + d.u, username: d.u, namespace: d.ns, source: 'direct', access: d.access, kinds: [], ...(routesOf(d.u, d.ns).some((r) => r.type === 'team') ? { replaces_team: true } : {}) })),
  ...dir.teams.flatMap((t) => t.seats.flatMap((u) => t.ns.map((ns) => ({ membership_id: 'm-' + u, username: u, namespace: ns, source: t.name, access: 'write', kinds: [] })))),
]
beforeEach(async () => {
  signOut(); clear(); calls.length = 0; who = 'alice'; caps = ['read', 'write', 'own', 'manage']
  dir = { direct: [{ u: 'cy', ns: 'n-orders', access: 'read' }, { u: 'cy', ns: 'n-solo', access: 'write' }], teams: [{ name: 'reviewers', seats: ['ana', 'cy'], ns: ['n-orders'] }] }
  Element.prototype.scrollIntoView = vi.fn()
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const m = init.method || 'GET'
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (m !== 'GET' && u.pathname !== '/auth/token') calls.push(`${m} ${u.pathname}${u.search}`)
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: who === 'alice', caps } })
    if (u.pathname === '/api/v1/tenant/grants' && m === 'GET') return ok({ grants: rows().filter((g) => !u.searchParams.get('username') || g.username === u.searchParams.get('username')) })
    if (u.pathname === '/api/v1/tenant/grants' && m === 'DELETE') { dir.direct = dir.direct.filter((d) => !(d.u === u.searchParams.get('username') && d.ns === u.searchParams.get('namespace'))); return ok({}) }
    if (u.pathname === '/api/v1/tenant/access/namespace') return ok({ items: [itemOf(u.searchParams.get('username'), u.searchParams.get('namespace'))].filter(reaches), next: '' })
    if (u.pathname === '/api/v1/tenant/teams') return ok({ teams: dir.teams.map((t) => ({ name: t.name, seats: t.seats, grants: t.ns.map((n) => ({ namespace: n, access: 'write' })) })) })
    const mm = /\/namespaces\/([^/]+)$/.exec(u.pathname)
    if (mm && NSMETA[decodeURIComponent(mm[1])]) return ok(NSMETA[decodeURIComponent(mm[1])])
    return ok(NSMETA['n-orders'])
  })
  await api.login('alice', 'x', 'acme')
})
afterEach(cleanup)
const as = async (name) => { signOut(); clear(); who = name; await api.login(name, 'x', 'acme') }

function Host({ member }) {
  // the graph holds the direct grants only, as the directory's graph does
  const direct = () => rows().filter((g) => g.source === 'direct')
  const [grants, setGrants] = useState(direct())
  return <GrantedList member={member} graph={{ members: PEOPLE, grants }} onSelect={vi.fn()} onRefresh={() => setGrants(direct())} onChangeGrant={vi.fn()} log={vi.fn()} />
}
const show = (name) => render(<ThemeProvider theme={defaultTheme}><Host member={PEOPLE.find((p) => p.username === name)} /></ThemeProvider>)
const rowOf = async (text) => (await screen.findByText(text)).closest('[id^="granted-"]')
const accept = () => fireEvent.click(screen.getByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))

describe("Granted, in a member's open row", () => {
  it('a team row offers the same actions as the Grants page, to an administrator', async () => {
    show('ana')
    const r = await rowOf('orders')
    expect(r.textContent).toContain('can write · through the team “reviewers”')
    const win = await openChange(r)
    expect(choices(win)).toEqual(['Same as the team', 'Read', 'Read and write', 'No access'])
    expect(win.getByRole('button', { name: 'Take ana out of the team reviewers' })).toBeTruthy()
    expect(win.getByRole('button', { name: 'Stop sharing orders with the team reviewers' })).toBeTruthy()
  })

  it('a direct row over a team grant: Revoke and No access; the confirm calls out the rise; the line shows in this area; the row stays in view', async () => {
    show('cy')
    const r = await rowOf('orders')
    expect(r.textContent).toContain('can read · set for this person, instead of the team “reviewers”')
    await revoke(r)
    expect(await screen.findByText('cy then has write access through team reviewers (more than now).')).toBeTruthy()
    accept()
    await waitFor(() => expect(calls).toContain('DELETE /api/v1/tenant/grants?username=cy&namespace=n-orders'))
    expect((await screen.findByRole('status')).textContent).toContain('cy no longer has a direct grant here. cy has write access here through team reviewers.')
    await waitFor(() => expect(Element.prototype.scrollIntoView).toHaveBeenCalled())
    expect((await rowOf('orders')).textContent).toContain('can write · through the team “reviewers”')
  })

  it('a direct row with no team: the confirm says loses access, then the row is gone and the line stays', async () => {
    show('cy')
    const r = await rowOf('solo')
    await revoke(r)
    expect(await screen.findByText('cy loses access.')).toBeTruthy()
    accept()
    expect((await screen.findByRole('status')).textContent).toContain('cy has no access here now.')
    await waitFor(() => expect(screen.queryByText('solo')).toBeNull())
  })

  it('an administrator without manage (and not the owner): the locked words, and no button to act', async () => {
    caps = ['read', 'write', 'own']
    await as('alice')
    show('ana')
    const r = await rowOf('orders')
    expect(r.textContent).toContain('An administrator changes this')
    expect(r.textContent).not.toContain('You can remove')
    expect(changeButton(r)).toBeNull()
  })
})
