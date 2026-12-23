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
//   MOCK_TEAMS:       off — the team routes answer 404, as a directory with
//                     no teams does (the Teams section hides itself)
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
// MOCK_SPONSORS=ingest=bob:own,... gives a seat a sponsor, with its sponsor
// access (read when not named). The tests use it to reach a sponsor who is
// no administrator. A sponsor reads what the seat owns; only an `own`
// sponsor acts as the owner (sponsorOwns: lifecycle and sharing).
for (const pair of (process.env.MOCK_SPONSORS || '').split(',').filter(Boolean)) {
  const [who, rest] = pair.split('=')
  const [by, access] = rest.split(':')
  identities.get(who).sponsor = by
  identities.get(who).sponsor_access = access === 'own' ? 'own' : 'read'
}
const aAlice = seat('acme', 'alice', true)
const aBob = seat('acme', 'bob')
const aCarol = seat('acme', 'carol')
const aIngest = seat('acme', 'ingest')
seat('acme', 'nightly-etl')
seat('acme', 'scout')
const aCoder = seat('acme', 'coder')
const aGateway = seat('acme', 'slack-gateway')
// MOCK_FLEET=<n> seats n more agent and service seats in acme, sponsored in
// turn by alice, bob and carol, with a few agents under the agent coder: an
// organization of many machine seats, for the Members screenshots. Off by
// default, so the tests see the plain set.
for (let k = 0; k < Number(process.env.MOCK_FLEET || 0); k++) {
  const kind = k % 3 === 2 ? 'service' : 'agent'
  const by = k % 7 === 6 ? 'coder' : ['alice', 'bob', 'carol'][k % 3]
  const name = `${kind === 'agent' ? 'agent' : 'svc'}-${String(k + 1).padStart(3, '0')}`
  identity(name, kind, { sponsor: by })
  seat('acme', name, false, 200 - k)
}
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
// The trash (trash.go): a deleted namespace is kept RETENTION days. acme has
// three: one with its last day today, and one that belongs to bob.
const RETENTION = 30
const inDays = (n) => new Date(Date.now() + n * 86400e3).toISOString()
const trash = (n, by, left) => Object.assign(n, { deleted_at: inDays(left - RETENTION), deleted_by: by.id, purge_after: inDays(left) })
trash(ns('acme', 'old-imports', aIngest, ['batch'], 900), aAlice, 0.5)
trash(ns('acme', 'q3-experiments', aAlice, ['finance'], 800), aAlice, 12)
trash(ns('acme', 'bob-scratch', aBob, [], 700), aBob, 27)
const daysLeft = (n) => Math.max(0, Math.ceil((new Date(n.purge_after) - Date.now()) / 86400e3))
const trashRow = (n) => ({ namespace: n.namespace, display_name: n.display_name, deleted_at: n.deleted_at, deleted_by: n.deleted_by, purge_after: n.purge_after, days_left: daysLeft(n), owner_membership_id: n.owner_membership_id, created_by_membership_id: null, purge_started: false })
grants.push({ membership_id: aBob.id, username: 'bob', namespace: nTrades.namespace, access: 'read', kinds: [], created_at: ago(20) })
grants.push({ membership_id: aCarol.id, username: 'carol', namespace: nTrades.namespace, access: 'write', kinds: [], created_at: ago(18) })
grants.push({ membership_id: aCarol.id, username: 'carol', namespace: nEvents.namespace, access: 'read', kinds: [], created_at: ago(10) })
// Teams (RFC-0039 §6.2): a team belongs to one tenant and holds membership
// ids, so the access routes and the grants list read the same data. carol
// and coder are reviewers; bob and carol are writers, but bob's direct grant on
// support replaces the writers' grant there. A team grant has no incarnation here.
const teamList = [
  { tenant: 'acme', name: 'reviewers', created_at: ago(40), members: [aCarol.id, aCoder.id] },
  { tenant: 'acme', name: 'writers', created_at: ago(30), members: [aBob.id, aCarol.id] },
]
const teamGrants = [
  { team: 'reviewers', namespace: nRelease.namespace, access: 'write', kinds: ['post.decision'], created_at: ago(12) },
  { team: 'writers', namespace: nSupport.namespace, access: 'write', kinds: [], created_at: ago(11) },
  { team: 'writers', namespace: nTrades.namespace, access: 'read', kinds: [], created_at: ago(9) },
  // bob owns bob-talk and coder has a grant of its own there: bob may not change it (rule 8)
  { team: 'reviewers', namespace: nBobTalk.namespace, access: 'write', kinds: ['post.decision'], created_at: ago(8) },
]
// reviewers also give read on Clickstream. coder has a direct grant there with
// access none: it hides the team grant, and it is no access (MX-7).
teamGrants.push({ team: 'reviewers', namespace: nEvents.namespace, access: 'read', kinds: [], created_at: ago(7) })
grants.push({ membership_id: aCoder.id, username: 'coder', namespace: nEvents.namespace, access: 'none', kinds: [], created_at: ago(6) })
// oldbot is a retired seat. It still has a direct grant on bob-talk, and the team legacy
// gives that namespace: rule 8 holds for a retired seat too (the owner may not delete it).
identity('oldbot', 'agent')
const aOld = seat('acme', 'oldbot')
aOld.retired_at = ago(5)
teamList.push({ tenant: 'acme', name: 'legacy', created_at: ago(60), members: [aOld.id] })
teamGrants.push({ team: 'legacy', namespace: nBobTalk.namespace, access: 'read', kinds: [], created_at: ago(5) })
// MOCK_LONG=<n>: long lists for one member. coder makes n namespaces, and the team
// "game studio team" (coder and every seat of MOCK_FLEET) gets n others. One name
// has the longest length that the directory takes (128). Off by default.
const LONG = Number(process.env.MOCK_LONG || 0)
if (LONG) {
  teamList.push({ tenant: 'acme', name: 'game studio team', created_at: ago(50), members: [aCoder.id, ...memberships.filter((m) => m.tenant === 'acme' && /^(agent|svc)-/.test(m.username)).map((m) => m.id)] })
  for (let i = 1; i <= LONG; i++) {
    const nr = String(i).padStart(3, '0')
    ns('acme', `coder-notes-${nr}`, aCoder, [], 300 + i)
    const shared = ns('acme', i === 1 ? `games-studio-${'long-name-'.repeat(11)}end`.padEnd(128, 'x').slice(0, 128) : `games-studio-${nr}`, aIngest, [], 600 + i)
    teamGrants.push({ team: 'game studio team', namespace: shared.namespace, access: 'write', kinds: [], created_at: ago(20) })
  }
}
grants.push({ membership_id: aOld.id, username: 'oldbot', namespace: nBobTalk.namespace, access: 'write', kinds: [], created_at: ago(5) })
const teamsOf = (T) => teamList.filter((t) => t.tenant === T)
const teamNamed = (T, name) => teamsOf(T).find((t) => t.name === name)
// teamGrantsFor: the team grants that reach this seat on this namespace.
const teamGrantsFor = (T, m, namespace) => teamGrants.filter((g) => g.namespace === namespace && teamsOf(T).some((t) => t.name === g.team && t.members.includes(m.id)))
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
const readText = (req) => new Promise((ok) => { let s = ''; req.on('data', (c) => { s += c }); req.on('end', () => ok(s)) })
const readBody = async (req) => { const s = await readText(req); try { return s ? JSON.parse(s) : {} } catch { return null } }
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

// The words and rules of the real team routes (cluster/pkg/api/teams.go,
// cluster/pkg/cluster/teampolicy.go, cluster/pkg/postgres/teams_write.go):
// each status and each text is copied from there.
const TEAM_MANAGE_ONLY = 'only an administrator with manage can do this'
const TEAM_SELF = 'a seat cannot change its own membership'
const TEAM_NAME_TEXT = 'team name is empty or direct'
const KINDS_ADMIN_ONLY = 'only a tenant administrator or the operator may set allowed kinds'
// canonTeamName: cluster.CanonicalTeamName. The stored form of a name: trimmed
// (Go's strings.TrimSpace, which is the White_Space set: it is not JS trim(),
// which also strips U+FEFF), then NFC. null means the name is refused: empty,
// `direct` in any case, a control character (Cc) or a format character (Cf:
// zero-width, soft hyphen, direction marks). The no-break space is trimmed at
// the ends, as Go does, and stays inside a name.
const GO_SPACE = '\\t\\n\\v\\f\\r \\u0085\\u00a0\\u1680\\u2000-\\u200a\\u2028\\u2029\\u202f\\u205f\\u3000'
const GO_TRIM = new RegExp(`^[${GO_SPACE}]+|[${GO_SPACE}]+$`, 'g')
function canonTeamName(name) {
  const canon = name.replace(GO_TRIM, '').normalize('NFC')
  if (canon === '' || canon.toLowerCase() === 'direct') return null
  return /[\p{Cc}\p{Cf}]/u.test(canon) ? null : canon
}
let kindsFail = Number(process.env.MOCK_KINDS_FAIL || 0)
// kindsError: cluster.ValidateKinds, word for word. '' means valid.
function kindsError(kinds) {
  if (kinds.length > 32) return `${kinds.length} kinds is too many: the limit is 32`
  const seen = new Set()
  for (const kind of kinds) {
    if (kind === '') return 'a kind cannot be empty'
    const bytes = Buffer.byteLength(kind)
    if (bytes > 64) return `a kind has ${bytes} bytes: the limit is 64`
    if (!/^[A-Za-z0-9._:/-]+$/.test(kind)) return `the kind ${JSON.stringify(kind)} has a character that is not allowed: use letters, digits and . _ - : /`
    if (seen.has(kind)) return `the kind ${JSON.stringify(kind)} is there two times`
    seen.add(kind)
  }
  return ''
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

// ---- routes ------------------------------------------------------------

async function route(req, res) {
  const url = new URL(req.url, 'http://x')
  const p = url.pathname
  const M = req.method
  // Go's server refuses a bad % escape in the path before any handler runs.
  if (/%(?![0-9A-Fa-f]{2})/.test(p)) {
    res.writeHead(400, { 'Content-Type': 'text/plain; charset=utf-8', Connection: 'close' })
    return res.end('400 Bad Request')
  }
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

  // A team path with a route but another method is 405, as Go's mux says. The mux answers
  // before any handler asks for the token, so this check comes before actor().
  // The mux sorts the methods in Allow and adds HEAD where GET is allowed.
  const teamPath = p.match(/^\/api\/v1\/tenant\/teams(?:\/([^/]+)(?:\/(members\/([^/]+)|grants))?)?$/)
  if (teamPath && process.env.MOCK_TEAMS !== 'off') {
    const [, rawName, tail] = teamPath
    const allow = !rawName ? ['GET', 'HEAD', 'POST'] : !tail ? ['DELETE', 'PATCH'] : ['DELETE', 'PUT']
    if (!allow.includes(M)) {
      res.writeHead(405, { 'Content-Type': 'text/plain; charset=utf-8', Allow: allow.join(', '), 'Access-Control-Allow-Origin': '*' })
      return res.end('Method Not Allowed\n')
    }
  }

  // ── everything below is the tenant plane: the acting token's tenant ──
  const a = actor(req, res); if (!a) return
  const T = a.tenant
  const me = a.membership
  const admin = me.is_admin
  const tenantNs = () => namespaces.filter((n) => n.tenant === T && !n.deleted_at)
  // Who sees a deleted namespace: an administrator, or its owner (trashVisibleTo; a sponsor is not modelled).
  const trashed = () => namespaces.filter((n) => n.tenant === T && n.deleted_at && (admin || n.owner_membership_id === me.id))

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
    // As the directory: the tenant record of a seat has no display name.
    return json(res, 200, { tenant: { ...tenants.get(T), display_name: '' }, members, authenticators: creds, grants: gs, namespace_count: tenantNs().length, owned_counts: owned, granted_counts: granted, session_counts: sessions, page_cap: 1000 })
  }
  // Access paths (RFC-0039 §6.3 Routes). The routes of one (seat,
  // namespace) pair, by the RFC's rules: a direct grant replaces every team
  // grant, team grants add up, a read grant gives no kinds.
  const accessOf = (m, n) => {
    const routes = []
    if (n.owner_membership_id === m.id) routes.push({ type: 'owner', access: 'write' })
    if (m.is_admin) routes.push({ type: 'admin', access: 'write' })
    if (!n.owner_membership_id) routes.push({ type: 'operator_pin', access: 'write' })
    const owner = memberships.find((x) => x.id === n.owner_membership_id)
    if (owner && identities.get(owner.username)?.sponsor === m.username) routes.push({ type: 'sponsor', via: owner.username, access: identities.get(owner.username).sponsor_access === 'own' ? 'write' : 'read' })
    const direct = grants.find((g) => g.membership_id === m.id && g.namespace === n.namespace)
    if (direct) routes.push({ type: 'direct', access: direct.access, kinds: direct.access === 'write' ? direct.kinds || [] : [] })
    // a direct grant with access none wins, whole, and gives nothing
    for (const tg of teamGrantsFor(T, m, n.namespace)) {
      routes.push({ type: 'team', team: tg.team, access: tg.access, kinds: tg.access === 'write' ? tg.kinds : [], replaced: !!direct })
    }
    // The directory lists a seat only when it reaches the namespace: a direct row counts
    // only with read or write, a team route only when no direct row replaces it
    // (cluster/pkg/postgres/access.go:147-175, seatReach). A seat with only a direct none is NOT listed;
    // home reads it from the grants list. Every route carries `replaced`, and `kinds` only when it has some (mock/contract/direct-none.json).
    const listed = routes.map(({ kinds, ...r }) => ({ ...r, ...(kinds?.length ? { kinds } : {}), replaced: !!r.replaced }))
    const counted = listed.filter((r) => !r.replaced && r.access !== 'none')
    if (!counted.length) return null
    const access = counted.some((r) => r.access === 'write') ? 'write' : 'read'
    const granted = [...new Set(counted.filter((r) => r.kinds).flatMap((r) => r.kinds))]
    const rules = n.allowed_kinds
    const kinds = rules && access === 'write' ? [...rules.everyone, ...granted.filter((k) => rules.by_grant.includes(k))] : null
    return { effective: { access, kinds }, routes: listed }
  }
  if (p === '/api/v1/tenant/access/seat') {
    const m = inTenant(T).find((x) => x.username === url.searchParams.get('username'))
    if (!m || (!admin && m.id !== me.id)) return json(res, 404, { error: 'no such seat' })
    const items = tenantNs().map((n) => ({ n, a: accessOf(m, n) })).filter((x) => x.a)
      .map(({ n, a }) => ({ namespace: n.namespace, display_name: n.display_name, kind: n.scope?.kind || 'data', owner: memberships.find((x) => x.id === n.owner_membership_id)?.username || '', ...a }))
    return json(res, 200, { items, next: '' })
  }
  if (p === '/api/v1/tenant/access/namespace') {
    const n = tenantNs().find((x) => x.namespace === url.searchParams.get('namespace'))
    if (!n || (!admin && n.owner_membership_id !== me.id)) return json(res, 404, { error: 'namespace not pinned' })
    const only = url.searchParams.get('username')
    const items = inTenant(T).filter((m) => !only || m.username === only).map((m) => ({ m, a: accessOf(m, n) })).filter((x) => x.a)
      .map(({ m, a }) => ({ username: m.username, member_kind: m.kind, is_admin: m.is_admin, ...a }))
    return json(res, 200, { items, next: '' })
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
    // sponsor: "me" for an agent or a service, never another member. MOCK_SPONSOR_ME=off: an older directory, which does not know the field.
    const mine = b.sponsor !== undefined && process.env.MOCK_SPONSOR_ME !== 'off'
    if (mine && (b.sponsor !== 'me' || !['agent', 'service'].includes(b.kind) || b.is_admin)) return json(res, 400, { error: 'sponsor must be "me", for an agent or a service that is no administrator' })
    if (mine && identities.has(b.username)) return fail(res, 409, 'identity_exists', 'that name is already used by another identity')
    // create_only: a name that exists is refused, never seated (the
    // directory's rule); an organization's own names are prefixed <slug>.
    if (b.create_only) {
      const wanted = `${T}.${b.username}`
      if (identities.has(b.username) || identities.has(wanted)) return fail(res, 409, 'identity_exists', 'that name is already used by another identity')
      identity(wanted, b.kind || 'person', { password: b.password })
      seat(T, wanted, !!b.is_admin, 0)
      return json(res, 200, { ok: true, username: wanted })
    }
    if (!identities.has(b.username)) identity(b.username, b.kind || 'person', { password: b.password, ...(mine ? { sponsor: a.identity.username } : {}) })
    if (inTenant(T).some((m) => m.username === b.username)) return fail(res, 409, 'already_member')
    // The mock signs in with a password here, so the seat does not depend on a sign-in.
    return json(res, 200, { member: { ...seat(T, b.username, !!b.is_admin, 0), sponsor_signin: false }, username: b.username, prefixed: false })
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
  // Team routes (RFC-0039 §6.3 Routes), as cluster/pkg/api/teams.go answers
  // them. There is no GET of one team (405, above).
  // The policy (AdminOnly): the operator and an administrator with manage may do each action.
  const manage = admin
  const refuse = (status, error) => json(res, status, { error })
  const nsIn = (ns) => tenantNs().find((x) => x.namespace === ns)
  const byC = (x, y) => (x < y ? -1 : x > y ? 1 : 0) // the store sorts in byte order
  if (teamPath && process.env.MOCK_TEAMS !== 'off') {
    const [, rawName, tail, rawUser] = teamPath
    // A path value with bytes that are not UTF-8 decodes to U+FFFD; the name check refuses it.
    const unescapePath = (v) => { try { return decodeURIComponent(v) } catch { return '\uFFFD' } }
    const name = rawName === undefined ? undefined : unescapePath(rawName)
    // The body as Go decodes it into {name}: an empty body is EOF (null here), JSON null is
    // an empty struct, an array or another type is a decode error (null here).
    const body = async () => {
      const raw = await readText(req)
      if (raw === '') return null
      let b
      try { b = JSON.parse(raw) } catch { return null }
      if (b === null) return {}
      return typeof b === 'object' && !Array.isArray(b) ? b : null
    }
    // A string field that Go would decode: absent or null is "", another type is a decode error.
    const text = (v) => (v === undefined || v === null ? '' : typeof v === 'string' ? v : null)
    // The owner path of callerOwnsNamespace (#47): a missing pin is false, and a sponsor is
    // not the owner here. The route also needs the own capability (#47 0aa4aef, "this
    // credential lacks the own capability"). The mock cannot reach that refusal, because its
    // tokens hold every capability.
    const ownerOf = (ns) => ({ owns: nsIn(ns)?.owner_membership_id === me.id })

    if (!rawName) {
      if (M === 'GET' || M === 'HEAD') {
        // an administrator with manage sees every team; any other seat the teams it is in,
        // without a grant that its own live direct grant hides, access none included (MX-7)
        const own = !manage
        const rows = teamsOf(T).filter((t) => !own || t.members.includes(me.id)).sort((x, y) => byC(x.name, y.name))
        const view = (t) => {
          const seats = t.members.map((id) => memberships.find((m) => m.id === id)?.username).filter(Boolean).sort(byC)
          const tgs = teamGrants.filter((g) => g.team === t.name && nsIn(g.namespace)
            && !(own && grants.some((d) => d.membership_id === me.id && d.namespace === g.namespace)))
            .sort((x, y) => byC(x.namespace, y.namespace))
            .map((g) => ({ namespace: g.namespace, access: g.access, kinds: g.access === 'write' ? [...(g.kinds || [])] : [] }))
          return { name: t.name, created_at: t.created_at, seat_count: seats.length, grant_count: tgs.length, seats, grants: tgs }
        }
        return json(res, 200, { teams: rows.map(view) })
      }
      if (!manage) return refuse(403, TEAM_MANAGE_ONLY)
      const b = await body()
      const nm = b && text(b.name)
      if (nm === null || nm === undefined || !b) return refuse(400, 'body must be {name}')
      const canon = canonTeamName(nm)
      if (canon === null) return refuse(400, TEAM_NAME_TEXT)
      if (teamNamed(T, canon)) return refuse(409, 'team name already exists')
      const t = { tenant: T, name: canon, created_at: new Date().toISOString(), members: [] }
      teamList.push(t)
      return json(res, 200, { team: { name: t.name, created_at: t.created_at, seat_count: 0, grant_count: 0, seats: [], grants: [] } })
    }

    // The store spells the path name as it spells every name (canonTeamName), so a name
    // with spaces at the ends finds its team, and a name it refuses is a 400.
    const nameC = canonTeamName(name)
    const team = nameC === null ? null : teamNamed(T, nameC)
    if (!tail) {
      if (!manage) return refuse(403, TEAM_MANAGE_ONLY)
      if (M === 'PATCH') {
        const b = await body()
        const nm = b && text(b.name)
        if (nm === null || nm === undefined || !b) return refuse(400, 'body must be {name}')
        const canon = canonTeamName(nm)
        if (nameC === null || canon === null) return refuse(400, TEAM_NAME_TEXT)
        if (!team) return refuse(404, 'team not found')
        if (canon !== team.name && teamNamed(T, canon)) return refuse(409, 'team name already exists')
        for (const g of teamGrants) if (g.team === team.name) g.team = canon
        team.name = canon
        return json(res, 200, { name: canon }) // the stored name: trimmed, NFC (#47 46f2ae3)
      }
      if (nameC === null) return refuse(400, TEAM_NAME_TEXT)
      if (!team) return refuse(404, 'team not found')
      teamList.splice(teamList.indexOf(team), 1)
      for (let i = teamGrants.length - 1; i >= 0; i--) if (teamGrants[i].team === team.name) teamGrants.splice(i, 1)
      return json(res, 200, { deleted: name })
    }

    if (rawUser) {
      // The policy is asked before the seat is looked up: a seat that it refuses learns nothing
      // about the named seat (the self refusal is by name, then manage). Then memberOf, then the
      // store.
      const username = unescapePath(rawUser)
      if (username === me.username) return refuse(403, TEAM_SELF)
      if (!manage) return refuse(403, TEAM_MANAGE_ONLY)
      if (!identities.has(username)) return refuse(404, 'unknown identity')
      const seat = inTenant(T).find((m) => m.username === username)
      if (!seat) return refuse(404, 'not a member of this tenant')
      if (M === 'PUT' && seat.retired_at) return refuse(404, 'not a live member')
      if (seat.id === me.id) return refuse(403, TEAM_SELF)
      if (nameC === null) return refuse(400, TEAM_NAME_TEXT)
      if (!team) return refuse(404, 'team not found')
      if (M === 'PUT') {
        if (!team.members.includes(seat.id)) team.members.push(seat.id) // safe to repeat
        return json(res, 200, { team: name, username })
      }
      if (!team.members.includes(seat.id)) return refuse(404, 'seat is not on this team')
      team.members = team.members.filter((id) => id !== seat.id)
      return json(res, 200, { team: name, username })
    }

    // /grants. set_grant: an administrator with manage; else the owner of the namespace, up to
    // the caps the caller holds (the mock's tokens hold all four, so the "lacks the write
    // capability" refusal cannot be reached here), and never kinds. A namespace that is not the
    // caller's, missing or not, is the manage refusal, not a 404 (allowOwnerGrant).
    const mayGrant = (ns) => manage || ownerOf(ns).owns
    if (M === 'DELETE') {
      const ns = url.searchParams.get('namespace') || ''
      if (!ns) return refuse(400, 'namespace is required')
      if (!mayGrant(ns)) return refuse(403, TEAM_MANAGE_ONLY)
      if (nameC === null) return refuse(400, TEAM_NAME_TEXT)
      if (!team) return refuse(404, 'team not found')
      const k = teamGrants.findIndex((g) => g.team === team.name && g.namespace === ns)
      if (k < 0) return refuse(404, 'team grant not found')
      teamGrants.splice(k, 1)
      return json(res, 200, { team: name, namespace: ns })
    }
    const b = await body()
    const ns = b && text(b.namespace)
    const access = b && text(b.access)
    const kindsOk = b && (b.kinds === undefined || b.kinds === null || (Array.isArray(b.kinds) && b.kinds.every((k) => typeof k === 'string')))
    if (!b || !ns || access === null || !kindsOk) return refuse(400, 'body must be {namespace, access, kinds?}')
    if (access !== 'read' && access !== 'write') return refuse(400, 'access must be read or write')
    const setKinds = b.kinds !== undefined && b.kinds !== null
    if (setKinds) {
      // set_grant_kinds
      if (!manage) return refuse(403, TEAM_MANAGE_ONLY)
      if (access !== 'write' && b.kinds.length > 0) return refuse(400, 'kinds need access write: a read grant has no kinds')
      const bad = kindsError(b.kinds)
      if (bad) return refuse(400, bad)
    } else if (!mayGrant(ns)) {
      return refuse(403, TEAM_MANAGE_ONLY)
    }
    if (nameC === null) return refuse(400, TEAM_NAME_TEXT)
    if (!nsIn(ns)) return refuse(404, 'namespace not in this tenant') // the store reads the pin first
    if (!team) return refuse(404, 'team not found')
    const had = teamGrants.find((g) => g.team === team.name && g.namespace === ns)
    // the upsert rule: read stores no kinds; write with a list replaces them; write with none keeps them
    const kinds = access !== 'write' ? [] : setKinds ? [...b.kinds] : (had?.kinds || [])
    if (had) Object.assign(had, { access, kinds })
    else teamGrants.push({ team: team.name, namespace: ns, access, kinds, created_at: new Date().toISOString() })
    return json(res, 200, { team: name, namespace: ns, access })
  }

  // Rule 8: when a team grants the namespace to the seat, only an administrator with manage
  // changes the direct row. The text names the teams (refuseDirectOverTeam).
  const directOverTeam = (m, ns) => {
    if (manage || !m || !ns) return ''
    const names = teamsOf(T).filter((t) => t.members.includes(m.id) && teamGrants.some((g) => g.team === t.name && g.namespace === ns && nsIn(g.namespace)))
      .map((t) => t.name).sort(byC)
    if (!names.length) return ''
    return 'only an administrator with manage can change this grant. ' + (names.length === 1 ? `The team ${names[0]} grants this namespace.` : `The teams ${names.join(', ')} grant this namespace.`)
  }
  // ownsNamespace: 404 when the namespace is not pinned here; 403 when the caller is not the owner.
  const sharable = (ns) => {
    const n = nsIn(ns)
    if (!n) return [404, 'namespace not in this tenant']
    const owner = memberships.find((x) => x.id === n.owner_membership_id)
    // sponsorOwns (#47 invitations.go): only an `own` sponsor acts as the owner.
    const sponsorOwns = !!owner && identities.get(owner.username)?.sponsor === me.username && identities.get(owner.username)?.sponsor_access === 'own'
    if (n.owner_membership_id !== me.id && !sponsorOwns) return [403, "only the namespace's owner, its sponsor, or a tenant admin may share it"]
    return null
  }
  if (p === '/api/v1/tenant/grants') {
    if (M === 'GET') {
      const want = url.searchParams.get('namespace')
      const who = url.searchParams.get('username')
      const mineNs = new Set(tenantNs().filter((n) => n.owner_membership_id === me.id).map((n) => n.namespace))
      const seats = inTenant(T)
      // One row for each direct grant (source direct; replaces_team only when it hides a team
      // grant), then one for each team grant of each seat of the team (access read or write).
      const direct = grants.filter((g) => seats.some((m) => m.id === g.membership_id))
        .map((g) => {
          const hides = teamGrantsFor(T, seats.find((m) => m.id === g.membership_id), g.namespace).some((tg) => nsIn(tg.namespace))
          return { membership_id: g.membership_id, username: g.username, namespace: g.namespace, access: g.access, kinds: g.kinds || [], created_at: g.created_at, source: 'direct', ...(hides ? { replaces_team: true } : {}) }
        })
      const viaTeams = teamGrants.flatMap((tg) => (teamNamed(T, tg.team)?.members || []).map((id) => seats.find((m) => m.id === id)).filter(Boolean)
        .filter(() => nsIn(tg.namespace))
        .map((m) => ({ membership_id: m.id, username: m.username, namespace: tg.namespace, access: tg.access, kinds: tg.access === 'write' ? tg.kinds || [] : [], created_at: tg.created_at, source: tg.team })))
      const list = [...direct, ...viaTeams].filter((g) => (manage || mineNs.has(g.namespace)) && (!want || g.namespace === want) && (!who || g.username === who))
        .sort((x, y) => y.created_at.localeCompare(x.created_at))
      return json(res, 200, { grants: list })
    }
    if (M === 'DELETE') {
      const ns = url.searchParams.get('namespace') || ''
      if (!manage) { const no = sharable(ns); if (no) return refuse(no[0], no[1]) }
      const username = url.searchParams.get('username') || ''
      if (!identities.has(username)) return json(res, 404, { error: 'unknown identity' })
      const m = inTenant(T).find((x) => x.username === username)
      if (!m) return json(res, 404, { error: 'not a member of this tenant' })
      const over = directOverTeam(m, ns)
      if (over) return json(res, 403, { error: over })
      const k = grants.findIndex((g) => g.membership_id === m.id && g.namespace === ns)
      if (k < 0) return json(res, 404, { error: 'unknown grant' })
      grants.splice(k, 1)
      return json(res, 200, { revoked: { username, namespace: ns } })
    }
    if (M === 'POST') {
      const b = await readBody(req)
      const ok = b && typeof b === 'object' && typeof b.username === 'string' && b.username && typeof b.namespace === 'string' && b.namespace
        && (b.access === undefined || b.access === null || typeof b.access === 'string') && (b.kinds === undefined || b.kinds === null || (Array.isArray(b.kinds) && b.kinds.every((k) => typeof k === 'string')))
      if (!ok) return json(res, 400, { error: 'body must be {username, namespace, access, kinds?}' })
      if (b.access !== 'read' && b.access !== 'write' && b.access !== 'none') return json(res, 400, { error: 'access must be read, write, or none' })
      // A none has no kinds: a list that is not empty is 400, before any other check, and an empty one is no kinds (identity.go).
      if (b.access === 'none' && b.kinds?.length > 0) return json(res, 400, { error: 'a grant of none has no kinds' })
      if (b.access === 'none') b.kinds = undefined
      const setKinds = b.kinds !== undefined && b.kinds !== null
      if (setKinds) {
        if (!manage) return json(res, 403, { error: KINDS_ADMIN_ONLY })
        if (b.access === 'read' && b.kinds.length > 0) return json(res, 400, { error: 'kinds need access write: a read grant has no kinds' })
        const bad = kindsError(b.kinds)
        if (bad) return json(res, 400, { error: bad })
      }
      if (!manage) { const no = sharable(b.namespace); if (no) return json(res, no[0], { error: no[1] }) }
      if (!identities.has(b.username)) return json(res, 404, { error: 'unknown identity' })
      const m = inTenant(T).find((x) => x.username === b.username)
      if (!m) return json(res, 404, { error: 'not a member of this tenant' })
      if (m.retired_at) return json(res, 404, { error: 'not a live member' })
      if (!nsIn(b.namespace)) return json(res, 404, { error: 'namespace not in this tenant' })
      const over = directOverTeam(m, b.namespace)
      if (over) return json(res, 403, { error: over })
      // one grant for each (seat, namespace): no field keeps the stored kinds; read clears them
      const had = grants.find((x) => x.membership_id === m.id && x.namespace === b.namespace)
      if (had) Object.assign(had, { access: b.access, kinds: b.access !== 'write' ? [] : setKinds ? [...b.kinds] : had.kinds || [] })
      else grants.push({ membership_id: m.id, username: m.username, namespace: b.namespace, access: b.access, kinds: setKinds && b.access === 'write' ? [...b.kinds] : [], created_at: new Date().toISOString() })
      return json(res, 200, { granted: { username: b.username, namespace: b.namespace, access: b.access, ...(setKinds && b.access !== 'none' ? { kinds: b.kinds } : {}) } })
    }
  }
  if (p === '/api/v1/cluster/namespaces' && M === 'GET') {
    const q = (url.searchParams.get('q') || '').toLowerCase()
    const owner = url.searchParams.get('owner')
    const limit = Number(url.searchParams.get('limit') || 100)
    const offset = Number(url.searchParams.get('offset') || 0)
    const inTags = (n) => url.searchParams.get('tags') === 'true' && (n.scope?.tags || []).some((t) => t.toLowerCase().includes(q))
    if (url.searchParams.get('deleted') === 'true') {
      const rows = trashed().sort((x, y) => x.purge_after.localeCompare(y.purge_after)).map(trashRow)
      return json(res, 200, { count: rows.length, namespaces: rows, retention_days: RETENTION })
    }
    // ?scope= without q: the namespaces whose scope contains every pair, as
    // jsonb @> does; newest first, no offset, no page_cap (FindByScope).
    if (!url.searchParams.has('q')) {
      let want
      try { want = JSON.parse(url.searchParams.get('scope') || '{}') } catch { want = null }
      if (!want || typeof want !== 'object' || Array.isArray(want)) return json(res, 400, { error: 'scope must be a JSON object' })
      const holds = (have, w) => (Array.isArray(w) ? Array.isArray(have) && w.every((x) => have.some((h) => holds(h, x)))
        : w && typeof w === 'object' ? !!have && typeof have === 'object' && !Array.isArray(have) && Object.entries(w).every(([k, v]) => Object.hasOwn(have, k) && holds(have[k], v))
          : have === w)
      const rows = tenantNs().filter((n) => holds(n.scope || {}, want)).sort((x, y) => y.pinned_at.localeCompare(x.pinned_at)).slice(0, limit)
      return json(res, 200, { count: rows.length, namespaces: rows })
    }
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
  const back = /^\/api\/v1\/cluster\/namespaces\/([^/]+)\/restore$/.exec(p)
  if (back && M === 'POST') {
    const n = trashed().find((x) => x.namespace === back[1])
    if (!n) return json(res, 404, { error: 'namespace not in the trash' })
    if (!daysLeft(n)) return json(res, 410, { error: 'the retention window has closed; this namespace is being purged', code: 'namespace_purge_due', namespace: n.namespace })
    for (const k of ['deleted_at', 'deleted_by', 'purge_after']) delete n[k]
    return json(res, 200, { namespace: n.namespace, restored: true, cordoned: false, members: [] })
  }
  const nsOne = /^\/api\/v1\/cluster\/namespaces\/([^/]+)$/.exec(p)
  if (nsOne) {
    const n = tenantNs().find((x) => x.namespace === nsOne[1]) || (M === 'GET' && trashed().find((x) => x.namespace === nsOne[1]))
    if (!n) return fail(res, 404, 'not_found', 'namespace not found')
    if (M === 'GET') return json(res, 200, n)
    if (M === 'PATCH') { const b = await readBody(req); Object.assign(n.scope, b.scope || {}); return json(res, 200, n) }
    if (M === 'DELETE') return json(res, 200, trashRow(trash(n, me, RETENTION)))
  }
  return fail(res, 404, 'not_found', 'no such route in the mock')
}

http.createServer((req, res) => route(req, res).catch((e) => fail(res, 500, 'internal', String(e)))).listen(PORT, process.env.MOCK_HOST, () => { // MOCK_HOST=127.0.0.1: this machine only
  console.log(`user-console mock directory on http://localhost:${PORT}`)
})
