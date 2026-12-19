// openRows.test.jsx — the open rows of a list: toggle, a link, a rename,
// and a deleted row forgotten.
import { it, expect } from 'vitest'
import { renderHook, act } from '@testing-library/react'
import { useOpenRows } from './openRows'

it('toggles a row, and several rows can be open', () => {
  const { result } = renderHook(() => useOpenRows())
  act(() => result.current.toggle('a'))
  act(() => result.current.toggle('b'))
  expect([...result.current.open]).toEqual(['a', 'b'])
  act(() => result.current.toggle('a'))
  expect([...result.current.open]).toEqual(['b'])
})

it('a link opens its row', () => {
  const { result } = renderHook(() => useOpenRows('x'))
  expect(result.current.isOpen('x')).toBe(true)
})

it('a rename keeps the row open under the new name', () => {
  const { result } = renderHook(() => useOpenRows())
  act(() => result.current.toggle('old'))
  act(() => result.current.move('old', 'new'))
  expect([...result.current.open]).toEqual(['new'])
})

it('retain forgets a deleted row, so a later row of the same name starts closed', () => {
  const { result } = renderHook(() => useOpenRows())
  act(() => { result.current.toggle('ops'); result.current.toggle('dev') })
  const before = result.current.open
  act(() => result.current.retain(['ops', 'dev']))
  expect(result.current.open).toBe(before) // nothing gone: the same set, no render
  act(() => result.current.retain(['dev']))
  expect([...result.current.open]).toEqual(['dev'])
  act(() => result.current.retain(['dev', 'ops'])) // ops made again
  expect(result.current.isOpen('ops')).toBe(false)
})
