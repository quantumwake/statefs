// "Sign in with SSO": a GENERIC OpenID Connect public client, the
// authorization-code flow with PKCE (S256). Nothing here is specific to
// any provider: the kind demo points it at the local-development IdP's
// mock sign-in page, and a real deployment can point it at any OpenID
// Connect provider that supports public clients with PKCE and no client
// secret. No provider is named as verified.
//
// The round trip:
//   1. start(): read the issuer's discovery document (for the
//      authorization endpoint only), make a state, a nonce and a PKCE
//      verifier, keep them in sessionStorage (only for the round trip;
//      this tab, this origin), and send the browser to the authorization
//      endpoint.
//   2. the provider signs the person in and redirects to
//      <origin>/sso/callback?code=…&state=….
//   3. finish(): clean code/state out of the URL, check state, and hand
//      the code, the verifier, the redirect_uri and the nonce to the
//      DIRECTORY (POST /auth/oidc/code, same-origin through nginx's
//      /auth/). The directory redeems the code at the provider's token
//      endpoint server to server, verifies the id_token (signature, iss,
//      aud, exp, nonce) and answers what /auth/token answers for it, plus
//      the id_token for the account plane. The browser never calls the
//      token endpoint (so the provider need not answer CORS there) and
//      never sees the provider's access or refresh token.
//
// The configuration is read at runtime from /config.json, which the
// console's nginx renders from its environment (OIDC_ISSUER, …); with no
// issuer configured there is no SSO button.

import { load as loadConfig } from './lib/config'

const PENDING = 'statefs_sso_pending'
const CALLBACK = '/sso/callback'
// CODE_EXCHANGE is the directory's code route, same-origin (nginx proxies
// /auth/ to the directory).
const CODE_EXCHANGE = '/auth/oidc/code'

// config answers the SSO configuration, or null when none is set. It is
// the oidc block of the runtime /config.json (lib/config.js).
export const config = () => loadConfig().then((c) => c.oidc)

export const redirectURI = () => window.location.origin + CALLBACK

// isCallback: this page load is the provider sending the person back.
export const isCallback = () => window.location.pathname === CALLBACK

function b64url(bytes) {
  let s = ''
  for (const b of bytes) s += String.fromCharCode(b)
  return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

const random = (n = 32) => b64url(crypto.getRandomValues(new Uint8Array(n)))

async function challenge(verifier) {
  if (!crypto.subtle) throw new Error('SSO needs a secure context (https, or a localhost name)')
  const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(verifier))
  return b64url(new Uint8Array(digest))
}

async function discover(issuer) {
  const res = await fetch(issuer.replace(/\/$/, '') + '/.well-known/openid-configuration')
  if (!res.ok) throw new Error(`the identity provider's discovery answered HTTP ${res.status}`)
  const doc = await res.json()
  if (!doc.authorization_endpoint) throw new Error('the identity provider has no authorization endpoint')
  return doc
}

// start sends the browser to the provider's sign-in.
export async function start(cfg) {
  const doc = await discover(cfg.issuer)
  const pending = {
    state: random(), nonce: random(), verifier: random(48),
    issuer: doc.issuer || cfg.issuer, client_id: cfg.client_id, redirect_uri: redirectURI(),
  }
  sessionStorage.setItem(PENDING, JSON.stringify(pending))
  const q = new URLSearchParams({
    response_type: 'code', client_id: cfg.client_id, redirect_uri: pending.redirect_uri, scope: cfg.scope || 'openid',
    state: pending.state, nonce: pending.nonce, code_challenge: await challenge(pending.verifier), code_challenge_method: 'S256',
  })
  window.location.assign(doc.authorization_endpoint + (doc.authorization_endpoint.includes('?') ? '&' : '?') + q)
}

// codeRefusal: the words for a code exchange the directory refused
// before it had a verified id_token (by code).
function codeRefusal(status, out) {
  const code = out && out.code
  if (code === 'oidc_code_rejected') return `the identity provider refused the sign-in${out.provider_error ? ` (${out.provider_error})` : ''} — start again`
  if (code === 'oidc_provider_unavailable') return 'the identity provider is unavailable — try again in a moment'
  if (code === 'issuer_not_trusted' || code === 'client_not_registered' || code === 'redirect_uri_not_allowed') return `this console's sign-in is misconfigured (${code})`
  return `the directory refused the sign-in: ${(out && out.error) || 'HTTP ' + status}`
}

// finish completes the callback and answers { idToken, exchanged }: the
// verified id_token (the account plane's credential), and the directory's
// acting-token answer when its exchange succeeded (null when it chose no
// organization: several, none yet, sign-up by invitation — the account
// flow decides those). The URL is cleaned and the round-trip state
// removed whatever the outcome. A code is single-use, so a second call (a
// re-mounted screen) answers the first call's outcome rather than
// redeeming again.
let FINISHED = null
export function finish() {
  FINISHED = FINISHED || redeem()
  return FINISHED
}

async function redeem() {
  const q = new URLSearchParams(window.location.search)
  window.history.replaceState(null, '', '/')
  const pending = JSON.parse(sessionStorage.getItem(PENDING) || 'null')
  sessionStorage.removeItem(PENDING)

  if (!pending) throw new Error('no sign-in was in progress in this tab — start again')
  if (!q.get('state') || q.get('state') !== pending.state) throw new Error('the sign-in response does not match this tab (state) — start again')
  if (q.get('error')) throw new Error(`the identity provider refused: ${q.get('error_description') || q.get('error')}`)
  if (!q.get('code')) throw new Error('the identity provider returned no code')

  const res = await fetch(CODE_EXCHANGE, {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      issuer: pending.issuer, client_id: pending.client_id, code: q.get('code'),
      code_verifier: pending.verifier, redirect_uri: pending.redirect_uri, nonce: pending.nonce,
    }),
  })
  let out = null
  try { out = await res.json() } catch { /* empty */ }
  if (!out || !out.id_token) throw new Error(codeRefusal(res.status, out))

  const { id_token: idToken, ...answer } = out
  return { idToken, exchanged: res.ok && answer.token ? answer : null }
}
