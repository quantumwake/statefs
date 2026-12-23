// Add a member: an agent or a service is sponsored by the person who seats it.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, act } from '@testing-library/react'
import { signOut } from '../../api'
import { login, wrap } from '../../test/directory'
import { SeatMemberDialog } from './dialogs'

const PATH = '/api/v1/tenant/members'
const show = async (answer) => {
  const calls = await login('alice', { routes: { [PATH]: answer ?? (({ body }) => ({ username: body.username, member: { username: body.username, ...(body.sponsor ? { sponsor: 'alice' } : {}) } })) } })
  const f = { onClose: vi.fn(), onDone: vi.fn(), log: vi.fn() }
  const el = (open) => wrap(<SeatMemberDialog open={open} {...f} />)
  const { rerender } = render(el(true))
  return { ...f, sent: () => calls.filter(([m, p]) => m === 'POST' && p === PATH).map(([, , b]) => b), reopen: async () => { rerender(el(false)); await act(async () => { await new Promise((r) => setTimeout(r, 50)) }); rerender(el(true)) } }
}
const kind = (value) => fireEvent.change(screen.getByRole('combobox'), { target: { value } })
const name = (value) => fireEvent.change(screen.getByPlaceholderText('bob'), { target: { value } })
const toggle = () => screen.queryByRole('switch', { name: /Sponsored by me/ }) || screen.queryByRole('checkbox', { name: /Sponsored by me/ })
const seat = () => fireEvent.click(screen.getByRole('button', { name: 'Add' }))

beforeEach(() => signOut())
afterEach(() => { cleanup(); vi.restoreAllMocks() })

describe('Sponsored by me', () => {
  it.each(['agent', 'service'])('is on for a new %s, and the directory gets "me"', async (k) => {
    const d = await show()
    name('scout'); kind(k)
    expect(toggle()).toBeTruthy()
    expect(screen.getByText(/^The seat ends when you leave this organization\./)).toBeTruthy()
    seat()
    await waitFor(() => expect(d.onClose).toHaveBeenCalled())
    expect(d.sent()).toEqual([{ username: 'scout', kind: k, password: '', is_admin: false, sponsor: 'me' }])
    expect(d.log).toHaveBeenCalledWith('scout added, sponsored by you')
    expect(d.onDone).toHaveBeenCalledTimes(1)
  })

  it('off: no sponsor is sent, and the dialog says what that means', async () => {
    const d = await show()
    name('scout'); kind('agent')
    fireEvent.click(toggle())
    expect(screen.getByText(/^The seat has no sponsor\. It stays when you leave/)).toBeTruthy()
    seat()
    await waitFor(() => expect(d.onClose).toHaveBeenCalled())
    expect(d.sent()[0]).not.toHaveProperty('sponsor')
    expect(d.log).toHaveBeenCalledWith('scout added')
  })

  it('a person has no such choice, also after a look at another kind', async () => {
    const d = await show()
    name('eve'); kind('agent'); kind('person')
    expect(toggle()).toBeNull()
    seat()
    await waitFor(() => expect(d.onClose).toHaveBeenCalled())
    expect(d.sent()[0]).not.toHaveProperty('sponsor')
  })

  it('the 7 days come from the answer: before it nothing claims them, and without them the window closes', async () => {
    const seated = (sponsor_signin) => ({ username: 'scout', member: { username: 'scout', sponsor: 'alice', sponsor_signin } })
    const d = await show(seated(true))
    name('scout'); kind('agent')
    expect(screen.queryByText(/7 days/)).toBeNull()
    seat()
    expect((await screen.findByRole('alert')).textContent).toContain('It stops when you do not sign in for 7 days (the default), and works again when you sign in.')
    expect(screen.getByText('Added, sponsored by you')).toBeTruthy()
    expect(d.log).toHaveBeenCalledWith('scout added, sponsored by you')
    expect(d.onClose).not.toHaveBeenCalled()
    fireEvent.click(screen.getAllByRole('button', { name: /^Close/ }).at(-1))
    expect(d.onClose).toHaveBeenCalledTimes(1)
    cleanup()
    const plain = await show(seated(false))
    name('scout'); kind('agent'); seat()
    await waitFor(() => expect(plain.onClose).toHaveBeenCalled())
  })

  it.each([
    ['does not know the choice', { username: 'scout', member: { username: 'scout' } }],
    ['names another sponsor', { username: 'scout', member: { username: 'scout', sponsor: 'bob' } }],
  ])('a directory that %s: the dialog says that you do not sponsor the seat', async (_n, answer) => {
    const d = await show(answer)
    name('scout'); kind('agent'); seat()
    expect((await screen.findByRole('alert')).textContent).toContain('scout is added, but you do not sponsor it')
    expect(d.onClose).not.toHaveBeenCalled()
    expect(d.onDone).toHaveBeenCalledTimes(1) // the seat is there: the list is read again
    expect(d.log).toHaveBeenCalledWith('scout added with no sponsor')
    fireEvent.click(screen.getAllByRole('button', { name: /^Close/ }).at(-1))
    expect(d.onClose).toHaveBeenCalled()
    await d.reopen()
    expect((await screen.findByPlaceholderText('bob')).value).toBe('')
  })

  it('a name that exists: another name, or without the sponsor', async () => {
    const d = await show({ status: 409, body: { error: 'exists', code: 'identity_exists' } })
    name('scout'); kind('service'); seat()
    expect((await screen.findByRole('alert')).textContent).toBe('scout already exists — pick another name, or turn off Sponsored by me to add the one that exists.')
    expect(d.onDone).not.toHaveBeenCalled()
    fireEvent.click(toggle()); seat()
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('scout already exists — pick another name.'))
  })

  it('Cancel forgets what was typed: the next seat starts with the choice on', async () => {
    const d = await show()
    name('scout'); kind('agent'); fireEvent.click(toggle())
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(d.onClose).toHaveBeenCalled()
    await d.reopen()
    expect((await screen.findByPlaceholderText('bob')).value).toBe('')
    kind('agent')
    expect(screen.getByText(/^The seat ends when you leave/)).toBeTruthy()
  })
})

describe('Add, clicked twice', () => {
  it('sends one request, and the next open shows no old error', async () => {
    let n = 0
    const d = await show(({ body }) => (n++ === 0 ? { username: body.username, member: { username: body.username } } : { status: 409, body: { error: 'exists', code: 'identity_exists' } }))
    name('scout'); kind('service'); fireEvent.click(toggle())
    seat(); seat()
    await waitFor(() => expect(d.onClose).toHaveBeenCalled())
    await act(async () => { await new Promise((r) => setTimeout(r, 50)) })
    expect(d.sent()).toHaveLength(1)
    expect(d.onDone).toHaveBeenCalledTimes(1)
    await d.reopen()
    await screen.findByPlaceholderText('bob')
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('Add is off while the request runs, and on again after an error', async () => {
    let answer
    await show(() => new Promise((r) => { answer = r }))
    name('scout'); kind('agent')
    seat()
    await waitFor(() => expect(screen.getByRole('button', { name: 'Add' }).disabled).toBe(true))
    await act(async () => { answer({ status: 500, body: { error: 'the directory failed' } }) })
    await screen.findByRole('alert')
    expect(screen.getByRole('button', { name: 'Add' }).disabled).toBe(false)
  })
})
