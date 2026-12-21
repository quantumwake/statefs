// The Namespaces page: a namespace opens under its row, with its facts and its
// buttons; the long parts are one click deeper; a link opens one, also when it
// is not on the first page.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { signOut } from '../../api'
import { clear } from '../../lib/cache'
import { login, wrap, revealed } from '../../test/directory'
import Namespaces from './Namespaces'

const MEMBERS = [{ id: 'm-alice', identity_id: 'i-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' }]
const A = { namespace: 'n-orders', display_name: 'orders', owner_membership_id: 'm-alice', scope: { kind: 'conversation', mode: 'shared', class: ['shared'] }, pinned_at: '2026-12-01T00:00:00Z' }
const B = { namespace: 'n-trades', display_name: 'trades', owner_membership_id: 'm-alice', scope: { tags: ['finance'] }, pinned_at: '2026-12-02T00:00:00Z' }
const FAR = { namespace: 'n-far', display_name: 'far away', owner_membership_id: 'm-alice', scope: {}, pinned_at: '2026-11-01T00:00:00Z' }
const routes = {
  '/api/v1/cluster/namespaces': { namespaces: [A, B], page_cap: 1000, total: 2, counts: { all: 2, unclassified: 1, classes: [{ class: 'shared', count: 1 }] } },
  '/api/v1/cluster/namespaces/n-orders': A, '/api/v1/cluster/namespaces/n-trades': B, '/api/v1/cluster/namespaces/n-far': FAR,
  '/api/v1/tenant/grants': { grants: [] },
}
const graph = { members: MEMBERS, authenticators: [], grants: [], namespace_count: 2 }
const show = async (over = {}, who = 'alice') => {
  const calls = await login(who, { routes })
  const c = { g: graph, gi: { ...graph, people: MEMBERS }, openDialog: vi.fn(), queryNamespace: vi.fn(), share: vi.fn(), changeGrant: vi.fn(), refresh: vi.fn(), log: vi.fn(), select: vi.fn(), grantsTick: 0, nsTick: 0, routeId: '', focus: {}, teams: [], ...over }
  render(wrap(<Namespaces ctx={c} />))
  return { c, calls }
}
const head = (name) => screen.findByRole('button', { name: new RegExp('^' + name) })

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('a namespace opens under its row', () => {
  it('a click opens it, a second closes it; it is a button with aria-expanded', async () => {
    await show()
    const b = await head('orders')
    expect(b.tagName).toBe('BUTTON')
    expect(b.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(b)
    expect(b.getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByRole('button', { name: 'Query' })).toBeTruthy()
    fireEvent.click(b)
    expect(screen.queryByRole('button', { name: 'Query' })).toBeNull()
  })

  it('several are open at once', async () => {
    await show()
    fireEvent.click(await head('orders')); fireEvent.click(await head('trades'))
    await waitFor(() => expect(screen.getAllByRole('button', { name: 'Query' })).toHaveLength(2))
  })

  it('a link opens a namespace of the list; one that is not on the page shows at the top, once', async () => {
    await show({ routeId: 'n-trades' })
    const b = await head('trades')
    await waitFor(() => expect(b.getAttribute('aria-expanded')).toBe('true'))
    expect(screen.getAllByRole('button', { name: /^trades/ })).toHaveLength(1)
    cleanup(); signOut(); clear()
    await show({ routeId: 'n-far' })
    const far = await head('far away')
    await waitFor(() => expect(far.getAttribute('aria-expanded')).toBe('true'))
    expect(screen.getAllByRole('button', { name: /^far away/ })).toHaveLength(1)
  })
})

describe('the actions of an open namespace', () => {
  it('Query, Give access and the deeper parts', async () => {
    const { c } = await show()
    fireEvent.click(await head('orders'))
    fireEvent.click(await screen.findByRole('button', { name: 'Query' }))
    expect(c.queryNamespace).toHaveBeenCalledWith('n-orders')
    fireEvent.click(screen.getByRole('button', { name: 'Give access' }))
    expect(c.share).toHaveBeenCalledWith(expect.objectContaining({ namespace: 'n-orders' }))
    // the long parts are one click deeper
    expect(screen.queryByText(/^Allowed kinds ·/)).toBeNull()
    for (const name of ['Allowed kinds', 'Indexes', 'Who has access']) expect(screen.getByRole('button', { name })).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Allowed kinds' }))
    expect(await screen.findByText(/^Allowed kinds · orders/)).toBeTruthy()
  })

  it('Delete asks, then deletes the namespace and reads the list again', async () => {
    const { c, calls } = await show()
    fireEvent.click(await head('orders'))
    fireEvent.click(await screen.findByRole('button', { name: 'Delete the namespace' }))
    expect(screen.getByRole('button', { name: 'Delete the namespace' }).dataset.variant).toBe('danger')
    expect(calls.filter(([m]) => m === 'DELETE')).toEqual([])
    fireEvent.click(screen.getByRole('button', { name: 'Delete the namespace' }))
    await waitFor(() => expect(calls).toContainEqual(['DELETE', '/api/v1/cluster/namespaces/n-orders', undefined]))
    await waitFor(() => expect(c.refresh).toHaveBeenCalled())
  })

  it('Delete of a namespace that a link named leaves the link, and focus goes to New namespace', async () => {
    window.history.replaceState(null, '', '/o/acme/namespaces/n-far')
    const { calls } = await show({ routeId: 'n-far' })
    fireEvent.click(await screen.findByRole('button', { name: 'Delete the namespace' }))
    fireEvent.click(screen.getByRole('button', { name: 'Delete the namespace' }))
    await waitFor(() => expect(calls).toContainEqual(['DELETE', '/api/v1/cluster/namespaces/n-far', undefined]))
    await waitFor(() => expect(window.location.pathname).toBe('/o/acme/namespaces'))
    await waitFor(() => expect(document.activeElement).toBe(screen.getAllByRole('button', { name: 'New namespace' })[0]))
  })

  it('Delete of a namespace that no link named keeps the address, and focus goes to New namespace', async () => {
    window.history.replaceState(null, '', '/o/acme/namespaces')
    await show()
    fireEvent.click(await head('orders'))
    fireEvent.click(await screen.findByRole('button', { name: 'Delete the namespace' }))
    fireEvent.click(screen.getByRole('button', { name: 'Delete the namespace' }))
    await waitFor(() => expect(document.activeElement).toBe(screen.getAllByRole('button', { name: 'New namespace' })[0]))
    expect(window.location.pathname).toBe('/o/acme/namespaces')
  })

  it('a seat that neither owns the namespace nor administers sees no Delete and no Share', async () => {
    await show({}, 'carol') // the namespaces belong to m-alice
    fireEvent.click(await head('orders'))
    expect(await screen.findByRole('button', { name: 'Query' })).toBeTruthy() // the row is open
    expect(screen.queryByRole('button', { name: 'Delete the namespace' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Give access' })).toBeNull()
  })

  it('Make it a channel opens its window for a namespace that is not one', async () => {
    await show()
    fireEvent.click(await head('trades'))
    fireEvent.click(await screen.findByRole('button', { name: 'Make it a channel' }))
    expect(await screen.findByRole('dialog')).toBeTruthy()
  })
})

describe('a link brings its row into view', () => {
  it('scrolls the linked row, once the page has drawn it', async () => {
    const seen = await revealed(async (seen) => {
      await show({ routeId: 'n-far' })
      await waitFor(() => expect(seen).toContain('namespace-n-far'))
    })
    expect(seen).toContain('namespace-n-far')
  })
})
