// The window that gives access, when something changes under it: another
// namespace, a save that fails for one account, a record that cannot be read,
// a save that still runs after the window closed, a late answer to a search.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor, within, act } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { GrantDialog } from './GrantDialog'

const RULES = { everyone: ['post.comment'], by_grant: ['post.ask_merge', 'post.decision'] }
const PEOPLE = [
  { id: 'm-alice', username: 'alice', kind: 'person', is_admin: true },
  { id: 'm-bob', username: 'bob', kind: 'person' },
  { id: 'm-carol', username: 'carol', kind: 'person' },
  { id: 'm-dave', username: 'dave', kind: 'person' },
  { id: 'm-bot', username: 'bot', kind: 'agent', sponsor: 'carol' },
]
const SPACES = [
  { namespace: 'n-a', display_name: 'alpha', owner_membership_id: 'm-alice', scope: { kind: 'conversation', mode: 'shared', class: ['shared'] }, allowed_kinds: RULES },
  { namespace: 'n-b', display_name: 'beta', owner_membership_id: 'm-alice', scope: { kind: 'conversation', mode: 'shared', class: ['shared'] }, allowed_kinds: RULES },
  { namespace: 'n-c', display_name: 'gamma', owner_membership_id: 'm-bot', scope: { kind: 'conversation', mode: 'shared', class: ['shared'] } },
]
let grants, saved, refuse, metaFails, gate
const log = vi.fn()

function directory(who) {
  global.fetch = vi.fn(async (url, init = {}) => {
    const u = new URL(url, 'http://x')
    const body = init.body ? JSON.parse(init.body) : undefined
    const ok = (out) => ({ ok: true, status: 200, json: async () => out })
    const no = (status, error) => ({ ok: false, status, json: async () => ({ error }) })
    if (u.pathname === '/auth/token') return ok({ token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: who === 'alice', caps: ['read', 'write', 'own', 'manage'] } })
    if (u.pathname === '/api/v1/tenant/grants' && init.method === 'POST') {
      if (gate) await gate[body.username]
      if (refuse[body.username]) return no(500, refuse[body.username])
      saved.push(body)
      return ok({})
    }
    if (u.pathname === '/api/v1/tenant/grants') return ok({ grants })
    if (u.pathname === '/api/v1/cluster/namespaces') return ok({ namespaces: SPACES, page_cap: 1000, total: 2, counts: { all: 2, unclassified: 0, classes: [{ class: 'shared', count: 2 }] } })
    if (metaFails) return no(500, 'boom')
    const one = SPACES.find((n) => u.pathname === '/api/v1/cluster/namespaces/' + n.namespace)
    return one ? ok(one) : no(404, 'not found')
  })
}
const mount = async (who, target) => {
  directory(who)
  await api.login(who, 'x', 'acme')
  const f = { onClose: vi.fn(), onDone: vi.fn() }
  const el = (t) => <ThemeProvider theme={defaultTheme}><GrantDialog target={t} members={PEOPLE} log={log} {...f} /></ThemeProvider>
  const r = render(el({ kind: 'grant', username: '', ...target }))
  return { ...f, show: (t) => r.rerender(el(t)) }
}
const radio = (name) => screen.getByRole('radio', { name })
const steps = () => within(screen.getByRole('list', { name: 'Steps' })).getAllByRole('button').map((b) => b.textContent.replace(/^\d/, ''))

beforeEach(() => { signOut(); clear(); log.mockClear(); saved = []; refuse = {}; metaFails = false; gate = null; grants = [{ username: 'carol', namespace: 'n-a', access: 'write', kinds: ['post.ask_merge'] }] })
afterEach(cleanup)

describe('another namespace is chosen in the same window', () => {
  it('A -> B: the access and the types of A are not the start for B', async () => {
    await mount('alice', { username: 'carol', namespace: 'n-a', label: 'alpha' })
    await screen.findByText('Allow more types of posts for this account')
    expect(radio('Read and write').checked).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: /Namespace/ }))
    fireEvent.click(await screen.findByRole('button', { name: /^beta/ }))
    await screen.findByText('What can carol do in beta?')
    await waitFor(() => expect(screen.getByText(/Now:/).textContent).toMatch(/No access given/))
    // carol has nothing in beta: the window must start from that
    expect(radio('Read').checked).toBe(true)
  })

  it('A -> B: a save in B does not send the types that carol has in A', async () => {
    await mount('alice', { username: 'carol', namespace: 'n-a', label: 'alpha' })
    await screen.findByText('Allow more types of posts for this account')
    fireEvent.click(screen.getByRole('button', { name: /Namespace/ }))
    fireEvent.click(await screen.findByRole('button', { name: /^beta/ }))
    await waitFor(() => expect(screen.getByText(/Now:/).textContent).toMatch(/No access given/))
    fireEvent.click(radio('Read and write'))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(saved).toHaveLength(1))
    expect(saved[0]).toEqual({ username: 'carol', namespace: 'n-b', access: 'write' })
  })

  it('B -> A: the types that carol has in A are shown and are not removed by a save', async () => {
    await mount('alice', { username: 'carol', namespace: 'n-b', label: 'beta' })
    await waitFor(() => expect(screen.getByText(/Now:/).textContent).toMatch(/No access given/))
    fireEvent.click(screen.getByRole('button', { name: /Namespace/ }))
    fireEvent.click(await screen.findByRole('button', { name: /^alpha/ }))
    await waitFor(() => expect(screen.getByText(/Now:/).textContent).toMatch(/Read and write/))
    fireEvent.click(radio('Read and write'))
    expect(screen.getByRole('checkbox', { name: 'Ask to merge' }).getAttribute('aria-checked')).toBe('true')
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(saved).toHaveLength(1))
    expect('kinds' in saved[0]).toBe(false)
  })
})

describe('a save for two accounts where one fails', () => {
  it('the new try for the one that is left does not remove its stored types', async () => {
    refuse = { carol: 'try again' }
    await mount('alice', { namespace: 'n-a', label: 'alpha' })
    fireEvent.click(await screen.findByRole('checkbox', { name: /^carol,/ }))
    fireEvent.click(screen.getByRole('checkbox', { name: /^bob,/ }))
    fireEvent.click(screen.getByRole('button', { name: 'Next' }))
    await screen.findByText('What can these 2 accounts do in alpha?')
    fireEvent.click(radio('Read and write'))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await screen.findByText(/Saved for 1\. Not saved for carol/)
    await waitFor(() => expect(screen.getByRole('button', { name: 'Save' }).disabled).toBe(false))
    refuse = {}
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(saved).toHaveLength(2))
    expect('kinds' in saved[1]).toBe(false) // carol had post.ask_merge; nobody touched the types
  })
})

describe('the record of the namespace cannot be read', () => {
  it('does not start on "Read" for an account that has write, with words that say the types stay', async () => {
    metaFails = true
    await mount('alice', { username: 'carol', namespace: 'n-a', label: 'alpha' })
    await screen.findByText(/could not be read/)
    // carol has write and one more type; a save of "read" removes both.
    expect([radio('Read').checked, radio('Read and write').checked]).toEqual([false, false])
    expect(screen.getByRole('button', { name: 'Save' }).disabled).toBe(true)
    fireEvent.click(radio('Read and write'))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(saved).toEqual([{ username: 'carol', namespace: 'n-a', access: 'write' }]))
  })
})

describe('the window is closed while a save runs, then opened for another target', () => {
  it('the old save does not change or close the new window', async () => {
    let free
    gate = { carol: new Promise((r) => { free = r }), dave: Promise.resolve() }
    refuse = { carol: 'boom' }
    const f = await mount('alice', { namespace: 'n-a', label: 'alpha' })
    fireEvent.click(await screen.findByRole('checkbox', { name: /^carol,/ }))
    fireEvent.click(screen.getByRole('checkbox', { name: /^dave,/ }))
    fireEvent.click(screen.getByRole('button', { name: 'Next' }))
    await screen.findByText('What can these 2 accounts do in alpha?')
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    f.show(null) // the person closes the window
    f.show({ kind: 'grant', username: 'bob', namespace: 'n-b', label: 'beta' })
    await screen.findByText('What can bob do in beta?')
    await act(async () => { free(); await new Promise((r) => setTimeout(r, 50)) })
    expect(steps()[1]).toBe('Accountsbob')
    expect(f.onClose).not.toHaveBeenCalled()
    expect(saved).toEqual([]) // dave was next: the window was closed before
    expect(log).toHaveBeenCalledWith('The window was closed. Not saved for dave')
  })
})

describe('the words for what a change does', () => {
  it('a sponsor of the owner who had a write grant: the write may end, and the window says when not', async () => {
    grants = [{ username: 'carol', namespace: 'n-c', access: 'write' }]
    await mount('alice', { username: 'carol', namespace: 'n-c', label: 'gamma' })
    await screen.findByText(/Now:/)
    fireEvent.click(radio('Read'))
    expect(screen.getByText(/Now:/).textContent).toBe('Now: Read and write. After: Sponsor of the owner: at least reads. Can no longer write, unless the sponsorship gives it.')
  })

  it('an administrator keeps the write access after a save of "Read"', async () => {
    await mount('alice', { username: 'alice', namespace: 'n-c', label: 'gamma' })
    await screen.findByText(/Now:/)
    fireEvent.click(radio('Read'))
    expect(screen.getByText(/Now:/).textContent).toBe('Now: Administrator: reads and writes. After: Administrator: reads and writes. ')
  })
})

describe('while a save runs', () => {
  it('nothing in the window can change', async () => {
    let free
    gate = { carol: new Promise((r) => { free = r }) }
    const f = await mount('alice', { username: 'carol', namespace: 'n-a', label: 'alpha' })
    await screen.findByText(/Now:/)
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    const save = await screen.findByRole('button', { name: 'Saving…' })
    expect(save.disabled).toBe(true)
    expect(radio('Read').closest('fieldset').disabled).toBe(true)
    expect(within(screen.getByRole('list', { name: 'Steps' })).getAllByRole('button').slice(0, 2).map((b) => b.disabled)).toEqual([true, true])
    await act(async () => { free() })
    await waitFor(() => expect(f.onClose).toHaveBeenCalled())
  })
})

describe('a slow answer to an older search', () => {
  it('does not put its counts on the chips of the newer search', async () => {
    const { NamespaceStep } = await import('./grantSteps')
    const waits = []
    global.fetch = vi.fn(async (url) => {
      const u = new URL(url, 'http://x')
      const ok = (out) => ({ ok: true, status: 200, json: async () => out })
      if (u.pathname === '/api/v1/tenant/grants') return ok({ grants: [] })
      const q = u.searchParams.get('q')
      const n = q === 'al' ? 7 : q === 'alpha' ? 1 : 2
      if (q === 'al') await new Promise((r) => waits.push(r)) // the older search answers late
      return ok({ namespaces: SPACES.slice(0, 1), page_cap: 1000, total: n, counts: { all: n, unclassified: 0, classes: [{ class: 'shared', count: n }] } })
    })
    render(<ThemeProvider theme={defaultTheme}><div style={{ height: 400 }}><NamespaceStep value="" owner="" members={PEOPLE} chosen={[]} onPick={() => {}} /></div></ThemeProvider>)
    const input = screen.getByPlaceholderText('Search by name, tag or id')
    fireEvent.change(input, { target: { value: 'al' } })
    await waitFor(() => expect(waits).toHaveLength(1))
    fireEvent.change(input, { target: { value: 'alpha' } })
    await screen.findByRole('button', { name: /^All\s*1$/ })
    await act(async () => { waits[0](); await new Promise((r) => setTimeout(r, 50)) })
    expect(screen.getByRole('button', { name: /^All/ }).textContent).toMatch(/1$/)
  })
})
