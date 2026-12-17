// The properties panel: beside the page, collapsed, and as a window. A new
// selection must always show, whatever the person did with the last one.
import { useState } from 'react'
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, act } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { panelSizes, readPanel, widthOf, writePanel } from '../lib/panel'
import { WithProperties } from './Properties'

let store
beforeEach(() => {
  store = {}
  vi.stubGlobal('localStorage', { getItem: (k) => store[k] ?? null, setItem: (k, v) => { store[k] = v }, removeItem: (k) => { delete store[k] } })
})
afterEach(() => { cleanup(); vi.unstubAllGlobals() })

const press = (name) => fireEvent.click(screen.getByRole('button', { name }))
const visible = (text) => { const el = screen.queryByText(text); return !!el && !el.closest('[data-collapsed],[hidden]') }

function App({ backTo = '', onBack }) {
  const [sel, setSel] = useState(null)
  const [typed, setTyped] = useState('')
  return (
    <ThemeProvider theme={defaultTheme}>
      <WithProperties sel={sel} title="Member" backTo={backTo} onBack={onBack} onClose={() => setSel(null)} view={<p>about {sel?.id}</p>}>
        <input aria-label="filter" value={typed} onChange={(e) => setTyped(e.target.value)} />
        <button onClick={() => setSel({ id: 'ada' })}>ada</button>
        <button onClick={() => setSel({ id: 'bob' })}>bob</button>
      </WithProperties>
    </ThemeProvider>
  )
}

describe('the panel', () => {
  // The observer of jsdom measures nothing, so the test gives the widths. The
  // strip of a collapsed panel takes 36 pixels from what is beside it.
  it('under 900 pixels it is a window; a collapse just above that stays collapsed', () => {
    let width = 1000
    const seen = new Set()
    vi.stubGlobal('ResizeObserver', class { constructor(f) { this.f = f } observe() { seen.add(this.f) } unobserve() {} disconnect() { seen.delete(this.f) } })
    const size = vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function rect() {
      const strip = this.querySelector(':scope > button[aria-label^="Show the properties"]') || !this.parentElement?.querySelector(':scope > button[aria-label^="Show the properties"]') ? 0 : 36
      return { width: width - strip, height: 600, left: 0, top: 0, right: width - strip, bottom: 600, x: 0, y: 0 }
    })
    const measure = () => act(() => { for (const f of [...seen]) f([]) })
    try {
      render(<App />)
      press('ada'); measure()
      expect(screen.queryByRole('button', { name: 'Minimize Member' })).toBeNull()
      width = 920 // 913 for the page and the panel, 877 without the strip
      measure(); press('Collapse')
      for (let i = 0; i < 4; i++) {
        measure()
        expect(screen.queryByRole('button', { name: 'Show the properties: Member' })).not.toBeNull()
        expect(screen.queryByRole('button', { name: 'Minimize Member' })).toBeNull()
      }
      width = 880; measure()
      expect(screen.queryByRole('button', { name: 'Minimize Member' })).not.toBeNull()
    } finally { size.mockRestore() }
  })

  it('shows nothing before a selection, and closes', () => {
    render(<App />)
    expect(screen.queryByRole('button', { name: 'Close' })).toBeNull()
    press('ada')
    expect(visible('about ada')).toBe(true)
    press('Close')
    expect(screen.queryByText('about ada')).toBeNull()
  })

  it('collapses, and opens again from the strip or with a new selection', () => {
    render(<App />)
    press('ada'); press('Collapse')
    expect(visible('about ada')).toBe(false)
    press('Show the properties: Member')
    expect(visible('about ada')).toBe(true)
    press('Collapse'); press('bob')
    expect(visible('about bob')).toBe(true)
  })

  it('becomes a window and back; a minimized window comes back with a new selection, also of the same thing', () => {
    render(<App />)
    fireEvent.change(screen.getByLabelText('filter'), { target: { value: 'kept' } })
    press('ada'); press('Show as a window')
    expect(readPanel().floating).toBe(true)
    press('Minimize Member')
    expect(visible('about ada')).toBe(false)
    press('bob')
    expect(visible('about bob')).toBe(true)
    press('Minimize Member'); press('bob')
    expect(visible('about bob')).toBe(true)
    press('Show beside the page')
    expect(visible('about bob')).toBe(true)
    expect(readPanel().floating).toBe(false)
    expect(screen.getByLabelText('filter').value).toBe('kept') // the page was never mounted again
  })

  it('has a way back only when there is something to return to', () => {
    const onBack = vi.fn()
    const { rerender } = render(<App />)
    press('ada')
    expect(screen.queryByRole('button', { name: /^Back/ })).toBeNull()
    rerender(<App backTo="Member" onBack={onBack} />)
    press('Back to member')
    expect(onBack).toHaveBeenCalledOnce()
  })
})

describe('the width', () => {
  it('stays the same in pixels, has a least width, and leaves half for the page', () => {
    expect(panelSizes(440, 1100)).toEqual([0.6, 0.4])
    expect(panelSizes(100, 1000)[1]).toBeCloseTo(0.32)
    expect(panelSizes(900, 1000)).toEqual([0.5, 0.5])
    expect(panelSizes(440, 0)[1]).toBeCloseTo(1 / 3)
    // a drag past the half keeps the half, not a width that never shows
    expect([widthOf(0.4, 1100), widthOf(0.8, 1000)]).toEqual([440, 500])
  })

  it('is remembered, and a broken store gives the defaults', () => {
    writePanel({ floating: true, width: 500 })
    expect(readPanel()).toEqual({ floating: true, width: 500 })
    store['statefs-home-panel'] = '{'
    expect(readPanel()).toEqual({ floating: false, width: 440 })
    store['statefs-home-panel'] = '{"width":5}'
    expect(readPanel().width).toBe(440)
    vi.stubGlobal('localStorage', { getItem() { throw new Error('no') }, setItem() { throw new Error('no') } })
    writePanel({ floating: true, width: 500 })
    expect(readPanel()).toEqual({ floating: false, width: 440 })
  })
})
