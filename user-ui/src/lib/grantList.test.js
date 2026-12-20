// The list of the Grants page, without the screen: filters, sort, the order
// that holds after an action, and the words of "last used".
import { describe, it, expect } from 'vitest'
import { filtersFrom, anyFilter, matches, sortFrom, sortRows, holdOrder, heldRows, hasLastUsed, agoWords, NO_FILTERS } from './grantList'

const row = (username, namespace, access, over = {}) => ({ membership_id: 'm-' + username, username, namespace, access, source: 'direct', teams: [], replaces: [], ...over })
const team = (username, namespace, access, teams) => row(username, namespace, access, { source: teams.join(', '), teams })
const label = (x) => ({ member: x.username, namespace: x.namespace })
const keys = (rows) => rows.map((x) => x.username + '/' + x.namespace)

const ROWS = [
  team('ana', 'orders', 'write', ['reviewers']),
  row('ana', 'alpha', 'read'),
  row('cy', 'orders', 'read', { replaces: ['reviewers'] }),
  team('dee', 'alpha', 'write', ['reviewers', 'writers']),
  row('kay', 'orders', 'none', { replaces: ['reviewers'] }),
  row('kay', 'zeta', 'none'),
]

describe('filtersFrom: the address to the filters', () => {
  it('reads each filter, and drops a value that means nothing', () => {
    expect(filtersFrom({ source: 'team:reviewers', access: 'read', member: 'ana', namespace: 'orders', q: 'x' })).toEqual({ source: 'team:reviewers', access: 'read', member: 'ana', namespace: 'orders', q: 'x' })
    expect(filtersFrom({ source: 'cloud', access: 'admin' })).toEqual(NO_FILTERS)
    expect(anyFilter(NO_FILTERS)).toBe(false)
    expect(anyFilter({ ...NO_FILTERS, q: 'a' })).toBe(true)
  })
})

describe('matches', () => {
  const pick = (f) => keys(ROWS.filter((x) => matches(x, { ...NO_FILTERS, ...f }, label(x))))
  it('source direct: every row with a direct grant, a none and a replace too', () => {
    expect(pick({ source: 'direct' })).toEqual(['ana/alpha', 'cy/orders', 'kay/orders', 'kay/zeta'])
  })
  it('source team: the rows that teams give', () => {
    expect(pick({ source: 'team' })).toEqual(['ana/orders', 'dee/alpha'])
  })
  it('a named team: every row that names it, a direct grant over it too', () => {
    expect(pick({ source: 'team:reviewers' })).toEqual(['ana/orders', 'cy/orders', 'dee/alpha', 'kay/orders'])
    expect(pick({ source: 'team:writers' })).toEqual(['dee/alpha'])
  })
  it('access, member, namespace', () => {
    expect(pick({ access: 'none' })).toEqual(['kay/orders', 'kay/zeta'])
    expect(pick({ member: 'ana' })).toEqual(['ana/orders', 'ana/alpha'])
    expect(pick({ namespace: 'alpha' })).toEqual(['ana/alpha', 'dee/alpha'])
  })
  it('free text: every word must be in the member, the namespace or the source', () => {
    expect(pick({ q: 'overrides' })).toEqual(['kay/orders'])
    expect(pick({ q: 'kay zeta' })).toEqual(['kay/zeta'])
    expect(pick({ q: 'WRITERS' })).toEqual(['dee/alpha'])
  })
  it('filters combine: each one narrows', () => {
    expect(pick({ source: 'direct', access: 'none', namespace: 'orders' })).toEqual(['kay/orders'])
    expect(pick({ source: 'team', access: 'read' })).toEqual([])
  })
})

describe('the free text sees the access words (F6)', () => {
  const q = (text) => keys(ROWS.filter((x) => matches(x, { ...NO_FILTERS, q: text }, label(x))))
  it('"no access" finds every none, with a team under it or not; "write" finds the writes', () => {
    expect(q('no access')).toEqual(['kay/orders', 'kay/zeta'])
    expect(q('write')).toEqual(['ana/orders', 'dee/alpha'])
  })
})

describe('sortRows: the last tie-break is the row key (F7)', () => {
  it('two seats with one shown name on one namespace keep one order, whatever the input order', () => {
    const same = () => ({ member: 'Sam', namespace: 'orders' })
    const a = { ...row('sam1', 'orders', 'read'), membership_id: 'm-1' }
    const b = { ...row('sam2', 'orders', 'read'), membership_id: 'm-2' }
    const ids = (rs) => rs.map((x) => x.membership_id)
    expect(ids(sortRows([a, b], { key: 'member', direction: 'asc' }, same))).toEqual(['m-1', 'm-2'])
    expect(ids(sortRows([b, a], { key: 'member', direction: 'asc' }, same))).toEqual(['m-1', 'm-2'])
    expect(ids(sortRows([b, a], { key: 'member', direction: 'desc' }, same))).toEqual(['m-1', 'm-2'])
  })
})

describe('sortRows', () => {
  const by = (key, direction = 'asc', rows = ROWS) => keys(sortRows(rows, { key, direction }, label))
  it('sorts by member, namespace, access, source, last used', () => {
    expect(by('member')).toEqual(['ana/alpha', 'ana/orders', 'cy/orders', 'dee/alpha', 'kay/orders', 'kay/zeta'])
    expect(by('member', 'desc').slice(0, 2)).toEqual(['kay/orders', 'kay/zeta'])
    expect(by('namespace')).toEqual(['ana/alpha', 'dee/alpha', 'ana/orders', 'cy/orders', 'kay/orders', 'kay/zeta'])
    expect(by('access')).toEqual(['kay/orders', 'kay/zeta', 'ana/alpha', 'cy/orders', 'ana/orders', 'dee/alpha'])
    expect(by('access', 'desc')).toEqual(['ana/orders', 'dee/alpha', 'ana/alpha', 'cy/orders', 'kay/orders', 'kay/zeta'])
  })
  it('source: Direct, then the no-access grants together, then Team (by the words of the line)', () => {
    expect(by('source')).toEqual(['ana/alpha', 'cy/orders', 'kay/zeta', 'kay/orders', 'ana/orders', 'dee/alpha'])
  })
  it('a tie breaks by member, namespace, source, whatever the direction of the sort', () => {
    // the four rows of access read/none tie in pairs: the tie goes member, namespace
    expect(by('access', 'desc').slice(2, 4)).toEqual(['ana/alpha', 'cy/orders'])
    expect(by('namespace', 'desc').slice(-2)).toEqual(['ana/alpha', 'dee/alpha'])
    const shuffled = [...ROWS].reverse()
    expect(by('access', 'asc', shuffled)).toEqual(by('access', 'asc'))
    expect(by('namespace', 'desc', shuffled)).toEqual(by('namespace', 'desc'))
  })
  it('last used: never first, then the oldest; a tie breaks the same way', () => {
    const used = [row('a', 'n', 'read', { last_used_at: '2026-12-01T00:00:00Z' }), row('b', 'n', 'read', { last_used_at: null }), row('c', 'n', 'read', { last_used_at: '2026-12-10T00:00:00Z' }), row('d', 'n', 'read', { last_used_at: null })]
    expect(by('used', 'asc', used)).toEqual(['b/n', 'd/n', 'a/n', 'c/n'])
    expect(by('used', 'desc', used)).toEqual(['c/n', 'a/n', 'b/n', 'd/n'])
  })
  it('does not change the list it is given', () => {
    const before = keys(ROWS)
    sortRows(ROWS, { key: 'access', direction: 'desc' }, label)
    expect(keys(ROWS)).toEqual(before)
  })
})

describe('sortFrom: the address to the sort', () => {
  it('member up when nothing is named; used only when the column shows', () => {
    expect(sortFrom({})).toEqual({ key: 'member', direction: 'asc' })
    expect(sortFrom({ sort: 'access', dir: 'desc' })).toEqual({ key: 'access', direction: 'desc' })
    expect(sortFrom({ sort: 'used' }, true).key).toBe('used')
    expect(sortFrom({ sort: 'used' }, false).key).toBe('member')
    expect(sortFrom({ sort: 'bogus', dir: 'sideways' })).toEqual({ key: 'member', direction: 'asc' })
  })
})

describe('holdOrder: a row keeps its place after an action', () => {
  const sort = { key: 'member', direction: 'asc' }
  const start = (all, sig = 's') => holdOrder(null, all, sortRows(all, sort, label), sig)
  const next = (prev, all, sig = 's') => holdOrder(prev, all, sortRows(all, sort, label), sig)
  const order = (st) => heldRows(st).map((r) => r.key)

  it('follows the fresh order while the data is the same', () => {
    const st = start(ROWS)
    expect(order(st)).toEqual(sortRows(ROWS, sort, label).map((x) => x.membership_id + ':' + x.namespace))
    expect(next(st, ROWS)).toBeTruthy()
    expect(next(st, ROWS).held).toBe(false)
  })

  it('a row that changes keeps its index, and is marked changed (a fresh sort would move it)', () => {
    const bySort = { key: 'access', direction: 'asc' }
    const first = [row('a', 'n', 'write'), row('b', 'n', 'read'), row('c', 'n', 'none')]
    const s0 = holdOrder(null, first, sortRows(first, bySort, label), 'x')
    expect(order(s0)).toEqual(['m-c:n', 'm-b:n', 'm-a:n'])
    // c now has write: sorted fresh it would come last
    const after = [row('a', 'n', 'write'), row('b', 'n', 'read'), row('c', 'n', 'write')]
    expect(sortRows(after, bySort, label)[0].username).toBe('b')
    const s1 = holdOrder(s0, after, sortRows(after, bySort, label), 'x')
    expect(order(s1)).toEqual(['m-c:n', 'm-b:n', 'm-a:n'])
    expect(heldRows(s1)[0]).toMatchObject({ mark: 'changed', x: { access: 'write' } })
    expect(heldRows(s1)[1].mark).toBe('')
  })

  it('a row that is gone stays, marked removed, with the row it had', () => {
    const s0 = start(ROWS)
    const after = ROWS.filter((x) => x.username !== 'cy')
    const s1 = next(s0, after)
    expect(order(s1)).toEqual(order(s0))
    const gone = heldRows(s1).find((r) => r.key === 'm-cy:orders')
    expect(gone).toMatchObject({ mark: 'removed', x: { username: 'cy', access: 'read' } })
  })

  it('a new row comes at the end; the hold lasts over several answers', () => {
    const s0 = start(ROWS)
    const added = [...ROWS, row('aa', 'orders', 'read')]
    const s1 = next(s0, added)
    expect(order(s1).at(-1)).toBe('m-aa:orders')
    // marked New, so the page scrolls to it (F3 of the review)
    expect(heldRows(s1).at(-1).mark).toBe('new')
    const s2 = next(s1, added.filter((x) => x.username !== 'cy'))
    expect(order(s2).slice(0, -1)).toEqual(order(s0))
    expect(heldRows(s2).find((r) => r.key === 'm-cy:orders').mark).toBe('removed')
  })

  it('a change of the filters or the sort ends the hold: the removed row is gone, the order is fresh', () => {
    const s0 = start(ROWS)
    const after = ROWS.filter((x) => x.username !== 'cy')
    const s1 = next(s0, after)
    const s2 = next(s1, after, 'another sort')
    expect(s2.held).toBe(false)
    expect(order(s2)).not.toContain('m-cy:orders')
  })

  it('a row that is removed and then granted again loses the Removed mark (F11a)', () => {
    const s0 = start(ROWS)
    const s1 = next(s0, ROWS.filter((x) => x.username !== 'cy'))
    expect(heldRows(s1).find((r) => r.key === 'm-cy:orders').mark).toBe('removed')
    const s2 = next(s1, [...ROWS])
    expect(heldRows(s2).find((r) => r.key === 'm-cy:orders').mark).toBe('')
  })

  it('an empty first answer starts no hold: the rows of the next answer come in their sorted order (F11b)', () => {
    const s0 = start([])
    const s1 = next(s0, ROWS)
    expect(s1.held).toBe(false)
    expect(order(s1)).toEqual(sortRows(ROWS, sort, label).map((x) => x.membership_id + ':' + x.namespace))
    expect(heldRows(s1).every((r) => r.mark === '')).toBe(true)
  })

  it('gen changes only with the filters or the sort, so a hold\'s words never show in the next (F1)', () => {
    const s0 = start(ROWS)
    const s1 = next(s0, ROWS.filter((x) => x.username !== 'cy'))
    expect(s1.gen).toBe(s0.gen)
    const s2 = next(s1, s1.all, 'other')
    expect(s2.gen).toBe(s0.gen + 1)
    const s3 = next(s2, s2.all, 's')
    expect(s3.gen).toBe(s0.gen + 2)
  })

  it('a change that only moves last_used_at is not marked as changed', () => {
    const a = [row('a', 'n', 'read', { last_used_at: '2026-12-01T00:00:00Z' })]
    const s0 = start(a)
    const s1 = next(s0, [row('a', 'n', 'read', { last_used_at: '2026-12-02T00:00:00Z' })])
    expect(heldRows(s1)[0].mark).toBe('')
  })
})

describe('last used', () => {
  const now = Date.parse('2026-12-19T12:00:00Z')
  it('says never for no time, and how long ago for a time', () => {
    expect(agoWords(null, now)).toBe('never')
    expect(agoWords(undefined, now)).toBe('never')
    expect(agoWords('2026-12-19T11:59:50Z', now)).toBe('just now')
    expect(agoWords('2026-12-19T11:55:00Z', now)).toBe('5 minutes ago')
    expect(agoWords('2026-12-19T11:00:00Z', now)).toBe('1 hour ago')
    expect(agoWords('2026-12-17T12:00:00Z', now)).toBe('2 days ago')
    expect(agoWords('2026-09-19T12:00:00Z', now)).toBe('3 months ago')
  })
  it('the column shows only when a row carries the field, null or not', () => {
    expect(hasLastUsed([row('a', 'n', 'read')])).toBe(false)
    expect(hasLastUsed([row('a', 'n', 'read'), row('b', 'n', 'read', { last_used_at: null })])).toBe(true)
    expect(hasLastUsed(undefined)).toBe(false)
  })
})
