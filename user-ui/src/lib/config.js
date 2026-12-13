// config.js — the console's RUNTIME configuration, /config.json, which the
// console's nginx renders from its environment (the chart's userConsole
// values). Everything deployment- or provider-specific comes from here:
// the product name, the sign-in button's label, the identity provider,
// links. The defaults are generic — this console is open source and names
// no deployment and no provider.
//
//   {
//     "product":  { "name": "", "tagline": "", "docs": "", "support": "" },
//     "oidc":     { "issuer", "client_id", "tenant", "label", "scope" },
//     "clusters": "off" | "soon",
//     "plugins":  [{ "url": "https://plugin.example.com", "redirectOrigins": ["https://slack.com"] }]
//   }
//
// clusters: the side menu's "Clusters" entry (OrgShell). "off" (the
// default, and any value but "soon") shows nothing. "soon" shows the
// entry disabled, with the note "Coming soon": no page, no route, no
// API call. It is a placeholder for a feature this console does not have.
//
// plugins: the plugin services (docs/user-console-plugins.md). Each serves
// GET <url>/v1/plugin, a description the console draws a screen from. With
// none, the Plugins section is hidden. Each entry is {url, redirectOrigins}:
//   url              https only (http only on localhost or 127.0.0.1, for
//                    development); no user name, password, query or fragment
//   redirectOrigins  the https origins an install of this plugin may send
//                    the admin to. Absent: ["https://slack.com"]; [] (or only
//                    bad origins): none. This is the operator's choice: a
//                    plugin's description cannot add one.
// Also read: a plain URL string for an entry; and one string (what the
// container's CONSOLE_PLUGINS gives) with the entries separated by commas
// or spaces, each "url", "url|origin|origin", or "url|" (no origin). A bad
// URL drops its entry;
// a bad origin is dropped; a repeated URL is dropped.

export const DEFAULTS = {
  product: { name: 'statefs', tagline: 'Your organizations, namespaces, queries and credentials.', docs: '', support: '' },
  oidc: null,
  clusters: 'off',
  plugins: [],
}

// CLUSTERS are the values the clusters setting accepts.
export const CLUSTERS = ['off', 'soon']

// DEFAULT_REDIRECT_ORIGINS: where an install may send the admin when the
// operator names nothing for that plugin.
export const DEFAULT_REDIRECT_ORIGINS = ['https://slack.com']

const DEV_HOSTS = ['localhost', '127.0.0.1']

// pluginURL answers a plugin service's base URL without a trailing slash,
// or '' when the URL is not one this console calls with a token.
export function pluginURL(v) {
  if (typeof v !== 'string') return ''
  const raw = v.trim()
  if (!raw || /[\s?#\\]/.test(raw)) return ''
  let u
  try { u = new URL(raw) } catch { return '' }
  const dev = u.protocol === 'http:' && DEV_HOSTS.includes(u.hostname)
  if (u.protocol !== 'https:' && !dev) return ''
  if (u.username || u.password || u.search || u.hash) return ''
  return (u.origin + u.pathname).replace(/\/+$/, '')
}

// redirectOrigin answers an https origin (and nothing more), else ''.
export function redirectOrigin(v) {
  if (typeof v !== 'string') return ''
  let u
  try { u = new URL(v.trim()) } catch { return '' }
  if (u.protocol !== 'https:' || u.username || u.password) return ''
  if (u.pathname !== '/' || u.search || u.hash) return ''
  return u.origin
}

function entryOf(item) {
  if (typeof item === 'string') {
    const [url, ...origins] = item.trim().split('|')
    return entryOf({ url, redirectOrigins: origins.length ? origins : undefined })
  }
  if (!item || typeof item !== 'object') return null
  const url = pluginURL(item.url)
  if (!url) return null
  // Only an absent key means the default; [] (or only bad origins) allows none.
  const key = Object.hasOwn(item, 'redirectOrigins') ? 'redirectOrigins' : Object.hasOwn(item, 'redirect_origins') ? 'redirect_origins' : ''
  if (!key || item[key] === undefined) return { url, redirectOrigins: [...DEFAULT_REDIRECT_ORIGINS] }
  const given = Array.isArray(item[key]) ? item[key] : []
  return { url, redirectOrigins: [...new Set(given.map(redirectOrigin).filter(Boolean))] }
}

// pluginEntries reads the plugins setting into [{url, redirectOrigins}].
export function pluginEntries(v) {
  const items = Array.isArray(v) ? v : typeof v === 'string' ? v.split(/[\s,]+/) : []
  const out = []
  for (const e of items.map(entryOf)) if (e && !out.some((o) => o.url === e.url)) out.push(e)
  return out
}

// normalize fills the defaults in and drops an incomplete oidc block.
export function normalize(raw) {
  const c = raw && typeof raw === 'object' ? raw : {}
  const p = c.product && typeof c.product === 'object' ? c.product : {}
  const o = c.oidc && c.oidc.issuer && c.oidc.client_id ? c.oidc : null
  return {
    product: {
      name: p.name || DEFAULTS.product.name,
      tagline: p.tagline || DEFAULTS.product.tagline,
      docs: /^https?:\/\//.test(p.docs || '') ? p.docs : '',
      support: /^(https?:|mailto:)/.test(p.support || '') ? p.support : '',
    },
    oidc: o,
    clusters: CLUSTERS.includes(c.clusters) ? c.clusters : DEFAULTS.clusters,
    plugins: pluginEntries(c.plugins),
  }
}

let CONFIG = null

// load answers the configuration (fetched once per tab).
export function load() {
  if (CONFIG) return CONFIG
  CONFIG = fetch('/config.json', { cache: 'no-store' })
    .then((res) => (res.ok ? res.json() : null))
    .catch(() => null)
    .then(normalize)
  return CONFIG
}
