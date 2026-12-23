// @vitest-environment jsdom
// The one line that uses an enrollment URL: in a member's row, and after an
// application is registered.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import ApplicationsPanel from './ApplicationsPanel'
import { LoginLine, MemberInspector } from './TenantsPanel'
import { api } from '../api'

const URL_ = 'https://dir.example/enroll?p=1#en_abc'
const themed = (x) => render(<ThemeProvider theme={defaultTheme}>{x}</ThemeProvider>)
const says = (name) => {
  expect(screen.getByText(`statefs login '${URL_}' --username ${name}`)).toBeTruthy()
  expect(document.body.textContent).toContain(`That machine then uses ${name} for the statefs command.`)
  expect(document.body.textContent).toContain('statefs context use')
  expect(document.body.textContent).not.toMatch(/statefs (enroll|keygen)/)
}

beforeEach(() => {
  vi.spyOn(api, 'members').mockResolvedValue({ members: [] })
  vi.spyOn(api, 'tenants').mockResolvedValue({ tenants: [] })
  vi.spyOn(api, 'authenticators').mockResolvedValue({ authenticators: [] })
  vi.spyOn(api, 'addMember').mockResolvedValue({})
  vi.spyOn(api, 'enrollToken').mockResolvedValue({ enroll_url: URL_, caps: ['read'] })
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

describe('the login line', () => {
  it('is shown after an application is registered', async () => {
    themed(<ApplicationsPanel onToast={vi.fn()} />)
    fireEvent.click(await screen.findByRole('button', { name: /register/i }))
    fireEvent.change(await screen.findByRole('textbox'), { target: { value: 'shop' } })
    fireEvent.click(screen.getAllByRole('button', { name: /register/i }).at(-1))
    await waitFor(() => says('shop'))
  })

  it('is shown in the row of a member, after the URL is made', async () => {
    themed(<MemberInspector tenant="acme" member={{ id: 'm1', username: 'acme.helper', kind: 'agent' }} onToast={vi.fn()} onChanged={vi.fn()} onRemove={vi.fn()} />)
    fireEvent.click((await screen.findAllByRole('button', { name: /enrollment URL/i }))[0])
    fireEvent.click(await screen.findByRole('button', { name: 'mint enrollment URL' }))
    await waitFor(() => says('acme.helper'))
  })

  it('uses the username of the member, not its display name', async () => {
    themed(<MemberInspector tenant="acme" member={{ id: 'm1', username: 'acme.helper', display_name: 'Helper Bot', name: 'Helper', kind: 'agent' }} onToast={vi.fn()} onChanged={vi.fn()} onRemove={vi.fn()} />)
    fireEvent.click((await screen.findAllByRole('button', { name: /enrollment URL/i }))[0])
    fireEvent.click(await screen.findByRole('button', { name: 'mint enrollment URL' }))
    await waitFor(() => says('acme.helper'))
    expect(screen.getByText(/^statefs login /).textContent).not.toMatch(/Helper Bot|--username Helper\b/)
  })

  it('quotes a link and a name that the shell would read otherwise', () => {
    themed(<LoginLine url={"https://dir.example/enroll#en_a'b"} name="a b" />)
    expect(screen.getByText(/^statefs login /).textContent).toBe("statefs login 'https://dir.example/enroll#en_a'\\''b' --username 'a b'")
  })

  it('is not shown for a bare token, because the command needs the URL', () => {
    const { container } = themed(<LoginLine url="en_abc" name="shop" />)
    expect(container.textContent).toBe('')
  })
})
