#!/usr/bin/env node
// mock/server.mjs — a DEV-ONLY fake of the directory for the user console,
// for screenshots and click-throughs without a cluster (the same idea as
// ui/mock/server.mjs). Plain node:http, no dependency, never bundled.
// Wire it to Vite's dev proxy: CLUSTER_PROXY=http://localhost:9100.
//
// Not a store and not a security boundary: everything lives in memory and
// resets on restart, an SSO id_token is DECODED, never verified. It is
// faithful where the console's behaviour depends on it: the routes and
// shapes of the account contract (RFC-0031), the error codes, and the
// TENANT WALL — every tenant-plane answer comes from the acting token's
// own tenant, so an organization switch that leaked would show.
//
//   password sign-in: alice/demo (admin of acme + lab), bob/demo (acme)
//                     dana/demo sits only in an APPLICATION's tenant
//                     (app-made): 403 application_tenant, as the
//                     directory refuses a password or key there
//   any SSO subject:  an account; with no organization → no_seat
//   MOCK_SIGNUP:      open (default), invite or closed — a NEW subject's
//                     account under invite comes only from redeeming an
//                     invitation; every other account route answers 403
//                     signup_closed with the policy
//   MOCK_CLUSTERS:    the "Clusters" entry, off (default) or soon
//   MOCK_PLUGINS:     plugin service URLs, comma separated (the Plugins
//                     section; mock/plugin.mjs is a fake one). Default none.
//   MOCK_REFUSE_CREDENTIALS: identity_provider_session or
//                     identity_provider_only — every API key and public
//                     key mint answers that 403, as the directory does for
//                     a sign-in through the identity provider (RFC-0034)
//   MOCK_OIDC_ISSUER:  the SSO issuer (the local-development IdP, say);
//                     POST /auth/oidc/code redeems its codes at its
//                     token endpoint from this process, as the directory
//                     does, and answers /auth/token's shape + id_token
import http from 'node:http'
import crypto from 'node:crypto'

const PORT = Number(process.env.MOCK_PORT || 9100)
const SIGNUP = process.env.MOCK_SIGNUP || 'open'
const now = Date.now()
const ago = (h) => new Date(now - h * 3600e3).toISOString()
const ahead = (h) => new Date(now + h * 3600e3).toISOString()
const uid = () => crypto.randomUUID()

// ---- fixtures ----------------------------------------------------------

const tenants = new Map() // slug -> {id, slug, display_name, created_at}
const identities = new Map() // username -> {id, username, kind, created_at, password?, subject?, email?}
const memberships = [] // {id, identity_id, username, kind, tenant_id, tenant, is_admin, created_at}
const authenticators = [] // {id, identity_id, username, kind, caps, label, created_at, ...}
const grants = [] // {membership_id, username, namespace, access, kinds, created_at}
const namespaces = [] // {namespace, tenant, display_name, scope, owner_membership_id, pinned_at, node_id}
const personInvites = [] // {id, tenant, token, email, is_admin, uses_left, uses_total, expires_at, created_at, revoked_at, created_by}
const agentInvites = []
const tokens = new Map() // token -> {identity, tenant, jti, issued_at, expires_at, authenticator_id, kind}
const accountTenants = new Map() // subject -> [{slug, created_by_me}]

function tenant(slug, display_name, h) {
  const t = { id: uid(), slug, display_name, created_at: ago(h) }
  tenants.set(slug, t)
  return t
}
function identity(username, kind = 'person', extra = {}) {
  const i = { id: uid(), username, kind, created_at: ago(500), ...extra }
  identities.set(username, i)
  return i
}
// facts: an identity's display facts as the directory returns them on a
// membership (RFC-0031: from the provider's verified id_token).
function facts(i) {
  const out = {}
  for (const k of ['email', 'given_name', 'family_name', 'provider_username', 'sponsor']) if (i[k]) out[k] = i[k]
  const full = [i.given_name, i.family_name].filter(Boolean).join(' ')
  if (full) out.display_name = full
  return out
}

function seat(slug, username, is_admin = false, h = 300) {
  const i = identities.get(username)
  const t = tenants.get(slug)
  const m = { id: uid(), identity_id: i.id, username, kind: i.kind, tenant_id: t.id, tenant: slug, is_admin, created_at: ago(h), ...facts(i) }
  memberships.push(m)
  return m
}
function cred(username, kind, label, caps, extra = {}) {
  const i = identities.get(username)
  const a = { id: uid(), identity_id: i.id, username, kind, alg: kind === 'public_key' ? 'ed25519' : '', caps, label, created_at: ago(200), last_used_at: ago(3), ...extra }
  if (kind === 'api_key') a.key_prefix = 'sk_' + crypto.randomBytes(3).toString('hex')
  authenticators.push(a)
  return a
}
function ns(slug, display_name, owner, tags = [], h = 100) {
  const n = { namespace: uid(), tenant: slug, display_name, scope: { tags, description: '' }, owner_membership_id: owner.id, pinned_at: ago(h), node_id: 'group-a', durability: 'async' }
  namespaces.push(n)
  return n
}

tenant('acme', 'Acme Research', 2000)
tenant('lab', 'Signal Lab', 900)
identity('alice', 'person', { password: 'demo', email: 'alice@acme.example', given_name: 'Alice', family_name: 'Moreau' })
identity('bob', 'person', { password: 'demo', email: 'bob@acme.example' })
identity('carol', 'person', { password: 'demo' })
identity('ingest', 'service')
identity('nightly-etl', 'service')
identity('scout', 'agent', { sponsor: 'alice' })
identity('lab-bot', 'agent')
identity('coder', 'agent', { sponsor: 'alice' })
identity('slack-gateway', 'service')
const aAlice = seat('acme', 'alice', true)
const aBob = seat('acme', 'bob')
const aCarol = seat('acme', 'carol')
const aIngest = seat('acme', 'ingest')
seat('acme', 'nightly-etl')
seat('acme', 'scout')
const aCoder = seat('acme', 'coder')
const aGateway = seat('acme', 'slack-gateway')
const lAlice = seat('lab', 'alice', true)
seat('lab', 'lab-bot')
tenant('app-made', 'Made by an application', 100).application = true
identity('dana', 'person', { password: 'demo' })
seat('app-made', 'dana')
for (const u of ['alice', 'bob', 'carol']) cred(u, 'password', '', [])
cred('alice', 'api_key', 'notebooks', ['read', 'write', 'own'], { expires_at: ahead(24 * 60) })
cred('bob', 'api_key', 'pipelines', ['read', 'write'])
cred('ingest', 'public_key', 'ingest-host-1', ['read', 'write'])
cred('ingest', 'api_key', 'old', ['read'], { expires_at: ago(48) })
cred('nightly-etl', 'api_key', 'cron', ['read', 'write'])
cred('scout', 'public_key', 'laptop', ['read'])
cred('lab-bot', 'api_key', 'lab', ['read', 'write'])
const nTrades = ns('acme', 'Trades 2026', aAlice, ['finance', 'daily'], 30)
const nEvents = ns('acme', 'Clickstream', aBob, ['web'], 60)
ns('acme', 'Sensor readings', aIngest, ['iot'], 90)
ns('acme', 'Experiments', aCarol, [], 120)
// Shared channels (conversations a chat product labels shared), for the Plugins page's channel picker.
for (const [i, name] of ['support', 'design-review', 'release-notes'].entries()) {
  const n = ns('acme', name, aAlice, [], 40 + i)
  n.scope = { kind: 'conversation', mode: 'shared', name, class: ['shared'] }
}
// Allowed kinds (RFC-0035): "release-notes" has limits. coder has one of the
// by_grant kinds, and one that is not in the list now (no effect). "bob-talk"
// belongs to a member who is not an administrator, and has limits too.
const LIMITS = () => ({
  everyone: ['post.comment', 'post.question', 'post.answer', 'post.status', 'post.report', 'post.artifact', 'post.request', 'post.claim', 'post.move', 'post.close'],
  by_grant: ['post.ask_approval', 'post.ask_merge', 'post.ask_release', 'post.instruct', 'post.decision', 'post.deploy'],
})
const grant = (m, n, access, kinds = []) => grants.push({ membership_id: m.id, username: m.username, namespace: n.namespace, access, kinds, created_at: ago(8) })
const nRelease = namespaces.find((n) => n.display_name === 'release-notes')
nRelease.allowed_kinds = LIMITS()
grant(aCoder, nRelease, 'write', ['post.ask_merge', 'post.ask_delete'])
grant(aGateway, nRelease, 'write', ['post.instruct', 'post.decision'])
grant(aBob, nRelease, 'write')
grant(aCarol, nRelease, 'read')
const nBobTalk = ns('acme', 'bob-talk', aBob, [], 39)
nBobTalk.scope = { kind: 'conversation', mode: 'shared', name: 'bob-talk', class: ['shared'] }
nBobTalk.allowed_kinds = LIMITS()
grant(aCoder, nBobTalk, 'write', ['post.ask_merge'])
const nSupport = namespaces.find((n) => n.display_name === 'support')
grant(aCoder, nSupport, 'write')
grant(aBob, nSupport, 'write')
for (let i = 0; i < 40; i++) ns('acme', `batch-${String(i).padStart(3, '0')}`, aIngest, ['batch'], 200 + i)
ns('lab', 'LAB-ONLY spectra', lAlice, ['lab'], 10)
ns('lab', 'LAB-ONLY runs', lAlice, ['lab'], 20)
// Namespace groups (lib/groups.js): lab holds the PR's example — three
// channels a chat product labels shared, twelve agent session records it
// labels private + session, and the two raw data namespaces above (no
// class at all), so Shared 3 · Private 12 · Data 2 · All 17 · Session 12.
for (const [i, name] of ['general', 'design-review', 'product proposals'].entries()) {
  const n = ns('lab', name, lAlice, [], 5 + i)
  n.scope = { kind: 'conversation', mode: 'shared', name, class: ['shared'] }
}
for (let i = 1; i <= 12; i++) {
  const n = ns('lab', `session ${String(i).padStart(2, '0')} · lab-bot`, lAlice, [], 1 + i / 4)
  n.scope = { kind: 'conversation', mode: 'agent', class: ['private', 'session'] }
}
grants.push({ membership_id: aBob.id, username: 'bob', namespace: nTrades.namespace, access: 'read', kinds: [], created_at: ago(20) })
grants.push({ membership_id: aCarol.id, username: 'carol', namespace: nTrades.namespace, access: 'write', kinds: [], created_at: ago(18) })
grants.push({ membership_id: aCarol.id, username: 'carol', namespace: nEvents.namespace, access: 'read', kinds: [], created_at: ago(10) })
// Teams (RFC-0039). The console reads this list. The rows are not copied
// into GET /tenant/grants or the graph. The grant is on Trades 2026, so
// the kinds screenshots (release-notes, support) stay as they are.
const teams = [{
  tenant: 'acme', name: 'reviewers', created_at: ago(12),
  seats: ['carol', 'coder'],
  grants: [{ namespace: nTrades.namespace, access: 'write', kinds: [] }],
}]
const byC = (a, b) => (a < b ? -1 : a > b ? 1 : 0)
function teamView(t) {
  const seats = [...t.seats].sort(byC)
  const grants = [...t.grants].sort((a, b) => byC(a.namespace, b.namespace))
    .map((g) => ({ namespace: g.namespace, access: g.access, kinds: g.kinds ? [...g.kinds] : [] }))
  return { name: t.name, created_at: t.created_at, seat_count: seats.length, grant_count: grants.length, seats, grants }
}
function teamGrantNames(m, namespace) {
  if (!m || !namespace) return []
  return teams
    .filter((t) => t.tenant === m.tenant && t.seats.includes(m.username) && t.grants.some((g) => g.namespace === namespace))
    .map((t) => t.name)
    .sort(byC)
}
function directOverTeamText(names) {
  const lead = 'only an administrator with manage can change this grant. '
  if (names.length === 1) return lead + 'The team ' + names[0] + ' grants this namespace.'
  return lead + 'The teams ' + names.join(', ') + ' grant this namespace.'
}
const MANAGE_ONLY = 'only an administrator with manage can do this'
const validTeamName = (name) => name !== '' && name !== 'direct'
personInvites.push({ id: uid(), tenant: 'acme', token: 'pi_seed1', email: 'dana@example.com', is_admin: false, uses_left: 1, uses_total: 1, expires_at: ahead(100), created_at: ago(5), revoked_at: null, created_by: 'alice' })
personInvites.push({ id: uid(), tenant: 'acme', token: 'pi_seed2', email: '', is_admin: false, uses_left: 3, uses_total: 5, expires_at: ahead(48), created_at: ago(30), revoked_at: null, created_by: 'alice' })
personInvites.push({ id: uid(), tenant: 'acme', token: 'pi_seed3', email: 'ed@example.com', is_admin: true, uses_left: 1, uses_total: 1, expires_at: ago(2), created_at: ago(200), revoked_at: null, created_by: 'alice' })
agentInvites.push({ id: uid(), tenant: 'acme', kind: 'agent', caps: ['read', 'write'], name_prefix: 'scout', uses_left: -1, uses_total: -1, created_identities: 4, live_identities: 2, created_at: ago(70), expires_at: ahead(400) })

// ---- helpers -----------------------------------------------------------

const json = (res, status, body) => {
  res.writeHead(status, { 'Content-Type': 'application/json', 'Access-Control-Allow-Origin': '*', 'Access-Control-Allow-Headers': 'Authorization, Content-Type' })
  res.end(body === undefined ? '' : JSON.stringify(body))
}
const fail = (res, status, code, error = code) => json(res, status, { error, code })
const readBody = (req) => new Promise((ok) => { let s = ''; req.on('data', (c) => { s += c }); req.on('end', () => { try { ok(s ? JSON.parse(s) : {}) } catch { ok(null) } }) })
const bearer = (req) => (req.headers.authorization || '').replace(/^Bearer /, '')

function decodeIdToken(t) {
  try {
    const c = JSON.parse(Buffer.from(t.split('.')[1], 'base64url').toString())
    if (!c.sub || (c.exp && c.exp * 1000 < Date.now())) return null
    return c
  } catch { return null }
}

// The account identity for an SSO subject (created by ensure).
const accountName = (c) => 'acct-' + String(c.email || c.sub).toLowerCase().replace(/[^a-z0-9]+/g, '-').slice(0, 40)

function accountOf(c) {
  const username = accountName(c)
  const i = identities.get(username)
  const seats = i ? memberships.filter((m) => m.identity_id === i.id) : []
  const mine = accountTenants.get(c.sub) || []
  const used = mine.length
  return {
    issuer: c.iss || 'http://127.0.0.1:5556', subject: c.sub, email: c.email || '', email_verified: c.email_verified !== false, signup: SIGNUP,
    exists: !!i, username: i ? username : '',
    tenants: seats.map((m) => ({ slug: m.tenant, display_name: tenants.get(m.tenant).display_name, is_admin: m.is_admin, created_by_me: mine.some((x) => x === m.tenant) })),
    mapped_tenants: [], can_create: (!!i || SIGNUP === 'open') && used < 3, quota: { used, limit: 3 },
  }
}

function ensureAccount(c) {
  const username = accountName(c)
  if (!identities.has(username)) identity(username, 'person', { subject: c.sub, email: c.email || '' })
  return identities.get(username)
}

function mint(i, m, kind, authenticator_id) {
  const token = 'tok_' + crypto.randomBytes(12).toString('hex')
  const jti = uid()
  tokens.set(token, { identity: i, membership: m, tenant: m.tenant, jti, issued_at: new Date().toISOString(), expires_at: ahead(0.25), authenticator_id, kind })
  return token
}

// actor: the acting token's identity + seat; everything tenant-plane is
// read from THIS tenant only.
function actor(req, res) {
  const t = tokens.get(bearer(req))
  if (!t) { fail(res, 401, 'invalid_credentials', 'unauthorized'); return null }
  return t
}

const KINDS_ADMIN_ONLY = 'only a tenant administrator or the operator may set allowed kinds'
let kindsFail = Number(process.env.MOCK_KINDS_FAIL || 0)
function kindsError(kinds) {
  if (kinds.length > 32) return `${kinds.length} kinds is too many: the limit is 32`
  const bad = kinds.find((k) => !/^[A-Za-z0-9._:/-]{1,64}$/.test(k))
  if (bad !== undefined) return `the kind "${bad}" has a character that is not allowed`
  return new Set(kinds).size === kinds.length ? '' : 'a kind is there two times'
}

const inTenant = (slug) => memberships.filter((m) => m.tenant === slug)
const credsOf = (identityId) => authenticators.filter((a) => a.identity_id === identityId)

// ---- the exchange ------------------------------------------------------

// tokenAnswer is /auth/token's answer for a body, as [status, body]: the
// one exchange both /auth/token and /auth/oidc/code answer from.
function tokenAnswer(b) {
  const refuse = (status, code, error = code) => [status, { error, code }]
  let i = null
  let kind = 'password'
  if (!b) return refuse(400, 'invalid_request', 'bad request')
  if (b.username) { i = identities.get(b.username); if (!i || i.password !== b.password) return refuse(401, 'invalid_credentials', 'invalid credentials') }
  else if (b.api_key) return refuse(401, 'invalid_credentials', 'invalid credentials')
  else if (b.id_token) {
    const c = decodeIdToken(b.id_token)
    if (!c) return refuse(401, 'invalid_credentials', 'invalid credentials')
    i = identities.get(accountName(c)); kind = 'jwt'
    if (!i) return refuse(403, 'no_seat', 'no organization')
  } else return refuse(400, 'invalid_request', 'bad request')
  const seats = memberships.filter((m) => m.identity_id === i.id)
  if (seats.length === 0) return refuse(403, 'no_seat', 'no organization')
  const m = b.tenant ? seats.find((s) => s.tenant === b.tenant) : seats.length === 1 ? seats[0] : null
  if (!b.tenant && !m) return [400, { error: 'choose a tenant', memberships: seats.map((s) => s.tenant) }]
  if (!m) return refuse(403, 'not_a_member', 'not a member of that tenant')
  if (kind === 'password' && tenants.get(m.tenant)?.application) return refuse(403, 'application_tenant', 'this tenant is managed by an application; sign in through the application')
  const token = mint(i, m, kind, credsOf(i.id).find((a) => a.kind === 'password')?.id)
  return [200, { token, expires_in: 900, tenant: m.tenant, memberships: seats.map((s) => s.tenant), claims: { sub: i.username, tenant: m.tenant, membership: m.id, is_admin: m.is_admin, kind: i.kind, caps: ['read', 'write', 'own', 'manage'] } }]
}

// redeemCode posts the code to the issuer's token endpoint (from its
// discovery document) server to server: { id_token } or, refused,
// { status, body } in the directory's shapes. The provider's access and
// refresh tokens are dropped here.
async function redeemCode(b) {
  try {
    const doc = await (await fetch(b.issuer.replace(/\/$/, '') + '/.well-known/openid-configuration')).json()
    const res = await fetch(doc.token_endpoint, {
      method: 'POST', headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams({ grant_type: 'authorization_code', code: b.code, code_verifier: b.code_verifier, redirect_uri: b.redirect_uri, client_id: b.client_id }),
    })
    const out = await res.json().catch(() => ({}))
    if (res.status >= 400 && res.status < 500) return { status: 401, body: { error: 'the identity provider refused the code', code: 'oidc_code_rejected', provider_error: out.error || '' } }
    if (!res.ok || !out.id_token) return { status: 502, body: { error: 'unavailable', code: 'oidc_provider_unavailable' } }
    return { id_token: out.id_token }
  } catch {
    return { status: 502, body: { error: 'unavailable', code: 'oidc_provider_unavailable' } }
  }
}

// teamRoute answers the tenant team routes. true means the response is
// written. An administrator stands in for an administrator with manage.
// The owner of a namespace may set or remove a team grant with no kinds.
async function teamRoute(req, res, { p, M, url, T, me, admin }) {
  const listPath = p === '/api/v1/tenant/teams'
  const one = /^\/api\/v1\/tenant\/teams\/([^/]+)$/.exec(p)
  const member = /^\/api\/v1\/tenant\/teams\/([^/]+)\/members\/([^/]+)$/.exec(p)
  const grantPath = /^\/api\/v1\/tenant\/teams\/([^/]+)\/grants$/.exec(p)
  if (!listPath && !one && !member && !grantPath) return false
  const deny = (status, error) => { json(res, status, { error }); return true }
  const findTeam = (name) => teams.find((t) => t.tenant === T && t.name === name)
  if (listPath && M === 'GET') {
    const rows = teams.filter((t) => t.tenant === T && (admin || t.seats.includes(me.username))).sort((a, b) => byC(a.name, b.name))
    json(res, 200, { teams: rows.map(teamView) })
    return true
  }
  if (listPath && M === 'POST') {
    if (!admin) return deny(403, MANAGE_ONLY)
    const b = await readBody(req)
    if (!b || typeof b.name !== 'string') return deny(400, 'body must be {name}')
    if (!validTeamName(b.name)) return deny(400, 'team name is empty or direct')
    if (teams.some((t) => t.tenant === T && t.name === b.name)) return deny(409, 'team name already exists')
    const t = { tenant: T, name: b.name, created_at: new Date().toISOString(), seats: [], grants: [] }
    teams.push(t)
    json(res, 200, { team: teamView(t) })
    return true
  }
  if (one && (M === 'PATCH' || M === 'DELETE')) {
    if (!admin) return deny(403, MANAGE_ONLY)
    const name = decodeURIComponent(one[1])
    if (M === 'PATCH') {
      const b = await readBody(req)
      if (!b || typeof b.name !== 'string') return deny(400, 'body must be {name}')
      if (!validTeamName(name) || !validTeamName(b.name)) return deny(400, 'team name is empty or direct')
      const t = findTeam(name)
      if (!t) return deny(404, 'team not found')
      if (b.name !== name && teams.some((x) => x.tenant === T && x.name === b.name)) return deny(409, 'team name already exists')
      t.name = b.name
      json(res, 200, { name: b.name })
      return true
    }
    const t = findTeam(name)
    if (!t) return deny(404, 'team not found')
    teams.splice(teams.indexOf(t), 1)
    json(res, 200, { deleted: name })
    return true
  }
  if (member && (M === 'PUT' || M === 'DELETE')) {
    const name = decodeURIComponent(member[1])
    const username = decodeURIComponent(member[2])
    if (!identities.has(username)) return deny(404, 'unknown identity')
    const seat = inTenant(T).find((m) => m.username === username)
    if (!seat) return deny(404, 'not a member of this tenant')
    if (seat.id === me.id) return deny(403, 'a seat cannot change its own membership')
    if (!admin) return deny(403, MANAGE_ONLY)
    if (M === 'PUT' && !validTeamName(name)) return deny(400, 'team name is empty or direct')
    const t = findTeam(name)
    if (!t) return deny(404, 'team not found')
    if (M === 'PUT') {
      if (!t.seats.includes(username)) t.seats.push(username)
      json(res, 200, { team: name, username })
      return true
    }
    if (!t.seats.includes(username)) return deny(404, 'seat is not on this team')
    t.seats = t.seats.filter((u) => u !== username)
    json(res, 200, { team: name, username })
    return true
  }
  if (grantPath && M === 'DELETE') {
    const name = decodeURIComponent(grantPath[1])
    const ns = url.searchParams.get('namespace') || ''
    if (!ns) return deny(400, 'namespace is required')
    if (!admin) {
      const n = namespaces.find((x) => x.namespace === ns && x.tenant === T)
      if (!n) return deny(404, 'namespace not in this tenant')
      if (n.owner_membership_id !== me.id) return deny(403, MANAGE_ONLY)
    }
    const t = findTeam(name)
    if (!t) return deny(404, 'team not found')
    const k = t.grants.findIndex((g) => g.namespace === ns)
    if (k < 0) return deny(404, 'team grant not found')
    t.grants.splice(k, 1)
    json(res, 200, { team: name, namespace: ns })
    return true
  }
  if (grantPath && M === 'PUT') {
    const name = decodeURIComponent(grantPath[1])
    const b = await readBody(req)
    if (!b || !b.namespace) return deny(400, 'body must be {namespace, access, kinds?}')
    if (b.access !== 'read' && b.access !== 'write') return deny(400, 'access must be read or write')
    const kindsPresent = Object.prototype.hasOwnProperty.call(b, 'kinds')
    if (kindsPresent) {
      if (!admin) return deny(403, MANAGE_ONLY)
      if (!Array.isArray(b.kinds)) return deny(400, 'body must be {namespace, access, kinds?}')
      if (b.access !== 'write' && b.kinds.length > 0) return deny(400, 'kinds need access write: a read grant has no kinds')
      const bad = kindsError(b.kinds)
      if (bad) return deny(400, bad)
    } else if (!admin) {
      const owned = namespaces.find((x) => x.namespace === b.namespace && x.tenant === T)
      if (!owned) return deny(404, 'namespace not in this tenant')
      if (owned.owner_membership_id !== me.id) return deny(403, MANAGE_ONLY)
    }
    if (!validTeamName(name)) return deny(400, 'team name is empty or direct')
    const n = namespaces.find((x) => x.namespace === b.namespace && x.tenant === T)
    if (!n) return deny(404, 'namespace not in this tenant')
    const t = findTeam(name)
    if (!t) return deny(404, 'team not found')
    const had = t.grants.find((g) => g.namespace === b.namespace)
    let kinds = []
    if (b.access === 'write' && kindsPresent) kinds = [...b.kinds]
    else if (b.access === 'write' && had) kinds = had.kinds ? [...had.kinds] : []
    if (had) Object.assign(had, { access: b.access, kinds })
    else t.grants.push({ namespace: b.namespace, access: b.access, kinds })
    json(res, 200, { team: name, namespace: b.namespace, access: b.access })
    return true
  }
  return false
}

// ---- routes ------------------------------------------------------------

async function route(req, res) {
  const url = new URL(req.url, 'http://x')
  const p = url.pathname
  const M = req.method
  if (M === 'OPTIONS') return json(res, 204)

  if (p === '/config.json') {
    return json(res, 200, {
      product: { name: process.env.MOCK_PRODUCT || '', tagline: '', docs: '', support: '' },
      oidc: process.env.MOCK_OIDC_ISSUER ? { issuer: process.env.MOCK_OIDC_ISSUER, client_id: process.env.MOCK_OIDC_CLIENT || 'statefs', tenant: '', label: 'Sign in with the identity provider', scope: 'openid email' } : { issuer: '', client_id: '' },
      clusters: process.env.MOCK_CLUSTERS || 'off',
      plugins: (process.env.MOCK_PLUGINS || '').split(',').filter(Boolean),
    })
  }
  if (p === '/api/v1/version') return json(res, 200, { version: 'v0.0.0-mock', min_clients: {} })

  // ── the exchange ──
  if (p === '/auth/token' && M === 'POST') {
    const [status, body] = tokenAnswer(await readBody(req))
    return json(res, status, body)
  }

  // ── the SSO code, redeemed here as the directory does (POST
  // /auth/oidc/code): the token endpoint is called from THIS process,
  // never the browser, and the answer is /auth/token's plus the id_token.
  if (p === '/auth/oidc/code' && M === 'POST') {
    const b = await readBody(req)
    if (!b || !b.issuer || !b.code || !b.code_verifier || !b.redirect_uri || !b.client_id) return fail(res, 400, 'invalid_request')
    if (b.issuer !== process.env.MOCK_OIDC_ISSUER) return fail(res, 401, 'issuer_not_trusted')
    const redeemed = await redeemCode(b)
    if (redeemed.status) return json(res, redeemed.status, redeemed.body)
    const c = decodeIdToken(redeemed.id_token)
    if (!c || (b.nonce && c.nonce !== b.nonce)) return fail(res, 401, 'invalid_credentials', 'invalid credentials')
    const [status, body] = tokenAnswer({ id_token: redeemed.id_token, tenant: b.tenant })
    return json(res, status, { ...body, id_token: redeemed.id_token })
  }

  // ── the account plane: id_token ──
  if (p.startsWith('/api/v1/account')) {
    const c = decodeIdToken(bearer(req))
    if (!c) return fail(res, 401, 'invalid_credentials', 'invalid credentials')
    if (p === '/api/v1/account' && M === 'GET') return json(res, 200, accountOf(c))
    // A new subject where sign-up creates no account: only redeeming does (invite).
    const fresh = !identities.has(accountName(c)) && SIGNUP !== 'open'
    const redeeming = p === '/api/v1/account/invitations/redeem' && SIGNUP === 'invite'
    if (fresh && M === 'POST' && !redeeming) return json(res, 403, { error: 'sign-up is ' + (SIGNUP === 'invite' ? 'by invitation' : 'closed'), code: 'signup_closed', signup: SIGNUP })
    if (p === '/api/v1/account' && M === 'POST') { ensureAccount(c); return json(res, 200, accountOf(c)) }
    if (p === '/api/v1/account/tenants' && M === 'POST') {
      const b = await readBody(req)
      if (!b || !b.display_name || b.display_name.length > 128) return fail(res, 400, 'invalid_request')
      const mine = accountTenants.get(c.sub) || []
      if (mine.length >= 3) return fail(res, 403, 'tenant_quota_exceeded')
      const slug = b.slug || b.display_name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '').slice(0, 50) + '-' + crypto.randomBytes(2).toString('hex')
      if (!/^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$/.test(slug)) return fail(res, 400, 'invalid_request')
      if (tenants.has(slug)) return fail(res, 409, 'slug_taken')
      const i = ensureAccount(c)
      tenant(slug, b.display_name, 0)
      seat(slug, i.username, true, 0)
      cred(i.username, 'password', '', [])
      accountTenants.set(c.sub, [...mine, slug])
      return json(res, 201, { tenant: { slug, display_name: b.display_name, is_admin: true, created_by_me: true }, quota: { used: mine.length + 1, limit: 3 } })
    }
    if (p === '/api/v1/account/invitations/redeem' && M === 'POST') {
      const b = await readBody(req)
      const inv = personInvites.find((x) => x.token === b?.token)
      if (!inv || inv.revoked_at || inv.uses_left === 0 || new Date(inv.expires_at) < new Date()) return fail(res, 404, 'invitation_not_found')
      if (inv.email && inv.email !== c.email) return fail(res, 403, 'invitation_email_mismatch')
      const i = ensureAccount(c)
      if (memberships.some((m) => m.identity_id === i.id && m.tenant === inv.tenant)) return fail(res, 409, 'already_member')
      seat(inv.tenant, i.username, inv.is_admin, 0)
      inv.uses_left -= 1
      const t = tenants.get(inv.tenant)
      return json(res, 200, { tenant: { slug: t.slug, display_name: t.display_name, is_admin: inv.is_admin, created_by_me: false } })
    }
    const leave = /^\/api\/v1\/account\/tenants\/([^/]+)$/.exec(p)
    if (leave && M === 'DELETE') {
      const i = identities.get(accountName(c))
      const k = i ? memberships.findIndex((m) => m.identity_id === i.id && m.tenant === leave[1]) : -1
      if (k < 0) return fail(res, 404, 'not_a_member')
      if (memberships[k].is_admin && inTenant(leave[1]).filter((m) => m.is_admin).length === 1) return fail(res, 409, 'last_admin')
      memberships.splice(k, 1)
      return json(res, 204)
    }
    return fail(res, 404, 'not_found')
  }

  // ── the query service (same mock, "cross-origin" in name only) ──
  if (p === '/q/api/v1/query' && M === 'POST') {
    const a = actor(req, res); if (!a) return
    const b = await readBody(req)
    const n = namespaces.find((x) => x.namespace === b.namespace && x.tenant === a.tenant)
    if (!n) return fail(res, 404, 'not_found', 'namespace not found')
    const rows = Array.from({ length: 12 }, (_, k) => [k + 1, ['AAPL', 'MSFT', 'NVDA'][k % 3], (100 + k * 1.7).toFixed(2), ago(k)])
    return json(res, 200, { columns: ['id', 'symbol', 'price', 'at'], rows, scanned: 12, elapsed: '3.1ms' })
  }

  // ── everything below is the tenant plane: the acting token's tenant ──
  const a = actor(req, res); if (!a) return
  const T = a.tenant
  const me = a.membership
  const admin = me.is_admin
  if (await teamRoute(req, res, { p, M, url, T, me, admin })) return
  const tenantNs = () => namespaces.filter((n) => n.tenant === T)

  if (p === '/api/v1/query/endpoint') return json(res, 200, { url: `http://localhost:${PORT}/q` })
  if (p === '/api/v1/tenant/graph') {
    let members = inTenant(T)
    let creds = authenticators.filter((x) => members.some((m) => m.identity_id === x.identity_id))
    let gs = grants.filter((g) => members.some((m) => m.id === g.membership_id))
    const owned = {}
    for (const n of tenantNs()) owned[n.owner_membership_id] = (owned[n.owner_membership_id] || 0) + 1
    const granted = {}
    for (const m of members) granted[m.id] = {}
    for (const g of gs) granted[g.membership_id][g.access] = (granted[g.membership_id][g.access] || 0) + 1
    const sessions = {}
    for (const t of tokens.values()) if (t.tenant === T) sessions[t.membership.id] = (sessions[t.membership.id] || 0) + 1
    if (!admin) { members = members.filter((m) => m.id === me.id); creds = credsOf(a.identity.id); gs = gs.filter((g) => g.membership_id === me.id) }
    return json(res, 200, { tenant: tenants.get(T), members, authenticators: creds, grants: gs, namespace_count: tenantNs().length, owned_counts: owned, granted_counts: granted, session_counts: sessions, page_cap: 1000 })
  }
  if (p === '/api/v1/tenant/sessions') {
    const want = admin ? url.searchParams.get('membership') : me.id
    const list = [...tokens.values()].filter((t) => t.tenant === T && (!want || t.membership.id === want))
      .map((t) => ({ jti: t.jti, identity_id: t.identity.id, username: t.identity.username, membership_id: t.membership.id, authenticator_id: t.authenticator_id, kind: t.kind, issued_at: t.issued_at, expires_at: t.expires_at }))
    return json(res, 200, { sessions: list, count: list.length, page_cap: 1000 })
  }
  // Every member lists their own organization (see people.js):
  // an admin the full rows, anyone else the directory view.
  if (p === '/api/v1/tenant/members' && M === 'GET') {
    const members = inTenant(T)
    if (admin) return json(res, 200, { members })
    return json(res, 200, { members: members.map((m) => ({ username: m.username, kind: m.kind, is_admin: m.is_admin, ...facts(identities.get(m.username) || {}) })) })
  }
  if (p === '/api/v1/tenant/members' && M === 'POST') {
    if (!admin) return fail(res, 403, 'admin_required')
    const b = await readBody(req)
    // create_only: a name that exists is refused, never seated (the
    // directory's rule); an organization's own names are prefixed <slug>.
    if (b.create_only) {
      const wanted = `${T}.${b.username}`
      if (identities.has(b.username) || identities.has(wanted)) return fail(res, 409, 'identity_exists', 'that name is already used by another identity')
      identity(wanted, b.kind || 'person', { password: b.password })
      seat(T, wanted, !!b.is_admin, 0)
      return json(res, 200, { ok: true, username: wanted })
    }
    if (!identities.has(b.username)) identity(b.username, b.kind || 'person', { password: b.password })
    if (inTenant(T).some((m) => m.username === b.username)) return fail(res, 409, 'already_member')
    seat(T, b.username, !!b.is_admin, 0)
    return json(res, 200, { ok: true })
  }
  const member = /^\/api\/v1\/tenant\/members\/([^/]+)$/.exec(p)
  if (member) {
    if (!admin) return fail(res, 403, 'admin_required')
    const k = memberships.findIndex((m) => m.tenant === T && m.username === decodeURIComponent(member[1]))
    if (k < 0) return fail(res, 404, 'not_found')
    if (M === 'PATCH') { const b = await readBody(req); memberships[k].is_admin = !!b.is_admin; return json(res, 200, memberships[k]) }
    if (M === 'DELETE') { memberships.splice(k, 1); return json(res, 200, { ok: true }) }
  }
  if (p === '/api/v1/tenant/authenticators' && M === 'POST') {
    const b = await readBody(req)
    const refuse = process.env.MOCK_REFUSE_CREDENTIALS
    if (refuse) return fail(res, 403, refuse, refuse === 'identity_provider_only'
      ? 'this identity signs in only through its identity provider, so it may hold no durable credential'
      : 'this session comes from an identity provider token, so it mints no durable credential (api key, public key, enrollment token, invitation or password) for anybody; mint service credentials from a password or operator session')
    const who = b.username || a.identity.username
    if (who !== a.identity.username && !admin) return fail(res, 403, 'admin_required')
    if (!inTenant(T).some((m) => m.username === who)) return fail(res, 404, 'not_found')
    const c = cred(who, b.kind, b.label || 'key', b.caps || [], { last_used_at: null })
    return json(res, 200, { ...c, key: b.kind === 'api_key' ? c.key_prefix + '_' + crypto.randomBytes(16).toString('hex') : undefined })
  }
  const authDel = /^\/api\/v1\/tenant\/authenticators\/([^/]+)$/.exec(p)
  if (authDel && M === 'DELETE') {
    const k = authenticators.findIndex((x) => x.id === authDel[1] && inTenant(T).some((m) => m.identity_id === x.identity_id))
    if (k < 0) return fail(res, 404, 'not_found')
    authenticators.splice(k, 1)
    return json(res, 200, { ok: true })
  }
  if (p === '/api/v1/tenant/enroll-tokens' && M === 'POST') {
    if (!admin) return fail(res, 403, 'admin_required')
    const b = await readBody(req)
    const raw = 'en_' + crypto.randomBytes(16).toString('hex')
    const out = { token: raw, enroll_url: `http://localhost:${PORT}/enroll${b.generate_passphrase ? '?p=1' : ''}#${raw}`, caps: b.caps, passphrase_required: !!b.generate_passphrase }
    if (b.generate_passphrase) out.passphrase = 'amber-otter-quiet-lantern-river-seven'
    return json(res, 200, out)
  }
  if (p === '/api/v1/tenant/enroll-tokens/revoke' && M === 'POST') return json(res, 204)
  if (p === '/api/v1/tenant/invitations' && M === 'GET') return json(res, 200, { invitations: agentInvites.filter((x) => x.tenant === T) })
  const agentDel = /^\/api\/v1\/tenant\/invitations\/([^/]+)$/.exec(p)
  if (agentDel && M === 'DELETE') { const x = agentInvites.find((i) => i.id === agentDel[1] && i.tenant === T); if (!x) return fail(res, 404, 'not_found'); x.revoked_at = new Date().toISOString(); return json(res, 200, { revoked: x.id }) }

  if (p === '/api/v1/tenant/person-invitations') {
    if (!admin) return fail(res, 403, 'admin_required')
    if (M === 'GET') return json(res, 200, { invitations: personInvites.filter((x) => x.tenant === T).sort((x, y) => y.created_at.localeCompare(x.created_at)).map(({ token, tenant: _t, ...rest }) => rest) })
    if (M === 'POST') {
      const b = await readBody(req)
      const uses = b.uses ?? 1
      if (uses < 1 || uses > 1000) return fail(res, 400, 'invalid_request')
      const inv = { id: uid(), tenant: T, token: 'pi_' + crypto.randomBytes(18).toString('base64url'), email: b.email || '', is_admin: !!b.admin, uses_left: uses, uses_total: uses, expires_at: new Date(Date.now() + (b.expires_in || 604800) * 1000).toISOString(), created_at: new Date().toISOString(), revoked_at: null, created_by: a.identity.username }
      personInvites.push(inv)
      const { token, tenant: _t, ...shown } = inv
      return json(res, 201, { invitation: shown, token })
    }
  }
  const piDel = /^\/api\/v1\/tenant\/person-invitations\/([^/]+)$/.exec(p)
  if (piDel && M === 'DELETE') {
    if (!admin) return fail(res, 403, 'admin_required')
    const x = personInvites.find((i) => i.id === piDel[1] && i.tenant === T)
    if (!x) return fail(res, 404, 'invitation_not_found')
    x.revoked_at = new Date().toISOString()
    return json(res, 204)
  }
  if (p === '/api/v1/tenant/grants') {
    if (M === 'GET') {
      const want = url.searchParams.get('namespace')
      const who = url.searchParams.get('username')
      const mineNs = new Set(tenantNs().filter((n) => n.owner_membership_id === me.id).map((n) => n.namespace))
      const list = grants.filter((g) => inTenant(T).some((m) => m.id === g.membership_id) && (admin || mineNs.has(g.namespace)) && (!want || g.namespace === want) && (!who || g.username === who))
      return json(res, 200, { grants: list })
    }
    if (M === 'POST') {
      const b = await readBody(req)
      const m = inTenant(T).find((x) => x.username === b.username)
      if (!m) return fail(res, 404, 'not_found')
      // Rule 8: a team grant on this seat blocks a direct change unless
      // the caller is an administrator (standing in for manage).
      if (!admin) {
        const names = teamGrantNames(m, b.namespace)
        if (names.length) return json(res, 403, { error: directOverTeamText(names) })
      }
      // kinds (RFC-0035): administrators only; no field keeps the
      // stored ones, but a read grant never has kinds, so read clears them
      if (b.kinds !== undefined && !admin) return json(res, 403, { error: KINDS_ADMIN_ONLY })
      if (b.access === 'read' && b.kinds?.length) return json(res, 400, { error: 'a read grant cannot have kinds' })
      if (b.kinds !== undefined && kindsError(b.kinds)) return json(res, 400, { error: kindsError(b.kinds) })
      // one grant per (seat, namespace), as the directory keeps it: a re-grant changes the access
      const had = grants.find((x) => x.membership_id === m.id && x.namespace === b.namespace)
      if (had) Object.assign(had, { access: b.access, ...(b.access === 'read' ? { kinds: [] } : b.kinds ? { kinds: b.kinds } : {}) })
      else grants.push({ membership_id: m.id, username: m.username, namespace: b.namespace, access: b.access, kinds: b.kinds || [], created_at: new Date().toISOString() })
      return json(res, 200, { ok: true })
    }
    if (M === 'DELETE') {
      const username = url.searchParams.get('username')
      const namespace = url.searchParams.get('namespace')
      const m = inTenant(T).find((x) => x.username === username)
      if (!admin && m) {
        const names = teamGrantNames(m, namespace)
        if (names.length) return json(res, 403, { error: directOverTeamText(names) })
      }
      const k = grants.findIndex((g) => g.username === username && g.namespace === namespace)
      if (k >= 0) grants.splice(k, 1)
      return json(res, 200, { ok: true })
    }
  }
  if (p === '/api/v1/cluster/namespaces' && M === 'GET') {
    const q = (url.searchParams.get('q') || '').toLowerCase()
    const owner = url.searchParams.get('owner')
    const limit = Number(url.searchParams.get('limit') || 100)
    const offset = Number(url.searchParams.get('offset') || 0)
    const inTags = (n) => url.searchParams.get('tags') === 'true' && (n.scope?.tags || []).some((t) => t.toLowerCase().includes(q))
    const searched = tenantNs().filter((n) => (!q || n.display_name.toLowerCase().includes(q) || n.namespace.startsWith(q) || inTags(n)) && (!owner || n.owner_membership_id === owner))
      .sort((x, y) => y.pinned_at.localeCompare(x.pinned_at))
    // Namespace groups: class=<name> | unclassified=true, and counts=true
    // for every group's size over the same search (the directory's
    // contract; its visibility narrowing is not modelled here).
    const classesOf = (n) => { const c = n.scope?.class; return Array.isArray(c) ? c : typeof c === 'string' ? [c] : [] }
    const cls = url.searchParams.get('class')
    const unclassified = url.searchParams.get('unclassified') === 'true'
    const list = searched.filter((n) => (!cls || classesOf(n).includes(cls)) && (!unclassified || classesOf(n).length === 0))
    const out = { count: 0, namespaces: list.slice(offset, offset + limit), page_cap: 1000 }
    out.count = out.namespaces.length
    if (url.searchParams.get('counts') === 'true') {
      const per = new Map()
      for (const n of searched) for (const c of new Set(classesOf(n))) per.set(c, (per.get(c) || 0) + 1)
      const classes = [...per].map(([c, k]) => ({ class: c, count: k })).sort((x, y) => y.count - x.count || x.class.localeCompare(y.class))
      out.counts = { all: searched.length, unclassified: searched.filter((n) => classesOf(n).length === 0).length, classes, truncated: false }
      out.total = list.length
    }
    return json(res, 200, out)
  }
  if (p === '/api/v1/cluster/namespaces' && M === 'POST') {
    const b = await readBody(req)
    const n = ns(T, b.display_name || '', me, b.scope?.tags || [], 0)
    n.scope = { ...b.scope, tags: b.scope?.tags || [], description: b.scope?.description || '' }
    return json(res, 200, n)
  }
  // Allowed kinds (RFC-0035), with the order of the checks and the words of
  // cluster/pkg/api/allowedkinds.go. MOCK_KINDS_FAIL=<n>: the first n calls
  // answer 500, to see the create dialog when the limits cannot be set.
  // MOCK_KINDS_ROUTE=off: an older directory, with no such route.
  const limits = /^\/api\/v1\/cluster\/namespaces\/([^/]+)\/allowed-kinds$/.exec(p)
  if (limits && (M === 'PUT' || M === 'DELETE') && process.env.MOCK_KINDS_ROUTE !== 'off') {
    if (kindsFail > 0) { kindsFail -= 1; return json(res, 500, { error: 'internal error' }) }
    if (!admin) return json(res, 403, { error: KINDS_ADMIN_ONLY })
    const n = tenantNs().find((x) => x.namespace === limits[1])
    if (!n) return json(res, 404, { error: 'namespace not pinned' })
    if (M === 'DELETE') { delete n.allowed_kinds; return json(res, 200, { namespace: n.namespace, allowed_kinds: null }) }
    const b = await readBody(req)
    if (!Array.isArray(b?.everyone) || !Array.isArray(b?.by_grant)) return json(res, 400, { error: 'body must be {everyone: [kinds], by_grant: [kinds]}' })
    const bad = kindsError([...b.everyone, ...b.by_grant])
    if (bad) return json(res, 400, { error: bad })
    n.allowed_kinds = { everyone: b.everyone, by_grant: b.by_grant }
    return json(res, 200, { namespace: n.namespace, allowed_kinds: n.allowed_kinds })
  }
  const nsOne = /^\/api\/v1\/cluster\/namespaces\/([^/]+)$/.exec(p)
  if (nsOne) {
    const n = tenantNs().find((x) => x.namespace === nsOne[1])
    if (!n) return fail(res, 404, 'not_found', 'namespace not found')
    if (M === 'GET') return json(res, 200, n)
    if (M === 'PATCH') { const b = await readBody(req); Object.assign(n.scope, b.scope || {}); return json(res, 200, n) }
    if (M === 'DELETE') { namespaces.splice(namespaces.indexOf(n), 1); return json(res, 200, { ok: true }) }
  }
  return fail(res, 404, 'not_found', 'no such route in the mock')
}

http.createServer((req, res) => route(req, res).catch((e) => fail(res, 500, 'internal', String(e)))).listen(PORT, process.env.MOCK_HOST, () => { // MOCK_HOST=127.0.0.1: this machine only
  console.log(`user-console mock directory on http://localhost:${PORT}`)
})
