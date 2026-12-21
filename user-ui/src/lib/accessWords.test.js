import { describe, it, expect } from 'vitest'
import { afterSentence, leaveWords, nounOf, othersSentence, rowWords, signedInCount, signedInWords, stopWords } from './accessWords'

const agent = { username: 'coder', kind: 'agent' }
const text = (x, m = agent, kept = []) => { const w = rowWords(x, m, kept); return `${w.access} · ${w.reason}` }

describe('rowWords', () => {
  it('says the access and the reason', () => {
    expect(text({ source: 'a', teams: ['a'], access: 'read' })).toBe('can read · through the team “a”')
    expect(text({ source: 'a, b', teams: ['a', 'b'], access: 'write' })).toBe('can write · through the teams “a” and “b”')
    expect(text({ source: 'direct', access: 'write' })).toBe('can write · set for this agent')
    expect(text({ source: 'direct', access: 'none', replaces: ['a'] }, { kind: 'person' })).toBe('no access · set for this person, instead of the team “a”')
    expect(text({ source: 'direct', access: 'read', replaces_team: true }, null)).toBe('can read · set for this member, instead of a team')
  })

  it('never says less than the member has: an administrator with a grant of none or read still writes', () => {
    const kept = [{ type: 'admin', access: 'write' }]
    expect(text({ source: 'direct', access: 'none' }, { kind: 'person' }, kept)).toBe('still writes as administrator · “no access” is set for this person')
    expect(text({ source: 'direct', access: 'read' }, { kind: 'person' }, kept)).toBe('still writes as administrator · “can read” is set for this person')
    expect(text({ source: 'direct', access: 'write' }, { kind: 'person' }, kept)).toBe('can write · set for this person')
    expect(text({ source: 'direct', access: 'none' }, agent, null)).toBe('no access · set for this agent') // not known
  })
})

it('afterSentence says when a sponsor may have more than the console sees', () => {
  const item = { routes: [{ type: 'sponsor', access: 'read', atLeast: true }] }
  expect(afterSentence({ who: 'bob', ns: 'x', item, choice: 'none', under: true })).toBe('bob can read, but not write to, x, through sponsorship. A sponsor may have more access than the console can see.')
  expect(afterSentence({ who: 'bob', ns: 'x', item: null, choice: 'none', under: true })).toBe('')
})

it('othersSentence: names up to two, then a number', () => {
  expect(othersSentence([])).toBe('')
  expect(othersSentence(['a', 'b'])).toBe('a and b keep the same access.')
  expect(othersSentence(['a', 'b', 'c'])).toBe('The other 3 members keep their access.')
})

it('leaveWords and stopWords count a loss of write apart, and only through this team', () => {
  const t = (team, access) => ({ type: 'team', team, access })
  const items = [
    { username: 'x', display_name: 'one', routes: [t('a', 'write'), t('b', 'read')], effective: { access: 'write' } },
    { username: 'y', display_name: 'two', routes: [t('b', 'write')], effective: { access: 'write' } },
    { username: 'w', display_name: 'four', routes: [t('a', 'read')], effective: { access: 'none' } }, // it had no access: it loses none
    { username: 'z', namespace: 'n-3', routes: [t('a', 'read')], effective: { access: 'read' } },
  ]
  expect(leaveWords({ who: 'Carol', member: { kind: 'person' }, team: 'a', items })).toBe('Changes only Carol. They lose 1 namespace: n-3. They lose the right to write in 1 namespace.')
  expect(stopWords({ team: 'a', items, nameOf: (u) => u })).toBe('Changes everyone in the team. 1 member loses it: z.')
})

it('signed in: members, not tokens', () => {
  expect(signedInCount({ a: 17, b: 1, c: 0 })).toBe(2)
  expect(signedInCount(undefined)).toBe(0)
  expect(signedInWords(17)).toBe('Signed in during the last 15 minutes')
  expect(signedInWords(0)).toBe('No sign-in during the last 15 minutes')
  expect(nounOf({ kind: 'service' })).toBe('service')
})
