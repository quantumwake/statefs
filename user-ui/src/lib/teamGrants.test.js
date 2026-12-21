// The words about a team grant: where a grant comes from, and what a direct
// grant takes from an account that its team gives access to (RFC-0039
// example 4: dee loses post.decision).
import { describe, it, expect } from 'vitest'
import { accessCounts, directLoss, keptRoutes, keptWords, noneItem, resultWords, sourceWords, teamHeadline, teamLine, underTeam } from './teamGrants'
import { noneKept, noneLine } from './access'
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

describe('sourceWords for a direct none', () => {
  it('names the teams it replaces, or says a team when only replaces_team is known', () => {
    expect(sourceWords({ source: 'direct', access: 'none', replaces: ['reviewers'] })).toBe('No-access grant \u00b7 overrides team reviewers')
    expect(sourceWords({ source: 'direct', access: 'none', replaces: [], replaces_team: true })).toBe('No-access grant \u00b7 overrides a team')
    // a none names the grant, so all the none rows read (and sort) alike
    expect(sourceWords({ source: 'direct', access: 'none', replaces: [] })).toBe('No-access grant')
  })
})

describe('sourceWords', () => {
  it('says direct, the teams, or what a direct grant replaces', () => {
    expect(sourceWords({ source: 'direct', replaces: [] })).toBe('Direct')
    expect(sourceWords({ source: 'direct', replaces: ['reviewers'] })).toBe('Direct \u00b7 replaces team reviewers')
    expect(sourceWords({ source: 'direct', replaces: ['a', 'b'] })).toBe('Direct \u00b7 replaces teams a, b')
    expect(sourceWords({ source: 'reviewers', teams: ['reviewers'] })).toBe('Team reviewers')
    expect(sourceWords({ source: 'a, b', teams: ['a', 'b'] })).toBe('Teams a, b')
  })
})

describe('underTeam', () => {
  it('is true when a team reaches the pair, from either side', () => {
    expect(underTeam({ source: 'direct', replaces: ['a'] })).toBe(true)
    expect(underTeam({ source: 'a', teams: ['a'] })).toBe(true)
    expect(underTeam({ source: 'direct', replaces: [], replaces_team: true })).toBe(true)
    expect(underTeam({ source: 'direct', replaces: [] })).toBe(false)
    expect(underTeam(undefined)).toBe(false)
  })
})

// directLoss compares what the seat has NOW (its row of the access view of the
// namespace) with what it has AFTER the direct grant.
describe('directLoss', () => {
  const team = { type: 'team', team: 'reviewers', access: 'write', kinds: ['post.decision'] }
  const item = (access, kinds, routes) => ({ effective: { access, kinds }, routes })
  const TICKET = ['post.comment', 'post.decision']
  const dee = item('write', TICKET, [team])
  const say = (over) => directLoss({ who: 'dee', item: dee, access: 'write', kinds: [], rules: RULES, ...over })

  it('example 4: dee has the decisions from the team; write with no kinds loses them', () => {
    const n = say({ item: item('write', ['post.comment'], [{ type: 'direct', access: 'write', kinds: [], replaced: false }, { ...team, replaced: true }]) })
    // the direct grant is the same as the one proposed: dee already lost the decisions
    expect(n.text).toContain('Nothing changes for dee now.')
    const first = say({})
    expect(first.lead).toBe('dee is in the team reviewers, which gives access here.')
    expect(first.text).toContain('dee can no longer approve requests.')
    expect(first.text).not.toContain('no longer write')
  })

  it('cy has a direct read over the team: no change is no loss; raised to write is a gain', () => {
    const cy = item('read', ['post.comment'], [{ type: 'direct', access: 'read', kinds: [], replaced: false }, { ...team, replaced: true }])
    expect(directLoss({ who: 'cy', item: cy, access: 'read', kinds: [], rules: RULES }).text).toBe('What you set for this member replaces what the team gives, all of it. Nothing changes for cy now.')
    const up = directLoss({ who: 'cy', item: cy, access: 'write', kinds: [], rules: RULES })
    expect(up.text).toContain('cy can then write.')
    expect(up.text).not.toContain('no longer')
  })

  it('an administrator keeps write whatever is chosen: only the kinds are lost (rule 1 and 2)', () => {
    const adm = item('write', TICKET, [{ type: 'admin', access: 'write' }, team])
    const n = directLoss({ who: 'adm', item: adm, access: 'read', kinds: [], rules: RULES })
    expect(n.text).toContain('adm can no longer approve requests.')
    expect(n.text).not.toContain('no longer write')
  })

  it('read takes the write too, for a seat with no standing', () => {
    expect(say({ access: 'read' }).text).toContain('dee can no longer write. dee can no longer approve requests.')
  })

  it('the same kinds change nothing', () => {
    expect(say({ kinds: ['post.decision'] }).text).toContain('Nothing changes for dee now.')
  })

  it('a team that gives read and a write with a kind is a gain, not a loss', () => {
    const ben = item('read', ['post.comment'], [{ type: 'team', team: 'readers', access: 'read', kinds: [] }])
    const n = directLoss({ who: 'ben', item: ben, access: 'write', kinds: ['post.decision'], rules: RULES })
    expect(n.text).toContain('ben can then write. ben can then approve requests.')
  })

  it('a kind that the limits do not name has no effect; no limits, no kinds', () => {
    expect(say({ rules: { everyone: ['post.comment'], by_grant: [] } }).text).toContain('Nothing changes')
    expect(say({ rules: null }).text).toContain('Nothing changes')
  })

  it('names several teams, and says nothing with no team, no row, or an older directory', () => {
    const two = item('write', TICKET, [team, { ...team, team: 'ops' }])
    expect(say({ item: two }).lead).toBe('dee is in the teams ops and reviewers, which give access here.')
    expect(say({ item: item('write', TICKET, [{ type: 'direct', access: 'write' }]) })).toBeNull()
    expect(say({ item: undefined })).toBeNull()
    expect(say({ item: null })).toBeNull()
  })
})

describe('directLoss: what a direct grant keeps and gives', () => {
  const team = { type: 'team', team: 'reviewers', access: 'write', kinds: [] }
  it('a sponsorship with write is kept: a direct read takes no write away', () => {
    const item = { effective: { access: 'write', kinds: null }, routes: [{ type: 'sponsor', via: 'bot', access: 'write' }, team] }
    expect(directLoss({ who: 'x', item, access: 'read', kinds: [], rules: null }).text).not.toMatch(/no longer write/)
  })
  it('a sponsorship with read keeps read: a read grant over a write team loses the write', () => {
    const item = { effective: { access: 'write', kinds: null }, routes: [{ type: 'sponsor', via: 'bot', access: 'read' }, team] }
    expect(directLoss({ who: 'x', item, access: 'read', kinds: [], rules: null }).text).toMatch(/x can no longer write\./)
  })
  it('a seat with a direct none has no access now: a read grant gives read', () => {
    const item = { effective: { access: '', kinds: null }, routes: [{ type: 'direct', access: 'none' }, { ...team, replaced: true }] }
    expect(directLoss({ who: 'x', item, access: 'read', kinds: [], rules: null }).text).toMatch(/x can then read\./)
  })
})

describe('what a team shows', () => {
  const team = { name: 'reviewers', seats: ['carol', 'coder'], grants: [{ namespace: 'n1', access: 'write' }, { namespace: 'n2', access: 'write' }, { namespace: 'n3', access: 'read' }] }
  const nsName = (n) => ({ n1: 'release-notes', n2: 'bob-talk', n3: 'trades' })[n]

  it('counts the grants by access', () => {
    expect(accessCounts(team)).toEqual({ write: 2, read: 1 })
    expect(accessCounts({})).toEqual({ write: 0, read: 0 })
  })

  it('says the seats and the namespaces by name, three at most, then a count', () => {
    expect(teamLine(team, (u) => u, nsName)).toBe('2 members: carol, coder · 3 namespaces: release-notes, bob-talk, trades')
    const big = { seats: ['a', 'b', 'c', 'd', 'e'], grants: [{ namespace: 'n1' }] }
    expect(teamLine(big, (u) => u, nsName)).toBe('5 members: a, b, c +2 · 1 namespace: release-notes')
  })

  it('says so for a team with no seat or no grant, and for a team the directory sent bare', () => {
    expect(teamLine({ seats: [], grants: [] }, (u) => u, nsName)).toBe('No members · No namespaces')
    expect(teamLine({}, (u) => u, nsName)).toBe('No members · No namespaces')
  })

  it('has a headline with the day when there is one', () => {
    expect(teamHeadline(team, '12/17/2026')).toBe('2 members · 3 namespaces · made 12/17/2026')
    expect(teamHeadline({ seats: ['a'], grants: [] }, '')).toBe('1 member · 0 namespaces')
  })
})

// The revoke of a direct none, from the grants list (the access views do not list a seat that reaches nothing).
describe('noneItem and the result of revoking a direct none', () => {
  const rows = [
    { username: 'kay', namespace: 'orders', membership_id: 'm-kay', source: 'direct', access: 'none', kinds: [], replaces_team: true },
    { username: 'kay', namespace: 'orders', membership_id: 'm-kay', source: 'reviewers', access: 'write', kinds: [] },
  ]
  it('the seat gets what the team gives, the biggest step up', () => {
    expect(resultWords('kay', noneItem(rows), { type: 'revoke' })).toBe('kay gets write access through team reviewers (more than now).')
  })
  it('a read team gives read', () => {
    const read = rows.map((r) => (r.source === 'reviewers' ? { ...r, access: 'read' } : r))
    expect(resultWords('kay', noneItem(read), { type: 'revoke' })).toBe('kay gets read access through team reviewers (more than now).')
  })
  it('no team row: the revoke gives nothing', () => {
    expect(resultWords('kay', noneItem(rows.slice(0, 1)), { type: 'revoke' })).toBe('kay has no access, and still has none.')
  })
  it('a kept route (administrator) means the seat keeps what it has, and the team adds to the words', () => {
    const kept = keptRoutes({ id: 'm-kay', is_admin: true }, { owner_membership_id: 'm-bob', display_name: 'orders' }, [])
    expect(resultWords('kay', noneItem(rows, kept), { type: 'revoke' })).toBe('kay keeps write access through team reviewers and administrator rights.')
  })
  it('says that kinds of posts are not compared when a team write carries kinds', () => {
    const kinds = rows.map((r) => (r.source === 'reviewers' ? { ...r, kinds: ['post.decision'] } : r))
    expect(resultWords('kay', noneItem(kinds), { type: 'revoke' })).toBe('kay gets write access through team reviewers (more than now, kinds of posts not compared).')
    const kept = keptRoutes({ id: 'm-kay', is_admin: true }, { display_name: 'o', owner_membership_id: 'm-bob' }, [])
    expect(resultWords('kay', noneItem(kinds, kept), { type: 'revoke' })).toContain('(kinds of posts not compared).')
  })
  it('a sponsor route is at least read: the words say the console cannot see more', () => {
    const meta = { owner_membership_id: 'm-bot', display_name: 'o' }
    const kept = keptRoutes({ id: 'm-kay', username: 'kay' }, meta, [{ id: 'm-bot', sponsor: 'kay' }])
    expect(kept).toEqual([{ type: 'sponsor', access: 'read', atLeast: true, replaced: false }])
    expect(resultWords('kay', noneItem(rows.slice(0, 1), kept), { type: 'revoke' })).toBe('kay keeps read access through sponsorship. A sponsor may have more access than the console can see.')
  })
  it('keptRoutes: an open namespace and the owner; null when the record or the member is not known', () => {
    expect(keptRoutes({ id: 'm-kay' }, { display_name: 'o' }, []).map((r) => r.type)).toEqual(['operator_pin'])
    expect(keptRoutes({ id: 'm-kay' }, { display_name: 'o', owner_membership_id: 'm-kay' }, []).map((r) => r.type)).toEqual(['owner'])
    expect(keptRoutes({ id: 'm-kay' }, { namespace: 'orders' }, [])).toBeNull()
    expect(keptRoutes(undefined, { display_name: 'o' }, [])).toBeNull()
  })
})

describe('the words for a direct none', () => {
  it('noneLine names the teams that the none replaces', () => {
    expect(noneLine({ replaces: ['reviewers'] })).toBe('No access: a direct none over team reviewers')
    expect(noneLine({ replaces: ['a', 'b'] })).toBe('No access: a direct none over teams a, b')
    expect(noneLine({ replaces: [], replaces_team: true })).toBe('No access: a direct none over a team')
    expect(noneLine({ replaces: [] })).toBe('No access: a direct none')
  })
  it('noneKept: an administrator, an owner and a sponsor keep access; a plain seat does not', () => {
    const meta = { owner_membership_id: 'm-bob', display_name: 'o' }
    expect(noneKept('Adm', { is_admin: true }, meta, [])).toBe('Adm keeps write access through administrator rights. What the teams give does not count.')
    expect(noneKept('Bob', { id: 'm-bob' }, meta, [])).toBe('Bob keeps write access through ownership. What the teams give does not count.')
    expect(noneKept('Kay', { id: 'm-kay', username: 'kay' }, { owner_membership_id: 'm-bot' }, [{ id: 'm-bot', sponsor: 'kay' }])).toBe('Kay keeps at least read access through sponsorship. What the teams give does not count.')
    expect(noneKept('Dee', { id: 'm-dee' }, meta, [])).toBe('')
  })
})

describe('keptWords and keptRoutes (re-check N2, N8, write first)', () => {
  const meta = { namespace: 'n', display_name: 'n', owner_membership_id: 'm-bob' }
  it('a write route leads: an administrator who also sponsors the owner still writes', () => {
    expect(keptWords([{ type: 'sponsor', access: 'read', atLeast: true }, { type: 'admin', access: 'write' }])).toBe('still writes as administrator')
  })
  it('a sponsor at least reads (with sponsor_access own it acts as the owner)', () => {
    expect(keptWords([{ type: 'sponsor', access: 'read', atLeast: true }])).toBe('still at least reads as sponsor of the owner')
  })
  it('an administrator keeps write even when the record of the namespace did not load', () => {
    expect(keptRoutes({ username: 'kay', is_admin: true }, { namespace: 'n' }, [])).toEqual([{ type: 'admin', access: 'write', replaced: false }])
    expect(keptRoutes({ username: 'kay' }, { namespace: 'n' }, [])).toBeNull()
    expect(keptRoutes({ username: 'kay', id: 'm-kay' }, meta, [])).toEqual([])
  })
})
