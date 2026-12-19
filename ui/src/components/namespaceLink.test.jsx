// @vitest-environment jsdom
// A link to a namespace (#/namespaces/<id>) reads the namespace, filters the
// listing to its tenancy and its id, and opens its row.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import NamespacesPanel from './NamespacesPanel'
import { api } from '../api'

vi.mock('@quantumwake/terminal-ux-dashboard-components', () => ({ formatBytes: (n) => `${n} B` }))

const ROW = { namespace: 'ns-aaa-111', display_name: 'orders', tenant_slug: 'acme', node_id: 'g-a', owner_username: 'alice', head: 5 }

beforeEach(() => {
  vi.spyOn(api, 'tenants').mockResolvedValue({ tenants: [{ slug: 'acme' }] })
  vi.spyOn(api, 'members').mockResolvedValue({ members: [] })
  vi.spyOn(api, 'namespaceMeta').mockResolvedValue(ROW)
  vi.spyOn(api, 'namespacesFind').mockResolvedValue({ namespaces: [ROW], total: 1 })
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

describe('a link to a namespace', () => {
  it('filters to the namespace and opens its row', async () => {
    render(<ThemeProvider theme={defaultTheme}><NamespacesPanel onToast={vi.fn()} nodes={[{ node_id: 'g-a' }]} link={{ id: 'ns-aaa-111' }} /></ThemeProvider>)
    await waitFor(() => expect(api.namespacesFind).toHaveBeenCalledWith(expect.objectContaining({ tenant: 'acme', q: 'ns-aaa-111' }), expect.anything()))
    const row = await waitFor(() => { const r = document.getElementById('namespace-ns-aaa-111'); if (!r) throw new Error('no row'); return r })
    expect(row.getAttribute('aria-expanded') ?? row.querySelector('button[aria-expanded]')?.getAttribute('aria-expanded')).toBe('true') // the chevron button holds it
    expect(screen.getByText('Delete everywhere…')).toBeTruthy()
  })

  it('without a link, asks for a tenancy or a group first', async () => {
    render(<ThemeProvider theme={defaultTheme}><NamespacesPanel onToast={vi.fn()} nodes={[{ node_id: 'g-a' }]} /></ThemeProvider>)
    expect(await screen.findByText(/pick a tenancy or a group above/)).toBeTruthy()
    expect(api.namespaceMeta).not.toHaveBeenCalled()
  })

  it('says so when the namespace is not there', async () => {
    api.namespaceMeta.mockRejectedValue(new Error('namespace not pinned'))
    const onToast = vi.fn()
    render(<ThemeProvider theme={defaultTheme}><NamespacesPanel onToast={onToast} nodes={[]} link={{ id: 'gone' }} /></ThemeProvider>)
    await waitFor(() => expect(onToast).toHaveBeenCalledWith('namespace gone: namespace not pinned'))
  })
})
