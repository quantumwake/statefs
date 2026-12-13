import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import PluginConnect from './PluginConnect'
import { api, signOut } from '../api'
import { clear } from '../lib/cache'
import * as People from '../lib/pluginPeople'
import { TALK } from '../test/pluginFixtures'

const URL_ = 'https://slack-gw.example.com'
const CODE = 'c0de_ABCDEFGHIJKLMNOP'
const CARD = { slack_user: 'U07DANA', name: 'Dana', team: 'T1', team_name: 'Acme', organization: 'acme', member: 'dana', expires_at: '' }

function network(routes) {
  const calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const key = `${init.method || 'GET'} ${String(url).split('?')[0]}`
    calls.push({ key, init, body: init.body ? JSON.parse(init.body) : undefined })
    const hit = typeof routes[key] === 'function' ? routes[key](init) : routes[key]
    const [status, body] = hit || [404, { error: 'not found', code: 'not_found' }]
    return { ok: status < 300, status, json: async () => body }
  })
  return calls
}
const base = (over = {}) => ({
  'POST /auth/token': [200, { token: 'acting-token', tenant: 'acme', memberships: ['acme'], claims: { sub: 'dana', tenant: 'acme', is_admin: false } }],
  [`GET ${URL_}/v1/plugin`]: [200, TALK],
  [`POST ${URL_}/v1/slack/people/lookup`]: [200, CARD],
  [`POST ${URL_}/v1/slack/people`]: [200, { slack_user: 'U07DANA', member: 'dana' }],
  ...over,
})
const show = (props = {}) => render(
  <ThemeProvider theme={defaultTheme}>
    <PluginConnect config={{ plugins: [URL_], product: { name: 'statefs' } }} plugin="slack" onLeave={vi.fn()} onEnter={vi.fn()} {...props} />
  </ThemeProvider>,
)

describe('PluginConnect', () => {
  beforeEach(() => { signOut(); clear(); sessionStorage.clear() })
  afterEach(cleanup)
  const signIn = async (routes) => { const calls = network(routes); await api.login('dana', 'demo', 'acme'); return calls }

  it('shows only what the plugin answered, and connects only on the click', async () => {
    const calls = await signIn(base())
    People.holdConnect({ plugin: 'slack', code: CODE })
    show()
    expect(await screen.findByText('U07DANA')).toBeTruthy()
    expect(screen.getByText(/Connect the Slack user/)).toBeTruthy()
    expect(calls.some((c) => c.key === `POST ${URL_}/v1/slack/people`)).toBe(false)
    fireEvent.click(screen.getByRole('button', { name: 'Connect' }))
    expect(await screen.findByText('Connected')).toBeTruthy()
    // the result stays: dropping the used code does not turn the card into "no link"
    await new Promise((r) => setTimeout(r, 50))
    expect(screen.getByText('Connected')).toBeTruthy()
    expect(screen.queryByText(/no connect link/)).toBeNull()
    const sent = calls.filter((c) => c.key.startsWith(`POST ${URL_}`))
    expect(sent.map((c) => c.body)).toEqual([{ code: CODE }, { code: CODE }])
    // the person's own token, and no member name from home
    expect(sent.every((c) => c.init.headers.Authorization === 'Bearer acting-token')).toBe(true)
    expect(People.heldConnect()).toBeNull()
  })

  it('says so when no link is held', async () => {
    await signIn(base())
    show()
    expect(await screen.findByText(/no connect link to use here/)).toBeTruthy()
  })

  it('an expired code is dropped and said in words', async () => {
    await signIn(base({ [`POST ${URL_}/v1/slack/people/lookup`]: [410, { error: 'gone', code: 'code_expired' }] }))
    People.holdConnect({ plugin: 'slack', code: CODE })
    show()
    expect(await screen.findByText(/type \/statefs connect again/)).toBeTruthy()
    expect(People.heldConnect()).toBeNull()
  })

  it('enters the organization the code names, once', async () => {
    await signIn(base({ [`POST ${URL_}/v1/slack/people/lookup`]: [200, { ...CARD, organization: 'globex' }] }))
    People.holdConnect({ plugin: 'slack', code: CODE })
    const onEnter = vi.fn(async () => {})
    show({ onEnter })
    await vi.waitFor(() => expect(onEnter).toHaveBeenCalledWith('globex'))
    cleanup()
    show({ onEnter })
    expect(await screen.findByText(/This link is for another organization/)).toBeTruthy()
    expect(onEnter).toHaveBeenCalledTimes(1)
  })

  it('a refused connect keeps the card and says why', async () => {
    await signIn(base({ [`POST ${URL_}/v1/slack/people`]: [409, { error: 'taken', code: 'member_taken' }] }))
    People.holdConnect({ plugin: 'slack', code: CODE })
    show()
    fireEvent.click(await screen.findByRole('button', { name: 'Connect' }))
    expect(await screen.findByText(/already connected to another Slack user/)).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Connect' }).disabled).toBe(true)
  })
})
