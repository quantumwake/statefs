import { describe, it, expect } from 'vitest'
import { fullName, personName, shortName, personParts, memberOption, onBehalfOf, matchesMember, resolveMember, people, nameFor } from './people'

const ada = { username: 'acct-ada-1c5ad755302a', given_name: 'Ada', family_name: 'Lovelace', display_name: 'Ada Lovelace', email: 'ada@example.test', provider_username: 'ada', kind: 'person', is_admin: true }
const k2 = { username: 'acct-ada-2e45e485ce7f', email: 'ada2@example.test', provider_username: 'ada2', kind: 'person', is_admin: false }
const svc = { username: 'acme.ingest', kind: 'service', is_admin: false }
const bot = { username: 'ingest-bot', kind: 'agent', is_admin: false, sponsor: ada.username }

describe('personName: the one naming rule', () => {
  it('is the full name first', () => {
    expect(personName(ada)).toBe('Ada Lovelace')
    expect(personName({ username: 'u', given_name: 'Ana', email: 'a@x.test' })).toBe('Ana')
  })
  it('falls back to the email, then the username', () => {
    expect(personName(k2)).toBe('ada2@example.test')
    expect(personName(svc)).toBe('acme.ingest')
    expect(personName(null)).toBe('')
  })
  it('never names a person by the provider handle', () => {
    expect(personName({ username: 'acct-x', provider_username: 'x' })).toBe('acct-x')
  })
})

describe('fullName and shortName', () => {
  it('prefers the directory display name, else joins the parts', () => {
    expect(fullName({ display_name: 'K R', given_name: 'Ada' })).toBe('K R')
    expect(fullName({ given_name: 'Ada', family_name: 'L' })).toBe('Ada L')
    expect(fullName({})).toBe('')
  })
  it('shortens to first name and last initial', () => {
    expect(shortName(ada)).toBe('Ada L.')
    expect(shortName(k2)).toBe('ada2@example.test')
  })
})

describe('personParts: name, email, username without repeats', () => {
  it('shows all three for a named person', () => {
    expect(personParts(ada)).toEqual({ name: 'Ada Lovelace', email: 'ada@example.test', username: ada.username })
  })
  it('does not repeat the email when it is the name', () => {
    expect(personParts(k2)).toEqual({ name: 'ada2@example.test', email: '', username: k2.username })
  })
  it('does not repeat the username when it is the name', () => {
    expect(personParts(svc)).toEqual({ name: 'acme.ingest', email: '', username: '' })
  })
})

describe('memberOption: a select option', () => {
  it('values the username and labels the person', () => {
    expect(memberOption(ada)).toEqual({ value: ada.username, label: `Ada Lovelace · ada@example.test — ${ada.username}` })
    expect(memberOption(k2)).toEqual({ value: k2.username, label: `ada2@example.test — ${k2.username}` })
    expect(memberOption(svc)).toEqual({ value: 'acme.ingest', label: 'acme.ingest' })
  })
})

describe('onBehalfOf: a machine under its sponsor', () => {
  it('names the sponsor shortly', () => {
    expect(onBehalfOf(bot, [ada, bot])).toBe('on behalf of Ada L.')
  })
  it('falls back to the sponsor username when it is not listed', () => {
    expect(onBehalfOf(bot, [bot])).toBe(`on behalf of ${ada.username}`)
  })
  it('says nothing for a person or an unsponsored machine', () => {
    expect(onBehalfOf({ ...ada, sponsor: 'x' }, [])).toBe('')
    expect(onBehalfOf(svc, [])).toBe('')
  })
})

describe('matchesMember: search by name, email or username', () => {
  it('matches every name, the email, the username and the handle, ignoring case', () => {
    expect(matchesMember(ada, 'lovelace')).toBe(true)
    expect(matchesMember(ada, 'ADA L')).toBe(true)
    expect(matchesMember(k2, 'example.test')).toBe(true)
    expect(matchesMember(k2, 'ada2')).toBe(true)
    expect(matchesMember(k2, '2e45')).toBe(true)
    expect(matchesMember(svc, 'ada')).toBe(false)
    expect(matchesMember(svc, '  ')).toBe(true)
  })
})

describe('resolveMember: what a typed value grants to', () => {
  const list = [ada, k2, svc]
  it('takes an exact username', () => {
    expect(resolveMember(list, ' acme.ingest ')).toBe('acme.ingest')
  })
  it('resolves an email to its member, ignoring case', () => {
    expect(resolveMember(list, 'ADA2@example.test')).toBe(k2.username)
  })
  it('refuses what names nobody listed — the provider handle included', () => {
    expect(resolveMember(list, 'ada2')).toBe('')
    expect(resolveMember(list, 'nobody@example.test')).toBe('')
    expect(resolveMember(list, '')).toBe('')
    expect(resolveMember(undefined, 'x')).toBe('')
  })
  it('refuses an email two members share', () => {
    expect(resolveMember([k2, { ...k2, username: 'other' }], k2.email)).toBe('')
  })
})

describe('people: the listing merged with the graph', () => {
  it('keeps the graph rows (ids) for the seats the graph shows', () => {
    const own = { ...k2, id: 'm-k2', identity_id: 'i-k2' }
    const out = people([own], [ada, k2, svc])
    expect(out.map((m) => m.username)).toEqual([ada.username, k2.username, 'acme.ingest'])
    expect(out[1].id).toBe('m-k2')
    expect(out[0].id).toBeUndefined()
  })
  it('falls back to the graph when there is no listing', () => {
    const g = [{ ...ada, id: 'm1' }]
    expect(people(g, undefined)).toBe(g)
  })
  it('keeps a graph seat the listing left out', () => {
    expect(people([{ username: 'x', id: 'm' }], []).map((m) => m.username)).toEqual(['x'])
  })
})

describe('nameFor: a username as the person', () => {
  it('names a listed member and passes an unknown username through', () => {
    expect(nameFor([ada], ada.username)).toBe('Ada Lovelace')
    expect(nameFor([ada], 'ghost')).toBe('ghost')
  })
})
