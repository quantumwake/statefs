// shared.js — small pure helpers the namespaces tab's files all need:
// label<->scope conversion, refusal-code prose, relative time, and the
// backend's own batch cap (RFC-0023 §6.3) mirrored here so the UI can warn
// before a call ever goes out. Nothing here touches state or the network.

// MAX_MOVE_BATCH mirrors postgres.MaxMoveBatch (cluster/pkg/postgres/namespacemove.go:127),
// which the API layer refuses with a 400 before a row is ever locked
// (cluster/pkg/api/namespacemove.go:102). The UI refuses FIRST, with the
// one instruction the operator can act on (narrow the filter and move in
// successive batches), so the cap is never met as a bare server error in
// the middle of a migration.
export const MAX_MOVE_BATCH = 5000

// NAMESPACE_PAGE_CAP mirrors postgres.namespaceListPageCap
// (cluster/pkg/postgres/scopes.go:377): the operator listing clamps any
// larger ?limit= to this, so paging every match uses exactly this size.
export const NAMESPACE_PAGE_CAP = 500

// MAX_NOTE_LEN mirrors api.maxMoveNoteLen (cluster/pkg/api/namespacemove.go:32) —
// a longer note is a 400 from the move route, so the field clamps instead.
export const MAX_NOTE_LEN = 200

// CONSOLE_ERROR_TEXT — the stable `code` values the console's own gate and
// its nginx answer with (cluster/pkg/api/server.go:977 authorizeConsole;
// ui/nginx.conf.template's CSRF guard), in the plain words an operator can
// act on. Keyed by code, never string-matched on the message.
export const CONSOLE_ERROR_TEXT = {
  console_credential_unset:
    'Namespace move is not enabled on this directory — no console credential is configured. Browsing still works; only moving is unavailable.',
  console_only:
    'Refused: these routes answer to the operator console credential alone. This request reached the directory with some other credential.',
  cross_site:
    'Refused as a cross-site request. Reload this console from its own address and try again.',
}

// OUTCOME_UNKNOWN is what the operator must be told when a REAL run's
// answer never arrived — a 504 from the console's nginx (its
// proxy_read_timeout is 180s and a long batch can exceed it) or a dropped
// connection. The move is ONE transaction the server is still running or
// has already committed: the request going away never rolls it back, so
// "it failed" would be a lie. Checking the history is the only honest
// next step, and a blind retry on top of a committed batch is exactly
// what this sentence exists to prevent.
export const OUTCOME_UNKNOWN =
  'The answer never arrived, but the move may still have committed on the server — the request going away does not roll the transaction back. Check move history for this batch BEFORE retrying.'

export const PAGE_SIZE_OPTIONS = [25, 50, 100, 250]

// labelsToScope turns the chip editor's [{key,value}] pairs into the JSON
// containment blob ?scope= expects — {"kind":"session","agent":"…"}.
export function labelsToScope(pairs) {
  const scope = {}
  for (const { key, value } of pairs) {
    if (!key.trim()) continue
    scope[key.trim()] = value
  }
  return scope
}

// scopeChips renders a namespace's scope blob as [{key, value}] for the
// table's labels cell — every key, not just the ones a filter searched by.
export function scopeChips(scope) {
  if (!scope || typeof scope !== 'object') return []
  return Object.entries(scope).map(([key, value]) => ({ key, value: typeof value === 'string' ? value : JSON.stringify(value) }))
}

// fmtRelative: compact "how long ago", the same shape GroupsPanel's age()
// uses for heartbeats, so a "last append" column reads the same way a
// heartbeat column already does elsewhere in this console.
export function fmtRelative(iso) {
  if (!iso) return '—'
  const s = Math.max(0, (Date.now() - new Date(iso).getTime()) / 1000)
  if (s < 60) return `${s.toFixed(0)}s ago`
  if (s < 3600) return `${Math.floor(s / 60)}m ago`
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`
  return `${Math.floor(s / 86400)}d ago`
}

// fmtAbsolute is what every relative time carries in its `title`: "3d ago"
// is the right thing to read at a glance and the wrong thing to reason
// about, and an operator deciding whether a namespace is live wants the
// instant itself without leaving the table.
export function fmtAbsolute(iso) {
  if (!iso) return 'never'
  return new Date(iso).toLocaleString()
}

// MOVE_REFUSAL_TEXT — RFC-0023 §6.3's stable refusal vocabulary
// (postgres.MoveRefusal*), in plain English for the dry-run table
// instead of a bare code.
export const MOVE_REFUSAL_TEXT = {
  not_in_from_tenant: 'No longer in the source tenancy — likely moved or reclaimed since this list was loaded.',
  not_found: 'This namespace id was not found — it may already be deleted.',
  no_owner: 'This namespace has an owner with no mapping, and no default owner was set.',
  owner_not_seated: 'The mapped new owner is not a live seat in the target tenancy.',
  name_collision: "This namespace's display name already exists in the target tenancy.",
  target_is_cluster_tenant: 'The source or target tenancy is the reserved _cluster tenant, which never holds namespace data.',
  same_tenant: 'Source and target tenancy are the same — there is nothing to move.',
  namespace_deleted: 'This namespace is in the trash. Restore it first, then move it.',
}

// REVERSAL_REFUSAL_TEXT — RFC-0023 §6.3's reversal refusal vocabulary.
export const REVERSAL_REFUSAL_TEXT = {
  old_owner_gone: "The original owner's seat no longer exists, so ownership cannot be restored.",
  moved_again: 'This namespace has moved again since — reversing would overwrite a later move.',
  name_collision: 'A namespace with this display name now exists back in the source tenancy.',
  already_reversed: 'This batch has already been reversed.',
  namespace_deleted: 'This namespace is in the trash. Restore it first, then reverse the move.',
}

// canReadAfter answers, for ONE plan item, who can read the namespace once
// this move runs: the new owner (if any) plus every grant NOT dropped,
// resolved to its `mapped_to` seat. This is the plan's OWN outcome read
// back, never a second guess at it — every field here is one the planner
// already decided (postgres.planGrantsForMove).
//
// Two source grants may resolve to the SAME target seat: the identity map
// may name both, or two source usernames may be one identity's two seats.
// The server writes them as ONE row and the HIGHER access wins
// (upsertGrantKeepingHigherAccess, cluster/pkg/postgres/namespacemove.go:761),
// so merging them that way here is the server's rule, not a display
// convenience — keeping the first of the two would print `read` on a seat
// the move is about to give `write`.
//
// A grantee who is also the new owner appears once, as owner. The server
// KEEPS that redundant grant row on purpose (namespacemove.go:509), but an
// owner reaches its own namespace without one, so listing the name twice
// would only read as two different people.
//
// A refused row changes nothing, so it has no "after" — callers check
// `item.refusal` first.
export function canReadAfter(item) {
  const owner = item.new_owner?.username || null
  const byUsername = new Map()
  for (const g of item.grants || []) {
    if (g.dropped) continue
    const username = g.mapped_to?.username
    if (!username || username === owner) continue
    const higher = byUsername.get(username) === 'write' || g.access === 'write' ? 'write' : g.access
    byUsername.set(username, higher)
  }
  return { owner, grantees: [...byUsername].map(([username, access]) => ({ username, access })) }
}

// summarizeAccess turns a dry run's plan into the two facts the "who ends
// up with access" block leads with. Both are computed over MOVABLE items
// only (`!refusal`) — a refused namespace stays exactly where it is, so it
// changes access for no one and must not count on either side of the
// before/after comparison, or someone whose only namespace was refused
// would read as having lost something when nothing about them changed.
//
// `losesAccess` is deliberately narrow, and the prose that renders it must
// stay as narrow: it names identities that hold NEITHER ownership NOR a
// grant on any namespace IN THIS BATCH afterwards. It says nothing about
// what they hold elsewhere, and nothing about an admin seat in the target
// tenancy, which reaches every namespace in that tenancy whether or not a
// grant exists (cluster/pkg/api/namespaces.go:820).
//
// Usernames are compared across the two tenancies because an identity IS
// its username here — `statefs_identity.username` is global and a seat is
// the (identity, tenant) pair (liveMembershipInTenant, namespacemove.go:472).
//
// orphanedCount is the one figure counted over EVERY item, refused or not:
// it is a fact about today (an owner seat already removed), true whether or
// not this particular plan can place the namespace.
export function summarizeAccess(items) {
  const movable = items.filter((i) => !i.refusal)

  const counts = new Map() // username -> {owns, write, read}
  const bump = (username, field) => {
    if (!username) return
    const row = counts.get(username) || { owns: 0, write: 0, read: 0 }
    row[field]++
    counts.set(username, row)
  }

  const before = new Set()
  const after = new Set()

  for (const item of movable) {
    if (item.old_owner?.username) before.add(item.old_owner.username)
    for (const g of item.grants || []) if (g.username) before.add(g.username)

    const { owner, grantees } = canReadAfter(item)
    if (owner) { bump(owner, 'owns'); after.add(owner) }
    for (const g of grantees) { bump(g.username, g.access === 'write' ? 'write' : 'read'); after.add(g.username) }
  }

  const identities = [...counts.entries()]
    .map(([username, c]) => ({ username, ...c }))
    .sort((a, b) => a.username.localeCompare(b.username))

  const losesAccess = [...before].filter((u) => !after.has(u)).sort()

  const orphanedCount = items.reduce((n, i) => n + (i.old_owner && !i.old_owner.username ? 1 : 0), 0)

  return { identities, losesAccess, orphanedCount }
}

// joinCapped renders a name list compactly: every name up to `max`, then
// how many more rather than letting a long migration's identity list run
// off the block the operator is meant to actually read before confirming.
export function joinCapped(list, max = 8) {
  if (list.length <= max) return list.join(', ')
  return `${list.slice(0, max).join(', ')}, and ${list.length - max} more`
}

// csvToOwnerPairs parses pasted or uploaded "old,new" lines into
// [{oldUsername, newUsername}], skipping blanks and a possible header row.
export function csvToOwnerPairs(text) {
  return text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
    .map((line) => line.split(',').map((s) => s.trim()))
    .filter(([a, b]) => a && b && a.toLowerCase() !== 'old' && b.toLowerCase() !== 'new')
    .map(([oldUsername, newUsername]) => ({ oldUsername, newUsername }))
}
