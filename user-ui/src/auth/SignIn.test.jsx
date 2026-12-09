import { describe, it, expect, afterEach } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import SignIn from './SignIn'

// Where the sign-in methods show: the identity provider alone on the
// front page when one is configured; password and API key on /signin/key
// (and on the front page when none is configured).

const product = { name: 'statefs', tagline: 't' }
const oidc = { issuer: 'https://idp.example', client_id: 'c', label: 'Sign in' }

const show = (props) => render(
  <ThemeProvider theme={defaultTheme}><SignIn config={{ product, oidc: null }} onIn={() => {}} {...props} /></ThemeProvider>,
)

const hasForms = () => !!document.querySelector('input[type="password"]') && !!screen.queryByRole('tab', { name: 'API key' })

describe('SignIn: which methods show where', () => {
  afterEach(cleanup)

  it('front page with an identity provider: its button only, no forms, no way to the key page', () => {
    const { container } = show({ config: { product, oidc } })
    expect(screen.getByRole('button', { name: 'Sign in' })).toBeTruthy()
    expect(hasForms()).toBe(false)
    expect(container.textContent).not.toMatch(/password or key/i)
    expect(container.querySelector('a[href*="/signin/key"]')).toBeNull()
  })

  it('/signin/key with an identity provider: the forms, not the provider', () => {
    const { container } = show({ config: { product, oidc }, keys: true })
    expect(hasForms()).toBe(true)
    expect(container.textContent).toMatch(/Sign in with a password or key/)
    expect(container.textContent).not.toMatch(/Your own account/)
  })

  it('front page without an identity provider keeps the forms (local dev, self-hosted)', () => {
    show({})
    expect(hasForms()).toBe(true)
  })

  it('/signin/key without an identity provider: the same forms', () => {
    show({ keys: true })
    expect(hasForms()).toBe(true)
  })

  it('an invitation: the provider only, never the forms', () => {
    show({ config: { product, oidc }, joining: true })
    expect(hasForms()).toBe(false)
  })
})
