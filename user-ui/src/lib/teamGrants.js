// teamGrants.js: the words about a grant that comes from a team
// (RFC-0039 §6.3). This file decides nothing about access: the directory
// has the one rule set, and the lists of grants only carry its answer. It
// shapes the rows for the screens (effectiveGrants, in allowedKinds.js, is
// the shape) and says in plain words what a direct grant changes for a seat
// that is in a team with a grant on the same namespace.
import * as Kinds from './allowedKinds'

// sourceWords: where an effective grant comes from. "Direct", or the
// teams. A direct grant over a team grant says so.
export function sourceWords(g) {
  if (!g || Kinds.isDirect(g) || !g.teams?.length) {
    if (!g?.replaces?.length) return g?.replaces_team ? 'Direct, replaces a team' : 'Direct'
    return `Direct, replaces ${g.replaces.length === 1 ? 'team' : 'teams'} ${g.replaces.join(', ')}`
  }
  return `${g.teams.length === 1 ? 'Team' : 'Teams'} ${g.teams.join(', ')}`
}

// underTeam: a team also reaches this pair, so a direct grant replaces it
// (rule 8): only an administrator with "manage" changes or revokes it.
export const underTeam = (g) => !!g && (g.teams?.length > 0 || g.replaces?.length > 0 || g.replaces_team === true)

// mayChange, mayRevoke: what the buttons offer for a row of the effective
// list. `manage` = the seat is an administrator with "manage". The
// directory refuses everybody else on a pair that a team reaches (rule 8), so
// the buttons are not there. A team grant is revoked on the Teams page.
export const mayChange = (g, manage) => manage || !underTeam(g)
export const mayRevoke = (g, manage) => Kinds.isDirect(g) && mayChange(g, manage)

// LOCKED: the words that stand in place of the buttons.
export const LOCKED = 'An administrator changes this'

const teamWords = (names) => `${names.length === 1 ? 'the team' : 'the teams'} ${Kinds.join(names)}`

// directLoss: what a direct grant of `access` and `kinds` changes for a seat
// that a team gives access to. `item` is the seat's row of the access view
// of the namespace (GET /api/v1/tenant/access/namespace): its effective grant
// is what the seat has NOW, and its routes say if it has standing and which
// teams a direct grant would replace. The directory decides all of it; this
// only compares NOW with AFTER, where AFTER is the proposed grant plus the
// standing. A notice with a lead and a text, or null when no team reaches the
// seat or the directory gave no row (an older directory). `rules` are the
// limits of the namespace: a kind that they do not name has no effect, and
// with no limits kinds do not matter.
export function directLoss({ who, item, access, kinds, rules }) {
  const routes = item?.routes || []
  const names = [...new Set(routes.filter((r) => r.type === 'team').map((r) => r.team))].sort()
  if (!names.length) return null
  const active = (list) => (rules ? Kinds.activeKinds(rules, list) : [])
  const now = levelOf(item.effective?.access)
  const nowKinds = active(now === 'write' && Array.isArray(item.effective?.kinds) ? item.effective.kinds : [])
  const after = highest([access, ...routes.filter((r) => !r.replaced && KEPT.includes(r.type)).map(keptAccess)])
  const afterKinds = active(access === 'write' ? kinds : [])
  const lost = nowKinds.filter((k) => !afterKinds.includes(k))
  const gained = afterKinds.filter((k) => !nowKinds.includes(k))
  const changes = [
    ...accessChange(who, now, after),
    lost.length > 0 && `${who} can no longer ${Kinds.join(Kinds.phrases(lost))}.`,
    gained.length > 0 && `${who} can then ${Kinds.join(Kinds.phrases(gained))}.`,
  ].filter(Boolean)
  return {
    lead: `${who} is in ${teamWords(names)}, which ${names.length === 1 ? 'gives' : 'give'} access here.`,
    text: `A direct grant replaces what the team gives, all of it. ${changes.length ? changes.join(' ') : `Nothing changes for ${who} now.`}`,
  }
}

// KEPT: the routes that a direct grant never replaces (RFC-0039 §6.3 rules 1
// and 7): standing writes, and a sponsorship, which gives its own access.
const KEPT = ['owner', 'admin', 'operator_pin', 'sponsor']
const keptAccess = (r) => (r.type === 'sponsor' ? r.access : 'write')

// levelOf: read or write, or '' for no access (no grant, or a direct none).
const levelOf = (a) => (a === 'write' || a === 'read' ? a : '')
const RANK = { '': 0, read: 1, write: 2 }
const highest = (list) => list.map(levelOf).reduce((a, b) => (RANK[b] > RANK[a] ? b : a), '')

// accessChange: the sentence for a change of access, now → after.
function accessChange(who, now, after) {
  if (RANK[after] === RANK[now]) return []
  if (after === 'write') return [`${who} can then write.`]
  if (after === 'read' && now === '') return [`${who} can then read.`]
  if (after === 'read') return [`${who} can no longer write.`]
  return [`${who} can no longer read or write.`]
}

// ── what a team shows ────────────────────────────────────────────────────

const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`

// accessCounts: how many grants of the team are write, how many read.
export function accessCounts(team) {
  const grants = team?.grants || []
  return { write: grants.filter((g) => g.access === 'write').length, read: grants.filter((g) => g.access === 'read').length }
}

// names: the first three of a list, then "+n".
const names = (list) => (list.length > 3 ? `${list.slice(0, 3).join(', ')} +${list.length - 3}` : list.join(', '))

// teamLine: the line under a team in the list: its seats and its
// namespaces, by name. `seatName` and `nsName` give the words of one.
export function teamLine(team, seatName, nsName) {
  const seats = team?.seats || []
  const grants = team?.grants || []
  const part = (count, one, many, list) => (count ? `${plural(count, one, many)}: ${names(list)}` : `No ${many}`)
  return [part(seats.length, 'seat', 'seats', seats.map(seatName)), part(grants.length, 'namespace', 'namespaces', grants.map((g) => nsName(g.namespace)))].join(' · ')
}

// teamHeadline: the line under the name in the team's header.
export function teamHeadline(team, made) {
  const seats = (team?.seats || []).length
  const grants = (team?.grants || []).length
  return [plural(seats, 'seat', 'seats'), plural(grants, 'namespace', 'namespaces'), made && `made ${made}`].filter(Boolean).join(' · ')
}

// ── what a removal leaves ───────────────────────────────────────────────

// afterChange: what a seat has once `change` is made, from its row of the
// access view (the item of GET /api/v1/tenant/access/namespace, or of the
// seat view). change is { type: 'team', team } (the team grant goes),
// { type: 'revoke' } (the direct grant goes) or { type: 'none' } (a direct
// none takes its place). The rules are the directory's (RFC-0039 §6.3):
// a direct grant replaces every team grant, owner, administrator, sponsor and
// the open-to-the-organization routes stay. This only recomputes what the
// directory already listed, for the words of a confirmation. The directory
// still decides the real change.
export function afterChange(item, change) {
  let routes = (item?.routes || []).filter((r) => !(change.type === 'team' && r.type === 'team' && r.team === change.team) && !((change.type === 'revoke' || change.type === 'none') && r.type === 'direct'))
  if (change.type === 'none') routes = [...routes, { type: 'direct', access: 'none' }]
  const direct = routes.some((r) => r.type === 'direct')
  const counted = routes.filter((r) => (!direct || r.type !== 'team') && levelOf(r.access))
  const access = highest(counted.map((r) => r.access))
  const via = [...new Set(counted.filter((r) => levelOf(r.access) === access).map(routeWord))]
  return { access, via }
}

// routeWord: one route, as the end of "through …".
function routeWord(r) {
  const words = { team: `team ${r.team}`, direct: 'the direct grant', owner: 'ownership', admin: 'administrator rights', sponsor: 'sponsorship', operator_pin: 'open access to the organization', join: 'joining' }
  return words[r.type] || r.type
}

// resultWords: the sentence that says what `change` does to one seat. `item`
// is null when the access view had no row for the seat: then the sentence is
// empty, and the confirmation says only what the action itself does.
export function resultWords(who, item, change) {
  if (!item) return ''
  const before = levelOf(item.effective?.access)
  const { access, via } = afterChange(item, change)
  if (!access) return before ? `${who} loses access.` : `${who} has no access, and still has none.`
  const through = `through ${Kinds.join(via)}`
  if (!before) return `${who} gets ${access} access ${through} (more than now).`
  if (RANK[access] > RANK[before]) return `${who} then has ${access} access ${through} (more than now).`
  if (access === before) return `${who} keeps ${access} access ${through}.`
  return `${who} keeps only ${access} access ${through}, not ${before}.`
}

// LOCKED_OWNER: what an owner who is not an administrator can do on a row that
// a team reaches: remove the team grant on the owner's own namespace (the
// directory asks the owner for "own"), and no more.
export const lockedOwnerWords = (ns, count) => `${LOCKED}. You can remove the team ${count === 1 ? 'grant' : 'grants'} on ${ns}.`

// stateWords: what a seat has now, from its row of the access view (read
// again after a change). The line that stays on the page after a removal.
export function stateWords(who, item) {
  const { access, via } = afterChange(item, { type: 'keep' })
  if (!access) return `${who} has no access here now.`
  return `${who} has ${access} access here through ${Kinds.join(via)}.`
}
