// The guide on the overview: who sees which job, what opens first, and that
// each button opens the right place. The last test keeps the words of the
// guide the same as the words on the screens that it names.
import { readFileSync } from 'node:fs'
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { useState } from 'react'
import { render, screen, fireEvent, cleanup, within } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { guideFor, firstOpen, guideHidden, hideGuide, allDone, withMarks, guideMarks, markGuide, guideKey } from '../lib/guide'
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

  it('a mark moves the guide on, but never past what the console sees as not done', () => {
    const marked = withMarks(guideFor(admin), ['agent', 'people'])
    expect(marked.filter((j) => j.marked).map((j) => j.id)).toEqual(['agent', 'people'])
    expect(firstOpen(marked)).toBe('plugins')
    // No channel yet: the console sees that, so a mark does not hide it.
    expect(withMarks(guideFor({ ...admin, channels: [] }), ['channel'])[0].done).toBe(false)
  })

  it('is all done only when every job is done', () => {
    expect(allDone(guideFor(admin))).toBe(false)
    expect(allDone(withMarks(guideFor(admin), ['agent', 'people', 'plugins']))).toBe(false)
    expect(allDone(withMarks(guideFor(admin), ['agent', 'people', 'plugins', 'limits']))).toBe(true)
    expect(allDone([])).toBe(false)
  })

  it('keeps the marks in this browser, and nothing breaks without storage', () => {
    const kept = new Map()
    vi.stubGlobal('localStorage', { getItem: (k) => kept.get(k) ?? null, setItem: (k, v) => kept.set(k, v), removeItem: (k) => kept.delete(k) })
    expect(guideMarks()).toEqual([])
    const m = markGuide(markGuide([], 'agent', true), 'agent', true)
    expect(m).toEqual(['agent'])
    expect(guideMarks()).toEqual(['agent'])
    expect(markGuide(m, 'agent', false)).toEqual([])
    kept.set(guideKey('statefs-home-guide-done'), '{"not":"a list"}')
    expect(guideMarks()).toEqual([])
    vi.stubGlobal('localStorage', { getItem() { throw new Error('no') }, setItem() { throw new Error('no') }, removeItem() { throw new Error('no') } })
    expect(guideMarks()).toEqual([])
    expect(markGuide([], 'people', true)).toEqual(['people'])
    vi.unstubAllGlobals()
  })
})

describe('the guide on the screen', () => {
  const show = (marks = []) => {
    const f = { openDialog: vi.fn(), go: vi.fn(), select: vi.fn(), onHide: vi.fn(), onMark: vi.fn(), log: vi.fn() }
    const jobs = withMarks(guideFor(admin), marks)
    render(<ThemeProvider theme={defaultTheme}><Guide jobs={jobs} channels={CHANNELS} {...f} /></ThemeProvider>)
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

  it('shows the next step open first, with one primary button, and the done jobs as done', () => {
    const f = show()
    const next = screen.getByRole('region', { name: 'Connect your agents' })
    expect(next.textContent).toMatch(/^Step 2 of 5/)
    const docs = screen.getByRole('link', { name: 'How to install parley' })
    expect(docs.getAttribute('href')).toContain('parley')
    expect(docs.getAttribute('target')).toBe('_blank')
    const list = screen.getByRole('list', { name: 'All steps' })
    expect(list.textContent).toMatch(/Make a channelDone/)
    // The console sees the channel, so it cannot be marked. The agent it cannot see.
    click('Mark as done')
    expect(f.onMark).toHaveBeenCalledWith('agent', true)
    click(/Make a channel/)
    expect(screen.getAllByRole('button', { name: 'Mark as done' })).toHaveLength(1)
    expect(within(screen.getByRole('region', { name: 'Make a channel' })).queryByRole('button', { name: 'Mark as done' })).toBeNull()
  })

  it('after Mark as done, focus is on the next job title, so a second Enter marks nothing', () => {
    function Harness() {
      const [marks, setMarks] = useState([])
      const jobs = withMarks(guideFor(admin), marks)
      return <ThemeProvider theme={defaultTheme}><Guide jobs={jobs} channels={CHANNELS} openDialog={vi.fn()} go={vi.fn()} select={vi.fn()} onHide={vi.fn()} onMark={(id, done) => setMarks((m) => markGuide(m, id, done))} log={vi.fn()} /></ThemeProvider>
    }
    render(<Harness />)
    click('Mark as done') // the agent job
    const next = screen.getByRole('heading', { name: 'Let others in' })
    expect(document.activeElement).toBe(next)
    expect(next.getAttribute('tabindex')).toBe('-1')
  })

  it('a job that is done is never the focal job; marking the last one moves focus to the closing line', () => {
    show(['agent', 'people', 'plugins', 'limits'])
    expect(screen.getByText('Every step is done.')).toBeTruthy()
    expect(screen.queryByRole('region', { name: /^Next:/ })).toBeNull()
    cleanup()
    function Harness() {
      const [marks, setMarks] = useState(['agent', 'people', 'plugins'])
      const jobs = withMarks(guideFor(admin), marks)
      return <ThemeProvider theme={defaultTheme}><Guide jobs={jobs} channels={CHANNELS} openDialog={vi.fn()} go={vi.fn()} select={vi.fn()} onHide={vi.fn()} onMark={(id, done) => setMarks((m) => markGuide(m, id, done))} log={vi.fn()} /></ThemeProvider>
    }
    render(<Harness />)
    click('Mark as done') // limits, the last one
    expect(document.activeElement).toBe(screen.getByText('Every step is done.'))
  })

  it('a job marked as done can be marked as not done', () => {
    const f = show(['agent'])
    expect(screen.getByRole('region', { name: 'Let others in' })).toBeTruthy()
    click(/Connect your agents/)
    click('Mark as not done')
    expect(f.onMark).toHaveBeenCalledWith('agent', false)
  })

  it('the next job is the focal point, large and open; the others are rows that open in place, several at once', () => {
    show()
    const first = jobs().find((j) => j.id === firstOpen(jobs()))
    // The focal job: a region named for it, with its title as a heading and its steps; no row toggles it.
    const focal = screen.getByRole('region', { name: `Next: ${first.title}` })
    expect(within(focal).getByRole('heading', { name: first.title })).toBeTruthy()
    expect(within(focal).getByText(/Step \d+ of \d+/)).toBeTruthy()
    const rows = screen.getByRole('list', { name: 'All steps' })
    expect(within(rows).queryByRole('button', { name: new RegExp(first.title.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')) })).toBeNull()
    // The other jobs: rows, closed at first; a click opens one, a second closes it; two can be open.
    const others = jobs().filter((j) => j.id !== first.id)
    const lit = (t) => new RegExp(t.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'))
    const row = (j) => within(rows).getByRole('button', { name: lit(j.title) })
    for (const j of others) expect(row(j).getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(row(others[0]))
    fireEvent.click(row(others[1]))
    expect(row(others[0]).getAttribute('aria-expanded')).toBe('true')
    expect(row(others[1]).getAttribute('aria-expanded')).toBe('true')
    fireEvent.click(row(others[0]))
    expect(row(others[0]).getAttribute('aria-expanded')).toBe('false')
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
