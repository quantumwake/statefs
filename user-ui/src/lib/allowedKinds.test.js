// The limits on posts (RFC-0035): the catalogue, the draft, and the words.
import { describe, it, expect } from 'vitest'
import * as K from './allowedKinds'

const RULES = { everyone: ['post.comment', 'post.claim'], by_grant: ['post.ask_merge', 'post.decision'] }

describe('the catalogue', () => {
  it('has the kinds of RFC-0035 §5, each in a group', () => {
    expect(K.CATALOGUE.map((k) => k.kind).sort()).toEqual([
      'meta.purpose', 'meta.summary', 'post.answer', 'post.artifact', 'post.ask_approval', 'post.ask_delete', 'post.ask_merge', 'post.ask_release', 'post.assessment',
      'post.claim', 'post.close', 'post.comment', 'post.decision', 'post.instruct', 'post.move', 'post.objective', 'post.question', 'post.report', 'post.request', 'post.status',
    ])
    expect(K.CATALOGUE.every((k) => K.GROUPS.some((g) => g.id === k.group) && k.does)).toBe(true)
  })

  it('has no jargon in its words', () => {
    const words = [...K.CATALOGUE.map((k) => k.does), ...K.GROUPS.map((g) => g.phrase), ...Object.values(K.choiceLabels(true)), ...Object.values(K.choiceLabels(false))].join(' ')
    expect(words).not.toMatch(/ticket|seat|namespace|grant|kind/i)
  })

  it('an unknown type has no plain words', () => {
    expect(K.labelOf('post.deploy')).toBe('')
    expect(K.labelOf('post.ask_merge')).toBe('Ask to merge')
  })
})

describe('the recommended choices for a channel', () => {
  it('are the lists of RFC-0035 §5, inside the limit of the server', () => {
    const rules = K.rulesFrom({ on: true, kinds: K.recommended() })
    expect(rules.by_grant).toEqual(['post.ask_approval', 'post.ask_merge', 'post.ask_release', 'post.ask_delete', 'post.instruct', 'post.decision'])
    expect(rules.everyone).toHaveLength(14)
    expect(K.rulesError(rules)).toBe('')
  })
})

describe('the record', () => {
  it('no field (no limits, or an older directory) is null; empty lists are limits', () => {
    expect(K.rulesOf({})).toBeNull()
    expect(K.rulesOf(null)).toBeNull()
    expect(K.rulesOf({ allowed_kinds: null })).toBeNull()
    expect(K.rulesOf({ allowed_kinds: { everyone: [], by_grant: null } })).toEqual({ everyone: [], by_grant: [] })
  })

  it('does not read the kind label of a namespace as a rule', () => {
    expect(K.rulesOf({ scope: { kind: 'conversation' } })).toBeNull()
    expect(K.placeWord({ kind: 'conversation', mode: 'shared' })).toBe('channel')
    expect(K.placeWord({ kind: 'conversation', mode: 'agent' })).toBe('log')
    expect(K.placeWord({ kind: 'log' })).toBe('log')
    expect(K.placeWord(undefined)).toBe('data store')
  })
})

describe('the draft', () => {
  it('goes from the rules and back to the same rules', () => {
    const own = { everyone: ['post.comment', 'app.x'], by_grant: ['post.decision'] }
    for (const channel of [true, false]) expect(K.sameRules(K.rulesFrom(K.draftOf(own, channel)), own)).toBe(true)
  })

  it('a channel shows each known type; another place shows only its own list', () => {
    expect(K.draftOf(RULES, true).kinds).toHaveLength(K.CATALOGUE.length)
    expect(K.draftOf(RULES, false).kinds.map((k) => k.kind)).toEqual([...RULES.everyone, ...RULES.by_grant])
    expect(K.draftOf(null, true)).toMatchObject({ on: false })
    expect(K.draftOf(null, false)).toEqual({ on: false, kinds: [] })
  })

  it('off = no rules; a new type starts with "only chosen accounts"', () => {
    expect(K.rulesFrom({ on: false, kinds: K.recommended() })).toBeNull()
    expect(K.rulesFrom(K.addKind({ on: true, kinds: [] }, 'post.deploy'))).toEqual({ everyone: [], by_grant: ['post.deploy'] })
  })

  it('checks a typed name as the server does', () => {
    expect(K.kindError('')).toBeTruthy()
    expect(K.kindError('post deploy')).toMatch(/only letters/)
    expect(K.kindError('post.decisiоn')).toMatch(/only letters/) // a Cyrillic o
    expect(K.kindError('k'.repeat(65))).toMatch(/64/)
    expect(K.kindError('k'.repeat(64))).toBe('')
    expect(K.kindError('a:b/c-d_e.1')).toBe('')
    expect(K.kindError('post.deploy', ['post.deploy'])).toMatch(/already/)
  })

  it('refuses more than 32 types in the two lists together', () => {
    const many = (n) => ({ everyone: Array.from({ length: 20 }, (_, i) => 'a' + i), by_grant: Array.from({ length: n - 20 }, (_, i) => 'b' + i) })
    expect(K.rulesError(many(32))).toBe('')
    expect(K.rulesError(many(33))).toMatch(/33.*32/)
  })
})

describe('the result sentence', () => {
  it('says who can post what, and what is refused', () => {
    expect(K.resultOf(RULES, { you: true, nobody: ['post.ask_delete'] })).toBe('Everyone can write comments and claim work. Only accounts that you choose can ask to merge and approve requests. Nobody can ask to delete. All other types of posts are refused.')
    expect(K.resultOf(RULES)).toContain('Only chosen accounts can')
  })

  it('a full group is one phrase, and a part of a group is not', () => {
    const work = ['post.request', 'post.claim', 'post.move', 'post.close']
    expect(K.phrases(work)).toEqual(['manage work'])
    expect(K.phrases(work.slice(1))).toEqual(['claim work', 'move work to the next step', 'close work'])
    expect(K.phrases(['post.deploy'])).toEqual(['post “post.deploy”'])
  })

  it('no limits and two empty lists are opposite', () => {
    expect(K.resultOf(null)).toBe('Everyone who can write here can post anything.')
    expect(K.resultOf({ everyone: [], by_grant: [] })).toBe('Nobody can post here.')
  })
})

describe('a change', () => {
  it('has a name: same, on, off, less, more', () => {
    const turned = { everyone: ['post.claim', 'post.comment'], by_grant: ['post.decision', 'post.ask_merge'] }
    expect(K.changeOf(RULES, turned)).toBe('same')
    expect(K.changeOf(null, null)).toBe('same')
    expect(K.changeOf(null, RULES)).toBe('on')
    expect(K.changeOf(RULES, null)).toBe('off')
    expect(K.changeOf(RULES, { ...RULES, everyone: ['post.comment'] })).toBe('less')
    expect(K.changeOf(RULES, { everyone: ['post.comment'], by_grant: [...RULES.by_grant, 'post.claim', 'post.new'] })).toBe('less')
    expect(K.changeOf(RULES, { ...RULES, everyone: [...RULES.everyone, 'post.answer'] })).toBe('more')
  })

  const people = [{ username: 'ann', is_admin: true }, { username: 'own', id: 'm1' }, { username: 'bob', id: 'm2' }]
  const grants = [{ username: 'coder', access: 'write', kinds: ['post.ask_merge'] }, { username: 'ann', access: 'write', kinds: ['post.decision'] }, { username: 'eve', access: 'read', kinds: [] }]
  const writers = K.writersOf({ owner_membership_id: 'm1' }, grants, people)

  it('the writers are the owner, the administrators and the write grants', () => {
    expect(writers).toEqual([{ username: 'ann', kinds: ['post.decision'] }, { username: 'own', kinds: [] }, { username: 'coder', kinds: ['post.ask_merge'] }])
  })

  it('a team gives a writer too, and a direct grant of the account replaces its teams', () => {
    const team = (username, source, access, kinds = []) => ({ username, namespace: 'n', source, access, kinds })
    const rows = [team('ben', 'writers', 'write'), team('cy', 'reviewers', 'write', ['post.decision']), team('dee', 'reviewers', 'write', ['post.decision']), team('dee', 'direct', 'write'), team('eve', 'readers', 'read')]
    expect(K.writersOf({}, rows, [])).toEqual([{ username: 'ben', kinds: [] }, { username: 'cy', kinds: ['post.decision'] }, { username: 'dee', kinds: [] }])
  })

  it('names the accounts that lose a type, and only these', () => {
    expect(K.losersOf(RULES, { everyone: RULES.everyone, by_grant: ['post.decision'] }, writers)).toEqual([{ usernames: ['coder'], loses: ['ask to merge'] }])
    // everyone → chosen accounts: an account that has the type already keeps it
    const tight = { everyone: ['post.comment'], by_grant: ['post.ask_merge', 'post.decision', 'post.claim'] }
    expect(K.losersOf(RULES, tight, [...writers, { username: 'has', kinds: ['post.claim'] }])).toEqual([{ usernames: ['ann', 'own', 'coder'], loses: ['claim work'] }])
    expect(K.losersOf(RULES, null, writers)).toEqual([])
  })

  it('when the limits go on, each writer also loses the other types', () => {
    const rows = K.losersOf(null, K.rulesFrom({ on: true, kinds: K.recommended() }), writers)
    expect(rows.flatMap((r) => r.usernames).sort()).toEqual(['ann', 'coder', 'own'])
    expect(rows.every((r) => r.loses.includes('post other types'))).toBe(true)
    expect(rows.find((r) => r.usernames.includes('coder')).loses).not.toContain('ask to merge')
  })
})

describe('one account', () => {
  const says = (over) => K.accountResult({ who: 'coder', access: 'write', rules: RULES, ...over })
  it('agrees with the rule of the directory (§4.2)', () => {
    expect(says({ kinds: ['post.ask_merge'] })).toBe('coder can read, write comments, claim work and ask to merge. coder cannot approve requests.')
    expect(says({})).toBe('coder can read, write comments and claim work. coder cannot ask to merge or approve requests.')
    expect(says({ access: 'read', kinds: ['post.ask_merge'] })).toBe('coder can read. coder cannot post.')
    expect(says({ rules: null })).toBe('coder can read and post anything.')
    expect(says({ rules: { everyone: [], by_grant: [] } })).toBe('coder can read. coder cannot post in this channel.')
  })

  it('the owner and an administrator write with no grant, but get no more types from a read grant', () => {
    expect(says({ access: 'read', always: true, kinds: ['post.ask_merge'] })).toBe('coder can read, write comments and claim work. coder cannot ask to merge or approve requests.')
  })

  it('a stored type that is not in the list has no effect, and is shown apart', () => {
    expect(K.moreKinds(RULES, ['post.ask_merge', 'post.ask_delete', 'post.comment'])).toEqual({ open: RULES.by_grant, idle: ['post.ask_delete', 'post.comment'] })
    expect(K.activeKinds(RULES, ['post.ask_delete'])).toEqual([])
    expect(K.moreKinds(null, ['post.ask_merge'])).toEqual({ open: [], idle: ['post.ask_merge'] })
    expect(K.moreKinds(RULES, undefined).idle).toEqual([])
  })

  it('warns only when an agent gets the kind for decisions now', () => {
    expect(K.approvesOwn('agent', [], ['post.decision'])).toBe(true)
    expect(K.approvesOwn('agent', ['post.decision'], ['post.decision'])).toBe(false)
    expect(K.approvesOwn('service', [], ['post.decision'])).toBe(false)
    expect(K.approvesOwn('agent', [], ['post.ask_merge'])).toBe(false)
  })
})

describe('the errors', () => {
  const e = (status, message) => Object.assign(new Error(message), { status })
  it('are in plain words; an older directory is not a missing channel', () => {
    expect(K.limitErrorWords(e(403, 'only a tenant administrator …'))).toMatch(/Only an administrator/)
    expect(K.limitErrorWords(e(409, 'x'), 'log')).toMatch(/This log is in the trash/)
    expect(K.limitErrorWords(e(404, 'namespace not pinned'))).toMatch(/not there any more/)
    expect(K.limitErrorWords(e(404, 'HTTP 404'))).toMatch(/Update it first/)
    expect(K.limitErrorWords(e(405, 'HTTP 405'))).toMatch(/Update it first/)
    expect(K.limitErrorWords(e(500, 'internal error'))).toMatch(/Try again/)
    expect(K.limitErrorWords(e(400, 'the kind "a b" …'))).toBe('the kind "a b" …')
  })
})
