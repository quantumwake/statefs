// The window that gives access: find one namespace, choose one or more
// accounts, then the access. A fake directory keeps the state; the searches
// and the groups are the directory's, so the test reads the requests.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, within } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { afterWords, nowWords, ownerWords, sharedWords, standing } from '../../lib/access'
import { GrantDialog } from './GrantDialog'

const PEOPLE = [
  { id: 'm-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' },
  { id: 'm-bob', username: 'bob', kind: 'person', email: 'bob@acme.example' },
  { username: 'carol', kind: 'person' },
  { username: 'coder', kind: 'agent', sponsor: 'alice' },
  { username: 'gw', kind: 'service' },
]
const SPACES = [
  { namespace: 'n-talk', display_name: 'talk', owner_membership_id: 'm-bob', scope: { kind: 'conversation', mode: 'shared', class: ['shared'] } },
  { namespace: 'n-trades', display_name: 'Trades', owner_membership_id: 'm-alice', scope: { tags: ['finance', 'daily'] } },
  { namespace: 'n-run', display_name: 'run 7', owner_membership_id: 'm-alice', scope: { class: ['private', 'session'] } },
  { namespace: 'n-open', display_name: 'open', scope: {} },
]
let spaces, grants, refuse, searches, saved
const log = vi.fn()

function directory(who) {
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const body = init.body ? JSON.parse(init.body) : undefined
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    const no = (status, error) => ({ ok: false, status, json: async () => ({ error }) })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: who === 'alice', caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/grants' && init.method === 'POST') {
      if (refuse[body.username]) return no(403, refuse[body.username])
      saved.push(body)
      grants = [...grants.filter((g) => g.username !== body.username || g.namespace !== body.namespace), body]
      return ok({})
    }
    if (u.pathname === '/api/v1/tenant/grants') return ok({ grants })
    if (u.pathname === '/api/v1/cluster/namespaces') {
      const p = u.searchParams
      searches.push(Object.fromEntries(p))
      const classes = (n) => n.scope.class || []
      const q = p.get('q').toLowerCase()
      const hit = (s) => s.toLowerCase().includes(q)
      const all = spaces.filter((n) => (!p.get('owner') || n.owner_membership_id === p.get('owner')) && (hit(n.display_name) || (p.get('tags') === 'true' && (n.scope.tags || []).some(hit))))
      const list = all.filter((n) => (!p.get('class') || classes(n).includes(p.get('class'))) && (p.get('unclassified') !== 'true' || !classes(n).length))
      const names = [...new Set(all.flatMap(classes))]
      return ok({ namespaces: list, page_cap: 1000, total: list.length, counts: { all: all.length, unclassified: all.filter((n) => !classes(n).length).length, classes: names.map((c) => ({ class: c, count: all.filter((n) => classes(n).includes(c)).length })) } })
    }
    const one = spaces.find((n) => u.pathname === '/api/v1/cluster/namespaces/' + n.namespace)
    return one ? ok(one) : no(404, 'not found')
  })
}

const open = async (who, target, members = PEOPLE) => {
  directory(who)
  await api.login(who, 'x', 'acme')
  const f = { onClose: vi.fn(), onDone: vi.fn() }
  render(<ThemeProvider theme={defaultTheme}><GrantDialog target={{ kind: 'grant', username: '', ...target }} members={members} log={log} {...f} /></ThemeProvider>)
  return f
}
const button = (name) => screen.getByRole('button', { name })
const click = (name) => fireEvent.click(button(name))
// The name of a row is the person first, then the type and the access.
const starts = (name) => (accessible) => accessible === name || accessible.startsWith(`${name},`)
const box = (name) => screen.getByRole('checkbox', { name: starts(name) })
const steps = () => within(screen.getByRole('list', { name: 'Steps' })).getAllByRole('button').map((b) => b.textContent.replace(/^\d/, ''))
const search = (text) => fireEvent.change(screen.getByPlaceholderText(/^Search by/), { target: { value: text } })

beforeEach(() => { signOut(); clear(); log.mockClear(); spaces = SPACES; refuse = {}; searches = []; saved = []; grants = [{ username: 'carol', namespace: 'n-talk', access: 'write', kinds: ['post.ask_merge'] }] })
afterEach(cleanup)

describe('step 1: the namespace', () => {
  it('starts with the shared ones, and each says its owner, its group, and who has access', async () => {
    await open('alice', { username: 'carol' })
    const row = await screen.findByRole('button', { name: /^talk/ })
    await waitFor(() => expect(row.textContent).toMatch(/Owner: bob@acme\.example · Access given to 1 account/))
    expect(row.textContent).toMatch(/carol has access now: read and write/)
    expect(row.textContent).toMatch(/SharedChannel$/)
    expect(screen.queryByRole('button', { name: /^Trades/ })).toBeNull()
    for (const chip of ['Shared 1', 'Private 1', 'Data 2', 'All 4', 'Session 1']) expect(button(chip)).toBeTruthy()
  })

  it('a search looks in all groups and in the tags; the tags are on the row', async () => {
    await open('alice', {})
    await screen.findByRole('button', { name: /^talk/ })
    search('finan')
    const row = await screen.findByRole('button', { name: /^Trades/ })
    expect(row.textContent).toMatch(/financedaily/)
    expect(searches.at(-1)).toMatchObject({ q: 'finan', tags: 'true', counts: 'true' })
    expect(searches.at(-1).class).toBeUndefined()
  })

  it('a group that the person chose stays in a search, and an empty one offers all groups', async () => {
    await open('alice', {})
    await screen.findByRole('button', { name: /^talk/ })
    click('Private 1')
    await screen.findByRole('button', { name: /^run 7/ })
    search('finan')
    fireEvent.click(await screen.findByRole('button', { name: 'Show all groups (1)' }))
    expect(await screen.findByRole('button', { name: /^Trades/ })).toBeTruthy()
  })

  it('with no shared ones, starts with all', async () => {
    spaces = SPACES.slice(1)
    await open('alice', {})
    expect(await screen.findByRole('button', { name: /^Trades/ })).toBeTruthy()
    expect(button('All 3').getAttribute('aria-pressed')).toBe('true')
  })

  it('an owner sees only what they own, and no accounts that they cannot change', async () => {
    await open('bob', {})
    fireEvent.click(await screen.findByRole('button', { name: /^talk.*Owner: you/ }))
    await screen.findByRole('checkbox', { name: starts('carol') })
    expect(searches.every((s) => s.owner === 'm-bob')).toBe(true)
    expect(screen.queryByRole('checkbox', { name: starts('bob@acme.example') })).toBeNull()
  })
})

describe('step 2: the accounts', () => {
  it('finds by name, email and type, shows what each has now, and keeps the chosen ones in view', async () => {
    await open('alice', { namespace: 'n-talk', label: 'talk' })
    await waitFor(() => expect(screen.getByText('Owner: reads and writes')).toBeTruthy())
    expect(screen.getByText('Administrator: reads and writes')).toBeTruthy()
    expect(screen.getAllByText('No access given')).toHaveLength(2)
    expect(button('Next').disabled).toBe(true)
    fireEvent.click(box('coder'))
    search('bob@')
    expect(screen.getAllByRole('checkbox')).toHaveLength(1)
    expect(button('Remove coder')).toBeTruthy()
    search('')
    click('Services 1')
    expect(screen.getAllByRole('checkbox').map((b) => b.getAttribute('aria-label'))).toEqual(['gw, Service, No access given'])
    click('Remove coder')
    expect(button('Next').disabled).toBe(true)
  })

  it('"Choose all" takes the accounts that need access, not the owner or an administrator', async () => {
    await open('alice', { namespace: 'n-talk', label: 'talk' })
    fireEvent.click(await screen.findByRole('button', { name: 'Choose all (3)' }))
    expect(steps()[1]).toBe('Accountscarol, coder, gw')
  })

  it('a retired seat is not in the list', async () => {
    await open('alice', { namespace: 'n-talk', label: 'talk' }, [...PEOPLE, { username: 'old', kind: 'agent', retired_at: '2026-12-01T00:00:00Z' }])
    expect(await screen.findByRole('button', { name: 'Choose all (3)' })).toBeTruthy()
    expect(screen.queryByRole('checkbox', { name: starts('old') })).toBeNull()
  })

  it('an older directory gives no list: the username is typed', async () => {
    const f = await open('alice', { namespace: 'n-talk', label: 'talk' }, [])
    fireEvent.change(screen.getByPlaceholderText(/^acct-/), { target: { value: ' acct-x ' } })
    click('Next')
    await screen.findByText('What can acct-x do in talk?')
    await waitFor(() => expect(button('Save').disabled).toBe(false))
    click('Save')
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
    expect(saved).toEqual([{ username: 'acct-x', namespace: 'n-talk', access: 'read' }])
  })
})

describe('step 3: the access', () => {
  const three = async () => {
    const f = await open('alice', { namespace: 'n-talk', label: 'talk' })
    fireEvent.click(await screen.findByRole('button', { name: 'Choose all (3)' }))
    click('Next')
    await screen.findByText('What can these 3 accounts do in talk?')
    return f
  }

  it('says for each account what changes, also what it loses, and saves one grant each', async () => {
    const f = await three()
    const rows = () => screen.getAllByRole('row').map((r) => r.textContent)
    expect(rows()).toEqual(['AccountNowAfter', 'carolRead and writeReadCan no longer write. Loses its extra types of posts.', 'coderNo access givenRead', 'gwNo access givenRead'])
    fireEvent.click(screen.getByRole('radio', { name: 'Read and write' }))
    expect(rows()[1]).toBe('carolRead and writeRead and write')
    click('Save')
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
    expect(f.onDone).toHaveBeenCalledTimes(1)
    expect(saved).toEqual(['carol', 'coder', 'gw'].map((username) => ({ username, namespace: 'n-talk', access: 'write' })))
  })

  it('when one is refused, keeps only that one, its reason and the chosen access', async () => {
    refuse = { coder: 'this seat is retired' }
    const f = await three()
    fireEvent.click(screen.getByRole('radio', { name: 'Read and write' }))
    click('Save')
    expect(await screen.findByText('Saved for 2. Not saved for coder: this seat is retired')).toBeTruthy()
    expect(f.onClose).not.toHaveBeenCalled()
    expect(steps()[1]).toBe('Accountscoder')
    await waitFor(() => expect(button('Save').disabled).toBe(false))
    expect(screen.getByRole('radio', { name: 'Read and write' }).checked).toBe(true)
    refuse = {}
    click('Save')
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
    expect(saved.at(-1)).toEqual({ username: 'coder', namespace: 'n-talk', access: 'write' })
  })

  it('a step before can change, and the access that the person chose stays', async () => {
    await three()
    fireEvent.click(screen.getByRole('radio', { name: 'Read and write' }))
    fireEvent.click(screen.getByRole('button', { name: /Accounts/ }))
    click('Remove gw')
    click('Next')
    await screen.findByText('What can these 2 accounts do in talk?')
    expect(screen.getByRole('radio', { name: 'Read and write' }).checked).toBe(true)
  })

  it('an administrator loses nothing with a read grant, and the window does not say so', async () => {
    grants = [{ username: 'alice', namespace: 'n-talk', access: 'write' }]
    await open('alice', { username: 'alice', namespace: 'n-talk', label: 'talk' })
    await screen.findByText(/Now:/)
    fireEvent.click(screen.getByRole('radio', { name: 'Read' }))
    expect(screen.getByRole('dialog').textContent).not.toMatch(/Can no longer write/)
  })

  it('says that a namespace with no owner is open to all members', async () => {
    await open('alice', { username: 'carol', namespace: 'n-open', label: 'open' })
    expect(await screen.findByText(/All members can already read and write it/)).toBeTruthy()
    expect(screen.getByRole('dialog').textContent).toMatch(/carol can read and post anything\./)
  })
})

it('the words about access follow the rule of the directory', () => {
  const [talk, , , free] = SPACES
  const app = { created_by_membership_id: 'm-app' }
  expect([standing(PEOPLE[0], talk), standing(PEOPLE[1], talk), standing(PEOPLE[2], talk), standing(PEOPLE[2], free), standing(PEOPLE[2], app)]).toEqual(['administrator', 'owner', '', 'open', ''])
  expect(nowWords(PEOPLE[2], talk, { access: 'read' })).toBe('Read')
  expect(nowWords(undefined, talk)).toBe('No access given')
  expect([ownerWords(app, PEOPLE), ownerWords(free, PEOPLE), ownerWords({ owner_membership_id: 'gone' }, PEOPLE)]).toEqual(['Made by an application', 'No owner', ''])
  expect([sharedWords(talk, undefined), sharedWords(talk, []), sharedWords(free, [])]).toEqual(['', 'Access given to nobody else', 'All members can read and write'])
})

it('the sponsor of the owner reads without a grant, and the words say it', () => {
  const agent = { id: 'm-agent', username: 'scout', kind: 'agent', sponsor: 'dana' }
  const dana = { id: 'm-dana', username: 'dana', kind: 'person' }
  const all = [agent, dana, PEOPLE[2]]
  const meta = { owner_membership_id: 'm-agent' }
  expect(nowWords(dana, meta, undefined, all)).toBe('Sponsor of the owner: at least reads')
  expect(nowWords(dana, meta, { access: 'read' }, all)).toBe('Sponsor of the owner: at least reads')
  expect(nowWords(dana, meta, { access: 'write' }, all)).toBe('Read and write')
  expect(nowWords(PEOPLE[2], meta, undefined, all)).toBe('No access given')
  expect([afterWords(dana, meta, 'read', all), afterWords(PEOPLE[2], meta, 'read', all)]).toEqual(['Sponsor of the owner: at least reads', 'Read'])
})
