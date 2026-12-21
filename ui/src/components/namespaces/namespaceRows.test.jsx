// @vitest-environment jsdom
// The Namespaces table: a namespace opens under its row (a click, Enter or
// Space; several can be open). A link opens one. The open row shows what the
// columns hold, whole, and the actions: each opens its dialog, and the long
// parts (indexes, limits, the move) stay one click deeper.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import NamespaceViewerTable from './NamespaceViewerTable'
import { api } from '../../api'

vi.mock('@quantumwake/terminal-ux-dashboard-components', () => ({ formatBytes: (n) => `${n} B` }))

const ROWS = [
  { namespace: 'ns-aaa-111', display_name: 'orders', tenant_slug: 'acme', node_id: 'g-a', owner_username: 'alice', head: 1200, last_append_at: new Date().toISOString(), scope: { kind: 'session' }, indexes: [{ name: 'by_user' }], index_summary: { declared: 1, worst_state: 'ready', reporting: 3, members: 3 } },
  { namespace: 'ns-bbb-222', display_name: '', tenant_slug: 'acme', node_id: 'g-b', cordoned: true, head: null, allowed_kinds: { everyone: ['post.comment'], by_grant: [] } },
]
const view = (props = {}) => render(
  <ThemeProvider theme={defaultTheme}>
    <NamespaceViewerTable rows={ROWS} total={2} loading={false} error={null} page={0} pageSize={25} onPageChange={() => {}} onPageSizeChange={() => {}} onRetry={() => {}}
      onToast={vi.fn()} onChanged={vi.fn()} nodes={[{ node_id: 'g-a' }, { node_id: 'g-b' }]} groups={{}} {...props} />
  </ThemeProvider>,
)
// The row's open state: the library puts aria-expanded on the chevron button in the first cell (older builds put it on the row).
const expanded = (r) => r.getAttribute('aria-expanded') ?? r.querySelector('button[aria-expanded]')?.getAttribute('aria-expanded')
const toggle = (r) => r.querySelector('button[aria-expanded]') ?? r // the chevron button opens the row from the keyboard (Enter and Space click a button)
const row = (ns) => document.getElementById(`namespace-${ns}`)

beforeEach(() => {
  vi.spyOn(api, 'namespaceIndexes').mockResolvedValue({ indexes: [] })
  vi.spyOn(api, 'namespaceMeta').mockResolvedValue(ROWS[0])
  vi.spyOn(api, 'keptDays').mockResolvedValue(30)
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

describe('namespaces open in place', () => {
  it('keeps the columns, and opens a namespace under its row on a click', () => {
    view()
    expect(screen.getByText('tenancy')).toBeTruthy()
    expect(expanded(row('ns-aaa-111'))).toBe('false')
    expect(screen.queryByText('Delete everywhere…')).toBeNull()
    fireEvent.click(row('ns-aaa-111'))
    expect(expanded(row('ns-aaa-111'))).toBe('true')
    expect(screen.getByText('Delete everywhere…')).toBeTruthy()
    expect(screen.getByText('Namespace')).toBeTruthy()
    fireEvent.click(row('ns-aaa-111'))
    expect(screen.queryByText('Delete everywhere…')).toBeNull()
  })

  it('opens from the keyboard, and two namespaces stay open', () => {
    view()
    expect(toggle(row('ns-aaa-111')).tagName).toBe('BUTTON') // a button is in the tab order
    fireEvent.click(toggle(row('ns-aaa-111')))
    fireEvent.click(toggle(row('ns-bbb-222')))
    expect(screen.getAllByText('Delete everywhere…')).toHaveLength(2)
    expect(screen.getByText('Uncordon…')).toBeTruthy()
    expect(screen.getByText('Cordon…')).toBeTruthy()
  })

  it('opens the namespace that a link names', () => {
    view({ linked: 'ns-bbb-222' })
    expect(expanded(row('ns-bbb-222'))).toBe('true')
    expect(expanded(row('ns-aaa-111'))).toBe('false')
  })

  it('says what the namespace has, whole: the id, the owner, the labels, the limits', () => {
    view({ linked: 'ns-aaa-111' })
    const open = document.getElementById(toggle(row('ns-aaa-111')).getAttribute('aria-controls'))
    expect(open.textContent).toContain('ns-aaa-111')
    expect(open.textContent).toContain('alice')
    expect(open.textContent).toContain('kind=session')
    expect(open.textContent).toContain('1,200')
    expect(open.textContent).toContain('Everyone who can write here can post anything.')
    cleanup()
    view({ linked: 'ns-bbb-222' })
    const second = document.getElementById(toggle(row('ns-bbb-222')).getAttribute('aria-controls'))
    expect(second.textContent).toContain('cordoned')
    expect(second.textContent).toContain('Everyone can')
  })

  it('cordon opens its confirmation from the open row', async () => {
    view({ linked: 'ns-aaa-111' })
    fireEvent.click(screen.getByRole('button', { name: 'Cordon…' }))
    expect(await screen.findByText(/Freeze writes on orders/)).toBeTruthy()
    expect(expanded(row('ns-aaa-111'))).toBe('true')
  })

  it('uncordon opens its confirmation for a cordoned namespace', async () => {
    view({ linked: 'ns-bbb-222' })
    fireEvent.click(screen.getByRole('button', { name: 'Uncordon…' }))
    expect(await screen.findByText(/Thaw writes on ns-bbb-222/)).toBeTruthy()
  })

  it('delete asks for the id first', async () => {
    view({ linked: 'ns-aaa-111' })
    const del = vi.spyOn(api, 'deleteNamespace').mockResolvedValue({})
    fireEvent.click(screen.getByRole('button', { name: 'Delete everywhere…' }))
    expect(await screen.findByText(/Type the namespace id to confirm/)).toBeTruthy()
    expect(del).not.toHaveBeenCalled()
  })

  const openDelete = () => { view({ linked: 'ns-aaa-111' }); fireEvent.click(screen.getByRole('button', { name: 'Delete everywhere…' })) }

  it('delete says for how long the namespace can be restored, by whom, and then until when', async () => {
    const onToast = vi.fn()
    vi.spyOn(api, 'deleteNamespace').mockResolvedValue({ purge_after: '2027-01-19T10:00:00Z' })
    view({ linked: 'ns-aaa-111', onToast })
    fireEvent.click(screen.getByRole('button', { name: 'Delete everywhere…' }))
    expect(await screen.findByText(/an administrator of acme can restore it for 30 days/)).toBeTruthy()
    expect(api.keptDays).toHaveBeenCalledWith('acme')
    expect(screen.queryByText(/cannot be undone/)).toBeNull()
    fireEvent.change(screen.getByPlaceholderText('ns-aaa-111'), { target: { value: 'ns-aaa-111' } })
    fireEvent.click(screen.getByRole('button', { name: 'delete' }))
    await waitFor(() => expect(onToast).toHaveBeenCalledWith(`orders deleted; it can be restored until ${new Date('2027-01-19T10:00:00Z').toLocaleString()}`))
  })

  it('delete says "cannot be undone" only when the directory keeps nothing', async () => {
    api.keptDays.mockResolvedValue(0)
    openDelete()
    expect(await screen.findByText(/This cannot be undone/)).toBeTruthy()
  })

  it('delete promises nothing when the days cannot be read, or when the namespace has no tenant', async () => {
    api.keptDays.mockRejectedValue(new Error('boom'))
    openDelete()
    expect(await screen.findByText(/do not count on it/)).toBeTruthy()
    cleanup(); api.keptDays.mockClear()
    view({ linked: 'ns-aaa-111', rows: [{ ...ROWS[0], tenant_slug: '' }] })
    fireEvent.click(screen.getByRole('button', { name: 'Delete everywhere…' }))
    expect(await screen.findByText(/do not count on it/)).toBeTruthy()
    expect(api.keptDays).not.toHaveBeenCalled()
  })

  it('indexes open their dialog, one click deeper', async () => {
    view({ linked: 'ns-aaa-111' })
    fireEvent.click(screen.getByRole('button', { name: 'Indexes…' }))
    await waitFor(() => expect(api.namespaceIndexes).toHaveBeenCalledWith('ns-aaa-111'))
  })

  it('the limits open their dialog, one click deeper', async () => {
    vi.spyOn(api, 'members').mockResolvedValue({ members: [] })
    vi.spyOn(api, 'namespaceGrants').mockResolvedValue({ grants: [] })
    view({ linked: 'ns-aaa-111' })
    fireEvent.click(screen.getByRole('button', { name: /What can be posted in orders/ }))
    await waitFor(() => expect(api.namespaceMeta).toHaveBeenCalledWith('ns-aaa-111'))
  })

  it('opens the move dialog from the open row', async () => {
    view({ linked: 'ns-aaa-111' })
    fireEvent.click(screen.getByRole('button', { name: /Move orders to another group/ }))
    expect(await screen.findAllByText(/orders/)).toBeTruthy()
    expect(expanded(row('ns-aaa-111'))).toBe('true')
  })

  it('does not open the row from the action icons in it', () => {
    view()
    fireEvent.click(within(row('ns-aaa-111')).getByTitle('indexes'))
    expect(expanded(row('ns-aaa-111'))).toBe('false')
  })
})
