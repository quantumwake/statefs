// The window that gives access, for a seat that is in a team (RFC-0039 §6.3
// rules 1, 2 and 8, examples 3, 4 and 9): before an administrator saves a
// direct grant that replaces what the team gives, the window says what the
// seat loses or gains. "Now" is what the directory says the seat has (the
// access view of the namespace), not a guess from the rows. A refusal shows
// the words of the directory.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { GrantDialog } from './GrantDialog'

const PEOPLE = [
  { id: 'm-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' },
  { id: 'm-adm', username: 'adm', kind: 'person', is_admin: true, display_name: 'Adm Two' },
  { id: 'm-bob', username: 'bob', kind: 'person', display_name: 'Bob Stone' },
  { id: 'm-dee', username: 'dee', kind: 'person', display_name: 'Dee Park' },
  { id: 'm-ana', username: 'ana', kind: 'person', display_name: 'Ana Silva' },
  { id: 'm-cy', username: 'cy', kind: 'person', display_name: 'Cy Young' },
  { id: 'm-fay', username: 'fay', kind: 'person', display_name: 'Fay Lund' },
]
const RULES = { everyone: ['post.comment'], by_grant: ['post.decision'] }
const SPACE = { namespace: 'n-orders', display_name: 'orders', owner_membership_id: 'm-bob', scope: { kind: 'conversation', mode: 'shared', class: ['shared'] }, allowed_kinds: RULES }
const row = (username, source, access, kinds = []) => ({ membership_id: 'm-' + username, username, namespace: 'n-orders', source, access, kinds })
const REVIEWERS = { type: 'team', team: 'reviewers', access: 'write', kinds: ['post.decision'] }
const READERS = { type: 'team', team: 'readers', access: 'read', kinds: [] }
const ticket = (granted) => ['post.comment', ...granted]
// The seats of the namespace as the access view answers them.
const VIEW0 = {
  dee: { effective: { access: 'write', kinds: ticket([]) }, routes: [{ type: 'direct', access: 'write', kinds: [] }, { ...REVIEWERS, replaced: true }] },
  cy: { effective: { access: 'read', kinds: ticket([]) }, routes: [{ type: 'direct', access: 'read', kinds: [] }, { ...REVIEWERS, replaced: true }] },
  ana: { effective: { access: 'write', kinds: ticket(['post.decision']) }, routes: [REVIEWERS, READERS] },
  adm: { effective: { access: 'write', kinds: ticket(['post.decision']) }, routes: [{ type: 'admin', access: 'write' }, REVIEWERS] },
}
const ROWS0 = {
  dee: [{ ...row('dee', 'direct', 'write'), replaces_team: true }, row('dee', 'reviewers', 'write', ['post.decision'])],
  cy: [{ ...row('cy', 'direct', 'read'), replaces_team: true }, row('cy', 'reviewers', 'write', ['post.decision'])],
  ana: [row('ana', 'reviewers', 'write', ['post.decision']), row('ana', 'readers', 'read')],
  adm: [row('adm', 'reviewers', 'write', ['post.decision'])],
  fay: [row('fay', 'direct', 'read')],
}

let who, view, saved, refuse, VIEW, ROWS, viewStatus
function directory(by) {
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: by, tenant: 'acme', membership: 'm-' + by, is_admin: by === 'alice', caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/grants' && init.method === 'POST') {
      if (refuse) return { ok: false, status: 403, json: async () => ({ error: refuse }) }
      saved.push(JSON.parse(init.body))
      return ok({})
    }
    if (u.pathname === '/api/v1/tenant/grants') return ok({ grants: ROWS[who] })
    if (u.pathname === '/api/v1/tenant/access/namespace') {
      if (!view) return { ok: false, status: 404, json: async () => ({ error: 'not found' }) }
      if (viewStatus) return { ok: false, status: viewStatus, json: async () => ({ error: 'boom' }) }
      return ok({ items: VIEW[who] ? [{ username: who, ...VIEW[who] }] : [], next: '' })
    }
    if (u.pathname === '/api/v1/cluster/namespaces/n-orders') return ok(SPACE)
    return ok({ namespaces: [], counts: {} })
  })
}
const open = async (by, username) => {
  who = username
  directory(by)
  await api.login(by, 'x', 'acme')
  const f = { onClose: vi.fn(), onDone: vi.fn() }
  render(<ThemeProvider theme={defaultTheme}><GrantDialog target={{ kind: 'grant', username, namespace: 'n-orders', label: 'orders' }} members={PEOPLE} log={vi.fn()} {...f} /></ThemeProvider>)
  await screen.findByText(/Now:/)
  return f
}
const notice = () => document.body.textContent
const radio = (name) => screen.getByRole('radio', { name })

beforeEach(() => { VIEW = structuredClone(VIEW0); ROWS = structuredClone(ROWS0); signOut(); clear(); saved = []; refuse = ''; view = true; viewStatus = 0 })
afterEach(cleanup)

describe('an administrator changes the grant of a seat that a team gives access to', () => {
  it('example 4: dee has write and no types of her own, so the decisions are already lost: nothing changes; with the type chosen she gains them', async () => {
    await open('alice', 'dee')
    expect(await screen.findByText('Dee Park is in the team reviewers, which gives access here.')).toBeTruthy()
    expect(notice()).toContain('Nothing changes for Dee Park now.')
    fireEvent.click(screen.getByRole('checkbox', { name: /Approve requests/i }))
    expect(notice()).toContain('Dee Park can then approve requests.')
  })

  it('a seat that has only the team grant loses the decisions when it saves write with no types', async () => {
    const f = await open('alice', 'ana')
    expect(await screen.findByText(/is in the teams readers and reviewers, which give access here/)).toBeTruthy()
    expect(notice()).toContain('Ana Silva can no longer approve requests.')
    expect(notice()).not.toContain('no longer write')
    expect(notice()).toMatch(/Read and write \(teams readers, reviewers\)/)
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
    expect(saved).toEqual([{ username: 'ana', namespace: 'n-orders', access: 'write' }])
  })

  it('cy has a direct read over the team: no change says no loss; raised to write is a gain, never a loss', async () => {
    await open('alice', 'cy')
    await screen.findByText(/is in the team reviewers/)
    expect(notice()).toContain('Nothing changes for Cy Young now.')
    expect(notice()).not.toContain('no longer')
    fireEvent.click(radio('Read and write'))
    expect(notice()).toContain('Cy Young can then write.')
    expect(notice()).not.toContain('no longer')
  })

  it('an administrator keeps write: Read loses the types only, never the write', async () => {
    await open('alice', 'adm')
    await screen.findByText(/is in the team reviewers/)
    fireEvent.click(radio('Read'))
    expect(notice()).toContain('Adm Two can no longer approve requests.')
    expect(notice()).not.toContain('no longer write')
  })

  it('says nothing for a seat in no team', async () => {
    await open('alice', 'fay')
    expect(notice()).not.toContain('which gives access here')
  })

  it('says nothing, and guesses nothing, when the directory has no access view', async () => {
    view = false
    await open('alice', 'ana')
    expect(notice()).not.toContain('A direct grant replaces')
    expect(notice()).toMatch(/Now: .*Read and write/)
  })

  it('a seat whose grant row has access none has no access, and the window says so', async () => {
    ROWS.fay = [row('fay', 'direct', 'none')]
    await open('alice', 'fay')
    expect(notice()).toMatch(/Now: No access given/)
  })
})

describe('an owner who is not an administrator', () => {
  it('sees no notice, and sees the refusal of the directory, which names the team', async () => {
    refuse = 'dee is in the team reviewers, which gives access here: only an administrator may change the direct grant'
    const f = await open('bob', 'dee')
    expect(notice()).not.toContain('A direct grant replaces')
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toContain(refuse))
    expect(f.onClose).not.toHaveBeenCalled()
  })
})

describe('the form starts from the grant of the seat, not from its teams', () => {
  it('the types of the team are not ticked for a seat that has none of its own', async () => {
    await open('alice', 'ana')
    expect(screen.getByRole('checkbox', { name: /Approve requests/i, checked: false })).toBeTruthy()
  })

  it('the types of its own grant are ticked, and the team notice follows them', async () => {
    ROWS.dee = [{ ...row('dee', 'direct', 'write', ['post.decision']), replaces_team: true }, row('dee', 'reviewers', 'write', ['post.decision'])]
    VIEW.dee = { effective: { access: 'write', kinds: ticket(['post.decision']) }, routes: [{ type: 'direct', access: 'write', kinds: ['post.decision'] }, { ...REVIEWERS, replaced: true }] }
    await open('alice', 'dee')
    expect(await screen.findByRole('checkbox', { name: /Approve requests/i, checked: true })).toBeTruthy()
    expect(notice()).toContain('Nothing changes for Dee Park now.')
  })
})

describe('the window reads the access view for the chosen seat only', () => {
  const viewCalls = () => global.fetch.mock.calls.map(([u]) => String(u)).filter((u) => u.includes('/api/v1/tenant/access/namespace'))

  it('an administrator: one call, filtered by the seat', async () => {
    await open('alice', 'ana')
    await waitFor(() => expect(viewCalls()).toHaveLength(1))
    expect(viewCalls()[0]).toContain('username=ana')
  })

  it('an owner who is not an administrator: no call, the notice is not shown to it', async () => {
    await open('bob', 'ana')
    await new Promise((r) => setTimeout(r, 50))
    expect(viewCalls()).toHaveLength(0)
  })

  it('an error says it could not check, and guesses nothing', async () => {
    viewStatus = 500
    await open('alice', 'ana')
    expect(await screen.findByText(/Could not check the teams of Ana Silva/)).toBeTruthy()
    expect(notice()).not.toMatch(/can no longer/)
  })
})
