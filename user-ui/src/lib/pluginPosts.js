// pluginPosts.js: which types of posts a link sends from its statefs channel
// to the plugin (the `kinds` of a link, docs/user-console-plugins.md), with
// no screen in it. It is about this one direction. What people may send into
// statefs is in the permissions of the link (lib/pluginPeople.js).
//
// A link with an empty list uses the default of the plugin. So this file
// sends an empty list when the selection is the default, and the screen does
// not let a person save with nothing selected.
import { actionPath, channelField, StepError } from './plugins'

const strings = (v) => (Array.isArray(v) ? v.filter((x) => typeof x === 'string' && x) : [])

// POSTS: the plain words. `what` says when a person sees such a post.
export const POSTS = [
  { group: 'Talk', items: [
    { kind: 'post.question', name: 'Questions', what: 'An agent asks, also for an approval, with its buttons.' },
    { kind: 'post.answer', name: 'Answers', what: 'The answer to a question.' },
    { kind: 'post.comment', name: 'Comments', what: 'All other talk.' },
  ] },
  { group: 'Progress', items: [
    { kind: 'post.status', name: 'Status', what: 'What somebody does now.' },
    { kind: 'post.report', name: 'Reports', what: 'What somebody found or finished.' },
    { kind: 'post.artifact', name: 'Results', what: 'A file or a link that somebody made.' },
  ] },
  { group: 'Work', items: [
    { kind: 'post.request', name: 'Requests', what: 'A task for somebody to take.' },
    { kind: 'post.claim', name: 'Claims', what: 'Somebody takes a task.' },
    { kind: 'post.move', name: 'Moves', what: 'A task goes to its next stage.' },
    { kind: 'post.close', name: 'Closed', what: 'A task ends.' },
  ] },
  { group: 'Goals', items: [
    { kind: 'post.objective', name: 'Goals', what: 'A goal, or a change of one.' },
    { kind: 'post.assessment', name: 'Assessments', what: 'How far a goal is.' },
  ] },
]
export const QUESTION = 'post.question'
// The order of the screen is also the order of a list that goes out: the
// plugin starts a link again for a list in another order.
const NAMES = new Map(POSTS.flatMap((g) => g.items.map((i) => [i.kind, i.name])))
export const nameOf = (kind) => NAMES.get(kind) || kind
const place = (kind) => { const at = [...NAMES.keys()].indexOf(kind); return at < 0 ? NAMES.size : at }
const ordered = (kinds) => [...kinds].sort((a, b) => place(a) - place(b) || a.localeCompare(b))

// canChoose: the links of this plugin have a list that a person can change.
// The plugin must say which kinds it takes (out_kinds). The Slack gateway
// v0.7.1 has the list and does not say them, and it must not get a change: it
// deletes a link, with its permissions, when the statefs channel was renamed.
export const canChoose = (desc, item) => !!desc?.links?.add && !!channelField(desc) && strings(desc.outKinds).length > 0 && Array.isArray(item?.kinds)

// offered: what a link can send, and what it sends when nobody chose.
export function offered(desc) {
  const kinds = strings(desc?.outKinds)
  return { kinds, start: strings(desc?.outDefault).filter((k) => kinds.includes(k)) }
}

// groupsOf: the groups for the screen. A kind that has no words here shows
// with its technical name, so a newer plugin loses nothing.
export function groupsOf(desc, item) {
  const all = [...new Set([...offered(desc).kinds, ...strings(item?.kinds).filter((k) => k !== 'all')])]
  const known = POSTS.map((g) => ({ ...g, items: g.items.filter((i) => all.includes(i.kind)) })).filter((g) => g.items.length)
  const other = all.filter((k) => !NAMES.has(k)).map((k) => ({ kind: k, name: k, what: '' }))
  return other.length ? [...known, { group: 'Other', items: other }] : known
}

// selectionOf: what the link sends now.
export function selectionOf(desc, item) {
  const has = strings(item?.kinds)
  const { kinds, start } = offered(desc)
  if (!has.length) return start
  return has.includes('all') ? kinds : has
}

const same = (a, b) => a.length === b.length && a.every((k) => b.includes(k))
export const isDefault = (desc, kinds) => same(kinds, offered(desc).start)

// changed: the selection is not what the link has. A save of the same would
// start the link again for nothing, and would end an "all".
export const changed = (desc, item, kinds) => !same(kinds, selectionOf(desc, item))

// summary: one line for the row of the link.
export function summary(desc, item) {
  const now = selectionOf(desc, item)
  const { kinds } = offered(desc)
  if (kinds.every((k) => now.includes(k))) return 'All types in the list go out.'
  return `Goes out: ${ordered(now).map(nameOf).join(', ')}. The rest stays in statefs.`
}

// linkNow reads the link again: undefined when it is gone.
async function linkNow(desc, base, item, deps) {
  if (!desc.state) return item
  const answer = await deps.api.plugin.call(base, desc.state.method, actionPath(desc.state, { tenant: deps.tenant }))
  const keys = desc.links.add.fields.map((f) => f.name)
  return (Array.isArray(answer?.links) ? answer.links : []).find((l) => keys.every((k) => (l?.[k] || '') === (item[k] || '')))
}

// check stops a save over a change of somebody else. Another admin can have removed it (a save would
// then make it again) or changed its list (a save would undo that).
async function check(desc, base, item, deps) {
  const now = await linkNow(desc, base, item, deps)
  if (!now) throw new StepError('This link was removed or changed. Close this list and look at the links again.', 'link_changed', 'link')
  const has = strings(now.kinds)
  if (!same(has, strings(item.kinds)) && !(item.sent && same(has, item.sent))) {
    throw Object.assign(new StepError('Somebody else changed this list, so nothing was saved. You see their selection now.', 'list_changed', 'link'), { now })
  }
}

// save sends the same link again, with its list. The plugin then replaces
// the link and keeps its permissions. No grant changes. The fields go as the
// plugin gave them: another conversation id would end the permissions.
// `item` is the link as it was when the person began to select. It answers
// what the plugin said, and the list that the link has now: a refused change
// can be stored or not, so it reads that. When the read fails, `sent` is the
// list that the link can also have.
export async function save(desc, base, item, kinds, deps) {
  if (!canChoose(desc, item)) throw new StepError('This plugin does not offer that.', 'not_offered', 'link')
  if (!kinds.length) throw new StepError('Select at least one type.', 'bad_request', 'link')
  await check(desc, base, item, deps)
  const add = desc.links.add
  const body = {}
  for (const f of add.fields) if (typeof item[f.name] === 'string' && item[f.name]) body[f.name] = item[f.name]
  body.kinds = isDefault(desc, kinds) ? [] : ordered(kinds)
  const out = await deps.api.plugin.call(base, add.method, actionPath(add, { tenant: deps.tenant }), body)
  const refused = out?.state === 'refused'
  const now = refused ? await linkNow(desc, base, item, deps).catch(() => null) : null
  return { state: out?.state || '', reason: out?.reason || '', kinds: refused ? strings((now || item).kinds) : body.kinds, sent: refused && !now ? body.kinds : undefined }
}
