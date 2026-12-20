// allowedKinds.js: the limits on what can be posted (RFC-0035), with no
// screen in it. The two consoles have the same copy of this file and of
// src/kinds/: ui/src/kinds/sameFiles.test.js fails when they differ.
//
// Do not mix this with the `kind` label of a namespace (conversation, log
// or data). This file is about the `kind` of a row: what one post is.
//
// The record has allowed_kinds {everyone, by_grant}. No field means no
// limits. Two empty lists mean that nobody can post. The directory puts the
// result in the ticket and the member refuses the other rows: the console
// only edits the lists and says, in plain words, what they do.

// The limits of the server (cluster/pkg/cluster/allowedkinds.go).
export const MAX_KINDS = 32
export const MAX_KIND_BYTES = 64
const KIND_CHARS = /^[A-Za-z0-9._:/-]+$/

// The kind that approves or refuses a request. An agent that has it can
// approve its own request, so the screens warn about it.
export const DECISION = 'post.decision'

export const EVERYONE = 'everyone'
export const CHOSEN = 'by_grant'
export const NOBODY = 'nobody'

// ── the catalogue ────────────────────────────────────────────────────────

// GROUPS: `phrase` is what an account can do when it has the full group.
// `choice` is the recommended choice for a channel (RFC-0035 §5).
export const GROUPS = [
  { id: 'talk', phrase: 'talk', choice: EVERYONE },
  { id: 'work', phrase: 'manage work', choice: EVERYONE },
  { id: 'goals', phrase: 'manage goals', choice: EVERYONE },
  { id: 'ask', phrase: 'ask for decisions', choice: CHOSEN },
  { id: 'instruct', phrase: 'give instructions', choice: CHOSEN },
  { id: 'decide', phrase: 'decide', choice: CHOSEN },
]

// CATALOGUE: the kinds that have plain words. `does` completes the sentence
// "Everyone can …".
export const CATALOGUE = [
  { kind: 'post.comment', group: 'talk', does: 'write comments' },
  { kind: 'post.question', group: 'talk', does: 'ask questions' },
  { kind: 'post.answer', group: 'talk', does: 'answer questions' },
  { kind: 'post.status', group: 'talk', does: 'give a status' },
  { kind: 'post.report', group: 'talk', does: 'write reports' },
  { kind: 'post.artifact', group: 'talk', does: 'share results' },
  { kind: 'post.request', group: 'work', does: 'request work' },
  { kind: 'post.claim', group: 'work', does: 'claim work' },
  { kind: 'post.move', group: 'work', does: 'move work to the next step' },
  { kind: 'post.close', group: 'work', does: 'close work' },
  { kind: 'post.objective', group: 'goals', does: 'set goals' },
  { kind: 'post.assessment', group: 'goals', does: 'assess goals' },
  { kind: 'meta.purpose', group: 'goals', does: 'write the purpose' },
  { kind: 'meta.summary', group: 'goals', does: 'write the summary' },
  { kind: 'post.ask_approval', group: 'ask', does: 'ask for approval' },
  { kind: 'post.ask_merge', group: 'ask', does: 'ask to merge' },
  { kind: 'post.ask_release', group: 'ask', does: 'ask to release' },
  { kind: 'post.ask_delete', group: 'ask', does: 'ask to delete' },
  { kind: 'post.instruct', group: 'instruct', does: 'give instructions to agents' },
  { kind: DECISION, group: 'decide', does: 'approve requests' },
]

const KNOWN = new Map(CATALOGUE.map((k) => [k.kind, k]))
export const isKnown = (kind) => KNOWN.has(kind)

export const capital = (s) => (s ? s[0].toUpperCase() + s.slice(1) : '')

// labelOf: the plain words for a kind, or '' when the console does not know
// it. The screen then shows only the technical name.
export const labelOf = (kind) => capital(KNOWN.get(kind)?.does)

// ── the place ────────────────────────────────────────────────────────────

// isChannel and placeWord read the labels of a namespace. The word
// "namespace" is not on these screens, so each place gets a common word.
export const isChannel = (scope) => scope?.kind === 'conversation' && scope?.mode === 'shared'
export function placeWord(scope) {
  if (isChannel(scope)) return 'channel'
  if (scope?.kind === 'log' || scope?.kind === 'conversation') return 'log'
  return 'data store'
}

// ── the rules ────────────────────────────────────────────────────────────

const strings = (v) => (Array.isArray(v) ? v.filter((x) => typeof x === 'string' && x) : [])

// rulesOf reads the limits of a record; null = no limits. An older
// directory sends no field, so it also gives null.
export function rulesOf(meta) {
  const r = meta?.allowed_kinds
  if (!r || typeof r !== 'object') return null
  return { everyone: strings(r.everyone), by_grant: strings(r.by_grant) }
}

// choiceIn: who can post a kind. With no limits, everyone can.
export function choiceIn(rules, kind) {
  if (!rules || rules.everyone.includes(kind)) return EVERYONE
  return rules.by_grant.includes(kind) ? CHOSEN : NOBODY
}

const sameSet = (a, b) => a.length === b.length && a.every((x) => b.includes(x))
export function sameRules(a, b) {
  if (!a || !b) return !a && !b
  return sameSet(a.everyone, b.everyone) && sameSet(a.by_grant, b.by_grant)
}

// ── the draft: what the person edits ─────────────────────────────────────

// recommended: the ready-made list for a channel.
export function recommended() {
  const choice = Object.fromEntries(GROUPS.map((g) => [g.id, g.choice]))
  return CATALOGUE.map((k) => ({ kind: k.kind, choice: choice[k.group] }))
}

// draftOf: {on, kinds: [{kind, choice}]}. A channel shows each known kind.
// Other places start empty, because the known kinds are those of a channel.
export function draftOf(rules, channel) {
  if (!rules) return { on: false, kinds: channel ? recommended() : [] }
  const listed = [...rules.everyone, ...rules.by_grant]
  const shown = channel ? [...CATALOGUE.map((k) => k.kind), ...listed.filter((k) => !isKnown(k))] : listed
  return { on: true, kinds: shown.map((kind) => ({ kind, choice: choiceIn(rules, kind) })) }
}

export const rulesFrom = (draft) => (draft.on
  ? { everyone: draft.kinds.filter((k) => k.choice === EVERYONE).map((k) => k.kind), by_grant: draft.kinds.filter((k) => k.choice === CHOSEN).map((k) => k.kind) }
  : null)

export const choose = (draft, kind, choice) => ({ ...draft, kinds: draft.kinds.map((k) => (k.kind === kind ? { ...k, choice } : k)) })

// addKind: a new kind starts with "only chosen accounts". If the person
// forgets it, a post is refused, and that is easier to see than a post that
// must not be there.
export const addKind = (draft, kind) => ({ ...draft, kinds: [...draft.kinds, { kind, choice: CHOSEN }] })

// kindError: why a typed kind is not possible, or ''. The same checks as
// the server. The characters are ASCII, so length = bytes.
export function kindError(kind, kinds = []) {
  if (!kind) return 'Type a technical name first.'
  if (!KIND_CHARS.test(kind)) return 'Use only letters, digits and . _ - : /'
  if (kind.length > MAX_KIND_BYTES) return `Use ${MAX_KIND_BYTES} characters or fewer.`
  return kinds.includes(kind) ? 'This type is already in the list.' : ''
}

export function rulesError(rules) {
  const n = rules ? rules.everyone.length + rules.by_grant.length : 0
  return n > MAX_KINDS ? `You allow ${n} types. The limit is ${MAX_KINDS}: choose “Nobody” for some of them.` : ''
}

// ── the words ────────────────────────────────────────────────────────────

export function join(words, last = 'and') {
  if (words.length < 2) return words.join('')
  return `${words.slice(0, -1).join(', ')} ${last} ${words[words.length - 1]}`
}

// phrases: what an account can do with these kinds. A full group is one
// phrase ("manage work"), so a long list stays readable.
export function phrases(kinds) {
  const has = new Set(kinds)
  const out = GROUPS.flatMap((g) => {
    const all = CATALOGUE.filter((k) => k.group === g.id)
    const mine = all.filter((k) => has.has(k.kind))
    return all.length > 1 && mine.length === all.length ? [g.phrase] : mine.map((k) => k.does)
  })
  return [...out, ...[...has].filter((k) => !isKnown(k)).map((k) => `post “${k}”`)]
}

// whoChosen: the administrator chooses the accounts ("you"). All other
// readers, and the operator, only see that somebody chose them.
const whoChosen = (you) => (you ? 'Only accounts that you choose' : 'Only chosen accounts')

// choiceLabels: the three choices, as the screen shows them.
export const choiceLabels = (you) => ({
  [EVERYONE]: 'Everyone who can write',
  [CHOSEN]: you ? 'Only accounts that I choose' : 'Only chosen accounts',
  [NOBODY]: 'Nobody',
})

// resultOf: the limits in sentences. `nobody` = the kinds on the screen that
// nobody can post.
export function resultOf(rules, { you = false, nobody = [] } = {}) {
  if (!rules) return 'Everyone who can write here can post anything.'
  if (!rules.everyone.length && !rules.by_grant.length) return 'Nobody can post here.'
  return [
    rules.everyone.length ? `Everyone can ${join(phrases(rules.everyone))}.` : '',
    rules.by_grant.length ? `${whoChosen(you)} can ${join(phrases(rules.by_grant))}.` : '',
    nobody.length ? `Nobody can ${join(phrases(nobody), 'or')}.` : '',
    'All other types of posts are refused.',
  ].filter(Boolean).join(' ')
}

export const nobodyIn = (draft) => draft.kinds.filter((k) => k.choice === NOBODY).map((k) => k.kind)

// ── a change of the limits ───────────────────────────────────────────────

// changeOf names a change: same, on, off, less (somebody can post less) or
// more.
const RANK = { [NOBODY]: 0, [CHOSEN]: 1, [EVERYONE]: 2 }
export function changeOf(before, after) {
  if (sameRules(before, after)) return 'same'
  if (!before) return 'on'
  if (!after) return 'off'
  const kinds = [...before.everyone, ...before.by_grant]
  return kinds.some((k) => RANK[choiceIn(after, k)] < RANK[choiceIn(before, k)]) ? 'less' : 'more'
}

// ── where a grant comes from (RFC-0039) ──────────────────────────────────

// The list of grants has one row for each direct grant and one row for each
// team grant of each seat. `source` is "direct" or the name of the team. A
// list from a directory with no teams has no `source`: all rows are direct.
export const DIRECT = 'direct'
export const isDirect = (g) => !g.source || g.source === DIRECT

// effectiveGrants: one row for each (account, namespace), by the rules of
// the directory (RFC-0039 §6.3): a direct row wins, whole. Else the team rows
// add up: write if one row has write, and the kinds of the write rows.
// Each row keeps its first fields and gets `source` ("direct" or the team
// names), `teams` (the names that give it, when it comes from teams) and
// `replaces` (the teams that a direct row replaces).
export function effectiveGrants(rows) {
  const groups = new Map()
  for (const g of rows || []) {
    const key = `${g.username}\u0000${g.namespace}`
    groups.set(key, [...(groups.get(key) || []), g])
  }
  return [...groups.values()].map((group) => {
    const direct = group.find(isDirect)
    const teams = group.filter((g) => !isDirect(g))
    const names = [...new Set(teams.map((g) => g.source))].sort()
    if (direct) return { ...direct, source: DIRECT, teams: [], replaces: names }
    const writes = teams.filter((g) => g.access === 'write')
    const kinds = [...new Set(writes.flatMap((g) => strings(g.kinds)))]
    // `last_used_at`, when the directory sends it, is the latest of the team rows (null when none was used).
    const used = teams.some((g) => 'last_used_at' in g) ? { last_used_at: teams.map((g) => g.last_used_at).filter(Boolean).sort().pop() ?? null } : {}
    return { ...teams[0], ...used, access: writes.length ? 'write' : 'read', kinds, source: names.join(', '), teams: names, replaces: [] }
  })
}

// writersOf: the accounts that can write, with the more kinds of each: the
// owner and the administrators (they need no grant to write), then each
// account with a write grant, direct or from its teams. A read grant gives
// no kinds.
export function writersOf(meta, grants, people) {
  const byName = new Map()
  for (const p of people || []) {
    if (p.is_admin || (p.id && p.id === meta?.owner_membership_id)) byName.set(p.username, { username: p.username, kinds: [] })
  }

  for (const g of effectiveGrants(grants)) {
    if (g.access === 'write') byName.set(g.username, { username: g.username, kinds: strings(g.kinds) })
  }
  return [...byName.values()]
}

const canPost = (rules, granted, kind) => choiceIn(rules, kind) === EVERYONE || (choiceIn(rules, kind) === CHOSEN && granted.includes(kind))

// losersOf: which accounts can post less after the change, and what they
// lose: [{usernames, loses}]. Accounts that lose the same are in one row.
// When there were no limits before, each account also loses all the types
// that the console cannot name.
export function losersOf(before, after, writers) {
  if (!after) return []
  const kinds = before ? [...before.everyone, ...before.by_grant] : CATALOGUE.map((k) => k.kind)
  const rows = new Map()
  for (const w of writers) {
    const lost = kinds.filter((k) => canPost(before, w.kinds, k) && !canPost(after, w.kinds, k))
    const loses = [...phrases(lost), ...(before ? [] : ['post other types'])]
    if (!loses.length) continue
    const key = loses.join('\n')
    rows.set(key, { usernames: [...(rows.get(key)?.usernames || []), w.username], loses })
  }
  return [...rows.values()]
}

// ── one account ──────────────────────────────────────────────────────────

// moreKinds: the choices for one account. `open` is the by_grant list of
// the place. `idle` is stored for the account, but has no effect here now:
// it stays until an administrator removes it.
export function moreKinds(rules, stored) {
  const open = rules ? rules.by_grant : []
  return { open, idle: strings(stored).filter((k) => !open.includes(k)) }
}

// activeKinds: the more kinds that have an effect.
export const activeKinds = (rules, stored) => (rules ? rules.by_grant.filter((k) => strings(stored).includes(k)) : [])

// accountCan: {can, cannot}: the kinds that the account can post here, and
// the kinds that an administrator can still allow.
export function accountCan(rules, stored) {
  const active = activeKinds(rules, stored)
  return { can: [...(rules?.everyone || []), ...active], cannot: (rules?.by_grant || []).filter((k) => !active.includes(k)) }
}

// accountResult: the sentence for one account. `always` = the owner or an
// administrator, who can write also with no grant or a read grant.
export function accountResult({ who, access, rules, kinds = [], always = false, place = 'channel' }) {
  const writes = access === 'write' || always
  if (!writes) return `${who} can read. ${who} cannot post.`
  if (!rules) return `${who} can read and post anything.`
  const { can, cannot } = accountCan(rules, access === 'write' ? kinds : [])
  const not = cannot.length ? ` ${who} cannot ${join(phrases(cannot), 'or')}.` : ''
  if (!can.length) return `${who} can read. ${who} cannot post in this ${place}.`
  return `${who} can ${join(['read', ...phrases(can)])}.${not}`
}

// approvesOwn: an agent that gets the kind for decisions now, and did not
// have it.
export const approvesOwn = (accountKind, before, after) => accountKind === 'agent' && after.includes(DECISION) && !before.includes(DECISION)

// ── errors ───────────────────────────────────────────────────────────────

// limitErrorWords: an error of the allowed-kinds call in plain words. A 404
// with the words of the directory is a place that is gone. Each other 404,
// or a 405, is an older directory that does not have the route.
export function limitErrorWords(e, place = 'channel') {
  const message = String(e?.message || e || '')
  if (e?.status === 403) return 'Only an administrator can change this. Your sign-in must have full administrator rights.'
  if (e?.status === 409) return `This ${place} is in the trash. Restore it first.`
  if (e?.status === 404 && /not pinned|not found/i.test(message)) return `This ${place} is not there any more.`
  if (e?.status === 404 || e?.status === 405) return 'This server cannot set limits yet. Update it first.'
  if (e?.status >= 500) return 'The server had a problem. Try again.'
  return message
}
