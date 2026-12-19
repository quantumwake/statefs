// The limits on posts (RFC-0035) in the operator console: the mark in the
// list, the accounts to read only, and the calls.
import { renderToStaticMarkup } from 'react-dom/server'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api'
import { namespaceColumns } from './namespaceColumns'
import { MoreAccounts } from './NamespaceLimitsDialog'

const RULES = { everyone: ['post.comment'], by_grant: ['post.ask_merge'] }
const text = (el) => renderToStaticMarkup(el).replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim()
const name = (row, opts) => renderToStaticMarkup(namespaceColumns(opts)[0].render({ namespace: 'n1', display_name: 'talk', ...row }))

describe('the mark in the list', () => {
  it('is there only when the namespace has limits, with the sentence in its title', () => {
    expect(name({})).not.toContain('limits')
    const html = name({ allowed_kinds: RULES }, { withActions: { onLimits: () => {} } })
    expect(html).toContain('limits')
    expect(html).toContain('Everyone can write comments. Only chosen accounts can ask to merge.')
  })

  it('two empty lists are also limits', () => {
    expect(name({ allowed_kinds: { everyone: [], by_grant: [] } })).toContain('Nobody can post here.')
  })
})

describe('the accounts with more types', () => {
  it('shows what has an effect, and what does not', () => {
    const grants = [{ username: 'coder', access: 'write', kinds: ['post.ask_merge', 'post.ask_delete'] }, { username: 'bob', access: 'write', kinds: [] }]
    const out = text(<MoreAccounts rules={RULES} grants={grants} />)
    expect(out).toMatch(/coder Ask to merge Not active here: ask to delete/)
    expect(out).not.toContain('bob')
  })

  const row = (username, source, access, kinds = []) => ({ username, namespace: 'n1', source, access, kinds })

  it('a team grant shows its team, and two teams add up in one card', () => {
    const grants = [row('frank', 'reviewers', 'write', ['post.ask_merge']), row('frank', 'ops', 'write', ['post.ask_approval', 'post.ask_merge'])]
    const html = renderToStaticMarkup(<MoreAccounts rules={{ everyone: [], by_grant: ['post.ask_merge', 'post.ask_approval'] }} grants={grants} />)
    expect((html.match(/frank/g) || []).length).toBe(1)
    expect(text(<MoreAccounts rules={{ everyone: [], by_grant: ['post.ask_merge', 'post.ask_approval'] }} grants={grants} />)).toMatch(/frank · teams ops, reviewers Ask for approval and ask to merge/)
  })

  it('a grant of the account replaces its team grant: one card for the account, and the team is named and struck', () => {
    const grants = [row('carol', 'direct', 'write', ['post.ask_merge']), row('carol', 'reviewers', 'write', ['post.ask_approval'])]
    const out = text(<MoreAccounts rules={{ everyone: [], by_grant: ['post.ask_merge', 'post.ask_approval'] }} grants={grants} />)
    expect(out).toMatch(/carol Ask to merge Team reviewers: ask for approval The grant of the account replaces the team grant\./)
    expect(renderToStaticMarkup(<MoreAccounts rules={RULES} grants={grants} />)).toContain('line-through')
  })

  it('an account that has the same name from two sources has two keys, and no key twice', () => {
    const errors = vi.spyOn(console, 'error').mockImplementation(() => {})
    renderToStaticMarkup(<MoreAccounts rules={RULES} grants={[row('a', 'direct', 'write', ['post.ask_merge']), row('b', 'direct', 'write', ['post.ask_merge']), row('b', 'ops', 'write', ['post.ask_merge'])]} />)
    expect(errors).not.toHaveBeenCalled()
    errors.mockRestore()
  })

  it('a grant of the account with no types still names the team that it replaces', () => {
    const grants = [row('dee', 'direct', 'write'), row('dee', 'reviewers', 'write', ['post.ask_merge'])]
    expect(text(<MoreAccounts rules={RULES} grants={grants} />)).toMatch(/dee Team reviewers: ask to merge/)
  })

  it('shows nothing when the accounts could not be read, or there are no limits', () => {
    expect(text(<MoreAccounts rules={RULES} grants={null} />)).toBe('')
    expect(text(<MoreAccounts rules={null} grants={[]} />)).toBe('')
  })
})

describe('the calls', () => {
  afterEach(() => vi.unstubAllGlobals())
  it('name the tenancy for the grants, and send only the two lists', async () => {
    const calls = []
    vi.stubGlobal('fetch', async (url, init = {}) => { calls.push([init.method || 'GET', url, init.body]); return { ok: true, status: 200, json: async () => ({}) } })
    await api.namespaceGrants('dev.example', 'n1')
    await api.setAllowedKinds('n1', { ...RULES, extra: 1 })
    await api.removeAllowedKinds('n1')
    expect(calls).toEqual([
      ['GET', '/api/v1/tenant/grants?tenant=dev.example&namespace=n1', undefined],
      ['PUT', '/api/v1/cluster/namespaces/n1/allowed-kinds', JSON.stringify(RULES)],
      ['DELETE', '/api/v1/cluster/namespaces/n1/allowed-kinds', undefined],
    ])
  })

  it('an error has its HTTP status', async () => {
    vi.stubGlobal('fetch', async () => ({ ok: false, status: 409, json: async () => ({ error: 'in the trash' }) }))
    await expect(api.setAllowedKinds('n1', RULES)).rejects.toMatchObject({ status: 409, message: 'in the trash' })
  })
})
