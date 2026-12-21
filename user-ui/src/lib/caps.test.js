import { it, expect } from 'vitest'
import { holds } from './caps'

it.each([
  [['own'], 'own', true], [['manage'], 'own', true], [['manage'], 'manage', true],
  [['manage'], 'read', false], [['manage'], 'write', false], [['own'], 'manage', false], [['read'], 'own', false], [[], 'read', false],
])('%o holds %s: %s', (caps, cap, want) => expect(holds({ caps }, cap)).toBe(want))

it('a token with no list is a full sign-in', () => {
  expect(holds({}, 'manage')).toBe(true)
  expect(holds(null, 'read')).toBe(true)
})
