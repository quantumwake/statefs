import { describe, it, expect } from 'vitest'
import { parse, orgPath } from './router'

describe('router', () => {
  it('parses the fixed routes', () => {
    expect(parse('/signin')).toEqual({ name: 'signin' })
    expect(parse('/signin/key')).toEqual({ name: 'signin', keys: true })
    expect(parse('/signin/key/')).toEqual({ name: 'signin', keys: true })
    expect(parse('/sso/callback')).toEqual({ name: 'callback' })
    expect(parse('/join')).toEqual({ name: 'join' })
    expect(parse('/account/')).toEqual({ name: 'account' })
    expect(parse('/')).toEqual({ name: 'home' })
    expect(parse('/nope')).toEqual({ name: 'home' })
  })

  it('parses an organization route, defaulting to the overview', () => {
    expect(parse('/o/acme')).toEqual({ name: 'org', org: 'acme', section: 'overview', id: '' })
    expect(parse('/o/acme/members')).toEqual({ name: 'org', org: 'acme', section: 'members', id: '' })
    expect(parse('/o/acme/namespaces/abc')).toEqual({ name: 'org', org: 'acme', section: 'namespaces', id: 'abc' })
  })

  it('round-trips orgPath', () => {
    const p = orgPath('a b', 'grants', 'x/y')
    expect(parse(p)).toEqual({ name: 'org', org: 'a b', section: 'grants', id: 'x/y' })
  })
})
