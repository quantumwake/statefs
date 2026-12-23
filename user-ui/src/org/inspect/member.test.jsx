// The grants of a member: an administrator can add one there; nobody else can.
// Its teams (RFC-0039) are one row of the first section.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { MemberDetails } from './inspect'

const carol = { id: 'm-carol', username: 'carol', kind: 'person', created_at: '2026-12-01T00:00:00Z' }
const graph = { members: [carol], people: [carol], authenticators: [], grants: [] }

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

it.each([['alice', true], ['bob', false]])('%s, administrator %s', async (who, admin) => {
  global.fetch = vi.fn(async (url) => ({ ok: true, status: 200, json: async () => (String(url).includes('/auth/token') ? { token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: admin, caps: ['read', 'write', 'own', 'manage'] } } : { namespaces: [], grants: [] }) }))
  await api.login(who, 'x', 'acme')
  const onGrant = vi.fn()
  const no = vi.fn()
  render(<ThemeProvider theme={defaultTheme}><MemberDetails member={carol} graph={graph} grantsTick={0} onGrant={onGrant} onCredential={no} onSelect={no} onRefresh={no} onClear={no} onShare={no} onChangeGrant={no} log={no} enrollment={{ url: null }} /></ThemeProvider>)
  const add = screen.queryByRole('button', { name: 'Give access' })
  expect(!!add).toBe(admin)
  if (!admin) return
  fireEvent.click(add)
  expect(onGrant).toHaveBeenCalledWith('m-carol')
})

describe('the teams of the seat (RFC-0039)', () => {
  const show = async (teams, who = 'alice') => {
    global.fetch = vi.fn(async (url) => ({ ok: true, status: 200, json: async () => (String(url).includes('/auth/token') ? { token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: who === 'alice', caps: ['read', 'write', 'own', 'manage'] } } : String(url).includes('/tenant/teams') ? (teams ? { teams } : { error: 'not found' }) : { namespaces: [], grants: [] }), ...(String(url).includes('/tenant/teams') && !teams ? { ok: false, status: 404 } : {}) }))
    await api.login(who, 'x', 'acme')
    const onSelect = vi.fn()
    const onTeam = vi.fn()
    const no = vi.fn()
    render(<ThemeProvider theme={defaultTheme}><MemberDetails member={carol} graph={graph} grantsTick={0} onGrant={no} onCredential={no} onSelect={onSelect} onTeam={onTeam} onRefresh={no} onClear={no} onShare={no} onChangeGrant={no} log={no} enrollment={{ url: null }} /></ThemeProvider>)
    return onTeam
  }
  const team = (name, seats) => ({ name, seats, seat_count: seats.length, grant_count: 0, grants: [] })

  it('lists the teams that hold the seat, each a link to the team', async () => {
    const onTeam = await show([team('reviewers', ['carol']), team('writers', ['bob']), team('ops', ['carol', 'bob'])])
    const link = await screen.findByRole('button', { name: 'reviewers' })
    expect(screen.getByRole('button', { name: 'ops' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'writers' })).toBeNull()
    fireEvent.click(link)
    expect(onTeam).toHaveBeenCalledWith('reviewers')
  })

  it('says so when the seat is in no team, and shows no row when the directory has no teams', async () => {
    await show([team('writers', ['bob'])])
    expect(await screen.findByText(/^In no team/)).toBeTruthy()
    cleanup(); signOut(); clear()
    await show(null)
    await screen.findByText(/^Added /)
    expect(screen.queryByText(/In no team/)).toBeNull()
  })
})

it.each([[8, false], [9, true]])('%s namespaces of its own: search field %s', async (n, search) => {
  global.fetch = vi.fn(async (url) => ({ ok: true, status: 200, json: async () => (String(url).includes('/auth/token') ? { token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } } : { namespaces: [], grants: [] }) }))
  await api.login('alice', 'x', 'acme')
  const no = vi.fn()
  render(<ThemeProvider theme={defaultTheme}><MemberDetails member={carol} graph={{ ...graph, owned_counts: { 'm-carol': n } }} grantsTick={0} onGrant={no} onCredential={no} onSelect={no} onRefresh={no} onClear={no} onShare={no} onChangeGrant={no} log={no} enrollment={{ url: null }} /></ThemeProvider>)
  expect(await screen.findByText(new RegExp(`^Their own · ${n}$`))).toBeTruthy()
  expect(!!screen.queryByPlaceholderText('Search by name or id')).toBe(search)
})
