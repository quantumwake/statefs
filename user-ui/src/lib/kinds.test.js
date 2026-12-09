import { describe, it, expect } from 'vitest'
import {
  channelScope, logScope, dataScope, scopeFor, kindOf, cleanTags, PURPOSES, ACCESS_CHOICES, everyoneGrants,
  canConvert, convertNeedsInsist, convertConfirmed, convertScope, countRows,
} from './kinds'

// PARLEY_SHARED is parley's own contract, copied from quantumwake/parley
// pkg/naming/naming.go (Shared.Scope):
//
//   s := store.Scope{"kind": string(KindConversation), "mode": string(ModeShared), "name": c.Name, "class": []string{"shared"}}
//   put(s, "description", c.Description)      // only when non-empty
//   if len(c.Tags) > 0 { s["tags"] = append([]string(nil), c.Tags...) }
//
// with KindConversation = "conversation" and ModeShared = "shared". Each
// case is a Shared{} literal and the scope parley writes for it.
const PARLEY_SHARED = [
  { in: { Name: 'design-review', Description: 'reviews of the v2 look', Tags: ['ui', 'review'] },
    out: { kind: 'conversation', mode: 'shared', class: ['shared'], name: 'design-review', description: 'reviews of the v2 look', tags: ['ui', 'review'] } },
  { in: { Name: 'general', Description: '', Tags: null },
    out: { kind: 'conversation', mode: 'shared', class: ['shared'], name: 'general' } },
  { in: { Name: 'product proposals', Description: 'what to build next', Tags: [] },
    out: { kind: 'conversation', mode: 'shared', class: ['shared'], name: 'product proposals', description: 'what to build next' } },
]

// parley's list filter (pkg/plugin/shared.go ListSharedRows).
const PARLEY_LIST_FILTER = { kind: 'conversation', mode: 'shared' }
const contains = (scope, filter) => Object.entries(filter).every(([k, v]) => scope[k] === v)

describe('channelScope: parley parity', () => {
  for (const c of PARLEY_SHARED) {
    it(`writes exactly parley's scope for ${JSON.stringify(c.in.Name)}`, () => {
      expect(channelScope({ name: c.in.Name, description: c.in.Description, tags: c.in.Tags })).toStrictEqual(c.out)
    })
  }
  it("is found by parley list's filter", () => {
    expect(contains(channelScope({ name: 'x' }), PARLEY_LIST_FILTER)).toBe(true)
  })
  it('drops blank tags and trims', () => {
    expect(channelScope({ name: ' ops ', description: '  ', tags: [' a ', '', '  '] })).toStrictEqual({ kind: 'conversation', mode: 'shared', name: 'ops', class: ['shared'], tags: ['a'] })
  })
})

describe('logScope and dataScope: exact keys', () => {
  it('labels an activity log', () => {
    expect(logScope({ records: 'agent', source: 'build-bot', tags: ['ci'] })).toStrictEqual({ kind: 'log', records: 'agent', source: 'build-bot', tags: ['ci'] })
    expect(logScope({ records: 'traces' })).toStrictEqual({ kind: 'log', records: 'traces' })
    expect(logScope({})).toStrictEqual({ kind: 'log', records: 'agent' })
  })
  it('labels data', () => {
    expect(dataScope({ description: 'trades', tags: ['eq'] })).toStrictEqual({ kind: 'data', description: 'trades', tags: ['eq'] })
    expect(dataScope({})).toStrictEqual({ kind: 'data' })
  })
  it('never writes a name label outside a channel', () => {
    expect(scopeFor('log', { name: 'n', records: 'app' })).not.toHaveProperty('name')
    expect(scopeFor('data', { name: 'n' })).not.toHaveProperty('name')
  })
  it('scopeFor picks the builder by purpose; unknown is data', () => {
    expect(scopeFor('channel', { name: 'c' }).mode).toBe('shared')
    expect(scopeFor('log', { records: 'app' }).kind).toBe('log')
    expect(scopeFor('nope', {}).kind).toBe('data')
  })
  it('cleanTags is [] for anything but an array', () => {
    expect(cleanTags(undefined)).toStrictEqual([])
  })
})

describe('PURPOSES', () => {
  it('lists the channel first, then the activity log, then data', () => {
    expect(PURPOSES.map((p) => p.id)).toStrictEqual(['channel', 'log', 'data'])
  })
})

describe('kindOf: the list badge', () => {
  it('a shared conversation is a channel', () => {
    expect(kindOf({ kind: 'conversation', mode: 'shared', name: 'x' })).toBe('channel')
  })
  it("parley's per-session agent log is an activity log", () => {
    expect(kindOf({ kind: 'conversation', mode: 'agent', session: 's', agent: 'a' })).toBe('log')
  })
  it('a log is an activity log', () => {
    expect(kindOf({ kind: 'log', records: 'app' })).toBe('log')
  })
  it('no kind, data, or anything else is data', () => {
    expect(kindOf(undefined)).toBe('data')
    expect(kindOf({})).toBe('data')
    expect(kindOf({ tags: ['x'] })).toBe('data')
    expect(kindOf({ kind: 'data' })).toBe('data')
    expect(kindOf({ kind: 'persona', name: 'p' })).toBe('data')
    expect(kindOf({ kind: 'conversation' })).toBe('data')
  })
})

describe('everyone in the organization', () => {
  const members = [{ username: 'me' }, { username: 'ana' }, { username: 'bot' }, {}]
  it('grants nothing by default', () => {
    expect(everyoneGrants(members, 'me', 'none')).toStrictEqual([])
  })
  it('grants read, or write (which implies read), to every other member', () => {
    expect(everyoneGrants(members, 'me', 'read')).toStrictEqual([{ username: 'ana', access: 'read' }, { username: 'bot', access: 'read' }])
    expect(everyoneGrants(members, 'me', 'write')).toStrictEqual([{ username: 'ana', access: 'write' }, { username: 'bot', access: 'write' }])
  })
  it('manage is shown but disabled until the server takes it', () => {
    const manage = ACCESS_CHOICES.find((c) => c.value === 'manage')
    expect(manage.disabled).toBe(true)
    expect(manage.hint).toMatch(/server change/)
    expect(everyoneGrants(members, 'me', 'manage')).toStrictEqual([])
  })
  it('offers none, read, read + write, manage in that order, none first', () => {
    expect(ACCESS_CHOICES.map((c) => c.value)).toStrictEqual(['none', 'read', 'write', 'manage'])
  })
})

describe('converting a data namespace into a channel', () => {
  const meta = { namespace: 'n1', display_name: 'trades', scope: { description: 'fills', tags: ['eq'] } }
  it('is offered for a named data namespace only', () => {
    expect(canConvert(meta)).toBe(true)
    expect(canConvert({ ...meta, scope: { kind: 'data' } })).toBe(true)
    expect(canConvert({ ...meta, display_name: '' })).toBe(false)
    expect(canConvert({ ...meta, scope: { kind: 'conversation', mode: 'shared' } })).toBe(false)
    expect(canConvert({ ...meta, scope: { kind: 'log' } })).toBe(false)
    expect(canConvert(null)).toBe(false)
  })
  it('an empty namespace converts with a plain confirm', () => {
    expect(convertNeedsInsist(0)).toBe(false)
    expect(convertConfirmed({ rows: 0, understood: false, typed: '', name: 'trades' })).toBe(true)
  })
  it('a namespace with rows, or rows not counted, needs the insist step', () => {
    expect(convertNeedsInsist(5)).toBe(true)
    expect(convertNeedsInsist(null)).toBe(true)
    expect(convertConfirmed({ rows: 5, understood: false, typed: 'trades', name: 'trades' })).toBe(false)
    expect(convertConfirmed({ rows: 5, understood: true, typed: 'trade', name: 'trades' })).toBe(false)
    expect(convertConfirmed({ rows: 5, understood: true, typed: 'trades', name: 'trades' })).toBe(true)
    expect(convertConfirmed({ rows: null, understood: true, typed: ' trades ', name: 'trades' })).toBe(true)
  })
  it("merges parley's channel labels and records the conversion", () => {
    const at = new Date('2026-11-30T12:00:00Z')
    expect(convertScope(meta, 0, at)).toStrictEqual({
      kind: 'conversation', mode: 'shared', class: ['shared'], name: 'trades', description: 'fills', tags: ['eq'],
      converted_from: 'data', converted_at: '2026-11-30T12:00:00.000Z', converted_rows: 0,
    })
    const out = convertScope({ ...meta, scope: { kind: 'data' } }, 42, at)
    expect(out.converted_from).toBe('data')
    expect(out.converted_rows).toBe(42)
    expect(convertScope(meta, null, at)).not.toHaveProperty('converted_rows')
  })
  it('reads the count out of the query answer', () => {
    expect(countRows({ columns: ['n'], rows: [[7]] })).toBe(7)
    expect(countRows({ columns: ['n'], rows: [['0']] })).toBe(0)
    expect(countRows({ rows: [] })).toBe(null)
    expect(countRows(null)).toBe(null)
  })
})
