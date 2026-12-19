// The grants of a namespace and of a seat in the inspector, and the count of
// "shared with" (RFC-0039): each is one row for each seat, from the effective
// grants; a team grant is revoked on the Teams page; a pair that a team
// reaches is changed by an administrator only.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, renderHook } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { effectiveGrants } from '../../lib/allowedKinds'
import { GrantedList, SharedWith, useSharedCounts } from './inspect'

const NS = { namespace: 'n-orders', display_name: 'orders', owner_membership_id: 'm-me' }
const PEOPLE = ['ana', 'cy', 'eve'].map((u) => ({ id: 'm-' + u, username: u, kind: 'person' }))
const row = (username, source, access, kinds = [], more = {}) => ({ membership_id: 'm-' + username, username, namespace: 'n-orders', source, access, kinds, ...more })
const ROWS = [row('ana', 'reviewers', 'write', ['post.decision']), row('cy', 'direct', 'read', [], { replaces_team: true }), row('cy', 'reviewers', 'write'), row('eve', 'direct', 'write'), row('nia', 'direct', 'none')]
const wrap = (el) => <ThemeProvider theme={defaultTheme}>{el}</ThemeProvider>
const login = async (manage) => {
  global.fetch = vi.fn(async (url) => {
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (String(url).includes('/auth/token')) return ok({ token: 't', tenant: 'acme', claims: { sub: 'me', tenant: 'acme', membership: 'm-me', is_admin: manage, caps: ['read', 'write', 'own', 'manage'] } })
    if (String(url).includes('/tenant/grants')) return ok({ grants: ROWS })
    return ok(NS)
  })
  await api.login('me', 'x', 'acme')
}

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('the namespace inspector: Shared with', () => {
  const show = (manage) => {
    const f = { onSelect: vi.fn(), onChangeGrant: vi.fn(), onRevoke: vi.fn() }
    render(wrap(<SharedWith ns={NS} grants={effectiveGrants(ROWS)} people={PEOPLE} manage={manage} {...f} />))
    return f
  }
  const lastButton = (el) => [...el.querySelectorAll('button')].at(-1)
  const within = (name) => screen.getByRole('button', { name }).closest('div.flex')

  it('a team row says its team and has no Revoke; a direct row has it', async () => {
    await login(true)
    show(true)
    expect(within('ana').textContent).toContain('Team reviewers')
    expect(lastButton(within('ana')).textContent).toBe('change')
    expect(within('eve').textContent).toContain('revoke')
  })

  it('an owner who is not an administrator is told, on a pair that a team reaches', async () => {
    await login(false)
    show(false)
    expect(within('ana').textContent).toContain('An administrator changes this')
    expect(within('ana').textContent).not.toMatch(/change$|revoke/)
    expect(within('cy').textContent).toContain('An administrator changes this')
    expect(within('eve').textContent).toContain('revoke')
  })

  it('revokes through the callback, with the row', async () => {
    await login(true)
    const f = show(true)
    fireEvent.click(lastButton(within('eve')))
    expect(f.onRevoke).toHaveBeenCalledWith(expect.objectContaining({ username: 'eve' }))
  })
})

describe('the seat inspector: Granted', () => {
  it('one row for each namespace, its source, no Revoke on a team row, and the lock for an owner', async () => {
    await login(false)
    const graph = { members: PEOPLE, grants: [row('ana', 'reviewers', 'write'), row('ana', 'direct', 'read', [], { namespace: 'n-two' })] }
    render(wrap(<GrantedList member={PEOPLE[0]} graph={graph} onSelect={vi.fn()} onRefresh={vi.fn()} onChangeGrant={vi.fn()} log={vi.fn()} />))
    expect(await screen.findAllByText(/write · team reviewers/)).toHaveLength(1)
    expect(screen.getAllByText('An administrator changes this')).toHaveLength(1)
    expect(screen.getByRole('button', { name: 'revoke' })).toBeTruthy() // the direct row on n-two, no team
  })
})

describe('the count of "shared with"', () => {
  it('counts one for each seat and namespace, and none for a row with no access', async () => {
    await login(true)
    const { result } = renderHook(() => useSharedCounts(true, 0))
    await waitFor(() => expect(result.current).toEqual({ 'n-orders': 3 }))
  })
})
