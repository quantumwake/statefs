// TeamDialogs.order.test.jsx — after a rename the cached team list takes the stored
// name first (onDone patches it), and only then is the list read again. A read that
// started before the patch is discarded as older, so the order decides whether the
// read that confirms the rename is kept.
import { it, expect, vi, afterEach } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'

const order = []
vi.mock('../../lib/cache', async (orig) => ({ ...(await orig()), invalidate: (k) => order.push(`read ${k}`) }))
vi.mock('../../api', async (orig) => {
  const real = await orig()
  return { ...real, api: { ...real.api, renameTeam: vi.fn(async () => ({ name: 'editors' })), addTeam: vi.fn(async () => ({ team: { name: 'Café' } })) } }
})
import { TeamDialog } from './TeamDialogs'

afterEach(() => { cleanup(); order.length = 0 })

it.each([
  ['a rename', { team: 'writers' }, ' editors ', 'editors'],
  ['a new team', { team: '' }, 'Café', 'Café'],
])('%s: the stored name reaches onDone before the list is read again', async (_, target, typed, stored) => {
  const onDone = vi.fn((name) => order.push(`done ${name}`))
  render(<ThemeProvider theme={defaultTheme}><TeamDialog target={target} onClose={() => {}} onDone={onDone} log={() => {}} /></ThemeProvider>)
  const input = screen.getByRole('textbox')
  fireEvent.change(input, { target: { value: typed } })
  fireEvent.click(screen.getByRole('button', { name: target.team ? 'Rename' : 'Make the team' }))
  await waitFor(() => expect(onDone).toHaveBeenCalled())
  expect(order[0]).toBe(`done ${stored}`)
  expect(order.indexOf('read teams')).toBeGreaterThan(0)
})
