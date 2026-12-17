// The grants of a member: an administrator can add one there; nobody else can.
import { it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../../api'
import { clear } from '../../lib/cache'
import { MemberProperties } from './inspect'

const carol = { id: 'm-carol', username: 'carol', kind: 'person', created_at: '2026-12-01T00:00:00Z' }
const graph = { members: [carol], people: [carol], authenticators: [], grants: [] }

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)

it.each([['alice', true], ['bob', false]])('%s, administrator %s', async (who, admin) => {
  global.fetch = vi.fn(async (url) => ({ ok: true, status: 200, json: async () => (String(url).includes('/auth/token') ? { token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: admin, caps: ['read', 'write', 'own', 'manage'] } } : { namespaces: [], grants: [] }) }))
  await api.login(who, 'x', 'acme')
  const onGrant = vi.fn()
  const no = vi.fn()
  render(<ThemeProvider theme={defaultTheme}><MemberProperties member={carol} graph={graph} grantsTick={0} onGrant={onGrant} onCredential={no} onSelect={no} onRefresh={no} onClear={no} onShare={no} onChangeGrant={no} log={no} enrollment={{ url: null }} /></ThemeProvider>)
  const add = screen.queryByRole('button', { name: 'Add a grant' })
  expect(!!add).toBe(admin)
  if (!admin) return
  fireEvent.click(add)
  expect(onGrant).toHaveBeenCalledWith('m-carol')
})
