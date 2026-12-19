// The Identity graph keeps its own selection (#48): "Find my seat", "Trace what
// depends on it" and a click on the canvas select inside the graph and pin the
// trace. Only an explicit "open" goes to the item's row. The canvas is a stub
// that holds what the graph gives it: its nodes and its right-click menu.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, cleanup, fireEvent, act } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { session } from '../../api'

const canvas = { props: null }
vi.mock('@quantumwake/kgraph', async (orig) => ({
  ...(await orig()),
  KGraphCanvas: (props) => { canvas.props = props; return <div data-testid="canvas">{props.children}</div> },
  useKGraph: () => ({ fitView: vi.fn() }),
}))
vi.mock('../../graphkit/canvas', async (orig) => ({
  ...(await orig()),
  Organizer: () => null,
  FitButton: () => null,
}))

import Graph from './Graph'

const member = (id, username, extra = {}) => ({ id, identity_id: 'i-' + id, username, kind: 'person', is_admin: false, ...extra })
const G = {
  tenant: { slug: 'acme' },
  viewer: { username: 'alice', is_admin: true },
  namespace_count: 3,
  members: [member('1', 'alice', { is_admin: true }), member('2', 'bob')],
  authenticators: [{ id: 'k2', identity_id: 'i-2', kind: 'api_key' }],
  owned_counts: {}, granted_counts: {}, session_counts: {},
}
const TEAMS = [{ name: 'writers', seats: ['bob'], grants: [] }]

const ctx = (select) => ({ g: G, loaded: true, select, openDialog: vi.fn(), credential: vi.fn(), grant: vi.fn(), log: vi.fn(), focus: null, clearFocus: vi.fn(), teams: TEAMS, people: G.members })
const tree = (select) => (
  <ThemeProvider theme={defaultTheme}>
    <Graph ctx={ctx(select)} sel={null} open={new Set(['1', '2'])} setOpen={vi.fn()} />
  </ThemeProvider>
)
const node = (id) => canvas.props.nodes.find((n) => n.id === id)
const selected = () => canvas.props.nodes.filter((n) => n.data.selected).map((n) => n.id)
const fromMenu = (id, label) => {
  const items = canvas.props.contextMenu({ kind: 'node', node: node(id) }, [])
  const item = items.find((i) => i.label === label)
  expect(item, label).toBeTruthy()
  act(() => item.onSelect())
}

beforeEach(() => { vi.spyOn(session, 'username').mockReturnValue('alice') })
afterEach(() => { cleanup(); vi.restoreAllMocks() })

describe('the pin of the Identity graph', () => {
  it('Find my seat selects the seat in the graph and opens no page', () => {
    const select = vi.fn()
    render(tree(select))
    expect(selected()).toEqual([])
    fireEvent.click(screen.getByRole('button', { name: 'Find my seat' }))
    expect(selected()).toEqual(['m:1'])
    expect(select).not.toHaveBeenCalled()
  })

  it.each([['a seat', 'm:2'], ['a team', 'team:writers'], ['a credential', 'a:k2']])('the trace command pins the trace on %s, and opens no page', (_, id) => {
    const select = vi.fn()
    render(tree(select))
    fromMenu(id, 'Trace what depends on it')
    expect(selected()).toEqual([id])
    expect(select).not.toHaveBeenCalled()
  })

  it('the pin holds when the graph is read again, and a click on the canvas lets it go', () => {
    const select = vi.fn()
    const { rerender } = render(tree(select))
    fromMenu('m:2', 'Trace what depends on it')
    rerender(tree(select))
    rerender(tree(select))
    expect(selected()).toEqual(['m:2'])
    act(() => canvas.props.onPaneClick())
    expect(selected()).toEqual([])
    // The canvas click also lets the shell's selection go, and opens no item.
    expect(select.mock.calls).toEqual([[null]])
  })

  it('Find my seat in the canvas menu pins the seat, and opens no page', () => {
    const select = vi.fn()
    render(tree(select))
    const items = canvas.props.contextMenu({ kind: 'pane' }, [])
    const find = items.find((i) => i.label === 'Find my seat')
    expect(find).toBeTruthy()
    act(() => find.onSelect())
    expect(selected()).toEqual(['m:1'])
    expect(select).not.toHaveBeenCalled()
  })

  it('a click on the canvas lets the organization node go (as main does); a select lets the pin go', () => {
    const select = vi.fn()
    const org = { type: 'tenant' }
    const withSel = (s) => (
      <ThemeProvider theme={defaultTheme}>
        <Graph ctx={ctx(select)} sel={s} open={new Set(['1', '2'])} setOpen={vi.fn()} />
      </ThemeProvider>
    )
    render(withSel(org))
    act(() => canvas.props.onPaneClick())
    expect(select).toHaveBeenCalledWith(null)
    // A pin, then a select from the graph: the pin goes, so the selection is the shell's alone.
    cleanup()
    const select2 = vi.fn()
    render(<ThemeProvider theme={defaultTheme}><Graph ctx={ctx(select2)} sel={null} open={new Set(['1', '2'])} setOpen={vi.fn()} /></ThemeProvider>)
    fromMenu('m:2', 'Trace what depends on it')
    expect(selected()).toEqual(['m:2'])
    act(() => canvas.props.onNodeClick({}, node('team:writers')))
    expect(select2).toHaveBeenCalledWith({ type: 'team', id: 'writers' })
    expect(selected()).toEqual([])
  })

  it('"open" still goes to the row of the item', () => {
    const select = vi.fn()
    render(tree(select))
    fromMenu('m:2', 'Open bob')
    expect(select).toHaveBeenCalledWith({ type: 'member', id: '2' })
    act(() => canvas.props.onNodeClick({}, node('team:writers')))
    expect(select).toHaveBeenCalledWith({ type: 'team', id: 'writers' })
  })
})
