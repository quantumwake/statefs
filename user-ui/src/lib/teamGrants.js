// teamGrants.js: the words about a grant that comes from a team
// (RFC-0039 §6.3). This file decides nothing about access: the directory
// has the one rule set, and the lists of grants only carry its answer. It
// shapes the rows for the screens (effectiveGrants, in allowedKinds.js, is
// the shape) and says in plain words what a direct grant changes for a seat
// that is in a team with a grant on the same namespace.
import * as Kinds from './allowedKinds'
import { sponsorsOwner } from './access'

// sourceParts: where an effective grant comes from, in parts, so a screen can
// make each team a link. { lead, tie, teams }: the lead ("Direct",
// "No-access grant", "Team", "Teams"), then the tie ("replaces team",
// "overrides team") and the team names. A direct none always leads with
// "No-access grant": it names the grant, not what the seat has in the end (an
// administrator or an owner keeps access through a none; see keptWords), and
// the none rows sort together.
//   Team reviewers                    Teams a, b
//   Direct                            Direct · replaces team reviewers
//   No-access grant                   No-access grant · overrides team reviewers
// An older directory says only that a team is replaced: the names are empty
// and the tie says "a team".
export function sourceParts(g) {
  if (g && !Kinds.isDirect(g) && g.teams?.length) return { lead: g.teams.length === 1 ? 'Team' : 'Teams', tie: '', teams: g.teams }
  const names = g?.replaces || []
  const none = g?.access === 'none'
  const verb = none ? 'overrides' : 'replaces'
  const lead = none ? NONE_GRANT : 'Direct'
  if (names.length) return { lead, tie: `${verb} ${names.length === 1 ? 'team' : 'teams'}`, teams: names }
  if (g?.replaces_team) return { lead, tie: `${verb} a team`, teams: [] }
  return { lead, tie: '', teams: [] }
}

export const NONE_GRANT = 'No-access grant'

// sourceWords: the same, as one line of text.
export function sourceWords(g) {
  const { lead, tie, teams } = sourceParts(g)
  if (!tie) return `${lead}${teams.length ? ` ${teams.join(', ')}` : ''}`
  return `${lead} \u00b7 ${tie}${teams.length ? ` ${teams.join(', ')}` : ''}`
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
    lostKinds: lost,
    lead: `${who} is in ${teamWords(names)}, which ${names.length === 1 ? 'gives' : 'give'} access here.`,
    text: `What you set for this member replaces what the team gives, all of it. ${changes.length ? changes.join(' ') : `Nothing changes for ${who} now.`}`,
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

// teamLine: the line under a team in the list: its members and its
// namespaces, by name. `seatName` and `nsName` give the words of one.
export function teamLine(team, seatName, nsName) {
  const seats = team?.seats || []
  const grants = team?.grants || []
  const part = (count, one, many, list) => (count ? `${plural(count, one, many)}: ${names(list)}` : `No ${many}`)
  return [part(seats.length, 'member', 'members', seats.map(seatName)), part(grants.length, 'namespace', 'namespaces', grants.map((g) => nsName(g.namespace)))].join(' · ')
}

// teamHeadline: the line under the name in the team's header.
export function teamHeadline(team, made) {
  const seats = (team?.seats || []).length
  const grants = (team?.grants || []).length
  return [plural(seats, 'member', 'members'), plural(grants, 'namespace', 'namespaces'), made && `made ${made}`].filter(Boolean).join(' · ')
}

// ── what a removal leaves ───────────────────────────────────────────────

// routesAfter: the routes of a seat once `change` is made (see afterChange).
function routesAfter(item, change) {
  const routes = (item?.routes || []).filter((r) => !(change.type === 'team' && r.type === 'team' && r.team === change.team) && !(['revoke', 'none', 'set'].includes(change.type) && r.type === 'direct'))
  if (change.type === 'none') return [...routes, { type: 'direct', access: 'none' }]
  if (change.type === 'set') return [...routes, { type: 'direct', access: change.access, kinds: change.kinds }]
  return routes
}

// kindsOf: the more types of posts that routes give: those of the direct grant
// when there is one, whole; else those of every team that gives write.
function kindsOf(routes) {
  const direct = routes.find((r) => r.type === 'direct')
  const from = direct ? [direct] : routes.filter((r) => r.type === 'team')
  return [...new Set(from.filter((r) => r.access === 'write').flatMap((r) => r.kinds || []))]
}

// kindsChange: { lost, gained }: the more types of posts that `change` takes from
// a seat and gives to it. `rules` are the limits of the namespace: null = no
// limits, so types do not matter. undefined = the limits are not known: then the
// list that the directory gave for now decides, and it can name one type too many
// (a type that everyone can post), so the words must say "can lose".
export function kindsChange(item, change, rules) {
  if (rules === null) return { lost: [], gained: [] }
  const now = item?.effective?.access === 'write' && Array.isArray(item.effective.kinds) ? item.effective.kinds : []
  const active = (list) => (rules ? Kinds.activeKinds(rules, list) : list.filter((k) => now.includes(k)))
  const before = active(rules ? (now.length ? now : kindsOf(item?.routes || [])) : kindsOf(item?.routes || []))
  const after = active(kindsOf(routesAfter(item, change)))
  return { lost: before.filter((k) => !after.includes(k)), gained: after.filter((k) => !before.includes(k)) }
}

// kindsWords: the same as sentences: "carol can no longer approve requests."
export function kindsWords(who, { lost, gained }) {
  return [
    lost.length > 0 && `${who} can no longer ${Kinds.join(Kinds.phrases(lost))}.`,
    gained.length > 0 && `${who} can then ${Kinds.join(Kinds.phrases(gained))}.`,
  ].filter(Boolean).join(' ')
}

// rowNow: a row of the list of grants, as the access view says it at this
// moment: another person can change it after the page was read. null = no grant
// is left, direct or from a team. An older directory gives no routes: the row
// is then all that is known.
export function rowNow(x, item) {
  if (!item) return null
  if (!item.routes) return x
  const direct = item.routes.find((r) => r.type === 'direct')
  const from = item.routes.filter((r) => r.type === 'team')
  const teams = [...new Set(from.map((r) => r.team))].sort()
  if (direct) return { ...x, source: Kinds.DIRECT, access: direct.access, kinds: direct.kinds || [], teams: [], replaces: teams, replaces_team: teams.length > 0 }
  if (!teams.length) return null
  return { ...x, source: teams.join(', '), access: highest(from.map((r) => r.access)) || 'none', kinds: kindsOf(from), teams, replaces: [], replaces_team: false }
}

// sameGrant: the two rows say the same grant.
export const sameGrant = (a, b) => a.access === b.access && Kinds.isDirect(a) === Kinds.isDirect(b) && teamNames(a) === teamNames(b)
const teamNames = (x) => [...((Kinds.isDirect(x) ? x.replaces : x.teams) || [])].sort().join('\n')

// afterChange: what a seat has once `change` is made, from its row of the
// access view (the item of GET /api/v1/tenant/access/namespace, or of the
// seat view). change is { type: 'team', team } (the team grant goes),
// { type: 'revoke' } (the direct grant goes), { type: 'none' } (a direct
// none takes its place) or { type: 'set', access, kinds } (a direct grant of
// that access). The rules are the directory's (RFC-0039 §6.3):
// a direct grant replaces every team grant, owner, administrator, sponsor and
// the open-to-the-organization routes stay. This only recomputes what the
// directory already listed, for the words of a confirmation. The directory
// still decides the real change.
export function afterChange(item, change) {
  const routes = routesAfter(item, change)
  const direct = routes.some((r) => r.type === 'direct')
  const counted = routes.filter((r) => (!direct || r.type !== 'team') && levelOf(r.access))
  const access = highest(counted.map((r) => r.access))
  const via = [...new Set(counted.filter((r) => levelOf(r.access) === access).map(routeWord))]
  return { access, via }
}

// OWN: the member's own grant, in a sentence. The words "direct grant" are for
// the code and the directory, not for the person.
export const OWN = 'what is set for this member'

// routeWord: one route, as the end of "through …".
function routeWord(r) {
  const words = { team: `team ${r.team}`, direct: OWN, owner: 'ownership', admin: 'administrator rights', sponsor: 'sponsorship', operator_pin: 'open access to the organization', join: 'joining' }
  return words[r.type] || r.type
}

// KINDS_NOTE: with no limits given, these words compare the level of access only. A write can
// carry more types of posts (kinds), and a team write can carry others than a
// direct write does; the words do not compare them.
const KINDS_NOTE = 'kinds of posts not compared'

// resultWords: the sentence that says what `change` does to one seat. `item`
// is null when there is no row for the seat: then the sentence is empty, and
// the confirmation says only what the action itself does. When the seat has a
// write route with kinds, the sentence says that kinds are not compared, unless
// the caller gives the limits of the namespace (`rules`): then it names them.
export function resultWords(who, item, change, rules) {
  const words = resultSentence(who, item, change, rules)
  const sponsor = (item?.routes || []).some((r) => r.atLeast)
  return sponsor && words ? `${words} A sponsor may have more access than the console can see.` : words
}

function resultSentence(who, item, change, rules) {
  if (!item) return ''
  const before = levelOf(item.effective?.access)
  const { access, via } = afterChange(item, change)
  if (!access) return before ? `${who} loses access.` : `${who} has no access, and still has none.`
  const through = `through ${Kinds.join(via)}`
  const known = rules !== undefined
  const kinds = known ? kindsWords(who, kindsChange(item, change, rules)).replace(/^(?=.)/, ' ') : ''
  const note = !known && (item.routes || []).some((r) => r.access === 'write' && r.kinds?.length > 0)
  const tag = (words) => (note ? `${words.slice(0, -1)}, ${KINDS_NOTE})` : words)
  if (!before) return `${who} gets ${access} access ${through} ${tag('(more than now)')}.${kinds}`
  if (RANK[access] > RANK[before]) return `${who} then has ${access} access ${through} ${tag('(more than now)')}.${kinds}`
  if (access === before) return `${who} keeps ${access} access ${through}${note ? ` (${KINDS_NOTE})` : ''}.${kinds}`
  return `${who} keeps only ${access} access ${through}, not ${before}${note ? ` (${KINDS_NOTE})` : ''}.${kinds}`
}

// noneItem: the access-view row of a seat with a direct none, built from the
// grants list. The directory's access views do not list a seat that reaches
// nothing (cluster/pkg/postgres/access.go:147-175), so the row of such a seat
// is read from GET /api/v1/tenant/grants: `rows` are the raw rows of ONE seat
// on ONE namespace (the direct none, and the team rows). `kept` are the routes
// that a none never replaces and that the grants list does not carry (see
// keptRoutes). Without them the item says what the grants list says, and
// no more.
export function noneItem(rows, kept = []) {
  const teams = rows.filter((g) => !Kinds.isDirect(g) && levelOf(g.access))
  const routes = [
    { type: 'direct', access: 'none', replaced: false },
    ...teams.map((g) => ({ type: 'team', team: g.source, access: g.access, ...(g.access === 'write' && g.kinds?.length ? { kinds: g.kinds } : {}), replaced: true })),
    ...kept,
  ]
  return { effective: { access: highest(kept.map((r) => r.access)) || 'none' }, routes }
}

// recordRead: the record of the namespace is known. One that failed to load is
// only { namespace }: it says nothing about the owner or the limits.
export const recordRead = (meta) => !!(meta?.pinned_at || meta?.owner_membership_id || meta?.created_by_membership_id || meta?.display_name || meta?.allowed_kinds)

// limitsOf: the limits of a namespace from its record: null = no limits,
// undefined = the record is not read, so nothing can be said about them.
export const limitsOf = (meta) => (recordRead(meta) ? Kinds.rulesOf(meta) : undefined)

// keptRoutes: the routes that a direct none never replaces, as far as the
// members and the record of the namespace show them: the administrator, the
// owner, a namespace open to all, the sponsor of the owner. A sponsor reads
// for sure and may write (the invitation decides, the console cannot see it),
// so its route says read and `atLeast`. null: the member or the record is not
// known, so no route can be named, except an administrator's: that one needs
// no record.
export function keptRoutes(member, meta, members) {
  if (!member) return null
  if (!recordRead(meta)) {
    return member.is_admin ? [{ type: 'admin', access: 'write', replaced: false }] : null
  }
  const routes = []
  if (member.is_admin) routes.push({ type: 'admin', access: 'write', replaced: false })
  if (member.id && meta.owner_membership_id === member.id) routes.push({ type: 'owner', access: 'write', replaced: false })
  if (!meta.owner_membership_id && !meta.created_by_membership_id) routes.push({ type: 'operator_pin', access: 'write', replaced: false })
  if (sponsorsOwner(member, meta, members)) routes.push({ type: 'sponsor', access: 'read', atLeast: true, replaced: false })
  return routes
}

// keptWords: what a seat with a direct none still has, from keptRoutes, in a
// few words: the strongest route first ("still writes as administrator"). ''
// when no route is kept, or when the routes are not known (null).
const KEPT_WORDS = {
  admin: 'still writes as administrator',
  owner: 'still writes as owner',
  operator_pin: 'still writes: the namespace is open to its organization',
  // A sponsor reads for sure, and with sponsor_access own (the default) acts as the owner.
  sponsor: 'still at least reads as sponsor of the owner',
}
export function keptWords(routes) {
  if (!routes?.length) return ''
  const first = [...routes].sort((a, b) => (b.access === 'write') - (a.access === 'write'))[0]
  return KEPT_WORDS[first.type] || `still has ${first.access} access`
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
