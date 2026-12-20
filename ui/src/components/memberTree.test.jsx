// @vitest-environment jsdom
// The operator's member table as a tree: an agent or service seat sits under
// the member that sponsors it, behind a count button in the sponsor's row;
// kind chips filter the table, and a seat whose sponsor they hide is a
// top-level row with its sponsor named. A link to a seat opens its groups.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import TenantsPanel, { memberRows, sponsorChain, sponsorOf, parentOf } from './TenantsPanel'
import { api } from '../api'

const MEMBERS = [
  { id: 'm1', username: 'alice', kind: 'person', is_admin: true, created_at: '2026-01-01T00:00:00Z' },
  { id: 'm2', username: 'zed-bot', kind: 'agent', sponsor: 'alice', created_at: '2026-01-02T00:00:00Z' },
  { id: 'm3', username: 'a-bot', kind: 'agent', sponsor: 'alice', created_at: '2026-01-03T00:00:00Z' },
  { id: 'm4', username: 'sub', kind: 'service', sponsor: 'a-bot', created_at: '2026-01-04T00:00:00Z' },
  { id: 'm5', username: 'bob', kind: 'person', sponsor: 'alice', created_at: '2026-01-05T00:00:00Z' },
]
const names = (r) => r.rows.map((m) => `${m.username}:${r.depth.get(m.username)}`)

describe('memberRows', () => {
  it('puts each seat under its sponsor, sorted by username; a person never sits under a seat', () => {
    expect(sponsorOf(MEMBERS[4])).toBe('')
    const closed = memberRows(MEMBERS, '', () => false)
    expect(names(closed)).toEqual(['alice:0', 'bob:0'])
    expect(closed.count.get('alice')).toBe(2)
    expect(closed.parents).toEqual(['alice', 'a-bot'])
    expect(names(memberRows(MEMBERS, '', () => true))).toEqual(['alice:0', 'a-bot:1', 'sub:2', 'zed-bot:1', 'bob:0'])
  })

  it('an administrator is never hidden in a closed group: it is a top-level row', () => {
    const admin = { id: 'm9', username: 'ops-bot', kind: 'agent', sponsor: 'alice', is_admin: true }
    expect(parentOf(admin)).toBe('')
    expect(sponsorOf(admin)).toBe('alice')
    const closed = memberRows([...MEMBERS, admin], '', () => false)
    expect(names(closed)).toContain('ops-bot:0')
    expect(closed.count.get('alice')).toBe(2)
  })

  it('people come first, then the seats, each by username (B4)', () => {
    const list = [{ username: 'zoe', kind: 'person' }, { username: 'a-svc', kind: 'service' }, { username: 'amy', kind: 'person' }]
    expect(memberRows(list, '', () => false).rows.map((m) => m.username)).toEqual(['amy', 'zoe', 'a-svc'])
  })

  it('a kind filter keeps a seat whose sponsor it hides, as a top-level row', () => {
    const agents = memberRows(MEMBERS, 'agent', () => false)
    expect(names(agents)).toEqual(['a-bot:0', 'zed-bot:0'])
    expect(agents.shown).toBe(2)
    expect(names(memberRows(MEMBERS, 'service', () => false))).toEqual(['sub:0'])
  })

  it('a sponsor chain is nearest first and stops at a loop', () => {
    expect(sponsorChain(MEMBERS, 'sub')).toEqual(['a-bot', 'alice'])
    expect(sponsorChain([{ username: 'x', kind: 'agent', sponsor: 'y' }, { username: 'y', kind: 'agent', sponsor: 'x' }], 'x')).toEqual(['y'])
  })
})

describe('the member table groups seats under their sponsor', () => {
  beforeEach(() => {
    vi.spyOn(api, 'tenants').mockResolvedValue({ tenants: [{ id: 't1', slug: 'acme', display_name: 'Acme', created_at: '2026-01-01T00:00:00Z' }] })
    vi.spyOn(api, 'members').mockResolvedValue({ members: MEMBERS })
    vi.spyOn(api, 'authenticators').mockResolvedValue({ authenticators: [] })
  })
  afterEach(() => { cleanup(); vi.restoreAllMocks() })
  const page = (link) => render(<ThemeProvider theme={defaultTheme}><TenantsPanel onToast={vi.fn()} link={link} /></ThemeProvider>)
  const pick = async () => { fireEvent.click(await screen.findByText('acme')); await screen.findByText('alice') }

  it('shows the count button, and the seats only after a click on it', async () => {
    page()
    await pick()
    expect(screen.queryByText('zed-bot')).toBeNull()
    const toggle = screen.getByRole('button', { name: '2 seats sponsored by alice' })
    fireEvent.click(toggle)
    expect(screen.getByText('zed-bot')).toBeTruthy()
    expect(screen.getByText('zed-bot').closest('tr').getAttribute('data-depth')).toBe('1')
    // the count button never opens alice's row
    expect(document.getElementById('member-acme_alice').querySelector('button[aria-expanded]').getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(screen.getByRole('button', { name: 'open every group' }))
    expect(screen.getByText('sub').closest('tr').getAttribute('data-depth')).toBe('2')
  })

  it('a kind chip filters the table and the count says so', async () => {
    page()
    await pick()
    fireEvent.click(screen.getByRole('button', { name: /^agent/ }))
    expect(screen.getByText('2 of 5')).toBeTruthy()
    expect(screen.getByText('a-bot').closest('tr').hasAttribute('data-depth')).toBe(false)
    expect(screen.queryByText('bob')).toBeNull()
  })

  it('a link to a seat opens the groups it sits in', async () => {
    page({ id: 'acme', sub: 'sub' })
    await screen.findAllByText('sub')
    expect(document.getElementById('member-acme_sub').getAttribute('data-depth')).toBe('2')
  })
})

describe('the review of #73 in the operator console (B2, B3, B8, admin)', () => {
  const tenants = [{ id: 't1', slug: 'acme', display_name: 'Acme', created_at: '2026-01-01T00:00:00Z' }]
  beforeEach(() => {
    vi.spyOn(api, 'tenants').mockResolvedValue({ tenants })
    vi.spyOn(api, 'members').mockResolvedValue({ members: MEMBERS })
    vi.spyOn(api, 'authenticators').mockResolvedValue({ authenticators: [] })
  })
  afterEach(() => { cleanup(); vi.restoreAllMocks() })
  const page = (link) => render(<ThemeProvider theme={defaultTheme}><TenantsPanel onToast={vi.fn()} link={link} /></ThemeProvider>)

  it('B2: a link to a nested seat scrolls to its row once the groups are open', async () => {
    const seen = []
    const was = Element.prototype.scrollIntoView
    Element.prototype.scrollIntoView = function scroll() { seen.push(this.id) }
    try {
      page({ id: 'acme', sub: 'sub' })
      await waitFor(() => expect(seen).toContain('member-acme_sub'))
    } finally { Element.prototype.scrollIntoView = was }
  })

  it('B3: a refresh of the members does not open again a group that was closed', async () => {
    const view = page({ id: 'acme', sub: 'sub' })
    const toggle = async () => screen.findByRole('button', { name: '2 seats sponsored by alice' })
    // the link opens the group in an effect after the first draw
    await waitFor(async () => expect((await toggle()).getAttribute('aria-expanded')).toBe('true'))
    fireEvent.click(await toggle())
    expect((await toggle()).getAttribute('aria-expanded')).toBe('false')
    api.members.mockResolvedValue({ members: MEMBERS.map((m) => ({ ...m })) })
    view.rerender(<ThemeProvider theme={defaultTheme}><TenantsPanel onToast={vi.fn()} link={{ id: 'acme', sub: 'sub' }} /></ThemeProvider>)
    await new Promise((r) => setTimeout(r, 50))
    expect((await toggle()).getAttribute('aria-expanded')).toBe('false')
  })

  it('B8: a linked seat that the kind filter hides says so; "show every kind" shows it', async () => {
    page({ id: 'acme', sub: 'zed-bot' })
    await screen.findAllByText('zed-bot')
    fireEvent.click(screen.getByRole('button', { name: /^person/ }))
    expect(screen.getByRole('note').textContent).toContain('zed-bot is hidden by the kind filter.')
    fireEvent.click(screen.getByRole('button', { name: 'show every kind' }))
    expect(screen.queryByRole('note')).toBeNull()
  })

  it('shows the admin chip for an admin seat of any kind, not only a person', async () => {
    api.members.mockResolvedValue({ members: [...MEMBERS, { id: 'm9', username: 'ops-bot', kind: 'agent', sponsor: 'alice', is_admin: true }] })
    page()
    fireEvent.click(await screen.findByText('acme'))
    const row = (await screen.findByText('ops-bot')).closest('tr')
    expect(row.textContent).toContain('admin')
    expect(row.hasAttribute('data-depth')).toBe(false)
  })
})

describe('the re-check of #73 in the operator console (N-B1)', () => {
  const tenants = [{ id: 't1', slug: 'acme', display_name: 'Acme', created_at: '2026-01-01T00:00:00Z' }, { id: 't2', slug: 'pilot', display_name: 'Pilot', created_at: '2026-01-02T00:00:00Z' }]
  beforeEach(() => {
    vi.spyOn(api, 'tenants').mockResolvedValue({ tenants })
    vi.spyOn(api, 'members').mockImplementation(async (slug) => ({ members: slug === 'acme' ? MEMBERS : [{ id: 'p1', username: 'pat', kind: 'person' }] }))
    vi.spyOn(api, 'authenticators').mockResolvedValue({ authenticators: [] })
  })
  afterEach(() => { cleanup(); vi.restoreAllMocks() })
  const panel = (link) => <ThemeProvider theme={defaultTheme}><TenantsPanel onToast={vi.fn()} link={link} /></ThemeProvider>

  it('a link opens its groups again after another tenant and Back, and scrolls again', async () => {
    const seen = []
    const was = Element.prototype.scrollIntoView
    Element.prototype.scrollIntoView = function scroll() { seen.push(this.id) }
    try {
      const view = render(panel({ id: 'acme', sub: 'sub' }))
      await waitFor(() => expect(seen).toContain('member-acme_sub'))
      fireEvent.click(await screen.findByRole('button', { name: '2 seats sponsored by alice' }))
      view.rerender(panel({ id: 'pilot', sub: '' }))
      await screen.findByText('pat')
      seen.length = 0
      view.rerender(panel({ id: 'acme', sub: 'sub' }))
      await waitFor(() => expect(seen).toContain('member-acme_sub'))
      expect((await screen.findByRole('button', { name: '2 seats sponsored by alice' })).getAttribute('aria-expanded')).toBe('true')
    } finally { Element.prototype.scrollIntoView = was }
  })
})

describe('the operator scroll latch', () => {
  beforeEach(() => {
    vi.spyOn(api, 'tenants').mockResolvedValue({ tenants: [{ id: 't1', slug: 'acme', display_name: 'Acme', created_at: '2026-01-01T00:00:00Z' }] })
    vi.spyOn(api, 'members').mockResolvedValue({ members: MEMBERS })
    vi.spyOn(api, 'authenticators').mockResolvedValue({ authenticators: [] })
  })
  afterEach(() => { cleanup(); vi.restoreAllMocks() })

  it('opening a group again by hand does not scroll back to the linked seat', async () => {
    const seen = []
    const was = Element.prototype.scrollIntoView
    Element.prototype.scrollIntoView = function scroll() { seen.push(this.id) }
    try {
      render(<ThemeProvider theme={defaultTheme}><TenantsPanel onToast={vi.fn()} link={{ id: 'acme', sub: 'sub' }} /></ThemeProvider>)
      await waitFor(() => expect(seen).toContain('member-acme_sub'))
      const n = seen.filter((x) => x === 'member-acme_sub').length
      const toggle = await screen.findByRole('button', { name: '2 seats sponsored by alice' })
      fireEvent.click(toggle)
      fireEvent.click(await screen.findByRole('button', { name: '2 seats sponsored by alice' }))
      await new Promise((r) => setTimeout(r, 20))
      expect(seen.filter((x) => x === 'member-acme_sub').length).toBe(n)
    } finally { Element.prototype.scrollIntoView = was }
  })
})
