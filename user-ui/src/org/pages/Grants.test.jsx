// The Grants page shows the grant that each seat has in the end, and where it
// comes from (RFC-0039 §6.3): its own grant, or its teams.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, within, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { revealed } from '../../test/directory'
import { clear } from '../../lib/cache'
import Grants from './Grants'

const SPACE = { namespace: 'n-orders', display_name: 'orders', owner_membership_id: 'm-bob', allowed_kinds: { everyone: ['post.comment'], by_grant: ['post.decision'] } }
const row = (username, source, access, kinds = [], more = {}) => ({ membership_id: 'm-' + username, username, namespace: 'n-orders', source, access, kinds, ...more })
const GRANTS = [
  row('cy', 'direct', 'read', [], { replaces_team: true }),
  row('cy', 'reviewers', 'write', ['post.decision']),
  row('ana', 'reviewers', 'write', ['post.decision']),
  row('ana', 'writers', 'write'),
  row('eve', 'direct', 'write', ['post.decision']),
  row('nia', 'direct', 'none'),
  row('kay', 'direct', 'none', [], { replaces_team: true }),
  row('kay', 'reviewers', 'read'),
]
const MEMBERS = ['cy', 'ana', 'eve', 'bob', 'nia', 'kay'].map((u) => ({ id: 'm-' + u, username: u, kind: 'person' }))

let who = 'alice'
beforeEach(async () => {
  signOut(); clear(); who = 'alice'
  global.fetch = vi.fn(async (url) => {
    const u = new URL(url, 'http://x')
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: who === 'alice', caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/grants') return ok({ grants: GRANTS })
    return ok(SPACE)
  })
  await api.login('alice', 'x', 'acme')
})
const as = async (name) => { signOut(); clear(); who = name; await api.login(name, 'x', 'acme') }
afterEach(cleanup)

const show = (over = {}) => {
  const ctx = { g: { members: MEMBERS }, people: MEMBERS, select: vi.fn(), openTeam: vi.fn(), grant: vi.fn(), changeGrant: vi.fn(), log: vi.fn(), grantsTick: 0, routeId: '', ...over }
  render(<ThemeProvider theme={defaultTheme}><Grants ctx={ctx} /></ThemeProvider>)
  return ctx
}
const head = async (name) => screen.findByRole('button', { name: new RegExp(`^${name} `) })
// rowOf opens the row of a seat and answers the details under it.
const rowOf = async (name) => {
  const b = await head(name)
  if (b.getAttribute('aria-expanded') !== 'true') fireEvent.click(b)
  return document.getElementById(b.getAttribute('aria-controls'))
}

describe('one row for each seat and namespace', () => {
  it('a direct grant over a team grant is one row, and says which team it replaces', async () => {
    show()
    const cy = await rowOf('cy')
    expect(cy.textContent).toContain('Direct, replaces team reviewers')
    expect(cy.textContent).toContain('Read')
    expect(screen.getAllByRole('button', { name: /^cy / })).toHaveLength(1)
  })

  it('a click opens a grant, a second closes it; several are open; a link opens one', async () => {
    show()
    const b = await head('eve')
    expect(b.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(b)
    expect(b.getAttribute('aria-expanded')).toBe('true')
    fireEvent.click(b)
    expect(b.getAttribute('aria-expanded')).toBe('false')
    await rowOf('eve'); await rowOf('ana')
    expect((await head('eve')).getAttribute('aria-expanded')).toBe('true')
    expect((await head('ana')).getAttribute('aria-expanded')).toBe('true')
    cleanup(); signOut(); clear(); await api.login('alice', 'x', 'acme')
    show({ routeId: 'm-cy:n-orders' })
    await waitFor(async () => expect((await head('cy')).getAttribute('aria-expanded')).toBe('true'))
  })

  it('team grants add up into one row that links to each team', async () => {
    const ctx = show()
    const ana = await rowOf('ana')
    expect(ana.textContent).toContain('Write')
    fireEvent.click(within(ana).getByRole('button', { name: 'reviewers' }))
    expect(ctx.openTeam).toHaveBeenCalledWith('reviewers')
    expect(within(ana).getByRole('button', { name: 'writers' })).toBeTruthy()
  })

  it('the member and the namespace of the grant are links', async () => {
    const ctx = show()
    const eve = await rowOf('eve')
    fireEvent.click(within(eve).getByRole('button', { name: 'eve' }))
    expect(ctx.select).toHaveBeenLastCalledWith({ type: 'member', id: 'm-eve' })
    fireEvent.click(within(eve).getByRole('button', { name: 'orders' }))
    expect(ctx.select).toHaveBeenLastCalledWith({ type: 'namespace', id: 'n-orders' })
  })

  it('a team grant is changed on the Teams page: no Revoke here; a direct grant has it', async () => {
    const ctx = show()
    const ana = await rowOf('ana')
    expect(within(ana).queryByRole('button', { name: 'Revoke' })).toBeNull()
    fireEvent.click(within(ana).getByRole('button', { name: 'Change' }))
    expect(ctx.changeGrant).toHaveBeenCalledWith('ana', 'n-orders', 'orders')
    const eve = await rowOf('eve')
    expect(within(eve).getByRole('button', { name: 'Revoke' })).toBeTruthy()
    expect(eve.textContent).toContain('Direct')
  })

  it('says what a revoke gives back when a direct grant replaces a team grant, then revokes', async () => {
    show()
    const cy = await rowOf('cy')
    fireEvent.click(within(cy).getByRole('button', { name: 'Revoke' }))
    expect(await screen.findByText(/The seat then has what the team reviewers gives\./)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))
    await waitFor(() => expect(global.fetch.mock.calls.some(([u, i]) => String(u).includes('/tenant/grants?username=cy') && i?.method === 'DELETE')).toBe(true))
  })
})

describe('a seat that is not an administrator (an owner)', () => {
  it('cannot change or revoke a pair that a team reaches (rule 8): the row says who can', async () => {
    await as('bob')
    show()
    for (const name of ['cy', 'ana']) {
      const r = await rowOf(name)
      expect(within(r).queryByRole('button', { name: 'Change' })).toBeNull()
      expect(within(r).queryByRole('button', { name: 'Revoke' })).toBeNull()
      expect(r.textContent).toContain('An administrator changes this')
    }
  })

  it('still changes and revokes a pair that no team reaches', async () => {
    await as('bob')
    show()
    const eve = await rowOf('eve')
    expect(within(eve).getByRole('button', { name: 'Change' })).toBeTruthy()
    expect(within(eve).getByRole('button', { name: 'Revoke' })).toBeTruthy()
  })
})

describe('a grant row with access none', () => {
  it('says No access, never Read', async () => {
    show()
    const nia = await rowOf('nia')
    expect(nia.textContent).toContain('No access')
    expect(nia.textContent).not.toMatch(/Read/)
  })
})

describe('a direct none over a team grant', () => {
  it('shows the No access tag and which team it replaces', async () => {
    show()
    const kay = await rowOf('kay')
    expect(kay.textContent).toContain('No access')
    expect(kay.textContent).toContain('Direct, replaces team reviewers')
    expect(kay.textContent).not.toMatch(/Read/)
    expect(screen.getAllByRole('button', { name: /^kay / })).toHaveLength(1)
  })

  it('a direct none that hides no team says only Direct', async () => {
    show()
    const nia = await rowOf('nia')
    expect(nia.textContent).toContain('Direct')
    expect(nia.textContent).not.toContain('replaces')
  })

  it('Change opens the dialog for the pair; Revoke says the teams apply again, then removes the row', async () => {
    const ctx = show()
    const kay = await rowOf('kay')
    fireEvent.click(within(kay).getByRole('button', { name: 'Change' }))
    expect(ctx.changeGrant).toHaveBeenCalledWith('kay', 'n-orders', 'orders')
    fireEvent.click(within(kay).getByRole('button', { name: 'Revoke' }))
    expect(await screen.findByText(/Revoke the no-access grant of kay\? The grant stops hiding what teams give\. The seat then has what the team reviewers gives\./)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }))
    await waitFor(() => expect(global.fetch.mock.calls.some(([u, i]) => String(u).includes('/tenant/grants?username=kay') && i?.method === 'DELETE')).toBe(true))
  })

  it('an owner who is not an administrator cannot change or revoke it (rule 8)', async () => {
    await as('bob')
    show()
    const kay = await rowOf('kay')
    expect(within(kay).queryByRole('button', { name: 'Revoke' })).toBeNull()
    expect(kay.textContent).toContain('An administrator changes this')
  })
})

describe('a link brings its row into view', () => {
  it('scrolls the linked row, once the page has drawn it', async () => {
    const seen = await revealed(async (seen) => {
      show({ routeId: 'm-cy:n-orders' })
      await waitFor(() => expect(seen).toContain('grant-m-cy_n-orders'))
    })
    expect(seen).toContain('grant-m-cy_n-orders')
  })
})
