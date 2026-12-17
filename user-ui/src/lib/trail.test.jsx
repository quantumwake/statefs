import { it, expect, afterEach } from 'vitest'
import { act, cleanup, renderHook } from '@testing-library/react'
import { useTrail } from './trail'

afterEach(cleanup)

it('a link inside the properties has a way back; a new selection starts again', () => {
  const { result } = renderHook(useTrail)
  const at = () => [result.current.sel, result.current.last]
  act(() => result.current.select('member'))
  expect(at()).toEqual(['member', null])
  act(() => result.current.follow('credential'))
  act(() => result.current.follow('session'))
  expect(at()).toEqual(['session', 'credential'])
  act(() => result.current.back())
  expect(at()).toEqual(['credential', 'member'])
  act(() => result.current.back())
  expect(at()).toEqual(['member', null])
  act(() => result.current.follow('credential'))
  act(() => result.current.select('other'))
  expect(at()).toEqual(['other', null])
  act(() => result.current.back())
  expect(at()).toEqual([null, null])
})
