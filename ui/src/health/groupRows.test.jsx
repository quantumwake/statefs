// @vitest-environment jsdom
// The Groups table on the Health page: a group opens under its row (a click,
// Enter or Space), several can be open, a link opens one, and what the open
// row offers (cordon, evict, the namespaces of the group) works from there.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { NodesTable } from './HealthPage'
import { GroupDetails } from '../inspect/Inspectors'
import { api } from '../api'

// The dashboard library pulls in a browser-only pivot table; the members
// card and the charts have their own tests.
vi.mock('@quantumwake/terminal-ux-dashboard-components', () => ({ formatBytes: (n) => `${n} B`, SparklineView: () => null, BarView: () => null, LineView: () => null, seriesColor: () => '#fff' }))
vi.mock('../components/GroupsPanel', () => ({ fmtBytes: (n) => `${n} B`, GroupCard: ({ groupId }) => <div>members of {groupId}</div> }))
vi.mock('../components/GroupInsights', () => ({ default: () => null }))

const NODES = [
  { node_id: 'g-a', status: 'ACTIVE', last_heartbeat: '2026-12-19T10:00:00Z' },
  { node_id: 'g-b', status: 'DRAINING', last_heartbeat: '2026-12-19T10:00:00Z' },
]
const DETAIL = (id, status) => ({ node: { node_id: id, status, base_url: `http://${id}:8080` }, reported: { appends: 12 }, pinned_states: 40, recent_events: [] })

const actions = () => ({ onCordon: vi.fn(), onUncordon: vi.fn(), onEvict: vi.fn(), onToast: vi.fn(), onOpenNamespaces: vi.fn() })
const table = (props = {}) => render(
  <ThemeProvider theme={defaultTheme}>
    <NodesTable nodes={NODES} perNode={{ 'g-a': 10 }} nodeMetrics={{}} groups={{}} actions={actions()} {...props} />
  </ThemeProvider>,
)
// The row's open state: the library puts aria-expanded on the chevron button in the first cell (older builds put it on the row).
const expanded = (r) => r.getAttribute('aria-expanded') ?? r.querySelector('button[aria-expanded]')?.getAttribute('aria-expanded')
const toggle = (r) => r.querySelector('button[aria-expanded]') ?? r // the chevron button opens the row from the keyboard (Enter and Space click a button)
const rowOf = (id) => document.getElementById(`group-${id}`)

beforeEach(() => {
  vi.spyOn(api, 'nodeDetail').mockImplementation(async (id) => DETAIL(id, id === 'g-b' ? 'DRAINING' : 'ACTIVE'))
  vi.spyOn(api, 'group').mockResolvedValue({ instances: [] })
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

describe('the Groups table opens in place', () => {
  it('keeps the columns, and opens a group under its row on a click', async () => {
    table()
    expect(screen.getByText('Heartbeat')).toBeTruthy()
    expect(expanded(rowOf('g-a'))).toBe('false')
    expect(screen.queryByText('members of g-a')).toBeNull()
    fireEvent.click(rowOf('g-a'))
    expect(expanded(rowOf('g-a'))).toBe('true')
    expect(await screen.findByText('members of g-a')).toBeTruthy()
    expect(await screen.findByText('http://g-a:8080')).toBeTruthy()
    expect(document.getElementById(toggle(rowOf('g-a')).getAttribute('aria-controls')).previousElementSibling).toBe(rowOf('g-a'))
    fireEvent.click(rowOf('g-a'))
    expect(screen.queryByText('members of g-a')).toBeNull()
  })

  it('opens from the keyboard, and several groups stay open', async () => {
    table()
    expect(toggle(rowOf('g-a')).tagName).toBe('BUTTON') // a button is in the tab order
    fireEvent.click(toggle(rowOf('g-a')))
    fireEvent.click(toggle(rowOf('g-b')))
    expect(await screen.findByText('members of g-a')).toBeTruthy()
    expect(await screen.findByText('members of g-b')).toBeTruthy()
  })

  it('opens the group that a link names', async () => {
    table({ linked: 'g-b' })
    expect(expanded(rowOf('g-b'))).toBe('true')
    expect(expanded(rowOf('g-a'))).toBe('false')
    expect(await screen.findByText('members of g-b')).toBeTruthy()
  })

  it('offers cordon and evict for an active group, and uncordon for a cordoned one, from the open row', async () => {
    const a = actions()
    table({ actions: a, linked: 'g-a' })
    fireEvent.click(await screen.findByRole('button', { name: 'Cordon…' }))
    expect(a.onCordon).toHaveBeenCalledWith('g-a')
    fireEvent.click(screen.getByRole('button', { name: 'Evict…' }))
    expect(a.onEvict).toHaveBeenCalledWith('g-a')
    fireEvent.click(rowOf('g-b'))
    fireEvent.click(await screen.findByRole('button', { name: 'Uncordon…' }))
    expect(a.onUncordon).toHaveBeenCalledWith('g-b')
  })

  it('does not close the row when a button inside it is used', async () => {
    const a = actions()
    table({ actions: a, linked: 'g-a' })
    fireEvent.click(await screen.findByRole('button', { name: 'Cordon…' }))
    expect(expanded(rowOf('g-a'))).toBe('true')
  })

  it('reads the group again when its status changes, so the buttons follow', async () => {
    const { rerender } = table({ linked: 'g-a' })
    await screen.findByRole('button', { name: 'Cordon…' })
    api.nodeDetail.mockImplementation(async (id) => DETAIL(id, 'DRAINING'))
    rerender(
      <ThemeProvider theme={defaultTheme}>
        <NodesTable nodes={[{ ...NODES[0], status: 'DRAINING' }, NODES[1]]} perNode={{}} nodeMetrics={{}} groups={{}} linked="g-a" actions={actions()} />
      </ThemeProvider>,
    )
    await waitFor(() => expect(screen.getAllByRole('button', { name: 'Uncordon…' }).length).toBe(1))
  })

  it('says so when the group cannot be read', async () => {
    api.nodeDetail.mockRejectedValue(new Error('gone'))
    table({ linked: 'g-a' })
    expect(await screen.findByText('gone')).toBeTruthy()
  })
})

describe('an open group reads its own record', () => {
  it('an answer that comes late for a group that is no longer shown is not drawn', async () => {
    let late
    api.nodeDetail.mockImplementation((id) => (id === 'g-a' ? new Promise((resolve) => { late = () => resolve(DETAIL('g-a', 'ACTIVE')) }) : Promise.resolve(DETAIL(id, 'ACTIVE'))))
    const el = (id) => <ThemeProvider theme={defaultTheme}><GroupDetails id={id} status="ACTIVE" instances={[]} {...actions()} /></ThemeProvider>
    const view = render(el('g-a'))
    view.rerender(el('g-b'))
    expect(await screen.findByText('http://g-b:8080')).toBeTruthy()
    late()
    await new Promise((r) => setTimeout(r, 30))
    expect(screen.queryByText('http://g-a:8080')).toBeNull()
    expect(screen.getByText('http://g-b:8080')).toBeTruthy()
  })
})
