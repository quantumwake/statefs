import { describe, it, expect, beforeEach } from 'vitest'
import * as P from './plugins'
import * as People from './pluginPeople'
import { parse } from './router'
import { signOut } from '../api'
import { TALK, HOSTED } from '../test/pluginFixtures'

const CODE = 'c0de_ABCDEFGHIJKLMNOP'
const BASE = 'https://slack-gw.example.com'

// fakeApi: plugin.call answers from `routes` ("METHOD path" → value or
// fn(body)); every call is kept.
function fakeApi(routes = {}) {
  const calls = []
  const api = {
    plugin: {
      call: async (base, method, path, body) => {
        calls.push({ base, method, path, body })
        const r = routes[`${method} ${path}`]
        if (r instanceof Error) throw r
        return typeof r === 'function' ? r(body) : r
      },
    },
  }
  return { deps: { api }, calls }
}
const err = (code) => Object.assign(new Error(code), { code })
const d = () => P.normalizeDescription(TALK)

describe('the description: people and permissions (version 3)', () => {
  it('reads the calls and the items', () => {
    const x = d()
    expect(x.people.connect.lookup).toMatchObject({ method: 'POST', path: '/v1/slack/people/lookup' })
    expect(x.people.connect.confirm).toMatchObject({ method: 'POST', path: '/v1/slack/people' })
    expect(x.people.search.path).toBe('/v1/slack/users?q={q}')
    expect(x.permissions.items.map((i) => [i.name, i.label, i.includes])).toEqual([['talk', 'Talk', []], ['approve', 'Approve', []]])
    expect(x.permissions.items[0].help).toBe(TALK.link_permissions.items[0].help)
  })
  it('an item may include others of the list, never itself or an unknown one', () => {
    const items = [...TALK.link_permissions.items, { name: 'instruct', label: 'Instruct', includes: ['talk', 'approve', 'instruct', 'root', 7] }]
    const x = P.normalizeDescription({ ...TALK, link_permissions: { ...TALK.link_permissions, items } })
    expect(x.permissions.items[2].includes).toEqual(['talk', 'approve'])
  })
  it('has none on an older description', () => {
    const x = P.normalizeDescription(HOSTED)
    expect(x.people).toBeNull()
    expect(x.permissions).toBeNull()
  })
  it('drops a call to another host, and an item with a bad name', () => {
    const x = P.normalizeDescription({
      ...TALK,
      people: { connect: { lookup: { method: 'POST', path: '//evil.example.com/x' }, confirm: TALK.people.connect.confirm } },
      link_permissions: { ...TALK.link_permissions, items: [{ name: '__proto__' }, { name: 'Talk!' }] },
    })
    expect(x.people).toBeNull() // no connect pair, no list
    expect(x.permissions).toBeNull() // no good item
  })
})

describe('the connect link', () => {
  beforeEach(() => sessionStorage.clear())
  it('routes /plugins/<name>/connect', () => {
    expect(parse('/plugins/slack/connect')).toEqual({ name: 'connect', plugin: 'slack' })
    expect(parse('/plugins/Slack/connect')).toEqual({ name: 'home' })
    expect(parse('/plugins/slack/connect/x')).toEqual({ name: 'home' })
  })
  it('reads the code and the organization from the fragment, and only good values', () => {
    expect(People.connectLink(`#code=${CODE}&org=acme-6d57a2`)).toEqual({ code: CODE, org: 'acme-6d57a2' })
    expect(People.connectLink(`code=${CODE}&x=1`)).toEqual({ code: CODE, org: '' })
    expect(People.connectLink(`#code=${CODE}&org=../x`).org).toBe('')
    expect(People.connectLink('#code=short').code).toBe('')
    expect(People.connectLink('#code=has space in it xxxxx').code).toBe('')
    expect(People.connectLink('')).toEqual({ code: '', org: '' })
  })
  it('records the organization tried for the held link', () => {
    People.holdConnect({ plugin: 'slack', code: CODE, org: 'globex' })
    People.markTried('globex')
    expect(People.heldConnect()).toMatchObject({ org: 'globex', tried: 'globex' })
    People.markTried('')
    expect(People.heldConnect().tried).toBe('')
  })
  it('sign-out drops the held link', () => {
    People.holdConnect({ plugin: 'slack', code: CODE })
    signOut()
    expect(People.heldConnect()).toBeNull()
  })
  it('holds the code for 10 minutes, then drops it', () => {
    People.holdConnect({ plugin: 'slack', code: CODE })
    expect(People.heldConnect()).toEqual({ plugin: 'slack', code: CODE, org: '', tried: '' })
    expect(People.heldConnect(Date.now() + People.CONNECT_MS + 1)).toBeNull()
    expect(sessionStorage.getItem('statefs.console.plugin-connect')).toBeNull()
  })
  it('holds nothing for a bad plugin name or code', () => {
    People.holdConnect({ plugin: '../x', code: CODE })
    People.holdConnect({ plugin: 'slack', code: 'x' })
    expect(People.heldConnect()).toBeNull()
  })
})

describe('connect calls', () => {
  const card = { slack_user: 'U07DANA', name: 'Dana', team: 'T1', team_name: 'Acme', organization: 'acme', member: 'dana', expires_at: '2026-12-13T10:00:00Z' }
  it('lookup and confirm send the code in the body, never in the path', async () => {
    const { deps, calls } = fakeApi({ 'POST /v1/slack/people/lookup': card, 'POST /v1/slack/people': { slack_user: 'U07DANA', member: 'dana' } })
    expect(await People.lookupConnect(d(), BASE, CODE, deps)).toEqual(card)
    expect(await People.confirmConnect(d(), BASE, CODE, deps)).toEqual({ slack_user: 'U07DANA', member: 'dana' })
    expect(calls.map((c) => c.body)).toEqual([{ code: CODE }, { code: CODE }])
    expect(calls.some((c) => c.path.includes(CODE))).toBe(false)
  })
  it('lookup refuses an answer that does not say who the code is for', async () => {
    const { deps } = fakeApi({ 'POST /v1/slack/people/lookup': { ...card, slack_user: 'not an id' } })
    await expect(People.lookupConnect(d(), BASE, CODE, deps)).rejects.toMatchObject({ code: 'bad_answer' })
  })
  it('a plugin without connect is not called', async () => {
    const { deps, calls } = fakeApi()
    await expect(People.lookupConnect(P.normalizeDescription(HOSTED), BASE, CODE, deps)).rejects.toMatchObject({ code: 'not_offered' })
    expect(calls).toEqual([])
  })
})

describe('people', () => {
  it('lists, drops a row with no user id, and removes by id', async () => {
    const { deps, calls } = fakeApi({
      'GET /v1/slack/people': [{ slack_user: 'U1', name: 'Dana', member: 'dana', connected_at: 't' }, { slack_user: 'bad id' }],
      'DELETE /v1/slack/people/U1': null,
    })
    expect(await People.listPeople(d(), BASE, deps)).toEqual([{ slack_user: 'U1', name: 'Dana', real_name: '', member: 'dana', connected_at: 't' }])
    await People.removePerson(d(), BASE, 'U1', deps)
    expect(calls[1]).toMatchObject({ method: 'DELETE', path: '/v1/slack/people/U1' })
    await expect(People.removePerson(d(), BASE, '../x', deps)).rejects.toMatchObject({ code: 'bad_user' })
  })
  const OLDER = { ...TALK, link_permissions: { ...TALK.link_permissions, search: undefined } }
  const none = { people: [], more: false }
  it('search looks in the channel of the link, and encodes the name', async () => {
    const { deps, calls } = fakeApi({ 'GET /v1/slack/links/01C/users?q=dana%20s': { users: [{ slack_user: 'U1', name: 'Dana S', member: null }], loading: true } })
    expect(await People.searchUsers(d(), BASE, '01C', '  ', deps)).toEqual(none)
    expect(calls).toEqual([])
    const found = await People.searchUsers(d(), BASE, '01C', 'dana s', deps)
    expect(found.people).toHaveLength(1)
    expect(found.more).toBe(true)
    // a slash would be refused as an address: it is read as a space
    expect((await People.searchUsers(d(), BASE, '01C', 'dana/s', deps)).people).toHaveLength(1)
    expect(await People.searchUsers(d(), BASE, '01C', '/', deps)).toEqual(none)
  })
  it('an older plugin searches all its channels, and answers a list', async () => {
    const old = P.normalizeDescription(OLDER)
    const { deps, calls } = fakeApi({ 'GET /v1/slack/users?q=bo': [{ slack_user: 'U4', name: 'Bob', member: 'bob' }] })
    expect(old.permissions.search).toBeNull()
    expect(People.canSearch(old)).toBe(true)
    expect(await People.searchUsers(old, BASE, '01ABC', 'bo', deps)).toMatchObject({ people: [{ slack_user: 'U4' }], more: false })
    expect(calls).toHaveLength(1)
    expect(People.canSearch(P.normalizeDescription({ ...OLDER, people: { ...TALK.people, search: undefined } }))).toBe(false)
    expect(People.canSearch(P.normalizeDescription({ ...TALK, people: { ...TALK.people, search: undefined } }))).toBe(true) // only the search of a link
  })
})

describe('permissions of a link', () => {
  const u = (slack_user, member, connected) => ({ slack_user, name: slack_user, member, connected })
  it('reads each item; an item not answered is nobody', async () => {
    const { deps, calls } = fakeApi({ 'GET /v1/slack/links/01ABC/permissions': {} })
    const none = { mode: 'nobody', users: [], changed_by: '', changed_at: '' }
    expect(await People.readPermissions(d(), BASE, '01ABC', deps)).toEqual({ talk: none, approve: none })
    expect(calls[0].path).toBe('/v1/slack/links/01ABC/permissions')
    // a conversation that would climb out of the path is never called
    await expect(People.readPermissions(d(), BASE, '../x', deps)).rejects.toMatchObject({ code: 'bad_path' })
    expect(calls).toHaveLength(1)
  })
  it('keeps users only for "selected"', async () => {
    const { deps } = fakeApi({ 'GET /v1/slack/links/ns/permissions': { talk: { mode: 'all', users: [u('U1', 'dana', 'dana')] } } })
    expect((await People.readPermissions(d(), BASE, 'ns', deps)).talk.users).toEqual([])
  })
  it('says active, waiting or stopped', () => {
    expect(People.userStatus(u('U1', 'dana', 'dana'))).toBe('active')
    expect(People.userStatus(u('U1', null, null))).toBe('waiting')
    expect(People.userStatus(u('U1', 'dana', 'eve'))).toBe('stopped')
    expect(People.userStatus(u('U1', 'dana', null))).toBe('stopped')
    expect(People.userStatus(u('U1', null, 'eve'))).toBe('stopped')
  })
  it('sends each pair back as it came: a stopped selection is not selected again', () => {
    const body = People.permissionBody({ mode: 'selected', users: [u('U1', 'dana', 'eve'), u('U2', null, null), u('U1', 'x', 'x'), u('bad', 'a', 'a')] })
    expect(body).toEqual({ mode: 'selected', users: [{ slack_user: 'U1', member: 'dana' }, { slack_user: 'U2', member: null }] })
  })
  it('a person from the search is selected for the member they are connected to', () => {
    expect(People.selectionOf({ slack_user: 'U1', name: 'Dana', member: 'dana' })).toEqual({ ...u('U1', 'dana', 'dana'), name: 'Dana' })
    expect(People.selectionOf({ slack_user: 'U2', name: 'Eve', member: null })).toMatchObject({ member: null, connected: null })
  })
  it('save sends every item, and no users for a mode other than selected', async () => {
    const { deps, calls } = fakeApi({ 'PUT /v1/slack/links/ns/permissions': {} })
    await People.savePermissions(d(), BASE, 'ns', { talk: { mode: 'all', users: [u('U1', 'dana', 'dana')] }, other: { mode: 'all' } }, deps)
    expect(calls[0].body).toEqual({ talk: { mode: 'all' }, approve: { mode: 'nobody' } })
  })
})

describe('the grid of people and permissions', () => {
  const u = (slack_user, member, connected) => ({ slack_user, name: slack_user, member, connected })
  const none = { mode: 'nobody', users: [] }
  const ITEMS = [{ name: 'talk', label: 'Talk', includes: [], parent: '' }, { name: 'approve', label: 'Approve', includes: [], parent: '' }, { name: 'instruct', label: 'Instruct', includes: ['talk', 'approve'], parent: '' }]
  const perms = { talk: { mode: 'selected', users: [u('U1', 'dana', 'dana'), u('U2', null, null)] }, approve: { mode: 'selected', users: [u('U1', 'dana', 'dana')] }, instruct: none }

  it('shows a person once, whatever number of permissions they have', () => {
    const rows = People.gridRows(perms, ITEMS, [{ slack_user: 'U9', name: 'Ann', connected: 'ann' }, { slack_user: 'U1', name: 'Dana', connected: 'dana' }])
    expect(rows.map((r) => [r.slack_user, Object.keys(r.pairs)])).toEqual([['U1', ['talk', 'approve']], ['U2', ['talk']], ['U9', []]])
    expect(rows.map(People.rowStatus)).toEqual(['active', 'waiting', 'active'])
  })
  it('one stopped selection makes the row "select again", and Select again fixes only that', () => {
    const p = { mode: 'selected', users: [u('U1', 'dana', 'eve'), u('U3', 'bob', 'mallory')] }
    const [r] = People.gridRows({ talk: p, approve: none, instruct: none }, ITEMS)
    expect(People.rowStatus(r)).toBe('stopped')
    expect(People.selectAgain(p, 'U1').users).toEqual([u('U1', 'eve', 'eve'), u('U3', 'bob', 'mallory')])
  })
  it('a toggle makes or removes the pair; the last one off is nobody', () => {
    const r = { slack_user: 'U2', name: 'Eve', connected: 'eve', pairs: {} }
    const on = People.setPerson(none, r, true)
    expect(on).toMatchObject({ mode: 'selected', users: [{ slack_user: 'U2', member: 'eve' }] })
    expect(People.setPerson(on, r, false)).toEqual({ mode: 'nobody', users: [] })
    expect(People.setPerson(on, r, true).users).toHaveLength(1)
  })
  it('everyone on keeps the people on the page; off brings them back', () => {
    const all = People.setAll(perms.talk, true)
    expect(People.permissionBody(all)).toEqual({ mode: 'all' })
    expect(People.setAll(all, false)).toEqual(perms.talk)
    expect(People.setAll(People.setAll(none, true), false).mode).toBe('nobody')
  })
  it('a cell says why it is on: own, everyone, or included', () => {
    const [r] = People.gridRows(perms, ITEMS)
    expect(People.cell(perms, ITEMS, 'talk', r)).toEqual({ on: true, locked: '', by: '' })
    expect(People.cell({ ...perms, talk: { mode: 'all', users: [] } }, ITEMS, 'talk', r)).toEqual({ on: true, locked: 'all', by: '' })
    const withInstruct = { talk: none, approve: none, instruct: People.setPerson(none, r, true) }
    const [x] = People.gridRows(withInstruct, ITEMS)
    expect(People.cell(withInstruct, ITEMS, 'talk', x)).toEqual({ on: true, locked: 'included', by: 'Instruct' })
    expect(People.cell(withInstruct, ITEMS, 'talk')).toEqual({ on: false, locked: '', by: '' }) // not for everyone
    // what is only included is not saved as its own permission
    expect(People.permissionBody(withInstruct.talk)).toEqual({ mode: 'nobody' })
  })
})

describe('sub-permissions', () => {
  const none = { mode: 'nobody', users: [] }
  const ITEMS = [{ name: 'instruct', label: 'Instruct', includes: [], parent: '' }, { name: 'merge', label: 'Merge', includes: [], parent: 'instruct' }]
  const r = { slack_user: 'U1', name: 'Dana', connected: 'dana', pairs: {} }
  const row = (p) => People.gridRows(p, ITEMS, [r])[0]
  it('reads a parent of the list, one level only', () => {
    const items = [{ name: 'instruct' }, { name: 'merge', parent: 'instruct' }, { name: 'deep', parent: 'merge' }, { name: 'odd', parent: 'nope' }]
    const x = P.normalizeDescription({ ...TALK, link_permissions: { ...TALK.link_permissions, items } })
    expect(x.permissions.items.map((i) => i.parent)).toEqual(['', 'instruct', '', ''])
  })
  it('is locked until its parent is on, and goes off with it', () => {
    let p = { instruct: none, merge: none }
    expect(People.cell(p, ITEMS, 'merge', row(p))).toEqual({ on: false, locked: 'needs', by: 'Instruct' })
    p = People.change(p, ITEMS, 'instruct', row(p), true)
    expect(People.cell(p, ITEMS, 'merge', row(p))).toEqual({ on: false, locked: '', by: '' })
    p = People.change(p, ITEMS, 'merge', row(p), true)
    expect(People.cell(p, ITEMS, 'merge', row(p)).on).toBe(true)
    p = People.change(p, ITEMS, 'instruct', row(p), false)
    expect(p).toEqual({ instruct: none, merge: none })
  })
  it('for everyone: the parent off takes the sub-permission off for everyone, and keeps what one person has', () => {
    const dana = { slack_user: 'U1', name: 'Dana', member: 'dana', connected: 'dana' }
    const p = { instruct: { mode: 'all', users: [dana] }, merge: { mode: 'all', users: [dana] } }
    expect(People.change(p, ITEMS, 'instruct', null, false)).toEqual({ instruct: { mode: 'selected', users: [dana] }, merge: { mode: 'selected', users: [dana] } })
  })
})

describe('words', () => {
  it('the contract codes in words; the description wins', () => {
    expect(People.peopleWords(d(), err('code_expired'))).toMatch(/type \/statefs connect again/)
    expect(People.peopleWords({ ...d(), errors: { code_expired: 'Mine.' } }, err('code_expired'))).toBe('Mine.')
    expect(People.peopleWords(d(), err('forbidden'))).toMatch(/Only an admin/)
  })
})
