// The deleted namespaces: a view of the Namespaces page with its own address.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, within } from '@testing-library/react'
import { signOut } from '../../api'
import { clear, invalidate } from '../../lib/cache'
import { login, wrap } from '../../test/directory'
import { navigate } from '../../lib/router'
import Namespaces from './Namespaces'

const MEMBERS = [{ id: 'm-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' }, { id: 'm-bob', username: 'bob', kind: 'person', display_name: 'Bob Stone' }]
const row = (id, name, days_left, over = {}) => ({ namespace: id, display_name: name, deleted_at: '2026-12-08T10:00:00Z', deleted_by: 'm-alice', purge_after: '2027-01-07T10:00:00Z', days_left, owner_membership_id: 'm-bob', purge_started: false, ...over })
const A = row('n-orders', 'orders', 1)
const B = row('n-trades', 'trades', 12, { deleted_by: null, owner_membership_id: null })
const GONE = row('n-gone', 'gone', 0)
const NONE = { error: 'namespace trash not enabled' }
const TRASH = '/api/v1/cluster/namespaces?deleted=true'
const RESTORE = '/api/v1/cluster/namespaces/n-orders/restore'
const LIVE = { namespace: 'n-live', display_name: 'live', owner_membership_id: 'm-alice', scope: {}, pinned_at: '2026-12-01T00:00:00Z' }

const show = async ({ who = 'alice', admin, caps, trash = [A, B, GONE], routes = {}, at = '?view=deleted' } = {}) => {
  let rows = trash
  const calls = await login(who, { admin, caps, routes: {
    [TRASH]: () => ({ count: rows.length, namespaces: rows, retention_days: 30 }),
    [RESTORE]: () => { rows = rows.filter((n) => n !== A); return { namespace: 'n-orders', restored: true } },
    '/api/v1/cluster/namespaces': { namespaces: [LIVE], page_cap: 1000, total: 1 },
    '/api/v1/cluster/namespaces/n-live': LIVE,
    '/api/v1/cluster/namespaces/n-orders': { ...A, scope: { kind: 'conversation', mode: 'shared', tags: ['shop'] } },
    '/api/v1/tenant/grants': { grants: [] },
    ...routes,
  } })
  window.history.replaceState(null, '', '/o/acme/namespaces' + at)
  const g = { members: MEMBERS, authenticators: [], grants: [], namespace_count: 1 }
  const c = { g, gi: { ...g, people: MEMBERS }, openDialog: vi.fn(), queryNamespace: vi.fn(), share: vi.fn(), changeGrant: vi.fn(), refresh: vi.fn(() => invalidate('')), log: vi.fn(), select: vi.fn(), grantsTick: 0, nsTick: 0, routeId: '', focus: {}, teams: [] }
  render(wrap(<Namespaces ctx={c} />))
  return { c, calls }
}
const button = (name) => screen.findByRole('button', { name })
const restores = (calls) => calls.filter(([m]) => m === 'POST')

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('the list', () => {
  it('shows each one with its days left; one that is being removed has no Restore', async () => {
    await show()
    expect(await screen.findByText('Last day')).toBeTruthy()
    expect(screen.getByText('12 days left')).toBeTruthy()
    expect(screen.getByText('Being removed')).toBeTruthy()
    expect(screen.getByText(/One that is deleted now is kept for 30 days\./)).toBeTruthy()
    expect(screen.getAllByRole('button', { name: /^Restore / }).map((b) => b.getAttribute('aria-label'))).toEqual(['Restore orders', 'Restore trades'])
    expect(screen.queryByText(/purge|remove now/i)).toBeNull()
  })

  it('a row opens in place: who owned it, who deleted it, when it goes, and its kind and tags', async () => {
    await show()
    const head = await button(/^orders/)
    expect(head.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(head)
    const li = document.getElementById('deleted-n-orders')
    expect(await within(li).findByText('shop')).toBeTruthy()
    for (const t of ['n-orders', 'Bob Stone', 'you', new Date(A.purge_after).toLocaleString()]) expect(within(li).getByText(t)).toBeTruthy()
    fireEvent.click(await button(/^trades/))
    const other = document.getElementById('deleted-n-trades')
    expect(within(other).getByText('organization-wide')).toBeTruthy()
    expect(within(other).getByText('the operator')).toBeTruthy()
    expect(head.getAttribute('aria-expanded')).toBe('true') // the first stays open
  })

  it('no rows, a directory that keeps none, and an error each have their words', async () => {
    await show({ trash: [] })
    expect(await screen.findByText('No deleted namespaces')).toBeTruthy()
    cleanup(); signOut(); clear()
    await show({ routes: { [TRASH]: { status: 503, body: NONE } } })
    expect(await screen.findByText('Deleted namespaces are not kept')).toBeTruthy()
    cleanup(); signOut(); clear()
    await show({ routes: { [TRASH]: { status: 500, body: { error: 'boom' } } } })
    expect((await screen.findByRole('alert')).textContent).toContain('boom')
  })
})

describe('the note at the limit of the list', () => {
  it.each([[1000, true], [999, false]])('%i rows: %s', async (n, noted) => {
    await show({ trash: Array.from({ length: n }, (_, i) => row(`n-${i}`, `x${i}`, 9, { purge_started: true })) })
    await screen.findByText('x0')
    expect(!!screen.queryByText(/^These are the 1,000 that are removed first\. There can be more\.$/)).toBe(noted)
  }, 30000)
})

describe('Restore', () => {
  it('says when the namespace is still cordoned', async () => {
    await show({ routes: { [RESTORE]: { namespace: 'n-orders', restored: true, cordoned: true } } })
    fireEvent.click(await button('Restore orders'))
    expect(await screen.findByText(/nobody can write to it until it is uncordoned/)).toBeTruthy()
  })

  it('gives it back, says so, reads the lists again and moves the focus to the line; Open it opens it', async () => {
    const { c, calls } = await show()
    fireEvent.click(await button('Restore orders'))
    const line = (await screen.findByText(/^orders is back, with its data/)).closest('[role=status]')
    expect(document.activeElement).toBe(line)
    expect(restores(calls)).toEqual([['POST', RESTORE, undefined]])
    expect(c.refresh).toHaveBeenCalledTimes(1)
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Restore orders' })).toBeNull())
    expect(screen.getByRole('button', { name: 'Restore trades' }).disabled).toBe(false)
    fireEvent.click(screen.getByRole('button', { name: 'Open it' }))
    expect(c.select).toHaveBeenCalledWith({ type: 'namespace', id: 'n-orders' })
  })

  it('one at a time: the others wait', async () => {
    let answer
    const { calls } = await show()
    const was = global.fetch
    global.fetch = vi.fn((url, init) => (String(url).endsWith('/restore') ? new Promise((r) => { answer = () => r(was(url, init)) }) : was(url, init)))
    fireEvent.click(await button('Restore orders'))
    expect(screen.getByRole('button', { name: 'Restore trades' }).disabled).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: 'Restore trades' }))
    await waitFor(() => expect(answer).toBeTruthy())
    answer()
    await screen.findByText(/^orders is back/)
    expect(restores(calls)).toHaveLength(1)
  })

  it('too late: it says why, offers no Open it, and reads the list again', async () => {
    const { c } = await show({ routes: { [RESTORE]: { status: 410, body: { error: 'closed', code: 'namespace_purge_due' } } } })
    fireEvent.click(await button('Restore orders'))
    expect(await screen.findByText(/^orders cannot be restored: its last day is over/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Open it' })).toBeNull()
    expect(c.refresh).toHaveBeenCalled()
  })
})

describe('who', () => {
  it('a member reads the words for a member, and may restore what they own', async () => {
    await show({ who: 'bob', trash: [A] })
    expect(await button('Restore orders')).toBeTruthy()
    expect(screen.getByText(/^The deleted namespaces that you own, or that an agent you sponsor owns\./)).toBeTruthy()
  })
})

describe('a sign-in that may not restore', () => {
  it.each([['alice', 'An administrator needs manage for that.'], ['bob', 'It needs own for that.']])('%s sees the list, no button, and the reason', async (who, why) => {
    await show({ who, caps: ['read'], trash: [A] })
    expect((await screen.findByText(/^Your sign-in can see these/)).textContent).toContain(why)
    expect(screen.queryByRole('button', { name: /^Restore/ })).toBeNull()
  })
})

describe('the way there and back', () => {
  it('the Namespaces page has a button with the number; the view has its own address; Back and All namespaces leave it', async () => {
    await show({ at: '' })
    fireEvent.click(await button('Deleted namespaces · 3'))
    expect(window.location.pathname + window.location.search).toBe('/o/acme/namespaces?view=deleted')
    expect(await button('Restore orders')).toBeTruthy()
    fireEvent.click(await button('All namespaces'))
    expect(window.location.search).toBe('')
    expect(await button('Deleted namespaces · 3')).toBeTruthy()
  })

  it('the side menu leaves the view too: the same path with no query is another address', async () => {
    await show()
    await button('Restore orders')
    navigate('/o/acme/namespaces')
    expect(window.location.search).toBe('')
    expect(await button('Deleted namespaces · 3')).toBeTruthy()
  })

  it('there is no button when the directory keeps none', async () => {
    const { calls } = await show({ at: '', routes: { [TRASH]: { status: 503, body: NONE } } })
    await waitFor(() => expect(calls.some(([, u]) => u === TRASH)).toBe(true))
    await waitFor(() => expect(screen.queryByRole('button', { name: /^Deleted namespaces/ })).toBeNull())
  })
})

describe('the Delete window', () => {
  it('says for how long it can be restored, and the log says until when', async () => {
    const { c } = await show({ at: '', routes: { '/api/v1/cluster/namespaces/n-live': ({ init }) => (init.method === 'DELETE' ? { ...LIVE, purge_after: A.purge_after } : LIVE) } })
    fireEvent.click(await button(/^live/))
    fireEvent.click(await button('Delete the namespace'))
    expect(await screen.findByText(/^Delete live\? It can be restored for 30 days/)).toBeTruthy()
    expect(screen.queryByText(/cannot be undone/)).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Delete the namespace' }))
    await waitFor(() => expect(c.log).toHaveBeenCalledWith(`deleted live; it can be restored until ${new Date(A.purge_after).toLocaleString()}`))
  })
})
