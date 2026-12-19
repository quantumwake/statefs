// @vitest-environment jsdom
// useReveal: a linked row scrolls into view once the page has drawn it.
import { afterEach, describe, expect, it } from 'vitest'
import { cleanup, render } from '@testing-library/react'
import { useReveal, rowId } from './openRows'

function Page({ linked, ready }) {
  useReveal('group', linked, ready)
  return <ul><li id={rowId('group', 'g-a')}>a</li><li id={rowId('group', 'g-b')}>b</li></ul>
}

const record = () => {
  const seen = []
  Element.prototype.scrollIntoView = function scroll(o) { seen.push([this.id, o]) }
  return seen
}
afterEach(() => { cleanup(); delete Element.prototype.scrollIntoView })

describe('useReveal', () => {
  it('scrolls the linked row to the top of the view', () => {
    const seen = record()
    render(<Page linked="g-b" ready />)
    expect(seen).toEqual([['group-g-b', { block: 'start' }]])
  })

  it('waits until the page is ready, then scrolls once', () => {
    const seen = record()
    const { rerender } = render(<Page linked="g-a" ready={false} />)
    expect(seen).toEqual([])
    rerender(<Page linked="g-a" ready />)
    expect(seen.map((s) => s[0])).toEqual(['group-g-a'])
    rerender(<Page linked="g-a" ready />)
    expect(seen).toHaveLength(1)
  })

  it('does nothing without a link, and survives a row that is not there', () => {
    const seen = record()
    render(<Page linked="" ready />)
    expect(seen).toEqual([])
    cleanup()
    expect(() => render(<Page linked="g-zzz" ready />)).not.toThrow()
    expect(seen).toEqual([])
  })
})
