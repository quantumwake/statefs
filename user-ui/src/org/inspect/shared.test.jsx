// The grants of a namespace and of a seat in the inspector, and the count of
// "shared with" (RFC-0039): each is one row for each seat, from the effective
// grants; a team grant is revoked on the Teams page; a pair that a team
// reaches is changed by an administrator only.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, cleanup, waitFor, renderHook } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { changeButton, choices, close, openChange, revoke, takeOut } from '../../test/changeAccess'
import { clear } from '../../lib/cache'
import { effectiveGrants } from '../../lib/allowedKinds'
import { GrantedList, SharedWith, useSharedCounts } from './inspect'

const NS = { namespace: 'n-orders', display_name: 'orders', owner_membership_id: 'm-me' }
const PEOPLE = ['ana', 'cy', 'eve'].map((u) => ({ id: 'm-' + u, username: u, kind: 'person' }))
const row = (username, source, access, kinds = [], more = {}) => ({ membership_id: 'm-' + username, username, namespace: 'n-orders', source, access, kinds, ...more })
const ROWS = [row('ana', 'reviewers', 'write', ['post.decision']), row('cy', 'direct', 'read', [], { replaces_team: true }), row('cy', 'reviewers', 'write'), row('eve', 'direct', 'write'), row('nia', 'direct', 'none')]
const TWO = row('ana', 'direct', 'none', [], { namespace: 'n-two' })
const wrap = (el) => <ThemeProvider theme={defaultTheme}>{el}</ThemeProvider>
const login = async (manage) => {
  global.fetch = vi.fn(async (url) => {
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (String(url).includes('/auth/token')) return ok({ token: 't', tenant: 'acme', claims: { sub: 'me', tenant: 'acme', membership: 'm-me', is_admin: manage, caps: ['read', 'write', 'own', 'manage'] } })
    if (String(url).includes('namespace=n-two')) return ok({ grants: [TWO] })
    if (String(url).includes('/tenant/grants')) return ok({ grants: ROWS })
    return ok(NS)
  })
  await api.login('me', 'x', 'acme')
}

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('the namespace inspector: Shared with', () => {
  const TEAMS = [{ name: 'reviewers', seats: ['ana', 'cy'], grants: [{ namespace: 'n-orders', access: 'write' }] }]
  const show = (manage) => {
    const f = { onSelect: vi.fn(), onChangeGrant: vi.fn(), ask: vi.fn(), save: vi.fn() }
    render(wrap(<SharedWith ns={NS} grants={effectiveGrants(ROWS)} people={PEOPLE} manage={manage} teams={TEAMS} {...f} />))
    return f
  }
  const within = (name) => screen.getByRole('button', { name }).closest('[id^="shared-"]')

  it('an administrator: each row says the access and the reason, and has the one button', async () => {
    await login(true)
    show(true)
    expect(within('ana').textContent).toContain('can write · through the team “reviewers”')
    expect(within('eve').textContent).toContain('can write · set for this person')
    expect(within('cy').textContent).toContain('can read · set for this person, instead of the team “reviewers”')
    for (const u of ['ana', 'cy', 'eve']) expect(changeButton(within(u))).toBeTruthy()
  })

  it('an owner who is not an administrator: only "stop sharing" where a team reaches, and the choices elsewhere', async () => {
    await login(false)
    show(false)
    for (const name of ['ana', 'cy']) {
      const win = await openChange(within(name))
      expect(win.getByText('An administrator changes this. You can remove the team grant on orders.')).toBeTruthy()
      expect(choices(win)).toEqual([])
      expect(win.getByRole('button', { name: 'Stop sharing orders with the team reviewers' })).toBeTruthy()
      close(win)
    }
    expect(choices(await openChange(within('eve')))).toEqual(['Read', 'Read and write', 'No access'])
  })

  it('the window asks for the removal, with the row', async () => {
    await login(true)
    const f = show(true)
    await revoke(within('eve'))
    expect(f.ask).toHaveBeenCalledWith(expect.objectContaining({ kind: 'revoke', username: 'eve', rowKey: 'm-eve' }))
    await takeOut(within('ana'), 'ana', 'reviewers')
    expect(f.ask).toHaveBeenLastCalledWith({ kind: 'seat', team: 'reviewers', username: 'ana', rowKey: 'm-ana' })
  })
})

describe('the seat inspector: Granted', () => {
  it('one row for each namespace, its reason, and the lock for an owner on a team row', async () => {
    await login(false)
    const graph = { members: PEOPLE, grants: [row('ana', 'reviewers', 'write'), TWO] }
    render(wrap(<GrantedList member={PEOPLE[0]} graph={graph} onSelect={vi.fn()} onRefresh={vi.fn()} onChangeGrant={vi.fn()} log={vi.fn()} />))
    expect(await screen.findAllByText(/can write · through the team “reviewers”/)).toHaveLength(1)
    const [team, own] = screen.getAllByRole('button', { name: /^Change access/ }).map((b) => b.closest('[id^="granted-"]'))
    const win = await openChange(team)
    expect(win.getByText(/An administrator changes this/)).toBeTruthy()
    expect(choices(win)).toEqual([])
    close(win)
    expect(choices(await openChange(own))).toEqual(['Read', 'Read and write', 'No access', 'Nothing set']) // the direct row on n-two, no team
  })
})

describe('the count of "shared with"', () => {
  it('counts one for each seat and namespace, and none for a row with no access', async () => {
    await login(true)
    const { result } = renderHook(() => useSharedCounts(true, 0))
    await waitFor(() => expect(result.current).toEqual({ 'n-orders': 3 }))
  })

  it('does not count a seat that ended', async () => {
    await login(true)
    const people = PEOPLE.map((p) => (p.username === 'eve' ? { ...p, retired_at: '2026-12-01T00:00:00Z' } : p))
    const { result } = renderHook(() => useSharedCounts(true, 0, people))
    await waitFor(() => expect(result.current).toEqual({ 'n-orders': 2 }))
  })
})
