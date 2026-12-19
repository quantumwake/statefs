// The types of posts of a link, on the page of the plugin.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, waitFor, cleanup, within } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import Plugins from './Plugins'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { POSTS } from '../../test/pluginFixtures'

const GW = 'https://slack-gw.example.com'
const LINK = { conversation: 'support', conversation_id: 'ns-1', channel: 'C1', channel_name: '#support', state: 'running' }
const log = vi.fn()
let posts, stored, answer, gone

beforeEach(async () => {
  signOut(); clear(); log.mockClear(); posts = []; stored = []; answer = null; gone = false
  global.fetch = vi.fn(async (url, init = {}) => {
    const key = `${init.method || 'GET'} ${String(url).split('?')[0]}`
    const ok = (body) => ({ ok: true, status: 200, json: async () => body })
    if (key === 'POST /auth/token') return ok({ token: 't', tenant: 'acme', memberships: ['acme'], claims: { sub: 'alice', tenant: 'acme', is_admin: true } })
    if (key === `GET ${GW}/v1/plugin`) return ok(POSTS)
    if (key === `GET ${GW}/v1/slack`) return ok({ connected: true, team_name: 'Acme', links: gone ? [] : [stored === undefined ? LINK : { ...LINK, kinds: stored }] })
    if (key === `POST ${GW}/v1/slack/links`) {
      const b = JSON.parse(init.body); posts.push(b)
      if (answer) return answer
      stored = b.kinds
      return ok({ ...LINK, kinds: stored })
    }
    if (key.startsWith(`GET ${GW}`)) return ok([])
    return ok({ members: [], namespaces: [], grants: [] })
  })
  await api.login('alice', 'demo', 'acme')
})
afterEach(cleanup)

const open = async () => {
  render(<ThemeProvider theme={defaultTheme}><Plugins ctx={{ log }} config={{ plugins: [GW] }} /></ThemeProvider>)
  fireEvent.click(await screen.findByRole('button', { name: /^Open\b/ }))
  await screen.findByText('support → #support')
}
// A link opens under its row; its types of posts are the first part.
const linkRow = () => screen.getByRole('button', { name: /^support → #support/ })
const openTypes = async () => { await open(); fireEvent.click(linkRow()); await screen.findByText('Types of posts') }
const box = (name) => screen.getByRole('checkbox', { name })
const on = (name) => (box(name).getAttribute('aria-checked') ?? String(box(name).checked)) === 'true'

describe('types of posts of a link', () => {
  it('the row says what goes out, and the list starts on it', async () => {
    await openTypes()
    expect(screen.getByText('Goes out: Questions, Answers, Comments, Status, Reports, Results. The rest stays in statefs.')).toBeTruthy()
    expect([on('Questions'), on('Requests'), on('Claims')]).toEqual([true, false, false])
    expect(within(screen.getByRole('group', { name: 'Work' })).getAllByRole('checkbox')).toHaveLength(4)
    expect(screen.getByRole('button', { name: 'Save' }).disabled).toBe(true) // nothing changed yet
  })

  it('work posts turned on: the same link is sent with the list, and the row follows', async () => {
    await openTypes()
    fireEvent.click(box('Claims')); fireEvent.click(box('Requests'))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await screen.findByText('Saved. It applies to new posts.')
    expect(posts).toEqual([{ conversation: 'support', conversation_id: 'ns-1', channel: 'C1',
      kinds: ['post.question', 'post.answer', 'post.comment', 'post.status', 'post.report', 'post.artifact', 'post.request', 'post.claim'] }])
    await screen.findByText(/^Goes out: .*Results, Requests, Claims\./)
  })

  it('without questions it warns, and with nothing selected there is no save', async () => {
    stored = ['post.question']
    await openTypes()
    expect(screen.queryByText('Questions are off.')).toBeNull()
    fireEvent.click(box('Questions'))
    expect(screen.getByText('Questions are off.')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Save' }).disabled).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: 'Use the default' }))
    expect([on('Questions'), on('Requests')]).toEqual([true, false])
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(posts[0].kinds).toEqual([]))
  })

  it('a refused change says why, does not say "Saved", and keeps the selection', async () => {
    await openTypes()
    answer = { ok: true, status: 200, json: async () => ({ state: 'refused', reason: 'conversation_mismatch' }) }
    fireEvent.click(box('Requests'))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await screen.findByText('Conversation mismatch')
    expect(screen.queryByText(/^Saved/)).toBeNull()
    expect(on('Requests')).toBe(true)
    expect(log).not.toHaveBeenCalledWith(expect.stringContaining('saved'))
    answer = null // the link has its old list still, so a new try is not somebody else's change
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await screen.findByText('Saved. It applies to new posts.')
  })

  it('another admin changed the list meanwhile: nothing is saved, and their selection shows', async () => {
    await openTypes()
    fireEvent.click(box('Requests'))
    stored = ['post.question', 'post.claim']
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await screen.findByText(/Somebody else changed this list/)
    expect(posts).toEqual([])
    expect([on('Requests'), on('Claims'), on('Comments')]).toEqual([false, true, false])
    fireEvent.click(box('Requests')) // and a new try starts from there
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(posts.map((b) => b.kinds)).toEqual([['post.question', 'post.request', 'post.claim']]))
  })

  it('another admin removed the link meanwhile: a save does not make it again', async () => {
    await openTypes()
    gone = true
    fireEvent.click(box('Requests'))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(screen.queryByText('support → #support')).toBeNull())
    expect(posts).toEqual([])
  })

  it('two saves, one after the other', async () => {
    await openTypes()
    for (const name of ['Requests', 'Claims']) {
      fireEvent.click(box(name))
      fireEvent.click(screen.getByRole('button', { name: 'Save' }))
      await screen.findByText('Saved. It applies to new posts.')
    }
    expect(posts.map((b) => b.kinds.length)).toEqual([7, 8])
  })

  it('a refused link whose list was stored: the screen says both', async () => {
    await openTypes()
    answer = { ok: true, status: 200, json: async () => { stored = posts[0].kinds; return { state: 'refused', reason: 'not_member' } } }
    fireEvent.click(box('Requests'))
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await screen.findByText('The list is saved, but the link does not run now.')
    expect(screen.getByText(/In Slack, type \/invite @statefs/)).toBeTruthy()
  })

  it('the page reads the links again while a person selects: the change of somebody else is still found', async () => {
    await openTypes()
    fireEvent.click(box('Requests'))
    stored = ['post.question']
    const reads = () => global.fetch.mock.calls.filter(([u, i]) => u === `${GW}/v1/slack` && (i?.method || 'GET') === 'GET').length
    const before = reads()
    const clock = vi.spyOn(Date, 'now').mockReturnValue(Date.now() + 31000) // the page reads again after 30 s
    fireEvent(document, new Event('visibilitychange'))
    clock.mockRestore()
    await waitFor(() => expect(reads()).toBeGreaterThan(before))
    await screen.findByText('Goes out: Questions. The rest stays in statefs.')
    expect(on('Requests')).toBe(true) // the selection stays
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await screen.findByText(/Somebody else changed this list/)
    expect(posts).toEqual([])
  })

  it('a plugin whose links have no list shows no button', async () => {
    stored = undefined
    await open()
    expect(screen.queryByRole('button', { name: /^support → #support/ })).toBeNull() // a link with no list is a plain row, not a button
    expect(screen.getByText('support → #support')).toBeTruthy()
  })
})
