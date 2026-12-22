// The one line that uses an enrollment link: `statefs login <link> --username <name>`.
import { it, expect, afterEach, vi } from 'vitest'
import { render, screen, cleanup, fireEvent } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { EnrollmentInline } from './inspect'

const LINK = 'https://dir.example/enroll?p=1#en_abc'
const member = { id: 'm1', username: 'acme.helper', kind: 'agent' }
const show = (enroll, who = member) => render(<ThemeProvider theme={defaultTheme}><EnrollmentInline member={who} enrollment={{ dismiss: vi.fn(), enroll: { memberId: 'm1', caps: ['read'], ...enroll } }} /></ThemeProvider>)
afterEach(cleanup)

it('a link gives the whole line, quoted, with a copy button', () => {
  const writeText = vi.fn()
  vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } })
  show({ value: LINK })
  const line = `statefs login '${LINK}' --username acme.helper`
  expect(screen.getByText(line)).toBeTruthy()
  fireEvent.click(screen.getByRole('button', { name: `Copy ${line}` }))
  expect(writeText).toHaveBeenCalledWith(line)
  vi.unstubAllGlobals()
})

it('says who that computer becomes, and the way back', () => {
  const { container } = show({ value: LINK })
  expect(container.textContent).toContain('That computer then uses acme.helper for the statefs command.')
  expect(container.textContent).toContain('run statefs context use.')
  expect(container.textContent).not.toMatch(/statefs (enroll|keygen)/)
})

it('a bare token gives no line, because the command needs the link', () => {
  const { container } = show({ value: 'en_abc' })
  expect(container.textContent).not.toContain('statefs login')
})

it('uses the username of the member, not its display name', () => {
  show({ value: LINK }, { ...member, display_name: 'Helper Bot', name: 'Helper' })
  expect(screen.getByText(`statefs login '${LINK}' --username acme.helper`)).toBeTruthy()
  expect(document.body.textContent).not.toMatch(/--username (Helper|'Helper)/)
})
