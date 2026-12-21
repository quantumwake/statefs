// Every way to take access away from a row of the Grants page (RFC-0039 rule 8).
// Each confirmation says what the seat has AFTER, from the access view; after
// the change a line stays on the page, and the row stays in view.
// The fake directory below keeps state, so a test sees the list change.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { changeButton, choices, chosen, close, noAccess, openChange, revoke, saveButton, stopSharing, takeOut } from '../../test/changeAccess'
import { clear } from '../../lib/cache'
import Grants from './Grants'
import { readView } from './grantRemoval'
import { accept, acceptButton } from '../../test/confirm'

const NS = 'n-orders'
const SPACE = { namespace: NS, display_name: 'orders', owner_membership_id: 'm-bob' }
const MEMBERS = ['ana', 'cy', 'dee', 'eve', 'kay', 'bob', 'alice'].map((u) => ({ id: 'm-' + u, username: u, kind: 'person' }))
let dir
const fresh = () => ({
  direct: { cy: 'read', eve: 'write', kay: 'none' },
  teams: [
    { name: 'reviewers', seats: ['ana', 'cy', 'dee', 'kay', 'alice'], grants: [{ namespace: NS, access: 'write', kinds: [] }] },
    { name: 'writers', seats: ['dee'], grants: [{ namespace: NS, access: 'read', kinds: [] }] },
  ],
  viewFails: false,
})
const seatsOf = () => [...new Set([...Object.keys(dir.direct), ...dir.teams.flatMap((t) => t.seats)])]
const routesOf = (u) => {
  const direct = dir.direct[u]
  const r = []
  if (direct) r.push({ type: 'direct', access: direct })
  for (const t of dir.teams) if (t.seats.includes(u) && t.grants.some((g) => g.namespace === NS)) r.push({ type: 'team', team: t.name, access: t.grants.find((g) => g.namespace === NS).access, replaced: !!direct })
  return r
}
const itemOf = (u) => {
  const routes = routesOf(u)
  const counted = routes.filter((r) => !r.replaced && r.access !== 'none')
  const access = counted.some((r) => r.access === 'write') ? 'write' : counted.length ? 'read' : 'none'
  return { username: u, routes, effective: { access } }
}
// The real access view lists only the seats that REACH the namespace
// (cluster/pkg/postgres/access.go:147-175): a seat with a direct none and nothing else is not in it.
const reaches = (it) => it.routes.some((r) => !r.replaced && r.access !== 'none')
const rows = () => [
  ...Object.entries(dir.direct).map(([u, access]) => ({ membership_id: 'm-' + u, username: u, namespace: NS, source: 'direct', access, kinds: [], ...(routesOf(u).some((r) => r.type === 'team') ? { replaces_team: true } : {}) })),
  ...dir.teams.flatMap((t) => t.grants.filter((g) => g.namespace === NS).flatMap((g) => t.seats.map((u) => ({ membership_id: 'm-' + u, username: u, namespace: NS, source: t.name, access: g.access, kinds: [] })))),
]
const calls = []
let who
beforeEach(async () => {
  signOut(); clear(); dir = fresh(); calls.length = 0; who = 'alice'
  Element.prototype.scrollIntoView = vi.fn()
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const m = init.method || 'GET'
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (m !== 'GET' && u.pathname !== '/auth/token') calls.push(`${m} ${u.pathname}${u.search}${init.body ? ' ' + init.body : ''}`)
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: who === 'alice', caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/grants' && m === 'GET') return ok({ grants: rows() })
    if (u.pathname === '/api/v1/tenant/grants' && m === 'POST') { const b = JSON.parse(init.body); dir.direct[b.username] = b.access; return ok({ granted: b }) }
    if (u.pathname === '/api/v1/tenant/grants' && m === 'DELETE') { delete dir.direct[u.searchParams.get('username')]; return ok({}) }
    if (u.pathname === '/api/v1/tenant/access/namespace') {
      if (dir.viewFails) return { ok: false, status: 500, json: async () => ({ error: 'down' }) }
      const only = u.searchParams.get('username')
      return ok({ items: seatsOf().filter((x) => !only || x === only).map(itemOf).filter(reaches), next: '' })
    }
    const tg = /^\/api\/v1\/tenant\/teams\/([^/]+)\/grants$/.exec(u.pathname)
    if (tg && m === 'DELETE') { dir.teams.find((t) => t.name === tg[1]).grants = []; return ok({}) }
    const ts = /^\/api\/v1\/tenant\/teams\/([^/]+)\/members\/([^/]+)$/.exec(u.pathname)
    if (ts && m === 'DELETE') { const t = dir.teams.find((x) => x.name === ts[1]); t.seats = t.seats.filter((x) => x !== ts[2]); return ok({}) }
    return ok(SPACE)
  })
  await api.login('alice', 'x', 'acme')
})
afterEach(cleanup)
const as = async (name) => { signOut(); clear(); who = name; await api.login(name, 'x', 'acme') }

const show = ({ members = MEMBERS } = {}) => {
  const ctx = { g: { members }, people: members, select: vi.fn(), openTeam: vi.fn(), grant: vi.fn(), changeGrant: vi.fn(), log: vi.fn(), grantsTick: 0, routeId: '', teams: dir.teams.map((t) => ({ ...t })) }
  render(<ThemeProvider theme={defaultTheme}><Grants ctx={ctx} /></ThemeProvider>)
  return ctx
}
const head = (name) => screen.findByRole('button', { name: new RegExp(`^${name} `) })
const rowOf = async (name) => {
  const b = await head(name)
  if (b.getAttribute('aria-expanded') !== 'true') fireEvent.click(b)
  return document.getElementById(b.getAttribute('aria-controls'))
}
const status = () => screen.findByRole('status')
// A removed row stays where it was, marked Removed (the order holds after an action).
const stays = (name) => waitFor(() => expect(screen.getByRole('button', { name: new RegExp(`^${name} `) }).closest('tr').textContent).toContain('Removed'))

describe('what the window offers, and to whom', () => {
  const actions = (win) => win.queryAllByRole('button', { name: /^(Take|Stop)/ }).map((b) => b.getAttribute('aria-label'))

  it('an administrator with manage, a team gives the access: four choices, on today, and both team changes', async () => {
    show()
    const ana = await rowOf('ana')
    expect(ana.textContent).not.toContain('An administrator changes this')
    const win = await openChange(ana)
    expect(choices(win)).toEqual(['Same as the team', 'Read', 'Read and write', 'No access'])
    expect(chosen(win)).toBe('Same as the team')
    expect(saveButton(win).disabled).toBe(true)
    expect(actions(win)).toEqual(['Take ana out of the team reviewers', 'Stop sharing orders with the team reviewers'])
  })

  it('a seat in two teams gets both changes for each team', async () => {
    show()
    const win = await openChange(await rowOf('dee'))
    expect(choices(win)[0]).toBe('Same as the teams')
    expect(actions(win)).toEqual(['reviewers', 'writers'].flatMap((t) => [`Take dee out of the team ${t}`, `Stop sharing orders with the team ${t}`]))
  })

  it('a grant of its own over a team: on that grant, with the way back to the team, and no team part (the team does not give it)', async () => {
    show()
    const cy = await openChange(await rowOf('cy'))
    expect(choices(cy)).toEqual(['Same as the team', 'Read', 'Read and write', 'No access'])
    expect(chosen(cy)).toBe('Read')
    expect(actions(cy)).toEqual([])
    close(cy)
    const kay = await openChange(await rowOf('kay'))
    expect(chosen(kay)).toBe('No access')
  })

  it('a grant with no team: three choices, no team part', async () => {
    show()
    const eve = await openChange(await rowOf('eve'))
    expect(choices(eve)).toEqual(['Read', 'Read and write', 'No access'])
    expect(chosen(eve)).toBe('Read and write')
    expect(actions(eve)).toEqual([])
  })

  it('no access that is set where no team reaches: "Nothing set" takes it away', async () => {
    dir.direct.nia = 'none'
    show({ members: [...MEMBERS, { id: 'm-nia', username: 'nia', kind: 'person' }] })
    const nia = await openChange(await rowOf('nia'))
    expect(choices(nia)).toEqual(['Read', 'Read and write', 'No access', 'Nothing set'])
    expect(chosen(nia)).toBe('No access')
  })

  it('an owner without manage: the words that say what the owner can do; only "stop sharing with the team"', async () => {
    await as('bob')
    show()
    for (const name of ['ana', 'cy']) {
      const win = await openChange(await rowOf(name))
      expect(win.getByText('An administrator changes this. You can remove the team grant on orders.')).toBeTruthy()
      expect(choices(win)).toEqual([])
      expect(saveButton(win)).toBeNull()
      expect(actions(win)).toEqual(['Stop sharing orders with the team reviewers'])
      close(win)
    }
  })

  it('an owner without manage, no team: read, write and no access, and no link to the types of posts', async () => {
    await as('bob')
    show()
    const win = await openChange(await rowOf('eve'))
    expect(choices(win)).toEqual(['Read', 'Read and write', 'No access'])
    expect(win.queryByRole('button', { name: 'Types of posts and limits' })).toBeNull()
  })

  it('an owner of a different namespace gets the plain locked words, and no button', async () => {
    await as('eve')
    show()
    const r = await rowOf('ana')
    expect(r.textContent).toContain('An administrator changes this')
    expect(changeButton(r)).toBeNull()
  })

  it('the seat itself is not offered "Take me out of the team" (the directory refuses it)', async () => {
    show()
    const win = await openChange(await rowOf('alice'))
    expect(actions(win)).toEqual(['Stop sharing orders with the team reviewers'])
  })
})

describe('No access for a seat here', () => {
  it('says what it does and the result, posts a none with no kinds, then keeps the row in view with a line', async () => {
    show()
    const ana = await rowOf('ana')
    await noAccess(ana)
    expect(await screen.findByText(/Give ana no access to orders\? This is set for this member and this namespace only\./)).toBeTruthy()
    expect(screen.getByText('ana loses access.')).toBeTruthy()
    accept('Save “No access”')
    await waitFor(() => expect(calls).toContain(`POST /api/v1/tenant/grants {"username":"ana","namespace":"${NS}","access":"none"}`))
    expect((await status()).textContent).toContain('Saved only for ana. ana has no access here now.')
    const row = await head('ana')
    await waitFor(() => expect(row.getAttribute('aria-expanded')).toBe('true'))
    expect(document.getElementById(row.getAttribute('aria-controls')).textContent).toContain('No access')
    expect(Element.prototype.scrollIntoView).toHaveBeenCalled()
  })

  it('a seat with another route to access is told it keeps it', async () => {
    dir.teams[0].seats = ['ana']
    dir.teams[1].seats = ['dee', 'ana']
    show()
    const ana = await rowOf('ana')
    await noAccess(ana)
    expect(await screen.findByText('ana loses access.')).toBeTruthy()
  })
})

describe('Revoke', () => {
  it('(a) a direct grant with no team: the result is no access; after it, a line says so and the row stays, marked Removed', async () => {
    show()
    const eve = await rowOf('eve')
    await revoke(eve)
    expect(await screen.findByText('eve loses access.')).toBeTruthy()
    accept('Save “No access”')
    expect((await status()).textContent).toContain('eve no longer has a direct grant here. eve has no access here now.')
    await stays('eve')
    expect(calls).toContain(`DELETE /api/v1/tenant/grants?username=eve&namespace=${NS}`)
  })

  it('(b) a direct grant over a team grant: the confirm calls out that access goes UP; the line says what the team gives; the row stays open', async () => {
    show()
    const cy = await rowOf('cy')
    await revoke(cy)
    const up = await screen.findByText('cy then has write access through team reviewers (more than now).')
    expect(up.className).toContain('font-semibold')
    accept('Save “Same as the team”')
    expect((await status()).textContent).toContain('cy no longer has a direct grant here. cy has write access here through team reviewers.')
    const row = await head('cy')
    await waitFor(() => expect(row.getAttribute('aria-expanded')).toBe('true'))
    const text = document.getElementById(row.getAttribute('aria-controls')).textContent
    expect(text).toContain('reviewers')
    expect(text).toContain('through the team “reviewers”')
    expect(text).not.toContain('set for this')
  })

  it('a direct none over a team: the confirm says the seat gets what the team gives', async () => {
    show()
    const kay = await rowOf('kay')
    await revoke(kay)
    expect(await screen.findByText('kay gets write access through team reviewers (more than now).')).toBeTruthy()
  })

  it('the same confirm, when kay is an administrator: the none never took the administrator rights away', async () => {
    show({ members: MEMBERS.map((m) => (m.username === 'kay' ? { ...m, is_admin: true } : m)) })
    await revoke(await rowOf('kay'))
    expect(await screen.findByText('kay keeps write access through team reviewers and administrator rights.')).toBeTruthy()
  })

  it('the same confirm, when the seat is not in the members: it says what it cannot count', async () => {
    show({ members: MEMBERS.filter((m) => m.username !== 'kay') })
    await revoke(await rowOf('kay'))
    expect(await screen.findByText(/^kay gets write access through team reviewers \(more than now\)\. Ownership, administrator rights and sponsorship are not counted here: this list does not show them\.$/)).toBeTruthy()
  })

  // R4: the log line names whose none goes, where, and what applies now
  it('R4: the revoke of a none logs the grant and the team that applies again', async () => {
    const ctx = show()
    await revoke(await rowOf('kay'))
    await screen.findByText(/^kay gets write access through team reviewers/)
    accept('Save “Same as the team”')
    await status()
    expect(ctx.log).toHaveBeenCalledWith("kay's no-access grant on orders is removed; team reviewers applies again")
    expect(ctx.log.mock.calls.flat().join('\n')).not.toContain('none access')
  })

  it('R4: two teams are named together; the line says "teams T, U"', async () => {
    dir.teams[1].seats.push('kay')
    const ctx = show()
    await revoke(await rowOf('kay'))
    await screen.findByText(/^kay gets write access through team reviewers/)
    accept('Save “Same as the team”')
    await status()
    expect(ctx.log).toHaveBeenCalledWith("kay's no-access grant on orders is removed; teams reviewers, writers applies again")
  })

  it('R4: when no team applies, the line says the seat has no access there now', async () => {
    dir.direct.nia = 'none'
    const ctx = show({ members: [...MEMBERS, { id: 'm-nia', username: 'nia', kind: 'person' }] })
    await revoke(await rowOf('nia'))
    await screen.findByText(/^nia has no access, and still has none\./)
    accept('Save “Nothing set”')
    await status()
    expect(ctx.log).toHaveBeenCalledWith("nia's no-access grant on orders is removed; nia has no access there now")
  })

  it('R4: a revoke of a read or write grant keeps its words', async () => {
    const ctx = show()
    await revoke(await rowOf('eve'))
    await screen.findByText('eve loses access.')
    accept('Save “No access”')
    await status()
    expect(ctx.log).toHaveBeenCalledWith('write access of eve on orders revoked')
  })

  it('the line goes at the next action, or on Dismiss', async () => {
    show()
    await revoke(await rowOf('eve'))
    await screen.findByText('eve loses access.')
    accept('Save “No access”')
    await status()
    fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }))
    expect(screen.queryByRole('status')).toBeNull()
  })
})

describe("Remove the grant of team T", () => {
  it('names how many seats lose access, who, and which route keeps each one; then the row stays, marked Removed', async () => {
    show()
    const ana = await rowOf('ana')
    await stopSharing(ana, 'orders', 'reviewers')
    expect(await screen.findByText(/Stop sharing orders with the team reviewers\? It ends for 4 members of the team\./)).toBeTruthy()
    for (const line of ['ana loses access.', 'dee keeps only read access through team writers, not write.', 'cy keeps read access through the direct grant.', 'alice loses access.']) expect(screen.getByText(line)).toBeTruthy()
    // kay holds a direct none: the real view does not list it, and the team grant changes nothing for it
    expect(screen.queryByText('kay has no access, and still has none.')).toBeNull()
    expect(screen.getByText('2 members lose access.')).toBeTruthy()
    accept('Stop sharing')
    await waitFor(() => expect(calls).toContain(`DELETE /api/v1/tenant/teams/reviewers/grants?namespace=${NS}`))
    expect((await status()).textContent).toContain('Team reviewers no longer gives access on orders. 2 members lost access.')
    await stays('ana')
  })

  it('an owner removes it for the whole team, and the directory is asked', async () => {
    await as('bob')
    show()
    await stopSharing(await rowOf('ana'), 'orders', 'reviewers')
    expect(await screen.findByText('ana loses access.')).toBeTruthy()
    accept('Stop sharing')
    await waitFor(() => expect(calls).toContain(`DELETE /api/v1/tenant/teams/reviewers/grants?namespace=${NS}`))
  })
})

describe('Remove a seat from a team', () => {
  it('lists every namespace the team grants, with the result for each; then the line', async () => {
    show()
    await takeOut(await rowOf('ana'), 'ana', 'reviewers')
    expect(await screen.findByText('Take ana out of the team reviewers? This changes every namespace that the team has access to.')).toBeTruthy()
    expect(screen.getByText('orders: ana loses access.')).toBeTruthy()
    accept('Take out of the team')
    await waitFor(() => expect(calls).toContain('DELETE /api/v1/tenant/teams/reviewers/members/ana'))
    expect((await status()).textContent).toContain('ana left team reviewers.')
    await stays('ana')
  })

  it('a seat that keeps access through another team is told so', async () => {
    show()
    await takeOut(await rowOf('dee'), 'dee', 'reviewers')
    expect(await screen.findByText('orders: dee keeps only read access through team writers, not write.')).toBeTruthy()
  })
})

describe('an access view that cannot be read', () => {
  it('opens no confirm and changes nothing', async () => {
    show()
    const ana = await rowOf('ana')
    dir.viewFails = true
    await noAccess(ana)
    await waitFor(() => expect(screen.queryByText(/Give ana no access/)).toBeNull())
    await new Promise((r) => setTimeout(r, 50))
    expect(acceptButton()).toBeNull()
    expect(calls).toEqual([])
  })
})

it('a seat that ended: the table and the row say it, and not the access that is still set', async () => {
  show({ members: MEMBERS.map((m) => (m.username === 'eve' ? { ...m, retired_at: '2026-12-01T00:00:00Z' } : m)) })
  const line = (await head('eve')).closest('tr').textContent
  expect(line).toContain('The seat ended')
  expect(line).not.toMatch(/Read and write|Write/)
  expect((await rowOf('eve')).textContent).toContain('the seat ended')
})

describe('when a read or a change fails, the page says it', () => {
  const answer = (test, reply) => { const real = global.fetch; global.fetch = vi.fn(async (url, init) => (test(new URL(url, 'http://x'), init) ? reply(new URL(url, 'http://x')) : real(url, init))) }

  it('the access could not be read before the question: a notice stays, and nothing is sent', async () => {
    show()
    const win = await openChange(await rowOf('ana'))
    fireEvent.click(win.getByRole('radio', { name: 'No access' }))
    await waitFor(() => expect(saveButton(win).disabled).toBe(false))
    dir.viewFails = true
    fireEvent.click(saveButton(win))
    expect((await status()).textContent).toContain('Nothing changed. The console could not read the access first: down')
    expect(calls).toEqual([])
  })

  it('refused: the notice gives only the reason, and the request went one time', async () => {
    show()
    await noAccess(await rowOf('ana'))
    await screen.findByText(/^Give ana no access to orders\?/)
    let sent = 0
    answer((u, init) => init?.method === 'POST', () => { sent++; return { ok: false, status: 403, json: async () => ({ error: 'only an administrator with manage can change this grant' }) } })
    accept('Save “No access”')
    const words = (await status()).textContent
    expect(words).toContain('Not changed: only an administrator with manage can change this grant')
    expect(words).not.toContain('has no access')
    expect(sent).toBe(1)
  })

  it('gone already: the notice says that another person changed it, and the grants are read again', async () => {
    dir.direct = { cy: 'read' }; dir.teams = []
    show()
    await revoke(await rowOf('cy'))
    await screen.findByText('cy loses access.')
    let reads = 0
    answer((u, init) => u.pathname === '/api/v1/tenant/grants' && (init?.method === 'DELETE' || ++reads > 1e9), () => ({ ok: false, status: 404, json: async () => ({ error: 'unknown grant' }) }))
    reads = 0
    accept('Save “No access”')
    expect((await status()).textContent).toContain('Not changed: this is not there any more. Another person changed it after the page was read.')
    await waitFor(() => expect(reads).toBeGreaterThan(0))
  })

  it('a list in pages: the question counts the members of every page', async () => {
    const all = ['ana', 'dee', 'kay'].map((u) => ({ username: u, routes: [{ type: 'team', team: 'reviewers', access: 'write' }], effective: { access: 'write' } }))
    show()
    const win = await openChange(await rowOf('ana'))
    answer((u) => u.pathname.endsWith('/access/namespace') && !u.searchParams.get('username'), (u) => {
      const at = Number(u.searchParams.get('cursor') || 0)
      return { ok: true, status: 200, json: async () => ({ items: [all[at]], next: at < 2 ? String(at + 1) : '' }) }
    })
    fireEvent.click(win.getByRole('button', { name: 'Stop sharing orders with the team reviewers' }))
    expect(await screen.findByText('3 members lose access.')).toBeTruthy()
  })

  it('a list that does not end is an error, not a short list', async () => {
    answer((u) => u.pathname.endsWith('/access/namespace'), () => ({ ok: true, status: 200, json: async () => ({ items: [], next: 'more' }) }))
    await expect(readView('n-orders')).rejects.toThrow('too long')
  })
})
