// shellWord: each word comes back from a real POSIX shell exactly as it went
// in, so a line made with it runs one command with these words, and nothing else.
import { describe, expect, it } from 'vitest'
import { spawnSync } from 'node:child_process'
import { shellWord } from './shellWord'

// echoBack runs `printf %s <quoted word>` in /bin/sh and answers what it printed.
const echoBack = (w) => {
  const r = spawnSync('/bin/sh', ['-c', 'printf %s ' + shellWord(w)], { encoding: 'utf8' })
  expect(r.status).toBe(0)
  return r.stdout
}

describe('shellWord', () => {
  it('leaves a plain word as it is', () => {
    for (const w of ['acme.helper', 'bo@example.test', 'https://dir.example/enroll', 'a_b-c:d']) expect(shellWord(w)).toBe(w)
  })

  it('quotes a hard word, and the shell reads it back unchanged', () => {
    const hard = [
      "it's", 'a b', '$(echo injected)', '`id`', 'a;b', 'a\nb', 'a|b&c', '$HOME', '*', '"x"', '',
      "https://dir.example/enroll?p=1#en_a'b", "''", "'\\''",
    ]
    for (const w of hard) {
      expect(shellWord(w)).not.toBe(w)
      expect(echoBack(w)).toBe(w)
    }
  })
})
