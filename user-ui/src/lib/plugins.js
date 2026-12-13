// plugins.js — the logic of the Plugins section, with no screen in it.
//
// A plugin is a service the operator lists in the console's configuration
// (config.plugins). It serves GET <url>/v1/plugin, a JSON DESCRIPTION of
// itself, and the console draws the plugin's screen from that description
// with generic code. The console holds no code of any one plugin and never
// loads code from one: no iframe, no remote script. It renders text, fields
// and buttons, and makes the calls the description names. The format is
// documented in docs/user-console-plugins.md.
//
// Everything here is pure or takes its calls as arguments (`deps`), so the
// tests drive the connect sequence with fakes and never touch the network.

// ── the description ──────────────────────────────────────────────────────

const str = (v) => (typeof v === 'string' ? v : '')
const list = (v) => (Array.isArray(v) ? v : [])
const obj = (v) => (v && typeof v === 'object' && !Array.isArray(v) ? v : {})
const words = (v) => list(v).filter((x) => typeof x === 'string' && x)

// safeLink answers an http(s) URL as given, else '' (a javascript: or data:
// link in a description is dropped, never rendered).
export const safeLink = (u) => (/^https?:\/\/[^\s]+$/i.test(str(u)) ? u : '')

// A path in a description is a path on the plugin's own host: it starts
// with one slash. Anything else (another host, a scheme) is dropped, so a
// description can send the acting token nowhere but to its own service.
const safePath = (p) => (/^\/(?!\/)[^\s]*$/.test(str(p)) ? p : '')

// originOf: the origin of an https URL or origin, else ''.
function originOf(u) {
  try { const x = new URL(u); return x.protocol === 'https:' ? x.origin : '' } catch { return '' }
}

// The origin an install may send the admin to without the description
// saying so. A description adds more in `redirect_origins` (https only).
export const DEFAULT_REDIRECT_ORIGINS = ['https://slack.com']

// safeRedirect answers the URL when this console may navigate to it, else
// ''. https only, no credentials in the URL, and the origin is a default
// one or listed by the description. Nothing else is ever opened.
export function safeRedirect(desc, u) {
  let x
  try { x = new URL(str(u)) } catch { return '' }
  if (x.protocol !== 'https:' || x.username || x.password) return ''
  const allowed = [...DEFAULT_REDIRECT_ORIGINS, ...list(desc?.redirectOrigins)]
  return allowed.includes(x.origin) ? x.href : ''
}

function action(a, fallbackName) {
  const o = obj(a)
  const path = safePath(o.path)
  if (!path) return null
  return {
    name: str(o.name) || fallbackName, label: str(o.label), method: (str(o.method) || 'GET').toUpperCase(), path,
    body: words(o.body), confirm: str(o.confirm),
  }
}

// installAction: {label, method, path, body, redirect}. It needs a path on
// the plugin's host and the name of the answer field that holds the address.
function installAction(raw) {
  const a = action(raw, 'install')
  const redirect = str(obj(raw).redirect)
  return a && redirect ? { ...a, method: str(obj(raw).method) ? a.method : 'POST', redirect } : null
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
  const links = {}
  for (const [k, v] of Object.entries(obj(d.link_actions))) {
    const a = action(v, k)
    if (!a) continue
    links[k] = {
      ...a, label: str(v.label) || k, notice: str(v.notice), grant: str(v.grant), revoke: str(v.revoke), default: str(v.default),
      fields: list(v.body).filter((b) => str(obj(b).name)).map((b) => ({ name: str(b.name), label: str(b.label) || str(b.name), source: str(b.source) })),
    }
  }
  const install = installAction(d.install)
  const choices = {}
  for (const c of list(d.choices)) { const a = action(c); if (a) choices[a.path] = a }
  return {
    name, title: str(d.title) || name, description: str(d.description), version: Number(d.version) || 0,
    create: safeLink(create.url) ? { label: str(create.label) || 'Set up', url: create.url, steps: words(create.steps) } : (words(create.steps).length ? { label: '', url: '', steps: words(create.steps) } : null),
    member: Object.keys(member).length ? {
      template: str(member.username_template), names: words(member.names), kind: str(member.kind) || 'service',
      caps: words(member.caps), createOnly: member.create_only === true, onExists: str(member.on_exists), help: str(member.help),
    } : null,
    settings,
    // install: a redirect action ("Add to Slack"); advanced: the label of
    // the bring-your-own way, which is collapsed when there is an install.
    install, redirectOrigins: words(d.redirect_origins).map(originOf).filter(Boolean),
    advanced: hasAdvanced ? { label: str(adv.label) || 'Advanced' } : null,
    state: action(d.state, 'state'), subject: str(obj(d.state).subject),
    connect: action(adv.connect || d.connect, 'connect'), disconnect: action(d.disconnect, 'disconnect'), reconnect: action(d.reconnect, 'reconnect'),
    links, choices,
    // Optional words a plugin may add: how its states and its link refusals read.
    states: obj(d.states), reasons: obj(d.reasons), errors: obj(d.errors),
  }
}

// describe fetches and normalizes one plugin's description.
export async function describe(api, base) {
  const d = normalizeDescription(await api.plugin.describe(base))
  if (!d) throw new Error('not a plugin description')
  return d
}

// ── words ────────────────────────────────────────────────────────────────

// fill replaces {name} in a description's text.
export const fill = (text, vars) => str(text).replace(/\{(\w+)\}/g, (m, k) => (vars[k] != null ? vars[k] : m))

// The states a console knows without being told; a description's `states`
// adds or replaces words ({label, tone, text}). An unknown state word shows
// as itself (dashes and underscores read as spaces), never as nothing.
const KNOWN_STATES = {
  connected: { label: 'Connected', tone: 'ok' },
  running: { label: 'Running', tone: 'ok' },
  paused: { label: 'Paused', tone: 'warn' },
  pending: { label: 'Starting', tone: 'info' },
  refused: { label: 'Refused', tone: 'bad' },
  disconnected: { label: 'Not connected', tone: 'faint' },
}
const sentence = (w) => { const t = str(w).replace(/[_-]+/g, ' '); return t.charAt(0).toUpperCase() + t.slice(1) }

export function stateWord(desc, word) {
  const w = str(word) || 'disconnected'
  const own = obj(desc?.states?.[w])
  const base = KNOWN_STATES[w] || { label: sentence(w), tone: 'info' }
  return { word: w, label: str(own.label) || base.label, tone: str(own.tone) || base.tone, text: str(own.text) }
}

// stateOf: the word for what the state call answered. A plugin may say
// `state`; else `connected` decides.
export const stateOf = (answer) => str(answer?.state) || (answer?.connected ? 'connected' : 'disconnected')

// subjectOf: the one name a connected plugin shows beside its state (the
// workspace, the account): the field the state action names, else the
// first of the usual ones.
export function subjectOf(desc, answer) {
  const a = obj(answer)
  const keys = [desc?.subject, 'team_name', 'account', 'workspace', 'name'].filter(Boolean)
  for (const k of keys) if (str(a[k])) return a[k]
  return ''
}

// reasonText: why a link or a plugin is in a state, in words: the
// description's text for the reason (with {channel_name}-style values from
// the item), else the reason itself as a sentence.
export function reasonText(desc, reason, item = {}) {
  if (!reason) return ''
  const own = str(desc?.reasons?.[reason])
  return own ? fill(own, item) : sentence(reason)
}

// The errors every service may answer, in plain words. A plugin's own
// codes are explained by the description's `errors` map, else by the
// plugin's own message, which is plain words by the plugin's contract.
const COMMON = {
  unauthorized: 'The plugin did not accept your sign-in. Sign in again and retry.',
  forbidden: 'Only an admin of this organization may do that.',
  too_large: 'That request was too large.',
  directory_unavailable: 'The plugin could not reach statefs. Try again in a moment.',
  internal: 'The plugin had a problem of its own. Try again in a moment.',
  network: 'The plugin service could not be reached. Check that it is running and that this console may call it.',
  session_expired: 'Your session ended. Sign in again.',
}

// errorWords: any error of a plugin step, in plain words. The text the
// description gives for a code wins; then a common code; then the plugin's
// own message; then the status. A secret never appears in it: only what
// the services answered is shown, never what was sent.
export function errorWords(desc, e) {
  // A step of a sequence says its own words (the member's on_exists, with
  // its {tenant} filled in): they win over the description's map.
  if (e instanceof StepError && str(e.message)) return e.message
  const code = str(e?.code)
  const own = str(desc?.errors?.[code])
  if (own) return own
  if (COMMON[code]) return COMMON[code]
  if (str(e?.message)) return e.message
  return e?.status ? `The request failed (HTTP ${e.status}).` : 'The request failed.'
}

// A step of a sequence that failed carries its own words and stops there.
export class StepError extends Error {
  constructor(message, code, step) { super(message); this.code = code; this.step = step }
}

// ── the connect sequence ─────────────────────────────────────────────────

// memberOf: the organization's member the plugin acts as, if it is seated:
// a member of the description's kind with one of its names.
export function memberOf(desc, members, tenant) {
  const m = desc.member
  if (!m) return null
  const names = m.names.map((n) => fill(n, { tenant }))
  return list(members).find((x) => x.kind === m.kind && names.includes(x.username)) || null
}

// seatMember finds, or adds, the plugin's member and answers its username.
// A new member is added with create_only when the description says so, so a
// name that another identity holds is refused (identity_exists) and the
// sequence stops: that identity is never seated here.
async function seatMember(desc, deps, tenant) {
  const m = desc.member
  if (!m) return ''
  const found = memberOf(desc, (await deps.api.members())?.members, tenant)
  if (found) return found.username
  const wanted = fill(m.template, { tenant })
  try {
    const out = await deps.api.addMember({ username: wanted, kind: m.kind, is_admin: false, ...(m.createOnly ? { create_only: true } : {}) })
    return str(out?.username) || wanted
  } catch (e) {
    if (e?.code === 'identity_exists') throw new StepError(fill(m.onExists, { tenant }) || `The name ${wanted} is already used by another identity.`, 'identity_exists', 'member')
    throw e
  }
}

// runAction does connect or reconnect:
//   1. the plugin's member: find it, or add it with create_only;
//   2. mint an enrollment for the username the directory answered;
//   3. call the action with the values the description names for its body:
//      the settings, enroll_url and username.
// `values` holds the settings (secrets among them); `onSent` runs just
// before the plugin call, so the screen can clear the secret fields the
// moment they are used. Nothing is logged here.
export async function runAction(desc, which, base, values, deps) {
  const act = desc[which]
  if (!act) throw new StepError('This plugin does not offer that.', 'not_offered', which)
  const { username, enroll_url } = await prepare(desc, deps)
  const known = { ...values, enroll_url, username }
  const body = {}
  for (const k of act.body) if (known[k] !== undefined) body[k] = known[k]
  const step = deps.onStep || (() => {})
  step(which)
  if (deps.onSent) deps.onSent()
  return deps.api.plugin.call(base, act.method, fill(act.path, { tenant: deps.tenant }), body)
}

// prepare: the steps every action shares: the plugin's member (found or
// added), then an enrollment for the username the directory answered.
async function prepare(desc, deps) {
  const step = deps.onStep || (() => {})
  step('member')
  const username = await seatMember(desc, deps, deps.tenant)
  let enroll_url = ''
  if (desc.member) {
    step('enroll')
    const enrolled = await deps.api.enrollToken(username, desc.member.caps.length ? desc.member.caps : ['read', 'write'])
    enroll_url = str(enrolled?.enroll_url)
    if (!enroll_url) throw new StepError('The directory did not answer an enrollment URL.', 'enroll_failed', 'enroll')
  }
  return { username, enroll_url }
}

// The browser's navigation of the top window; a test replaces `to`.
export const nav = { to: (url) => (window.top || window).location.assign(url) }

// runInstall does an install action ("Add to Slack"): the same member and
// enrollment steps as connect, then the plugin's install call (the
// enrollment and username in its body, the acting token as Bearer), then it
// opens the address the answer holds in the field `redirect` names, in the
// top window, but only when safeRedirect allows it. `deps.navigate(url)`
// does the navigation (the screen passes the browser's).
export async function runInstall(desc, base, deps) {
  const act = desc.install
  if (!act) throw new StepError('This plugin does not offer that.', 'not_offered', 'install')
  const { username, enroll_url } = await prepare(desc, deps)
  const known = { enroll_url, username }
  const body = {}
  for (const k of act.body) if (known[k] !== undefined) body[k] = known[k]
  const step = deps.onStep || (() => {})
  step('install')
  const answer = await deps.api.plugin.call(base, act.method, fill(act.path, { tenant: deps.tenant }), body)
  const target = safeRedirect(desc, obj(answer)[act.redirect])
  if (!target) throw new StepError('The plugin answered an address that this console will not open.', 'bad_redirect', 'install')
  step('redirect')
  deps.navigate(target)
  return target
}

// ── the return from an install ───────────────────────────────────────────
// The plugin sends the admin back to home with
// ?plugin=<name>&result=connected|cancelled|error[&code=<code>]. The query
// is taken out of the address at once and held in this tab (sessionStorage)
// until the Plugins page has shown it, so a sign-in in between does not lose
// it; a held return older than 10 minutes is dropped.

const RETURN_KEY = 'statefs.console.plugin-return'
const RESULTS = ['connected', 'cancelled', 'error']

// parseReturn: {plugin, result, code} from a query string, or null.
export function parseReturn(search) {
  const q = new URLSearchParams(str(search))
  const plugin = q.get('plugin') || '', result = q.get('result') || ''
  if (!/^[\w.-]{1,64}$/.test(plugin) || !RESULTS.includes(result)) return null
  const code = (q.get('code') || '').slice(0, 64)
  return { plugin, result, ...(code && /^[\w.-]+$/.test(code) ? { code } : {}) }
}

// captureReturn: read the return from the address, hold it, and remove the
// query from the address (history.replaceState; the path and fragment stay).
// Answers the return or null. A query that is not a return is left alone.
export function captureReturn(loc = window.location, hist = window.history) {
  const r = parseReturn(loc.search)
  if (!r) return null
  try { sessionStorage.setItem(RETURN_KEY, JSON.stringify({ ...r, at: Date.now() })) } catch { /* private window: the return is lost on a reload */ }
  held = r
  hist.replaceState(null, '', loc.pathname + loc.hash)
  return r
}

let held = null
// heldReturn: the return waiting to be shown, or null.
export function heldReturn() {
  if (held) return held
  try {
    const v = JSON.parse(sessionStorage.getItem(RETURN_KEY) || 'null')
    if (v && Date.now() - v.at < 10 * 60 * 1000 && parseReturn(`plugin=${v.plugin}&result=${v.result}`)) return (held = { plugin: v.plugin, result: v.result, ...(v.code ? { code: v.code } : {}) })
  } catch { /* nothing held */ }
  return null
}
export function clearReturn() {
  held = null
  try { sessionStorage.removeItem(RETURN_KEY) } catch { /* nothing held */ }
}

// returnWords: how a return reads: {tone, text}. The description's words
// win: states.connected / states.cancelled, errors[code].
export function returnWords(desc, r) {
  if (r.result === 'connected') {
    const w = stateWord(desc, 'connected')
    return { tone: 'ok', text: w.text || `${w.label}.` }
  }
  if (r.result === 'cancelled') {
    const w = stateWord(desc, 'cancelled')
    return { tone: 'info', text: w.text || 'Cancelled. Nothing changed.' }
  }
  return { tone: 'bad', text: errorWords(desc, { code: r.code, message: r.code ? `The install did not finish (${r.code}).` : 'The install did not finish.' }) }
}

// neededSettings: the settings an action's body takes (the secret fields
// the screen must show for it).
export const neededSettings = (desc, act) => (act ? desc.settings.filter((f) => act.body.includes(f.name)) : [])

// invalidField: the first required field that is empty or does not match
// its pattern, with the words to show; '' when all are fine.
export function invalidField(fields, values) {
  for (const f of fields) {
    const v = str(values[f.name]).trim()
    if (!v) return f.required ? `${f.label} is required.` : ''
    if (f.pattern) {
      let ok = true
      try { ok = new RegExp(f.pattern).test(v) } catch { /* a bad pattern in a description is ignored */ }
      if (!ok) return `${f.label} does not look right. ${f.help}`.trim()
    }
  }
  return ''
}

// ── links ────────────────────────────────────────────────────────────────

// linkLabel: one link of the state answer as a line, from the fields of the
// description's add action: each field's value (the `<name>_name` one when
// the plugin gives it), joined with an arrow.
export function linkLabel(desc, item) {
  const fields = desc.links.add?.fields || []
  const parts = fields.map((f) => str(item[f.name + '_name']) || str(item[f.name])).filter(Boolean)
  return parts.join(' → ')
}

// addLink: grant the plugin's member the access the description names on
// the statefs channel, THEN make the link at the plugin.
export async function addLink(desc, base, values, channel, memberName, deps) {
  const a = desc.links.add
  if (!a) throw new StepError('This plugin does not offer that.', 'not_offered', 'link')
  if (a.grant && memberName) await deps.api.addGrant(memberName, channel.namespace, a.grant)
  const body = {}
  for (const f of a.fields) body[f.name] = values[f.name]
  return deps.api.plugin.call(base, a.method, fill(a.path, { tenant: deps.tenant }), body)
}

// removeLink: end the link at the plugin, THEN take the grant back.
export async function removeLink(desc, base, item, channel, memberName, deps) {
  const a = desc.links.remove
  if (!a) throw new StepError('This plugin does not offer that.', 'not_offered', 'link')
  const path = fill(a.path, { tenant: deps.tenant, ...Object.fromEntries(Object.entries(item).filter(([, v]) => typeof v === 'string').map(([k, v]) => [k, encodeURIComponent(v)])) })
  await deps.api.plugin.call(base, a.method, path)
  if (a.revoke && memberName && channel) await deps.api.revokeGrant(memberName, channel.namespace)
}
