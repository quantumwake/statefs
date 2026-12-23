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
const here = { namespace: 'n-1', username: 'coder', rules: null } // rules: the limits of the namespace, for the words of the question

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
    expect(ask).toHaveBeenLastCalledWith({ kind: 'team-grant', team: 'reviewers', namespace: 'n-1', rules: null })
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
    expect(await win.findByText('Changes only coder. No access is lost.')).toBeTruthy()
    expect(win.getByText('Changes everyone in the team. No member loses access.')).toBeTruthy()
    fireEvent.click(win.getByRole('radio', { name: 'No access' }))
    expect(await after(win)).toBe('After you save: coder can read and write release-notes, through administrator rights.')
  })

  it('says which types of posts are lost with a grant of its own (RFC-0039: the window must say it)', async () => {
    view = [{ ...item('coder', [T('reviewers', 'write', { kinds: ['post.decision'] })], 'write'), effective: { access: 'write', kinds: ['post.decision'] } }]
    const { el } = show(byTeam, { meta: { ...META, allowed_kinds: { everyone: ['post.comment'], by_grant: ['post.decision'] } } })
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'Read and write' }))
    expect(await win.findByText(/^coder can no longer approve requests\.$/)).toBeTruthy()
    expect(screen.getByRole('dialog').textContent).toContain('To keep this, open “Types of posts and limits”')
    fireEvent.click(win.getByRole('radio', { name: 'Same as the team' }))
    expect(win.queryByText(/can no longer/)).toBeNull()
  })

  it('a view that cannot be read: it claims no result, and the team words claim less', async () => {
    view = null; seat = null
    const { el } = show(byTeam)
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'Read' }))
    expect(await after(win)).toBe('After you save: the console could not read what else gives access here. What you set for this agent replaces what a team gives, all of it, also its types of posts.')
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
    const rules = { everyone: [], by_grant: ['post.decision'] }
    view = [{ ...item('coder', [{ ...D('write'), kinds: ['post.decision'] }], 'write'), effective: { access: 'write', kinds: ['post.decision'] } }]
    const { el, save } = show(own('write', [], ['post.decision']), { meta: { ...META, allowed_kinds: rules } })
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'Read' }))
    expect(await win.findByText('coder can no longer approve requests.')).toBeTruthy()
    const words = screen.getByRole('dialog').textContent
    expect(words).toContain('Types of posts go with write access. With read, coder adds no posts here.')
    expect(words).not.toContain('To keep this') // a read grant has no types
    await saveChoice(win, 'Read')
    await waitFor(() => expect(save).toHaveBeenCalledWith({ ...here, rules, access: 'read' }))
  })

  it('Read for an administrator, who still writes: it does not say that they add no posts', async () => {
    const kinds = ['post.decision']
    view = [{ ...item('coder', [{ ...D('write'), kinds }, { type: 'admin', access: 'write' }], 'write'), effective: { access: 'write', kinds } }]
    const { el } = show(own('write', [], kinds), { meta: { ...META, allowed_kinds: { everyone: [], by_grant: kinds } } })
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'Read' }))
    expect(await win.findByText('coder can no longer approve requests.')).toBeTruthy()
    expect(screen.getByRole('dialog').textContent).not.toContain('adds no posts')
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

const RULES = { everyone: ['post.comment'], by_grant: ['post.decision', 'post.instruct'] }
const kindly = (username, routes, kinds) => ({ username, routes, effective: { access: 'write', kinds: ['post.comment', ...kinds] } })

describe('a member in two teams', () => {
  const inBoth = { ...byTeam, source: 'reviewers, writers', teams: ['reviewers', 'writers'] }
  beforeEach(() => { view = [item('coder', [T('reviewers'), T('writers', 'read')], 'write'), item('carol', [T('writers', 'read')], 'read')] })

  it.each(['reviewers', 'writers'])('each button acts on its own team: %s', async (team) => {
    const { el, ask } = show(inBoth)
    fireEvent.click((await openChange(el)).getByRole('button', { name: `Take coder out of the team ${team}` }))
    expect(ask).toHaveBeenLastCalledWith({ kind: 'seat', team, username: 'coder' })
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    fireEvent.click((await openChange(el)).getByRole('button', { name: `Stop sharing release-notes with the team ${team}` }))
    expect(ask).toHaveBeenLastCalledWith({ kind: 'team-grant', team, namespace: 'n-1', rules: null })
  })

  it('says what each team gives and takes: write to read is a loss, and the names are right', async () => {
    seat = [{ ...seat[0], routes: view[0].routes }]
    const win = await openChange(show(inBoth).el)
    const part = (t) => within(win.getByRole('region', { name: `The team “${t}”` }))
    expect(await part('reviewers').findByText('Changes everyone in the team. 1 member can then only read: coder.')).toBeTruthy()
    expect(part('reviewers').getByText('Changes only coder. It loses the right to write in 1 namespace: release-notes.')).toBeTruthy()
    expect(part('writers').getByText('Changes everyone in the team. 1 member loses it: Carol Diaz.')).toBeTruthy()
    expect(part('writers').getByText('Changes only coder. No access is lost.')).toBeTruthy()
    fireEvent.click(win.getByRole('radio', { name: 'No access' }))
    expect(win.getByText('What the teams give does not count for coder here.')).toBeTruthy()
  })
})

it('"Nothing set" is only for a member that no team reaches', async () => {
  view = []
  grants = [{ username: 'coder', namespace: 'n-1', source: 'direct', access: 'none' }, { username: 'coder', namespace: 'n-1', source: 'reviewers', access: 'read' }]
  expect(choices(await openChange(show(own('none', ['reviewers'])).el))).toEqual(['Same as the team', 'Read', 'Read and write', 'No access'])
  cleanup(); grants = grants.slice(0, 1)
  expect(choices(await openChange(show(own('none')).el))).toEqual(['Read', 'Read and write', 'No access', 'Nothing set'])
})

it('lists in pages: every page is read, each with the cursor of the one before', async () => {
  const pages = {
    seat: { '': { items: [{ ...seat[0] }], next: 'c1' }, c1: { items: [{ ...seat[0], namespace: 'n-2', display_name: 'two' }], next: '' } },
    namespace: { '': { items: [view[0]], next: 'c1' }, c1: { items: [view[1]], next: 'c2' }, c2: { items: [item('dee', [T('reviewers')], 'write')], next: '' } },
  }
  const asked = []
  const real = global.fetch
  global.fetch = vi.fn(async (url, init) => {
    const u = new URL(url, 'http://x')
    const kind = u.pathname.split('/access/')[1]
    if (!kind || (kind === 'namespace' && u.searchParams.get('username'))) return real(url, init)
    asked.push(`${kind}:${u.searchParams.get('cursor') || ''}`)
    return { ok: true, status: 200, json: async () => pages[kind][u.searchParams.get('cursor') || ''] }
  })
  const win = await openChange(show(byTeam).el)
  expect(await win.findByText('Changes only coder. It loses 2 namespaces: release-notes, two.')).toBeTruthy()
  expect(win.getByText('Changes everyone in the team. 3 members lose it.')).toBeTruthy()
  expect(asked.sort()).toEqual(['namespace:', 'namespace:c1', 'namespace:c2', 'seat:', 'seat:c1'])
})

describe('the limits of the namespace', () => {
  const answer = (reply) => { const real = global.fetch; global.fetch = vi.fn(async (url, init) => (String(url).includes('/cluster/namespaces/') ? reply() : real(url, init))) }
  const record = { ok: true, status: 200, json: async () => ({ ...META, allowed_kinds: RULES }) }
  beforeEach(() => { view = [kindly('coder', [T('reviewers', 'write', { kinds: ['post.decision'] })], ['post.decision'])] })

  // A page with many rows gives { namespace } for a record that failed, and nothing while it reads.
  it.each([['not read yet', undefined], ['failed on the page', { namespace: 'n-1' }]])('%s: the save waits, and then the window says what is lost', async (_n, meta) => {
    let go
    const gate = new Promise((r) => { go = r })
    answer(async () => { await gate; return record })
    const { el, save } = show(byTeam, { meta })
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'Read and write' }))
    await waitFor(() => expect(win.getByRole('status').textContent).toContain('Reading which types of posts this takes away…'))
    expect(saveButton(win).disabled).toBe(true)
    go()
    expect(await win.findByText('coder can no longer approve requests.')).toBeTruthy()
    expect(saveButton(win).disabled).toBe(false)
    expect(save).not.toHaveBeenCalled()
  })

  it('cannot be read: it says so, the save stays off, and "Read the limits again" ends it. "No access" does not wait', async () => {
    let down = true
    answer(async () => (down ? { ok: false, status: 500, json: async () => ({ error: 'down' }) } : record))
    const win = await openChange(show(byTeam, { meta: undefined, ns: 'df1a6c9c…' }).el)
    fireEvent.click(win.getByRole('radio', { name: 'Read and write' }))
    expect(await win.findByText('The console could not read the limits of this namespace.')).toBeTruthy()
    expect(saveButton(win).disabled).toBe(true)
    expect(win.getByText('Changes everyone in the team. 1 member loses it: coder.')).toBeTruthy()
    fireEvent.click(win.getByRole('radio', { name: 'No access' }))
    expect(saveButton(win).disabled).toBe(false)
    fireEvent.click(win.getByRole('radio', { name: 'Read and write' }))
    down = false
    fireEvent.click(win.getByRole('button', { name: 'Read the limits again' }))
    expect(await win.findByText('coder can no longer approve requests.')).toBeTruthy()
    expect(saveButton(win).disabled).toBe(false)
    expect(screen.getByRole('dialog').textContent).toContain('coder in release-notes') // the page had only the id
  })

  it('"Same as the team" names the types that go and the types that come', async () => {
    view = [kindly('coder', [{ ...D('write'), kinds: ['post.instruct'] }, T('reviewers', 'write', { replaced: true, kinds: ['post.decision'] })], ['post.instruct'])]
    const { el, ask } = show(own('write', ['reviewers'], ['post.instruct']), { meta: { ...META, allowed_kinds: RULES } })
    const win = await openChange(el)
    fireEvent.click(win.getByRole('radio', { name: 'Same as the team' }))
    const lost = await win.findByText(/^coder can no longer /)
    expect(lost.textContent).not.toContain('approve requests')
    expect(win.getByText(/The team “reviewers” does not give it\./)).toBeTruthy()
    expect(await after(win)).toContain('coder can then approve requests.')
    fireEvent.click(saveButton(win))
    expect(ask).toHaveBeenCalledWith({ kind: 'revoke', namespace: 'n-1', username: 'coder', rules: RULES, access: 'write', back: true })
  })
})

describe('another person changed it after the page was read', () => {
  it('the window says what is set now, and opens on that', async () => {
    view = [item('coder', [D('read'), T('reviewers', 'write', { replaced: true })], 'read')]
    const win = await openChange(show(byTeam).el)
    expect(await win.findByText(/^Now: coder can read, set for this agent, instead of the team “reviewers”\. Another person changed it after the page was read\./)).toBeTruthy()
    expect(chosen(win)).toBe('Read')
  })

  it('nothing is left: no choice, and the page is read again', async () => {
    view = []
    const win = await openChange(show(byTeam).el)
    expect(await win.findByText(/^Nothing is set for coder in release-notes now/)).toBeTruthy()
    expect(choices(win)).toEqual([])
    fireEvent.click(win.getByRole('button', { name: 'Read the page again' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
  })

  it('two reads that do not agree claim nothing: the row stays as it is', async () => {
    view = []; grants = [{ username: 'coder', namespace: 'n-1', source: 'direct', access: 'write' }]
    const win = await openChange(show(own('write')).el)
    fireEvent.click(win.getByRole('radio', { name: 'Read' }))
    expect(await after(win)).toContain('the console could not read what else gives access here')
    expect(chosen(win)).toBe('Read')
    expect(win.queryByText(/Another person/)).toBeNull()
  })
})

describe('a seat that ended', () => {
  const ended = { ...PEOPLE[0], retired_at: '2026-12-16T10:00:00Z' }

  it('has no access in the row and no choice in the window. What is still set can be removed', async () => {
    const { el, ask } = show(own('write', ['reviewers']), { member: ended })
    expect(el.textContent).toContain('no access · the seat ended')
    const win = await openChange(el)
    expect(win.getByText(/^The seat of coder ended on .*coder has no access, and you cannot give access to a seat that ended\./)).toBeTruthy()
    expect(choices(win)).toEqual([])
    expect(saveButton(win)).toBeNull()
    fireEvent.click(win.getByRole('button', { name: 'Remove what is still set for coder in release-notes' }))
    expect(ask).toHaveBeenCalledWith({ kind: 'ended', namespace: 'n-1', username: 'coder' })
  })

  it('with access from a team only, there is nothing to remove here', async () => {
    const win = await openChange(show(byTeam, { member: ended }).el)
    expect(win.queryByRole('button', { name: /^Remove/ })).toBeNull()
  })
})
