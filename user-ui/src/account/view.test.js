import { describe, it, expect } from 'vitest'
import { accountView, role, leavable, quotaLeft, hasLeft, leaveError } from './view'
import { quotaWords } from './Account'

const account = (tenants = [], extra = {}) => ({ tenants, mapped_tenants: [], can_create: true, quota: { used: 0, limit: 3 }, signup: 'open', ...extra })

describe('which account screen a person sees', () => {
  it('a password or key session has no account to show', () => {
    expect(accountView({ hasAccount: false, account: null })).toBe('signin')
  })
  it('waits for the account answer', () => {
    expect(accountView({ hasAccount: true, account: null })).toBe('loading')
  })
  it('no organization: the create-or-join choice, never an automatic one', () => {
    expect(accountView({ hasAccount: true, account: account() })).toBe('choose')
  })
  it('organizations: the list first', () => {
    expect(accountView({ hasAccount: true, account: account([{ slug: 'acme' }]) })).toBe('list')
  })
  it('a tenant the trust file maps the token to counts as an organization', () => {
    expect(accountView({ hasAccount: true, account: account([], { mapped_tenants: ['ops'] }) })).toBe('list')
  })
  it('no account under invitation-only sign-up: the invitation is the way in', () => {
    expect(accountView({ hasAccount: true, account: account([], { exists: false, signup: 'invite', can_create: false }) })).toBe('invite')
  })
  it('no account under closed sign-up: says so', () => {
    expect(accountView({ hasAccount: true, account: account([], { exists: false, signup: 'closed', can_create: false }) })).toBe('closed')
  })
  it('an existing account under invite or closed: the ordinary screens', () => {
    expect(accountView({ hasAccount: true, account: account([], { exists: true, signup: 'invite' }) })).toBe('choose')
    expect(accountView({ hasAccount: true, account: account([{ slug: 'acme' }], { exists: true, signup: 'closed' }) })).toBe('list')
  })
  it('a mapped organization still shows to a person with no account', () => {
    expect(accountView({ hasAccount: true, account: account([], { exists: false, signup: 'invite', mapped_tenants: ['ops'] }) })).toBe('list')
  })
})

describe('the quota, said on the create path only', () => {
  it('counts what was created', () => {
    expect(quotaWords(account([], { quota: { used: 1, limit: 3 } }))).toBe('You have created 1 of 3 organizations — 2 left.')
  })
  it('says when the quota is used up', () => {
    expect(quotaWords(account([], { can_create: false, quota: { used: 3, limit: 3 } }))).toMatch(/the most your quota allows/)
  })
  it('counts for an existing account under closed or invite sign-up too', () => {
    expect(quotaWords(account([], { signup: 'closed', quota: { used: 1, limit: 3 } }))).toBe('You have created 1 of 3 organizations — 2 left.')
    expect(quotaWords(account([], { signup: 'invite', can_create: false, quota: { used: 3, limit: 3 } }))).toMatch(/the most your quota allows/)
  })
})

describe('the organization cards', () => {
  it('names how the person holds each one', () => {
    expect(role({ slug: 'a', is_admin: true })).toBe('admin')
    expect(role({ slug: 'b' })).toBe('member')
    expect(role({ slug: 'c', mapped: true, is_admin: true })).toBe('mapped')
  })
  it('leaveError: refused, not known, and hasLeft', () => {
    expect(leaveError({ status: 409, code: 'last_admin' }, 'acme')).toMatch(/^You are the last administrator of acme\./)
    for (const e of [new TypeError('Failed to fetch'), { status: 502, message: 'HTTP 502' }]) expect(leaveError(e, 'acme')).toMatch(/does not know if you left/)
    expect(leaveError({ status: 0, code: 'org_changed', message: 'you moved' }, 'acme')).toBe('you moved')
    expect(leaveError({ status: 401, message: 'expired' }, 'acme')).toBe('expired')
    expect(hasLeft({ code: 'not_a_member' })).toBe(true)
    expect(hasLeft({ code: 'last_admin' })).toBe(false)
  })

  it('offers to leave seats only, never a mapped tenant', () => {
    expect(leavable([{ slug: 'a' }, { slug: 'm', mapped: true }]).map((t) => t.slug)).toEqual(['a'])
    expect(leavable(undefined)).toEqual([])
  })
  it('counts the organizations left to create', () => {
    expect(quotaLeft(account([], { quota: { used: 1, limit: 3 } }))).toBe(2)
    expect(quotaLeft(account([], { quota: { used: 5, limit: 3 } }))).toBe(0)
    expect(quotaLeft({})).toBeNull()
  })
})
