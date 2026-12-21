// Cluster API client. Base URL is empty by default so requests are same-origin
// (the container's nginx proxies /api to the cluster and injects the control
// token; the Vite dev server proxies /api too). Override with VITE_CLUSTER_URL.
import { refusedText, toCheck } from './components/namespaces/transfers.js'
const BASE = import.meta.env.VITE_CLUSTER_URL || ''
const enc = encodeURIComponent

// SR-27: nginx's /api/ proxy (ui/nginx.conf.template) refuses any mutating
// request without this header — a cross-site form can't set a custom
// header, and a cross-site fetch that does forces a CORS preflight this
// origin never satisfies. Sent on every call, not just mutations, so a
// GET made some other way never quietly loses it.
const CONSOLE_HEADER = { 'X-Requested-With': 'statefs-console' }

// failed: an error that also carries the HTTP status, for a caller that has
// its own words for one (lib/allowedKinds.js limitErrorWords).
const failed = (message, status) => Object.assign(new Error(message), { status })

async function get(path) {
  const res = await fetch(BASE + path, { headers: { Accept: 'application/json', ...CONSOLE_HEADER } })
  if (!res.ok) throw failed(`${path} -> ${res.status}`, res.status)
  return res.json()
}

// getSignal is `get` with an optional AbortSignal — the namespaces tab's
// listing fires on every filter keystroke and page change, so a caller
// needs to cancel a request whose answer would otherwise land after a
// newer one already has (App's other panels poll on a fixed timer and
// never needed this).
async function getSignal(path, signal) {
  const res = await fetch(BASE + path, { headers: { Accept: 'application/json', ...CONSOLE_HEADER }, signal })
  if (!res.ok) throw new Error(`${path} -> ${res.status}`)
  return res.json()
}

async function send(method, path, body) {
  const res = await fetch(BASE + path, {
    method,
    headers: { ...CONSOLE_HEADER, ...(body != null ? { 'Content-Type': 'application/json' } : {}) },
    body: body != null ? JSON.stringify(body) : undefined,
  })
  let data = null
  try { data = await res.json() } catch { /* no body */ }
  if (!res.ok) throw failed((data && data.error) || `${method} ${path} -> ${res.status}`, res.status)
  return data
}

// sendExpect is `send` without the throw-on-non-2xx: the RFC-0023 move
// routes answer a MEANINGFUL body on several non-200 statuses (409 carries
// the refused plan or reversal outcome, exactly what a dry run would have
// shown; 503/403 carry a stable `code` the console reads rather than
// string-matches) — `send`'s own contract of "non-2xx throws and drops the
// body" would discard the one thing these callers need most. Every other
// mutating route in this file keeps using `send`.
//
// It never throws, and never times out of its own accord. Both matter for
// a bulk move:
//
//   * NO TIMEOUT. One move is one transaction holding a row lock on every
//     namespace it touches — RFC-0023 §8 measured ~12s for 3,000 against a
//     local Postgres, longer across a network. `fetch` has no default
//     deadline and this must not add one: aborting the request would not
//     abort the TRANSACTION, so a client-side timeout would only hide an
//     outcome that still committed. The real bound is the console nginx's
//     own `proxy_read_timeout` (180s), which surfaces as a 504 the caller
//     handles as "unknown outcome" rather than as a failure.
//   * `status: 0` for a TRANSPORT failure (connection refused, socket
//     dropped, DNS). The request may or may not have reached the server,
//     so the caller must treat it as "outcome unknown" — never as "it did
//     not happen". Throwing would have made the two indistinguishable at
//     the call site, which on a real run is the difference between
//     "retry" and "check the history first".
//
// `data` is null when the body is not JSON at all — which is exactly what
// an nginx-generated 504/502 page is.
async function sendExpect(method, path, body) {
  let res
  try {
    res = await fetch(BASE + path, {
      method,
      headers: { Accept: 'application/json', ...CONSOLE_HEADER, ...(body != null ? { 'Content-Type': 'application/json' } : {}) },
      body: body != null ? JSON.stringify(body) : undefined,
    })
  } catch (e) {
    return { status: 0, data: null, transportError: String(e?.message || e) }
  }
  let data = null
  try { data = await res.json() } catch { /* not JSON — an nginx error page, say */ }
  return { status: res.status, data }
}

// Operator calls INSIDE a tenant name it explicitly (RFC-0011 §6a: the
// operator manages any tenant directly, no impersonation).
const inTenant = (path, tenant, extra = '') => `${path}?tenant=${enc(tenant)}${extra}`

export const api = {
  stats: () => get('/api/v1/cluster/stats'),
  info: () => get('/api/v1/cluster/info'),
  nodes: () => get('/api/v1/cluster/nodes'),
  metrics: () => get('/api/v1/cluster/metrics'),
  telemetryHistory: (window = '15m', max = 150) =>
    get(`/api/v1/cluster/telemetry/history?window=${window}&max=${max}`),
  events: (limit = 80) => get('/api/v1/cluster/events?limit=' + limit),
  nodeDetail: (id) => get('/api/v1/cluster/nodes/' + enc(id)),

  // --- replication groups (a group id IS a node_id) ---
  group: (id) => get('/api/v1/cluster/groups/' + enc(id) + '/instances'),
  groupNamespaces: (id) => get('/api/v1/cluster/groups/' + enc(id) + '/namespaces'),
  groupTerms: (id) => get('/api/v1/cluster/groups/' + enc(id) + '/terms'),
  promote: (id, instanceId, reason) =>
    send('POST', '/api/v1/cluster/groups/' + enc(id) + '/promote',
      { instance_id: instanceId, reason: reason || 'console' }),

  // --- identity (RFC-0011 v2), operator plane; nginx injects the cluster token ---
  tenants: () => get('/api/v1/cluster/tenants'),
  createTenant: (slug, display_name, admin) =>
    send('POST', '/api/v1/cluster/tenants', { slug, display_name, admin }),
  deleteTenant: (slug) => send('DELETE', '/api/v1/cluster/tenants/' + enc(slug)),
  // RFC-0019: rename the tenant's DISPLAY name. The slug never changes —
  // it is the tenant's identity in every URL, token claim and namespace
  // scope — so this route touches nothing else.
  renameTenant: (slug, display_name) =>
    send('PATCH', '/api/v1/cluster/tenants/' + enc(slug), { display_name }),
  members: (tenant) => get(inTenant('/api/v1/tenant/members', tenant)),
  addMember: (tenant, body) => send('POST', inTenant('/api/v1/tenant/members', tenant), body),
  setAdmin: (tenant, name, is_admin) =>
    send('PATCH', inTenant('/api/v1/tenant/members/' + enc(name), tenant), { is_admin }),
  // RFC-0019 §17 (D-A12): the act.as GRANT on an application's own
  // _cluster seat — operator-only, off by default, and read fresh on
  // every exchange, so turning it off ends new delegation at once.
  setActAs: (tenant, name, act_as) =>
    send('PATCH', inTenant('/api/v1/tenant/members/' + enc(name), tenant), { act_as }),
  removeMember: (tenant, name) => send('DELETE', inTenant('/api/v1/tenant/members/' + enc(name), tenant)),
  // purgeMember removes an already-revoked application's row outright
  // (RFC-0019 review F6): the tenants it made lose their "created by"
  // link. Refused (409) on a still-live seat — revoke first.
  purgeMember: (tenant, name) => send('DELETE', inTenant('/api/v1/tenant/members/' + enc(name), tenant, '&purge=true')),
  resetPassword: (tenant, name, password) =>
    send('POST', inTenant('/api/v1/tenant/members/' + enc(name) + '/password', tenant), { password }),
  authenticators: (tenant, username) =>
    get(inTenant('/api/v1/tenant/authenticators', tenant, '&username=' + enc(username))),
  addAuthenticator: (tenant, body) => send('POST', inTenant('/api/v1/tenant/authenticators', tenant), body),
  revokeAuthenticator: (tenant, id, username) =>
    send('DELETE', inTenant('/api/v1/tenant/authenticators/' + enc(id), tenant, '&username=' + enc(username))),
  enrollToken: (tenant, username, caps, generatePassphrase) =>
    send('POST', inTenant('/api/v1/tenant/enroll-tokens', tenant), generatePassphrase ? { username, caps, generate_passphrase: true } : { username, caps }),

  // allowed kinds (RFC-0035, lib/allowedKinds.js): the rules replace the ones
  // before; remove = no limits again. The grants say which accounts have
  // by_grant kinds; this console only reads them.
  namespaceMeta: (ns) => get('/api/v1/cluster/namespaces/' + enc(ns)),
  namespaceGrants: (tenant, ns) => get(inTenant('/api/v1/tenant/grants', tenant, '&namespace=' + enc(ns))),
  setAllowedKinds: (ns, { everyone, by_grant }) => send('PUT', '/api/v1/cluster/namespaces/' + enc(ns) + '/allowed-kinds', { everyone, by_grant }),
  removeAllowedKinds: (ns) => send('DELETE', '/api/v1/cluster/namespaces/' + enc(ns) + '/allowed-kinds'),
  // keptDays: for how many days this tenant's deleted namespaces can be restored.
  // 0 when the directory removes them at once (its 503 says so; a proxy's 503 in a
  // restart does not), or when it is too old to know ?deleted=true: it then
  // answers its ordinary list, with no retention_days.
  keptDays: async (tenant) => {
    const path = '/api/v1/cluster/namespaces?deleted=true&tenant=' + enc(tenant)
    const { status, data, transportError } = await sendExpect('GET', path)
    if (status === 200 && data) return Number(data.retention_days) || 0
    if (status === 503 && data?.error === 'namespace trash not enabled') return 0
    throw failed(transportError || data?.error || `${path} -> ${status}`, status)
  },
  deleteNamespace: (ns) =>
    send('DELETE', '/api/v1/cluster/namespaces/' + enc(ns)),
  cordonNamespace: (ns, on) =>
    send('POST', '/api/v1/cluster/namespaces/' + enc(ns) + (on ? '/cordon' : '/uncordon')),
  // The transfer routes (RFC-0036): the dry run answers {check}; a start
  // answers 202 {transfer} or 409 {check} with the refusals.
  checkMove: (ns, targetGroup) =>
    send('POST', '/api/v1/cluster/namespaces/' + enc(ns) + '/transfers', { target_group: targetGroup, dry_run: true }).then(toCheck),
  startMove: async (ns, targetGroup) => {
    const { status, data, transportError } = await sendExpect('POST', '/api/v1/cluster/namespaces/' + enc(ns) + '/transfers', { target_group: targetGroup, dry_run: false })
    if (transportError) throw failed(transportError, 0)
    if (status === 202 && data?.transfer) return data.transfer
    throw failed(status === 409 ? refusedText(data) : (data?.error || `start move -> ${status}`), status)
  },
  namespaceTransfers: (ns) => get('/api/v1/cluster/namespaces/' + enc(ns) + '/transfers'),
  transfer: (id) => get('/api/v1/cluster/transfers/' + enc(id)),
  cancelTransfer: (id) => send('POST', '/api/v1/cluster/transfers/' + enc(id) + '/cancel'),
  // namespaceIndexes: the operator's per-namespace index panel
  // (GET .../namespaces/{ns}/indexes, handleNamespaceIndexesDetail) — the
  // declaration joined with every group member's reported state, the
  // namespace's head, and each member's lag. Operator-gated like the
  // namespace listing; read-only (no declare/drop here — PATCH .../indexes
  // is the declaration route, untouched by this console tab).
  namespaceIndexes: (ns) => get('/api/v1/cluster/namespaces/' + enc(ns) + '/indexes'),
  removeInstance: (id, instanceId) =>
    send('DELETE', '/api/v1/cluster/groups/' + enc(id) + '/instances/' + enc(instanceId)),

  // --- RFC-0023: bulk namespace move between tenants (operator console tab) ---
  // findNamespacesOperator's combined viewer: ?tenant=&group=&q=&scope=&owner=&order=&limit=&offset=.
  // Every key is optional; omitted keys are left out of the query string
  // entirely rather than sent empty, so the server's own "" = no filter
  // default is what actually runs. An EMPTY scope object is dropped too:
  // `?scope={}` parses to an empty map and filters nothing, but it is
  // noise in the log and in a copied URL.
  namespacesFind: (params = {}, signal) => {
    const qs = new URLSearchParams()
    for (const [k, v] of Object.entries(params)) {
      if (v === '' || v == null) continue
      if (typeof v === 'object') {
        if (Object.keys(v).length === 0) continue
        qs.set(k, JSON.stringify(v))
        continue
      }
      qs.set(k, String(v))
    }
    return getSignal(`/api/v1/cluster/namespaces?${qs.toString()}`, signal)
  },
  // namespaceMove: dry_run defaults true server-side when the key is
  // omitted — callers pass it explicitly here so a dry run and a real run
  // read the same either way. Returns {status, data}: 200 is a plan (dry
  // run, or a clean real run); 409 is a plan too (a real run some
  // namespaces refused — nothing written); 503/403 carry {error, code}
  // (console_credential_unset / console_only) with no plan at all. The
  // caller switches on `status`, never throws-and-loses the body.
  namespaceMove: (body) => sendExpect('POST', '/api/v1/cluster/namespaces/move', body),
  namespaceMoveReverse: (batchId, note) => sendExpect('POST', '/api/v1/cluster/namespaces/move/' + enc(batchId) + '/reverse', note ? { note } : undefined),
  namespaceMoves: (limit = 500) => sendExpect('GET', '/api/v1/cluster/namespaces/moves?limit=' + limit),

  async route(stateID) {
    const res = await fetch(BASE + '/api/v1/cluster/route/' + enc(stateID), {
      headers: { Accept: 'application/json', ...CONSOLE_HEADER },
    })
    if (res.status === 404) return { found: false }
    if (!res.ok) throw new Error(`route -> ${res.status}`)
    return { found: true, ...(await res.json()) }
  },

  // --- operator admin verbs (token injected by nginx in the container) ---
  cordon: (id) => send('POST', '/api/v1/cluster/nodes/' + enc(id) + '/cordon'),
  uncordon: (id) => send('POST', '/api/v1/cluster/nodes/' + enc(id) + '/uncordon'),
  evict: (id, force = false) => send('DELETE', '/api/v1/cluster/nodes/' + enc(id) + (force ? '?force=true' : '')),
  repin: (stateID, nodeID) => send('POST', '/api/v1/cluster/state/' + enc(stateID) + '/repin', { node_id: nodeID, without_data: true }),
}
