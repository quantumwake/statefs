// The Teams section in the shell (RFC-0039): it shows only when the directory
// answers the team routes. A directory with none answers 404 (older, or
// rolled back): no entry in the menu, and the route of the page opens the
// overview. Any other seat sees the entry too, for its own teams.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, cleanup, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../api'
import { clear } from '../lib/cache'
import OrgShell from './OrgShell'

const GRAPH = { tenant: { slug: 'acme', display_name: 'Acme' }, members: [], authenticators: [], grants: [], namespace_count: 0, owned_counts: {}, granted_counts: {}, session_counts: {}, page_cap: 1000 }
let teams
function directory(who) {
  global.fetch = vi.fn(async (url) => {
    const u = new URL(url, 'http://x')
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: who === 'alice', caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/teams') return teams ? ok({ teams }) : { ok: false, status: 404, json: async () => ({ error: 'not found' }) }
    if (u.pathname === '/api/v1/tenant/graph') return ok(GRAPH)
    if (u.pathname === '/api/v1/tenant/members') return ok({ members: [] })
    return ok({})
  })
}
const show = async (who, section) => {
  directory(who)
  await api.login(who, 'x', 'acme')
  const activity = { log: vi.fn(), events: [], flash: '' }
  render(<ThemeProvider theme={defaultTheme}><OrgShell config={{ product: {}, plugins: [] }} route={{ section }} activity={activity} onSwitch={vi.fn()} onAccount={vi.fn()} onSignOut={vi.fn()} /></ThemeProvider>)
  await screen.findByRole('button', { name: /^Grants/ })
}

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

describe('the Teams entry of the menu', () => {
  it.each(['alice', 'carol'])('is there for %s when the directory has teams, and opens the page', async (who) => {
    teams = [{ name: 'reviewers', seat_count: 1, grant_count: 0, seats: ['carol'], grants: [] }]
    await show(who, 'teams')
    expect(await screen.findByRole('button', { name: /^Teams/ })).toBeTruthy()
    expect(await screen.findByRole('heading', { name: 'Teams' })).toBeTruthy()
  })

  it('is not there when the directory answers 404, and the route opens the overview', async () => {
    teams = null
    await show('alice', 'teams')
    await waitFor(() => expect(fetch).toHaveBeenCalledWith(expect.stringContaining('/tenant/teams'), expect.anything()))
    expect(screen.queryByRole('button', { name: /^Teams/ })).toBeNull()
    expect(screen.queryByRole('heading', { name: 'Teams' })).toBeNull()
  })
})
