// flow.js — where a person goes after signing in (RFC-0031 phase 1).
//
//   signed in at the provider: the directory redeemed the code
//   (POST /auth/oidc/code, sso.js) and answered the id_token, and an
//   acting token when its exchange could pick an organization alone
//     → POST /api/v1/account          ensure the account (idempotent)
//       403 signup_closed, signup "invite" (a new person, invitation-only
//       sign-up): a pending invitation link is redeemed (that creates the
//       account); without one, the account screen asks for the link or
//       code. signup "closed": the refusal is the sign-in error.
//     → a pending invitation link?    redeem it, enter that organization
//     → OIDC_TENANT configured?       enter it (the single-tenant deployment)
//     → one organization              enter it
//     → none, or several              the account screen (create · join · pick)
//
// A directory without the account routes (404/405 on /api/v1/account)
// keeps the sign-in it always had: exchange the id_token with no tenant;
// "choose a tenant" offers the list, `no_seat` lands on the account screen.
//
// Every outcome is a plain object the App routes on:
//   { to: 'org', tenant }       inside an organization
//   { to: 'account', account? } the account screen
//   { to: 'choose', memberships } pick one (legacy directory)
import { api, session, setIdToken, adoptIdTokenExchange, ChooseTenant, noSeat } from '../api'

const JOIN = 'statefs_join'

// The invitation token waits in sessionStorage across the provider's
// round trip only (this tab, this origin), like sso.js's PKCE state, and
// is removed the moment it is redeemed or the person signs out.
export const pendingJoin = () => sessionStorage.getItem(JOIN) || ''
export const holdJoin = (token) => (token ? sessionStorage.setItem(JOIN, token) : sessionStorage.removeItem(JOIN))
export const dropJoin = () => sessionStorage.removeItem(JOIN)

// missing: a directory without the account routes (404/405), or with
// them but no account store (503 accounts_disabled).
const missing = (e) => e && (e.status === 404 || e.status === 405 || (e.status === 503 && e.code === 'accounts_disabled'))

// candidates: the organizations an account can enter — its own seats and
// the tenants the trust file maps the token to directly.
export function candidates(account) {
  if (!account) return []
  const seen = new Set()
  const out = []
  for (const t of account.tenants || []) { if (!seen.has(t.slug)) { seen.add(t.slug); out.push(t) } }
  for (const slug of account.mapped_tenants || []) { if (!seen.has(slug)) { seen.add(slug); out.push({ slug, display_name: slug, mapped: true }) } }
  return out
}

// enter goes into an organization, reusing the acting token already held
// for it (the one the code exchange minted) instead of exchanging again.
async function enter(tenant) {
  if (session.active() && session.tenant() === tenant) return { to: 'org', tenant }
  try {
    await api.enter(tenant)
    return { to: 'org', tenant }
  } catch (e) {
    if (noSeat(e)) return { to: 'account' }
    throw e
  }
}

// byInvitation: the directory's sign-up is by invitation and this person
// has no account yet (403 signup_closed, signup "invite").
export const byInvitation = (e) => !!e && e.code === 'signup_closed' && e.signup === 'invite'

// legacy: the directory has no account routes.
async function legacy(configTenant) {
  try {
    await api.enter(configTenant || '')
    return { to: 'org', tenant: session.tenant() }
  } catch (e) {
    if (e instanceof ChooseTenant) return { to: 'choose', memberships: e.memberships }
    if (noSeat(e)) return { to: 'account' }
    throw e
  }
}

// afterIdToken routes a person who just signed in at the provider.
// exchanged is the code exchange's acting-token answer, when it had one:
// it is kept only when the person lands in that organization, so the
// account screen holds no acting token, as before.
export async function afterIdToken(idToken, { configTenant = '', exchanged = null } = {}) {
  if (!exchanged) {
    setIdToken(idToken)
    return route(configTenant)
  }

  adoptIdTokenExchange(idToken, exchanged)
  const out = await route(configTenant)
  if (out.to !== 'org') api.leaveActing()
  return out
}

// route is where a signed-in person goes (the table at the top).
async function route(configTenant) {
  let account = null
  try {
    account = await api.account.ensure()
  } catch (e) {
    if (byInvitation(e)) return pendingJoin() ? redeemAndEnter(pendingJoin()) : { to: 'account' }
    if (!missing(e)) throw e
    return legacy(configTenant)
  }

  const join = pendingJoin()
  if (join) return redeemAndEnter(join)
  // A configured organization is entered directly; an account with no
  // seat there (401/403) lands on the account screen instead.
  if (configTenant) return enter(configTenant).catch((e) => { if (e.status === 401 || e.status === 403) return { to: 'account', account }; throw e })
  const orgs = candidates(account)
  if (orgs.length === 1) return enter(orgs[0].slug)
  return { to: 'account', account }
}

// redeemAndEnter joins with an invitation token and enters the
// organization it seats the person in. A failed redemption keeps the
// person signed in (on the account screen) with the reason.
export async function redeemAndEnter(token) {
  try {
    const out = await api.account.redeem(token)
    dropJoin()
    await api.account.get().catch(() => null) // the new organization's name
    return enter(out.tenant.slug)
  } catch (e) {
    dropJoin()
    if (e.code === 'already_member') return { to: 'account', notice: 'You already belong to that organization — pick it below.' }
    return { to: 'account', error: joinError(e) }
  }
}

// INVITE_ONLY: what a person with no account is told under invitation-only
// sign-up (the account screen's own heading says the same).
export const INVITE_ONLY = 'Sign-up is by invitation. Paste your invitation link or code'

// joinError: the words for a redemption the server refused (by code).
export function joinError(e) {
  switch (e && e.code) {
    // one answer for unknown, expired, revoked and used up — as the server gives it
    case 'invitation_not_found': return 'That invitation link or code is not valid — it may be mistyped, expired, revoked or used up. Ask for a new one.'
    case 'invitation_email_mismatch': return 'That invitation is for another email address. Sign in with the account it was sent to.'
    case 'signup_closed': return e.signup === 'invite' ? INVITE_ONLY : 'Sign-up is closed on this installation.'
    case 'invalid_credentials': return 'Your sign-in has expired — sign in again.'
    default: return String((e && e.message) || e)
  }
}
