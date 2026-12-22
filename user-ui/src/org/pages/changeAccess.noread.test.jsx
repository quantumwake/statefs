// A key without read cannot read the access views, so the window could not say
// what a removal changes. It offers read, and read and write, it says why the
// rest is missing, and it sends no read of the access.
import { it, expect, vi, afterEach, beforeEach } from 'vitest'
import { render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { AccessWords, ChangeAccess } from './changeAccess'
import { NO_READ } from './grantRemoval'
import { changeButton, choices, chosen, openChange, saveChoice } from '../../test/changeAccess'

const carol = { id: 'm-carol', username: 'carol', kind: 'person' }
const teamRow = { username: 'carol', namespace: 'ns-1', access: 'write', kinds: [], source: 'reviewers', teams: ['reviewers'], replaces: [] }
const reads = []
beforeEach(async () => {
  signOut(); reads.length = 0
  global.fetch = vi.fn(async (url) => {
    if (!String(url).includes('/auth/token')) reads.push(String(url))
    return { ok: true, status: 200, json: async () => (String(url).includes('/auth/token') ? { token: 't', tenant: 'acme', claims: { sub: 'alice', tenant: 'acme', membership: 'm-alice', is_admin: true, caps: ['manage'] } } : { items: [], grants: [] }) }
  })
  await api.login('alice', 'x', 'acme')
})
afterEach(cleanup)
const draw = (over = {}) => {
  const save = vi.fn(async () => {})
  const pair = { x: teamRow, who: 'carol', ns: 'release-notes', member: carol, meta: undefined, kept: null }
  const { container } = render(
    <ThemeProvider theme={defaultTheme}>
      <AccessWords {...pair} {...over} />
      <ChangeAccess {...pair} manage owner={false} people={[carol]} self={false} canLeave={() => true} onMore={vi.fn()} ask={vi.fn()} save={save} {...over} />
    </ThemeProvider>,
  )
  return { container, save }
}

it('through a team: read and write only, no team part, the reason why, and no read is sent', async () => {
  const { container, save } = draw()
  expect(screen.queryByRole('button', { name: /through the team/ })).toBeNull() // the explanation needs read
  const win = await openChange(container)
  expect(choices(win)).toEqual(['Same as the team', 'Read', 'Read and write']) // the first is what it has now
  expect(chosen(win)).toBe('Same as the team')
  expect(win.getByText(NO_READ)).toBeTruthy()
  expect(win.queryByRole('button', { name: /^(Take|Stop|Types|Full)/ })).toBeNull()
  await saveChoice(win, 'Read')
  await waitFor(() => expect(save).toHaveBeenCalledWith({ namespace: 'ns-1', username: 'carol', access: 'read' }))
  expect(reads).toEqual([])
})

it('a grant of its own with no team: no choice that takes it away', async () => {
  const { container } = draw({ x: { ...teamRow, source: 'direct', teams: [] } })
  expect(choices(await openChange(container))).toEqual(['Read', 'Read and write'])
})

it('an owner whom a team locks out: the reason, and no button', () => {
  const { container } = draw({ manage: false, owner: true })
  expect(changeButton(container)).toBeNull()
  expect(screen.getByText(NO_READ)).toBeTruthy()
})

it('types of posts that a save can take away are never silent, and a save that keeps them says nothing', async () => {
  const win = await openChange(draw({ x: { ...teamRow, kinds: ['post.decision'] } }).container)
  expect(win.queryByText(/can lose types of posts/)).toBeNull()
  fireEvent.click(win.getByRole('radio', { name: 'Read and write' }))
  expect(win.getByText('carol can lose types of posts.')).toBeTruthy()
  cleanup()
  const own = await openChange(draw({ x: { ...teamRow, access: 'read', source: 'direct', teams: [] } }).container)
  fireEvent.click(own.getByRole('radio', { name: 'Read and write' }))
  expect(own.queryByText(/can lose types of posts/)).toBeNull()
})
