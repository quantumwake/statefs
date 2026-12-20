// memberList: the Members page's filters, counts, sort and tree.
import { describe, it, expect } from 'vitest'
import { filtersFrom, sortFrom, sponsorOf, parentOf, matches, chips, sponsored, sponsorOptions, compare, memberTree, sponsorChain, NO_FILTERS } from './memberList'

const M = [
  { username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau', created_at: '2026-01-01' },
  { username: 'bob', kind: 'person', email: 'bob@acme.example', created_at: '2026-01-02' },
  { username: 'scout', kind: 'agent', sponsor: 'alice', created_at: '2026-01-03' },
  { username: 'coder', kind: 'agent', sponsor: 'alice', created_at: '2026-01-03' },
  { username: 'sub', kind: 'agent', sponsor: 'coder', created_at: '2026-01-04' },
  { username: 'ingest', kind: 'service', sponsor: 'bob', created_at: '2026-01-05' },
  { username: 'etl', kind: 'service', created_at: '2026-01-06' },
  { username: 'app', kind: 'application', sponsor: 'gone', created_at: '2026-01-07' },
]
const f = (over = {}) => ({ ...NO_FILTERS, ...over })
const shape = (ns) => ns.map((n) => (n.children.length ? `${n.key}(${shape(n.children)})` : n.key)).join(',')

describe('the address', () => {
  it('keeps only known values', () => {
    expect(filtersFrom({ kind: 'robot', role: 'owner', sponsor: 'alice', q: 'x' })).toEqual({ kind: '', role: '', sponsor: 'alice', q: 'x' })
    expect(filtersFrom({ kind: 'application', role: 'member' })).toEqual({ kind: 'application', role: 'member', sponsor: '', q: '' })
    expect(sortFrom({ sort: 'size', dir: 'up' })).toEqual({ key: 'name', direction: 'asc' })
    expect(sortFrom({ sort: 'sponsored', dir: 'desc' })).toEqual({ key: 'sponsored', direction: 'desc' })
  })
})

describe('sponsorOf', () => {
  it('a person never sits under another seat; a seat that names itself has no sponsor', () => {
    expect(sponsorOf({ username: 'p', kind: 'person', sponsor: 'alice' })).toBe('')
    expect(sponsorOf({ username: 'x', kind: 'agent', sponsor: 'x' })).toBe('')
    expect(sponsorOf({ username: 'x', kind: 'service', sponsor: 'bob' })).toBe('bob')
  })

  it('an administrator is never hidden in a closed group: it is a top-level row', () => {
    const admin = { username: 'ops-bot', kind: 'agent', sponsor: 'alice', is_admin: true }
    expect(parentOf(admin)).toBe('')
    const all = [...M, admin]
    const { roots } = memberTree(all, f(), { key: 'name', direction: 'asc' })
    expect(roots.map((n) => n.key)).toContain('ops-bot')
    // its sponsor still counts it, and the sponsor filter still finds it
    expect(sponsorOf(admin)).toBe('alice')
    expect(sponsored(all).alice).toBe(3)
    expect(memberTree(all, f({ sponsor: 'alice' }), { key: 'name', direction: 'asc' }).rows.map((m) => m.username)).toContain('ops-bot')
  })
})

describe('matches and chips', () => {
  it('filters by kind, sponsor, role and text', () => {
    const names = (fl) => M.filter((m) => matches(m, fl)).map((m) => m.username)
    expect(names(f({ kind: 'person' }))).toEqual(['alice', 'bob'])
    expect(names(f({ sponsor: 'alice' }))).toEqual(['scout', 'coder'])
    expect(names(f({ role: 'admin' }))).toEqual(['alice'])
    expect(names(f({ role: 'member' })).length).toBe(7)
    expect(names(f({ q: 'acme' }))).toEqual(['bob'])
  })

  it('counts each chip under the other filters, and leaves out an empty chip unless it is chosen', () => {
    expect(chips(M, f(), 'kind').map((c) => `${c.key}:${c.count}`)).toEqual(['all:8', 'person:2', 'agent:3', 'service:2', 'application:1'])
    expect(chips(M, f({ role: 'admin' }), 'kind').map((c) => `${c.key}:${c.count}`)).toEqual(['all:1', 'person:1'])
    expect(chips(M, f({ role: 'admin', kind: 'agent' }), 'kind').map((c) => `${c.key}:${c.count}`)).toEqual(['all:1', 'person:1', 'agent:0'])
    expect(chips(M, f({ kind: 'agent' }), 'role').map((c) => `${c.key}:${c.count}`)).toEqual(['all:3', 'member:3'])
  })
})

describe('sponsors', () => {
  it('counts the seats each member sponsors, in the whole organization', () => {
    expect(sponsored(M)).toEqual({ alice: 2, coder: 1, bob: 1, gone: 1 })
  })

  it('offers every sponsor by name, and keeps a chosen one that sponsors nothing', () => {
    expect(sponsorOptions(M, f()).map((o) => o.label)).toEqual(['Every sponsor', 'Alice Moreau (2)', 'bob@acme.example (1)', 'coder (1)', 'gone (1)'])
    expect(sponsorOptions(M, f({ sponsor: 'etl' })).map((o) => o.value)).toContain('etl')
  })
})

describe('the sort', () => {
  it('sorts by the key, then by username, so equal rows never trade places', () => {
    const order = (sort) => [...M].sort(compare(sort, sponsored(M))).map((m) => m.username)
    expect(order({ key: 'seated', direction: 'asc' }).slice(2, 4)).toEqual(['coder', 'scout'])
    // the tie-break is by username, ascending, in both directions
    expect(order({ key: 'seated', direction: 'desc' }).slice(6, 8)).toEqual(['coder', 'scout'])
    expect(order({ key: 'kind', direction: 'asc' })).toEqual(['alice', 'bob', 'coder', 'scout', 'sub', 'etl', 'ingest', 'app'])
    expect(order({ key: 'sponsored', direction: 'desc' })[0]).toBe('alice')
  })
})

describe('people first (B4)', () => {
  it('a person sorts before every seat, by name and by any other key; sorted by kind, the kind decides', () => {
    const list = [{ username: 'zoe', kind: 'person', display_name: 'Zoe' }, { username: 'a-svc', kind: 'service' }, { username: 'amy', kind: 'person', display_name: 'Amy' }]
    const order = (sort) => [...list].sort(compare(sort)).map((m) => m.username)
    expect(order({ key: 'name', direction: 'asc' })).toEqual(['amy', 'zoe', 'a-svc'])
    expect(order({ key: 'name', direction: 'desc' })).toEqual(['zoe', 'amy', 'a-svc'])
    expect(order({ key: 'kind', direction: 'desc' })[0]).toBe('a-svc')
  })
})

describe('names that are words of JavaScript (B5)', () => {
  it('a member named constructor or __proto__ counts as any other', () => {
    const list = [{ username: 'constructor', kind: 'person' }, { username: '__proto__', kind: 'person' }, { username: 'b1', kind: 'agent', sponsor: 'constructor' }]
    const counts = sponsored(list)
    expect(counts.constructor).toBe(1)
    expect(counts.__proto__).toBeUndefined()
    expect(counts.toString).toBeUndefined()
    expect(sponsorOptions(list, f({ sponsor: '__proto__' })).map((o) => o.label)).toEqual(['Every sponsor', '__proto__ (0)', 'constructor (1)'])
    expect(memberTree(list, f({ sponsor: '__proto__' }), { key: 'name', direction: 'asc' }).rows).toEqual([])
  })
})

describe('memberTree', () => {
  it('puts each seat under its sponsor; a seat whose sponsor is not listed is top-level', () => {
    const { rows, roots } = memberTree(M, f(), { key: 'name', direction: 'asc' })
    expect(rows.length).toBe(8)
    expect(shape(roots)).toBe('alice(coder(sub),scout),bob(ingest),app,etl')
  })

  it('builds the tree from what the filters leave', () => {
    expect(shape(memberTree(M, f({ kind: 'agent' }), { key: 'name', direction: 'asc' }).roots)).toBe('coder(sub),scout')
    expect(shape(memberTree(M, f({ kind: 'person' }), { key: 'name', direction: 'asc' }).roots)).toBe('alice,bob')
  })

  it('a sponsor chain stops at a loop', () => {
    expect(sponsorChain(M, 'sub')).toEqual(['coder', 'alice'])
    expect(sponsorChain(M, 'alice')).toEqual([])
    const loop = [{ username: 'a', kind: 'agent', sponsor: 'b' }, { username: 'b', kind: 'agent', sponsor: 'a' }]
    expect(sponsorChain(loop, 'a')).toEqual(['b'])
  })
})
