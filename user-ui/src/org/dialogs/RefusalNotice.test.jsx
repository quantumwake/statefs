import { describe, it, expect, afterEach } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { RefusalNotice } from './RefusalNotice'
import { ApiError } from '../../api'

// A refused credential mint shows its reason and the supported path in
// the dialog — never a bare 403 (the production report of 2026-12-06: an
// admin signed in through the identity provider registered a public key
// from the Members page and saw only a failure in the activity log).

const show = (error, props = {}) => render(
  <ThemeProvider theme={defaultTheme}><RefusalNotice error={error} {...props} /></ThemeProvider>,
)

describe('RefusalNotice', () => {
  afterEach(cleanup)

  it('explains identity_provider_session and gives the sign-in path for a person', () => {
    show(new ApiError('this session comes from an identity provider token, so it mints no durable credential', 403, 'identity_provider_session'), { self: true, kind: 'person' })
    const box = screen.getByRole('alert')
    expect(box.textContent).toMatch(/Not available from this sign-in\./)
    expect(box.textContent).toMatch(/statefs login --directory/)
    expect(box.textContent).toMatch(/Directory: this session comes from an identity provider token/)
    expect(box.textContent).not.toMatch(/\b403\b/)
  })

  it('gives the enrollment path for an agent', () => {
    show(new ApiError('refused', 403, 'identity_provider_session'), { kind: 'agent' })
    expect(screen.getByRole('alert').textContent).toMatch(/enrollment URL/)
  })

  it('explains identity_provider_only', () => {
    show(new ApiError('refused', 403, 'identity_provider_only'), { kind: 'person' })
    expect(screen.getByRole('alert').textContent).toMatch(/signs in only through the identity provider/)
  })

  it('shows the server message for any other refusal', () => {
    show(new ApiError('tenant admin required', 403, ''))
    expect(screen.getByRole('alert').textContent).toBe('tenant admin required')
  })

  it('renders nothing without an error', () => {
    const { container } = show(null)
    expect(container.textContent).toBe('')
  })
})
