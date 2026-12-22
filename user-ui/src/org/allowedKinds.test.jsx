// The limit screens of home (RFC-0035 §4.7), each for the people who see
// them: an administrator, the owner of the namespace, and a member who only
// reads. A fake directory keeps the state and refuses what the real one
// refuses, so a wrong request fails a test.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, within, waitFor } from '@testing-library/react'
import { ThemeProvider, defaultTheme } from '@quantumwake/terminal-ux-components'
import { api, signOut } from '../api'
import { clear } from '../lib/cache'
import { AllowedKindsSection, GrantKinds } from './inspect/allowedKinds'
import { GrantDialog } from './dialogs/GrantDialog'
import { NewNamespaceDialog } from './dialogs/dialogs'

const RULES = { everyone: ['post.comment', 'post.claim'], by_grant: ['post.ask_merge', 'post.decision'] }
const SCOPE = { kind: 'conversation', mode: 'shared', name: 'talk' }
const PEOPLE = [
  { id: 'm-alice', username: 'alice', kind: 'person', is_admin: true }, { id: 'm-bob', username: 'bob', kind: 'person' },
  { id: 'm-coder', username: 'coder', kind: 'agent' }, { id: 'm-gw', username: 'gw', kind: 'service' },
]
let calls, ns, grants, broken
const log = vi.fn()

// directory: who = the signed-in member.
function directory(who, { caps = ['read', 'write', 'own', 'manage'] } = {}) {
  const admin = who === 'alice'
  const routes = {
    'POST /auth/token': () => [200, { token: 't', tenant: 'acme', claims: { sub: who, tenant: 'acme', membership: 'm-' + who, is_admin: admin, caps } }],
    'GET /api/v1/cluster/namespaces/n1': () => [200, ns],
    'GET /api/v1/tenant/grants': () => [200, { grants }],
    'POST /api/v1/cluster/namespaces': (b) => { ns = { namespace: 'n1', display_name: b.display_name, scope: b.scope }; return [200, ns] },
    'POST /api/v1/tenant/grants': (b) => (b.kinds !== undefined && !admin ? [403, { error: 'admin only' }] : b.access === 'read' && b.kinds?.length ? [400, { error: 'read has no kinds' }] : [200, {}]),
    'PUT /api/v1/cluster/namespaces/n1/allowed-kinds': (b) => { if (broken) return broken; ns = { ...ns, allowed_kinds: b }; return [200, { namespace: 'n1', allowed_kinds: b }] },
    'DELETE /api/v1/cluster/namespaces/n1/allowed-kinds': () => { ns = { ...ns, allowed_kinds: undefined }; return [200, { namespace: 'n1', allowed_kinds: null }] },
  }
  calls = []
  global.fetch = vi.fn(async (url, init = {}) => {
    const key = `${init.method || 'GET'} ${String(url).split('?')[0]}`
    const body = init.body ? JSON.parse(init.body) : undefined
    calls.push({ key, body })
    const [status, out] = routes[key] ? routes[key](body) : [404, { error: 'not found' }]
    return { ok: status < 300, status, json: async () => out }
  })
}
const sent = (key) => calls.filter((c) => c.key === key).map((c) => c.body)
const PUT = 'PUT /api/v1/cluster/namespaces/n1/allowed-kinds'
const GRANT = 'POST /api/v1/tenant/grants'
const signIn = async (who, o) => { directory(who, o); await api.login(who, 'x', 'acme') }
const show = (el) => render(<ThemeProvider theme={defaultTheme}>{el}</ThemeProvider>)
const click = (name) => fireEvent.click(screen.getByRole('button', { name }))
const limitSwitch = () => screen.getByRole('switch', { name: /Limit what can be posted here/ })
const body = () => screen.getByRole('dialog').textContent
const JARGON = /ticket|seat\b|namespace|\bgrant/i

beforeEach(() => {
  signOut(); clear(); log.mockClear(); broken = null
  ns = { namespace: 'n1', display_name: 'talk', scope: SCOPE, owner_membership_id: 'm-bob', allowed_kinds: RULES }
  grants = [{ username: 'coder', namespace: 'n1', membership_id: 'm-coder', access: 'write', kinds: ['post.ask_merge', 'post.ask_delete'] }]
})
afterEach(cleanup)

describe('the section "Allowed kinds"', () => {
  const section = (onRefresh = vi.fn()) => { show(<AllowedKindsSection ns={ns} people={PEOPLE} onRefresh={onRefresh} log={log} />); return onRefresh }

  it.each([['the owner', 'bob'], ['a member', 'coder']])('%s reads it and cannot change it', async (_, who) => {
    await signIn(who)
    section()
    expect(screen.getByText(/Everyone can write comments and claim work/)).toBeTruthy()
    expect(screen.getByText('Only an administrator can change this.')).toBeTruthy()
    // The only button shows the types. Nothing opens the editor.
    expect(screen.getAllByRole('button').map((b) => b.textContent)).toEqual(['Show the types (4)'])
  })

  it('an administrator with a narrow credential cannot change it', async () => {
    await signIn('alice', { caps: ['read'] })
    section()
    expect(screen.getAllByRole('button').map((b) => b.textContent)).toEqual(['Show the types (4)'])
  })

  it('an older directory has no field: the section says "no limits"', async () => {
    await signIn('bob')
    ns = { namespace: 'n1', scope: SCOPE }
    section()
    expect(screen.getByText(/No limits\. Everyone who can write here can post anything\./)).toBeTruthy()
  })

  it('an administrator narrows the limits: the result changes, the losers have names, then it saves', async () => {
    await signIn('alice')
    const onRefresh = section()
    click('Change the limits')
    fireEvent.click(await screen.findByRole('radio', { name: 'Claim work: Only accounts that I choose' }))
    expect(body()).toMatch(/Everyone can write comments\. Only accounts that you choose can claim work, ask to merge and approve requests\./)
    fireEvent.click(screen.getByRole('radio', { name: 'Ask to merge: Nobody' }))
    expect(body()).not.toMatch(JARGON)
    expect(screen.getByRole('img', { name: /What happens when somebody posts/ })).toBeTruthy()
    click('Continue')
    expect(screen.getByText('alice, bob')).toBeTruthy()
    expect(body()).toMatch(/coder can no longer claim work or ask to merge/)
    for (const fact of ['This applies to new posts only. Older posts stay.', 'It can take a few minutes.', 'You can turn this off at any time.']) expect(screen.getByText(fact)).toBeTruthy()
    expect(body()).not.toMatch(JARGON)
    expect(sent(PUT)).toEqual([])
    click('Save')
    await waitFor(() => expect(onRefresh).toHaveBeenCalled())
    expect(sent(PUT)).toEqual([{ everyone: ['post.comment'], by_grant: ['post.claim', 'post.decision'] }])
  })

  it('shows the choices as one table, from top to bottom, with one header row', async () => {
    await signIn('alice')
    section()
    click('Change the limits')
    await screen.findByRole('radio', { name: 'Claim work: Only accounts that I choose' })
    const tables = screen.getAllByRole('table')
    expect(tables).toHaveLength(1)
    const heads = within(tables[0]).getAllByRole('columnheader').map((h) => h.textContent)
    expect(heads).toEqual(['Type of post', 'Everyone who can write', 'Only accounts that I choose', 'Nobody'])
    // The groups, in order: the asks come just before their one answer.
    const groups = within(tables[0]).getAllByRole('rowheader').filter((h) => h.getAttribute('scope') === 'rowgroup').map((h) => h.textContent)
    expect(groups).toEqual(['Talk', 'Manage work', 'Ask for decisions', 'Decide', 'Give instructions', 'Manage goals'])
    const rows = within(tables[0]).getAllByRole('rowheader').filter((h) => h.getAttribute('scope') === 'row').map((h) => h.textContent)
    const at = (words) => rows.findIndex((r) => r.startsWith(words))
    expect(at('Ask to delete')).toBe(at('Approve requests') - 1)
    expect(rows[at('Approve requests')]).toContain('Answers every ask above.')
    // No box of its own for the pairs, and no list that says the same again.
    expect(screen.queryByRole('region', { name: 'Decisions' })).toBeNull()
    expect(screen.queryByText(/→ Approve requests/)).toBeNull()
    // Every type has its three choices, each with a name of its own.
    for (const words of ['Write comments', 'Ask to merge', 'Approve requests', 'Set goals']) {
      for (const c of ['Everyone who can write', 'Only accounts that I choose', 'Nobody']) expect(screen.getByRole('radio', { name: `${words}: ${c}` })).toBeTruthy()
    }
  })

  it('has no note under the answer when the list has no asks', async () => {
    await signIn('alice')
    ns = { ...ns, scope: { kind: 'data' }, allowed_kinds: { everyone: [], by_grant: ['post.decision'] } }
    section()
    click('Change the limits')
    await screen.findByRole('radio', { name: 'Approve requests: Nobody' })
    expect(screen.queryByText('Answers every ask above.')).toBeNull()
  })

  it('the summary is the sentence; the types show one under the other on request', async () => {
    await signIn('bob')
    section()
    expect(screen.queryByText('post.claim')).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Show the types (4)' }))
    const lists = screen.getAllByRole('list')
    expect(lists.map((l) => within(l).getAllByRole('listitem').length)).toEqual([2, 2])
    expect(within(lists[1]).getByText('post.decision')).toBeTruthy()
    expect(within(lists[1]).getByText('Approve requests')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Hide the types' }))
    expect(screen.queryByText('post.claim')).toBeNull()
  })

  it('turns the limits off after it says the effect', async () => {
    await signIn('alice')
    const onRefresh = section()
    click('Change the limits')
    await screen.findByText('For each type of post, choose who can post it.')
    fireEvent.click(limitSwitch())
    click('Continue')
    expect(body()).toMatch(/Everyone who can write here can post anything again/)
    click('Turn off the limits')
    await waitFor(() => expect(onRefresh).toHaveBeenCalled())
    expect(ns.allowed_kinds).toBeUndefined()
  })

  it('reads the limits again when it opens, not the old record on the page', async () => {
    await signIn('alice')
    section()
    ns = { ...ns, allowed_kinds: { everyone: ['post.answer'], by_grant: [] } }
    click('Change the limits')
    expect((await screen.findByRole('radio', { name: 'Answer questions: Everyone who can write' })).checked).toBe(true)
    expect(screen.getByRole('radio', { name: 'Write comments: Nobody' }).checked).toBe(true)
  })

  it('two administrators at one time: the second one sees the new limits and nothing is lost', async () => {
    await signIn('alice')
    section()
    click('Change the limits')
    fireEvent.click(await screen.findByRole('radio', { name: 'Claim work: Nobody' }))
    click('Continue')
    const theirs = { everyone: ['post.status'], by_grant: [] }
    ns = { ...ns, allowed_kinds: theirs }
    click('Save')
    expect(await screen.findByText(/Another administrator changed the limits/)).toBeTruthy()
    expect(screen.getByRole('radio', { name: 'Give a status: Everyone who can write' }).checked).toBe(true)
    expect(sent(PUT)).toEqual([])
    expect(ns.allowed_kinds).toBe(theirs)
  })

  it('a save that fails says so and keeps the dialog', async () => {
    await signIn('alice')
    broken = [409, { error: 'in the trash' }]
    const onRefresh = section()
    click('Change the limits')
    fireEvent.click(await screen.findByRole('radio', { name: 'Claim work: Nobody' }))
    click('Continue'); click('Save')
    expect(await screen.findByText('Not saved. This channel is in the trash. Restore it first.')).toBeTruthy()
    expect(onRefresh).not.toHaveBeenCalled()
  })

  it('takes a type of the administrator by its technical name, checked as the server does', async () => {
    await signIn('alice')
    section()
    click('Change the limits')
    const input = await screen.findByPlaceholderText('post.deploy')
    fireEvent.change(input, { target: { value: 'post deploy' } })
    click('Add this type')
    expect(screen.getByText(/Use only letters/)).toBeTruthy()
    fireEvent.change(input, { target: { value: 'post.deploy' } })
    click('Add this type')
    expect(screen.getByRole('radio', { name: 'post.deploy: Only accounts that I choose' }).checked).toBe(true)
  })
})

describe('what one account can do', () => {
  const target = { username: 'coder', namespace: 'n1', label: 'talk' }
  const open = (t = target) => { const onDone = vi.fn(); show(<GrantDialog target={t} members={PEOPLE} onClose={() => {}} onDone={onDone} log={log} />); return onDone }
  const box = (name) => screen.getByRole('checkbox', { name })
  const choose = (name) => fireEvent.click(screen.getByRole('radio', { name }))

  it('an administrator gives more types, only from the list of the channel; a stored type with no effect stays', async () => {
    await signIn('alice')
    const onDone = open({ ...target, username: 'coder' })
    await screen.findByText('Allow more types of posts for this account')
    expect(screen.getByText('What can coder do in talk?')).toBeTruthy()
    expect(screen.getAllByRole('checkbox')).toHaveLength(3)
    expect(screen.getByText('Not active in this channel')).toBeTruthy()
    expect(box('Ask to delete').getAttribute('aria-checked')).toBe('true')
    expect(body()).toMatch(/coder can read, write comments, claim work and ask to merge\. coder cannot approve requests\./)
    expect(body()).toMatch(/All agents that use an account get the same access\./)
    expect(body()).toMatch(/Limits of this channel/)
    expect(screen.getByRole('region', { name: 'Limits of this channel' }).textContent).not.toMatch(JARGON)
    fireEvent.click(box('Ask to merge'))
    expect(body()).toMatch(/coder cannot ask to merge or approve requests\./)
    click('Save')
    await waitFor(() => expect(onDone).toHaveBeenCalled())
    expect(sent(GRANT)).toEqual([{ username: 'coder', namespace: 'n1', access: 'write', kinds: ['post.ask_delete'] }])
  })

  it('asks before an agent gets the type for decisions', async () => {
    await signIn('alice')
    const onDone = open()
    await screen.findByText('Allow more types of posts for this account')
    fireEvent.click(box('Approve requests'))
    click('Save')
    expect(screen.getByText(/This agent could then approve its own requests\. Continue\?/)).toBeTruthy()
    expect(sent(GRANT)).toEqual([])
    click('Continue')
    await waitFor(() => expect(onDone).toHaveBeenCalled())
    expect(sent(GRANT)[0].kinds).toEqual(['post.ask_merge', 'post.ask_delete', 'post.decision'])
  })

  it('a service such as the Slack gateway gets it with no question', async () => {
    await signIn('alice')
    grants = [{ username: 'gw', namespace: 'n1', access: 'write', kinds: [] }]
    const onDone = open({ ...target, username: 'gw' })
    await screen.findByText('Allow more types of posts for this account')
    fireEvent.click(box('Approve requests'))
    click('Save')
    await waitFor(() => expect(onDone).toHaveBeenCalled())
  })

  it('read hides the choices, says what is lost, and sends no types', async () => {
    await signIn('alice')
    const onDone = open()
    await screen.findByText('Allow more types of posts for this account')
    choose('Read')
    expect(screen.queryByRole('checkbox')).toBeNull()
    expect(screen.getByText(/Can no longer write\. Loses its extra types of posts\./)).toBeTruthy()
    expect(body()).toMatch(/coder can read\. coder cannot post\./)
    click('Save')
    await waitFor(() => expect(onDone).toHaveBeenCalled())
    expect(sent(GRANT)).toEqual([{ username: 'coder', namespace: 'n1', access: 'read' }])
  })

  it('a save of the access alone does not send the types', async () => {
    await signIn('alice')
    const onDone = open()
    await screen.findByText('Allow more types of posts for this account')
    click('Save')
    await waitFor(() => expect(onDone).toHaveBeenCalled())
    expect('kinds' in sent(GRANT)[0]).toBe(false)
  })

  it('the owner sees the result, has no choices, and never sends the types', async () => {
    await signIn('bob')
    const onDone = open()
    await screen.findByText('Only an administrator can allow more types of posts.')
    expect(screen.queryByRole('checkbox')).toBeNull()
    for (const a of ['read', 'write']) {
      choose(a === 'read' ? 'Read' : 'Read and write')
      click('Save')
      await waitFor(() => expect(onDone).toHaveBeenCalledTimes(a === 'read' ? 1 : 2))
    }
    expect(sent(GRANT).some((b) => 'kinds' in b)).toBe(false)
  })

  it('a channel with no limits has no more choices', async () => {
    await signIn('alice')
    ns = { ...ns, allowed_kinds: undefined }
    grants = [{ username: 'coder', namespace: 'n1', access: 'write' }] // an older directory: no kinds
    open()
    expect(await screen.findByText('This channel has no limits. With write access, coder can post anything.')).toBeTruthy()
    expect(screen.queryByRole('checkbox')).toBeNull()
  })

  it('an administrator sets the limits of an existing channel from here, then chooses the types', async () => {
    ns = { ...ns, allowed_kinds: undefined }; grants = []
    await signIn('alice')
    const onClose = vi.fn()
    show(<GrantDialog target={{ kind: 'grant', username: 'gw', namespace: 'n1', label: 'talk' }} members={PEOPLE} onClose={onClose} onDone={vi.fn()} log={log} />)
    await screen.findByRole('button', { name: 'Set limits of this channel' })
    choose('Read and write')
    click('Set limits of this channel')
    await waitFor(() => limitSwitch())
    expect(screen.queryByText('Namespace, then the member, then the access.')).toBeNull()
    expect(screen.getByRole('region', { name: 'Limits of this channel' }).textContent).not.toMatch(JARGON)
    fireEvent.click(limitSwitch())
    click('Continue'); click('Turn on the limits')
    // Back on the account: the choice of access is still there, and nothing
    // is stored for the account before the person saves.
    const approve = await screen.findByRole('checkbox', { name: 'Approve requests' })
    expect(screen.getByRole('radio', { name: 'Read and write' }).checked).toBe(true)
    expect(sent(PUT)).toHaveLength(1)
    expect(sent(GRANT)).toHaveLength(0)
    expect(onClose).not.toHaveBeenCalled()
    fireEvent.click(approve)
    click('Save')
    await waitFor(() => expect(sent(GRANT)).toEqual([{ username: 'gw', namespace: 'n1', access: 'write', kinds: ['post.decision'] }]))
  })

  it('shows the button for the limits to an administrator only', async () => {
    await signIn('bob')
    show(<GrantDialog target={{ kind: 'grant', username: 'coder', namespace: 'n1', label: 'talk' }} members={PEOPLE} onClose={vi.fn()} onDone={vi.fn()} log={log} />)
    await screen.findByText(/All agents that use an account/)
    expect(screen.queryByRole('button', { name: /limits/ })).toBeNull()
  })

  it('an administrator can choose themselves, and an owner cannot', async () => {
    const options = () => screen.getAllByRole('checkbox').map((o) => o.getAttribute('aria-label'))
    await signIn('alice')
    open({ username: '', namespace: 'n1', label: 'talk' })
    expect(options()).toContain('alice')
    cleanup()
    await signIn('bob')
    open({ username: '', namespace: 'n1', label: 'talk' })
    expect(options()).not.toContain('bob')
  })
})

describe('the list of grants', () => {
  it('shows the types with an effect, and the others as not active', () => {
    const { container } = show(<GrantKinds kinds={['post.ask_merge', 'post.ask_delete']} rules={RULES} />)
    expect(within(container).getByText('Ask to merge')).toBeTruthy()
    expect(within(container).getByText('Not active here: ask to delete')).toBeTruthy()
  })
})

describe('a new channel', () => {
  const open = () => { const p = { onClose: vi.fn(), onDone: vi.fn() }; show(<NewNamespaceDialog open members={PEOPLE} log={log} {...p} />); fireEvent.click(screen.getByText('Conversation channel')); fireEvent.change(screen.getByPlaceholderText('design-review'), { target: { value: 'talk' } }); return p }
  const shareAll = () => fireEvent.change(screen.getByRole('dialog').querySelector('select'), { target: { value: 'write' } })

  it('a member who is not an administrator does not see the limits', async () => {
    await signIn('bob')
    const { onDone } = open()
    expect(screen.queryByRole('switch')).toBeNull()
    click('Create')
    await waitFor(() => expect(onDone).toHaveBeenCalledWith('n1'))
    expect(sent(PUT)).toEqual([])
  })

  it('sets the recommended limits after the create, and shares last', async () => {
    await signIn('alice')
    const { onDone } = open()
    shareAll()
    fireEvent.click(limitSwitch())
    expect(body()).toMatch(/Everyone can talk, manage work and manage goals\. Only accounts that you choose can ask for decisions, give instructions to agents and approve requests\./)
    click('Create')
    await waitFor(() => expect(onDone).toHaveBeenCalledWith('n1'))
    expect(sent(PUT)[0].by_grant).toContain('post.decision')
    const order = calls.map((c) => c.key).filter((k) => !k.startsWith('GET') && !k.includes('/auth/'))
    expect(order).toEqual(['POST /api/v1/cluster/namespaces', PUT, GRANT, GRANT, GRANT])
  })

  it('when the limits cannot be set: no success, nothing shared, and a new try', async () => {
    await signIn('alice')
    broken = [500, { error: 'internal error' }]
    const { onDone } = open()
    shareAll()
    fireEvent.click(limitSwitch())
    click('Create')
    expect(await screen.findByText('“talk” exists, but it has no limits yet.')).toBeTruthy()
    expect(onDone).not.toHaveBeenCalled()
    expect(log).not.toHaveBeenCalled()
    expect(sent(GRANT)).toEqual([])
    click('Try again')
    await waitFor(() => expect(sent(PUT)).toHaveLength(2))
    broken = null
    await waitFor(() => expect(screen.getByRole('button', { name: 'Try again' })).toBeTruthy())
    click('Try again')
    await waitFor(() => expect(onDone).toHaveBeenCalledWith('n1'))
    expect(sent('POST /api/v1/cluster/namespaces')).toHaveLength(1)
    expect(sent(GRANT)).toHaveLength(3)
  })

  it('close without limits: the log says it, and the channel is not shared', async () => {
    await signIn('alice')
    broken = [404, { }]
    const { onDone } = open()
    shareAll()
    fireEvent.click(limitSwitch())
    click('Create')
    await screen.findByText('This server cannot set limits yet. Update it first.')
    click('Close without limits')
    expect(onDone).toHaveBeenCalledWith('n1')
    expect(log).toHaveBeenCalledWith('created talk without limits; it is not shared')
    expect(sent(GRANT)).toEqual([])
  })
})
