import { describe, it, expect, afterEach, vi } from 'vitest'
import { render, screen, cleanup, fireEvent } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { CapsPicker, CAP_HELP } from './bits'

// CapsPicker: one row per capability, stacked, so every switch stands in
// one vertical line; each switch is named by its capability and described
// by its help (the key-pair and API-key dialogs, the enrollment form).

const show = (caps, onChange = () => {}) => render(
  <ThemeProvider theme={defaultTheme}><CapsPicker caps={caps} onChange={onChange} /></ThemeProvider>,
)

describe('CapsPicker', () => {
  afterEach(cleanup)

  it('draws one switch per capability, named and described', () => {
    show(['read', 'write'])
    for (const [cap, help] of Object.entries(CAP_HELP)) {
      expect(screen.getByRole('switch', { name: cap }).getAttribute('aria-describedby')).toBeTruthy()
      expect(screen.getByText(help)).toBeTruthy()
    }
    expect(screen.getByRole('switch', { name: 'read' }).getAttribute('aria-checked')).toBe('true')
    expect(screen.getByRole('switch', { name: 'manage' }).getAttribute('aria-checked')).toBe('false')
  })

  it('stacks the rows in one column', () => {
    show([])
    const rows = screen.getAllByRole('switch').map((s) => s.parentElement)
    const column = rows[0].parentElement
    expect(rows.every((r) => r.parentElement === column)).toBe(true)
    expect(column.className).toContain('flex-col')
  })

  it('adds and removes a capability', () => {
    const onChange = vi.fn()
    show(['read'], onChange)
    fireEvent.click(screen.getByRole('switch', { name: 'write' }))
    expect(onChange).toHaveBeenLastCalledWith(['read', 'write'])
    fireEvent.click(screen.getByRole('switch', { name: 'read' }))
    expect(onChange).toHaveBeenLastCalledWith([])
  })
})
