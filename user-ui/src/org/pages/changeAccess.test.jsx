// The window "Change access": each choice, with a team and with none. What it
// says before the save, what it sends, what still asks, and what it does when the
// directory refuses. The confirmations themselves are in Grants.remove.test.jsx.
import { describe, it, expect, vi, afterEach, beforeEach } from 'vitest'
import { render, screen, cleanup, fireEvent, waitFor, within } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { AccessWords, ChangeAccess } from './changeAccess'
import { changeButton, choices, chosen, openChange, saveButton, saveChoice } from '../../test/changeAccess'

const T = (name, access = 'write', more = {}) => ({ type: 'team', team: name, access, replaced: false, ...more })
const D = (access) => ({ type: 'direct', access, replaced: false })
const item = (username, routes, access) => ({ username, routes, effective: { access } })
const PEOPLE = [{ id: 'm-coder', username: 'coder', kind: 'agent' }, { id: 'm-carol', username: 'carol', kind: 'person', display_name: 'Carol Diaz' }, { id: 'm-dee', username: 'dee', kind: 'person' }]
const META = { namespace: 'n-1', display_name: 'release-notes', owner_membership_id: 'm-zed' }
const byTeam = { membership_id: 'm-coder', username: 'coder', namespace: 'n-1', access: 'write', kinds: [], source: 'reviewers', teams: ['reviewers'], replaces: [] }
const own = (access, replaces = [], kinds = []) => ({ ...byTeam, access, kinds, source: 'direct', teams: [], replaces })

let view // the rows of the namespace view
let seat // the rows of the seat view
let grants
beforeEach(async () => {
  signOut(); clear(); grants = []
  view = [item('coder', [T('reviewers')], 'write'), item('carol', [T('reviewers')], 'write')]
  seat = [{ namespace: 'n-1', display_name: 'release-notes', routes: [T('reviewers')], effective: { access: 'write' } }]
  global.fetch = vi.fn(async (url) => {
    const u = new URL(url, 'http://x')
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname.endsWith('/access/namespace')) { const only = u.searchParams.get('username'); return view ? ok({ items: view.filter((i) => !only || i.username === only), next: '' }) : { ok: false, status: 500, json: async () => ({ error: 'down' }) } }
    if (u.pathname.endsWith('/access/seat')) return seat ? ok({ items: seat, next: '' }) : { ok: false, status: 500, json: async () => ({ error: 'down' }) }
    return ok({ grants })
  })
  await api.login('alice', 'x', 'acme')
})
afterEach(cleanup)

const show = (x, over = {}) => {
  const f = { ask: vi.fn(), save: vi.fn(async () => {}), onMore: vi.fn() }
  const pair = { x, who: 'coder', ns: 'release-notes', member: PEOPLE[0], meta: META, kept: [], ...over }
  const { container } = render(<ThemeProvider theme={defaultTheme}><AccessWords {...pair} /><ChangeAccess {...pair} manage owner={false} people={PEOPLE} self={false} canLeave={() => true} {...f} {...over} /></ThemeProvider>)
  return { ...f, el: container }
}
const after = (win) => waitFor(() => { const t = win.getByRole('status').textContent; expect(t).toContain('After you save:'); return t })
const here = { namespace: 'n-1', username: 'coder' }

describe('through a team', () => {
  it('opens on "Same as the team"; the save works only after a change, and stops again when the choice goes back', async () => {
    const { el } = show(byTeam)
    expect(el.textContent).toContain('can write · through the team “reviewers”')
    const win = await openChange(el)
    expect(win.getByText(/^Now: coder can write, through the team “reviewers”\./)).toBeTruthy()
    expect(chosen(win)).toBe('Same as the team')
    expect(win.getByText('The team “reviewers” gives read and write.')).toBeTruthy()
    expect(saveButton(win).disabled).toBe(true)
    fireEvent.click(win.getByRole('radio', { name: 'Read' }))
    await waitFor(() => expect(saveButton(win).disabled).toBe(false))
    fireEvent.click(win.getByRole('radio', { name: 'Same as the team' }))
    expect(saveButton(win).disabled).toBe(true)
    expect(win.queryByText('After you save:')).toBeNull()
  })

  it.each([
    ['Read', 'read', 'coder can read, but not write to, release-notes.'],
    ['Read and write', 'write', 'coder can read and write release-notes.'],
  ])('%s: says the result, saves it for this member only, and closes', async (name, access, words) => {
    const { el, save, ask } = show(byTeam)
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name }))
    expect(await after(win)).toBe(`After you save: ${words} Carol Diaz keeps the same access.`)
    fireEvent.click(saveButton(win))
    await waitFor(() => expect(save).toHaveBeenCalledWith({ ...here, access }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(ask).not.toHaveBeenCalled()
  })

  it('No access: says the result, then asks for a grant of none (it saves nothing by itself)', async () => {
    const { el, save, ask } = show(byTeam)
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'No access' }))
    expect(await after(win)).toBe('After you save: coder cannot open release-notes. Carol Diaz keeps the same access.')
    fireEvent.click(saveButton(win))
    expect(ask).toHaveBeenCalledWith({ kind: 'none', ...here })
    expect(save).not.toHaveBeenCalled()
  })

  it('says who each team change reaches, before the click', async () => {
    const { el, ask } = show(byTeam)
    const win = await openChange(el)
    expect(await win.findByText('Changes only coder. It loses 1 namespace: release-notes.')).toBeTruthy()
    expect(win.getByText('Changes everyone in the team. 2 members lose it: coder, Carol Diaz.')).toBeTruthy()
    fireEvent.click(win.getByRole('button', { name: 'Take coder out of the team reviewers' }))
    expect(ask).toHaveBeenCalledWith({ kind: 'seat', team: 'reviewers', username: 'coder' })
    fireEvent.click(within(await openChange(el).then(() => document.body)).getByRole('button', { name: 'Stop sharing release-notes with the team reviewers' }))
    expect(ask).toHaveBeenLastCalledWith({ kind: 'team-grant', team: 'reviewers', namespace: 'n-1' })
  })

  it('more than two others are a number, not names', async () => {
    view = [view[0], ...Array.from({ length: 14 }, (_, i) => item(`m${i}`, [T('reviewers')], 'write'))]
    seat = Array.from({ length: 12 }, (_, i) => ({ namespace: `n${i}`, display_name: `ns-${i}`, routes: [T('reviewers')], effective: { access: 'write' } }))
    const { el } = show(byTeam)
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'No access' }))
    expect(await after(win)).toContain('The other 14 members keep their access.')
    expect(win.getByText('Changes only coder. It loses 12 namespaces.')).toBeTruthy()
    expect(win.getByText('Changes everyone in the team. 15 members lose it.')).toBeTruthy()
  })

  it('a member who has the namespace another way loses nothing, and the words say so', async () => {
    view = [item('coder', [T('reviewers'), { type: 'admin', access: 'write', replaced: false }], 'write')]
    seat = [{ ...seat[0], routes: view[0].routes }]
    const { el } = show(byTeam)
    const win = await openChange(el)
    expect(await win.findByText('Changes only coder. No access is lost: another grant gives the same.')).toBeTruthy()
    expect(win.getByText('Changes everyone in the team. No member loses it: other grants give the same.')).toBeTruthy()
    fireEvent.click(win.getByRole('radio', { name: 'No access' }))
    expect(await after(win)).toBe('After you save: coder can read and write release-notes, through administrator rights.')
  })

  it('says which types of posts are lost with a grant of its own (RFC-0039: the window must say it)', async () => {
    view = [{ ...item('coder', [T('reviewers', 'write', { kinds: ['post.decision'] })], 'write'), effective: { access: 'write', kinds: ['post.decision'] } }]
    const { el } = show(byTeam, { meta: { ...META, allowed_kinds: { everyone: ['post.comment'], by_grant: ['post.decision'] } } })
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'Read and write' }))
    expect(await win.findByText(/^coder can no longer approve requests\.$/)).toBeTruthy()
    fireEvent.click(win.getByRole('radio', { name: 'Same as the team' }))
    expect(win.queryByText(/can no longer/)).toBeNull()
  })

  it('a view that cannot be read: it claims no result, and the team words claim less', async () => {
    view = null; seat = null
    const { el } = show(byTeam)
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'Read' }))
    expect(await after(win)).toBe('After you save: the console could not read what else gives access here. A grant for this agent replaces what a team gives, all of it.')
    expect(win.getByText('Changes only coder. It loses what only this team gives.')).toBeTruthy()
    expect(win.getByText('Changes everyone in the team.')).toBeTruthy()
  })
})

describe('a grant of its own over a team', () => {
  beforeEach(() => { view = [item('coder', [D('read'), T('reviewers', 'write', { replaced: true })], 'read'), item('carol', [T('reviewers')], 'write')] })

  it('Same as the team: says what the team gives, then asks to take the grant away', async () => {
    const { el, ask } = show(own('read', ['reviewers']))
    expect(el.textContent).toContain('can read · set for this agent, instead of the team “reviewers”')
    expect(screen.queryByRole('button', { name: /set for this/ })).toBeNull() // it explains itself: no link
    const win = await openChange(el)
    expect(chosen(win)).toBe('Read')
    fireEvent.click(win.getByRole('radio', { name: 'Same as the team' }))
    expect(await after(win)).toContain('coder can read and write release-notes, through the team “reviewers”.')
    fireEvent.click(saveButton(win))
    expect(ask).toHaveBeenCalledWith({ kind: 'revoke', ...here, access: 'read', back: true })
  })

  it('No access: a grant of none takes its place, so the team stays out', async () => {
    const { el, ask } = show(own('read', ['reviewers']))
    await saveChoice(await openChange(el), 'No access')
    expect(ask).toHaveBeenCalledWith({ kind: 'none', ...here })
  })

  it('no access that is set now: the view does not list the member, and the words come from the grants', async () => {
    view = [view[1]]
    grants = [{ username: 'coder', namespace: 'n-1', source: 'direct', access: 'none' }, { username: 'coder', namespace: 'n-1', source: 'reviewers', access: 'read' }]
    const { el } = show(own('none', ['reviewers']))
    expect(el.textContent).toContain('no access · set for this agent, instead of the team “reviewers”')
    const win = await openChange(el)
    expect(win.getByText(/^Now: coder has no access, set for this agent, instead of/)).toBeTruthy()
    expect(chosen(win)).toBe('No access')
    expect(await win.findByText('The team “reviewers” gives read.')).toBeTruthy()
    fireEvent.click(win.getByRole('radio', { name: 'Same as the team' }))
    expect(await after(win)).toContain('coder can read, but not write to, release-notes, through the team “reviewers”.')
  })
})

describe('a grant with no team', () => {
  beforeEach(() => { view = [item('coder', [D('write')], 'write')] })

  it('No access takes the grant away: it writes no grant of none', async () => {
    const { el, ask } = show(own('write'))
    const win = await openChange(el)
    expect(choices(win)).toEqual(['Read', 'Read and write', 'No access'])
    expect(win.queryByText(/The team/)).toBeNull()
    fireEvent.click(win.getByRole('radio', { name: 'No access' }))
    expect(await after(win)).toBe('After you save: coder cannot open release-notes.')
    fireEvent.click(saveButton(win))
    expect(ask).toHaveBeenCalledWith({ kind: 'revoke', ...here, access: 'write', back: false })
  })

  it('Read saves read, and says which types of posts end', async () => {
    const { el, save } = show(own('write', [], ['post.decision']), { meta: { ...META, allowed_kinds: { everyone: [], by_grant: ['post.decision'] } } })
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'Read' }))
    expect(await win.findByText('coder can no longer approve requests.')).toBeTruthy()
    await saveChoice(win, 'Read')
    await waitFor(() => expect(save).toHaveBeenCalledWith({ ...here, access: 'read' }))
  })

  it('no access that is set: "Nothing set" takes it away', async () => {
    view = []; grants = [{ username: 'coder', namespace: 'n-1', source: 'direct', access: 'none' }]
    const { el, ask } = show(own('none'))
    await saveChoice(await openChange(el), 'Nothing set')
    expect(ask).toHaveBeenCalledWith({ kind: 'revoke', ...here, access: 'none', back: false })
  })
})

describe('the window itself', () => {
  it('a refused save stays open with the reason, and can be tried again', async () => {
    const { el, save } = show(byTeam)
    save.mockRejectedValueOnce(new Error('the team reaches this pair'))
    const win = await openChange(el)
    await saveChoice(win, 'Read')
    expect((await win.findByRole('alert')).textContent).toContain('the team reaches this pair')
    expect(saveButton(win).disabled).toBe(false)
    fireEvent.click(saveButton(win))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(save).toHaveBeenCalledTimes(2)
  })

  it('no save before the window can say what it changes', async () => {
    const real = global.fetch
    let go
    const gate = new Promise((r) => { go = r })
    global.fetch = vi.fn(async (...a) => { await gate; return real(...a) })
    const { el } = show(byTeam)
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'Read' }))
    expect(win.getByText('Reading what this changes…')).toBeTruthy()
    expect(saveButton(win).disabled).toBe(true)
    go()
    await waitFor(() => expect(saveButton(win).disabled).toBe(false))
  })

  it('a person who may not change the team is not offered to take the member out', async () => {
    const { el } = show(byTeam, { canLeave: () => false })
    const win = await openChange(el)
    expect(win.queryByRole('button', { name: /^Take/ })).toBeNull()
    expect(win.getByRole('button', { name: /^Stop sharing/ })).toBeTruthy()
  })

  it('more namespaces than it reads: it gives no number that is too low', async () => {
    const real = global.fetch
    global.fetch = vi.fn(async (url, init) => (String(url).includes('/access/seat') ? { ok: true, status: 200, json: async () => ({ items: seat, next: 'more' }) } : real(url, init)))
    const { el } = show(byTeam)
    const win = await openChange(el)
    expect(await win.findByText('Changes only coder. It loses what only this team gives.')).toBeTruthy()
    expect(win.queryByText(/loses \d/)).toBeNull()
  })

  it('a second click during a save sends nothing', async () => {
    const { el, save } = show(byTeam)
    save.mockImplementation(() => new Promise(() => {}))
    const win = await openChange(el)
    await saveChoice(win, 'Read')
    fireEvent.click(win.getByRole('button', { name: 'Saving…' }))
    expect(save).toHaveBeenCalledTimes(1)
  })

  it.each([['Cancel', (win) => fireEvent.click(win.getByRole('button', { name: 'Cancel' }))], ['Escape', () => fireEvent.keyDown(document.activeElement, { key: 'Escape' })]])('%s closes it and changes nothing', async (_name, leave) => {
    const { el, save, ask } = show(byTeam)
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'No access' }))
    leave(win)
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(save).not.toHaveBeenCalled(); expect(ask).not.toHaveBeenCalled()
    expect(chosen(await openChange(el))).toBe('Same as the team') // it opens on today again
  })

  it('a person with no right to change sees who can, and no button', () => {
    const { el } = show(byTeam, { manage: false })
    expect(changeButton(el)).toBeNull()
    expect(el.textContent).toContain('An administrator changes this')
  })

  it('the reason of a team row is the link to every way that leads there', async () => {
    const { el } = show(byTeam)
    fireEvent.click(within(el).getByRole('button', { name: 'through the team “reviewers”' }))
    const why = within(await screen.findByRole('dialog', { name: 'Access · coder' }))
    expect((await why.findAllByText(/team reviewers: write/)).length).toBeGreaterThan(0)
  })

  it('a long name is short in the title, and complete one time in the window', async () => {
    const long = 'games-studio-' + 'x'.repeat(115)
    const { el } = show(byTeam, { ns: long })
    const win = await openChange(el)
    expect(screen.getByRole('dialog').textContent).toContain('Change access · coder in games-studio-xxxxxxxxxxx…xxxxxxxxxxxx')
    expect(win.getAllByText(new RegExp(long))).toHaveLength(1)
  })
})
