// pluginPeople.js — the people of a plugin, with no screen in it: a person
// connects their account in the plugin's tool (a Slack user) to their
// statefs member, and an admin says, on each link, who may do what there
// (the link's permissions, e.g. "Talk": address an agent).
//
// The description names the calls (docs/user-console-plugins.md,
// "People and permissions", description version 3):
//
//   people.connect.lookup / confirm   any person of the organization
//   people.list / remove / search     admin
//   link_permissions.get / set / search   admin, on one link ({conversation})
//
// The connect link is <home>/plugins/<name>/connect#code=<code>&org=<slug>.
// The code is in the fragment, so no server log has it; home takes it out
// of the address at once, holds it in this tab across the sign-in, and
// sends it only in the body of the two connect calls, never in a path.
// `org` only helps home choose the organization to enter before lookup;
// it is never shown and never trusted (the plugin checks the token's
// organization, and home shows the organization lookup answers). Sign-out
// drops the held code (api.js).
//
// Trust: the plugin decides who a person is from their own token (the
// directory accepts it or not); home sends no member name. home shows
// only what the plugin answered, and calls confirm only on the person's
// click.
//
// Everything here is pure or takes its calls as arguments (`deps`), so the
// tests drive it with fakes and never touch the network.
import { actionPath, errorWords, StepError } from './plugins'

const str = (v) => (typeof v === 'string' ? v : '')
const list = (v) => (Array.isArray(v) ? v : [])
const obj = (v) => (v && typeof v === 'object' && !Array.isArray(v) ? v : {})
const orNull = (v) => (str(v) ? v : null)

// A user id of the plugin's tool (Slack: U… or W…). Anything else is
// dropped, so a value from an answer never becomes a path or a key.
const USER_ID = /^[A-Z0-9][A-Z0-9_-]{1,63}$/
export const isUserId = (v) => USER_ID.test(str(v))

// ── the connect link ─────────────────────────────────────────────────────

const CONNECT_KEY = 'statefs.console.plugin-connect'
// The plugin's code lives 10 minutes; held here no longer.
export const CONNECT_MS = 10 * 60 * 1000
const CODE = /^[A-Za-z0-9_-]{16,256}$/
const PLUGIN = /^[a-z0-9][a-z0-9-]{0,63}$/
const ORG = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/
const orgOf = (v) => (ORG.test(str(v)) ? v : '')

// connectLink reads {code, org} from the fragment of a connect link
// ("#code=<code>&org=<slug>"); code is '' when there is none or it is not
// a code, org '' when absent or not a slug.
export function connectLink(hash) {
  const h = str(hash).replace(/^#/, '')
  if (!h) return { code: '', org: '' }
  const q = new URLSearchParams(h)
  const code = q.get('code') || ''
  return { code: CODE.test(code) ? code : '', org: orgOf(q.get('org')) }
}

// holdConnect keeps the link for this tab. `tried` is the organization
// home already entered once for it, so a plugin cannot loop the page.
export function holdConnect({ plugin, code, org = '', tried = '' }) {
  if (!PLUGIN.test(str(plugin)) || !CODE.test(str(code))) return
  try { sessionStorage.setItem(CONNECT_KEY, JSON.stringify({ plugin, code, org: orgOf(org), tried: orgOf(tried), at: Date.now() })) } catch { /* private window: the link is opened again */ }
}

// heldConnect answers {plugin, code, org, tried} while it is fresh, else
// null (and drops a stale one).
export function heldConnect(now = Date.now()) {
  let v = null
  try { v = JSON.parse(sessionStorage.getItem(CONNECT_KEY) || 'null') } catch { v = null }
  if (!v) return null
  if (!(now - v.at < CONNECT_MS) || !PLUGIN.test(str(v.plugin)) || !CODE.test(str(v.code))) { clearConnect(); return null }
  return { plugin: v.plugin, code: v.code, org: orgOf(v.org), tried: orgOf(v.tried) }
}

// markTried records (or, with '', forgets) the organization entered for
// the held link, and keeps its time.
export function markTried(org) {
  try {
    const v = JSON.parse(sessionStorage.getItem(CONNECT_KEY) || 'null')
    if (v) sessionStorage.setItem(CONNECT_KEY, JSON.stringify({ ...v, tried: orgOf(org) }))
  } catch { /* nothing held */ }
}

export function clearConnect() {
  try { sessionStorage.removeItem(CONNECT_KEY) } catch { /* nothing held */ }
}

// connectPath: where home shows the connect card for a plugin.
export const connectPath = (plugin) => `/plugins/${encodeURIComponent(plugin)}/connect`

// ── calls ────────────────────────────────────────────────────────────────

function need(act, what) {
  if (!act) throw new StepError('This plugin does not offer that.', 'not_offered', what)
  return act
}

const call = (deps, base, act, vars, body) => deps.api.plugin.call(base, act.method, actionPath(act, vars), body)

// The card a person confirms: only what the plugin answered.
function card(a) {
  const o = obj(a)
  return {
    slack_user: isUserId(o.slack_user) ? o.slack_user : '',
    name: str(o.name),
    team: str(o.team),
    team_name: str(o.team_name),
    organization: str(o.organization),
    member: str(o.member),
    expires_at: str(o.expires_at),
  }
}

// lookupConnect: who the code is for. Throws when the answer does not
// name a user, an organization and a member.
export async function lookupConnect(desc, base, code, deps) {
  const act = need(desc?.people?.connect?.lookup, 'lookup')
  const c = card(await call(deps, base, act, {}, { code }))
  if (!c.slack_user || !c.organization || !c.member) throw new StepError('The plugin did not say who this link is for.', 'bad_answer', 'lookup')
  return c
}

// confirmConnect: the person's click. The code goes in the body; the
// person's own token says who they are.
export async function confirmConnect(desc, base, code, deps) {
  const act = need(desc?.people?.connect?.confirm, 'confirm')
  const a = obj(await call(deps, base, act, {}, { code }))
  return { slack_user: isUserId(a.slack_user) ? a.slack_user : '', member: str(a.member) }
}

// A person as the screen reads them.
function person(x) {
  const o = obj(x)
  if (!isUserId(o.slack_user)) return null
  return { slack_user: o.slack_user, name: str(o.name) || str(o.real_name) || o.slack_user, real_name: str(o.real_name), member: orNull(o.member), connected_at: str(o.connected_at) }
}

const people = (a) => list(Array.isArray(a) ? a : obj(a).people || obj(a).users).map(person).filter(Boolean)

export async function listPeople(desc, base, deps) {
  return people(await call(deps, base, need(desc?.people?.list, 'list'), {}))
}

export async function removePerson(desc, base, slackUser, deps) {
  if (!isUserId(slackUser)) throw new StepError('That is not a user of the plugin.', 'bad_user', 'remove')
  return call(deps, base, need(desc?.people?.remove, 'remove'), { slack_user: slackUser })
}

// canSearch: this plugin can look for the people of a link.
export const canSearch = (desc) => !!(desc?.permissions?.search || desc?.people?.search)

// searchUsers: {people, more}: at most 20 people of the link's channel whose
// name has q. `more` = the plugin still reads the names of a large channel,
// so there can be more people than it answered. A plugin that cannot search
// one channel answers from all of them. An empty q asks nothing.
export async function searchUsers(desc, base, conversation, q, deps) {
  // A slash or a backslash would be refused as an address (safePath), and
  // no name needs one.
  const t = str(q).replace(/[/\\]+/g, ' ').trim()
  if (!t) return { people: [], more: false }
  const act = need(desc?.permissions?.search || desc?.people?.search, 'search')
  const a = await call(deps, base, act, { conversation, q: t.slice(0, 64) })
  return { people: people(a).slice(0, 20), more: obj(a).loading === true }
}

// ── the permissions of a link ────────────────────────────────────────────

export const MODES = ['nobody', 'all', 'selected']

// A selected user: `member` is who the selection is for, `connected` who
// the user is connected to now (null when none).
function selected(x) {
  const o = obj(x)
  if (!isUserId(o.slack_user)) return null
  return { slack_user: o.slack_user, name: str(o.name) || o.slack_user, member: orNull(o.member), connected: orNull(o.connected) }
}

// userStatus: what the screen says of one selected user.
//   active    the selection is for the member the user is connected to
//   waiting   chosen before the user connected ("waiting: not connected")
//   stopped   the user is connected to another member now ("select again")
export function userStatus(u) {
  if (!u.member) return u.connected ? 'stopped' : 'waiting'
  return u.connected === u.member ? 'active' : 'stopped'
}

function permission(x) {
  const o = obj(x)
  const mode = MODES.includes(o.mode) ? o.mode : 'nobody'
  return { mode, users: mode === 'selected' ? list(o.users).map(selected).filter(Boolean) : [], changed_by: str(o.changed_by), changed_at: str(o.changed_at) }
}

// readPermissions answers {<item name>: {mode, users, changed_by,
// changed_at}} for each item the description lists; an item the plugin
// did not answer is "nobody".
export async function readPermissions(desc, base, conversation, deps) {
  const p = need(desc?.permissions, 'permissions')
  const a = obj(await call(deps, base, p.get, { conversation }))
  return Object.fromEntries(p.items.map((i) => [i.name, permission(Object.hasOwn(a, i.name) ? a[i.name] : null)]))
}

// selectionOf: a person from the search as a selected user. Chosen before
// they connect: member null. Connected: the selection is for that member.
export const selectionOf = (p) => ({ slack_user: p.slack_user, name: p.name, member: p.member, connected: p.member })

// ── the grid: a row for each person, a column for each permission ────────

// gridRows: each person that any permission selects, once, in the order
// they appear, then the people the admin has just added (`added`). A row
// holds the pair of each permission that selects the person, by its name.
export function gridRows(perms, items, added = []) {
  const rows = new Map()
  const row = (u) => {
    if (!rows.has(u.slack_user)) rows.set(u.slack_user, { slack_user: u.slack_user, name: u.name, connected: u.connected ?? null, pairs: {} })
    return rows.get(u.slack_user)
  }
  for (const i of items) for (const u of list(perms?.[i.name]?.users)) row(u).pairs[i.name] = u
  for (const u of added) row(u)
  return [...rows.values()]
}

// rowStatus: what the screen says of a person. One stopped selection is
// enough to say "select again"; a row with no selection yet is judged by
// its connection alone.
export function rowStatus(r) {
  const pairs = Object.values(r.pairs)
  if (pairs.some((u) => userStatus(u) === 'stopped')) return 'stopped'
  return r.connected ? 'active' : 'waiting'
}

// cell: whether a person (or, with no row, everyone) has a permission, and
// why its toggle is locked: `all` (everyone has it), `included` (another
// permission gives it) or `needs` (its parent is off). `by` is the label of
// the other permission.
export function cell(perms, items, name, r = null) {
  const own = (n) => perms[n]?.mode === 'all' || (!!r && perms[n]?.mode === 'selected' && !!r.pairs[n])
  const item = items.find((i) => i.name === name)
  const parent = item?.parent && items.find((i) => i.name === item.parent)
  if (parent && !own(parent.name)) return { on: false, locked: 'needs', by: parent.label }
  const giver = items.find((i) => i.includes.includes(name) && own(i.name))
  if (giver) return { on: true, locked: 'included', by: giver.label }
  if (r && perms[name]?.mode === 'all') return { on: true, locked: 'all', by: '' }
  return { on: own(name), locked: '', by: '' }
}

// change is one toggle: permission `name` on or off, for a person, or for
// everyone with no row. A parent that goes off takes its sub-permissions
// with it, so none stays on out of sight.
export function change(perms, items, name, r, on) {
  const set = (p) => (r ? setPerson(p, r, on) : setAll(p, on))
  const next = { ...perms, [name]: set(perms[name]) }
  if (on) return next
  for (const i of items) {
    if (i.parent !== name) continue
    const had = r ? perms[i.name].users.some((u) => u.slack_user === r.slack_user) : perms[i.name].mode === 'all'
    if (had && !(r && perms[i.name].mode === 'all')) next[i.name] = set(perms[i.name])
  }
  return next
}

// setAll turns a permission on or off for all connected people. The
// people selected before stay on the page, so off brings them back.
export function setAll(perm, on) {
  if (on) return { ...perm, mode: 'all' }
  return { ...perm, mode: perm.users.length ? 'selected' : 'nobody' }
}

// setPerson turns a permission on or off for one person. On makes a new
// pair, for the member they are connected to now.
export function setPerson(perm, r, on) {
  const users = perm.users.filter((u) => u.slack_user !== r.slack_user)
  if (on) users.push({ slack_user: r.slack_user, name: r.name, member: r.connected, connected: r.connected })
  return { ...perm, users, mode: users.length ? 'selected' : 'nobody' }
}

// selectAgain points every stopped selection of a person at the member
// they are connected to now: the admin's decision.
export const selectAgain = (perm, id) => ({ ...perm, users: perm.users.map((u) => (u.slack_user === id && userStatus(u) === 'stopped' ? { ...u, member: u.connected } : u)) })

// permissionBody: what `set` takes for one permission. Each user is the
// pair the page showed, so a user who connected to another member in the
// meantime is refused (selection_changed), never selected again by a save.
// A stopped selection is sent as it stands (its old member); the plugin
// keeps it stopped until the admin removes it and selects the user again.
export function permissionBody(perm) {
  const mode = MODES.includes(perm?.mode) ? perm.mode : 'nobody'
  if (mode !== 'selected') return { mode }
  const seen = new Set()
  const users = []
  for (const u of list(perm.users)) {
    if (!isUserId(u?.slack_user) || seen.has(u.slack_user)) continue
    seen.add(u.slack_user)
    users.push({ slack_user: u.slack_user, member: u.member || null })
  }
  return { mode, users }
}

// savePermissions sends every permission the description lists, as the
// page holds it.
export async function savePermissions(desc, base, conversation, perms, deps) {
  const p = need(desc?.permissions, 'permissions')
  const body = Object.fromEntries(p.items.map((i) => [i.name, permissionBody(obj(perms)[i.name])]))
  return call(deps, base, p.set, { conversation }, body)
}

// ── words ────────────────────────────────────────────────────────────────

// TERMINAL: connect errors that a new try of the same link cannot fix.
export const TERMINAL = Object.freeze(['code_expired', 'wrong_tenant', 'not_a_person', 'member_taken', 'bad_answer', 'not_offered'])
export const isTerminal = (e) => TERMINAL.includes(str(e?.code))

// The connect errors of the contract, in words for the person. A
// description's own `errors` still win (errorWords).
export const CONNECT_ERRORS = Object.freeze({
  code_expired: 'This link was used or is older than 10 minutes. In Slack, type /statefs connect again to get a new one.',
  wrong_tenant: 'This link is for another organization. Open it while you are in the organization of that Slack workspace.',
  not_a_person: 'Only a person of the organization can connect a Slack user, and this account cannot.',
  member_taken: 'Your account is already connected to another Slack user. Remove that connection first, then open the link again.',
  rate_limited: 'Too many tries. Wait a minute, then try again.',
  selection_changed: 'A selected person connected to another account while you edited. The settings are read again: check them, then save.',
  not_connected: 'That person is not connected.',
  link_not_found: 'This link was removed.',
})

// peopleWords: an error of a people or permissions call, in words: a
// step's own words, then the description's, then the contract's, then the
// common ones (errorWords).
export function peopleWords(desc, e) {
  const code = str(e?.code)
  if (e instanceof StepError || (desc?.errors && Object.hasOwn(desc.errors, code))) return errorWords(desc, e)
  return Object.hasOwn(CONNECT_ERRORS, code) ? CONNECT_ERRORS[code] : errorWords(desc, e)
}
