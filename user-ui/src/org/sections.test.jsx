import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, screen, fireEvent, cleanup } from '@testing-library/react'
import { SideMenu } from '@quantumwake/terminal-ux-components'
import { upcoming, sectionOf, visibleSections, describe as describeSection } from './sections'

it('the side menu counts the members that signed in, not their tokens', () => {
  expect(describeSection('sessions', { members: [], session_counts: { a: 17, b: 1, c: 0 } })).toBe('2 in the last 15 minutes')
})

describe('upcoming: the "Clusters" entry', () => {
  afterEach(cleanup)

  it('shows nothing when the setting is off, missing or unknown', () => {
    expect(upcoming({ clusters: 'off' })).toEqual([])
    expect(upcoming({})).toEqual([])
    expect(upcoming(undefined)).toEqual([])
    expect(upcoming({ clusters: 'on' })).toEqual([])
  })

  it('is one disabled entry with "Coming soon" when the setting is soon', () => {
    const items = upcoming({ clusters: 'soon' })
    expect(items).toHaveLength(1)
    expect(items[0]).toMatchObject({ id: 'clusters', label: 'Clusters', description: 'Coming soon', disabled: true })
  })

  it('is not a section: no route, no search entry', () => {
    expect(visibleSections(true).map((s) => s.id)).not.toContain('clusters')
    expect(sectionOf('clusters', true).id).toBe('overview')
  })

  it('renders disabled in the library side menu and never selects', () => {
    const onSelect = vi.fn()
    const items = upcoming({ clusters: 'soon' }).map(({ icon, ...item }) => item)
    render(<SideMenu groups={[{ id: 'upcoming', items }]} onSelect={onSelect} collapseToggle={false} />)
    const entry = screen.getByRole('button', { name: /Clusters/ })
    expect(entry.disabled).toBe(true)
    expect(entry.textContent).toContain('Coming soon')
    fireEvent.click(entry)
    expect(onSelect).not.toHaveBeenCalled()
  })
})

describe('describe: the side menu counts', () => {
  it('does not count a retired seat', () => {
    const left = { username: 'old', retired_at: '2026-12-01T00:00:00Z' }
    expect(describeSection('members', { members: [], people: [{ username: 'alice' }, left] })).toBe('1 member')
    expect(describeSection('members', { members: [{ username: 'alice' }, { username: 'bob' }, left] })).toBe('2 members')
  })

  it('counts members from the people list, not the graph seats a member sees', () => {
    // A non-admin's graph carries only their own seat; the people list carries everyone.
    const g = { members: [{ username: 'me' }], people: [{ username: 'me' }, { username: 'ada' }, { username: 'bob' }] }
    expect(describeSection('members', g)).toBe('3 members')
  })

  it('falls back to the graph seats with no people list', () => {
    expect(describeSection('members', { members: [{ username: 'me' }] })).toBe('1 member')
  })

  it('counts namespaces from the graph (the server narrows it per seat)', () => {
    expect(describeSection('namespaces', { namespace_count: 1 })).toBe('1 namespace')
  })
})

describe('the Plugins section', () => {
  const ids = (admin, config) => visibleSections(admin, config).map((s) => s.id)

  it('is hidden when no plugin is configured', () => {
    expect(ids(true, { plugins: [] })).not.toContain('plugins')
    expect(ids(true, {})).not.toContain('plugins')
    expect(ids(true)).not.toContain('plugins')
    expect(sectionOf('plugins', true, { plugins: [] }).id).toBe('overview')
  })

  it('is hidden from a member, whatever is configured', () => {
    const config = { plugins: ['https://plugin.example.com'] }
    expect(ids(false, config)).not.toContain('plugins')
    expect(sectionOf('plugins', false, config).id).toBe('overview')
  })

  it('shows to an admin when a plugin is configured', () => {
    const config = { plugins: ['https://plugin.example.com'] }
    expect(ids(true, config)).toContain('plugins')
    expect(sectionOf('plugins', true, config).id).toBe('plugins')
  })
})

describe('the Teams section (RFC-0039)', () => {
  const ids = (admin, config) => visibleSections(admin, config).map((s) => s.id)

  it('is hidden until the directory answers the team routes, for an administrator and for a member', () => {
    expect(ids(true, {})).not.toContain('teams')
    expect(ids(true, { teams: [] })).not.toContain('teams')
    expect(ids(true, { teams: ['teams'] })).toContain('teams')
    expect(ids(false, { teams: ['teams'] })).toContain('teams')
  })

  it('sits after Grants and answers its own page, else the overview', () => {
    const all = ids(true, { teams: ['teams'] })
    expect(all.indexOf('teams')).toBe(all.indexOf('grants') + 1)
    expect(sectionOf('teams', true, { teams: ['teams'] }).id).toBe('teams')
    expect(sectionOf('teams', true, {}).id).toBe('overview')
  })

  it('counts the teams in the side menu', () => {
    expect(describeSection('teams', { teams: [{}, {}] })).toBe('2 teams')
    expect(describeSection('teams', { teams: [{}] })).toBe('1 team')
    expect(describeSection('teams', {})).toBe('0 teams')
  })
})
