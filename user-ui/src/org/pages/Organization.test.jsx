// The Organization page: its values, who sets them, and Leave.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, within } from '@testing-library/react'
import { signOut, setIdToken } from '../../api'
import { clear } from '../../lib/cache'
import { login, wrap } from '../../test/directory'
import Organization from './Organization'

const PEOPLE = [
  { id: 'm-alice', username: 'alice', kind: 'person', is_admin: true, display_name: 'Alice Moreau' },
  { id: 'm-bob', username: 'bob', kind: 'person', display_name: 'Bob Stone' },
  { id: 'm-old', username: 'old', kind: 'person', is_admin: true, display_name: 'Old Admin', retired_at: '2026-12-01T00:00:00Z' },
  { id: 'm-scout', username: 'scout', kind: 'agent', sponsor: 'alice' },
  { id: 'm-other', username: 'other', kind: 'agent', sponsor: 'bob' },
]
const ACCOUNT = { signup: 'invite', tenants: [{ slug: 'acme', display_name: 'Acme Research', is_admin: true }], mapped_tenants: [] }
const LEAVE = '/api/v1/account/tenants/acme'
const show = async ({ who = 'alice', account = ACCOUNT, sso = true, routeId = '', routes = {} } = {}) => {
  if (sso) setIdToken('id-token')
  const calls = await login(who, { routes: { '/api/v1/cluster/namespaces?deleted=true': { namespaces: [], retention_days: 14 }, '/api/v1/account': account, [LEAVE]: {}, ...routes } })
  const ctx = { g: { tenant: { slug: 'acme', display_name: 'Acme Research' }, members: PEOPLE }, gi: { members: PEOPLE, people: PEOPLE }, go: vi.fn(), routeId }
  const onLeft = vi.fn()
  render(wrap(<Organization ctx={ctx} onLeft={onLeft} />))
  return { ctx, calls, onLeft, left: () => calls.filter(([m]) => m === 'DELETE') }
}
const open = async (name) => { const b = await screen.findByRole('button', { name: new RegExp('^' + name) }); fireEvent.click(b); return b }
const li = (id) => document.getElementById(`organization-${id}`)

beforeEach(() => { signOut(); clear(); window.history.replaceState(null, '', '/o/acme/organization') })
afterEach(cleanup)

describe('the values', () => {
  it('a closed row shows its value; an open one says who sets it', async () => {
    await show()
    expect(await screen.findByText('Kept for 14 days')).toBeTruthy()
    expect(within(li('name')).getByText('Acme Research · acme')).toBeTruthy()
    expect(within(li('role')).getByText('Administrator')).toBeTruthy()
    await open('Deleted namespaces')
    expect(within(li('deleted')).getByText('the operator')).toBeTruthy()
    await open('Your role')
    expect(within(li('role')).getByText('Alice Moreau')).toBeTruthy() // a retired administrator does not count
    expect(within(li('deleted')).getByText('14 days')).toBeTruthy() // the first row stays open
    fireEvent.click(screen.getByText('Show the deleted namespaces'))
    expect(window.location.pathname + window.location.search).toBe('/o/acme/namespaces?view=deleted')
  })

  it('a link opens one row', async () => {
    await show({ routeId: 'joining' })
    expect((await screen.findByRole('button', { name: /^How people join/ })).getAttribute('aria-expanded')).toBe('true')
    expect(screen.getByRole('button', { name: /^Name/ }).getAttribute('aria-expanded')).toBe('false')
  })

  it.each([['open', 'Open'], ['invite', 'By invitation'], ['closed', 'Closed']])('sign-up %s', async (signup, words) => {
    await show({ routeId: 'joining', account: { ...ACCOUNT, signup } })
    expect(await screen.findByText(words)).toBeTruthy()
    expect(within(li('joining')).getByText('the operator')).toBeTruthy()
  })

  it('a password sign-in has no account: no line on new accounts, and no call for it', async () => {
    const { calls } = await show({ routeId: 'joining', sso: false })
    await screen.findByText('Kept for 14 days')
    expect(screen.queryByText('New accounts')).toBeNull()
    expect(calls.some(([, p]) => p.startsWith('/api/v1/account'))).toBe(false)
  })

  it('the identity provider shows only when it seats people here', async () => {
    await show({ routeId: 'joining' })
    await screen.findByText('New accounts')
    expect(screen.queryByText(/^Your identity provider also seats/)).toBeNull()
    cleanup(); signOut(); clear()
    await show({ routeId: 'joining', account: { ...ACCOUNT, mapped_tenants: ['acme'] } })
    expect(await screen.findByText(/^Your identity provider also seats/)).toBeTruthy()
  })

  it('an administrator gets the ways to Invitations and Enrollment; a member does not', async () => {
    const { ctx } = await show({ routeId: 'joining' })
    fireEvent.click(await screen.findByText('Invitations'))
    fireEvent.click(screen.getByText('Enrollment'))
    expect(ctx.go.mock.calls).toEqual([['invitations'], ['enrollment']])
    cleanup(); signOut(); clear()
    await show({ who: 'bob', routeId: 'joining' })
    await screen.findByText('New accounts')
    expect(screen.queryByText('Enrollment')).toBeNull()
    expect(within(li('role')).getByText('Member')).toBeTruthy()
  })

  it('a directory that keeps nothing', async () => {
    await show({ routeId: 'deleted', routes: { '/api/v1/cluster/namespaces?deleted=true': { status: 503, body: { error: 'namespace trash not enabled' } } } })
    expect(await screen.findByText('Not kept')).toBeTruthy()
    expect(screen.getByText(/removes a namespace at once/)).toBeTruthy()
  })
})

describe('Leave', () => {
  const ask = async () => { await open('Leave this organization'); fireEvent.click(await screen.findByRole('button', { name: 'Leave…' })); return screen.findByRole('dialog') }
  const type = (v) => fireEvent.change(screen.getByPlaceholderText('acme'), { target: { value: v } })
  const press = () => screen.getByRole('button', { name: 'Leave' })

  it('names what ends, wants the short name, and then leaves', async () => {
    const { left, onLeft } = await show()
    const d = await ask()
    expect(d.textContent).toContain('1 seat that you sponsor ends too: scout.')
    expect(press().disabled).toBe(true)
    type('Acme Research'); expect(press().disabled).toBe(true)
    fireEvent.keyDown(screen.getByPlaceholderText('acme'), { key: 'Enter' })
    expect(left()).toEqual([])
    type('acme'); fireEvent.click(press())
    await waitFor(() => expect(onLeft).toHaveBeenCalledWith('acme'))
    expect(left()).toEqual([['DELETE', LEAVE, undefined]])
  })

  it('the last administrator is refused, stays, and reads why', async () => {
    const { onLeft } = await show({ routes: { [LEAVE]: { status: 409, body: { error: 'x', code: 'last_admin' } } } })
    await ask(); type('acme'); fireEvent.click(press())
    expect((await screen.findByRole('alert')).textContent).toBe('You are the last admin of acme — make someone else an admin first.')
    expect(onLeft).not.toHaveBeenCalled()
    expect(press().disabled).toBe(false)
  })

  it.each([
    ['a password sign-in', { sso: false }, /^You signed in with a password or a key\./],
    ['a seat from the identity provider', { account: { ...ACCOUNT, tenants: [], mapped_tenants: ['acme'] } }, /^Your identity provider gives you this seat/],
    ['an organization of an application', { account: { ...ACCOUNT, tenants: [] } }, /^This organization is managed by an application/],
    ['an account that cannot be read', { account: { status: 401, body: { error: 'expired' } } }, /^Home could not read your account/],
  ])('%s: no Leave, and the reason', async (_n, opts, why) => {
    await show(opts)
    await open('Leave this organization')
    expect(await screen.findByText(why)).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Leave…' })).toBeNull()
  })
})
