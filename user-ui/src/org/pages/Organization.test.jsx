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
// The directory's graph: the tenant has no display name, and a list that is not read is empty.
const show = async ({ who = 'alice', people = PEOPLE, account = ACCOUNT, sso = true, routeId = '', routes = {} } = {}) => {
  if (sso) setIdToken('id-token')
  const calls = await login(who, { routes: { '/api/v1/cluster/namespaces?deleted=true': { namespaces: [], retention_days: 14 }, '/api/v1/account': account, [LEAVE]: {}, ...routes } })
  const ctx = { g: { tenant: { slug: 'acme', display_name: '' }, members: people }, gi: { members: people, people }, go: vi.fn(), routeId }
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

  it('a password sign-in does not know the name: the short name is not shown as the name', async () => {
    await show({ sso: false, routeId: 'name' })
    expect(await screen.findByText('Short name')).toBeTruthy()
    expect(within(li('name')).getAllByText('Name')).toHaveLength(1) // the title of the row only
  })

  it('administrators that home does not know are not told as none', async () => {
    await show({ people: [], routeId: 'role' })
    await screen.findByText('Set by')
    expect(within(li('role')).queryByText('Administrators')).toBeNull()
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
    expect((await screen.findByRole('alert')).textContent).toBe('You are the last administrator of acme. Make another member an administrator first.')
    expect(onLeft).not.toHaveBeenCalled()
    expect(press().disabled).toBe(false)
  })

  it('sponsored seats that home does not know are never told as none', async () => {
    await show({ people: [] })
    const d = await ask()
    expect(d.textContent).toContain('The agents and services that you sponsor here end too.')
  })

  it('an organization that the person made still counts: said only then', async () => {
    await show({ account: { ...ACCOUNT, tenants: [{ ...ACCOUNT.tenants[0], created_by_me: true }] } })
    expect((await ask()).textContent).toContain('You made this organization.')
    cleanup(); signOut(); clear()
    await show()
    expect((await ask()).textContent).not.toContain('You made this organization.')
  })

  it('two clicks send one request', async () => {
    const { left, onLeft } = await show()
    await ask(); type('acme')
    const b = press()
    fireEvent.click(b); fireEvent.keyDown(screen.getByPlaceholderText('acme'), { key: 'Enter' }); fireEvent.click(b)
    await waitFor(() => expect(onLeft).toHaveBeenCalled())
    expect(left()).toHaveLength(1)
    expect(onLeft).toHaveBeenCalledTimes(1)
  })

  it('the typed name does not stay after Cancel', async () => {
    await show()
    await ask(); type('acme')
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    fireEvent.click(screen.getByRole('button', { name: 'Leave…' }))
    expect((await screen.findByPlaceholderText('acme')).value).toBe('')
    expect(press().disabled).toBe(true)
  })

  it('a second try after a lost answer: "not a member" means that the person has left', async () => {
    const { onLeft } = await show({ routes: { [LEAVE]: { status: 404, body: { error: 'not a member of that tenant', code: 'not_a_member' } } } })
    await ask(); type('acme'); fireEvent.click(press())
    await waitFor(() => expect(onLeft).toHaveBeenCalledWith('acme'))
  })

  it('an answer for the person before does nothing to the next one', async () => {
    const { onLeft } = await show()
    await ask(); type('acme')
    const real = global.fetch
    let done
    global.fetch = vi.fn((url, init) => (init?.method === 'DELETE' ? new Promise((ok) => { done = () => ok({ ok: true, status: 204, json: async () => null }) }) : real(url, init)))
    fireEvent.click(press())
    signOut(); await login('bob')
    done(); await new Promise((r) => setTimeout(r, 30))
    expect(onLeft).not.toHaveBeenCalled()
  })

  it.each([
    ['a mapped organization where the account has a seat too', { account: { ...ACCOUNT, mapped_tenants: ['acme'] } }, /^Your identity provider gives you this seat/],
    ['an account with a seat elsewhere only', { account: { ...ACCOUNT, tenants: [{ slug: 'lab' }] } }, /^This organization is managed by an application/],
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
