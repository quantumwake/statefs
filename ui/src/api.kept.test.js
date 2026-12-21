import { afterEach, expect, it, vi } from 'vitest'
import { api } from './api'

afterEach(() => vi.unstubAllGlobals())
const answer = (status, body) => { const f = vi.fn(async () => ({ ok: status < 400, status, json: async () => body })); vi.stubGlobal('fetch', f); return f }

it.each([
  ['the days', 200, { namespaces: [], retention_days: 14 }, 14],
  ['a directory that keeps nothing', 503, {}, 0],
  ['an older directory: its ordinary list, with no days', 200, { namespaces: [{ namespace: 'n' }] }, 0],
])('keptDays: %s', async (_n, status, body, want) => {
  const f = answer(status, body)
  expect(await api.keptDays('a b')).toBe(want)
  expect(f.mock.calls[0][0]).toContain('/api/v1/cluster/namespaces?deleted=true&tenant=a%20b')
})

it('keptDays: another error is not "keeps nothing"', async () => {
  answer(500, {})
  await expect(api.keptDays('acme')).rejects.toThrow()
})
