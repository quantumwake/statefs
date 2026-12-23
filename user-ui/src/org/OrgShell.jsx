// OrgShell — one organization's console, on the library's shell
// (@quantumwake/terminal-ux-components, docs/STYLE-GUIDE.md):
//
//   TopMenu      the console header (size large): brand ·
//                organization switcher · theme · account · sign out · the
//                person (initials, name · role)
//   SideMenu     the organization's sections (sections.js), each with a
//                second line (a count, a few words), a search above them,
//                the connection and version below them
//   content      the section's page: a PageHeader, then its table, list
//                or panels (ui/bits Page)
//   properties   one member, namespace, key… in a panel beside the page, or
//                in a window (Properties.jsx)
//
// Nothing of the shell is drawn here: the layout, the drawer below 760px,
// the split, the windows and the themes are the library's.
//
// App mounts this component KEYED BY THE ORGANIZATION: a switch remounts
// it, so no page, list, selection or window state of the previous
// organization survives, and the data cache (lib/cache.js) is dropped by
// the exchange itself.
import { Suspense, lazy, useCallback, useMemo, useState } from 'react'
import {
  AppShell, useAppShell, TopMenu, SideMenu, ThemeSwitch, CommandSearch, StatusDot,
  TerminalErrorBoundary, studio,
} from '@quantumwake/terminal-ux-components'
import { api, session, sessionRound } from '../api'
import { useResource, invalidate, patch } from '../lib/cache'
import { OpenNonce } from '../lib/openRows'
import { RECORDS } from './inspect/inspect'
import { WithProperties } from './Properties'
import { navigate, orgPath } from '../lib/router'
import { visibleSections, sectionOf, describe, upcoming } from './sections'
import { Hint, nsLabel } from '../ui/bits'
import { people as mergePeople, fullName, personName, personParts, matchesMember, onBehalfOf } from '../lib/people'
import { useTrail } from '../lib/trail'
import {
  TenantProperties, ActivityPanel, useEnrollment,
} from './inspect/inspect'
import { SeatMemberDialog, NewNamespaceDialog, CredentialDialog } from './dialogs/dialogs'
import { GrantDialog } from './dialogs/GrantDialog'
import { TeamDialog, TeamSeatDialog, TeamGrantDialog } from './dialogs/TeamDialogs'
import { InviteDialog } from './dialogs/InviteDialog'
import Members from './pages/Members'
import Invitations from './pages/Invitations'
import Credentials from './pages/Credentials'
import Enrollment from './pages/Enrollment'
import Plugins from './pages/Plugins'
import Grants from './pages/Grants'
import Teams from './pages/Teams'
import Namespaces from './pages/Namespaces'
import Sessions from './pages/Sessions'
import Organization from './pages/Organization'

// The heavy pages load on first visit: the overview's charts, the query
// workspace and the identity graph's canvas.
const Overview = lazy(() => import('./pages/Overview'))
const Query = lazy(() => import('./pages/Query'))
const Graph = lazy(() => import('./pages/Graph'))

// ITEM_SECTION: the page whose row opens each kind of thing.
const NO_FOCUS = { graph: '', sessions: '' }
const ITEM_SECTION = { team: 'teams', member: 'members', person: 'members', credential: 'credentials', session: 'sessions', namespace: 'namespaces' }

export const EMPTY = { tenant: {}, members: [], authenticators: [], grants: [], namespace_count: 0, owned_counts: {}, granted_counts: {}, session_counts: {}, page_cap: 1000 }

const TITLES = { tenant: 'Organization', member: 'Member', person: 'Member', credential: 'Credential', sessions: 'Sessions', session: 'Session', namespace: 'Namespace', namespaces: 'Namespaces', activity: 'Activity' }

// Search: the library's CommandSearch — the sections as static items,
// members from the organization's member list (found by username, name
// or email; each opens in the inspector, in full for a graph seat, else as
// the read-only directory card), namespaces
// searched on the server (an organization may hold millions; the request
// is aborted when the query moves on).
function Search({ people, isAdmin, config, go, select }) {
  const shell = useAppShell()
  const items = useMemo(() => visibleSections(isAdmin, config).map((s) => {
    const Icon = s.icon
    return { id: 's:' + s.id, label: s.label, hint: s.blurb, group: 'Sections', icon: <Icon className="h-4 w-4" aria-hidden />, onSelect: () => go(s.id) }
  }), [isAdmin, config, go])
  const sources = useMemo(() => [
    {
      id: 'members', label: 'Members', minQuery: 1,
      search: (q) => people.filter((m) => matchesMember(m, q)).slice(0, 8)
        .map((m) => {
          const { name, email, username } = personParts(m)
          return {
            id: 'm:' + m.username, label: name,
            hint: [email, username, onBehalfOf(m, people) || m.kind, m.is_admin ? 'admin' : ''].filter(Boolean).join(' · '),
            onSelect: () => select(m.id ? { type: 'member', id: m.id } : { type: 'person', id: m.username }),
          }
        }),
    },
    {
      id: 'namespaces', label: 'Namespaces',
      search: async (q, signal) => {
        const out = await api.namespaces(q, 8)
        if (signal.aborted) return []
        return (out.namespaces || []).map((n) => ({ id: 'n:' + n.namespace, label: nsLabel(n), hint: (n.scope?.tags || []).join(' · '), onSelect: () => select({ type: 'namespace', id: n.namespace }) }))
      },
    },
  ], [people, go, select])
  if (shell?.sideCollapsed && !shell?.narrow) return null
  return <div className="pb-1"><CommandSearch items={items} sources={sources} placeholder="Search…" label="Search sections, members, namespaces" emptyText="Nothing matches" /></div>
}

// Connection: the directory's state and the version, at the foot of the
// side menu (App v2 has no status bar; the state is still a dot and a word).
const CONNECTION = { connected: [studio.success, 'Connected'], connecting: [studio.warning, 'Connecting…'], error: [studio.danger, 'Directory unreachable'] }
function Connection({ state, version }) {
  const shell = useAppShell()
  const [color, words] = CONNECTION[state] || CONNECTION.connecting
  if (shell?.sideCollapsed && !shell?.narrow) return <span className="flex justify-center" title={words}><StatusDot color={color} size={8} /></span>
  return (
    <div className="flex flex-col gap-1 px-1 text-xs text-studio-faint" role="status">
      <StatusDot color={color} label={words} size={7} labelTone="text" />
      {version && <span className="font-mono text-[11px] text-studio-quiet">{version}</span>}
    </div>
  )
}

export default function OrgShell({ config: runtime, route, activity, onSwitch, onAccount, onSignOut, onLeft }) {
  // The activity belongs to one organization. An action that ends after the
  // person left it has nothing to say in the next one's log. The round tells,
  // not the mount: the session moves before this shell goes.
  const [round] = useState(sessionRound)
  const write = activity.log
  const log = useCallback((m) => { if (round === sessionRound()) write(m) }, [write, round])
  const tenant = session.tenant()
  const isAdmin = session.isAdmin()
  // The teams of the seat, or of all seats for an administrator. A directory
  // with no team routes answers 404: then there is no Teams section.
  const teamsRes = useResource('teams', api.teams)
  const teams = teamsRes.data?.teams
  const config = useMemo(() => ({ ...runtime, teams: teams ? ['teams'] : [] }), [runtime, teams])
  const section = sectionOf(route.section, isAdmin, config)
  const trail = useTrail()
  const { sel, last, back } = trail
  const [dialog, setDialog] = useState(null)
  const [grantsTick, setGrantsTick] = useState(0)
  const [open, setOpen] = useState(null) // the identity graph's expanded members
  // A team that the Namespaces page and the Identity graph are limited to, or ''.
  // Both end when the person goes to another section.
  const [focus, setFocus] = useState(NO_FOCUS)
  const [openN, setOpenN] = useState(0) // counts each "open this item": a closed row opens again (openRows.js)
  const [renamed, setRenamed] = useState(null) // { from, to, n }: the last team rename; the Teams page moves its open row
  const enrollment = useEnrollment(log)

  // One read for the organization: lists for members/credentials/grants,
  // COUNTS for namespaces and sessions; sessions age out, so re-read on a
  // timer. The cache keys it under this organization.
  const graphRes = useResource('graph', api.graph, { refreshMs: 30000 })
  const g = useMemo(() => (graphRes.data ? { ...EMPTY, ...graphRes.data, viewer: { username: session.username(), is_admin: isAdmin } } : EMPTY), [graphRes.data, isAdmin])
  // nsTick re-reads the namespace list after any change (a create, a
  // conversion, a delete): the list is server-paged, not cached.
  const [nsTick, setNsTick] = useState(0)
  // `records: false`: a change of access does not change the record of any
  // namespace, so a page with 250 of them does not read them all again.
  const refresh = useCallback((what) => { invalidate('', what?.records === false ? RECORDS : ''); setNsTick((t) => t + 1) }, [])

  // The organization's people: every member sees the member list (a non-admin gets names, emails, kinds and roles,
  // never others' keys or sessions). An admin's graph already carries
  // every seat in full; a member's carries only their own, so the
  // listing fills in the rest. Without a listing the graph stands alone.
  const membersRes = useResource(isAdmin ? null : 'members', api.members)
  const people = useMemo(() => (isAdmin ? g.members : mergePeople(g.members, membersRes.data?.members)), [isAdmin, g.members, membersRes.data])
  // The graph the inspector reads, with the people on it to name anyone.
  const gi = useMemo(() => ({ ...g, people, teams }), [g, people, teams])

  // The namespace that the Query page works on, and its record, read through the cache.
  const [ns, setQueryNs] = useState('')
  const nsRes = useResource(ns ? 'ns:' + ns : null, () => api.namespaceMeta(ns))
  const nsMeta = nsRes.data && nsRes.data.namespace === ns ? nsRes.data : null

  const go = useCallback((id) => { setFocus(NO_FOCUS); navigate(orgPath(tenant, id)) }, [tenant])
  // A team opens in its row on the Teams page (the link form /o/<org>/teams/<name>).
  const openTeam = useCallback((name) => { setFocus(NO_FOCUS); setOpenN((n) => n + 1); navigate(orgPath(tenant, 'teams', name)) }, [tenant])
  const showGraph = useCallback((team) => { setFocus({ ...NO_FOCUS, graph: team }); navigate(orgPath(tenant, 'graph')) }, [tenant])
  const clearFocus = useCallback(() => setFocus(NO_FOCUS), [])
  // openItem: a thing of a list opens in its row, on its page (the link form
  // /o/<org>/<section>/<id>). It is what every "open this member" does, from a
  // team, the graph, a grant. What is not a list item (the organization, the
  // activity) opens in the properties panel.
  const openItem = useCallback((s) => {
    if (!s) return trail.select(null)
    if (s.type === 'namespaces') { // the list of namespaces
      setFocus(NO_FOCUS)
      trail.select(null)
      return navigate(orgPath(tenant, 'namespaces'))
    }
    if (s.type === 'sessions') { // the live sessions of one member
      setFocus({ ...NO_FOCUS, sessions: s.id })
      trail.select(null)
      return navigate(orgPath(tenant, 'sessions'))
    }
    const section = ITEM_SECTION[s.type]
    if (!section) return trail.follow(s)
    setFocus(NO_FOCUS)
    setOpenN((n) => n + 1)
    trail.select(null)
    return navigate(orgPath(tenant, section, s.id))
  }, [tenant]) // eslint-disable-line react-hooks/exhaustive-deps
  // A rename keeps the page that a team limits: the focus moves from the old name to the stored one.
  const followRename = useCallback((from, to) => {
    if (!from || from === to) return
    setFocus((f) => ({ ...f, graph: f.graph === from ? to : f.graph }))
    setRenamed((r) => ({ from, to, n: (r?.n || 0) + 1 }))
  }, [])
  // A saved team opens in its row, under the name the directory stored. After a rename the
  // focus and the open row move to that name, and so does a link that named the old one.
  const teamSaved = useCallback((from, stored) => {
    followRename(from, stored)
    // The list is read again, but the page must not wait for it: the cached list carries the new name now.
    if (from && from !== stored) patch('teams', (v) => ({ ...v, teams: (v.teams || []).map((t) => (t.name === from ? { ...t, name: stored } : t)) }))
    if (!from) return navigate(orgPath(tenant, 'teams', stored)) // a new team opens in its row
    if (route.section === 'teams' && route.id === from) navigate(orgPath(tenant, 'teams', stored), { replace: true })
  }, [tenant, followRename, route.section, route.id])
  const select = openItem
  const follow = openItem
  const credential = useCallback((memberId) => {
    const m = g.members.find((x) => x.id === memberId)
    if (m) setDialog({ kind: 'credential', username: m.username, memberKind: m.kind, which: 'menu' })
  }, [g.members])
  const grant = useCallback((memberId, namespace, label) => {
    const m = g.members.find((x) => x.id === memberId)
    setDialog({ kind: 'grant', username: m ? m.username : '', namespace: namespace || '', label: label || '' })
  }, [g.members])
  const share = useCallback((t) => { if (t) setDialog({ kind: 'grant', username: '', namespace: t.namespace, label: nsLabel(t) }) }, [])
  // queryNamespace opens the Query page on one namespace.
  const queryNamespace = useCallback((id) => { setQueryNs(id); go('query') }, [go])
  // changeGrant opens the same dialog for an account that has access. It
  // takes the username: an owner's graph has no other member to look up.
  const changeGrant = useCallback((username, namespace, label) => setDialog({ kind: 'grant', username, namespace, label }), [])
  const close = () => setDialog(null)
  // The credential dialog's target is built once per opening: a re-render
  // (the graph re-read after a key is issued) must not reset the dialog
  // and hide the once-shown secret.
  const credentialTarget = useMemo(() => (dialog?.kind === 'credential' ? {
    username: dialog.username, kind: dialog.memberKind, which: dialog.which,
    onEnroll: () => { const m = g.members.find((x) => x.username === dialog.username); if (m) { select({ type: 'member', id: m.id }); enrollment.begin(m) } },
  } : null), [dialog]) // eslint-disable-line react-hooks/exhaustive-deps

  // ctx: what every page may use — the graph, selection, dialogs, the log.
  const ctx = {
    g, gi, people, nsTick, loaded: !!graphRes.data, error: graphRes.error, teams, focus, clearFocus, openTeam, queryNamespace, showGraph, renamed, routeTeam: route.section === 'teams' ? route.id : '', routeId: route.section === section.id ? route.id : '', teamsError: teamsRes.error?.status === 404 ? null : teamsRes.error, log, select, sel, refresh, go, enrollment, grantsTick,
    openDialog: (kind, extra = {}) => setDialog({ kind, ...extra }), credential, grant, changeGrant, share,
    activity,
  }

  const pages = {
    overview: () => <Overview ctx={ctx} config={config} />,
    members: () => <Members ctx={ctx} />,
    invitations: () => <Invitations ctx={ctx} />,
    credentials: () => <Credentials ctx={ctx} />,
    enrollment: () => <Enrollment ctx={ctx} />,
    grants: () => <Grants ctx={ctx} />,
    teams: () => <Teams ctx={ctx} />,
    namespaces: () => <Namespaces ctx={ctx} />,
    query: () => <Query ns={ns} nsMeta={nsMeta} onSelect={setQueryNs} log={log} />,
    sessions: () => <Sessions ctx={ctx} />,
    plugins: () => <Plugins ctx={ctx} config={config} />,
    organization: () => <Organization ctx={ctx} onLeft={onLeft} />,
    graph: () => <Graph ctx={ctx} sel={sel} open={open} setOpen={setOpen} />,
  }

  // The inspector's view of the selection.
  const found = {
    tenant: () => <TenantProperties graph={gi} onSeat={() => setDialog({ kind: 'seat' })} onNewNamespace={() => setDialog({ kind: 'namespace' })} onSelect={follow} />,
    activity: () => <ActivityPanel events={activity.events} />,
  }
  const inspector = sel && found[sel.type] ? found[sel.type]() : null

  // ── the organization switcher (TopMenu's chip) ──
  // Switching re-presents the credential held in memory; after a page
  // reload there is none, so the other organizations wait for a new
  // sign-in (the chip's action says so instead of failing).
  const canSwitch = session.canSwitch() || session.hasAccount()
  const account = session.account()
  const role = (slug) => (account?.tenants || []).find((t) => t.slug === slug)
  const organizations = (canSwitch ? [...new Set([tenant, ...session.memberships()])] : [tenant])
    .map((t) => ({ id: t, label: session.orgName(t), hint: role(t) ? (role(t).is_admin ? 'admin' : 'member') : t }))
  const organizationAction = session.hasAccount()
    ? { label: 'All organizations…', onClick: onAccount }
    : !canSwitch && session.memberships().length > 1 ? { label: 'Sign in again to switch…', onClick: onSignOut } : undefined
  const switchTo = (id) => { if (id !== tenant) onSwitch(id) }

  const version = useResource('version', api.version)
  const connection = graphRes.error ? 'error' : graphRes.data ? 'connected' : 'connecting'
  const self = people.find((m) => m.username === session.username())
  // The person: the naming rule on their own member row once it carries a
  // name or email (full name, else email); before that, and for a seat
  // with neither, the session's own (the account's email, else username).
  const me = self && (fullName(self) || self.email) ? personName(self) : session.displayName()
  const orgLabel = g.tenant?.display_name || session.orgName(tenant)
  const product = config.product.name || 'statefs'

  const top = (
    <TopMenu size="large" brand={{ mark: product.slice(0, 1).toUpperCase(), name: product }}
      organization={tenant} organizations={organizations} onOrganization={switchTo} organizationAction={organizationAction}
      person={{ name: me, role: isAdmin ? 'Admin' : 'Member', title: session.username(), onClick: session.hasAccount() ? onAccount : undefined }}
      trailing={(
        <div className="flex items-center gap-3 text-[13px]">
          {activity.flash && <span className="hidden max-w-[18rem] truncate text-studio-notice xl:inline" role="status">{activity.flash}</span>}
          <ThemeSwitch />
          {session.hasAccount() && <button type="button" onClick={onAccount} className="hidden whitespace-nowrap text-studio-faint hover:text-studio-text md:inline">All organizations</button>}
          <button type="button" onClick={onSignOut} className="whitespace-nowrap text-studio-faint underline underline-offset-2 hover:text-studio-text">Sign out</button>
        </div>
      )} />
  )

  // The organization's sections, then (when the configuration turns any
  // on) the disabled entries for features still to come (sections.js).
  const groups = [{ id: 'org', label: orgLabel, items: visibleSections(isAdmin, config).map((s) => { const Icon = s.icon; return { id: s.id, label: s.label, description: graphRes.data ? describe(s.id, gi) : '', icon: <Icon className="h-4 w-4" aria-hidden /> } }) }]
  const soon = upcoming(config)
  if (soon.length) groups.push({ id: 'upcoming', items: soon.map(({ icon: Icon, ...item }) => ({ ...item, icon: <Icon className="h-4 w-4" aria-hidden /> })) })

  const side = (
    <SideMenu label="Organization sections" current={section.id} onSelect={(id) => go(id)}
      header={<Search people={people} isAdmin={isAdmin} config={config} go={go} select={select} />}
      footer={<Connection state={connection} version={version.data?.version ? `${product} ${version.data.version}` : ''} />}
      groups={groups} />
  )

  return (
    <AppShell height="100%" top={top} side={side} sideWidth={256} contentPadding={0} contentLabel={section.label}>
      <WithProperties sel={sel} title={(sel && TITLES[sel.type]) || 'Properties'} onClose={() => trail.select(null)}
        backTo={last ? TITLES[last.type] : ''} onBack={back}
        view={(
          <TerminalErrorBoundary label="the inspector" resetKey={sel} onError={(e) => log('inspector: ' + e.message)}>
            {inspector || <Hint>Gone — it may have been removed</Hint>}
          </TerminalErrorBoundary>
        )}>
        <TerminalErrorBoundary label={section.label} resetKey={section.id} onError={(e) => log(`${section.label}: ${e.message}`)}>
          <Suspense fallback={<Hint>Loading…</Hint>}><OpenNonce.Provider value={openN}>{pages[section.id]()}</OpenNonce.Provider></Suspense>
        </TerminalErrorBoundary>
      </WithProperties>

      <SeatMemberDialog open={dialog?.kind === 'seat'} onClose={close} onDone={refresh} log={log} />
      <InviteDialog open={dialog?.kind === 'invite'} onClose={close} onDone={() => invalidate('person-invitations')} log={log} />
      <NewNamespaceDialog open={dialog?.kind === 'namespace'} onClose={close} members={people} onDone={(id) => { refresh(); setGrantsTick((t) => t + 1); select({ type: 'namespace', id }) }} log={log} />
      <GrantDialog target={dialog?.kind === 'grant' ? dialog : null} members={people} onClose={close} onDone={(what) => { refresh(what); setGrantsTick((t) => t + 1) }} log={log} />
      <TeamDialog target={dialog?.kind === 'team' ? dialog : null} onClose={close} onDone={(name) => teamSaved(dialog.team, name)} log={log} />
      <TeamSeatDialog target={dialog?.kind === 'teamSeat' ? dialog : null} team={(teams || []).find((t) => t.name === dialog?.team)} people={people} onClose={close} onDone={() => setGrantsTick((t) => t + 1)} log={log} />
      <TeamGrantDialog target={dialog?.kind === 'teamGrant' ? dialog : null} team={(teams || []).find((t) => t.name === dialog?.team)} onClose={close} onDone={() => setGrantsTick((t) => t + 1)} log={log} />
      <CredentialDialog target={credentialTarget} onClose={close} onDone={refresh} log={log} />
    </AppShell>
  )
}
