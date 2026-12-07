// people.js — how the console names a member, and how it finds one.
//
// A person who signs in through the identity provider has a statefs
// username nobody chose (acct-<email local part>-<hash>), and that stays
// the identity's name. The directory records what the provider's VERIFIED
// id_token says about the person — given_name, family_name, display_name
// (the full name), the email (only when verified) and provider_username
// (the provider's handle) — and returns them on the members listing. They
// are for display and for finding a person only: every write (a grant, a
// revoke, an admin flag) still names the username, which these helpers
// resolve to.
//
// THE naming rule, used everywhere a member is shown:
// the full name, else the email, else the username (personName). A row
// shows all three: the name in bold, the email, the username muted.
//
// Visibility: every member lists their own
// organization's members — a non-admin gets the directory view (names,
// email, username, kind, role, sponsor); credentials, sessions and the
// identity graph stay their own seat's.

const MACHINE_KINDS = new Set(['agent', 'service'])

// fullName: the display name the directory computed ("given family",
// else the name claim), else given and family joined here, else ''.
export function fullName(m) {
  if (!m) return ''
  if (m.display_name) return m.display_name
  return [m.given_name, m.family_name].filter(Boolean).join(' ')
}

// personName: the full name, else the email, else the username.
export function personName(m) {
  if (!m) return ''
  return fullName(m) || m.email || m.username || ''
}

// shortName: "Ada L." when both a first and last name are known, else
// personName — the compact form for "on behalf of …".
export function shortName(m) {
  if (!m) return ''
  if (m.given_name && m.family_name) return `${m.given_name} ${m.family_name[0]}.`
  return personName(m)
}

// personParts: what a row shows, in order — the name (personName), the
// email when the name is not already it, the username when neither of
// those is it. Each part '' when it would only repeat.
export function personParts(m) {
  const name = personName(m)
  const email = m && m.email && m.email !== name ? m.email : ''
  const username = m && m.username && m.username !== name ? m.username : ''
  return { name, email, username }
}

// memberOption: a select option — "name · email — username", without
// repeats (the select takes one string); the value is the username.
export function memberOption(m) {
  const { name, email, username } = personParts(m)
  const label = [name, email].filter(Boolean).join(' · ')
  return { value: m.username, label: username ? `${label} — ${username}` : label }
}

// onBehalfOf: for an agent or service with a sponsor, "on behalf of
// <the sponsor's short name>" (the sponsor looked up among members by
// username); '' otherwise.
export function onBehalfOf(m, members) {
  if (!m || !m.sponsor || !MACHINE_KINDS.has(m.kind)) return ''
  const sponsor = (members || []).find((x) => x.username === m.sponsor)
  return `on behalf of ${sponsor ? shortName(sponsor) : m.sponsor}`
}

// matchesMember: q (case-insensitive) in the username, any name, the
// email or the provider handle.
export function matchesMember(m, q) {
  const needle = String(q || '').trim().toLowerCase()
  if (!needle) return true
  return [m.username, fullName(m), m.given_name, m.family_name, m.email, m.provider_username]
    .some((v) => (v || '').toLowerCase().includes(needle))
}

// resolveMember answers the username a typed value names among members:
// an exact username, or an email matching exactly one member
// (case-insensitive). '' when it names nobody listed — the caller then
// says so rather than sending a name the directory will refuse.
export function resolveMember(members, typed) {
  const v = String(typed || '').trim()
  if (!v) return ''
  const list = members || []
  if (list.some((m) => m.username === v)) return v
  const lower = v.toLowerCase()
  const byEmail = list.filter((m) => (m.email || '').toLowerCase() === lower)
  return byEmail.length === 1 ? byEmail[0].username : ''
}

// people merges the members listing (every member; the directory view
// for a non-admin) with the graph's members (full rows: ids, counts —
// every seat for an admin, a non-admin's own seat). Each person carries
// the graph row's fields when there is one, so a row with an id can be
// opened in the inspector and one without cannot. With no listing (an
// older directory, or it failed) the graph's members stand alone.
export function people(graphMembers, listed) {
  const graph = graphMembers || []
  if (!Array.isArray(listed)) return graph
  const byName = new Map(graph.map((m) => [m.username, m]))
  const seen = new Set()
  const out = []
  for (const entry of listed) {
    if (!entry || !entry.username || seen.has(entry.username)) continue
    seen.add(entry.username)
    out.push({ ...entry, ...(byName.get(entry.username) || {}) })
  }
  for (const m of graph) if (!seen.has(m.username)) out.push(m)
  return out
}

// nameFor answers a username's personName among members, the username
// itself when it is not listed.
export function nameFor(members, username) {
  const m = (members || []).find((x) => x.username === username)
  return m ? personName(m) : username || ''
}
