import { describe, expect, it } from 'vitest'
import { check, claimItems, claimsToTags, formOf, matchesUser, tagsToClaims, toInput, ago, grantLabel, BLANK } from './users'

describe('claims as tags', () => {
  it('round-trips name=value', () => {
    const tags = claimsToTags({ team: 'core', agentid: 'a=1' })
    expect(tags).toEqual(['agentid=a=1', 'team=core'])
    expect(tagsToClaims(tags)).toEqual({ claims: { team: 'core', agentid: 'a=1' } })
  })

  it('refuses a tag without a name or an equals sign', () => {
    expect(tagsToClaims(['team']).error).toMatch(/name=value/)
    expect(tagsToClaims(['=x']).error).toMatch(/name=value/)
  })

  it('refuses a claim the provider sets itself', () => {
    expect(tagsToClaims(['sub=x']).error).toMatch(/sets "sub"/)
    expect(tagsToClaims(['email_verified=false']).error).toMatch(/email_verified/)
  })
})

describe('check', () => {
  const good = { ...BLANK, username: 'ana', email: 'ana@example.test', password: 'pw-012345' }

  it('accepts a good new user', () => expect(check(good, false)).toBe(''))

  it('needs a password for a new user, not for an edit', () => {
    expect(check({ ...good, password: '' }, false)).toMatch(/needs a password/)
    expect(check({ ...good, password: '' }, true)).toBe('')
  })

  it('holds a password to 8..72 bytes', () => {
    expect(check({ ...good, password: 'short' }, false)).toMatch(/8 to 72/)
    expect(check({ ...good, password: 'x'.repeat(73) }, true)).toMatch(/8 to 72/)
  })

  it('checks the username only for a new user', () => {
    expect(check({ ...good, username: '-bad' }, false)).toMatch(/username/)
    expect(check({ ...good, username: '-bad' }, true)).toBe('')
  })

  it('checks the email and the claims', () => {
    expect(check({ ...good, email: 'nope' }, false)).toMatch(/email/)
    expect(check({ ...good, claims: ['iss=x'] }, false)).toMatch(/iss/)
  })
})

describe('toInput', () => {
  it('trims, lowercases the username, folds the scope and drops an empty password', () => {
    const body = toInput({ ...BLANK, username: ' Ana ', email: ' ana@example.test ', scope: ' openid   statefs:demo:ana:active ',
      groups: ['g1', ' '], claims: ['team=core'] })
    expect(body).toEqual({ username: 'ana', email: 'ana@example.test', given_name: '', family_name: '', subject: '', firm: '',
      scope: 'openid statefs:demo:ana:active', groups: ['g1'], claims: { team: 'core' } })
    expect('password' in body).toBe(false)
  })

  it('keeps a password that was typed', () => {
    expect(toInput({ ...BLANK, password: 'pw-012345' }).password).toBe('pw-012345')
  })
})

describe('formOf', () => {
  it('starts an edit from the user, never with a password', () => {
    const form = formOf({ username: 'ana', email: 'a@x.test', groups: ['g'], claims: { team: 'core' } })
    expect(form.password).toBe('')
    expect(form.claims).toEqual(['team=core'])
    expect(form.groups).toEqual(['g'])
  })
})

it('matchesUser finds by username, email, name or sub', () => {
  const u = { username: 'ana', email: 'ana@example.test', given_name: 'Ana', family_name: 'Lima', sub: 'localdev-abc' }
  for (const q of ['', 'ANA', 'example', 'lima', 'localdev-a']) expect(matchesUser(u, q)).toBe(true)
  expect(matchesUser(u, 'bob')).toBe(false)
})

it('claimItems puts the standard claims first and shows times as dates', () => {
  const items = claimItems({ zeta: 'z', exp: 0, sub: 's', groups: ['a'] })
  expect(items.map((i) => i.label)).toEqual(['sub', 'groups', 'exp', 'zeta'])
  expect(items[1].value).toBe('["a"]')
  expect(items[2].value).toBe('0 (1970-01-01T00:00:00Z)')
})

it('ago and grantLabel', () => {
  const now = Date.parse('2026-12-05T12:00:00Z')
  expect(ago('2026-12-05T11:59:30Z', now)).toBe('30s ago')
  expect(ago('2026-12-05T10:00:00Z', now)).toBe('2h ago')
  expect(grantLabel('authorization_code')).toBe('Browser sign-in')
  expect(grantLabel('other')).toBe('other')
})
