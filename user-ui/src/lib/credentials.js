// credentials.js — the words for a refused credential mint.
//
// The directory refuses some api keys, public keys and enrollment URLs for
// a reason the person can act on, and names the reason in the JSON body's
// `code` (api.js ApiError). Two codes come from the identity-provider
// rules (cluster/pkg/api/idtoken.go):
//
//   identity_provider_session — the CALLER signed in through the identity
//     provider. A durable credential minted from that sign-in would keep
//     working after the provider stops vouching for the person, so the
//     directory refuses it (RFC-0034 lets some of these through as
//     sponsored credentials; the rest stay refused).
//   identity_provider_only — the TARGET member signs in only through the
//     identity provider, so it may hold no key and no password.
//
// credentialRefusal turns either into { lead, text, path }: what happened,
// why, and what the person can do instead. Any other error answers null
// and the caller shows the server's own message.

// signInHere is the supported path for a person: use the provider sign-in
// itself in the terminal and in programs; no key is necessary.
const signInHere = 'To use statefs from a terminal or a program, sign in there through the same identity provider: statefs login --directory <directory URL>, or parley profile create <name> --auth oidc --use, then parley login. Programs on that machine use that sign-in, so you need no key.'

// enrollAgent is the supported path for an agent or a service.
const enrollAgent = 'For an agent or a service, make an enrollment URL (Members, select the member, Make an enrollment URL) or an agent invitation. The private key stays on the host. If that is refused too, ask an operator to issue the credential.'

// credentialRefusal answers the explanation for a refused mint, or null.
// self: the credential was for the person's own seat. kind: the target
// member's kind (person, agent, service).
export function credentialRefusal(e, { self = false, kind = 'person' } = {}) {
  const code = e && e.code
  if (code === 'identity_provider_session') {
    return {
      lead: 'Not available from this sign-in.',
      text: 'You signed in through your identity provider. The directory does not issue this credential from that sign-in, because it could keep working after the provider stops vouching for you.',
      path: self || kind === 'person' ? signInHere : enrollAgent,
      detail: (e && e.message) || '',
    }
  }

  if (code === 'identity_provider_only') {
    return {
      lead: 'This member signs in only through the identity provider.',
      text: 'A member like this holds no API key, public key or password. Its access ends when the provider stops vouching for it.',
      path: signInHere,
      detail: '',
    }
  }

  return null
}

// refusalLine is credentialRefusal in one line, for the activity log.
export function refusalLine(e, opts) {
  const r = credentialRefusal(e, opts)
  if (!r) return String((e && e.message) || e)
  return `${r.lead} ${r.text}`
}

const DAY = 24 * 60 * 60 * 1000

// expiryWords says when a credential expires, relative to now: "expires
// in 90 days", "expires today", "expired"; '' when it never expires.
export function expiryWords(expiresAt, now = Date.now()) {
  if (!expiresAt) return ''
  const left = new Date(expiresAt).getTime() - now
  if (Number.isNaN(left)) return ''
  if (left <= 0) return 'expired'
  const days = Math.round(left / DAY)
  if (days < 1) return 'expires today'
  return days === 1 ? 'expires in 1 day' : `expires in ${days} days`
}

// providerSession: the acting token came from a sign-in through the
// identity provider. Keys minted from it are sponsored (RFC-0034): they
// always expire and work only while the person keeps signing in.
export const providerSession = (claims) => !!claims && claims.via === 'id_token'
