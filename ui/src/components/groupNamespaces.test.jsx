// The group card no longer lists a group's namespaces. It links to the
// Namespaces page, filtered to the group, where the server searches and pages.
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it, vi } from 'vitest'
import * as groupsPanel from './GroupsPanel'
import NamespacesPanel from './NamespacesPanel'

// The dashboard library pulls in a browser-only pivot table that node cannot
// load; the header only needs its byte formatter.
vi.mock('@quantumwake/terminal-ux-dashboard-components', () => ({ formatBytes: (n) => `${n} B` }))

// Effects do not run under a static render, so capture the filter the panel
// hands the listing hook: that object IS the request's query.
const seen = vi.hoisted(() => ({ filters: [] }))
vi.mock('./namespaces/useNamespaceListing', () => ({
  useNamespaceListing: (filter) => { seen.filters.push(filter); return { rows: [], total: 0, loading: false, error: null } },
}))

const { GroupHeader } = groupsPanel
const canon = { count: 40000, rows: 1234, bytes: 2048 }
const nodes = [{ node_id: 'g1' }, { node_id: 'g2' }]

describe('the group card header', () => {
  it('keeps the count / rows / bytes summary and offers one action', () => {
    const html = renderToStaticMarkup(<GroupHeader groupId="g1" term={3} canon={canon} onOpenNamespaces={() => {}} />)
    expect(html).toContain('40000 namespaces')
    expect(html).toContain('1,234 rows')
    expect(html).toContain('Namespaces in this group')
  })

  it('opens the Namespaces page with this group', () => {
    const open = vi.fn()
    const header = GroupHeader({ groupId: 'g1', term: 3, canon, onOpenNamespaces: open })
    const action = header.props.children[1]
    action.props.onClick()
    expect(open).toHaveBeenCalledWith('g1')
  })

  it('does not export the in-card namespace list any more', () => {
    expect(groupsPanel.NamespaceBrowser).toBeUndefined()
    expect(groupsPanel.sizesToRows).toBeUndefined()
  })
})

describe('the Namespaces page', () => {
  it('starts on the group it was sent, visible in the filter', () => {
    const html = renderToStaticMarkup(<NamespacesPanel onToast={() => {}} nodes={nodes} initialGroup="g2" />)
    expect(html).toContain('in g2')
    expect(html).not.toContain('pick a tenancy or a group above')
  })

  it('asks the listing for that group', () => {
    seen.filters.length = 0
    renderToStaticMarkup(<NamespacesPanel onToast={() => {}} nodes={nodes} initialGroup="g2" />)
    expect(seen.filters.at(-1)).toMatchObject({ group: 'g2' })
  })

  it('starts empty when opened any other way', () => {
    const html = renderToStaticMarkup(<NamespacesPanel onToast={() => {}} nodes={nodes} />)
    expect(html).toContain('pick a tenancy or a group above')
  })
})
