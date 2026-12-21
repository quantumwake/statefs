// The Teams page and the windows that change a team (RFC-0039 §6.3): who sees
// what, what each change calls, and the directory's own words when it
// refuses. A fake directory keeps the teams, as the real one will.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { revealed } from '../../test/directory'
import { clear } from '../../lib/cache'
import { TeamDialog, TeamSeatDialog, TeamGrantDialog } from '../dialogs/TeamDialogs'
import { TeamDetails } from '../inspect/team'
import Teams from './Teams'
import { accept } from '../../test/confirm'

const PEOPLE = [
  { id: 'm-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' },
  { id: 'm-bob', username: 'bob', kind: 'person', display_name: 'Bob Stone' },
  { id: 'm-carol', username: 'carol', kind: 'person', display_name: 'Carol Diaz' },
  { id: 'm-coder', username: 'coder', kind: 'agent', sponsor: 'alice' },
]
const RULES = { everyone: ['post.comment'], by_grant: ['post.decision'] }
const SPACE = { namespace: 'n-orders', display_name: 'orders', owner_membership_id: 'm-bob', scope: { kind: 'conversation', mode: 'shared', class: ['shared'] }, allowed_kinds: RULES }
const REVIEWERS = { name: 'reviewers', created_at: '2026-12-01T00:00:00Z', seat_count: 2, grant_count: 1, seats: ['carol', 'coder'], grants: [{ namespace: 'n-orders', access: 'write', kinds: ['post.decision'] }] }
const WRITERS = { name: 'writers', created_at: '2026-12-02T00:00:00Z', seat_count: 0, grant_count: 0, seats: [], grants: [] }

let teams, calls, refuse
function directory(who, manage = who === 'alice') {
  calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const body = init.body ? JSON.parse(init.body) : undefined
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: manage, caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/teams' && !init.method) return ok({ teams })
    if (u.pathname.startsWith('/api/v1/tenant/teams')) {
      calls.push([init.method, u.pathname + u.search, body])
      if (refuse) return { ok: false, status: 403, json: async () => ({ error: refuse }) }
      // The routes answer the stored name: trimmed, in NFC (create {team: {name}}, rename {name}).
      const stored = typeof body?.name === 'string' ? body.name.trim().normalize('NFC') : ''
      if (init.method === 'POST' && u.pathname === '/api/v1/tenant/teams') return ok({ team: { name: stored } })
      if (init.method === 'PATCH') return ok({ name: stored })
      return ok({})
    }
    if (u.pathname === '/api/v1/cluster/namespaces/n-orders') return ok(SPACE)
    if (u.pathname === '/api/v1/cluster/namespaces') return ok({ namespaces: [SPACE], page_cap: 1000, total: 1, counts: { all: 1, unclassified: 0, classes: [{ class: 'shared', count: 1 }] } })
    if (u.pathname === '/api/v1/tenant/grants') return ok({ grants: [] })
    return ok({})
  })
}
const wrap = (el) => <ThemeProvider theme={defaultTheme}>{el}</ThemeProvider>
const login = async (who, manage) => { directory(who, manage); await api.login(who, 'x', 'acme') }
const log = vi.fn()

beforeEach(() => { signOut(); clear(); log.mockClear(); teams = [REVIEWERS, WRITERS]; refuse = '' })
afterEach(cleanup)

describe('the Teams page', () => {
  const page = (extra = {}) => {
    const ctx = { teams, people: PEOPLE, select: vi.fn(), sel: null, openDialog: vi.fn(), showGraph: vi.fn(), log, ...extra }
    render(wrap(<Teams ctx={ctx} />))
    return ctx
  }

  it('an administrator sees each team with its seats and grants, opens one, and makes a new one', async () => {
    await login('alice')
    const ctx = page()
    const row = screen.getByText('reviewers').closest('li') || screen.getByText('reviewers').closest('div')
    expect(await screen.findByText('2 members: Carol Diaz, coder · 1 namespace: orders')).toBeTruthy()
    expect(row.parentElement.textContent).toContain('write ×1')
    fireEvent.click(screen.getByRole('button', { name: 'New team' }))
    expect(ctx.openDialog).toHaveBeenCalledWith('team', { team: '' })
  })

  it('a seat that is not an administrator reads its teams and cannot make one', async () => {
    await login('carol')
    page({ teams: [REVIEWERS] })
    expect(screen.getByText(/The teams that you are in/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'New team' })).toBeNull()
  })

  it('says so when there is no team, with the next step for an administrator only', async () => {
    await login('alice')
    page({ teams: [] })
    expect(screen.getByText('No teams yet')).toBeTruthy()
    cleanup(); signOut(); await login('carol')
    page({ teams: [] })
    expect(screen.getByText('You are in no team')).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'New team' })).toBeNull()
  })

  it('shows why the teams could not be read', async () => {
    await login('alice')
    page({ teams: undefined, teamsError: new Error('boom') })
    expect(screen.getByText('Teams could not be read')).toBeTruthy()
    expect(screen.getByText('boom')).toBeTruthy()
  })
})

describe('the window for a team', () => {
  const open = (target) => {
    const f = { onClose: vi.fn(), onDone: vi.fn() }
    render(wrap(<TeamDialog target={target} log={log} {...f} />))
    return f
  }

  it('makes a team', async () => {
    await login('alice')
    const f = open({ team: '' })
    fireEvent.change(screen.getByPlaceholderText('reviewers'), { target: { value: ' ops ' } })
    fireEvent.click(screen.getByRole('button', { name: 'Make the team' }))
    await waitFor(() => expect(f.onDone).toHaveBeenCalledWith('ops'))
    expect(calls).toEqual([['POST', '/api/v1/tenant/teams', { name: 'ops' }]])
    expect(f.onClose).toHaveBeenCalled()
  })

  it('renames a team, and does nothing when the name is the same', async () => {
    await login('alice')
    const f = open({ team: 'reviewers' })
    fireEvent.click(screen.getByRole('button', { name: 'Rename' }))
    expect(calls).toEqual([])
    expect(f.onClose).toHaveBeenCalled()
    fireEvent.change(screen.getByPlaceholderText('reviewers'), { target: { value: 'checkers' } })
    fireEvent.click(screen.getByRole('button', { name: 'Rename' }))
    await waitFor(() => expect(f.onDone).toHaveBeenCalledWith('checkers'))
    expect(calls).toEqual([['PATCH', '/api/v1/tenant/teams/reviewers', { name: 'checkers' }]])
  })

  it('opens what the directory stored, not what was typed: an NFD name is stored in NFC', async () => {
    await login('alice')
    const NFD = 'Cafe\u0301'
    const f = open({ team: '' })
    fireEvent.change(screen.getByPlaceholderText('reviewers'), { target: { value: `  ${NFD}  ` } })
    fireEvent.click(screen.getByRole('button', { name: 'Make the team' }))
    await waitFor(() => expect(f.onDone).toHaveBeenCalledWith('Caf\u00e9'))
    expect(log).toHaveBeenCalledWith('team Caf\u00e9 made')
  })

  it('a rename opens the stored name too: spaces and NFD', async () => {
    await login('alice')
    const f = open({ team: 'reviewers' })
    fireEvent.change(screen.getByPlaceholderText('reviewers'), { target: { value: ' Cafe\u0301 ' } })
    fireEvent.click(screen.getByRole('button', { name: 'Rename' }))
    await waitFor(() => expect(f.onDone).toHaveBeenCalledWith('Caf\u00e9'))
    expect(log).toHaveBeenCalledWith('team reviewers is now Caf\u00e9')
  })

  it('asks for a name, and shows the words of the directory when it refuses', async () => {
    await login('alice')
    const f = open({ team: '' })
    fireEvent.click(screen.getByRole('button', { name: 'Make the team' }))
    expect(screen.getByRole('alert').textContent).toBe('Give the team a name.')
    expect(calls).toEqual([])
    refuse = 'team name already exists'
    fireEvent.change(screen.getByPlaceholderText('reviewers'), { target: { value: 'ops' } })
    fireEvent.click(screen.getByRole('button', { name: 'Make the team' }))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('team name already exists'))
    expect(f.onClose).not.toHaveBeenCalled()
  })
})

describe('the window that adds seats', () => {
  it('lists the seats that are not in the team and not the seat itself, and adds each one', async () => {
    await login('alice')
    const f = { onClose: vi.fn(), onDone: vi.fn() }
    render(wrap(<TeamSeatDialog target={{ team: 'reviewers' }} team={REVIEWERS} people={PEOPLE} log={log} {...f} />))
    expect(screen.queryByText('Alice Moreau')).toBeNull() // the signed-in seat
    expect(screen.queryByText('Carol Diaz')).toBeNull() // already in
    fireEvent.click(screen.getByRole('checkbox', { name: /^Bob Stone/ }))
    fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
    expect(calls).toEqual([['PUT', '/api/v1/tenant/teams/reviewers/members/bob', undefined]])
  })

  it('keeps the window and says why when the directory refuses', async () => {
    await login('alice')
    refuse = 'a seat cannot change its own membership'
    const f = { onClose: vi.fn(), onDone: vi.fn() }
    render(wrap(<TeamSeatDialog target={{ team: 'writers' }} team={WRITERS} people={PEOPLE} log={log} {...f} />))
    fireEvent.click(screen.getByRole('checkbox', { name: /^Bob Stone/ }))
    fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toContain('Bob Stone: a seat cannot change its own membership'))
    expect(f.onClose).not.toHaveBeenCalled()
  })
})

describe('the window that sets a team grant', () => {
  const open = (target, team = REVIEWERS) => {
    const f = { onClose: vi.fn(), onDone: vi.fn() }
    render(wrap(<TeamGrantDialog target={target} team={team} log={log} {...f} />))
    return f
  }

  it('starts from what the team has, and sends the types only when they changed', async () => {
    await login('alice')
    const f = open({ team: 'reviewers', namespace: 'n-orders', label: 'orders' })
    expect(await screen.findByRole('checkbox', { name: /Approve requests/i, checked: true })).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
    expect(calls).toEqual([['PUT', '/api/v1/tenant/teams/reviewers/grants', { namespace: 'n-orders', access: 'write' }]])
  })

  it('sends the types that an administrator chose, and none for read', async () => {
    await login('alice')
    const f = open({ team: 'writers', namespace: 'n-orders', label: 'orders' }, WRITERS)
    fireEvent.click(await screen.findByRole('radio', { name: 'Read and write' }))
    fireEvent.click(await screen.findByRole('checkbox', { name: /Approve requests/i }))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
    expect(calls[0][2]).toEqual({ namespace: 'n-orders', access: 'write', kinds: ['post.decision'] })
    cleanup(); calls.length = 0
    const g = open({ team: 'writers', namespace: 'n-orders', label: 'orders' }, WRITERS)
    await screen.findByRole('radio', { name: 'Read' })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(g.onClose).toHaveBeenCalled())
    expect(calls[0][2]).toEqual({ namespace: 'n-orders', access: 'read' })
  })

  it('shows the words of the directory when it refuses, and keeps the window', async () => {
    await login('alice')
    refuse = 'only an administrator with manage can do this'
    const f = open({ team: 'writers', namespace: 'n-orders', label: 'orders' }, WRITERS)
    await screen.findByRole('radio', { name: 'Read' })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe(refuse))
    expect(f.onClose).not.toHaveBeenCalled()
  })

  it('an owner who is not an administrator is not offered the more types of posts', async () => {
    await login('bob', false)
    open({ team: 'writers', namespace: 'n-orders', label: 'orders' }, WRITERS)
    fireEvent.click(await screen.findByRole('radio', { name: 'Read and write' }))
    expect(await screen.findByText('Only an administrator can allow more types of posts.')).toBeTruthy()
    expect(screen.queryByRole('checkbox', { name: /Approve requests/i })).toBeNull()
  })

  it('starts at the namespace when there is none', async () => {
    await login('alice')
    open({ team: 'writers' }, WRITERS)
    expect(await screen.findByText(/Choose the namespace/)).toBeTruthy()
    fireEvent.click(await screen.findByRole('button', { name: /^orders/ }))
    expect(await screen.findByText('What can the members of writers do?')).toBeTruthy()
  })
})

describe('the details of a team', () => {
  const view = (team, who = 'alice', manage) => {
    const f = { onSelect: vi.fn(), onClear: vi.fn(), onDialog: vi.fn() }
    return login(who, manage).then(() => {
      render(wrap(<TeamDetails team={team} people={PEOPLE} log={log} {...f} />))
      return f
    })
  }

  it('an administrator changes the team through the windows', async () => {
    const f = await view(REVIEWERS)
    fireEvent.click(screen.getByRole('button', { name: 'Rename' }))
    expect(f.onDialog).toHaveBeenLastCalledWith('team', { team: 'reviewers' })
    fireEvent.click(screen.getByRole('button', { name: 'Add members' }))
    expect(f.onDialog).toHaveBeenLastCalledWith('teamSeat', { team: 'reviewers' })
    fireEvent.click(screen.getByRole('button', { name: 'Give access' }))
    expect(f.onDialog).toHaveBeenLastCalledWith('teamGrant', { team: 'reviewers' })
    await waitFor(() => expect(screen.getByText('Carol Diaz')).toBeTruthy())
    fireEvent.click(screen.getByText('Carol Diaz'))
    expect(f.onSelect).toHaveBeenCalledWith({ type: 'member', id: 'm-carol' })
  })

  it('takes a seat out and deletes the team, each after a question that says the action', async () => {
    const f = await view(REVIEWERS)
    const out = screen.getByRole('button', { name: 'Take Carol Diaz out of the team reviewers' })
    expect(out.textContent).toBe('Take out…')
    fireEvent.click(out)
    expect(screen.getByRole('dialog', { name: 'Take Carol Diaz out of the team reviewers' })).toBeTruthy()
    expect(screen.getByText(/^Take Carol Diaz out of the team reviewers\?/)).toBeTruthy()
    accept('Take out of the team')
    await waitFor(() => expect(calls).toContainEqual(['DELETE', '/api/v1/tenant/teams/reviewers/members/carol', undefined]))
    fireEvent.click(screen.getByRole('button', { name: 'Delete the team' }))
    accept('Delete the team')
    await waitFor(() => expect(f.onClear).toHaveBeenCalled())
    expect(calls).toContainEqual(['DELETE', '/api/v1/tenant/teams/reviewers', undefined])
  })

  it('after Delete team, the address leaves the team, so a new team of that name opens', async () => {
    window.history.replaceState(null, '', '/o/acme/teams/reviewers')
    await login('alice')
    const ctx = { teams, people: PEOPLE, select: vi.fn(), openDialog: vi.fn(), showGraph: vi.fn(), log, routeTeam: 'reviewers' }
    render(wrap(<Teams ctx={ctx} />))
    fireEvent.click(await screen.findByRole('button', { name: 'Delete the team' })) // the link opened its row
    accept()
    await waitFor(() => expect(calls).toContainEqual(['DELETE', '/api/v1/tenant/teams/reviewers', undefined]))
    await waitFor(() => expect(window.location.pathname).toBe('/o/acme/teams'))
  })

  it('a team that no link named keeps the address when it is deleted', async () => {
    window.history.replaceState(null, '', '/o/acme/teams/writers')
    await login('alice')
    render(wrap(<Teams ctx={{ teams, people: PEOPLE, select: vi.fn(), openDialog: vi.fn(), showGraph: vi.fn(), log, routeTeam: 'writers' }} />))
    fireEvent.click(screen.getByRole('button', { name: /^reviewers/ }))
    fireEvent.click((await screen.findAllByRole('button', { name: 'Delete the team' }))[0]) // reviewers is first
    accept()
    await waitFor(() => expect(calls).toContainEqual(['DELETE', '/api/v1/tenant/teams/reviewers', undefined]))
    expect(window.location.pathname).toBe('/o/acme/teams/writers')
  })

  it('after a seat is taken out, keyboard focus is on the row of the team, not the page', async () => {
    await login('alice')
    render(wrap(<Teams ctx={{ teams, people: PEOPLE, select: vi.fn(), openDialog: vi.fn(), showGraph: vi.fn(), log, routeTeam: 'reviewers' }} />))
    fireEvent.click(await screen.findByRole('button', { name: /^Take Carol Diaz out/ }))
    accept()
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('button', { name: /^reviewers/ })))
  })

  it('a refused removal does not move focus', async () => {
    await login('alice')
    render(wrap(<Teams ctx={{ teams, people: PEOPLE, select: vi.fn(), openDialog: vi.fn(), showGraph: vi.fn(), log, routeTeam: 'reviewers' }} />))
    refuse = 'only an administrator with manage can do this'
    fireEvent.click(await screen.findByRole('button', { name: /^Take Carol Diaz out/ }))
    accept()
    await waitFor(() => expect(log).toHaveBeenCalledWith(expect.stringContaining('failed')))
    expect(document.activeElement).not.toBe(screen.getByRole('button', { name: /^reviewers/ }))
  })

  it('after Delete team, focus goes to the New team button of the page', async () => {
    await login('alice')
    const f = { onSelect: vi.fn(), onClear: vi.fn(), onDialog: vi.fn() }
    render(wrap(<><button type="button">New team</button><TeamDetails team={REVIEWERS} people={PEOPLE} log={log} {...f} /></>))
    fireEvent.click(screen.getByRole('button', { name: 'Delete the team' }))
    accept()
    await waitFor(() => expect(f.onClear).toHaveBeenCalled())
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('button', { name: 'New team' })))
  })

  it('a seat that is not an administrator only reads the team', async () => {
    await view(REVIEWERS, 'carol', false)
    expect(screen.getByText('Carol Diaz')).toBeTruthy()
    for (const name of ['Rename', 'Delete the team', 'Add seats', 'Give access']) expect(screen.queryByRole('button', { name })).toBeNull()
    expect(screen.queryByRole('button', { name: /^(Take|Change access)/ })).toBeNull()
  })

  it('logs the refusal and keeps the team when the directory refuses a removal', async () => {
    const f = await view(REVIEWERS)
    refuse = 'only an administrator with manage can do this'
    fireEvent.click(screen.getByRole('button', { name: /^Take Carol/ }))
    accept()
    await waitFor(() => expect(log).toHaveBeenCalledWith(expect.stringContaining('failed: only an administrator with manage can do this')))
    expect(f.onClear).not.toHaveBeenCalled()
  })
})

describe('a team opens under its row', () => {
  const page = async (extra = {}) => {
    await login('alice')
    const ctx = { teams, people: PEOPLE, select: vi.fn(), openDialog: vi.fn(), showGraph: vi.fn(), log, ...extra }
    render(wrap(<Teams ctx={ctx} />))
    return ctx
  }
  const row = (name) => screen.getByRole('button', { name: new RegExp(`^${name}`) })

  it('a click opens the details, a second click closes them; aria-expanded says which', async () => {
    await page()
    expect(row('reviewers').getAttribute('aria-expanded')).toBe('false')
    expect(screen.queryByRole('button', { name: 'Show in graph' })).toBeNull()
    fireEvent.click(row('reviewers'))
    expect(row('reviewers').getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByRole('button', { name: 'Show in graph' })).toBeTruthy()
    expect(screen.getByText(/^2 members · 1 namespace · made /)).toBeTruthy()
    fireEvent.click(row('reviewers'))
    expect(row('reviewers').getAttribute('aria-expanded')).toBe('false')
    expect(screen.queryByRole('button', { name: 'Show in graph' })).toBeNull()
  })

  it('more than one team is open at once, and a click on one leaves the other', async () => {
    await page()
    fireEvent.click(row('reviewers'))
    fireEvent.click(row('writers'))
    expect(row('reviewers').getAttribute('aria-expanded')).toBe('true')
    expect(row('writers').getAttribute('aria-expanded')).toBe('true')
    expect(screen.getAllByRole('button', { name: 'Show in graph' })).toHaveLength(2)
    fireEvent.click(row('writers'))
    expect(row('reviewers').getAttribute('aria-expanded')).toBe('true')
    expect(screen.getAllByRole('button', { name: 'Show in graph' })).toHaveLength(1)
  })

  it('a link to a team opens it, and a later link opens another and keeps the first', async () => {
    await login('alice')
    const ctx = { teams, people: PEOPLE, select: vi.fn(), openDialog: vi.fn(), showGraph: vi.fn(), log }
    const { rerender } = render(wrap(<Teams ctx={{ ...ctx, routeTeam: 'writers' }} />))
    expect(row('writers').getAttribute('aria-expanded')).toBe('true')
    expect(row('reviewers').getAttribute('aria-expanded')).toBe('false')
    rerender(wrap(<Teams ctx={{ ...ctx, routeTeam: 'reviewers' }} />))
    expect(row('reviewers').getAttribute('aria-expanded')).toBe('true')
    expect(row('writers').getAttribute('aria-expanded')).toBe('true')
  })

  it('the actions work from an open row', async () => {
    const ctx = await page()
    fireEvent.click(row('reviewers'))
    fireEvent.click(await screen.findByRole('button', { name: 'Add members' }))
    expect(ctx.openDialog).toHaveBeenLastCalledWith('teamSeat', { team: 'reviewers' })
    fireEvent.click(screen.getByRole('button', { name: 'Give access' }))
    expect(ctx.openDialog).toHaveBeenLastCalledWith('teamGrant', { team: 'reviewers' })
    fireEvent.click(screen.getByRole('button', { name: 'Rename' }))
    expect(ctx.openDialog).toHaveBeenLastCalledWith('team', { team: 'reviewers' })
    fireEvent.click(screen.getByRole('button', { name: 'Show in graph' }))
    expect(ctx.showGraph).toHaveBeenCalledWith('reviewers')
    fireEvent.click(screen.getByRole('button', { name: 'Delete the team' }))
    accept()
    await waitFor(() => expect(calls).toContainEqual(['DELETE', '/api/v1/tenant/teams/reviewers', undefined]))
  })

  it('a button inside the open row does not close it', async () => {
    await page()
    fireEvent.click(row('reviewers'))
    fireEvent.click(await screen.findByRole('button', { name: 'Show in graph' }))
    expect(row('reviewers').getAttribute('aria-expanded')).toBe('true')
  })

  it('a seat and a namespace of the open row open the member and the namespace', async () => {
    const ctx = await page()
    fireEvent.click(row('reviewers'))
    fireEvent.click((await screen.findByText('Carol Diaz')).closest('button'))
    expect(ctx.select).toHaveBeenLastCalledWith({ type: 'member', id: 'm-carol' })
    fireEvent.click((await screen.findByText('orders')).closest('button'))
    expect(ctx.select).toHaveBeenLastCalledWith({ type: 'namespace', id: 'n-orders' })
  })
})

describe('the open team: its facts, seats and namespaces as rows', () => {
  const view = async (who = 'alice', manage) => {
    await login(who, manage)
    const f = { onSelect: vi.fn(), onClear: vi.fn(), onDialog: vi.fn(), onShowGraph: vi.fn() }
    render(wrap(<TeamDetails team={REVIEWERS} people={PEOPLE} log={log} {...f} />))
    return f
  }

  it('has one line of facts, the name of the team only in its row, and a link to the graph', async () => {
    const f = await view()
    expect(screen.getByText(/^2 members · 1 namespace · made /)).toBeTruthy()
    expect(screen.queryByRole('heading', { name: 'reviewers' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Show namespaces' })).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Show in graph' }))
    expect(f.onShowGraph).toHaveBeenCalledWith('reviewers')
  })

  it('a seat that is not an administrator has the graph, and no change', async () => {
    await view('carol', false)
    expect(screen.getByRole('button', { name: 'Show in graph' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Rename' })).toBeNull()
  })

  it('each seat is a row with its kind; a click opens the member', async () => {
    const f = await view()
    const row = (await screen.findByText('Carol Diaz')).closest('button')
    expect(row.textContent).toContain('Person')
    expect(screen.getByText('coder').closest('button').textContent).toContain('Agent')
    fireEvent.click(row)
    expect(f.onSelect).toHaveBeenCalledWith({ type: 'member', id: 'm-carol' })
  })

  it('each grant is a namespace row with a coloured access tag and the types under it; a click opens the namespace', async () => {
    const f = await view()
    const row = (await screen.findByText('orders')).closest('button')
    expect(row.textContent).toContain('Write')
    expect(row.textContent).toContain('Approve requests')
    fireEvent.click(row)
    expect(f.onSelect).toHaveBeenCalledWith({ type: 'namespace', id: 'n-orders' })
  })
})

it('a seat that ended is in the list of its team, and no number counts it', async () => {
  await login('alice')
  const people = PEOPLE.map((p) => (p.username === 'coder' ? { ...p, retired_at: '2026-12-01T00:00:00Z' } : p))
  render(wrap(<TeamDetails team={REVIEWERS} people={people} onSelect={vi.fn()} onClear={vi.fn()} onDialog={vi.fn()} log={log} />))
  expect(screen.getByText('coder').closest('button').textContent).toContain('the seat ended')
  expect(screen.getByText(/^1 member · 1 namespace/)).toBeTruthy()
  fireEvent.click(screen.getByRole('button', { name: 'Delete the team' }))
  expect(await screen.findByText(/^Delete reviewers\? Its member stays in the organization\./)).toBeTruthy()
  cleanup()
  render(wrap(<Teams ctx={{ teams: [REVIEWERS], people, select: vi.fn(), openDialog: vi.fn() }} />))
  expect(await screen.findByText('1 member: Carol Diaz · 1 namespace: orders')).toBeTruthy()
})

describe('what the directory may leave out, and what a refusal leaves alone', () => {
  it('a team with no seats or grants fields is read as empty, not as a crash', async () => {
    await login('alice')
    const f = { onSelect: vi.fn(), onClear: vi.fn(), onDialog: vi.fn() }
    render(wrap(<TeamDetails team={{ name: 'bare' }} people={PEOPLE} log={log} {...f} />))
    expect(screen.getByText('No members yet')).toBeTruthy()
    expect(screen.getByText('No access yet')).toBeTruthy()
    cleanup()
    render(wrap(<Teams ctx={{ teams: [{ name: 'bare' }], select: vi.fn(), openDialog: vi.fn() }} />))
    expect(screen.getByText('No members · No namespaces')).toBeTruthy()
    expect(screen.getByText('No grants')).toBeTruthy()
  })

  it('a refused delete keeps the team open: onClear only after the directory accepts', async () => {
    await login('alice')
    refuse = 'only an administrator with manage can do this'
    const f = { onSelect: vi.fn(), onClear: vi.fn(), onDialog: vi.fn() }
    render(wrap(<TeamDetails team={REVIEWERS} people={PEOPLE} log={log} {...f} />))
    fireEvent.click(screen.getByRole('button', { name: 'Delete the team' }))
    accept()
    await waitFor(() => expect(log).toHaveBeenCalledWith(expect.stringContaining('failed')))
    expect(f.onClear).not.toHaveBeenCalled()
  })

  it('an administrator is not offered to remove its own seat from a team', async () => {
    await login('carol', true)
    const f = { onSelect: vi.fn(), onClear: vi.fn(), onDialog: vi.fn() }
    render(wrap(<TeamDetails team={REVIEWERS} people={PEOPLE} log={log} {...f} />))
    expect(screen.getAllByRole('button', { name: /^Take/ }).map((b) => b.getAttribute('aria-label'))).toEqual(['Take coder out of the team reviewers'])
  })
})

describe('the more types of a team grant need an administrator with manage', () => {
  it('an administrator without the manage capability is not offered them, and sends none', async () => {
    directory('alice', true)
    const base = global.fetch.getMockImplementation()
    global.fetch = vi.fn(async (url, init) => {
      const r = await base(url, init)
      if (!String(url).includes('/auth/token')) return r
      const out = await r.json()
      return { ok: true, status: 200, json: async () => ({ ...out, claims: { ...out.claims, caps: ['read', 'write'] } }) }
    })
    await api.login('alice', 'x', 'acme')
    const f = { onClose: vi.fn(), onDone: vi.fn() }
    render(wrap(<TeamGrantDialog target={{ team: 'writers', namespace: 'n-orders', label: 'orders' }} team={WRITERS} log={log} {...f} />))
    fireEvent.click(await screen.findByRole('radio', { name: 'Read and write' }))
    expect(await screen.findByText('Only an administrator can allow more types of posts.')).toBeTruthy()
    expect(screen.queryByRole('checkbox', { name: /Approve requests/i })).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
    expect(calls[0][2]).toEqual({ namespace: 'n-orders', access: 'write' })
  })
})

describe('a link brings its team into view', () => {
  it('scrolls the linked team row, once the list has it', async () => {
    const seen = await revealed(async (seen) => {
      await login('alice')
      render(wrap(<Teams ctx={{ teams, people: PEOPLE, select: vi.fn(), openDialog: vi.fn(), showGraph: vi.fn(), log, routeTeam: 'writers' }} />))
      await waitFor(() => expect(seen).toContain('team-writers'))
    })
    expect(seen).toContain('team-writers')
  })
})

describe('stop sharing a namespace with the team, in the window "Change access"', () => {
  const open = async (team = REVIEWERS, target = { team: 'reviewers', namespace: 'n-orders', label: 'orders' }) => {
    await login('alice')
    const f = { onClose: vi.fn(), onDone: vi.fn() }
    render(wrap(<TeamGrantDialog target={target} team={team} log={log} {...f} />))
    return f
  }

  it('the row of the namespace has one button with words, and it opens the window', async () => {
    await login('alice')
    const f = { onSelect: vi.fn(), onDialog: vi.fn() }
    render(wrap(<TeamDetails team={REVIEWERS} people={PEOPLE} log={log} {...f} />))
    const b = await screen.findByRole('button', { name: 'Change access: reviewers in orders' })
    expect(b.textContent).toBe('Change access')
    fireEvent.click(b)
    expect(f.onDialog).toHaveBeenCalledWith('teamGrant', { team: 'reviewers', namespace: 'n-orders', label: 'orders' })
  })

  it('asks first, then removes the grant of the team and closes', async () => {
    const f = await open()
    expect(await screen.findByRole('dialog', { name: 'Change access · reviewers in orders' })).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Stop sharing orders with the team reviewers' }))
    expect(screen.getByRole('dialog', { name: 'Stop sharing orders with the team reviewers' })).toBeTruthy()
    expect(calls).toEqual([])
    accept('Stop sharing')
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
    expect(calls).toEqual([['DELETE', '/api/v1/tenant/teams/reviewers/grants?namespace=n-orders', undefined]])
    expect(f.onDone).toHaveBeenCalled()
  })

  it('after it, keyboard focus is on the row of the team', async () => {
    await login('alice')
    render(wrap(<>
      <Teams ctx={{ teams, people: PEOPLE, select: vi.fn(), openDialog: vi.fn(), showGraph: vi.fn(), log, routeTeam: '' }} />
      <TeamGrantDialog target={{ team: 'reviewers', namespace: 'n-orders', label: 'orders' }} team={REVIEWERS} log={log} onClose={vi.fn()} onDone={vi.fn()} />
    </>))
    fireEvent.click(await screen.findByRole('button', { name: /^Stop sharing/ }))
    const seen = vi.spyOn(HTMLElement.prototype, 'focus')
    accept()
    // The window is still drawn here (the shell closes it), so ask where focus was sent.
    await waitFor(() => expect(seen.mock.contexts.some((el) => el.closest?.('[id^="team-"]') && el.hasAttribute('aria-expanded'))).toBe(true))
    seen.mockRestore()
  })

  it('Cancel goes back to the window and changes nothing', async () => {
    const f = await open()
    fireEvent.click(await screen.findByRole('button', { name: /^Stop sharing/ }))
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(await screen.findByRole('dialog', { name: 'Change access · reviewers in orders' })).toBeTruthy()
    expect(calls).toEqual([]); expect(f.onClose).not.toHaveBeenCalled()
  })

  it('a team with many namespaces has a search field, and a phone line that says the access', async () => {
    await login('alice')
    const many = { ...REVIEWERS, seats: ['carol'], grants: Array.from({ length: 30 }, (_, i) => ({ namespace: `n-${i}`, access: 'read', kinds: i === 7 ? ['post.decision'] : [] })) }
    render(wrap(<TeamDetails team={many} people={PEOPLE} log={log} onSelect={vi.fn()} onDialog={vi.fn()} />))
    expect(screen.queryByRole('textbox', { name: 'Search: Members' })).toBeNull()
    fireEvent.change(screen.getByRole('textbox', { name: 'Search: Namespaces' }), { target: { value: 'n-7' } })
    expect(screen.getAllByRole('button', { name: /^Change access/ })).toHaveLength(1)
    expect(screen.getByText('Read · 1 more type of posts')).toBeTruthy()
  })

  it('a refusal stays in the window with its reason', async () => {
    const f = await open()
    refuse = 'only an administrator with manage can do this'
    fireEvent.click(await screen.findByRole('button', { name: /^Stop sharing/ }))
    accept()
    expect(await screen.findByText(/only an administrator with manage can do this/)).toBeTruthy()
    expect(f.onClose).not.toHaveBeenCalled()
  })

  it('a namespace that the team does not have yet has nothing to stop', async () => {
    await open(WRITERS, { team: 'writers', namespace: 'n-orders', label: 'orders' })
    expect(await screen.findByRole('dialog', { name: 'Give access to writers' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: /^Stop sharing/ })).toBeNull()
  })
})
