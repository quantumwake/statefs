// @vitest-environment jsdom
// The console shell: a click on a group in the topology graph opens that
// group's row on the Health page (#/health/<group>), not a window.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'

// The pages have their own tests; the graph is a stub with one button.
vi.mock('./topology/TopologyGraph', () => ({
  default: ({ onSelect }) => (
    <div>
      <button onClick={() => onSelect('g-a')}>pick g-a</button>
      <button onClick={() => onSelect('__cluster__')}>pick directory</button>
    </div>
  ),
}))
vi.mock('./health/HealthPage', () => ({ default: () => null }))
vi.mock('./components/TenantsPanel', () => ({ default: () => null }))
vi.mock('./components/ApplicationsPanel', () => ({ default: () => null }))
vi.mock('./components/NamespacesPanel', () => ({ default: () => null }))
vi.mock('./components/GroupsPanel', () => ({ fmtBytes: (n) => `${n} B` }))
vi.mock('./inspect/Inspectors', () => ({ ClusterInspector: () => <div>cluster inspector</div> }))
vi.mock('./api', () => ({
  api: {
    stats: async () => ({ active_nodes: 1, total_states: 0, states_per_node: {} }),
    nodes: async () => [{ node_id: 'g-a', status: 'ACTIVE' }],
    metrics: async () => ({ requests_total: 0 }),
    events: async () => [],
    group: async (id) => ({ node_id: id, instances: [] }),
    info: async () => ({ version: 'x' }),
    version: async () => ({ version: 'x' }),
  },
}))
import App from './App'
import { DIRECTORY_ID } from './topology/model'

beforeEach(() => { window.location.hash = '#/topology' })
afterEach(cleanup)

describe('a click in the topology graph', () => {
  it('opens a group as its row on the Health page', async () => {
    render(<App />)
    fireEvent.click(await screen.findByRole('button', { name: 'pick g-a' }))
    await waitFor(() => expect(window.location.hash).toBe('#/health/g-a'))
  })

  it('opens the directory in the cluster window, and stays on the topology', async () => {
    expect(DIRECTORY_ID).toBe('__cluster__')
    render(<App />)
    fireEvent.click(await screen.findByRole('button', { name: 'pick directory' }))
    expect(await screen.findByText('cluster inspector')).toBeTruthy()
    expect(window.location.hash).toBe('#/topology')
  })
})
