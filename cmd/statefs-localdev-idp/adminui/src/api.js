// api.js — the provider's admin API (pkg/localdevidp/admin.go), same
// origin. The browser already holds the admin's Basic credentials (it
// asked for them to load this page) and sends them with every request
// under /admin/. A change carries X-Localdev-Idp-Admin: 1, which the
// provider requires so a cross-site form cannot make one.
const BASE = '/admin/api'
const CHANGE = { 'X-Localdev-Idp-Admin': '1' }

async function call(method, path, body) {
  const headers = method === 'GET' ? {} : { ...CHANGE }
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  const resp = await fetch(BASE + path, {
    method, headers, credentials: 'same-origin', cache: 'no-store',
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  if (resp.status === 204) return null
  const text = await resp.text()
  const data = text ? JSON.parse(text) : null
  if (!resp.ok) throw new Error((data && data.error) || `${method} ${path}: HTTP ${resp.status}`)
  return data
}

const user = (name) => `/users/${encodeURIComponent(name)}`

export const api = {
  info: () => call('GET', '/info'),
  users: () => call('GET', '/users').then((d) => d.users || []),
  create: (body) => call('POST', '/users', body),
  update: (name, body) => call('PUT', user(name), body),
  remove: (name) => call('DELETE', user(name)),
  testToken: (name) => call('POST', user(name) + '/token'),
  activity: () => call('GET', '/activity').then((d) => d.entries || []),
  clearActivity: () => call('DELETE', '/activity'),
  reset: () => call('POST', '/reset'),
  // exportSeed answers seed.json's text (the users, passwords as bcrypt hashes).
  exportSeed: async () => {
    const resp = await fetch(BASE + '/export', { credentials: 'same-origin', cache: 'no-store' })
    if (!resp.ok) throw new Error(`export: HTTP ${resp.status}`)
    return resp.text()
  },
}

export const errText = (e) => String((e && e.message) || e)
