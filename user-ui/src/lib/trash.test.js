import { describe, it, expect } from 'vitest'
import { trashOf, leftWords, due, mayRestore, deleteWords, backWords, refusedWords } from './trash'

const NONE = { status: 503, message: 'namespace trash not enabled' }
const row = (over) => ({ namespace: 'n-1', display_name: 'orders', deleted_at: '2026-12-01T00:00:00Z', days_left: 12, owner_membership_id: 'm-bob', ...over })

describe('trashOf', () => {
  it('reads the list and the days', () => {
    expect(trashOf({ data: { namespaces: [row()], retention_days: 30 } })).toEqual({ on: true, rows: [row()], days: 30 })
  })
  it('a directory that keeps nothing: 503; one that is too old: its ordinary list, which must not show as deleted', () => {
    expect(trashOf({ error: NONE }).on).toBe(false)
    expect(trashOf({ data: { namespaces: [{ namespace: 'n-live' }], page_cap: 1000 } })).toEqual({ on: false, rows: [], days: 0 })
    expect(trashOf({ data: { namespaces: [{ namespace: 'n-live' }], retention_days: 30 } }).rows).toEqual([])
  })
  it('nothing is known while it loads, and after another error', () => {
    expect(trashOf({}).on).toBeUndefined()
    expect(trashOf({ error: { status: 500 } }).on).toBeUndefined()
    // a proxy in front, while the directory restarts: it says nothing about the trash
    expect(trashOf({ error: { status: 503, message: 'HTTP 503' } }).on).toBeUndefined()
  })
})

it.each([[{ days_left: 12 }, '12 days left', false], [{ days_left: 1 }, 'Last day', false], [{ days_left: 0 }, 'Being removed', true], [{ purge_started: true }, 'Being removed', true]])('the days of %o: %s', (over, words, over1) => {
  expect(leftWords(row(over))).toBe(words)
  expect(due(row(over))).toBe(over1)
})

describe('mayRestore follows the rule of delete', () => {
  const claims = (...caps) => ({ membership: 'm-bob', caps })
  it.each([
    ['administrator with manage', claims('manage'), true, {}, true],
    ['administrator with read only', claims('read'), true, {}, false],
    ['administrator with own, of their own namespace', claims('own'), true, {}, true],
    ['administrator with own, of another one', claims('own'), true, { owner_membership_id: 'm-x' }, false],
    ['owner with own', claims('own'), false, {}, true],
    ['owner with manage: it includes own', claims('read', 'manage'), false, {}, true],
    ['administrator with manage, of another one', claims('manage'), true, { owner_membership_id: 'm-x' }, true],
    ['owner with read only', claims('read'), false, {}, false],
    ['sponsor with own, of an agent\'s namespace', claims('own'), false, { owner_membership_id: 'm-agent' }, true],
    ['a sign-in with no list of rights', { membership: 'm-bob' }, false, {}, true],
  ])('%s', (_n, c, admin, over, want) => expect(mayRestore(c, admin, row(over))).toBe(want))
})

describe('deleteWords says what is true for this directory', () => {
  const ns = { namespace: 'n-1', display_name: 'orders' }
  it('kept: for how long, and no "cannot be undone"', () => {
    const text = deleteWords(ns, { data: { namespaces: [], retention_days: 30 } })
    expect(text).toContain('Delete orders? It can be restored for 30 days')
    expect(text).not.toContain('cannot be undone')
    expect(deleteWords(ns, { data: { namespaces: [], retention_days: 1 } })).toContain('for 1 day,')
  })
  it('not kept: it cannot be undone', () => expect(deleteWords(ns, { error: NONE })).toContain('This cannot be undone.'))
  it('not known: it promises nothing', () => {
    expect(deleteWords(ns, { error: { status: 500 } })).toContain('do not count on it')
    expect(deleteWords(ns, {})).toContain('Home reads for how long')
  })
})

it('backWords: a namespace that was cordoned before says so', () => {
  expect(backWords({ cordoned: true }, 'orders')).toContain('nobody can write to it until it is uncordoned')
  expect(backWords({ cordoned: false }, 'orders')).toBe('orders is back, with its data and with the access that everyone had.')
})

it('refusedWords: a request that stopped because the person moved says that, not "no answer"', () => {
  expect(refusedWords({ status: 0, code: 'org_changed', message: 'you left acme' }, 'orders')).toBe('orders: you left acme')
})

it.each([[410, 'last day is over'], [404, 'not here any more'], [403, 'your sign-in may not'], [409, 'was not restored: moving'], [504, 'No answer came'], [undefined, 'No answer came']])('a refusal with %s', (status, words) => {
  expect(refusedWords(Object.assign(new Error('moving'), { status }), 'orders')).toContain(words)
})
