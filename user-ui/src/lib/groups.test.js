import { describe, it, expect } from 'vitest'
import {
  GROUP_SHARED, GROUP_PRIVATE, GROUP_DATA, GROUP_ALL, DEFAULT_GROUP, GROUP_HELP,
  classKey, groupParams, classesOf, groupChips, groupEmpty,
} from './groups'

// The directory's counts for the PR's example: three channels, twelve
// session records, two raw data namespaces.
const COUNTS = {
  all: 17, unclassified: 2, truncated: false,
  classes: [{ class: 'private', count: 12 }, { class: 'session', count: 12 }, { class: 'shared', count: 3 }],
}

describe('groups', () => {
  it('opens on Shared', () => {
    expect(DEFAULT_GROUP).toBe(GROUP_SHARED)
  })

  it('maps each group to its search parameters', () => {
    expect(groupParams(GROUP_SHARED)).toEqual({ class: 'shared' })
    expect(groupParams(GROUP_PRIVATE)).toEqual({ class: 'private' })
    expect(groupParams(classKey('session'))).toEqual({ class: 'session' })
    expect(groupParams(GROUP_DATA)).toEqual({ unclassified: true })
    expect(groupParams(GROUP_ALL)).toEqual({})
    expect(groupParams('class:')).toEqual({})
  })

  it('never lets a product class collide with Data or All', () => {
    expect(classKey('data')).not.toBe(GROUP_DATA)
    expect(classKey('all')).not.toBe(GROUP_ALL)
    expect(groupParams(classKey('all'))).toEqual({ class: 'all' })
  })

  it('reads classes from a scope', () => {
    expect(classesOf({ class: ['private', 'session', 'private'] })).toEqual(['private', 'session'])
    expect(classesOf({ class: 'shared' })).toEqual(['shared'])
    expect(classesOf({ class: [7, '', null, 'x'] })).toEqual(['x'])
    expect(classesOf({})).toEqual([])
    expect(classesOf(undefined)).toEqual([])
  })

  it('builds Shared, Private, Data, All, then the other classes, with counts', () => {
    expect(groupChips(COUNTS)).toEqual([
      { key: GROUP_SHARED, name: 'Shared', count: 3 },
      { key: GROUP_PRIVATE, name: 'Private', count: 12 },
      { key: GROUP_DATA, name: 'Data', count: 2 },
      { key: GROUP_ALL, name: 'All', count: 17 },
      { key: 'class:session', name: 'Session', count: 12 },
    ])
  })

  it('shows the four fixed chips without numbers before counts arrive', () => {
    expect(groupChips(null).map((c) => [c.key, c.count])).toEqual([
      [GROUP_SHARED, undefined], [GROUP_PRIVATE, undefined], [GROUP_DATA, undefined], [GROUP_ALL, undefined],
    ])
  })

  it('shows zero for a well-known group the caller has none of', () => {
    const chips = groupChips({ all: 2, unclassified: 2, classes: [] })
    expect(chips.find((c) => c.key === GROUP_SHARED).count).toBe(0)
    expect(chips.find((c) => c.key === GROUP_PRIVATE).count).toBe(0)
  })

  it('keeps the chosen chip when a search empties its class', () => {
    const chips = groupChips({ all: 0, unclassified: 0, classes: [] }, classKey('session'))
    expect(chips.at(-1)).toEqual({ key: 'class:session', name: 'Session', count: 0 })
  })

  it('says private is not a permission', () => {
    expect(GROUP_HELP).toMatch(/do not change who can open/)
  })

  it('words an empty group', () => {
    expect(groupEmpty(GROUP_ALL)).toBe('No namespaces yet')
    expect(groupEmpty(GROUP_SHARED)).toMatch(/labelled shared/)
  })
})
