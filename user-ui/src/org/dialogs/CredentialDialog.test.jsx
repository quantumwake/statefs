// "Add a sign-in key": two ways for a machine, and a person's own set.
import { it, expect, vi, afterEach, beforeEach } from 'vitest'
import { render, screen, fireEvent, cleanup } from '@testing-library/react'
import { signOut } from '../../api'
import { clear } from '../../lib/cache'
import { login, wrap } from '../../test/directory'
import { CredentialDialog } from './dialogs'

beforeEach(() => { signOut(); clear() })
afterEach(cleanup)
const show = async (who, target) => {
  await login(who, { routes: {} })
  const f = { onClose: vi.fn(), onEnroll: vi.fn() }
  render(wrap(<CredentialDialog target={{ which: 'menu', ...target, onEnroll: f.onEnroll }} onClose={f.onClose} onDone={vi.fn()} log={vi.fn()} />))
  return f
}

it('an agent: a key now, or a one-time link; a public key is behind a link', async () => {
  const f = await show('alice', { username: 'coder', kind: 'agent' })
  expect(screen.getByRole('dialog', { name: 'Add a sign-in key · coder' })).toBeTruthy()
  expect(screen.getByText('Make a key now')).toBeTruthy()
  expect(screen.queryByText(/password/i)).toBeNull()
  fireEvent.click(screen.getByText('Make a one-time link for another machine'))
  expect(f.onClose).toHaveBeenCalled()
  expect(f.onEnroll).toHaveBeenCalledTimes(1)
})

it('the link opens the form for a public key', async () => {
  await show('alice', { username: 'coder', kind: 'agent' })
  fireEvent.click(screen.getByRole('button', { name: 'I already have a public key' }))
  expect(screen.getByRole('dialog', { name: 'Add a public key' })).toBeTruthy()
})

it('a person: no one-time link, and the password is here', async () => {
  await show('alice', { username: 'carol', kind: 'person' })
  expect(screen.queryByText(/one-time link/)).toBeNull()
  expect(screen.getByText('Reset password')).toBeTruthy()
})

it('no one-time link for a seat that is not an administrator (the directory refuses it)', async () => {
  await show('carol', { username: 'coder', kind: 'agent' })
  expect(screen.queryByText(/one-time link/)).toBeNull()
})
