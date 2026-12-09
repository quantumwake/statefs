import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, screen, fireEvent, cleanup } from '@testing-library/react'
import { SideMenu } from '@quantumwake/terminal-ux-components'
import { upcoming, sectionOf, visibleSections, describe as describeSection } from './sections'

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
