// A short list is only its rows; a long one gets a search field and a limit.
import { it, expect, afterEach } from 'vitest'
import { render, screen, fireEvent, cleanup } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { LONG, LongList } from './LongList'

afterEach(cleanup)
const show = (n) => render(<ThemeProvider theme={defaultTheme}><LongList rows={Array.from({ length: n }, (_, i) => `games-${i}`)} textOf={(r) => r} label="Shared with it">{(r) => <p key={r}>{r}</p>}</LongList></ThemeProvider>)

it('at the limit: every row, no search field', () => {
  show(LONG)
  expect(screen.getAllByText(/^games-/)).toHaveLength(LONG)
  expect(screen.queryByRole('textbox')).toBeNull()
})

it('over the limit: a search field, a count, and a box that the keyboard can scroll', () => {
  show(250)
  expect(screen.getByRole('group', { name: 'Shared with it' }).tabIndex).toBe(0)
  expect(screen.queryByRole('status')).toBeNull()
  fireEvent.change(screen.getByRole('textbox', { name: 'Search: Shared with it' }), { target: { value: ' GAMES-24 ' } })
  expect(screen.getAllByText(/^games-/)).toHaveLength(11) // 24, 240 to 249
  expect(screen.getByRole('status').textContent).toBe('11 of 250')
  fireEvent.change(screen.getByRole('textbox'), { target: { value: 'nothing here' } })
  expect(screen.getByText('Nothing matches.')).toBeTruthy()
})
