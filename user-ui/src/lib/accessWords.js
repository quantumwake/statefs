// accessWords.js: the plain words for one member in one namespace, on the rows
// of the Members, Namespaces and Grants pages and in the window that changes
// the access (org/pages/changeAccess.jsx):
//
//   can write · through the team “reviewers”
//   can write · set for this agent, instead of the team “reviewers”
//   no access · set for this agent
//
// This file decides nothing: the directory has the rules (RFC-0039 §6.3), and
// lib/teamGrants.js shapes its answer. This only says it.
import * as Kinds from './allowedKinds'
import { afterChange, keptWords } from './teamGrants'

const CAN = { write: 'can write', read: 'can read', none: 'no access' }
const RANK = { none: 0, read: 1, write: 2 }
const NOUN = { person: 'person', agent: 'agent', service: 'service' }

// nounOf: what a member is, in one word.
export const nounOf = (member) => NOUN[member?.kind] || 'member'
export const possessive = (member) => (member?.kind === 'person' ? 'Their own' : 'Its own')
export const sharedWithWords = (member) => (member?.kind === 'person' ? 'Shared with them' : 'Shared with it')
const loses = (member) => (member?.kind === 'person' ? 'They lose' : 'It loses')

// teamsWords: the team “a”, or the teams “a” and “b”. An older directory says
// only that a team is there, with no name.
export const teamsWords = (names) => (names.length ? `the ${names.length === 1 ? 'team' : 'teams'} ${Kinds.join(names.map((t) => `“${t}”`))}` : 'a team')

// rowWords: { access, reason, team }. `team` is true when the reason names what
// a team gives, so the screen makes it a link to the explanation. `kept` are the
// routes that a grant never replaces (keptRoutes): when they give more than the
// grant does, the row says what the member has, not what the grant says.
export function rowWords(x, member, kept) {
  if (!Kinds.isDirect(x)) return { access: CAN[x.access] || CAN.none, reason: `through ${teamsWords(x.teams || [])}`, team: true }
  const more = (kept || []).some((r) => RANK[r.access] > (RANK[x.access] || 0))
  const over = x.replaces?.length || x.replaces_team ? `, instead of ${teamsWords(x.replaces || [])}` : ''
  const set = `set for this ${nounOf(member)}${over}`
  if (more) return { access: keptWords(kept), reason: `“${CAN[x.access] || CAN.none}” is ${set}`, team: false }
  return { access: CAN[x.access] || CAN.none, reason: set, team: false }
}

// brief: a long name, short enough for a title or a sentence on a phone. The
// window shows the full name one time.
const BRIEF = 40
export const brief = (name) => (name.length > BRIEF ? `${name.slice(0, 24)}…${name.slice(-12)}` : name)

// nowSentence: the same as a sentence: "coder can write, through the team …".
export function nowSentence(who, words) {
  return `${who} ${words.access === CAN.none ? 'has no access' : words.access}, ${words.reason}.`
}

// ── what a choice gives ──────────────────────────────────────────────────

// choiceItem: the routes of the member once `choice` is saved. `item` is its
// row of the access view, `under` = a team reaches the pair.
//   team, clear   the member's own grant goes
//   none          under a team a grant of none takes its place; with no team
//                 the grant goes, which gives the same
//   read, write   the member's own grant says this
function choiceItem(item, choice, under) {
  const routes = (item?.routes || []).filter((r) => r.type !== 'direct')
  if (choice === 'team' || choice === 'clear' || (choice === 'none' && !under)) return { routes }
  return { routes: [...routes, { type: 'direct', access: choice }] }
}

// afterSentence: what the member can do after the save. '' when the directory
// gave no row to say it from.
export function afterSentence({ who, ns, item, choice, under }) {
  if (!item) return ''
  const { access, via } = afterChange(choiceItem(item, choice, under), { type: 'keep' })
  if (!access) return `${who} cannot open ${ns}.`
  const teams = via.filter((v) => v.startsWith('team ')).map((v) => v.slice(5))
  const ways = [teams.length > 0 && teamsWords(teams), ...via.filter((v) => !v.startsWith('team '))].filter(Boolean)
  const through = via.includes('the direct grant') ? '' : `, through ${Kinds.join(ways)}`
  const unsure = (item.routes || []).some((r) => r.atLeast) ? ' A sponsor may have more access than the console can see.' : ''
  return `${who} can ${access === 'write' ? 'read and write' : 'read, but not write to,'} ${ns}${through}.${unsure}`
}

// MANY: more members than this are a number, not a list of names.
const MANY = 2

// othersSentence: the members of the team that this save does not change.
export function othersSentence(names) {
  if (!names.length) return ''
  if (names.length > MANY) return `The other ${names.length.toLocaleString()} members keep their access.`
  return `${Kinds.join(names)} ${names.length === 1 ? 'keeps' : 'keep'} the same access.`
}

const reads = (a) => a === 'read' || a === 'write'
const through = (it, team) => (it.routes || []).some((r) => r.type === 'team' && r.team === team)
const count = (n, one, many) => `${n.toLocaleString()} ${n === 1 ? one : many}`
const named = (list) => (list.length && list.length <= MANY ? `: ${list.join(', ')}` : '')

// leaveWords: what the member loses when it leaves the team, from its rows of
// the seat view (`items`; null while it is read or when it could not be read).
export function leaveWords({ who, member, team, items }) {
  const only = `Changes only ${who}.`
  if (!items) return `${only} ${loses(member)} what only this team gives.`
  const rows = items.filter((it) => through(it, team)).map((it) => ({ it, now: it.effective?.access, after: afterChange(it, { type: 'team', team }).access }))
  const gone = rows.filter((r) => reads(r.now) && !r.after).map((r) => r.it.display_name || r.it.namespace)
  const less = rows.filter((r) => r.now === 'write' && r.after === 'read').length
  const parts = [
    gone.length > 0 && `${loses(member)} ${count(gone.length, 'namespace', 'namespaces')}${named(gone)}.`,
    less > 0 && `${loses(member)} the right to write in ${count(less, 'namespace', 'namespaces')}.`,
  ].filter(Boolean)
  return [only, ...(parts.length ? parts : ['No access is lost: another grant gives the same.'])].join(' ')
}

// stopWords: who loses the namespace when it is not shared with the team any
// more, from the rows of the namespace view.
export function stopWords({ team, items, nameOf }) {
  const all = 'Changes everyone in the team.'
  if (!items) return all
  const gone = items.filter((it) => through(it, team) && reads(it.effective?.access) && !afterChange(it, { type: 'team', team }).access).map((it) => nameOf(it.username))
  if (!gone.length) return `${all} No member loses it: other grants give the same.`
  return `${all} ${count(gone.length, 'member loses', 'members lose')} it${named(gone)}.`
}

// ── signed in ────────────────────────────────────────────────────────────

// The directory counts the tokens that did not expire yet. A token lives 15
// minutes, and each new sign-in with the same key adds one, so the number says
// nothing to a person: one agent can have 17. What it does say is that the
// member signed in during the last 15 minutes.
export const signedInWords = (tokens) => (tokens > 0 ? 'Signed in during the last 15 minutes' : 'No sign-in during the last 15 minutes')
export const signedInCount = (counts) => Object.values(counts || {}).filter((n) => n > 0).length
