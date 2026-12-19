// The guide on the overview: who sees which job, what opens first, and that
// each button opens the right place. The last test keeps the words of the
// guide the same as the words on the screens that it names.
import { readFileSync } from 'node:fs'
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { guideFor, firstOpen, guideHidden, hideGuide } from '../lib/guide'
import { labelOf } from '../lib/allowedKinds'
import Guide from './pages/Guide'

const CHANNELS = [{ namespace: 'n1', display_name: 'support', scope: { kind: 'conversation', class: ['shared'] }, pinned_at: '2026-12-01T00:00:00Z' }]
const ids = (o) => guideFor(o).map((j) => j.id)
const admin = { admin: true, plugins: true, limits: true, channels: CHANNELS }

beforeEach(() => hideGuide(false))
afterEach(cleanup)

describe('the jobs', () => {
  it('an administrator sees all, and plugins only where the installation has them', () => {
    expect(ids(admin)).toEqual(['channel', 'agent', 'people', 'plugins', 'limits'])
    expect(ids({ ...admin, plugins: false })).toEqual(['channel', 'agent', 'people', 'limits'])
    expect(JSON.stringify(guideFor({ ...admin, plugins: false }))).not.toContain('Slack')
  })

  it('an administrator that cannot set limits is not told to', () => {
    expect(ids({ ...admin, limits: false })).toEqual(['channel', 'agent', 'people', 'plugins'])
  })

  it('a member sees no job that only an administrator can do', () => {
    expect(ids({ ...admin, admin: false })).toEqual(['channel', 'agent', 'people'])
    expect(JSON.stringify(guideFor({ ...admin, admin: false }))).not.toMatch(/Invite|limits/)
  })

  it('says "done" only for what the console can see', () => {
    expect(guideFor(admin).filter((j) => j.done).map((j) => j.id)).toEqual(['channel'])
    expect(guideFor({ ...admin, channels: undefined })[0].done).toBeFalsy()
  })

  it('opens the first job that is not done', () => {
    expect(firstOpen(guideFor({ ...admin, channels: [] }))).toBe('channel')
    expect(firstOpen(guideFor(admin))).toBe('agent')
  })
})

describe('the guide on the screen', () => {
  const show = () => {
    const f = { openDialog: vi.fn(), go: vi.fn(), select: vi.fn(), onHide: vi.fn(), log: vi.fn() }
    const jobs = guideFor(admin)
    render(<ThemeProvider theme={defaultTheme}><Guide jobs={jobs} first={firstOpen(jobs)} channels={CHANNELS} {...f} /></ThemeProvider>)
    return f
  }
  const jobs = () => guideFor(admin)
  const click = (name) => fireEvent.click(screen.getByRole('button', { name }))

  it('opens a dialog, a section, and the channel that has no limits yet', () => {
    const f = show()
    expect(screen.getByText('parley join <channel>')).toBeTruthy()
    click(/Make a channel/); click('New namespace')
    expect(f.openDialog).toHaveBeenCalledWith('namespace')
    click(/Connect another tool/); click('Open plugins')
    expect(f.go).toHaveBeenCalledWith('plugins')
    click(/Choose who can post what/); click(/support/)
    expect(f.select).toHaveBeenCalledWith({ type: 'namespace', id: 'n1' })
  })

  it('a job opens in its row and closes with a second click; several are open; the first that is not done starts open', () => {
    show()
    const job = (name) => screen.getByRole('button', { name })
    const first = jobs().find((j) => j.id === firstOpen(jobs()))
    expect(job(new RegExp(first.title)).tagName).toBe('BUTTON')
    expect(job(new RegExp(first.title)).getAttribute('aria-expanded')).toBe('true')
    fireEvent.click(job(/Make a channel/))
    expect(job(/Make a channel/).getAttribute('aria-expanded')).toBe('true')
    expect(job(new RegExp(first.title)).getAttribute('aria-expanded')).toBe('true')
    fireEvent.click(job(/Make a channel/))
    expect(job(/Make a channel/).getAttribute('aria-expanded')).toBe('false')
  })

  it('can be hidden, and this browser keeps that', () => {
    const f = show()
    click('Hide the guide')
    expect(f.onHide).toHaveBeenCalled()
    const kept = new Map()
    vi.stubGlobal('localStorage', { getItem: (k) => kept.get(k) ?? null, setItem: (k, v) => kept.set(k, v), removeItem: (k) => kept.delete(k) })
    hideGuide(true); expect(guideHidden()).toBe(true)
    hideGuide(false); expect(guideHidden()).toBe(false)
    // A browser that refuses to store shows the guide, and nothing breaks.
    vi.stubGlobal('localStorage', { getItem() { throw new Error('no') }, setItem() { throw new Error('no') }, removeItem() { throw new Error('no') } })
    hideGuide(true); expect(guideHidden()).toBe(false)
    vi.unstubAllGlobals()
  })
})

it('names the buttons and the types as the screens do', () => {
  const read = (f) => readFileSync(new URL(f, import.meta.url), 'utf8')
  const inspector = read('./inspect/inspect.jsx') + read('./inspect/allowedKinds.jsx')
  for (const w of ['Allowed kinds', 'Set limits', 'Shared with', 'Share with a member', 'change']) expect(inspector).toContain(w)
  const words = JSON.stringify(guideFor(admin))
  expect(words).toContain(`“${labelOf('post.instruct')}”`)
  expect(words).toContain(`“${labelOf('post.decision')}”`)
})
