// RFC-0036 step 4: the screen that moves a namespace to another group.
import { renderToStaticMarkup } from 'react-dom/server'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api } from '../../api'
import { namespaceColumns } from './namespaceColumns'
import { CheckResult, MoveActions, Progress, TransferHistory } from './MoveToGroupDialog'
import { canCancel, canConfirm, groupChoices, initialMove, moveReducer } from './transfers'

const html = (el) => renderToStaticMarkup(el)
const text = (el) => html(el).replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim()
const noop = () => {}
const actions = (s, over = {}) => html(<MoveActions s={s} busy={false} running={!!s.transfer} onClose={noop} onCheck={noop} onConfirm={noop} onCancel={noop} {...over} />)

const GOOD = { ok: true, reasons: [], namespace: 'n1', source_group: 'a', target_group: 'b', rows: 40_000_000, bytes: 3 * 1024 ** 3, target_free_bytes: 90 * 1024 ** 3 }
const REFUSED = { ...GOOD, ok: false, reasons: [{ code: 'target_cordoned', text: 'The group b is cordoned.' }, { code: 'not_enough_space', text: 'b has not enough free space.' }] }
const checked = (check, target = 'b') => moveReducer({ ...initialMove, target }, { type: 'checked', check })
const transfer = (state, over = {}) => ({ id: 't1', kind: 'move', source_group: 'a', target_group: 'b', state, error: '', ...over })

describe('the check', () => {
  it('shows size, free space and each refusal reason, and offers no Confirm', () => {
    const s = checked(REFUSED)
    const out = text(<CheckResult check={s.check} />)
    expect(out).toContain('3.0 GiB')
    expect(out).toContain('90.0 GiB')
    expect(out).toContain('The group b is cordoned.')
    expect(out).toContain('b has not enough free space.')
    expect(canConfirm(s)).toBe(false)
    expect(actions(s)).not.toContain('move now')
  })

  it('says "unknown" for a free space the directory does not know', () => {
    expect(text(<CheckResult check={{ ...GOOD, target_free_bytes: null }} />)).toContain('Free space in the new group unknown')
  })

  it('offers Confirm only for an ok check of the group that is chosen now', () => {
    const s = checked(GOOD)
    expect(canConfirm(s)).toBe(true)
    expect(actions(s)).toContain('move now')
    const other = moveReducer(s, { type: 'target', target: 'c' })
    expect(canConfirm(other)).toBe(false)
    expect(actions(other)).not.toContain('move now')
  })
})

describe('the calls', () => {
  afterEach(() => vi.unstubAllGlobals())
  it('check posts dry_run:true and confirm posts dry_run:false with the target', async () => {
    const calls = []
    vi.stubGlobal('fetch', async (url, init = {}) => { calls.push([init.method || 'GET', url, init.body]); return { ok: true, status: 202, json: async () => ({ dry_run: false, check: { ok: true }, transfer: { id: 't1', state: 'checking' } }) } })
    await api.checkMove('n 1', 'b')
    await api.startMove('n 1', 'b')
    await api.namespaceTransfers('n 1')
    await api.transfer('t1')
    await api.cancelTransfer('t1')
    expect(calls).toEqual([
      ['POST', '/api/v1/cluster/namespaces/n%201/transfers', JSON.stringify({ target_group: 'b', dry_run: true })],
      ['POST', '/api/v1/cluster/namespaces/n%201/transfers', JSON.stringify({ target_group: 'b', dry_run: false })],
      ['GET', '/api/v1/cluster/namespaces/n%201/transfers', undefined],
      ['GET', '/api/v1/cluster/transfers/t1', undefined],
      ['POST', '/api/v1/cluster/transfers/t1/cancel', undefined],
    ])
  })

  it('check reads the directory wire shape: refusals, size_bytes, free space', async () => {
    vi.stubGlobal('fetch', async () => ({ ok: true, status: 200, json: async () => ({ dry_run: true, check: { ok: false, namespace: 'n1', source_group: 'a', target_group: 'b', size_bytes: 2048, needed_bytes: 2458, refusals: [{ code: 'target_cordoned', message: 'The group b is cordoned.' }] } }) }))
    const c = await api.checkMove('n1', 'b')
    expect(c).toMatchObject({ ok: false, target_group: 'b', bytes: 2048, target_free_bytes: null })
    expect(c.reasons).toEqual([{ code: 'target_cordoned', text: 'The group b is cordoned.' }])
    expect(text(<CheckResult check={c} />)).toContain('The group b is cordoned.')
  })

  it('a start answers the transfer from inside the 202 body', async () => {
    vi.stubGlobal('fetch', async () => ({ ok: true, status: 202, json: async () => ({ dry_run: false, check: { ok: true }, transfer: { id: 'tr-9', state: 'checking' } }) }))
    expect(await api.startMove('n1', 'b')).toEqual({ id: 'tr-9', state: 'checking' })
  })

  it('a refused start throws the refusal words, not a bare status', async () => {
    vi.stubGlobal('fetch', async () => ({ ok: false, status: 409, json: async () => ({ dry_run: false, check: { ok: false, refusals: [{ code: 'transfer_running', message: 'A transfer of this namespace runs.' }] } }) }))
    await expect(api.startMove('n1', 'b')).rejects.toMatchObject({ status: 409, message: 'A transfer of this namespace runs.' })
  })

  it('a refused cancel keeps the directory words and the status', async () => {
    vi.stubGlobal('fetch', async () => ({ ok: false, status: 409, json: async () => ({ error: 'too late' }) }))
    await expect(api.cancelTransfer('t1')).rejects.toMatchObject({ status: 409, message: 'too late' })
  })
})

describe('the progress', () => {
  const status = (state) => [...html(<Progress transfer={transfer(state)} />).matchAll(/data-step="(\w+)" data-status="(\w+)"/g)].map((m) => `${m[1]}:${m[2]}`)

  it('marks each step as passed, current or later', () => {
    expect(status('copying')).toEqual(['checking:passed', 'copying:current', 'comparing:later', 'switching:later', 'done:later'])
    expect(status('switching')).toEqual(['checking:passed', 'copying:passed', 'comparing:passed', 'switching:current', 'done:later'])
    expect(status('done').every((s) => s.endsWith(':passed'))).toBe(true)
  })

  it('shows the error of a failed move, and that the namespace stays', () => {
    const out = text(<Progress transfer={transfer('failed', { error: 'the new group ran out of disk space' })} />)
    expect(out).toContain('The move failed.')
    expect(out).toContain('the new group ran out of disk space')
    expect(out).toContain('stays in a')
  })

  it('shows a cancelled move', () => {
    expect(text(<Progress transfer={transfer('cancelled')} />)).toContain('The move was cancelled.')
  })

  it('says the old group is being released while releases are owed', () => {
    expect(text(<Progress transfer={transfer('failed', { release_owed: ['i1'] })} />)).toContain('Releasing the old group.')
    expect(text(<Progress transfer={transfer('failed')} />)).not.toContain('Releasing the old group.')
  })
})

describe('Cancel', () => {
  it('shows before switching and hides from switching on', () => {
    for (const st of ['checking', 'copying', 'comparing']) {
      expect(canCancel(st)).toBe(true)
      expect(actions({ ...initialMove, phase: 'running', transfer: transfer(st) })).toContain('cancel the move')
    }
    for (const st of ['switching', 'done', 'failed', 'cancelled']) {
      expect(canCancel(st)).toBe(false)
      expect(actions({ ...initialMove, phase: 'running', transfer: transfer(st) })).not.toContain('cancel the move')
    }
  })
})

describe('the history', () => {
  it('lists the newest transfer first', () => {
    const list = [
      transfer('done', { id: 'old', created_at: '2026-12-01T10:00:00Z', source_group: 'x', target_group: 'y' }),
      transfer('failed', { id: 'new', created_at: '2026-12-10T10:00:00Z', source_group: 'y', target_group: 'z', error: 'disk full' }),
    ]
    const out = text(<TransferHistory transfers={list} />)
    expect(out.indexOf('y → z')).toBeGreaterThan(-1)
    expect(out.indexOf('y → z')).toBeLessThan(out.indexOf('x → y'))
    expect(out).toContain('disk full')
  })

  it('says so when there is none', () => {
    expect(text(<TransferHistory transfers={[]} />)).toContain('No transfers of this namespace yet.')
  })
})

describe('the group choice', () => {
  it('leaves out the current group and shows members and leader', () => {
    const nodes = [{ node_id: 'a', status: 'ACTIVE' }, { node_id: 'b', status: 'ACTIVE' }, { node_id: 'c', status: 'DRAINING' }]
    const groups = { b: { instances: [{ instance_id: 'b-0', role: 'PRIMARY', status: 'ACTIVE' }, { instance_id: 'b-1', role: 'REPLICA', status: 'ACTIVE' }] }, c: { instances: [] } }
    expect(groupChoices(nodes, groups, 'a')).toEqual([
      { value: 'b', label: 'b — 2 members, leader b-0' },
      { value: 'c', label: 'c — 0 members, no leader, draining' },
    ])
  })
})

describe('the moving badge', () => {
  const cell = (row, opts) => html(namespaceColumns({ withActions: { onLimits: noop, onMove: noop, ...opts } })[0].render({ namespace: 'n1', ...row }))
  it('shows while a transfer runs, and not when it ended', () => {
    expect(cell({}, { moving: () => true })).toContain('moving')
    expect(cell({ transfer_state: 'copying' })).toContain('moving')
    expect(cell({ transfer_state: 'done' })).not.toContain('moving')
    expect(cell({}, { moving: () => false })).not.toContain('moving')
  })
})
