// kinds.js — what a namespace is FOR, written as scope labels.
//
// statefs itself has one kind of namespace: an ordered, append-only log
// of rows. What a namespace is used for lives in its scope (free-form
// labels the directory stores and searches by containment). The console
// writes three shapes, and the README's "Namespace kinds" section defines
// them for every other tool:
//
//   channel       {kind: conversation, mode: shared, name, description?, tags?}
//                 parley's shared conversation, byte for byte — the
//                 contract is parley's pkg/naming Shared.Scope(), and the
//                 display name is the channel name, so `parley list`
//                 (filter {kind: conversation, mode: shared}) shows it
//   activity log  {kind: log, records: agent|app|traces, source?, tags?}
//                 parley's per-session agent logs ({kind: conversation,
//                 mode: agent}) are classified here too
//   data          {kind: data, description?, tags?}
//                 and every namespace with no kind at all
//
// Every function here is pure: the dialogs and the inspector call them,
// and kinds.test.js pins the exact keys.

export const KIND_CHANNEL = 'channel'
export const KIND_LOG = 'log'
export const KIND_DATA = 'data'

// PURPOSES: the "what is this namespace for?" cards, in the order shown.
// The channel is first and the default.
export const PURPOSES = [
  { id: KIND_CHANNEL, title: 'Conversation channel', text: 'A shared channel where people and agents talk: parley, Slack, bots.' },
  { id: KIND_LOG, title: 'Activity log', text: "A running record of what something does: an agent's steps, reasoning and tool calls, or an app's logs and traces. Kept in order, never changed, so you can audit it, measure it and improve it." },
  { id: KIND_DATA, title: 'Data', text: 'An empty namespace for any data you write, queried with SQL.' },
]

// KIND_LABELS: the word a list badge and a filter chip show.
export const KIND_LABELS = { [KIND_CHANNEL]: 'Channel', [KIND_LOG]: 'Activity log', [KIND_DATA]: 'Data' }

// RECORDS: what an activity log records (scope "records").
export const RECORDS = [
  { value: 'agent', label: "An agent's steps, reasoning and tool calls" },
  { value: 'app', label: "An app's logs" },
  { value: 'traces', label: 'Traces' },
]

// cleanTags trims each tag and drops the empty ones; [] when none are left.
export function cleanTags(tags) {
  if (!Array.isArray(tags)) return []
  return tags.map((t) => String(t).trim()).filter(Boolean)
}

// put sets s[k] = v only when v says something (parley's naming.put).
function put(s, k, v) {
  const t = typeof v === 'string' ? v.trim() : ''
  if (t) s[k] = t
}

// putTags sets s.tags only when there is at least one tag (parley's rule).
function putTags(s, tags) {
  const t = cleanTags(tags)
  if (t.length) s.tags = t
}

// channelScope is parley's Shared.Scope(): kind, mode, name and class
// always (class ["shared"] puts the channel in the Namespaces page's Shared
// group); description and tags only when given.
export function channelScope({ name, description, tags }) {
  const s = { kind: 'conversation', mode: 'shared', name: (name || '').trim(), class: ['shared'] }
  put(s, 'description', description)
  putTags(s, tags)
  return s
}

// logScope labels an activity log: what it records, from which source.
export function logScope({ records, source, tags }) {
  const s = { kind: KIND_LOG, records: records || 'agent' }
  put(s, 'source', source)
  putTags(s, tags)
  return s
}

// dataScope labels a namespace for any data.
export function dataScope({ description, tags }) {
  const s = { kind: KIND_DATA }
  put(s, 'description', description)
  putTags(s, tags)
  return s
}

const BUILDERS = { [KIND_CHANNEL]: channelScope, [KIND_LOG]: logScope, [KIND_DATA]: dataScope }

// scopeFor builds the scope for a purpose from the create form.
export function scopeFor(purpose, form) {
  const build = BUILDERS[purpose] || dataScope
  return build(form || {})
}

// CHANNEL_MATCH: the pairs that make a namespace a channel, for a search in the
// directory. kindOf reads the same two.
export const CHANNEL_MATCH = { kind: 'conversation', mode: 'shared' }

// kindOf classifies a namespace by its scope, for the list's badge and
// filter: a shared conversation is a channel; a log, or parley's own
// per-session agent log (conversation + mode agent), is an activity log;
// everything else — no kind at all included — is data.
export function kindOf(scope) {
  const s = scope || {}
  if (s.kind === CHANNEL_MATCH.kind && s.mode === CHANNEL_MATCH.mode) return KIND_CHANNEL
  if (s.kind === 'conversation' && s.mode === 'agent') return KIND_LOG
  if (s.kind === KIND_LOG) return KIND_LOG
  return KIND_DATA
}

// ── everyone in the organization ────────────────────────────────────────

// ACCESS_CHOICES: what the create dialog may grant every current member.
// `grant` is the grants route's access word (write implies read). Manage
// waits on a server change: the route accepts only read, write or none
// today (cluster/pkg/api/identity.go, "access must be read, write, or none"); enabling
// it is deleting its `disabled` line.
export const ACCESS_CHOICES = [
  { value: 'none', label: 'Only me (and admins)', grant: '' },
  { value: 'read', label: 'Everyone can read', grant: 'read' },
  { value: 'write', label: 'Everyone can read and write', grant: 'write' },
  { value: 'manage', label: 'Everyone can manage', grant: 'manage', disabled: true, hint: 'coming: needs a server change' },
]

// everyoneGrants answers the grants to make for an access choice: one per
// current member except `self` (the owner needs none). An unknown or
// disabled choice grants nothing.
export function everyoneGrants(members, self, choice) {
  const c = ACCESS_CHOICES.find((x) => x.value === choice)
  if (!c || !c.grant || c.disabled) return []
  return (members || [])
    .filter((m) => m && m.username && m.username !== self)
    .map((m) => ({ username: m.username, access: c.grant }))
}

// ── converting a data namespace into a channel ───────────────────────────

// canConvert: only a data namespace with a display name becomes a channel
// (parley finds a channel by its display name).
export function canConvert(meta) {
  if (!meta || !meta.display_name) return false
  return kindOf(meta.scope) === KIND_DATA
}

// convertNeedsInsist: a namespace with rows (or rows not counted) needs
// the explicit insist step; an empty one converts with a plain confirm.
// Its rows stay and read mixed with parley's messages, so the person
// confirms that explicitly.
export function convertNeedsInsist(rows) {
  return !(Number.isInteger(rows) && rows === 0)
}

// convertConfirmed: the convert button is live — always for an empty
// namespace; for one with rows only once "I understand" is ticked AND the
// namespace's name is typed exactly.
export function convertConfirmed({ rows, understood, typed, name }) {
  if (!convertNeedsInsist(rows)) return true
  if (!understood) return false
  return (typed || '').trim() === name
}

// convertScope: the labels the PATCH merges — the channel's (parley's
// shape, named by the display name, keeping the description and tags)
// plus where it came from, when, and how many rows it held then.
export function convertScope(meta, rows, now = new Date()) {
  const s = meta.scope || {}
  const out = channelScope({ name: meta.display_name, description: s.description, tags: s.tags })
  out.converted_from = s.kind || KIND_DATA
  out.converted_at = now.toISOString()
  if (Number.isInteger(rows)) out.converted_rows = rows
  return out
}

// countRows reads the row count out of the query service's answer to
// `SELECT count(*) FROM rows`; null when it says nothing usable.
export function countRows(result) {
  const v = result && result.rows && result.rows[0] && result.rows[0][0]
  const n = Number(v)
  return v !== undefined && v !== null && Number.isInteger(n) ? n : null
}
