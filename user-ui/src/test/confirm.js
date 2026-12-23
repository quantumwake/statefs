// The question that a change asks before it runs. Its action button says the
// action, so a test names it: accept('Stop sharing'). With no name it presses the
// one beside "Cancel".
import { expect } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'

export function acceptButton() {
  const cancel = screen.queryAllByRole('button', { name: 'Cancel' }).at(-1)
  return cancel ? cancel.nextElementSibling : null
}

export function accept(name) {
  const b = acceptButton()
  if (!b) throw new Error('no question is open')
  if (name) expect(b.textContent).toBe(name)
  fireEvent.click(b)
}
