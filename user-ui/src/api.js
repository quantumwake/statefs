// The TENANT + USER console's client (RFC-0011 §6a, one app, role-gated).
// It holds the caller's OWN credential and trades it at the exchange for
// a short-lived ACTING TOKEN (one identity, one tenant). Directory calls
// go same-origin (nginx proxies /api and /auth); the resolved tenant
// query service is hit DIRECTLY, cross-origin — allowed by the query
// service's own CORS allowlist (QUERY_CORS_ORIGINS, SR-20), never a
// wildcard.
//
// Two planes, two credentials:
//   the ACCOUNT plane (/api/v1/account…, RFC-0031) — the person, before
//     and across organizations — takes the identity provider's id_token;
//   the TENANT plane (/api/v1/tenant…, namespaces, query) takes the
//     acting token for one organization.
// "Organization" is the console's word for a tenant.
import * as cache from './lib/cache'
import { clearHandoff } from './lib/plugins'
import { clearConnect } from './lib/pluginPeople'

const DIR = '' // same-origin; nginx proxies /api and /auth to the directory
const enc = encodeURIComponent

// Session state: the acting token + its claims persist for the tab
// (sessionStorage); the durable credential that minted it — an api key, a
// password, or an SSO id_token — stays in MEMORY only and is never stored
// anywhere (never localStorage). An id_token re-exchanges until it
// expires: then the directory refuses it and the session ends.
let TOKEN = sessionStorage.getItem('statefs_token') || ''
let CLAIMS = JSON.parse(sessionStorage.getItem('statefs_claims') || 'null')
let MEMBERSHIPS = JSON.parse(sessionStorage.getItem('statefs_memberships') || '[]')
// TOKEN_EXP: when the acting token expires (ms since the epoch), from the
// exchange's expires_in; 0 when unknown.
let TOKEN_EXP = Number(sessionStorage.getItem('statefs_token_exp')) || 0
let CREDENTIAL = null // { api_key } | { username, password } | { id_token }
let ID_TOKEN = '' // the provider's id_token, for the account plane; memory only
let ACCOUNT = null // the last account answer (email, organizations' names); memory only
const ENDED = new Set() // listeners told when the session ends on its own

// ROUND counts the times the session moved: a sign-in, a switch, a leave, a
// sign-out. A renewal of the token does not count. An answer that left in
// one round and arrives in another belongs to an organization the person is
// no longer in: it must not run there, and must not move the session back.
// ASKED counts what the person asked for: a sign-in, a switch, a leave, a
// sign-out. Only the answer to the last of them moves the session, in whatever
// order the answers come.
// SIGN_OUTS counts the sign-outs alone: an account answer still on its way,
// and the report of a stopped action, belong to the person who signed out.
let ROUND = 0
let ASKED = 0
let SIGN_OUTS = 0

if (CLAIMS && CLAIMS.tenant) cache.setScope(CLAIMS.tenant)

// LAST_TENANT: the organization this tab last acted in (kept across a
// leaveActing, dropped on sign-out). Entering another one drops a plugin
// install started in the first (lib/plugins.js clearHandoff).
let LAST_TENANT = (CLAIMS && CLAIMS.tenant) || ''

function remember(out, { renewal = false } = {}) {
  if (!renewal) ROUND++
  const tenant = (out.claims && out.claims.tenant) || out.tenant || ''
  if (LAST_TENANT && tenant && tenant !== LAST_TENANT) clearHandoff()
  if (tenant) LAST_TENANT = tenant
  TOKEN = out.token || ''
  TOKEN_EXP = out.expires_in > 0 ? Date.now() + out.expires_in * 1000 : 0
  sessionStorage.setItem('statefs_token_exp', String(TOKEN_EXP))
  CLAIMS = out.claims || null
  MEMBERSHIPS = out.memberships || []
  sessionStorage.setItem('statefs_token', TOKEN)
  sessionStorage.setItem('statefs_claims', JSON.stringify(CLAIMS))
  sessionStorage.setItem('statefs_memberships', JSON.stringify(MEMBERSHIPS))
  // The cache holds ONE organization: entering another drops the old.
  cache.setScope((CLAIMS && CLAIMS.tenant) || out.tenant || '')
}

// dropActing forgets the acting token (an organization was left) but
// keeps the person signed in with their id_token.
function dropActing() {
  ROUND++
  ASKED++
  TOKEN = ''; CLAIMS = null; MEMBERSHIPS = []; TOKEN_EXP = 0
  sessionStorage.removeItem('statefs_token')
  sessionStorage.removeItem('statefs_token_exp')
  sessionStorage.removeItem('statefs_claims')
  sessionStorage.removeItem('statefs_memberships')
  cache.setScope('')
}

// signOut forgets everything: tokens, credential, id_token, every cached
// read.
export function signOut() {
  dropActing()
  SIGN_OUTS++
  LAST_TENANT = ''
  clearHandoff()
  clearConnect() // a plugin's connect code belongs to the person who opened it
  CREDENTIAL = null; ID_TOKEN = ''; ACCOUNT = null
  sessionStorage.removeItem('statefs_join')
  cache.clear()
  forgetLayouts()
}

// forgetLayouts removes the identity graph's saved node positions (kgraph
// keeps them per organization in localStorage, keyed by member ids) —
// sign-out leaves nothing of an organization behind in the browser.
const LAYOUT_PREFIX = 'kgraph:positions:statefs:'
function forgetLayouts() {
  try {
    const keys = []
    for (let i = 0; i < localStorage.length; i++) {
      const k = localStorage.key(i)
      if (k && k.startsWith(LAYOUT_PREFIX)) keys.push(k)
    }
    keys.forEach((k) => localStorage.removeItem(k))
  } catch { /* storage unavailable: nothing was saved */ }
}

// onSessionEnd(fn): fn runs when a session ends without a sign-out (its
// credential no longer exchanges). Answers the unsubscribe.
export function onSessionEnd(fn) {
  ENDED.add(fn)
  return () => ENDED.delete(fn)
}

function endSession() {
  signOut()
  ENDED.forEach((fn) => fn())
}

export const session = {
  active: () => !!TOKEN,
  claims: () => CLAIMS || {},
  memberships: () => MEMBERSHIPS,
  tenant: () => (CLAIMS && CLAIMS.tenant) || '',
  username: () => (CLAIMS && CLAIMS.sub) || '',
  isAdmin: () => !!(CLAIMS && CLAIMS.is_admin),
  // canSetKinds: the directory lets only an administrator with "manage" set
  // the allowed kinds (RFC-0035). A credential can have fewer rights than
  // its seat, so the admin flag alone is not enough.
  canSetKinds: () => session.isAdmin() && (!Array.isArray(CLAIMS.caps) || CLAIMS.caps.includes('manage')),
  // canRead: the credential holds read (no caps listed means a full sign-in).
  // The access views need it, so an action that shows its result first does too.
  canRead: () => !Array.isArray(CLAIMS?.caps) || CLAIMS.caps.includes('read'),
  canSwitch: () => !!CREDENTIAL && MEMBERSHIPS.length > 1,
  // hasAccount: signed in through the identity provider — the account
  // screen (organizations, create, join) is open to this person.
  hasAccount: () => !!ID_TOKEN,
  // canEnter: a credential is held in memory, so another organization can
  // be entered without a new sign-in (it is gone after a page load).
  canEnter: () => !!CREDENTIAL || !!ID_TOKEN,
  idToken: () => ID_TOKEN,
  account: () => ACCOUNT,
  // displayName: who the person is, in words — the account's email when
  // the provider gave one, never the generated acct-… handle; the seat's
  // username otherwise (password and key sign-in).
  displayName: () => personName(ACCOUNT, (CLAIMS && CLAIMS.sub) || ''),
  // orgName: an organization's display name from the account answer (the
  // tenant record a seat reads carries only the slug).
  orgName: (slug) => ((ACCOUNT && ACCOUNT.tenants) || []).find((t) => t.slug === slug)?.display_name || slug,
}

// setIdToken keeps the provider's id_token in memory for the account
// plane (sign-in through SSO).
export function setIdToken(t) { ID_TOKEN = t || '' }

// adoptIdTokenExchange takes the acting token the directory already
// minted while redeeming the SSO code (POST /auth/oidc/code answers what
// /auth/token answers), as if the id_token had been exchanged here.
export function adoptIdTokenExchange(idToken, answer) {
  ASKED++
  ID_TOKEN = idToken || ''
  CREDENTIAL = { id_token: ID_TOKEN }
  remember(answer)
}

// accountRead asks for the account and remembers the answer (memory only) for
// names and organizations, unless the person signed out in between: the next
// person must not see the names of the last one.
async function accountRead(method, path, body) {
  const signOuts = SIGN_OUTS
  const a = await accountCall(method, path, body)
  if (a && signOuts === SIGN_OUTS) ACCOUNT = a
  return a
}

// personName: who a person is, in words, from the account answer — the
// email when the provider gave one; the generated handle (acct-…) or the
// provider's subject only when there is no email; `fallback` without an
// account. One rule for the account screen, the top bar and the status bar.
export function personName(account, fallback = '') {
  if (!account) return fallback
  return account.email || account.username || account.subject || fallback
}

// ChooseTenant is thrown by the exchange when the identity belongs to
// several tenants and none was named — the sign-in screen offers the list.
export class ChooseTenant extends Error {
  constructor(memberships) { super('choose an organization'); this.memberships = memberships }
}

// ApiError carries the HTTP status and the server's error code; callers
// branch on `code`, never on the message. `signup` is the sign-up policy a
// 403 signup_closed names ('closed' or 'invite'), '' otherwise.
export class ApiError extends Error {
  constructor(message, status, code, signup) { super(message); this.status = status; this.code = code || ''; this.signup = signup || '' }
}

async function jsonOrThrow(res) {
  let data = null
  try { data = await res.json() } catch { /* empty */ }
  if (!res.ok) throw new ApiError((data && data.error) || `HTTP ${res.status}`, res.status, data && data.code, data && data.signup)
  return data
}

// orgChanged: the session moved while a request was on its way. A 401 means
// the request did not run, so nothing was done in either organization.
const orgChanged = () => new ApiError('The organization changed or the session ended, so this did not run.', 0, 'org_changed')

// movedAway: the call was refused here because the session moved, or because
// the person asked for another organization after it. A server that answers
// the same code has an HTTP status.
export const movedAway = (e) => e instanceof ApiError && e.code === 'org_changed' && e.status === 0

// exchange presents a credential at /auth/token for a tenant. The answer is
// kept only if nothing overtook it: any move of the session for a renewal,
// anything the person asked for later for the rest.
async function exchange(credential, tenant, { renewal = false } = {}) {
  const round = ROUND
  const ask = renewal ? ASKED : ++ASKED
  const res = await fetch(DIR + '/auth/token', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...credential, tenant: tenant || undefined }),
  })
  let data = null
  try { data = await res.json() } catch { /* empty */ }
  if (renewal ? round !== ROUND : ask !== ASKED) throw orgChanged()
  // The credential is not kept yet: a renewal of the session that is open now
  // must not present it. The sign-in screen holds it until the person chooses.
  if (res.status === 400 && data && data.memberships) throw new ChooseTenant(data.memberships)
  if (!res.ok) throw new ApiError((data && data.error) || `HTTP ${res.status}`, res.status, data && data.code, data && data.signup)
  CREDENTIAL = credential
  remember(data, { renewal })
  return data
}

// noSeat: a signed-in person with no organization yet (RFC-0031).
export const noSeat = (e) => e && e.status === 403 && e.code === 'no_seat'

// refused: the directory itself turned the credential down (it is no
// longer valid: an expired id_token, a revoked key, a changed password).
const refused = (e) => e && (e.status === 401 || e.status === 403)

// authed performs a request with the acting token; on 401 it re-exchanges
// the in-memory credential ONCE (an api-key session outlives its 15m
// token) and retries. The session ends only when there is no credential or
// /auth/token refuses it (401/403); any other failure of the re-exchange
// (the network, a 429, a 5xx) is thrown and the session kept.
//
// A request stays in the organization it started in. If the person moved
// before the 401 or before the new token came, it is not sent again, and it
// does not end the session they are in now (code "org_changed"). With no
// organization open there is nothing to renew: a renewal with no tenant
// would enter one by itself.
//
// A foreign service (a plugin) is different: its 401 is its own answer
// (the token is not one it accepts for that call), so the credential is
// presented again only when the acting token is within a minute of its
// expiry, the one 401 a fresh token can fix. Otherwise the plugin's error
// is shown as it answered.
const EXPIRY_SLACK_MS = 60 * 1000
const expiresSoon = () => TOKEN_EXP > 0 && TOKEN_EXP - Date.now() <= EXPIRY_SLACK_MS

async function authed(url, init = {}, { foreign = false } = {}) {
  const round = ROUND
  const org = session.tenant()
  const mustStay = () => { if (round !== ROUND || !org) throw orgChanged() }
  const run = (token) => fetch(url, { ...init, headers: { ...(init.headers || {}), Authorization: 'Bearer ' + token } })
  let res = await run(TOKEN)
  if (res.status === 401) mustStay()
  if (res.status === 401 && CREDENTIAL && (!foreign || expiresSoon())) {
    // The token of this renewal, not TOKEN: a switch that ends right after
    // the renewal has already put its own there.
    const token = await exchange(CREDENTIAL, org, { renewal: true }).then((out) => out.token, (e) => {
      if (refused(e)) return ''
      throw e
    })
    if (token) res = await run(token)
    if (res.status === 401) mustStay()
  }

  // A foreign service (a plugin) that refuses the token says so; that is
  // not the directory ending the session.
  if (res.status === 401 && foreign) return jsonOrThrow(res)
  if (res.status === 401) { endSession(); throw new ApiError('session expired — sign in again', 401, 'session_expired') }
  if (res.status === 204) return null
  return jsonOrThrow(res)
}

// plugin: calls to a plugin service (config.plugins). The description is
// public and takes no token; every other call carries the acting token as
// a Bearer, the one thing the plugin needs to know who is asking. A
// network failure answers an ApiError with code "network", never the
// browser's raw message.
const pluginUrl = (base, path) => base.replace(/\/$/, '') + path
const plugin = {
  describe: (base) => fetch(pluginUrl(base, '/v1/plugin'), { headers: { Accept: 'application/json' } }).then(jsonOrThrow, networkDown),
  call: (base, method, path, body) => authed(pluginUrl(base, path), {
    method, headers: { Accept: 'application/json', ...(body != null ? { 'Content-Type': 'application/json' } : {}) },
    body: body != null ? JSON.stringify(body) : undefined,
  }, { foreign: true }).catch((e) => { throw e instanceof ApiError ? e : networkDown(e) }),
}
function networkDown() { throw new ApiError('the plugin service could not be reached', 0, 'network') }

const get = (path) => authed(DIR + path, { headers: { Accept: 'application/json' } })
const send = (method, path, body) => authed(DIR + path, {
  method, headers: body != null ? { 'Content-Type': 'application/json' } : {},
  body: body != null ? JSON.stringify(body) : undefined,
})

// accountCall: the account plane, with the id_token. A refused id_token
// (401) has expired — the person signs in again.
async function accountCall(method, path, body) {
  if (!ID_TOKEN) throw new ApiError('sign in with your identity provider to manage organizations', 401, 'invalid_credentials')
  const res = await fetch(DIR + path, {
    method,
    headers: { Authorization: 'Bearer ' + ID_TOKEN, Accept: 'application/json', ...(body != null ? { 'Content-Type': 'application/json' } : {}) },
    body: body != null ? JSON.stringify(body) : undefined,
  })
  if (res.status === 204) return null
  return jsonOrThrow(res)
}

export const api = {
  plugin,
  // ── the exchange ──
  login: (username, password, tenant) => exchange({ username, password }, tenant),
  loginWithKey: (api_key, tenant) => exchange({ api_key }, tenant),
  // an id_token from "Sign in with SSO" (sso.js), exchanged exactly like a
  // password; the directory verifies it and seats the caller on first sight
  loginWithIdToken: (id_token, tenant) => exchange({ id_token }, tenant),
  // signIn: any of the credential shapes above ({username, password},
  // {api_key}, {id_token}); the sign-in screen re-presents a pending one
  // with the tenant the person chose
  signIn: (credential, tenant) => exchange(credential, tenant),
  // enter: into an organization with the credential already held (the
  // id_token, or the password/key the person signed in with)
  enter: (tenant) => exchange(CREDENTIAL || (ID_TOKEN ? { id_token: ID_TOKEN } : null), tenant),
  switchTenant: (tenant) => exchange(CREDENTIAL, tenant),
  // leaveActing: back to the account screen without signing out
  leaveActing: () => dropActing(),

  // ── the account plane (RFC-0031): id_token, never an acting token ──
  account: {
    get: () => accountRead('GET', '/api/v1/account'),
    // ensure: idempotent — creates the account on first sign-in
    ensure: () => accountRead('POST', '/api/v1/account', {}),
    createOrganization: (display_name, slug) => accountCall('POST', '/api/v1/account/tenants', slug ? { display_name, slug } : { display_name }),
    redeem: (token) => accountCall('POST', '/api/v1/account/invitations/redeem', { token }),
    leave: (slug) => accountCall('DELETE', '/api/v1/account/tenants/' + enc(slug)),
  },

  version: () => fetch(DIR + '/api/v1/version', { headers: { Accept: 'application/json' } }).then(jsonOrThrow),

  // ── namespaces: server-searched, paged (≤ page_cap per page); `owner`
  // (a membership id) narrows the page to what that seat created. `group`
  // (lib/groups.js) adds a class filter — `class` (one class) or
  // `unclassified` (none) — `counts` asks for every group's size and the
  // filtered total beside the page, and with `tags` q also finds tags ──
  async namespaces(q = '', limit = 100, offset = 0, owner = '', group = {}) {
    return get('/api/v1/cluster/namespaces?q=' + enc(q) + '&limit=' + limit + '&offset=' + offset + (owner ? '&owner=' + enc(owner) : '') +
      (group.class ? '&class=' + enc(group.class) : '') + (group.unclassified ? '&unclassified=true' : '') + (group.counts ? '&counts=true' : '') + (group.tags ? '&tags=true' : ''))
  },
  // namespacesWithScope: the newest namespaces whose scope holds every pair of
  // `scope` (AND). The directory filters, with its index on the scope; the
  // console never filters a page itself, because what it drops may hide what
  // the next page holds. The route has no offset, and it reads `scope` only
  // when q is absent.
  namespacesWithScope: (scope, limit = 100) => get('/api/v1/cluster/namespaces?scope=' + enc(JSON.stringify(scope)) + '&limit=' + limit),
  // trashedNamespaces: the deleted namespaces that can still be restored.
  trashedNamespaces: () => get('/api/v1/cluster/namespaces?deleted=true'),
  // restoreNamespace: out of the trash, until its last day (then 410).
  restoreNamespace: (ns) => send('POST', '/api/v1/cluster/namespaces/' + enc(ns) + '/restore'),
  namespaceMeta: (ns) => get('/api/v1/cluster/namespaces/' + enc(ns)),
  // createNamespace: the scope is built by lib/kinds.js (what the
  // namespace is for); the server takes any labels.
  createNamespace: (display_name, scope) => send('POST', '/api/v1/cluster/namespaces', { display_name, scope: scope || {} }),
  // enrich merges keys into the namespace's scope (description, tags…).
  enrichNamespace: (ns, scope) => send('PATCH', '/api/v1/cluster/namespaces/' + enc(ns), { scope }),
  // allowed kinds (RFC-0035, lib/allowedKinds.js): the two lists replace the
  // ones before; remove = no limits again. Administrators only.
  setAllowedKinds: (ns, { everyone, by_grant }) => send('PUT', '/api/v1/cluster/namespaces/' + enc(ns) + '/allowed-kinds', { everyone, by_grant }),
  removeAllowedKinds: (ns) => send('DELETE', '/api/v1/cluster/namespaces/' + enc(ns) + '/allowed-kinds'),
  deleteNamespace: (ns) => send('DELETE', '/api/v1/cluster/namespaces/' + enc(ns)),

  // ── indexes (cluster/pkg/api/indexmanage.go): the detail lists every
  // declared index with each member's state and progress; add, drop and
  // rebuild change one index (the owner or an admin); columns are what a
  // member reads from the namespace's newest block or rows ──
  namespaceIndexes: (ns) => get('/api/v1/cluster/namespaces/' + enc(ns) + '/indexes'),
  namespaceColumns: (ns) => get('/api/v1/cluster/namespaces/' + enc(ns) + '/columns'),
  addIndex: (ns, definition) => send('POST', '/api/v1/cluster/namespaces/' + enc(ns) + '/indexes', definition),
  dropIndex: (ns, name) => send('DELETE', '/api/v1/cluster/namespaces/' + enc(ns) + '/indexes/' + enc(name)),
  rebuildIndex: (ns, name) => send('POST', '/api/v1/cluster/namespaces/' + enc(ns) + '/indexes/' + enc(name) + '/rebuild'),

  // ── query ──
  queryEndpoint: () => get('/api/v1/query/endpoint'),
  // Through authed, not a bare fetch: the acting token is 15 minutes for
  // every credential now (SR-22), and an editor left open past that must
  // re-exchange silently on the 401 like every directory call does — not
  // fail the Run the user just clicked.
  query: (queryURL, namespace, sql) => authed(queryURL.replace(/\/$/, '') + '/api/v1/query', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ namespace, sql }),
  }),

  // ── the identity graph (RFC-0012): one read for the whole canvas ──
  graph: () => get('/api/v1/tenant/graph'),
  // live sessions, one page at a time (a member's sessions node)
  sessions: (membership = '', limit = 100, offset = 0) =>
    get('/api/v1/tenant/sessions?membership=' + enc(membership) + '&limit=' + limit + '&offset=' + offset),

  // ── access paths (RFC-0039 §6.3 Routes): every namespace a seat
  // reaches, or every seat that reaches a namespace, with each route. An
  // administrator with manage reads both; a seat reads its own; an owner
  // reads its namespaces. Anyone else gets 404, as for a route that is not
  // deployed: the section stays hidden either way.
  seatAccess: (username, cursor = '') =>
    get('/api/v1/tenant/access/seat?username=' + enc(username) + (cursor ? '&cursor=' + enc(cursor) : '')),
  // username narrows the namespace view to one seat (the grant window).
  namespaceAccess: (namespace, cursor = '', username = '') =>
    get('/api/v1/tenant/access/namespace?namespace=' + enc(namespace) + (cursor ? '&cursor=' + enc(cursor) : '') + (username ? '&username=' + enc(username) : '')),

  // ── tenant plane (admins) + self-service ──
  members: () => get('/api/v1/tenant/members'),
  addMember: (body) => send('POST', '/api/v1/tenant/members', body),
  setAdmin: (name, is_admin) => send('PATCH', '/api/v1/tenant/members/' + enc(name), { is_admin }),
  removeMember: (name) => send('DELETE', '/api/v1/tenant/members/' + enc(name)),
  resetPassword: (name, password) => send('POST', '/api/v1/tenant/members/' + enc(name) + '/password', { password }),
  authenticators: (username) => get('/api/v1/tenant/authenticators' + (username ? '?username=' + enc(username) : '')),
  addAuthenticator: (body) => send('POST', '/api/v1/tenant/authenticators', body),
  revokeAuthenticator: (id, username) =>
    send('DELETE', '/api/v1/tenant/authenticators/' + enc(id) + (username ? '?username=' + enc(username) : '')),
  // generate_passphrase asks the server for the §1a second secret — a
  // six-word phrase answered ONCE, beside the URL, never stored in clear.
  enrollToken: (username, caps, generate_passphrase) =>
    send('POST', '/api/v1/tenant/enroll-tokens', { username, caps, generate_passphrase }),
  // revokeEnrollToken: an unused enrollment URL (or its token) dies now.
  revokeEnrollToken: (token) => send('POST', '/api/v1/tenant/enroll-tokens/revoke', { token }),
  // agent invitations (policy-bound enrollment, in_ tokens): list + revoke
  agentInvitations: () => get('/api/v1/tenant/invitations'),
  revokeAgentInvitation: (id) => send('DELETE', '/api/v1/tenant/invitations/' + enc(id)),
  // the grants the caller may see (admin: all; owner: on what they own),
  // narrowed server-side to one namespace and/or one member
  grants: (namespace = '', username = '') =>
    get('/api/v1/tenant/grants' + (namespace || username ? '?namespace=' + enc(namespace) + '&username=' + enc(username) : '')),
  // `kinds` (RFC-0035): not given = the directory keeps the kinds that the
  // grant has; [] removes them. Only an administrator may send the field,
  // and only with write: a read grant never has kinds.
  addGrant: (username, namespace, access, kinds) => send('POST', '/api/v1/tenant/grants', { username, namespace, access, ...(kinds ? { kinds } : {}) }),
  revokeGrant: (username, namespace) =>
    send('DELETE', '/api/v1/tenant/grants?username=' + enc(username) + '&namespace=' + enc(namespace)),

  // ── teams (RFC-0039 §6.3 Routes): a set of seats that share grants. An
  // administrator with "manage" changes them; any other seat reads its own
  // teams. A directory with no teams answers 404 on all of these. ──
  teams: () => get('/api/v1/tenant/teams'),
  addTeam: (name) => send('POST', '/api/v1/tenant/teams', { name }),
  renameTeam: (name, to) => send('PATCH', '/api/v1/tenant/teams/' + enc(name), { name: to }),
  removeTeam: (name) => send('DELETE', '/api/v1/tenant/teams/' + enc(name)),
  addTeamSeat: (name, username) => send('PUT', '/api/v1/tenant/teams/' + enc(name) + '/members/' + enc(username)),
  removeTeamSeat: (name, username) => send('DELETE', '/api/v1/tenant/teams/' + enc(name) + '/members/' + enc(username)),
  // `kinds`: as on addGrant. The owner of a namespace sets no kinds.
  setTeamGrant: (name, namespace, access, kinds) =>
    send('PUT', '/api/v1/tenant/teams/' + enc(name) + '/grants', { namespace, access, ...(kinds ? { kinds } : {}) }),
  removeTeamGrant: (name, namespace) =>
    send('DELETE', '/api/v1/tenant/teams/' + enc(name) + '/grants?namespace=' + enc(namespace)),

  // ── person invitations (RFC-0031; tenant admins): a link that seats
  // whoever signs in with it. The raw token comes back ONCE. ──
  personInvitations: () => get('/api/v1/tenant/person-invitations'),
  createPersonInvitation: (body) => send('POST', '/api/v1/tenant/person-invitations', body),
  revokePersonInvitation: (id) => send('DELETE', '/api/v1/tenant/person-invitations/' + enc(id)),
}

// joinLink builds the invitation link the person sends: the token rides
// in the FRAGMENT, so it never reaches a server's access log.
export const joinLink = (token, origin = window.location.origin) => `${origin}/join#${token}`

// sessionRound: the round of the session now. A screen that keeps it can tell
// later if the person moved since, before the screen itself goes.
export const sessionRound = () => ROUND

// noAnswer: the request left and the server's own answer did not come (the
// connection, or a proxy that gave up), so what it asked for can be done.
const noAnswer = (e) => !(e instanceof ApiError) || [0, 502, 504].includes(e.status)

// boundApi: the same client, held to the organization of this moment, for an
// action of many steps (lib/oneOrg.js). After any move of the session it
// refuses every call. The check and the read of the token are one
// synchronous run, so no switch can end between them.
//   onDone(method, args, answer)  after each call that succeeded
//   onLost(method, args)          after each call whose result is not known
// Answers { api, stay, stopped, samePerson }: stay() refuses like a call, for
// a step that is no call; stopped() is true once something was refused for a
// move; samePerson() is false after a sign-out.
export function boundApi({ onDone = () => {}, onLost = () => {} } = {}) {
  const round = ROUND
  const signOuts = SIGN_OUTS
  let refusedOne = false
  const stay = () => { if (round !== ROUND) { refusedOne = true; throw orgChanged() } }
  const hold = (method, fn) => async (...args) => {
    try {
      stay()
      const out = await fn(...args)
      onDone(method, args, out)
      return out
    } catch (e) {
      if (movedAway(e)) refusedOne = true
      else if (noAnswer(e)) onLost(method, args)
      throw e
    }
  }
  const holdAll = (calls, prefix = '') => Object.fromEntries(Object.entries(calls).map(([k, v]) => [k, typeof v === 'function' ? hold(prefix + k, v) : holdAll(v, prefix + k + '.')]))
  return { api: holdAll(api), stay, stopped: () => refusedOne, samePerson: () => signOuts === SIGN_OUTS }
}
