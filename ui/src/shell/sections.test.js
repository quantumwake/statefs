import { describe, expect, it } from 'vitest'
import { SECTIONS, describe as line, sectionOf } from './sections'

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
})
