import { describe, it, expect } from 'vitest'
import { credentialRefusal, refusalLine, expiryWords, providerSession } from './credentials'
import { ApiError } from '../api'

// The directory answers these codes in the JSON body of a 403
// (cluster/pkg/api/idtoken.go); the console must explain them, never show
// a bare 403.
const session = new ApiError('this session comes from an identity provider token, so it mints no durable credential', 403, 'identity_provider_session')
const only = new ApiError('this identity signs in only through its identity provider', 403, 'identity_provider_only')

describe('credentialRefusal', () => {
  it('explains a refused mint from an identity-provider sign-in, with the sign-in path for the person', () => {
    const r = credentialRefusal(session, { self: true })
    expect(r.lead).toMatch(/not available from this sign-in/i)
    expect(r.text).toMatch(/identity provider/)
    expect(r.path).toMatch(/statefs login --directory/)
    expect(r.path).toMatch(/--auth oidc/)
    expect(r.detail).toBe(session.message)
  })

  it('points an agent or a service at an enrollment URL', () => {
    expect(credentialRefusal(session, { kind: 'agent' }).path).toMatch(/enrollment URL/)
    expect(credentialRefusal(session, { kind: 'service' }).path).toMatch(/agent invitation/)
  })

  it('explains a member that signs in only through the provider', () => {
    const r = credentialRefusal(only, { kind: 'person' })
    expect(r.lead).toMatch(/only through the identity provider/)
    expect(r.path).toMatch(/statefs login/)
  })

  it('leaves every other error to the server message', () => {
    expect(credentialRefusal(new ApiError('tenant admin required', 403, ''))).toBeNull()
    expect(credentialRefusal(null)).toBeNull()
    expect(refusalLine(new ApiError('boom', 500, ''))).toBe('boom')
  })

  it('writes one log line for a refusal', () => {
    expect(refusalLine(session)).toMatch(/^Not available from this sign-in\. You signed in/)
  })
})

describe('expiryWords', () => {
  const now = Date.parse('2026-12-05T12:00:00Z')
  it('says how long a credential has left', () => {
    expect(expiryWords('2027-03-05T12:00:00Z', now)).toBe('expires in 90 days')
    expect(expiryWords('2026-12-06T12:00:00Z', now)).toBe('expires in 1 day')
    expect(expiryWords('2026-12-05T13:00:00Z', now)).toBe('expires today')
    expect(expiryWords('2026-12-04T12:00:00Z', now)).toBe('expired')
  })

  it('says nothing for a credential that never expires', () => {
    expect(expiryWords(null, now)).toBe('')
    expect(expiryWords('not a date', now)).toBe('')
  })
})

describe('providerSession', () => {
  it('is true only for an acting token from an identity-provider sign-in', () => {
    expect(providerSession({ via: 'id_token' })).toBe(true)
    expect(providerSession({ via: 'sponsored' })).toBe(false)
    expect(providerSession({})).toBe(false)
    expect(providerSession(null)).toBe(false)
  })
})
