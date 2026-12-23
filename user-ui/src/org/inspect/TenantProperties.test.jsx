import { it, expect, afterEach } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { TenantProperties } from './inspect'

afterEach(cleanup)

it('the number of members leaves a retired seat out', () => {
  const graph = { tenant: { slug: 'acme' }, members: [{ id: '1', username: 'alice' }, { id: '2', username: 'bob' }, { id: '3', username: 'old', retired_at: '2026-12-01T00:00:00Z' }] }
  render(<TenantProperties graph={graph} />)
  expect(screen.getByText('Members').parentElement.textContent).toBe('Members2')
})
