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
//     "plugins":  ["https://plugin.example.com"]
//   }
//
// clusters: the side menu's "Clusters" entry (OrgShell). "off" (the
// default, and any value but "soon") shows nothing. "soon" shows the
// entry disabled, with the note "Coming soon": no page, no route, no
// API call. It is a placeholder for a feature this console does not have.
//
// plugins: the URLs of plugin services (docs/user-console-plugins.md). Each
// serves GET <url>/v1/plugin, a description the console draws a screen
// from. With none, the Plugins section is hidden. A list of strings, or one
// string with the URLs separated by commas or spaces (what the container's
// CONSOLE_PLUGINS gives). Only http(s) URLs count; a repeat is dropped.

export const DEFAULTS = {
  product: { name: 'statefs', tagline: 'Your organizations, namespaces, queries and credentials.', docs: '', support: '' },
  oidc: null,
  clusters: 'off',
  plugins: [],
}

// CLUSTERS are the values the clusters setting accepts.
export const CLUSTERS = ['off', 'soon']

// pluginURLs reads the plugins setting: a list, or a comma/space separated
// string; keeps http(s) URLs, without a trailing slash, once each.
export function pluginURLs(v) {
  const items = Array.isArray(v) ? v : typeof v === 'string' ? v.split(/[\s,]+/) : []
  const urls = items.filter((u) => typeof u === 'string' && /^https?:\/\/[^\s]+$/.test(u.trim())).map((u) => u.trim().replace(/\/+$/, ''))
  return [...new Set(urls)]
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
    plugins: pluginURLs(c.plugins),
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
