// sections.js — the information architecture inside one organization:
// the side menu's entries, in order, with who sees them. An admin-only
// section is hidden from a member (the server refuses its calls anyway —
// hiding it is courtesy, never the guard).
import { LayoutDashboard, Users, KeyRound, Fingerprint, MailPlus, Share2, UsersRound, Database, TerminalSquare, Radio, Network, Server, Plug, Building2 } from 'lucide-react'
import { seated } from '../lib/seated'
import { signedInCount } from '../lib/accessWords'

export const SECTIONS = [
  { id: 'overview', label: 'Overview', icon: LayoutDashboard, blurb: 'the organization at a glance' },
  { id: 'members', label: 'Members', icon: Users, blurb: 'people, services and agents seated here' },
  { id: 'invitations', label: 'Invitations', icon: MailPlus, admin: true, blurb: 'links that seat a person who signs in with them' },
  { id: 'credentials', label: 'Credentials', icon: KeyRound, blurb: 'API keys, public keys and passwords' },
  { id: 'enrollment', label: 'Enrollment', icon: Fingerprint, admin: true, blurb: 'enrollment URLs and agent invitations (PKI)' },
  { id: 'grants', label: 'Grants', icon: Share2, blurb: 'who may read or write which namespace' },
  { id: 'teams', label: 'Teams', icon: UsersRound, needs: 'teams', blurb: 'sets of members that share access' },
  { id: 'namespaces', label: 'Namespaces', icon: Database, blurb: 'where the data lives' },
  { id: 'query', label: 'Query', icon: TerminalSquare, blurb: 'SQL over a namespace' },
  { id: 'sessions', label: 'Sessions', icon: Radio, blurb: 'recent sign-ins' },
  { id: 'plugins', label: 'Plugins', icon: Plug, admin: true, needs: 'plugins', blurb: 'connect other tools through plugin services' },
  { id: 'graph', label: 'Identity graph', icon: Network, blurb: 'members, credentials, grants on one canvas' },
  { id: 'organization', label: 'Organization', icon: Building2, blurb: 'name, role, how people join, leave' },
]

// describe: the side menu's second line for a section (App v2's
// organization nav: "4 people · 1 waiting to join"), counted from the
// identity graph where it holds the number, else a few words. Members
// count the people list (g.people: every member, for any seat), not the
// graph's seats, which a non-admin's graph narrows to their own.
const plural = (n, one, many) => `${(n || 0).toLocaleString()} ${n === 1 ? one : many}`
export function describe(id, g) {
  if (!g) return ''
  const active = signedInCount(g.session_counts)
  switch (id) {
    case 'overview': return 'At a glance'
    case 'members': return plural(seated(g.people || g.members).length, 'member', 'members')
    case 'invitations': return 'Links that seat a person'
    case 'credentials': return plural(g.authenticators?.length, 'key or password', 'keys and passwords')
    case 'enrollment': return 'Keys for machines'
    case 'grants': return 'Who may read or write'
    case 'teams': return plural(g.teams?.length, 'team', 'teams')
    case 'namespaces': return plural(g.namespace_count, 'namespace', 'namespaces')
    case 'query': return 'SQL over a namespace'
    case 'sessions': return `${active.toLocaleString()} in the last 15 minutes`
    case 'plugins': return 'Connect other tools'
    case 'graph': return 'Everything on one canvas'
    case 'organization': return 'Name, joining, leaving'
    default: return ''
  }
}

// visibleSections: what this seat's side menu shows. A section with
// `needs` also wants that runtime setting (lib/config.js) to hold at least
// one entry: Plugins is hidden when no plugin service is configured.
// Teams is hidden when the directory has no team routes: the shell asks
// the directory and puts the answer in the same place (OrgShell).
export const visibleSections = (isAdmin, config) =>
  SECTIONS.filter((s) => (!s.admin || isAdmin) && (!s.needs || (config?.[s.needs] || []).length > 0))

// sectionOf answers a known section, falling back to the overview.
export const sectionOf = (id, isAdmin, config) => visibleSections(isAdmin, config).find((s) => s.id === id) || SECTIONS[0]

// upcoming: the side menu's group of entries for features this console
// does not have yet, from the runtime configuration (lib/config.js). They
// are NOT sections: no page, no route (sectionOf never answers one, so
// /o/<org>/clusters opens the overview), no search entry, no API call.
// The library's SideMenu draws a disabled item dimmed, as a disabled
// button, and never calls onSelect for it.
//
//   clusters "soon"  Clusters, disabled, "Coming soon"
//   clusters "off"   nothing (the default)
export function upcoming(config) {
  if (config?.clusters !== 'soon') return []
  return [{ id: 'clusters', label: 'Clusters', icon: Server, description: 'Coming soon', disabled: true }]
}
