// graphkit is the same in the two consoles (see layouts.js). Each console
// is its own package and its own image, so each has a copy of these files.
// This test fails when the copies differ: change both. It runs in both
// consoles; from either copy, three levels up is the repository root.
// Paths, not file URLs: home's tests run in jsdom, whose URL node:fs
// does not take.
import { readFileSync, readdirSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '../../..')
const dir = (app) => join(root, app, 'src', 'graphkit')
const read = (app, f) => readFileSync(join(dir(app), f), 'utf8')

describe('the graph files that the two consoles share', () => {
  it('are the same files', () => {
    expect(readdirSync(dir('ui')).sort()).toEqual(readdirSync(dir('user-ui')).sort())
  })
  it('have the same text', () => {
    const files = readdirSync(dir('ui'))
    expect(files.length).toBeGreaterThan(4)
    for (const f of files) expect(read('ui', f), f).toBe(read('user-ui', f))
  })
})
