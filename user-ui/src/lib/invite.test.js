import { describe, it, expect } from 'vitest'
import { parseInvite, fragmentToken } from './invite'

describe('parseInvite: a pasted invitation link or code', () => {
  it('reads the code out of a whole link', () => {
    expect(parseInvite('https://home.example.test/join#pi_Abc-123_x')).toBe('pi_Abc-123_x')
    expect(parseInvite('  http://home.statefs.localhost:8497/join#pi_abc  ')).toBe('pi_abc')
  })
  it('takes a bare code as it is', () => {
    expect(parseInvite('pi_abc')).toBe('pi_abc')
    expect(parseInvite('  pi_abc\n')).toBe('pi_abc')
  })
  it('reads a link without its scheme or host', () => {
    expect(parseInvite('/join#pi_abc')).toBe('pi_abc')
    expect(parseInvite('join#pi_abc')).toBe('pi_abc')
  })
  it('finds no code in a link whose code was cut off', () => {
    expect(parseInvite('https://home.example.test/join')).toBe('')
    expect(parseInvite('https://home.example.test/join#')).toBe('')
    expect(parseInvite('home.example.test/join')).toBe('')
  })
  it('finds no code in empty text or text with spaces', () => {
    expect(parseInvite('')).toBe('')
    expect(parseInvite('   ')).toBe('')
    expect(parseInvite('my code is pi_abc')).toBe('')
  })
  it('leaves deciding whether a code is real to the server', () => {
    expect(parseInvite('not-a-real-code')).toBe('not-a-real-code')
  })
})

describe('fragmentToken', () => {
  it('takes what follows the fragment mark, or the whole text', () => {
    expect(fragmentToken('https://h.example/enroll?p=1#en_abc')).toBe('en_abc')
    expect(fragmentToken(' en_abc ')).toBe('en_abc')
  })
})
