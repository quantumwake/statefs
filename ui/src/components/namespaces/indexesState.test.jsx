// The operator index panel's state words. "building" is a real member
// report. An unknown word stays loud. A build error is shown beside the
// word, because there is no "failed" state.
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it } from 'vitest'
import { detailColumns, stateTone } from './NamespaceIndexesDialog'
import { namespaceColumns } from './namespaceColumns'

const html = (node) => renderToStaticMarkup(node)
const column = (key) => detailColumns().find((c) => c.key === key)

describe('stateTone', () => {
  it('keeps ready ordinary and silence subdued', () => {
    expect(stateTone('ready')).toBe('text-midnight-text-body')
    expect(stateTone('unreported')).toBe('text-midnight-text-subdued')
  })

  it('shows building as in progress', () => {
    expect(stateTone('building')).toBe('text-midnight-info-bright')
  })

  it('keeps a word the engine does not produce loud', () => {
    expect(stateTone('quarantined')).toBe('text-midnight-danger-bright')
    expect(stateTone('failed')).toBe('text-midnight-danger-bright')
  })
})

describe('the state and why cells', () => {
  it('names a background build on the state cell', () => {
    const cell = html(column('state').render({ state: 'building' }))
    expect(cell).toContain('building')
    expect(cell).toContain('text-midnight-info-bright')
    expect(cell).toContain('a background build is filling this index')
  })

  it('shows the last build error in the why cell', () => {
    const cell = html(column('why').render({ state: 'building', error: 'disk full' }))
    expect(cell).toContain('disk full')
    expect(cell).toContain('last build error: disk full')
    expect(cell).toContain('text-midnight-warning-bright')
  })

  it('leaves why blank when a build has no error', () => {
    const cell = html(column('why').render({ state: 'building' }))
    expect(cell).toContain('—')
    expect(cell).not.toContain('last build error')
  })

  it('colors a building summary as in progress, and names the build', () => {
    const col = namespaceColumns().find((c) => c.key === 'indexes')
    const cell = html(col.render({
      indexes: [{ name: 'by_user' }],
      index_summary: { declared: 1, worst_state: 'building', reporting: 3, members: 3, behind: 6000 },
    }))
    expect(cell).toContain('text-midnight-info-bright')
    expect(cell).toContain('1 · building')
    expect(cell).toContain('a background build is filling an index')
    expect(cell).toContain('behind 6,000')
  })

  it('keeps an unknown summary word loud', () => {
    const col = namespaceColumns().find((c) => c.key === 'indexes')
    const cell = html(col.render({
      indexes: [{ name: 'by_user' }],
      index_summary: { declared: 1, worst_state: 'quarantined', reporting: 1, members: 1 },
    }))
    expect(cell).toContain('text-midnight-danger-bright')
    expect(cell).toContain('a member reports quarantined')
  })

  it('puts the build error on the state cell title', () => {
    const cell = html(column('state').render({ state: 'building', error: 'disk full' }))
    expect(cell).toContain('building')
    expect(cell).toContain('text-midnight-info-bright')
    expect(cell).toContain('last build error: disk full')
  })

  it('names an older declaration instead of calling the index missing', () => {
    const cell = html(column('why').render({ state: 'unreported', reason: 'older_declaration' }))
    expect(cell).toContain('older declaration')
    expect(cell).toContain('has not taken the rebuild yet')
  })

  it('keeps the silence reason in why', () => {
    const cell = html(column('why').render({
      state: 'unreported',
      reason: 'index_not_open',
    }))
    expect(cell).toContain('index not open')
  })
})
