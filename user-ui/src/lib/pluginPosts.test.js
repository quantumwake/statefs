// The types of posts of a link: what the plugin says, what the list in the
// link means, and what a save sends.
import { describe, it, expect, vi } from 'vitest'
import * as P from './plugins'
import * as Posts from './pluginPosts'
import { HOSTED_ID_FIELD } from '../test/pluginFixtures'

const desc = (more) => P.normalizeDescription({ ...HOSTED_ID_FIELD, ...more })
const NEW = { out_kinds: ['post.question', 'post.status', 'post.request', 'post.move', 'post.new_thing'], out_kinds_default: ['post.question', 'post.status'] }
const item = (kinds, more) => ({ conversation: 'support', conversation_id: 'ns-1', channel: 'C1', channel_name: 'support', kinds, ...more })
const names = (d, it) => Posts.groupsOf(d, it).flatMap((g) => g.items.map((i) => i.kind))

describe('what a link can send', () => {
  it('a gateway that says its types: those, and one that home has no words for', () => {
    expect(Posts.groupsOf(desc(NEW), item([])).map((g) => [g.group, g.items.map((i) => i.name)])).toEqual([
      ['Talk', ['Questions']], ['Progress', ['Status']], ['Work', ['Requests', 'Moves']], ['Other', ['post.new_thing']],
    ])
  })
  it('a type that is in the list of the link stays on the screen, also when nobody offers it', () => {
    expect(names(desc(NEW), item(['post.ask_merge']))).toContain('post.ask_merge')
  })
  it('an empty list is the default, and "all" is each type', () => {
    expect(Posts.selectionOf(desc(NEW), item([]))).toEqual(['post.question', 'post.status'])
    expect(Posts.selectionOf(desc(NEW), item(['all']))).toEqual(NEW.out_kinds)
    expect(Posts.summary(desc(NEW), item(['all']))).toBe('All types in the list go out.')
    expect(Posts.summary(desc(NEW), item(['post.move', 'post.question']))).toBe('Goes out: Questions, Moves. The rest stays in statefs.')
  })
  it('a plugin whose links have no list has no screen for it', () => {
    expect(Posts.canChoose(desc(NEW), item([]))).toBe(true)
    expect(Posts.canChoose(desc(NEW), item(undefined))).toBe(false)
    expect(Posts.canChoose(desc({ ...NEW, link_actions: {} }), item([]))).toBe(false)
  })
  it('the gateway v0.7.1 has the list but does not say its kinds: no screen, because a change can delete the link there', () => {
    expect(Posts.canChoose(desc(), item([]))).toBe(false)
  })
  it('a selection that the link has already is no change', () => {
    expect(Posts.changed(desc(NEW), item(['all']), [...NEW.out_kinds].reverse())).toBe(false)
    expect(Posts.changed(desc(NEW), item([]), ['post.status', 'post.question'])).toBe(false)
    expect(Posts.changed(desc(NEW), item([]), ['post.status'])).toBe(true)
  })
})

describe('a save', () => {
  const run = async (d, it_, kinds) => {
    const call = vi.fn(async (_, method) => (method === 'GET' ? { links: [it_] } : { state: 'running' }))
    await Posts.save(d, 'https://gw', it_, kinds, { api: { plugin: { call } }, tenant: 'acme' })
    return call.mock.calls.find((c) => c[1] === 'POST')
  }
  it('sends the same link with the list, always in one order', async () => {
    const want = ['https://gw', 'POST', '/v1/slack/links', { conversation: 'support', conversation_id: 'ns-1', channel: 'C1', kinds: ['post.question', 'post.request', 'post.move'] }]
    expect(await run(desc(NEW), item([]), ['post.move', 'post.request', 'post.question'])).toEqual(want)
    expect(await run(desc(NEW), item([]), ['post.question', 'post.move', 'post.request'])).toEqual(want)
  })
  it('sends an empty list for the default, so the link follows a later default', async () => {
    expect((await run(desc(NEW), item(['all']), ['post.status', 'post.question']))[3].kinds).toEqual([])
  })
  it('sends no conversation id for a link that has none', async () => {
    expect('conversation_id' in (await run(desc(NEW), item([], { conversation_id: undefined }), ['post.move']))[3]).toBe(false)
  })
  it('never sends nothing: that would turn the default on', async () => {
    await expect(run(desc(NEW), item([]), [])).rejects.toThrow('Select at least one type.')
  })
  it('looks at this link only, and not at another one of the same channel', async () => {
    const call = vi.fn(async (_, method) => (method === 'GET' ? { links: [item(['post.move'], { channel: 'C9' })] } : {}))
    await expect(Posts.save(desc(NEW), 'https://gw', item(['post.move']), ['post.status'], { api: { plugin: { call } }, tenant: 'acme' })).rejects.toThrow('This link was removed or changed.')
    expect(call).toHaveBeenCalledTimes(1)
  })
  it('a refused change that cannot be read again: the next save takes both lists as its own', async () => {
    let reads = 0; let stored = []
    const call = vi.fn(async (_, method, path, body) => {
      if (method === 'POST') { stored = body.kinds; return { state: 'refused', reason: 'not_member' } }
      reads += 1
      if (reads === 2) throw new Error('down')
      return { links: [item(stored)] }
    })
    const deps = { api: { plugin: { call } }, tenant: 'acme' }
    const out = await Posts.save(desc(NEW), 'https://gw', item([]), ['post.move'], deps)
    expect(out).toMatchObject({ state: 'refused', kinds: [], sent: ['post.move'] })
    await Posts.save(desc(NEW), 'https://gw', item(out.kinds, { sent: out.sent }), ['post.status'], deps)
    expect(stored).toEqual(['post.status'])
  })
})
