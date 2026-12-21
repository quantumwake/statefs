// The Grants list: where each grant comes from, the filters (kept in the
// address), the sort, and the rule that an action never moves a row.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, within, waitFor, act } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { changeButton, noAccess, openChange, revoke, saveChoice } from '../../test/changeAccess'
import { clear } from '../../lib/cache'
import Grants from './Grants'

const NAMES = { 'n-orders': 'orders', 'n-alpha': 'alpha', 'n-zeta': 'zeta' }
const row = (username, namespace, source, access, more = {}) => ({ membership_id: 'm-' + username, username, namespace, source, access, kinds: [], ...more })
const fresh = () => [
  row('ana', 'n-orders', 'reviewers', 'write'),
  row('ana', 'n-alpha', 'direct', 'read'),
  row('cy', 'n-orders', 'direct', 'read', { replaces_team: true }),
  row('cy', 'n-orders', 'reviewers', 'write'),
  row('dee', 'n-alpha', 'reviewers', 'write'),
  row('dee', 'n-alpha', 'writers', 'read'),
  row('eve', 'n-orders', 'direct', 'write'),
  row('kay', 'n-orders', 'direct', 'none', { replaces_team: true }),
  row('kay', 'n-orders', 'reviewers', 'read'),
  row('kay', 'n-zeta', 'direct', 'none'),
]
const MEMBERS = ['ana', 'bob', 'cy', 'dee', 'eve', 'kay'].map((u) => ({ id: 'm-' + u, username: u, kind: 'person' }))

let G
let withUsed = false
const URL0 = '/o/acme/grants'
beforeEach(async () => {
  signOut(); clear(); G = fresh(); withUsed = false
  window.history.replaceState(null, '', URL0)
  Element.prototype.scrollIntoView = vi.fn()
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const m = init.method || 'GET'
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/grants' && m === 'GET') {
      const only = u.searchParams.get('username')
      const rows = G.filter((g) => !only || g.username === only)
      return ok({ grants: withUsed ? rows.map((g) => ({ ...g, last_used_at: g.used ?? null })) : rows })
    }
    if (u.pathname === '/api/v1/tenant/grants' && m === 'POST') {
      const b = JSON.parse(init.body)
      const had = G.some((g) => g.username === b.username && g.namespace === b.namespace && g.source !== 'direct')
      G = [...G.filter((g) => !(g.username === b.username && g.namespace === b.namespace && g.source === 'direct')), row(b.username, b.namespace, 'direct', b.access, had ? { replaces_team: true } : {})]
      return ok({ granted: b })
    }
    if (u.pathname === '/api/v1/tenant/grants' && m === 'DELETE') {
      const [name, ns] = [u.searchParams.get('username'), u.searchParams.get('namespace')]
      G = G.filter((g) => !(g.username === name && g.namespace === ns && g.source === 'direct'))
      return ok({})
    }
    if (u.pathname.startsWith('/api/v1/tenant/access/')) return ok({ items: [], next: '' })
    const ns = /\/namespaces\/([^/]+)$/.exec(u.pathname)
    if (ns) return ok({ namespace: ns[1], display_name: NAMES[ns[1]], owner_membership_id: 'm-bob' })
    return ok({})
  })
  await api.login('alice', 'x', 'acme')
})
afterEach(cleanup)

const show = (over = {}) => {
  const ctx = { g: { members: MEMBERS }, people: MEMBERS, select: vi.fn(), openTeam: vi.fn(), grant: vi.fn(), changeGrant: vi.fn(), log: vi.fn(), grantsTick: 0, routeId: '', teams: [], ...over }
  const page = (c) => <ThemeProvider theme={defaultTheme}><Grants ctx={c} /></ThemeProvider>
  const view = render(page(ctx))
  // a new tick: the shell reads the list again (a change made in a dialog)
  ctx.reread = (tick) => view.rerender(page({ ...ctx, grantsTick: tick }))
  return ctx
}
// order: the rows of the table, top to bottom, as "member on namespace".
const order = () => [...document.querySelectorAll('tbody tr[id^="grant-"]')].map((tr) => tr.querySelector('button[aria-expanded]').getAttribute('aria-label'))
// ready: the rows are drawn and the names of the namespaces are read.
const ready = () => waitFor(() => { expect(order().length).toBeGreaterThan(0); expect(order().every((n) => !/ on n-/.test(n))).toBe(true) })
const rowEl = (name) => screen.getByRole('button', { name }).closest('tr')
const group = (name) => within(screen.getByRole('group', { name }))
const chip = (g, name) => fireEvent.click(group(g).getByRole('button', { name: new RegExp(`^${name}( |$)`) }))
const sortBy = (col) => fireEvent.click(screen.getByRole('button', { name: `Sort by ${col}` }))
const pick = (label, value) => fireEvent.change(screen.getByLabelText(label), { target: { value } })
const search = () => window.location.search

describe('the source of each row, at a glance', () => {
  it('says Team, Teams, Direct, Direct · replaces team, No-access grant · overrides team', async () => {
    show(); await ready()
    const source = (name) => within(rowEl(name)).getAllByRole('cell')[3].textContent
    expect(source('ana on orders')).toBe('Team reviewers')
    expect(source('dee on alpha')).toBe('Teams reviewers, writers')
    expect(source('ana on alpha')).toBe('Direct')
    expect(source('cy on orders')).toBe('Direct · replaces team reviewers')
    expect(source('kay on orders')).toBe('No-access grant · overrides team reviewers')
    expect(source('kay on zeta')).toBe('No-access grant')
  })

  it('a team is a link to the team, and a click on it does not open the row', async () => {
    const ctx = show(); await ready()
    const cell = within(rowEl('cy on orders')).getAllByRole('cell')[3]
    fireEvent.click(within(cell).getByRole('button', { name: 'reviewers' }))
    expect(ctx.openTeam).toHaveBeenCalledWith('reviewers')
    expect(screen.getByRole('button', { name: 'cy on orders' }).getAttribute('aria-expanded')).toBe('false')
    // each team of a row has its own link
    const two = within(rowEl('dee on alpha')).getAllByRole('cell')[3]
    fireEvent.click(within(two).getByRole('button', { name: 'writers' }))
    expect(ctx.openTeam).toHaveBeenLastCalledWith('writers')
  })

  it('the columns are Member, Namespace, Access, Source; no Last used without the field', async () => {
    show(); await ready()
    expect(screen.getAllByRole('columnheader').map((h) => h.textContent.replace(/[▲▼]/g, ''))).toEqual(['Member', 'Namespace', 'Access', 'Source'])
  })
})

describe('the filters', () => {
  it('Direct shows the rows with a direct grant, a none and a replace too', async () => {
    show(); await ready()
    chip('Source', 'Direct')
    expect(order()).toEqual(['ana on alpha', 'cy on orders', 'eve on orders', 'kay on orders', 'kay on zeta'])
    expect(search()).toBe('?source=direct')
  })

  it('Teams shows the rows that teams give; a named team shows every row that names it', async () => {
    show(); await ready()
    chip('Source', 'Teams')
    expect(order()).toEqual(['ana on orders', 'dee on alpha'])
    chip('Source', 'team writers')
    expect(order()).toEqual(['dee on alpha'])
    chip('Source', 'team reviewers')
    expect(order()).toEqual(['ana on orders', 'cy on orders', 'dee on alpha', 'kay on orders'])
    expect(search()).toBe('?source=team%3Areviewers')
  })

  it('access: read, write, none', async () => {
    show(); await ready()
    chip('Access', 'No access')
    expect(order()).toEqual(['kay on orders', 'kay on zeta'])
    chip('Access', 'Read')
    expect(order()).toEqual(['ana on alpha', 'cy on orders'])
    chip('Access', 'Write')
    expect(order()).toEqual(['ana on orders', 'dee on alpha', 'eve on orders'])
    expect(search()).toBe('?access=write')
  })

  it('member, namespace and free text', async () => {
    show(); await ready()
    pick('Member', 'kay')
    expect(order()).toEqual(['kay on orders', 'kay on zeta'])
    pick('Member', '')
    pick('Namespace', 'n-alpha')
    expect(order()).toEqual(['ana on alpha', 'dee on alpha'])
    pick('Namespace', '')
    fireEvent.change(screen.getByLabelText('Search the grants'), { target: { value: 'overrides' } })
    // the address is written a moment after the last key
    await waitFor(() => expect(search()).toBe('?q=overrides'))
    expect(order()).toEqual(['kay on orders'])
  })

  it('filters combine, the chips count what each choice would show, and the URL holds all of them', async () => {
    show(); await ready()
    chip('Source', 'Direct')
    chip('Access', 'No access')
    pick('Namespace', 'n-orders')
    expect(order()).toEqual(['kay on orders'])
    expect(new URLSearchParams(search()).toString()).toBe('source=direct&access=none&namespace=n-orders')
    // counts: with source Direct and namespace orders, access chips count 1 none, 1 read, 1 write
    expect(group('Access').getByRole('button', { name: /^No access/ }).textContent).toBe('No access 1')
    expect(group('Access').getByRole('button', { name: /^All/ }).textContent).toBe('All 3')
    expect(group('Source').getByRole('button', { name: /^Teams/ }).textContent).toBe('Teams 0')
  })

  it('an address with filters opens the list filtered; a reload keeps them', async () => {
    window.history.replaceState(null, '', URL0 + '?source=direct&access=none')
    show(); await ready()
    expect(order()).toEqual(['kay on orders', 'kay on zeta'])
    expect(group('Source').getByRole('button', { name: /^Direct/ }).getAttribute('aria-pressed')).toBe('true')
    expect(group('Access').getByRole('button', { name: /^No access/ }).getAttribute('aria-pressed')).toBe('true')
    cleanup()
    show(); await ready()
    expect(order()).toEqual(['kay on orders', 'kay on zeta'])
  })

  it('Back and Forward walk through the filters', async () => {
    show(); await ready()
    chip('Source', 'Direct')
    chip('Access', 'No access')
    expect(order()).toEqual(['kay on orders', 'kay on zeta'])
    act(() => window.history.back())
    await waitFor(() => expect(order()).toEqual(['ana on alpha', 'cy on orders', 'eve on orders', 'kay on orders', 'kay on zeta']))
    act(() => window.history.back())
    await waitFor(() => expect(order()).toHaveLength(7))
    act(() => window.history.forward())
    await waitFor(() => expect(search()).toBe('?source=direct'))
  })

  it('typing in the search box does not add a step to the history', async () => {
    show(); await ready()
    const before = window.history.length
    for (const v of ['k', 'ka', 'kay']) fireEvent.change(screen.getByLabelText('Search the grants'), { target: { value: v } })
    await waitFor(() => expect(search()).toBe('?q=kay'))
    expect(window.history.length).toBe(before)
  })

  it('a filter that hides everything shows an empty state, and Clear filters brings the rows back', async () => {
    show(); await ready()
    chip('Source', 'Teams')
    chip('Access', 'No access')
    expect(order()).toEqual([])
    expect(screen.getByText('No grant matches these filters.')).toBeTruthy()
    const clearButtons = screen.getAllByRole('button', { name: 'Clear filters' })
    expect(clearButtons).toHaveLength(1)
    fireEvent.click(clearButtons[0])
    expect(order()).toHaveLength(7)
    expect(search()).toBe('')
    expect(screen.queryByRole('button', { name: 'Clear filters' })).toBeNull()
  })

  it('Clear filters keeps the sort', async () => {
    show(); await ready()
    sortBy('Access')
    chip('Access', 'Read')
    fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }))
    expect(search()).toBe('?sort=access')
  })

  it('a value in the address that means nothing is ignored', async () => {
    window.history.replaceState(null, '', URL0 + '?access=admin&source=cloud&sort=bogus')
    show(); await ready()
    expect(order()).toHaveLength(7)
    expect(screen.queryByRole('button', { name: 'Clear filters' })).toBeNull()
  })
})

describe('the sort', () => {
  it('starts by member, then namespace, then source; a click on a header sorts, a second reverses; the address keeps it', async () => {
    show(); await ready()
    expect(order()).toEqual(['ana on alpha', 'ana on orders', 'cy on orders', 'dee on alpha', 'eve on orders', 'kay on orders', 'kay on zeta'])
    sortBy('Namespace')
    expect(order()).toEqual(['ana on alpha', 'dee on alpha', 'ana on orders', 'cy on orders', 'eve on orders', 'kay on orders', 'kay on zeta'])
    expect(search()).toBe('?sort=namespace')
    sortBy('Namespace')
    expect(order()).toEqual(['kay on zeta', 'ana on orders', 'cy on orders', 'eve on orders', 'kay on orders', 'ana on alpha', 'dee on alpha'])
    expect(search()).toBe('?sort=namespace&dir=desc')
  })

  it('by access, with ties in member then namespace order', async () => {
    show(); await ready()
    sortBy('Access')
    expect(order()).toEqual(['kay on orders', 'kay on zeta', 'ana on alpha', 'cy on orders', 'ana on orders', 'dee on alpha', 'eve on orders'])
    sortBy('Access')
    expect(order()).toEqual(['ana on orders', 'dee on alpha', 'eve on orders', 'ana on alpha', 'cy on orders', 'kay on orders', 'kay on zeta'])
  })

  it('by source', async () => {
    show(); await ready()
    sortBy('Source')
    expect(order()).toEqual(['ana on alpha', 'eve on orders', 'cy on orders', 'kay on zeta', 'kay on orders', 'ana on orders', 'dee on alpha'])
  })

  it('by member, down', async () => {
    show(); await ready()
    sortBy('Member')
    expect(order()[0]).toBe('kay on orders')
    expect(search()).toBe('?sort=member&dir=desc')
  })

  it('an address with a sort opens sorted; sort and filters work together', async () => {
    window.history.replaceState(null, '', URL0 + '?sort=access&dir=desc&source=direct')
    show(); await ready()
    expect(order()).toEqual(['eve on orders', 'ana on alpha', 'cy on orders', 'kay on orders', 'kay on zeta'])
  })
})

describe('an action never moves a row', () => {
  const accept = async () => fireEvent.click(await screen.findByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))
  const open = (name) => { const b = screen.getByRole('button', { name }); if (b.getAttribute('aria-expanded') !== 'true') fireEvent.click(b); return document.getElementById(b.getAttribute('aria-controls')) }

  it('a row that changes keeps its index, is marked, and shows the result line', async () => {
    window.history.replaceState(null, '', URL0 + '?sort=access')
    show(); await ready()
    const before = order()
    expect(before.indexOf('ana on orders')).toBe(4)
    await noAccess(open('ana on orders'))
    await accept()
    await waitFor(() => expect(within(rowEl('ana on orders')).getByText('No access')).toBeTruthy())
    // sorted fresh, a none would come first; held, it stays at index 4
    expect(order()).toEqual(before)
    expect(within(rowEl('ana on orders')).getByText('Changed')).toBeTruthy()
    const details = open('ana on orders')
    expect(details.querySelector('[data-result]').textContent).toContain('ana now has a direct no-access grant here.')
    // the address does not change
    expect(search()).toBe('?sort=access')
  })

  it('Read from the window: the directory gets it, the row stays, is marked, and says the result', async () => {
    const ctx = show(); await ready()
    const before = order()
    await saveChoice(await openChange(open('ana on orders')), 'Read')
    await waitFor(() => expect(within(rowEl('ana on orders')).getByText('Changed')).toBeTruthy(), { timeout: 4000 })
    expect(within(rowEl('ana on orders')).getByText('Read')).toBeTruthy()
    expect(order()).toEqual(before)
    expect(global.fetch.mock.calls.filter(([, i]) => i?.method === 'POST' && i.body?.includes('orders')).map(([, i]) => JSON.parse(i.body))).toEqual([{ username: 'ana', namespace: 'n-orders', access: 'read' }])
    await waitFor(() => expect(open('ana on orders').querySelector('[data-result]')?.textContent).toContain('ana now has a grant of its own here.'), { timeout: 4000 })
    expect(ctx.log).toHaveBeenCalledWith('ana can read orders')
  })

  it('a save that the directory refuses: the window stays with the reason, and nothing says it worked', async () => {
    const ctx = show(); await ready()
    const real = global.fetch
    global.fetch = vi.fn(async (url, init = {}) => (init.method === 'POST' ? { ok: false, status: 403, json: async () => ({ error: 'an administrator changes this' }) } : real(url, init)))
    const win = await openChange(open('ana on orders'))
    await saveChoice(win, 'Read')
    expect((await win.findByRole('alert')).textContent).toContain('an administrator changes this')
    expect(ctx.log).not.toHaveBeenCalled()
    expect(document.querySelector('[data-result]')).toBeNull()
  })

  it('a row that is gone stays where it was, as Removed, with the result line and no actions', async () => {
    show(); await ready()
    const before = order()
    const at = before.indexOf('eve on orders')
    await revoke(open('eve on orders'))
    await accept()
    await waitFor(() => expect(within(rowEl('eve on orders')).getByText('Removed')).toBeTruthy())
    expect(order()).toEqual(before)
    expect(order().indexOf('eve on orders')).toBe(at)
    const details = open('eve on orders')
    expect(details.querySelector('[data-result]').textContent).toContain('eve no longer has a direct grant here.')
    expect(changeButton(details)).toBeNull()
    expect(details.textContent).toContain('This grant is removed.')
  })

  it('a row that stops matching the filter stays too; the next filter or sort drops it', async () => {
    show(); await ready()
    chip('Access', 'Write')
    const before = order()
    expect(before).toEqual(['ana on orders', 'dee on alpha', 'eve on orders'])
    await noAccess(open('ana on orders'))
    await accept()
    await waitFor(() => expect(within(rowEl('ana on orders')).getByText('Changed')).toBeTruthy())
    expect(order()).toEqual(before)
    sortBy('Member')
    expect(order()).toEqual(['eve on orders', 'dee on alpha'])
  })

  it('a sort after an action puts the rows in the new order; a reload starts fresh', async () => {
    show(); await ready()
    await revoke(open('eve on orders'))
    await accept()
    await waitFor(() => expect(within(rowEl('eve on orders')).getByText('Removed')).toBeTruthy())
    sortBy('Namespace')
    expect(order()).not.toContain('eve on orders')
    cleanup()
    show(); await ready()
    expect(order()).not.toContain('eve on orders')
  })

  it('a change made in a dialog (a new answer to the list) keeps the order too', async () => {
    window.history.replaceState(null, '', URL0 + '?sort=access')
    const ctx = show(); await ready()
    const before = order()
    expect(before.indexOf('cy on orders')).toBe(3)
    // cy is given write: sorted fresh, it would move to the end
    G = G.map((g) => (g.username === 'cy' && g.source === 'direct' ? { ...g, access: 'write' } : g))
    ctx.reread(1)
    await waitFor(() => expect(within(rowEl('cy on orders')).getByText('Changed')).toBeTruthy())
    expect(order()).toEqual(before)
  })
})

describe('the last used column', () => {
  const ago = (ms) => new Date(Date.now() - ms).toISOString()

  it('shows with the field: never for null, a relative time otherwise, the exact time on hover; it sorts', async () => {
    withUsed = true
    G[0].used = ago(3 * 3600e3) // ana on orders
    G[1].used = null // ana on alpha
    G[2].used = ago(2 * 86400e3) // cy on orders
    show(); await ready()
    expect(screen.getAllByRole('columnheader').map((h) => h.textContent.replace(/[▲▼]/g, ''))).toEqual(['Member', 'Namespace', 'Access', 'Source', 'Last used'])
    const used = (name) => within(rowEl(name)).getAllByRole('cell')[4]
    expect(used('ana on orders').textContent).toBe('3 hours ago')
    expect(used('ana on orders').querySelector('span').getAttribute('title')).toBe(new Date(G[0].used).toLocaleString())
    expect(used('ana on alpha').textContent).toBe('never')
    expect(used('cy on orders').textContent).toBe('2 days ago')
    sortBy('Last used')
    expect(order().slice(-2)).toEqual(['cy on orders', 'ana on orders'])
    expect(order().slice(0, 2)).toEqual(['ana on alpha', 'dee on alpha'])
    expect(search()).toBe('?sort=used')
  })

  it('is hidden without the field, and so is its sort in the address', async () => {
    window.history.replaceState(null, '', URL0 + '?sort=used')
    show(); await ready()
    expect(screen.queryByRole('button', { name: 'Sort by Last used' })).toBeNull()
    expect(screen.getAllByRole('columnheader')).toHaveLength(4)
    expect(order()[0]).toBe('ana on alpha')
  })

  it('shows when only some rows carry the field, as never', async () => {
    withUsed = true
    show(); await ready()
    expect(screen.getByRole('button', { name: 'Sort by Last used' })).toBeTruthy()
    expect(within(rowEl('eve on orders')).getAllByRole('cell')[4].textContent).toBe('never')
  })

  it('the open row says the exact time too', async () => {
    withUsed = true
    G[0].used = ago(5 * 60e3)
    show(); await ready()
    fireEvent.click(screen.getByRole('button', { name: 'ana on orders' }))
    const details = document.getElementById(screen.getByRole('button', { name: 'ana on orders' }).getAttribute('aria-controls'))
    expect(details.textContent).toContain('5 minutes ago')
  })
})

// SLOW: these run an action, a read of the access view and a new list; on a
// loaded machine that takes longer than waitFor's default second.
const SLOW = { timeout: 4000 }

describe('the review of the rework (F1–F4, F8)', () => {
  const accept = async () => fireEvent.click(await screen.findByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))
  const open = (name) => { const b = screen.getByRole('button', { name }); if (b.getAttribute('aria-expanded') !== 'true') fireEvent.click(b); return document.getElementById(b.getAttribute('aria-controls')) }
  const line = (name) => open(name).querySelector('[data-result]')?.textContent || ''
  const notice = () => screen.queryAllByRole('status').map((s) => s.textContent).join(' ')

  it('F1: a result line goes when another action starts in the row, and does not come back with the new answer', async () => {
    const ctx = show(); await ready()
    await revoke(open('cy on orders'))
    await accept()
    await waitFor(() => expect(line('cy on orders')).toContain('cy no longer has a direct grant here.'), SLOW)
    expect(notice()).toContain('cy no longer has a direct grant here.')
    // The types of posts in the same row: the dialog is the shell's; the line goes at once
    fireEvent.click((await openChange(open('cy on orders'))).getByRole('button', { name: 'Types of posts and limits' }))
    expect(ctx.changeGrant).toHaveBeenCalled()
    expect(line('cy on orders')).toBe('')
    // the dialog gives cy write: a new answer; the old line stays gone
    G = [...G, row('cy', 'n-orders', 'direct', 'write', { replaces_team: true })]
    ctx.reread(1)
    await waitFor(() => expect(within(rowEl('cy on orders')).getByText('Write')).toBeTruthy(), SLOW)
    expect(line('cy on orders')).toBe('')
    expect(notice()).not.toContain('no longer has a direct grant')
  })

  it('F1: a result line goes when a later answer changes the row (granted again from the Grant access dialog)', async () => {
    const ctx = show(); await ready()
    await revoke(open('eve on orders'))
    await accept()
    await waitFor(() => expect(within(rowEl('eve on orders')).getByText('Removed')).toBeTruthy(), SLOW)
    expect(line('eve on orders')).toContain('eve no longer has a direct grant here.')
    // the same grant again: only the Removed mark tells the rows apart (N22)
    G = [...G, row('eve', 'n-orders', 'direct', 'write')]
    ctx.reread(1)
    await waitFor(() => expect(within(rowEl('eve on orders')).queryByText('Removed')).toBeNull(), SLOW)
    expect(line('eve on orders')).toBe('')
    expect(notice()).not.toContain('eve no longer has')
  })

  it('F1: a sort ends the hold, and the line with it', async () => {
    show(); await ready()
    await revoke(open('cy on orders'))
    await accept()
    await waitFor(() => expect(line('cy on orders')).toContain('cy no longer has a direct grant here.'), SLOW)
    sortBy('Namespace')
    expect(line('cy on orders')).toBe('')
    sortBy('Namespace')
    expect(line('cy on orders')).toBe('')
  })

  it('F2: a direct none on an administrator says what is kept, not No access', async () => {
    const members = MEMBERS.map((m) => (m.username === 'kay' ? { ...m, is_admin: true } : m))
    show({ g: { members }, people: members }); await ready()
    const access = (name) => within(rowEl(name)).getAllByRole('cell')[2].textContent
    await waitFor(() => expect(access('kay on zeta')).toContain('None granted'), SLOW)
    expect(access('kay on zeta')).toContain('still writes as administrator')
    expect(access('kay on orders')).toContain('still writes as administrator')
    // a seat that keeps nothing still reads No access
    cleanup()
    show(); await ready()
    expect(within(rowEl('kay on zeta')).getAllByRole('cell')[2].textContent).toBe('No access')
  })

  it('F3: a row that the Grant access dialog adds is marked New, opened and scrolled to', async () => {
    const ctx = show(); await ready()
    window.HTMLElement.prototype.scrollIntoView.mockClear?.()
    G = [...G, row('bob', 'n-zeta', 'direct', 'read')]
    ctx.reread(1)
    await waitFor(() => expect(within(rowEl('bob on zeta')).getByText('New')).toBeTruthy(), SLOW)
    expect(order().at(-1)).toBe('bob on zeta')
    await waitFor(() => expect(screen.getByRole('button', { name: 'bob on zeta' }).getAttribute('aria-expanded')).toBe('true'), SLOW)
    expect(Element.prototype.scrollIntoView).toHaveBeenCalled()
  })

  it('F4: a changed row that the filters no longer match says why it stays', async () => {
    show(); await ready()
    chip('Access', 'Write')
    await noAccess(open('ana on orders'))
    await accept()
    await waitFor(() => expect(within(rowEl('ana on orders')).getByText('Changed')).toBeTruthy(), SLOW)
    expect(open('ana on orders').textContent).toContain('This row no longer matches the filters.')
    expect(open('dee on alpha').textContent).not.toContain('no longer matches')
  })

  it('F8: a click on the words of the Source cell opens the row; a click on a team link does not', async () => {
    const ctx = show(); await ready()
    const cell = within(rowEl('cy on orders')).getAllByRole('cell')[3]
    fireEvent.click(within(cell).getByText(/^Direct/))
    expect(screen.getByRole('button', { name: 'cy on orders' }).getAttribute('aria-expanded')).toBe('true')
    const team = within(rowEl('ana on orders')).getByRole('button', { name: 'reviewers' })
    fireEvent.click(team)
    expect(ctx.openTeam).toHaveBeenCalledWith('reviewers')
    expect(screen.getByRole('button', { name: 'ana on orders' }).getAttribute('aria-expanded')).toBe('false')
  })
})

describe('the re-check of #72 (N1–N7, the surviving mutants)', () => {
  const accept = async () => fireEvent.click(await screen.findByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))
  const open = (name) => { const b = screen.getByRole('button', { name }); if (b.getAttribute('aria-expanded') !== 'true') fireEvent.click(b); return document.getElementById(b.getAttribute('aria-controls')) }
  const line = (name) => open(name).querySelector('[data-result]')?.textContent || ''
  const notice = () => screen.queryAllByRole('status').map((s) => s.textContent).join(' ')
  const SLOW = { timeout: 4000 }

  it('N1: an owner who is not an administrator sees what an administrator keeps (the graph holds only the viewer)', async () => {
    const people = MEMBERS.map((m) => (m.username === 'kay' ? { ...m, is_admin: true } : m))
    show({ g: { members: [MEMBERS.find((m) => m.username === 'bob')] }, people }); await ready()
    await waitFor(() => expect(within(rowEl('kay on zeta')).getAllByRole('cell')[2].textContent).toContain('still writes as administrator'), SLOW)
  })

  it('N3, N21: a new action in a row clears the line at once, and its own line then shows', async () => {
    show(); await ready()
    await revoke(open('cy on orders'))
    await accept()
    await waitFor(() => expect(line('cy on orders')).toContain('cy no longer has a direct grant here.'), SLOW)
    await noAccess(open('cy on orders'))
    expect(line('cy on orders')).toBe('')
    await accept()
    await waitFor(() => expect(line('cy on orders')).toContain('cy now has a direct no-access grant here.'), SLOW)
  })

  it('gen: a line of an earlier hold does not come back in a new hold', async () => {
    show(); await ready()
    await revoke(open('cy on orders'))
    await accept()
    await waitFor(() => expect(line('cy on orders')).toContain('cy no longer has a direct grant here.'), SLOW)
    sortBy('Namespace')
    // a new hold: an action in another row
    await revoke(open('eve on orders'))
    await accept()
    await waitFor(() => expect(within(rowEl('eve on orders')).getByText('Removed')).toBeTruthy(), SLOW)
    expect(line('cy on orders')).toBe('')
  })

  it('N7: a failed action after a success shows in the page notice', async () => {
    show(); await ready()
    await revoke(open('cy on orders'))
    await accept()
    await waitFor(() => expect(notice()).toContain('cy no longer has a direct grant here.'), SLOW)
    const was = global.fetch
    global.fetch = vi.fn(async (url, init = {}) => (init.method === 'POST' && String(url).includes('/api/v1/tenant/grants') ? { ok: false, status: 500, json: async () => ({ error: 'boom' }) } : was(url, init)))
    await noAccess(open('cy on orders'))
    await accept()
    await waitFor(() => expect(notice()).toContain('failed'), SLOW)
  })

  it('N4: a new grant that the filters hide is named in a note', async () => {
    const ctx = show(); await ready()
    chip('Access', 'Write')
    G = [...G, row('bob', 'n-zeta', 'direct', 'read')]
    ctx.reread(1)
    await waitFor(() => expect(screen.getByRole('note').textContent).toContain('1 new grant does not match the filters.'), SLOW)
    fireEvent.click(within(screen.getByRole('note')).getByRole('button', { name: 'Clear filters' }))
    expect(screen.queryByRole('note')).toBeNull()
    expect(order()).toContain('bob on zeta')
  })

  it('F12: a link to a grant that the filters hide says so', async () => {
    window.history.replaceState(null, '', URL0 + '?access=write')
    show({ routeId: 'm-kay:n-zeta' }); await ready()
    expect(screen.getByRole('note').textContent).toContain('The linked grant is hidden by the filters.')
  })

  it('N5, N24: a New row is scrolled to once; a pair granted again in a later hold is scrolled to again', async () => {
    const ctx = show(); await ready()
    const calls = () => Element.prototype.scrollIntoView.mock.calls.length
    G = [...G, row('bob', 'n-zeta', 'direct', 'read')]
    ctx.reread(1)
    await waitFor(() => expect(within(rowEl('bob on zeta')).getByText('New')).toBeTruthy(), SLOW)
    await waitFor(() => expect(calls()).toBeGreaterThan(0), SLOW)
    const after = calls()
    // another answer, nothing new: no scroll again
    G = G.map((g) => (g.username === 'ana' && g.namespace === 'n-alpha' ? { ...g, access: 'write' } : g))
    ctx.reread(2)
    await waitFor(() => expect(within(rowEl('ana on alpha')).getByText('Changed')).toBeTruthy(), SLOW)
    await new Promise((r) => setTimeout(r, 20))
    expect(calls()).toBe(after)
    // remove it, end the hold, grant it again: New again, and scrolled to again
    G = G.filter((g) => !(g.username === 'bob' && g.namespace === 'n-zeta'))
    ctx.reread(3)
    await waitFor(() => expect(within(rowEl('bob on zeta')).getByText('Removed')).toBeTruthy(), SLOW)
    sortBy('Namespace')
    expect(order()).not.toContain('bob on zeta')
    G = [...G, row('bob', 'n-zeta', 'direct', 'read')]
    ctx.reread(4)
    await waitFor(() => expect(within(rowEl('bob on zeta')).getByText('New')).toBeTruthy(), SLOW)
    await waitFor(() => expect(calls()).toBeGreaterThan(after), SLOW)
  })

  it('N6, M25, N16, N25: the search writes once, with replace, keeps a chip clicked meanwhile, and follows Clear', async () => {
    show(); await ready()
    const push = vi.spyOn(window.history, 'pushState')
    const replace = vi.spyOn(window.history, 'replaceState')
    const box = screen.getByLabelText('Search the grants')
    for (const v of ['k', 'ka', 'kay']) fireEvent.change(box, { target: { value: v } })
    expect(replace).not.toHaveBeenCalled()
    // a chip click before the search is written stays
    chip('Source', 'Direct')
    await waitFor(() => expect(new URLSearchParams(search()).get('q')).toBe('kay'))
    expect(new URLSearchParams(search()).get('source')).toBe('direct')
    expect(replace).toHaveBeenCalledTimes(1)
    expect(push).toHaveBeenCalledTimes(1) // the chip only
    // Clear filters empties the box too
    fireEvent.click(screen.getAllByRole('button', { name: 'Clear filters' })[0])
    expect(box.value).toBe('')
    push.mockRestore(); replace.mockRestore()
  })
})
