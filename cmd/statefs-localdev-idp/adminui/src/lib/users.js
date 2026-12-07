// users.js — the admin page's rules about a user, kept apart from React
// so vitest pins them: the form a dialog edits, the checks it runs before
// it posts (the provider checks everything again), the extra claims as
// "name=value" tags, and the words the tables show.

// The provider's own rules (pkg/localdevidp/store.go): a username is 1 to
// 63 of a-z, 0-9, '.', '_' and '-', starting with a letter or digit; a
// password is 8 to 72 bytes.
export const USERNAME_RE = /^[a-z0-9][a-z0-9._-]{0,62}$/
export const MIN_PASSWORD = 8
export const MAX_PASSWORD = 72

// Claims the provider sets itself; an extra claim may not name one
// (admin.go: ReservedClaim and loginSetClaims).
export const RESERVED_CLAIMS = new Set([
  'iss', 'aud', 'exp', 'nbf', 'iat', 'jti', 'local_development_only', 'scope', 'groups', 'sub', 'firm',
  'email', 'email_verified', 'preferred_username', 'given_name', 'family_name', 'name', 'auth_time', 'nonce', 'azp',
])

export const BLANK = {
  username: '', email: '', password: '', given_name: '', family_name: '',
  subject: '', firm: '', scope: '', groups: [], claims: [],
}

// formOf answers the dialog's form for a user from the API (or a blank one).
export function formOf(user) {
  if (!user) return { ...BLANK }
  return {
    username: user.username, email: user.email, password: '',
    given_name: user.given_name || '', family_name: user.family_name || '',
    subject: user.subject || '', firm: user.firm || '', scope: user.scope || '',
    groups: [...(user.groups || [])], claims: claimsToTags(user.claims),
  }
}

// claimsToTags answers {team: 'core'} as ['team=core'], sorted.
export function claimsToTags(claims) {
  return Object.entries(claims || {}).map(([k, v]) => `${k}=${v}`).sort()
}

// tagsToClaims answers ['team=core'] as {claims: {team: 'core'}}, or
// {error} for a tag with no name, no '=', or a name the provider sets.
export function tagsToClaims(tags) {
  const claims = {}
  for (const tag of tags || []) {
    const at = tag.indexOf('=')
    const name = at > 0 ? tag.slice(0, at).trim() : ''
    if (!name) return { error: `"${tag}" is not name=value` }
    if (RESERVED_CLAIMS.has(name)) return { error: `the provider sets "${name}" itself` }
    claims[name] = tag.slice(at + 1)
  }
  return { claims }
}

// check answers what is wrong with the form, or ''. editing: the user
// exists (no username to check; an empty password keeps the old one).
export function check(form, editing) {
  const username = form.username.trim().toLowerCase()
  if (!editing && !USERNAME_RE.test(username)) return 'a username is 1 to 63 of a-z, 0-9, ".", "_" and "-", starting with a letter or digit'
  if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(form.email.trim())) return 'an email is one address like ana@example.test'
  const pw = new TextEncoder().encode(form.password).length
  if (!editing && pw === 0) return 'a new user needs a password'
  if (pw > 0 && (pw < MIN_PASSWORD || pw > MAX_PASSWORD)) return `a password is ${MIN_PASSWORD} to ${MAX_PASSWORD} bytes`
  const { error } = tagsToClaims(form.claims)
  return error || ''
}

// toInput answers the form as the API's user body. An empty password is
// left out: on an edit it keeps the one the user has.
export function toInput(form) {
  const body = {
    username: form.username.trim().toLowerCase(),
    email: form.email.trim(),
    given_name: form.given_name.trim(),
    family_name: form.family_name.trim(),
    subject: form.subject.trim(),
    firm: form.firm.trim(),
    scope: form.scope.trim().split(/\s+/).filter(Boolean).join(' '),
    groups: form.groups.map((g) => g.trim()).filter(Boolean),
    claims: tagsToClaims(form.claims).claims || {},
  }
  if (form.password) body.password = form.password
  return body
}

// fullName answers "given family", either alone, or ''.
export const fullName = (u) => [u.given_name, u.family_name].filter(Boolean).join(' ')

// matchesUser answers whether q (any case) is in the user's username,
// email, name or subject.
export function matchesUser(u, q) {
  const needle = q.trim().toLowerCase()
  if (!needle) return true
  return [u.username, u.email, fullName(u), u.sub].some((s) => (s || '').toLowerCase().includes(needle))
}

// ORIGINS: how a user came to be, as the table says it.
export const ORIGINS = { seed: 'Seed', admin: 'Admin page', signup: 'Sign-up page', cli: 'Command line' }

// GRANTS: how an id_token was issued, as the activity table says it.
export const GRANTS = {
  authorization_code: 'Browser sign-in',
  'urn:ietf:params:oauth:grant-type:device_code': 'Device code',
  refresh_token: 'Refresh',
  mint: 'Mint form',
  admin: 'Admin test token',
}

export const grantLabel = (g) => GRANTS[g] || g || '—'

// claimItems answers decoded claims as KeyValueList rows, the standard
// ones first; a time claim also shows as a date.
const FIRST = ['sub', 'email', 'name', 'preferred_username', 'scope', 'groups', 'aud', 'azp', 'iss', 'iat', 'exp', 'auth_time']
const TIMES = new Set(['iat', 'exp', 'nbf', 'auth_time'])
export function claimItems(claims) {
  const keys = Object.keys(claims || {})
  const rank = (k) => (FIRST.includes(k) ? FIRST.indexOf(k) : FIRST.length)
  keys.sort((a, b) => rank(a) - rank(b) || a.localeCompare(b))
  return keys.map((k) => ({ label: k, value: claimValue(k, claims[k]), mono: true }))
}

function claimValue(k, v) {
  if (TIMES.has(k) && typeof v === 'number') return `${v} (${new Date(v * 1000).toISOString().replace('.000Z', 'Z')})`
  if (typeof v === 'string') return v
  return JSON.stringify(v)
}

// ago answers a short "how long ago" for an ISO time, against now.
export function ago(iso, now = Date.now()) {
  const s = Math.max(0, Math.round((now - new Date(iso).getTime()) / 1000))
  if (s < 60) return `${s}s ago`
  if (s < 3600) return `${Math.floor(s / 60)}m ago`
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`
  return `${Math.floor(s / 86400)}d ago`
}
