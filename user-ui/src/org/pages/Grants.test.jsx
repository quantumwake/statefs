// The Grants page shows the grant that each seat has in the end, and where it
// comes from (RFC-0039 §6.3): its own grant, or its teams.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, within } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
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
]
const MEMBERS = ['cy', 'ana', 'eve', 'bob', 'nia'].map((u) => ({ id: 'm-' + u, username: u, kind: 'person' }))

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

const show = () => {
  const ctx = { g: { members: MEMBERS }, people: MEMBERS, select: vi.fn(), go: vi.fn(), grant: vi.fn(), changeGrant: vi.fn(), log: vi.fn(), grantsTick: 0 }
  render(<ThemeProvider theme={defaultTheme}><Grants ctx={ctx} /></ThemeProvider>)
  return ctx
}
const rowOf = async (name) => (await screen.findByRole('button', { name: new RegExp(`^${name}$`) })).closest('tr')

describe('one row for each seat and namespace', () => {
  it('a direct grant over a team grant is one row, and says which team it replaces', async () => {
    show()
    const cy = await rowOf('cy')
    expect(cy.textContent).toContain('Direct, replaces team reviewers')
    expect(cy.textContent).toContain('Read')
    expect(screen.getAllByRole('button', { name: 'cy' })).toHaveLength(1)
  })

  it('team grants add up into one row that links to each team', async () => {
    const ctx = show()
    const ana = await rowOf('ana')
    expect(ana.textContent).toContain('Write')
    fireEvent.click(within(ana).getByRole('button', { name: 'reviewers' }))
    expect(ctx.go).toHaveBeenCalledWith('teams')
    expect(ctx.select).toHaveBeenCalledWith({ type: 'team', id: 'reviewers' })
    expect(within(ana).getByRole('button', { name: 'writers' })).toBeTruthy()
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

  it('says what a revoke gives back when a direct grant replaces a team grant', async () => {
    show()
    const cy = await rowOf('cy')
    fireEvent.click(within(cy).getByRole('button', { name: 'Revoke' }))
    expect(await screen.findByText(/The seat then has what the team reviewers gives\./)).toBeTruthy()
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
