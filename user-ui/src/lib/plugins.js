// plugins.js — the logic of the Plugins section, with no screen in it.
//
// A plugin is a service the operator lists in the console's configuration
// (config.plugins, lib/config.js). It serves GET <url>/v1/plugin, a JSON
// DESCRIPTION of itself, and the console draws the plugin's screen from that
// description with generic code. The console holds no code of any one
// plugin and never loads code from one: no iframe, no remote script. It
// renders text, fields and buttons, and makes the calls the description
// names. The format is documented in docs/user-console-plugins.md.
//
// Trust: a plugin the operator lists is trusted with the rights of the admin
// who opens it (the acting token goes to it). The description is not
// trusted to choose what home writes to the directory: the rules for the
// plugin's member, its capabilities and its grants are fixed here, and a
// description can only narrow them.
//
// Everything here is pure or takes its calls as arguments (`deps`), so the
// tests drive each sequence with fakes and never touch the network.
import * as Kinds from './allowedKinds'
import { KIND_CHANNEL, kindOf } from './kinds'
import { DEFAULT_REDIRECT_ORIGINS } from './config'
import { fragmentToken } from './invite'

// ── safe reading ─────────────────────────────────────────────────────────
// Every lookup keyed by something a plugin or an address chose (a state
// word, an error code, a reason, a path parameter) uses an OWN property of
// a map with no prototype, so "constructor" or "__proto__" is a plain
// unknown key, never a function or an object of the runtime.

const str = (v) => (typeof v === 'string' ? v : '')
const list = (v) => (Array.isArray(v) ? v : [])
const obj = (v) => (v && typeof v === 'object' && !Array.isArray(v) ? v : {})
const words = (v) => list(v).filter((x) => typeof x === 'string' && x)
const own = (m, k) => (m && typeof k === 'string' && Object.hasOwn(m, k) ? m[k] : undefined)
const bare = (entries = []) => Object.assign(Object.create(null), Object.fromEntries(entries))

// dict: a map with no prototype, from an object of the description; `as`
// turns each value into what the screen reads, or undefined to drop it.
function dict(v, as) {
  const out = Object.create(null)
  for (const [k, x] of Object.entries(obj(v))) {
    const y = as(x)
    if (y !== undefined) out[k] = y
  }
  return out
}

// safeLink answers an http(s) URL as given, else '' (a javascript: or data:
// link in a description is dropped, never rendered).
export const safeLink = (u) => (/^https?:\/\/[^\s]+$/i.test(str(u)) ? u : '')

// safePath: a path on the plugin's own host, or ''. It starts with one
// slash; it has no space, no backslash, no "." or ".." segment, and no
// encoded dot, slash or backslash (%2e, %2f, %5c), so neither the
// description nor a value filled into it can climb out of the plugin's API
// or name another host. The acting token goes nowhere but the plugin.
export function safePath(p) {
  const s = str(p)
  if (!/^\/(?!\/)[^\s\\]*$/.test(s)) return ''
  if (/%(2e|2f|5c)/i.test(s)) return ''
  const segments = s.split(/[?#]/)[0].split('/')
  return segments.some((x) => x === '.' || x === '..') ? '' : s
}

// fill replaces {name} in a description's text with the own value of vars.
export const fill = (text, vars = {}) => str(text).replace(/\{(\w+)\}/g, (m, k) => {
  const v = own(vars, k)
  return v != null ? v : m
})

// actionPath: the action's path with each {name} filled, URL-encoded, and
// checked again. A value that is "..", or a name with no value, stops the
// step before any call.
export function actionPath(act, vars) {
  const filled = str(act?.path).replace(/\{(\w+)\}/g, (m, k) => {
    const v = own(vars, k)
    return typeof v === 'string' && v ? encodeURIComponent(v) : m
  })
  if (filled.includes('{') || !safePath(filled)) throw new StepError('This plugin asked for an address that this console will not call.', 'bad_path', 'path')
  return filled
}

// ── the description ──────────────────────────────────────────────────────

const METHODS = ['GET', 'POST', 'PUT', 'PATCH', 'DELETE']
const ACCESS = ['read', 'write']

function action(a, fallbackName) {
  const o = obj(a)
  const path = safePath(o.path)
  const method = (str(o.method) || 'GET').toUpperCase()
  if (!path || !METHODS.includes(method)) return null
  return { name: str(o.name) || fallbackName, label: str(o.label), method, path, body: words(o.body), confirm: str(o.confirm) }
}

// installAction: {label, method, path, body, redirect, help, finish}. It
// needs a path on the plugin's host and the name of the answer field that
// holds the address. finish is {method, path, param}: the call home makes
// with the handle the plugin sent back (?finish=<handle>), as {<param>:
// handle}; null when it is not a path on the plugin's host or has no param.
function installAction(raw) {
  const a = action(raw, 'install')
  const o = obj(raw)
  const redirect = str(o.redirect)
  if (!a || !redirect) return null
  const f = obj(o.finish)
  const fa = action({ ...f, method: str(f.method) || 'POST' }, 'finish')
  const param = /^[A-Za-z_]\w{0,63}$/.test(str(f.param)) ? f.param : ''
  return { ...a, method: str(o.method) ? a.method : 'POST', redirect, help: str(o.help), finish: fa && param ? { method: fa.method, path: fa.path, param } : null }
}

const accessOf = (v) => (ACCESS.includes(v) ? v : '')

// peopleOf: the people calls of a description (version 3; lib/pluginPeople.js).
// Each is an action on the plugin's host, or null; null when it names none.
function peopleOf(raw) {
  const p = obj(raw)
  const c = obj(p.connect)
  const out = {
    connect: { lookup: action(c.lookup, 'lookup'), confirm: action(c.confirm, 'confirm') },
    list: action(p.list, 'list'), remove: action(p.remove, 'remove'), search: action(p.search, 'search'),
  }
  if (!out.connect.lookup || !out.connect.confirm) out.connect = null
  return out.connect || out.list ? out : null
}

// permissionsOf: the permissions of a link (version 3): get and set on the
// plugin's host, search (the people in the channel of the link; an older
// plugin has none), and the items (name, label, help, includes, parent) the admin sets. Null
// without both calls or without an item.
const ITEM = /^[a-z][a-z0-9_]{0,31}$/
function permissionsOf(raw) {
  const p = obj(raw)
  const get = action(p.get, 'get')
  const set = action(p.set, 'set')
  const seen = new Set()
  const items = list(p.items).map(obj).filter((i) => ITEM.test(str(i.name)) && !seen.has(i.name) && seen.add(i.name))
    .map((i) => ({ name: i.name, label: str(i.label) || i.name, help: str(i.help), includes: words(i.includes), parent: str(i.parent) }))
  // includes: the other items that this one gives too. Only names of this
  // list count, and never the item itself.
  for (const i of items) i.includes = i.includes.filter((n) => n !== i.name && seen.has(n))
  // parent: a sub-permission, which needs its parent. One level: a parent
  // that is unknown, the item itself, or a sub-permission is dropped.
  const tops = new Set(items.filter((i) => !i.parent).map((i) => i.name))
  for (const i of items) if (!tops.has(i.parent)) i.parent = ''
  return get && set && items.length ? { get, set, search: action(p.search, 'search'), items } : null
}

// normalizeDescription turns what a plugin answered into the shape the
// screen reads, and drops what a screen must not trust. It answers null for
// something that is not a description (no name).
export function normalizeDescription(raw) {
  const d = obj(raw)
  const name = str(d.name)
  if (!name) return null
  // A description may hold the bring-your-own way under `advanced`
  // ({label, settings, connect, create_app}); one without it keeps those
  // keys at the top. `advanced` wins when both are there.
  const adv = obj(d.advanced)
  const hasAdvanced = Object.keys(adv).length > 0
  const create = obj(adv.create_app || d.create_app)
  const member = obj(d.member)
  const settings = list(adv.settings || d.settings).filter((f) => str(obj(f).name)).map((f) => ({
    name: str(f.name), label: str(f.label) || str(f.name), type: f.type === 'secret' ? 'secret' : 'text',
    pattern: str(f.pattern), help: str(f.help), required: f.required !== false,
  }))
  // Only `add` and `remove` mean something; a grant or a revoke is read or
  // write, nothing else.
  const links = bare()
  const la = obj(d.link_actions)
  for (const k of ['add', 'remove']) {
    const v = obj(own(la, k))
    const a = action(v, k)
    if (!a) continue
    links[k] = {
      ...a, label: str(v.label) || k, notice: str(v.notice), grant: accessOf(v.grant), revoke: accessOf(v.revoke), default: str(v.default),
      fields: list(v.body).filter((b) => str(obj(b).name)).map((b) => ({ name: str(b.name), label: str(b.label) || str(b.name), source: str(b.source) })),
    }
  }
  const choices = bare()
  for (const c of list(d.choices)) { const a = action(c); if (a) choices[a.path] = a }
  const disconnect = action(d.disconnect, 'disconnect')
  return {
    name, title: str(d.title) || name, description: str(d.description), version: Number(d.version) || 0,
    create: safeLink(create.url) ? { label: str(create.label) || 'Set up', url: create.url, steps: words(create.steps) } : (words(create.steps).length ? { label: '', url: '', steps: words(create.steps) } : null),
    member: Object.keys(member).length ? {
      template: str(member.username_template), kind: str(member.kind) || 'service', caps: words(member.caps),
      onExists: str(member.on_exists), help: str(member.help),
    } : null,
    settings,
    // install: a redirect action ("Add to Slack"); advanced: the label of
    // the bring-your-own way, which is collapsed when there is an install.
    install: installAction(d.install),
    advanced: hasAdvanced ? { label: str(adv.label) || 'Advanced' } : null,
    state: action(d.state, 'state'), subject: str(obj(d.state).subject),
    connect: action(adv.connect || d.connect, 'connect'),
    // disconnect.revoke (default true): on Disconnect, home takes back the
    // grants it gave the plugin's member for the links.
    disconnect: disconnect ? { ...disconnect, revoke: obj(d.disconnect).revoke !== false } : null,
    reconnect: action(d.reconnect, 'reconnect'),
    links, choices,
    // People and the permissions of a link (version 3): who connected, and
    // who may do what on each link. lib/pluginPeople.js makes the calls.
    people: peopleOf(d.people),
    permissions: permissionsOf(d.link_permissions),
    // The types of posts a link can send, and the default (lib/pluginPosts.js).
    outKinds: words(d.out_kinds), outDefault: words(d.out_kinds_default),
    // Optional words a plugin may add: how its states and its link refusals read.
    states: dict(d.states, (v) => { const o = obj(v); return { label: str(o.label), tone: str(o.tone), text: str(o.text) } }),
    reasons: dict(d.reasons, (v) => (typeof v === 'string' ? v : undefined)),
    errors: dict(d.errors, (v) => (typeof v === 'string' ? v : undefined)),
  }
}

// describe fetches and normalizes one plugin's description.
export async function describe(api, base) {
  const d = normalizeDescription(await api.plugin.describe(base))
  if (!d) throw new Error('not a plugin description')
  return d
}

// ── words ────────────────────────────────────────────────────────────────

// The states a console knows without being told; a description's `states`
// adds or replaces words ({label, tone, text}). An unknown state word shows
// as itself (dashes and underscores read as spaces), never as nothing.
const KNOWN_STATES = bare(Object.entries({
  connected: { label: 'Connected', tone: 'ok' },
  running: { label: 'Running', tone: 'ok' },
  paused: { label: 'Paused', tone: 'warn' },
  pending: { label: 'Starting', tone: 'info' },
  refused: { label: 'Refused', tone: 'bad' },
  disconnected: { label: 'Not connected', tone: 'faint' },
}))
const sentence = (w) => { const t = str(w).replace(/[_-]+/g, ' ').trim(); return t.charAt(0).toUpperCase() + t.slice(1) }

export function stateWord(desc, word) {
  const w = str(word) || 'disconnected'
  const mine = obj(own(desc?.states, w))
  const base = own(KNOWN_STATES, w) || { label: sentence(w), tone: 'info' }
  return { word: w, label: str(mine.label) || base.label, tone: str(mine.tone) || base.tone, text: str(mine.text) }
}

// stateOf: the word for what the state call answered. A plugin may say
// `state`; else `connected` decides.
export const stateOf = (answer) => str(answer?.state) || (answer?.connected ? 'connected' : 'disconnected')

// isUp: the state is one where the plugin works.
const isUp = (answer) => ['connected', 'running'].includes(stateOf(answer))

// subjectOf: the one name a connected plugin shows beside its state (the
// workspace, the account): the field the state action names, else the
// first of the usual ones.
export function subjectOf(desc, answer) {
  const a = obj(answer)
  const keys = [desc?.subject, 'team_name', 'account', 'workspace', 'name'].filter(Boolean)
  for (const k of keys) if (str(own(a, k))) return a[k]
  return ''
}

// reasonText: why a link or a plugin is in a state, in words: the
// description's text for the reason (with {channel_name}-style values from
// the item), else the reason itself as a sentence.
export function reasonText(desc, reason, item = {}) {
  if (!reason) return ''
  const mine = str(own(desc?.reasons, reason))
  return mine ? fill(mine, item) : sentence(reason)
}

// The errors every service may answer, in plain words. A plugin's own
// codes are explained by the description's `errors` map, else by the
// plugin's own message, which is plain words by the plugin's contract.
const COMMON = bare(Object.entries({
  unauthorized: 'The plugin did not accept your sign-in. Sign in again and retry.',
  forbidden: 'Only an admin of this organization may do that.',
  too_large: 'That request was too large.',
  directory_unavailable: 'The plugin could not reach statefs. Try again in a moment.',
  internal: 'The plugin had a problem of its own. Try again in a moment.',
  network: 'The plugin service could not be reached: it may not be running yet. Try again later.',
  session_expired: 'Your session ended. Sign in again.',
  // Placeholder for the per-tenant gate (not built; docs/user-console-plugins.md,
  // "Later: a per-tenant gate"): the operator turns a plugin on for a tenant
  // with a tenant tag, and the plugin service refuses other tenants with
  // this code. The words are here so the console needs no change then.
  plugin_not_enabled: 'This plugin is not enabled for this organization. Ask the operator to turn it on.',
}))

// errorWords: any error of a plugin step, in plain words. The text the
// description gives for a code wins; then a common code; then the plugin's
// own message; then the status. A secret never appears in it: only what
// the services answered is shown, never what was sent.
export function errorWords(desc, e) {
  // A step of a sequence says its own words (the member's on_exists, with
  // its {tenant} filled in): they win over the description's map.
  if (e instanceof StepError && str(e.message)) return e.message
  const code = str(e?.code)
  const mine = str(own(desc?.errors, code))
  if (mine) return mine
  const common = own(COMMON, code)
  if (common) return common
  if (str(e?.message)) return e.message
  return e?.status ? `The request failed (HTTP ${e.status}).` : 'The request failed.'
}

// A step of a sequence that failed carries its own words and stops there.
export class StepError extends Error {
  constructor(message, code, step) { super(message); this.code = code; this.step = step }
}

// ── the plugin's member: rules a description cannot loosen ──────────────
// home seats one member for a plugin, and only one shaped like this:
//   - its kind is service or agent (never a person, never an admin);
//   - its name starts with the plugin's own name: username_template must
//     be <prefix>[-word...]-{tenant}, where <prefix> is the description's
//     name cleaned to [a-z0-9-] (at most 30 characters) and each word is
//     [a-z0-9]+; for the plugin "slack", "slack-bridge-{tenant}" gives
//     slack-bridge-acme. The member is that name, or the directory's
//     "<slug>." form of it (acme.slack-bridge-acme);
//   - it is added with create_only, always, so a name another identity
//     holds is refused (identity_exists) and never seated here;
//   - an existing member is reused only when it has one of those names,
//     that kind, is not an admin, AND the admin confirms it
//     (deps.confirmReuse); the member a flow has just added is not asked;
//   - its enrollment carries read and/or write, nothing more.

const MEMBER_KINDS = ['service', 'agent']

// memberPrefix: a description name as the start of its member's name.
export const memberPrefix = (name) => str(name).toLowerCase().replace(/[^a-z0-9-]+/g, '-').replace(/-+/g, '-').replace(/^-+|-+$/g, '').slice(0, 30).replace(/-+$/, '')
const USERNAME = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/

// memberRules answers {names, wanted, kind, caps} for an organization, or
// throws a StepError (bad_member) when the description asks for more.
export function memberRules(desc, tenant) {
  const m = desc.member
  const bad = (why) => new StepError(`This plugin asks for a member that this console will not add: ${why}.`, 'bad_member', 'member')
  if (!MEMBER_KINDS.includes(m.kind)) throw bad(`its kind must be service or agent, not ${m.kind}`)
  const prefix = memberPrefix(desc.name)
  if (m.template.length > 100) throw bad('its name is too long')
  if (!prefix || !new RegExp(`^${prefix}(-[a-z0-9]+)*-\\{tenant\\}$`).test(m.template)) throw bad(`its name must be ${prefix || 'the plugin name'}-{tenant} or ${prefix || 'the plugin name'}-<word>-{tenant}`)
  const wanted = m.template.replace('{tenant}', str(tenant))
  if (!USERNAME.test(wanted) || wanted.includes('..')) throw bad(`the name ${wanted} is not a username`)
  const caps = m.caps.length ? m.caps : ['read', 'write']
  if (!caps.every((c) => ACCESS.includes(c))) throw bad('it may hold read and write, nothing more')
  return { wanted, names: [wanted, `${tenant}.${wanted}`], kind: m.kind, caps: [...new Set(caps)] }
}

const fits = (rules, x) => rules.names.includes(x?.username) && x.kind === rules.kind && !x.is_admin

// memberOf: the organization's member the plugin acts as, if it is seated
// and fits the rules; null otherwise (and for a plugin with no member).
export function memberOf(desc, members, tenant) {
  if (!desc.member) return null
  let rules
  try { rules = memberRules(desc, tenant) } catch { return null }
  return list(members).find((x) => fits(rules, x)) || null
}

// seatMember finds, or adds, the plugin's member and answers its username.
async function seatMember(desc, rules, deps) {
  const members = list((await deps.api.members())?.members)
  const found = members.find((x) => fits(rules, x))
  if (found) {
    const yes = deps.confirmReuse ? await deps.confirmReuse(found.username) : false
    if (!yes) throw new StepError(`The member ${found.username} was not used. Nothing changed.`, 'cancelled', 'member')
    return found.username
  }
  const clash = members.find((x) => rules.names.includes(x?.username))
  if (clash) throw new StepError(`The member ${clash.username} exists, but it is ${clash.is_admin ? 'an admin' : `a ${clash.kind || 'member'} of another kind`}. This console will not give it to a plugin.`, 'member_refused', 'member')
  try {
    const out = await deps.api.addMember({ username: rules.wanted, kind: rules.kind, is_admin: false, create_only: true })
    const got = str(out?.username) || rules.wanted
    if (!rules.names.includes(got)) throw new StepError(`The directory answered the name ${got}, which is not the plugin's.`, 'member_refused', 'member')
    return got
  } catch (e) {
    if (e?.code === 'identity_exists') throw new StepError(fill(desc.member.onExists, { tenant: deps.tenant }) || `The name ${rules.wanted} is already used by another identity.`, 'identity_exists', 'member')
    throw e
  }
}

// prepare: the steps every action shares: the rules, the plugin's member
// (found or added), then an enrollment for the username the directory
// answered. The rules are checked before any call.
async function prepare(desc, deps) {
  if (!desc.member) return { username: '', enroll_url: '', enroll_token: '' }
  const rules = memberRules(desc, deps.tenant)
  const step = deps.onStep || (() => {})
  step('member')
  const username = await seatMember(desc, rules, deps)
  step('enroll')
  const enrolled = await deps.api.enrollToken(username, rules.caps)
  const enroll_url = str(enrolled?.enroll_url)
  if (!enroll_url) throw new StepError('The directory did not answer an enrollment URL.', 'enroll_failed', 'enroll')
  // The directory revokes by the token (it keeps only its hash), never by
  // the URL: the answer's token, else the URL's fragment.
  return { username, enroll_url, enroll_token: str(enrolled?.token) || fragmentToken(enroll_url) }
}

// revokeEnroll: the enrollment token minted for a flow that did not
// finish dies now. Best effort: it also expires on its own.
async function revokeEnroll(deps, token) {
  if (!token || !deps.api.revokeEnrollToken) return
  try { await deps.api.revokeEnrollToken(token) } catch { /* it expires on its own */ }
}

const bodyOf = (act, known) => {
  const body = {}
  for (const k of act.body) if (Object.hasOwn(known, k) && known[k] !== undefined) body[k] = known[k]
  return body
}

// runAction does connect or reconnect: the member and the enrollment
// (prepare), then the action with the values its body names: the settings,
// enroll_url and username. `values` holds the settings (secrets among
// them); `onSent` runs just before the plugin call, so the screen can clear
// the secret fields the moment they are used. When the call fails, the
// enrollment URL is revoked. Nothing is logged here.
export async function runAction(desc, which, base, values, deps) {
  const act = desc[which]
  if (!act || !['connect', 'reconnect'].includes(which)) throw new StepError('This plugin does not offer that.', 'not_offered', which)
  const path = actionPath(act, { tenant: deps.tenant })
  const { username, enroll_url, enroll_token } = await prepare(desc, deps)
  const body = bodyOf(act, { ...values, enroll_url, username })
  const step = deps.onStep || (() => {})
  step(which)
  if (deps.onSent) deps.onSent()
  try {
    return await deps.api.plugin.call(base, act.method, path, body)
  } catch (e) {
    await revokeEnroll(deps, enroll_token)
    throw e
  }
}

// safeRedirect answers the URL when this console may navigate to it, else
// ''. https only, no credentials in the URL, and the origin is one the
// operator allows for this plugin (config: redirectOrigins).
export function safeRedirect(allowed, u) {
  let x
  try { x = new URL(str(u)) } catch { return '' }
  if (x.protocol !== 'https:' || x.username || x.password) return ''
  return list(allowed).includes(x.origin) ? x.href : ''
}

// The browser's navigation of the top window; a test replaces `to`.
export const nav = { to: (url) => (window.top || window).location.assign(url) }

// runInstall does an install action ("Add to Slack"): the member and the
// enrollment, then the plugin's install call, then it opens the address the
// answer holds (in the field `redirect` names) in the top window, but only
// when safeRedirect allows it for this plugin's configured origins
// (deps.redirectOrigins). Before it leaves, it holds the pending install
// (this plugin's URL and the enrollment URL) for the return. On any failure
// the enrollment URL is revoked.
export async function runInstall(desc, base, deps) {
  const act = desc.install
  if (!act) throw new StepError('This plugin does not offer that.', 'not_offered', 'install')
  const path = actionPath(act, { tenant: deps.tenant })
  const { username, enroll_url, enroll_token } = await prepare(desc, deps)
  const step = deps.onStep || (() => {})
  step('install')
  let target
  try {
    const answer = await deps.api.plugin.call(base, act.method, path, bodyOf(act, { enroll_url, username }))
    target = safeRedirect(deps.redirectOrigins || DEFAULT_REDIRECT_ORIGINS, own(obj(answer), act.redirect))
    if (!target) throw new StepError('The plugin answered an address that this console will not open.', 'bad_redirect', 'install')
  } catch (e) {
    await revokeEnroll(deps, enroll_token)
    throw e
  }
  if (deps.stay) deps.stay() // the person is in another organization now: this tab must not leave it
  holdPending({ plugin: desc.name, url: base, tenant: deps.tenant, enroll_token })
  step('redirect')
  deps.navigate(target)
  return target
}

// ── the pending install ──────────────────────────────────────────────────
// Between the install call and the return, this tab holds which plugin URL
// and which organization started it, and the enrollment token. A finish is
// called only for an install held here, for the same plugin URL and the
// same organization; a return that is cancelled, an error or a refused
// finish revokes the token. Held 15 minutes, the life of an enrollment
// URL; an expired record is removed. Sign-out and an organization switch
// drop it (clearHandoff).

const PENDING_KEY = 'statefs.console.plugin-pending'
const PENDING_MS = 15 * 60 * 1000

export function holdPending(p) {
  try { sessionStorage.setItem(PENDING_KEY, JSON.stringify({ plugin: str(p.plugin), url: str(p.url), tenant: str(p.tenant), enroll_token: str(p.enroll_token), at: Date.now() })) } catch { /* private window */ }
}
export function heldPending(plugin) {
  let v = null
  try { v = JSON.parse(sessionStorage.getItem(PENDING_KEY) || 'null') } catch { v = null }
  if (!v) return null
  if (!(Date.now() - v.at < PENDING_MS)) { clearPending(); return null }
  return v.plugin === plugin ? { plugin: v.plugin, url: v.url, tenant: v.tenant, enroll_token: v.enroll_token } : null
}
export function clearPending() {
  try { sessionStorage.removeItem(PENDING_KEY) } catch { /* nothing held */ }
}

// ── the return from an install ───────────────────────────────────────────
// The plugin sends the admin back to home with
//   ?plugin=<name>&finish=<handle>               the install is to finish
//   ?plugin=<name>&result=cancelled|error[&code=] it ended without one
// (result=connected, from an older plugin, is read too, and confirmed by
// the state like any other). The query is taken out of the address at once
// and held in this tab (sessionStorage) until the Plugins page has used
// it, so a sign-in in between does not lose it; it is dropped after 5
// minutes.

const RETURN_KEY = 'statefs.console.plugin-return'
const RETURN_MS = 5 * 60 * 1000
const RESULTS = ['connected', 'cancelled', 'error']

// parseReturn: {plugin, finish} or {plugin, result, code?} from a query
// string, or null.
export function parseReturn(search) {
  const q = new URLSearchParams(str(search))
  const plugin = q.get('plugin') || ''
  if (!/^[\w.-]{1,64}$/.test(plugin)) return null
  if (q.has('finish')) {
    const finish = q.get('finish') || ''
    return /^[A-Za-z0-9._~-]{1,512}$/.test(finish) ? { plugin, finish } : null
  }
  const result = q.get('result') || ''
  if (!RESULTS.includes(result)) return null
  const code = (q.get('code') || '').slice(0, 64)
  return { plugin, result, ...(code && /^[\w.-]+$/.test(code) ? { code } : {}) }
}

const shape = (v) => (v.finish ? { plugin: v.plugin, finish: v.finish } : { plugin: v.plugin, result: v.result, ...(v.code ? { code: v.code } : {}) })
const queryOf = (v) => new URLSearchParams(v.finish ? { plugin: v.plugin, finish: v.finish } : { plugin: v.plugin, result: v.result, ...(v.code ? { code: v.code } : {}) }).toString()

let held = null

// captureReturn: read the return from the address, hold it, and remove the
// query from the address (history.replaceState; the path and fragment stay).
// Answers the return or null. A query that is not a return is left alone.
export function captureReturn(loc = window.location, hist = window.history) {
  const r = parseReturn(loc.search)
  if (!r) return null
  held = { ...r, at: Date.now() }
  try { sessionStorage.setItem(RETURN_KEY, JSON.stringify(held)) } catch { /* private window: the return is lost on a reload */ }
  hist.replaceState(null, '', loc.pathname + loc.hash)
  return r
}

// heldReturn: the return waiting to be used, or null.
export function heldReturn() {
  let v = held
  if (!v) {
    try { v = JSON.parse(sessionStorage.getItem(RETURN_KEY) || 'null') } catch { v = null }
  }
  if (!v || !(Date.now() - v.at < RETURN_MS) || !parseReturn('?' + queryOf(v))) { held = null; return null }
  held = v
  return shape(v)
}
// forgetHeldInMemory drops the in-memory copy (a reload does the same); a
// test uses it to read what the tab holds.
export function forgetHeldInMemory() { held = null }
export function clearReturn() {
  held = null
  try { sessionStorage.removeItem(RETURN_KEY) } catch { /* nothing held */ }
}

// clearHandoff drops the pending install and the held return: the session
// that started them ended, or moved to another organization.
export function clearHandoff() { clearPending(); clearReturn() }

// returnTarget: which configured plugin a return is for. entries are
// [{url, name}] (the names from their descriptions). The pending install
// decides between two plugins of one name; else the first with the name.
export function returnTarget(entries, ret) {
  const named = list(entries).filter((e) => e.name === ret.plugin)
  const pending = heldPending(ret.plugin)
  if (pending && named.some((e) => e.url === pending.url)) return pending.url
  return named[0]?.url || ''
}

// returnWords: how a cancelled or failed return reads: {tone, text}. The
// description's words win: states.cancelled, errors[code].
export function returnWords(desc, r) {
  if (r.result === 'cancelled') {
    const w = stateWord(desc, 'cancelled')
    return { tone: 'info', text: w.text || 'Cancelled. Nothing changed.' }
  }
  return { tone: 'bad', text: errorWords(desc, { code: r.code, message: r.code ? `The install did not finish (${r.code}).` : 'The install did not finish.' }) }
}

// settleReturn ends an install the plugin sent back: {tone, text,
// connected}. Nothing in the address is believed on its own:
//   finish     call install.finish with {<param>: handle} (the acting
//              token as Bearer), then read the state (deps.readState);
//   connected  (an older plugin) read the state;
//   cancelled, error  say so.
// "connected" is true only when the state read after it says so. A finish
// is called only for an install started here: a pending install of this
// plugin URL, in this organization, not expired; any other handle is
// dropped. A return that did not finish revokes the held enrollment token.
export async function settleReturn(desc, base, ret, deps) {
  const p = heldPending(desc.name)
  const pending = p && p.url === base && p.tenant === deps.tenant ? p : null
  const drop = async () => { if (pending) { await revokeEnroll(deps, pending.enroll_token); clearPending() } }
  const confirm = async () => {
    let state
    try { state = await deps.readState() } catch (e) { return { tone: 'bad', connected: false, text: errorWords(desc, e) } }
    if (!isUp(state)) return { tone: 'info', connected: false, text: 'The install ended, but the plugin does not report that it works yet. Its state is above.' }
    const subject = subjectOf(desc, state)
    return { tone: 'ok', connected: true, text: `Finished${subject ? ` for ${subject}` : ''}.` }
  }

  if (ret.finish) {
    if (!pending) return { tone: 'bad', connected: false, text: 'This install was not started here.' }
    const f = desc.install?.finish
    if (!f) { await drop(); return { tone: 'bad', connected: false, text: 'This plugin has no finish step for an install. Try again.' } }
    try {
      await deps.api.plugin.call(base, f.method, actionPath(f, { tenant: deps.tenant }), { [f.param]: ret.finish })
    } catch (e) {
      await drop()
      return { tone: 'bad', connected: false, text: errorWords(desc, e) }
    }
    clearPending() // the plugin took the enrollment URL
    return confirm()
  }
  if (ret.result === 'connected') {
    const out = await confirm()
    if (out.connected) clearPending(); else await drop()
    return out
  }
  await drop()
  return { ...returnWords(desc, ret), connected: false }
}

// ── settings ─────────────────────────────────────────────────────────────

// neededSettings: the settings an action's body takes (the secret fields
// the screen must show for it).
export const neededSettings = (desc, act) => (act ? desc.settings.filter((f) => act.body.includes(f.name)) : [])

// A setting's `pattern` is read as a prefix and/or a suffix check, never
// as a regular expression: "^xoxb-", "\.json$", "^https://", "^a$". A
// pattern of another form, or longer than 200 characters, is not checked;
// a value longer than 512 characters is refused. Nothing can backtrack.
const PATTERN_MAX = 200
const VALUE_MAX = 512

function literal(s) {
  let out = ''
  for (let i = 0; i < s.length; i++) {
    const c = s[i]
    if (c === '\\') {
      const n = s[i + 1]
      if (!n || /[A-Za-z0-9]/.test(n)) return null // \d, \w…: not a literal
      out += n; i++
      continue
    }
    if ('.*+?()[]{}|^$'.includes(c)) return null
    out += c
  }
  return out
}

// patternCheck: a function value → ok, or null when the pattern is not one
// this console checks.
export function patternCheck(pattern) {
  const p = str(pattern)
  if (!p || p.length > PATTERN_MAX) return null
  const start = p.startsWith('^')
  const end = p.endsWith('$') && !p.endsWith('\\$')
  const body = literal(p.slice(start ? 1 : 0, end ? -1 : undefined))
  if (body == null) return null
  if (start && end) return (v) => v === body
  if (start) return (v) => v.startsWith(body)
  if (end) return (v) => v.endsWith(body)
  return (v) => v.includes(body)
}

// invalidField: the first field that is required and empty, too long, or
// does not match its pattern, with the words to show; '' when all are
// fine. An empty optional field is skipped, and the checks go on.
export function invalidField(fields, values) {
  for (const f of fields) {
    const v = str(own(values, f.name)).trim()
    if (!v) {
      if (f.required) return `${f.label} is required.`
      continue
    }
    if (v.length > VALUE_MAX) return `${f.label} is too long.`
    const ok = patternCheck(f.pattern)
    if (ok && !ok(v)) return `${f.label} does not look right. ${f.help}`.trim()
  }
  return ''
}

// ── links ────────────────────────────────────────────────────────────────

// The add body's sources home fills itself: statefs_channels (the picked
// statefs channel's name) and statefs_channel_id (that channel's id).
const CHANNEL_NAME = 'statefs_channels'
const CHANNEL_ID = 'statefs_channel_id'

// channelField: the name of the add body's statefs channel field, or ''.
export const channelField = (desc) => desc.links.add?.fields.find((f) => f.source === CHANNEL_NAME)?.name || ''

// pickerFields: the add body's fields the admin picks (a statefs_channel_id
// field is filled from the picked channel, never picked).
export const pickerFields = (desc) => (desc.links.add?.fields || []).filter((f) => f.source !== CHANNEL_ID)

// linkLabel: one link of the state answer as a line, from the fields of the
// description's add action: each field's value (the `<name>_name` one when
// the plugin gives it), joined with an arrow.
export function linkLabel(desc, item) {
  const fields = pickerFields(desc)
  const parts = fields.map((f) => str(own(item, f.name + '_name')) || str(own(item, f.name))).filter(Boolean)
  return parts.join(' → ')
}

// The statefs channels a link picks from: searched on the server by name,
// one page at a time (an organization may hold any number of them).
export const CHANNEL_PAGE = 50
const isChannel = (n) => n && typeof n.namespace === 'string' && kindOf(n.scope) === KIND_CHANNEL

// findChannels answers {channels, more}: one page of the channels whose
// name matches q.
export async function findChannels(api, q = '', offset = 0, limit = CHANNEL_PAGE) {
  const raw = list((await api.namespaces(q, limit, offset))?.namespaces)
  return { channels: raw.filter(isChannel), more: raw.length >= limit }
}

// linkedId: the id of the statefs channel a link is on, when the plugin gives
// it: its `<field>_id`, or its statefs_channel_id field; else ''. The name of a
// link is no answer: it is the name of the day the link was made, and another
// channel can have it now.
export function linkedId(desc, item) {
  const field = channelField(desc)
  const idField = desc.links.add?.fields.find((f) => f.source === CHANNEL_ID)?.name
  return (field && str(own(item, field + '_id'))) || (idField ? str(own(item, idField)) : '')
}

// grantsOf reads the member's grant rows on a channel from the directory:
// the member's own, and the ones its teams give (RFC-0039).
async function grantsOf(deps, username, namespace) {
  const all = list((await deps.api.grants(namespace, username))?.grants)
  return all.filter((g) => g.username === username && g.namespace === namespace)
}

// The grant that the member has on a channel in the end (its own, else its
// teams' added up), or null. The "covers" check reads this one: a team grant
// that covers the access needs no grant of home, and a direct grant of home
// would replace the team grant, whole.
async function grantOn(deps, username, namespace) {
  return Kinds.effectiveGrants(await grantsOf(deps, username, namespace))[0] || null
}

// The member's own grant only: the one home may revoke.
async function ownGrantOn(deps, username, namespace) {
  return (await grantsOf(deps, username, namespace)).find(Kinds.isDirect) || null
}
const covers = (have, need) => have === need || (have === 'write' && need === 'read')

// addLink makes a link. The statefs channel is picked by id: the plugin
// gets its name AND its id (<field> and <field>_id), and a channel that was
// not found stops the step. A field with the source statefs_channel_id gets
// the same id. When the description names a grant, home reads
// the member's grant on the channel: none, home grants it, calls the
// plugin, and revokes it again if the plugin refuses the link; one that
// covers the access is used as it is; a narrower one stops the step.
export async function addLink(desc, base, picked, channel, memberName, deps) {
  const a = desc.links.add
  if (!a) throw new StepError('This plugin does not offer that.', 'not_offered', 'link')
  const conv = channelField(desc)
  if (conv && !(channel && str(channel.namespace))) throw new StepError('The statefs channel was not found. Choose it again.', 'channel_not_found', 'link')
  const path = actionPath(a, { tenant: deps.tenant })
  const body = {}
  if (conv) body[conv + '_id'] = channel.namespace
  for (const f of a.fields) {
    if (f.name === conv) body[f.name] = channel.display_name || channel.namespace
    else if (f.source === CHANNEL_ID) body[f.name] = channel ? channel.namespace : undefined
    else body[f.name] = own(picked, f.name)
  }
  let undo = null
  if (a.grant && memberName && conv) {
    const prev = await grantOn(deps, memberName, channel.namespace)
    // A narrower grant home did not make is never raised: home could not
    // tell later that it raised it, and an unlink would revoke it.
    if (prev && !covers(prev.access, a.grant)) throw new StepError(`The plugin's member already has ${prev.access} access to this channel. This console will not change it: change it in Grants, or pick another channel.`, 'grant_conflict', 'link')
    if (!prev) {
      await deps.api.addGrant(memberName, channel.namespace, a.grant)
      undo = () => deps.api.revokeGrant(memberName, channel.namespace)
    }
  }
  try {
    return await deps.api.plugin.call(base, a.method, path, body)
  } catch (e) {
    if (undo) { try { await undo() } catch { /* the grant stays; the error below is the one to show */ } }
    throw e
  }
}

const sameLink = (desc, x, y) => pickerFields(desc).every((f) => own(x, f.name) === own(y, f.name))

// revokeOurs takes back the member's grant on a channel, but only the one
// home makes (the access the add action grants), read first. It answers whether
// it saw such a grant.
async function revokeOurs(deps, memberName, namespace, access) {
  const g = await ownGrantOn(deps, memberName, namespace)
  if (!g || g.access !== access) return false
  // 404: somebody took the grant back since the read. It is gone, as wanted.
  try { await deps.api.revokeGrant(memberName, namespace) } catch (e) { if (e?.status !== 404) throw e }
  return true
}

// plainList: the first ten, then how many more.
const plainList = (xs) => xs.slice(0, 10).join(', ') + (xs.length > 10 ? ` and ${xs.length - 10} more` : '')
const quoted = (names) => plainList([...new Set(names)].map((n) => `“${n || '?'}”`))

// namedChannels: ids as "name (id)"; the ones that have a name of `first` lead.
// Every name is read, 25 at a time, so a name that must lead is never missed; a
// channel that cannot be read shows its id.
const withName = (name, id) => (name ? `${name} (${id})` : id)
async function namedChannels(deps, ids, first) {
  const named = []
  for (let i = 0; i < ids.length; i += 25) {
    named.push(...await Promise.all(ids.slice(i, i + 25).map(async (id) => {
      let name = ''
      try { name = str((await deps.api.namespaceMeta(id))?.display_name) } catch { /* the id says enough */ }
      return { text: withName(name, id), lead: first.has(name) ? 0 : 1 }
    })))
  }
  return named.sort((a, b) => a.lead - b.lead).map((c) => c.text)
}

// inTrash: the channels of gone links that are deleted but can be restored. The
// directory does not list their grants, and a restore brings the grants back.
// `ids` are asked for one by one; for a link without an ID, a deleted channel
// with its name is only shown, like the rest. Answers { ids, unread }.
async function inTrash(deps, ids, names) {
  const found = new Map()
  let unread = false
  for (const id of ids) {
    try {
      const n = await deps.api.namespaceMeta(id)
      if (n?.deleted_at) found.set(id, withName(str(n.display_name), id))
    } catch (e) { if (e?.status !== 404) unread = true } // 404: gone for good, its grants too
  }
  if (names.size) {
    try {
      for (const n of list((await deps.api.trashedNamespaces())?.namespaces)) if (n?.deleted_at && names.has(str(n.display_name))) found.set(n.namespace, withName(str(n.display_name), n.namespace))
    } catch { unread = true }
  }
  return { texts: [...found.values()], unread }
}

// endAccess takes back what home granted for links that are gone, and answers
// what is left, as sentences (none: all is well). One rule: only a channel ID
// from the plugin takes a grant back. A link without one takes nothing back;
// the person sees what the member still holds, and decides in Grants. A link
// that goes on without an ID can be on any channel, under an old name, so while
// there is one nothing is taken back either.
//   gone   the links that ended        stay  the plugin's links that go on
// deps.seesAllGrants false: the directory shows this person only a part of the
// grants, so "nothing is left" would be a guess, and it is said.
async function endAccess(desc, gone, stay, memberName, access, deps) {
  const conv = channelField(desc)
  if (!conv || gone.length === 0) return []
  const idOf = (l) => linkedId(desc, l)
  const nameOf = (l) => str(own(l, conv))
  const used = new Set(stay.map(idOf).filter(Boolean))
  const vague = stay.filter((l) => !idOf(l)) // goes on, on a channel home does not know
  const seen = new Set()
  const notHeld = [] // no such grant in the list: none, or the channel is in the trash
  const failed = []
  const maybeUsed = []
  let unseen = false
  for (const l of gone) {
    const id = idOf(l)
    if (!id || used.has(id) || seen.has(id)) continue
    seen.add(id)
    if (vague.length) { maybeUsed.push(id); continue }
    try {
      if (await revokeOurs(deps, memberName, id, access)) continue
      notHeld.push(id)
      if (deps.seesAllGrants === false) unseen = true
    } catch { failed.push(withName(nameOf(l), id)) }
  }
  const said = []
  if (failed.length) said.push(`The access on ${failed.length} ${failed.length === 1 ? 'channel' : 'channels'} could not be taken back: ${plainList(failed)}.`)
  const noId = gone.filter((l) => !idOf(l))
  const names = new Set(noId.map(nameOf).filter(Boolean))
  if (noId.length || maybeUsed.length) {
    let held = null
    try { held = list((await deps.api.grants('', memberName))?.grants).filter((g) => g.username === memberName && Kinds.isDirect(g) && g.access === access).map((g) => g.namespace) } catch { /* said below */ }
    if (!held) said.push(`The grants of ${memberName} could not be read, so it may still have ${access} access.`)
    else {
      const both = maybeUsed.filter((id) => held.includes(id))
      notHeld.push(...maybeUsed.filter((id) => !held.includes(id)))
      if (both.length) said.push(`Another link has no channel ID and may need the access to ${plainList(await namedChannels(deps, both, new Set()))}, so it stays.`)
      const left = held.filter((id) => !used.has(id) && !seen.has(id))
      if (noId.length && (left.length || deps.seesAllGrants === false)) said.push(`The plugin gave no channel ID for ${quoted(noId.map(nameOf))}, so nothing was taken back for it.`)
      if (noId.length && left.length) {
        said.push(`${memberName} still has ${access} access to: ${plainList(await namedChannels(deps, left, names))}.`)
        if (vague.length) said.push('Another link without a channel ID may still need one of them.')
      }
      if (deps.seesAllGrants === false) unseen = true
    }
  }
  const trash = await inTrash(deps, notHeld, names)
  if (trash.texts.length) said.push(`In the trash: ${plainList(trash.texts)}. If it is restored, ${memberName} can have access there again: check it in Grants then.`)
  if (trash.unread) said.push('Home could not check for channels in the trash. A restored channel brings its grants back.')
  if (unseen) said.push('Your sign-in shows only a part of the grants (it has no “manage” right), so there may be more.')
  return said
}

// accessLeft: the step is done at the plugin, and some access may be left. The
// page reads the state again when it gets this code.
const accessLeft = (done, said, step) => new StepError(`${done}, but check the access in Grants. ${said.join(' ')}`, 'access_left', step)

// The step wants to take access back, and the plugin's member is not there under
// its name, kind and role (memberOf). It may hold grants all the same.
const NO_MEMBER = ['The member of this plugin was not found, so its access was not checked.']

// removeLink ends a link at the plugin, then takes the grant back: only when
// the description names a revoke, no other link of this plugin (`links`, the
// state answer's) is on the same channel, and the member's grant there is the
// access home grants (endAccess).
// `links` is what the page shows, and another tab can have changed it. So
// deps.readLinks (when given) reads the links again after the unlink; if it
// fails, nothing is taken back, because another link could need it.
export async function removeLink(desc, base, item, memberName, links, deps) {
  const a = desc.links.remove
  if (!a) throw new StepError('This plugin does not offer that.', 'not_offered', 'link')
  const vars = { tenant: deps.tenant }
  for (const [k, v] of Object.entries(obj(item))) if (typeof v === 'string') vars[k] = v
  await deps.api.plugin.call(base, a.method, actionPath(a, vars))
  if (!a.revoke || !desc.member) return
  if (!memberName) throw accessLeft('The link is removed', NO_MEMBER, 'link')
  let now = list(links)
  if (deps.readLinks) {
    try { now = list(await deps.readLinks()) } catch { throw accessLeft('The link is removed', ['The links of this plugin could not be read again, so nothing was taken back.'], 'link') }
  }
  // The list may be a newer answer than `item`: the same link is not "another" one.
  const stay = now.filter((l) => l !== item && !(sameLink(desc, l, item) && linkedId(desc, l) === linkedId(desc, item)))
  const said = await endAccess(desc, [item], stay, memberName, a.revoke, deps)
  if (said.length) throw accessLeft('The link is removed', said, 'link')
}

// disconnect calls the plugin's disconnect, then (unless the description
// says disconnect.revoke: false) takes back the member's grants that home
// made for the plugin's links. A failure on one channel does not stop the
// others; every failure, and all access that may be left, is reported at the
// end. The links are read again first (deps.readLinks): the plugin forgets them
// when it disconnects, and another tab can have made one. If that read fails,
// the links of the page are what home knows.
export async function disconnect(desc, base, links, memberName, deps) {
  const d = desc.disconnect
  if (!d) throw new StepError('This plugin does not offer that.', 'not_offered', 'disconnect')
  const access = desc.links.add?.grant
  const all = [...list(links)]
  if (deps.readLinks && d.revoke && access) { try { all.push(...list(await deps.readLinks())) } catch { /* the page's links */ } }
  await deps.api.plugin.call(base, d.method, actionPath(d, { tenant: deps.tenant }))
  if (!d.revoke || !desc.member || !access || all.length === 0) return
  if (!memberName) throw accessLeft('Disconnected', NO_MEMBER, 'disconnect')
  const said = await endAccess(desc, all, [], memberName, access, deps)
  if (said.length) throw accessLeft('Disconnected', said, 'disconnect')
}
