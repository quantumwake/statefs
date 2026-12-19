// @vitest-environment jsdom
// The Tenants page: a tenant's members are a table, and a member opens under
// its row (a click, Enter or Space; several can be open). A link names the
// tenant and the member. The seat, the credentials and the removal are in the
// open row; a change still opens a dialog.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import TenantsPanel from './TenantsPanel'
import { api } from '../api'

const TENANTS = [
  { id: 't1', slug: 'acme', display_name: 'Acme', created_at: '2026-01-01T00:00:00Z' },
  { id: 't2', slug: 'pilot', display_name: 'Pilot', created_at: '2026-01-02T00:00:00Z' },
]
const MEMBERS = {
  acme: [
    { id: 'm1', username: 'alice', kind: 'person', is_admin: true, created_at: '2026-01-01T00:00:00Z' },
    { id: 'm2', username: 'ci-bot', kind: 'service', created_at: '2026-01-03T00:00:00Z' },
  ],
  pilot: [{ id: 'm3', username: 'pat', kind: 'person', created_at: '2026-01-04T00:00:00Z' }],
}
const CREDS = [{ id: 'c1', kind: 'api_key', label: 'notebooks', key_prefix: 'sk_ab', caps: ['read'], created_at: '2026-01-05T00:00:00Z' }]

const toast = vi.fn()
const page = (link) => render(<ThemeProvider theme={defaultTheme}><TenantsPanel onToast={toast} link={link} /></ThemeProvider>)
// The row's open state: the library puts aria-expanded on the chevron button in the first cell (older builds put it on the row).
const expanded = (r) => r.getAttribute('aria-expanded') ?? r.querySelector('button[aria-expanded]')?.getAttribute('aria-expanded')
const toggle = (r) => r.querySelector('button[aria-expanded]') ?? r // the chevron button opens the row from the keyboard (Enter and Space click a button)
const row = (slug, user) => document.getElementById(`member-${slug}_${user}`)

beforeEach(() => {
  toast.mockClear()
  vi.spyOn(api, 'tenants').mockResolvedValue({ tenants: TENANTS })
  vi.spyOn(api, 'members').mockImplementation(async (slug) => ({ members: MEMBERS[slug] || [] }))
  vi.spyOn(api, 'authenticators').mockResolvedValue({ authenticators: CREDS })
  vi.spyOn(api, 'revokeAuthenticator').mockResolvedValue({})
  vi.spyOn(api, 'removeMember').mockResolvedValue({})
  vi.spyOn(api, 'setAdmin').mockResolvedValue({})
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

const pickAcme = async () => { fireEvent.click(await screen.findByText('acme')); await screen.findByText('alice') }

describe('the members of a tenant open in place', () => {
  it('keeps the columns, and has no inspector pane', async () => {
    page()
    await pickAcme()
    expect(screen.getByText('seated')).toBeTruthy()
    expect(screen.queryByText('Inspector')).toBeNull()
    expect(expanded(row('acme', 'alice'))).toBe('false')
  })

  it('opens a member on a click and shows the seat, the credentials and the danger action', async () => {
    page()
    await pickAcme()
    fireEvent.click(row('acme', 'alice'))
    expect(expanded(row('acme', 'alice'))).toBe('true')
    expect(await screen.findByText(/notebooks/)).toBeTruthy()
    expect(screen.getByRole('button', { name: /remove from tenant/ })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'api key' })).toBeTruthy()
    fireEvent.click(row('acme', 'alice'))
    expect(screen.queryByText(/notebooks/)).toBeNull()
  })

  it('opens from the keyboard, and two members stay open', async () => {
    page()
    await pickAcme()
    expect(toggle(row('acme', 'alice')).tagName).toBe('BUTTON') // a button is in the tab order
    fireEvent.click(toggle(row('acme', 'alice')))
    fireEvent.click(toggle(row('acme', 'ci-bot')))
    await waitFor(() => expect(screen.getAllByText(/notebooks/).length).toBe(2))
  })

  it('opens the tenant and the member that a link names', async () => {
    page({ id: 'acme', sub: 'ci-bot' })
    await waitFor(() => expect(row('acme', 'ci-bot')).toBeTruthy())
    expect(expanded(row('acme', 'ci-bot'))).toBe('true')
    expect(expanded(row('acme', 'alice'))).toBe('false')
    expect(await screen.findByText(/notebooks/)).toBeTruthy()
  })

  it('a link to a tenant alone picks it and opens no member', async () => {
    page({ id: 'pilot', sub: '' })
    await screen.findByText('pat')
    expect(expanded(row('pilot', 'pat'))).toBe('false')
  })

  it('revokes a credential from the open row without closing it', async () => {
    page({ id: 'acme', sub: 'alice' })
    fireEvent.click(await screen.findByText('revoke'))
    await waitFor(() => expect(api.revokeAuthenticator).toHaveBeenCalledWith('acme', 'c1', 'alice'))
    expect(expanded(row('acme', 'alice'))).toBe('true')
  })

  it('asks before it removes a member, from the open row and from the row action', async () => {
    page({ id: 'acme', sub: 'alice' })
    fireEvent.click(await screen.findByRole('button', { name: /remove from tenant/ }))
    expect(await screen.findByText(/Remove alice from acme/)).toBeTruthy()
    expect(api.removeMember).not.toHaveBeenCalled()
  })

  it('a click on the row action does not open the row', async () => {
    page()
    await pickAcme()
    fireEvent.click(within(row('acme', 'ci-bot')).getByTitle('remove'))
    expect(expanded(row('acme', 'ci-bot'))).toBe('false')
    expect(await screen.findByText(/Remove ci-bot from acme/)).toBeTruthy()
  })

  it('does not carry an open member over to another tenant', async () => {
    page({ id: 'acme', sub: 'alice' })
    await screen.findByText(/notebooks/)
    fireEvent.click(screen.getByText('pilot'))
    await screen.findByText('pat')
    expect(expanded(row('pilot', 'pat'))).toBe('false')
  })
})
