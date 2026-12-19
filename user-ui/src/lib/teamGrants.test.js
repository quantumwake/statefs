// The words about a team grant: where a grant comes from, and what a direct
// grant takes from an account that its team gives access to (RFC-0039
// example 4: dee loses post.decision).
import { describe, it, expect } from 'vitest'
import { directLoss, fromTeams, sourceWords } from './teamGrants'
import { effectiveGrants } from './allowedKinds'

const RULES = { everyone: ['post.comment'], by_grant: ['post.decision'] }
const row = (username, source, access, kinds = []) => ({ username, namespace: 'orders', membership_id: 'm-' + username, source, access, kinds })

describe('effectiveGrants', () => {
  it('a direct row wins, whole, and names the teams that it replaces', () => {
    const [g] = effectiveGrants([row('dee', 'reviewers', 'write', ['post.decision']), row('dee', 'direct', 'write', [])])
    expect(g).toMatchObject({ access: 'write', kinds: [], source: 'direct', teams: [], replaces: ['reviewers'] })
  })

  it('team rows add up: write if one has write, the kinds of the write rows', () => {
    const [g] = effectiveGrants([row('ana', 'readers', 'read'), row('ana', 'reviewers', 'write', ['post.decision']), row('ana', 'writers', 'write', ['post.decision', 'post.claim'])])
    expect(g).toMatchObject({ access: 'write', kinds: ['post.decision', 'post.claim'], source: 'readers, reviewers, writers', teams: ['readers', 'reviewers', 'writers'] })
    expect(effectiveGrants([row('ana', 'readers', 'read', ['post.claim'])])[0]).toMatchObject({ access: 'read', kinds: [] })
  })

  it('a list with no source is all direct', () => {
    expect(effectiveGrants([{ username: 'a', namespace: 'n', access: 'read' }])).toHaveLength(1)
    expect(effectiveGrants(undefined)).toEqual([])
  })

  it('keeps one row for each account and namespace', () => {
    const out = effectiveGrants([row('a', 'direct', 'read'), { ...row('a', 'direct', 'read'), namespace: 'other' }, row('b', 'reviewers', 'read')])
    expect(out.map((g) => g.username + g.namespace)).toEqual(['aorders', 'aother', 'borders'])
  })
})

describe('sourceWords', () => {
  it('says direct, the teams, or what a direct grant replaces', () => {
    expect(sourceWords({ source: 'direct', replaces: [] })).toBe('Direct')
    expect(sourceWords({ source: 'direct', replaces: ['reviewers'] })).toBe('Direct, replaces team reviewers')
    expect(sourceWords({ source: 'direct', replaces: ['a', 'b'] })).toBe('Direct, replaces teams a, b')
    expect(sourceWords({ source: 'reviewers', teams: ['reviewers'] })).toBe('Team reviewers')
    expect(sourceWords({ source: 'a, b', teams: ['a', 'b'] })).toBe('Teams a, b')
  })
})

describe('fromTeams', () => {
  it('reads only the team rows of the account', () => {
    const rows = [row('dee', 'direct', 'read'), row('dee', 'reviewers', 'write', ['post.decision']), row('eve', 'writers', 'write')]
    expect(fromTeams(rows, 'dee')).toEqual({ names: ['reviewers'], access: 'write', kinds: ['post.decision'] })
    expect(fromTeams(rows, 'fay')).toBeNull()
  })
})

describe('directLoss', () => {
  const team = { names: ['reviewers'], access: 'write', kinds: ['post.decision'] }

  it('example 4: write with no kinds loses the decisions', () => {
    const n = directLoss({ who: 'dee', team, access: 'write', kinds: [], rules: RULES })
    expect(n.lead).toBe('dee is in the team reviewers, which gives access here.')
    expect(n.text).toContain('dee can no longer approve requests.')
    expect(n.loses).toBe(true)
  })

  it('read loses the write access and the kinds', () => {
    const n = directLoss({ who: 'cy', team, access: 'read', kinds: [], rules: RULES })
    expect(n.text).toContain('cy can no longer write. cy can no longer approve requests.')
  })

  it('the same kinds change nothing; more access is a gain, not a loss', () => {
    expect(directLoss({ who: 'dee', team, access: 'write', kinds: ['post.decision'], rules: RULES })).toMatchObject({ text: expect.stringContaining('Nothing changes for dee now.'), loses: false })
    const gain = directLoss({ who: 'ben', team: { names: ['readers'], access: 'read', kinds: [] }, access: 'write', kinds: ['post.decision'], rules: RULES })
    expect(gain.text).toContain('ben can then write. ben can then approve requests.')
    expect(gain.loses).toBe(false)
  })

  it('a kind that the limits do not name has no effect; no limits, no kinds', () => {
    expect(directLoss({ who: 'dee', team, access: 'write', kinds: [], rules: { everyone: ['post.comment'], by_grant: [] } }).loses).toBe(false)
    expect(directLoss({ who: 'dee', team, access: 'write', kinds: [], rules: null }).loses).toBe(false)
  })

  it('names several teams, and says nothing when no team gives access', () => {
    expect(directLoss({ who: 'a', team: { ...team, names: ['x', 'y'] }, access: 'write', kinds: [], rules: RULES }).lead).toBe('a is in the teams x and y, which give access here.')
    expect(directLoss({ who: 'a', team: null, access: 'write', kinds: [], rules: RULES })).toBeNull()
  })
})
