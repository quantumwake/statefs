// RowActions.noread.test.jsx — a key without read cannot read the access views,
// so no removal could show its result first: its removal buttons are not
// offered, it is told why, and Change stays.
import { it, expect, vi, afterEach } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { RowActions, NO_READ } from './grantRemoval'

afterEach(cleanup)
const teamRow = { username: 'carol', namespace: 'ns-1', access: 'write', kinds: [], source: 'reviewers' }
const draw = (readable) => render(
  <ThemeProvider theme={defaultTheme}>
    <RowActions x={teamRow} manage owner={false} ns="release-notes" who="carol" teams={['reviewers']} self={false} canLeave={() => true}
      onChange={vi.fn()} ask={vi.fn()} readable={readable} />
  </ThemeProvider>,
)

it('a key with read is offered every removal', () => {
  draw(true)
  expect(screen.getByRole('button', { name: 'No access for carol here' })).toBeTruthy()
  expect(screen.getByRole('button', { name: 'Remove the grant of team reviewers on release-notes' })).toBeTruthy()
  expect(screen.queryByText(NO_READ)).toBeNull()
})

it('a key without read is offered no removal, is told why, and keeps Change', () => {
  draw(false)
  expect(screen.queryByRole('button', { name: /No access|Remove/ })).toBeNull()
  expect(screen.getByText(NO_READ)).toBeTruthy()
  expect(screen.getByRole('button', { name: 'Change' })).toBeTruthy()
})
