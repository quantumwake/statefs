// The window that gives access, for a seat that is in a team (RFC-0039 §6.3
// rule 8, examples 3 and 4): before an administrator saves a direct grant
// that replaces what the team gives, the window says what the seat loses or
// gains. A refusal shows the words of the directory.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { GrantDialog } from './GrantDialog'

const PEOPLE = [
  { id: 'm-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' },
  { id: 'm-bob', username: 'bob', kind: 'person', display_name: 'Bob Stone' },
  { id: 'm-dee', username: 'dee', kind: 'person', display_name: 'Dee Park' },
  { id: 'm-ana', username: 'ana', kind: 'person', display_name: 'Ana Silva' },
]
const SPACE = { namespace: 'n-orders', display_name: 'orders', owner_membership_id: 'm-bob', scope: { kind: 'conversation', mode: 'shared', class: ['shared'] }, allowed_kinds: { everyone: ['post.comment'], by_grant: ['post.decision'] } }
const row = (username, source, access, kinds = []) => ({ membership_id: 'm-' + username, username, namespace: 'n-orders', source, access, kinds })
const DEE = [{ ...row('dee', 'direct', 'write'), replaces_team: true }, row('dee', 'reviewers', 'write', ['post.decision'])]
const ANA = [row('ana', 'reviewers', 'write', ['post.decision']), row('ana', 'readers', 'read')]

let rows, saved, refuse
function directory(who) {
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: who === 'alice', caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/grants' && init.method === 'POST') {
      if (refuse) return { ok: false, status: 403, json: async () => ({ error: refuse }) }
      saved.push(JSON.parse(init.body))
      return ok({})
    }
    if (u.pathname === '/api/v1/tenant/grants') return ok({ grants: rows })
    if (u.pathname === '/api/v1/cluster/namespaces/n-orders') return ok(SPACE)
    return ok({ namespaces: [], counts: {} })
  })
}
const open = async (who, username) => {
  directory(who)
  await api.login(who, 'x', 'acme')
  const f = { onClose: vi.fn(), onDone: vi.fn() }
  render(<ThemeProvider theme={defaultTheme}><GrantDialog target={{ kind: 'grant', username, namespace: 'n-orders', label: 'orders' }} members={PEOPLE} log={vi.fn()} {...f} /></ThemeProvider>)
  return f
}

beforeEach(() => { signOut(); clear(); saved = []; refuse = '' })
afterEach(cleanup)

describe('an administrator changes the grant of a seat that a team gives access to', () => {
  it('example 4: write with no types replaces the team, and dee loses the decisions', async () => {
    rows = DEE
    await open('alice', 'dee')
    expect(await screen.findByText('Dee Park is in the team reviewers, which gives access here.')).toBeTruthy()
    expect(screen.getByText(/A direct grant replaces what the team gives, all of it\. Dee Park can no longer approve requests\./)).toBeTruthy()
  })

  it('the notice follows the choices: with the type chosen nothing is lost; with read, the write goes too', async () => {
    rows = DEE
    await open('alice', 'dee')
    await screen.findByText(/is in the team reviewers/)
    fireEvent.click(screen.getByRole('checkbox', { name: /Approve requests/i }))
    expect(screen.getByText(/Nothing changes for Dee Park now\./)).toBeTruthy()
    fireEvent.click(screen.getByRole('radio', { name: 'Read' }))
    expect(screen.getByText(/Dee Park can no longer write\. Dee Park can no longer approve requests\./)).toBeTruthy()
  })

  it('shows where the grant of the seat comes from now', async () => {
    rows = ANA
    await open('alice', 'ana')
    expect(await screen.findByText(/Read and write \(teams readers, reviewers\)/)).toBeTruthy()
  })

  it('a seat that has only team grants starts from write, and the save is its own grant', async () => {
    rows = ANA
    const f = await open('alice', 'ana')
    await screen.findByText(/is in the teams readers and reviewers, which give access here/)
    expect(screen.getByRole('radio', { name: 'Read and write' }).checked).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
    expect(saved).toEqual([{ username: 'ana', namespace: 'n-orders', access: 'write' }])
  })

  it('a seat in no team gets no notice', async () => {
    rows = [row('dee', 'direct', 'read')]
    await open('alice', 'dee')
    await screen.findByText(/Now:/)
    expect(screen.queryByText(/which gives access here/)).toBeNull()
  })
})

describe('an owner who is not an administrator', () => {
  it('sees no notice, and sees the refusal of the directory, which names the team', async () => {
    rows = DEE
    refuse = 'dee is in the team reviewers, which gives access here: only an administrator may change the direct grant'
    const f = await open('bob', 'dee')
    await screen.findByText(/Now:/)
    expect(screen.queryByText(/A direct grant replaces/)).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toContain(refuse))
    expect(f.onClose).not.toHaveBeenCalled()
  })
})
