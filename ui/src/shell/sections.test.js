import { describe, expect, it } from 'vitest'
import { SECTIONS, describe as line, sectionOf, linkOf, hashOf } from './sections'

describe('sections', () => {
  it('lists every page once, topology first', () => {
    const ids = SECTIONS.flatMap((g) => g.items.map((s) => s.id))
    expect(ids[0]).toBe('topology')
    expect(new Set(ids).size).toBe(ids.length)
    expect(ids).toEqual(expect.arrayContaining(['topology', 'health', 'namespaces', 'tenants', 'applications']))
  })

  it('falls back to the first page for an unknown address', () => {
    expect(sectionOf('nope').id).toBe('topology')
    expect(sectionOf('tenants').id).toBe('tenants')
  })

  it('writes the side menu second line from the live numbers', () => {
    expect(line('topology', { groups: 1, members: 2 })).toBe('1 group · 2 members')
    expect(line('topology', {})).toBe('Groups and members')
    expect(line('health', { rps: 1.25, p95: 7 })).toBe('1.3 req/s · p95 7 ms')
  })

  it('reads a link to a row: the section, the item and a second item', () => {
    expect(linkOf('#/health/group-a')).toMatchObject({ id: 'group-a', sub: '' })
    expect(linkOf('#/health/group-a').section.id).toBe('health')
    expect(linkOf('#/tenants/acme/alice')).toMatchObject({ id: 'acme', sub: 'alice' })
    expect(linkOf('#/tenants').id).toBe('')
  })

  it('decodes an item and writes it back the same', () => {
    const link = linkOf('#/namespaces/ns%2Fone%20two')
    expect(link.id).toBe('ns/one two')
    expect(hashOf('namespaces', link.id)).toBe('#/namespaces/ns%2Fone%20two')
    expect(hashOf('health')).toBe('#/health')
    expect(hashOf('tenants', 'acme', 'alice')).toBe('#/tenants/acme/alice')
  })

  it('gives an unknown section, or a broken item, no row', () => {
    expect(linkOf('#/nope/x')).toMatchObject({ id: '', sub: '' })
    expect(linkOf('#/nope/x').section.id).toBe('topology')
    expect(linkOf('#/health/%E0%A4%A').id).toBe('')
    expect(linkOf('').section.id).toBe('topology')
  })
})
