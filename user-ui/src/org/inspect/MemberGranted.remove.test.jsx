// The "Granted" list in a member's open row takes access away as the Grants
// page does: the same actions, confirmations and line after, in that area, and
// the row stays in view. A directory fake with state; the host re-reads the
// grants on onRefresh, as the shell does.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { useState } from 'react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { changeButton, choices, openChange, revoke, stopSharing, takeOut } from '../../test/changeAccess'
import { clear } from '../../lib/cache'
import { GrantedList } from './inspect'
import { accept } from '../../test/confirm'

const PEOPLE = ['ana', 'cy', 'bob', 'alice'].map((u) => ({ id: 'm-' + u, username: u, kind: 'person' }))
const NSMETA = { 'n-orders': { namespace: 'n-orders', display_name: 'orders', owner_membership_id: 'm-bob' }, 'n-solo': { namespace: 'n-solo', display_name: 'solo', owner_membership_id: 'm-bob' } }
let dir
let who
let caps
const calls = []
const records = [] // the records that were read, by id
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
  signOut(); clear(); calls.length = 0; records.length = 0; who = 'alice'; caps = ['read', 'write', 'own', 'manage']
  dir = { direct: [{ u: 'cy', ns: 'n-orders', access: 'read' }, { u: 'cy', ns: 'n-solo', access: 'write' }], teams: [{ name: 'reviewers', seats: ['ana', 'cy'], ns: ['n-orders'] }] }
  Element.prototype.scrollIntoView = vi.fn()
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const m = init.method || 'GET'
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (m === 'GET' && u.pathname.includes('/cluster/namespaces/')) records.push(u.pathname.split('/').pop())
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

function Host({ member, people = PEOPLE, onRefresh }) {
  // the graph holds the direct grants only, as the directory's graph does
  const direct = () => rows().filter((g) => g.source === 'direct')
  const [grants, setGrants] = useState(direct())
  return <GrantedList member={member} graph={{ members: people, grants }} onSelect={vi.fn()} onRefresh={(what) => { onRefresh?.(what); setGrants(direct()) }} onChangeGrant={vi.fn()} log={vi.fn()} />
}
const show = (name, over = {}) => render(<ThemeProvider theme={defaultTheme}><button id={`member-m-${name}`} aria-expanded>row</button><Host member={PEOPLE.find((p) => p.username === name)} {...over} /></ThemeProvider>)
const rowOf = async (text) => (await screen.findByText(text)).closest('[id^="granted-"]')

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

  it('an administrator without manage cannot change a direct grant either: the directory refuses it', async () => {
    caps = ['read', 'write', 'own']
    await as('alice')
    show('cy')
    const r = await rowOf('solo')
    expect(r.textContent).toContain('An administrator changes this')
    expect(changeButton(r)).toBeNull()
  })

  it('two teams: each button sends the change for its own team, one time', async () => {
    dir.teams.push({ name: 'writers', seats: ['ana'], ns: ['n-orders'] })
    show('ana')
    await takeOut(await rowOf('orders'), 'ana', 'writers')
    expect(await screen.findByText(/^Take ana out of the team writers\?/)).toBeTruthy()
    accept('Take out of the team')
    await screen.findByRole('status') // the line comes after the change
    expect(calls).toEqual(['DELETE /api/v1/tenant/teams/writers/members/ana'])
    calls.length = 0
    dir.teams[1].seats = ['ana']
    await stopSharing(await rowOf('orders'), 'orders', 'writers')
    expect(await screen.findByText(/^Stop sharing orders with the team writers\?/)).toBeTruthy()
    accept('Stop sharing')
    await waitFor(() => expect(calls).toEqual(['DELETE /api/v1/tenant/teams/writers/grants?namespace=n-orders']))
  })

  it('the question about a team names each member of it, not only the one that is open', async () => {
    const real = global.fetch
    global.fetch = vi.fn(async (url, init) => {
      const u = new URL(url, 'http://x')
      if (!u.pathname.endsWith('/access/namespace') || u.searchParams.get('username')) return real(url, init)
      return { ok: true, status: 200, json: async () => ({ items: ['ana', 'cy'].map((n) => itemOf(n, 'n-orders')).filter(reaches), next: '' }) }
    })
    dir.direct = []
    show('ana')
    await stopSharing(await rowOf('orders'), 'orders', 'reviewers')
    expect(await screen.findByText('ana loses access.')).toBeTruthy()
    expect(screen.getByText('cy loses access.')).toBeTruthy()
  })

  it('a change reads no record of a namespace again, also when the row goes; focus then goes to the row of the member', async () => {
    const onRefresh = vi.fn()
    show('cy', { onRefresh })
    const r = await rowOf('solo')
    await waitFor(() => expect(records.sort()).toEqual(['n-orders', 'n-solo']))
    records.length = 0
    await revoke(r)
    await screen.findByText('cy loses access.')
    accept('Save “No access”')
    await waitFor(() => expect(screen.queryByText('solo')).toBeNull())
    expect(onRefresh).toHaveBeenCalledWith({ records: false })
    await waitFor(() => expect(document.activeElement.id).toBe('member-m-cy'))
    expect(records).toEqual([])
  })

  it('when the row stays, focus goes to its own button', async () => {
    show('cy')
    await revoke(await rowOf('orders'))
    await screen.findByText(/more than now/)
    accept('Save “Same as the team”')
    await waitFor(() => expect(document.activeElement.getAttribute('aria-label')).toBe('Change access: cy in orders'))
  })

  it('a seat that ended: what is set can be removed, and the question says that no access goes', async () => {
    const people = PEOPLE.map((p) => (p.username === 'cy' ? { ...p, retired_at: '2026-12-16T10:00:00Z' } : p))
    show('cy', { people, member: people.find((p) => p.username === 'cy') })
    fireEvent.click((await openChange(await rowOf('solo'))).getByRole('button', { name: /^Remove what is still set/ }))
    expect(await screen.findByText('Remove what is set for cy in solo? Its seat ended, so it has no access now, and this takes no access away.')).toBeTruthy()
    accept('Remove')
    await waitFor(() => expect(calls).toEqual(['DELETE /api/v1/tenant/grants?username=cy&namespace=n-solo']))
    expect((await screen.findByRole('status')).textContent).toContain('Nothing is set for cy here now.')
  })
})

it('a record that was not read: the row makes no claim about the types of posts', async () => {
  const real = global.fetch
  global.fetch = vi.fn(async (url, init) => {
    if (String(url).includes('/cluster/namespaces/')) return { ok: false, status: 500, json: async () => ({ error: 'down' }) }
    const out = await real(url, init)
    if (!String(url).includes('/tenant/grants')) return out
    return { ...out, json: async () => ({ grants: (await out.json()).grants.map((g) => ({ ...g, access: 'write', kinds: ['post.decision'] })) }) }
  })
  show('ana')
  await screen.findByText(/can write/)
  expect(document.body.textContent).not.toContain('Not active here')
})
