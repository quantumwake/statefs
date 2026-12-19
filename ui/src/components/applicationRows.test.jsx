// @vitest-environment jsdom
// The Applications page: each application is a row that opens under itself (a
// click, Enter or Space; several can be open). A link names a row. The keys,
// the delegation switch and the revoke are in the open row; a change still
// opens a dialog.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import ApplicationsPanel from './ApplicationsPanel'
import { api } from '../api'

const APPS = [
  { id: 'a1', username: 'acme-portal', kind: 'application', created_at: '2026-01-01T00:00:00Z', act_as: false },
  { id: 'a2', username: 'old-app', kind: 'application', created_at: '2025-01-01T00:00:00Z', retired_at: '2026-02-01T00:00:00Z' },
]
const TENANTS = [{ id: 't1', slug: 'acme', display_name: 'Acme', application: 'acme-portal', created_at: '2026-01-02T00:00:00Z' }]
const KEYS = [{ id: 'k1', kind: 'public_key', label: 'prod', fingerprint: 'ab:cd', alg: 'ed25519', caps: ['tenant.create'], created_at: '2026-01-05T00:00:00Z' }]

const toast = vi.fn()
const page = (link) => render(<ThemeProvider theme={defaultTheme}><ApplicationsPanel onToast={toast} link={link} /></ThemeProvider>)
const row = (name) => document.getElementById(`application-${name}`)
const head = (name) => row(name).querySelector('button')

beforeEach(() => {
  toast.mockClear()
  vi.spyOn(api, 'members').mockResolvedValue({ members: APPS })
  vi.spyOn(api, 'tenants').mockResolvedValue({ tenants: TENANTS })
  vi.spyOn(api, 'authenticators').mockResolvedValue({ authenticators: KEYS })
  vi.spyOn(api, 'revokeAuthenticator').mockResolvedValue({})
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

describe('applications are rows that open in place', () => {
  it('lists each application with its tenant count, closed', async () => {
    page()
    expect(await screen.findByText('acme-portal')).toBeTruthy()
    expect(screen.getByText('1 tenant')).toBeTruthy()
    expect(screen.getByText(/^revoked /)).toBeTruthy()
    expect(head('acme-portal').getAttribute('aria-expanded')).toBe('false')
    expect(screen.queryByText('Inspector')).toBeNull()
  })

  it('opens an application on a click: keys, delegation, the tenants it created', async () => {
    page()
    await screen.findByText('acme-portal')
    fireEvent.click(head('acme-portal'))
    expect(head('acme-portal').getAttribute('aria-expanded')).toBe('true')
    expect(await screen.findByText(/prod/)).toBeTruthy()
    expect(screen.getByText(/act on behalf of its identities/)).toBeTruthy()
    expect(screen.getByText('Tenants it created · 1')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'revoke application' })).toBeTruthy()
    fireEvent.click(head('acme-portal'))
    expect(screen.queryByText(/act on behalf of its identities/)).toBeNull()
  })

  it('is a button, so Enter and Space open it; two applications stay open', async () => {
    page()
    await screen.findByText('acme-portal')
    expect(head('acme-portal').tagName).toBe('BUTTON')
    expect(head('acme-portal').disabled).toBe(false)
    fireEvent.click(head('acme-portal'))
    fireEvent.click(head('old-app'))
    expect(await screen.findByRole('button', { name: 'purge application' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'revoke application' })).toBeTruthy()
  })

  it('opens the row that a link names', async () => {
    page({ id: 'old-app' })
    await screen.findByText('acme-portal')
    expect(head('old-app').getAttribute('aria-expanded')).toBe('true')
    expect(head('acme-portal').getAttribute('aria-expanded')).toBe('false')
    expect(await screen.findByRole('button', { name: 'purge application' })).toBeTruthy()
  })

  it('asks before it revokes, from the open row', async () => {
    page({ id: 'acme-portal' })
    fireEvent.click(await screen.findByRole('button', { name: 'revoke application' }))
    expect(await screen.findByText(/Revoke acme-portal\?/)).toBeTruthy()
  })

  it('revokes a key from the open row without closing it', async () => {
    page({ id: 'acme-portal' })
    fireEvent.click(await screen.findByText('revoke'))
    await waitFor(() => expect(api.revokeAuthenticator).toHaveBeenCalledWith('_cluster', 'k1', 'acme-portal'))
    expect(head('acme-portal').getAttribute('aria-expanded')).toBe('true')
  })

  it('filters the rows', async () => {
    page()
    await screen.findByText('acme-portal')
    fireEvent.change(screen.getByLabelText('filter applications'), { target: { value: 'old' } })
    expect(screen.queryByText('acme-portal')).toBeNull()
    expect(screen.getByText('old-app')).toBeTruthy()
  })
})
