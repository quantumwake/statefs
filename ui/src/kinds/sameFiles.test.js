// The limit screens (RFC-0035) are the same in the two consoles. Each
// console is its own package and its own image, so each has a copy of these
// files. This test fails when the copies differ: change both.
import { readFileSync, readdirSync } from 'node:fs'
import { describe, expect, it } from 'vitest'

const read = (path) => readFileSync(new URL(path, import.meta.url), 'utf8')
const files = ['lib/allowedKinds.js', 'lib/sponsors.js', ...readdirSync(new URL('../../../user-ui/src/kinds/', import.meta.url)).map((f) => 'kinds/' + f)]

describe('the files that the two consoles share', () => {
  it('are the same', () => {
    expect(files.length).toBeGreaterThan(3)
    for (const f of files) expect(read('../' + f), f).toBe(read('../../../user-ui/src/' + f))
  })
})
