// The admin page of statefs-localdev-idp, the MOCK OpenID Connect
// provider for local development (pkg/localdevidp/admin.go serves it at
// /admin/ behind HTTP Basic authentication). Three sections:
//
//   Users      who may sign in, with the claims a sign-in carries; add,
//              edit, remove (each in a dialog); a test id_token when the
//              provider runs with -admin-tokens; export seed.json; reset
//              to the seed
//   Sign-ins   the recent id_tokens issued (decoded claims, never a
//              token) and refused sign-ins
//   Setup      the issuer, clients and switches, and where users live
//
// The Users and Sign-ins lists stay current on their own: usePoll
// (lib/usePoll.js) fetches both every 5 s while the tab is visible, and
// at once after every change made here. The header shows when they were
// last updated.
//
// Built from @quantumwake/terminal-ux-components the way the user console
// is: the AppShell with a TopMenu and a SideMenu, studio tables, the
// background ladder base → surface → elevated, mutations in dialogs.
import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  ThemeProvider, defaultTheme, AppShell, TopMenu, SideMenu, ThemeSwitch, TerminalTable, TerminalButton, TerminalInput,
  PersonBadge, initialsOf, KeyValueList, EmptyState, StatusDot, studio, SYSTEM_THEME_ID,
} from '@quantumwake/terminal-ux-components'
import { Users, History, Settings2, UserPlus, Download, RotateCcw, Pencil, Trash2, KeyRound, RefreshCw, Eraser } from 'lucide-react'
import { api, errText } from './api'
import { Page, Section, Tag, ErrorLine, muted } from './bits'
import { UserDialog, ConfirmDialog, TokenDialog, ClaimsDialog, ExportDialog } from './dialogs'
import { ORIGINS, ago, fullName, grantLabel, matchesUser } from './lib/users'
import { POLL_INTERVAL, sinceText, usePoll } from './lib/usePoll'

const SECTIONS = [
  { id: 'users', label: 'Users', icon: Users, blurb: 'Who may sign in' },
  { id: 'activity', label: 'Sign-ins', icon: History, blurb: 'Issued and refused' },
  { id: 'setup', label: 'Setup', icon: Settings2, blurb: 'Issuer, clients, storage' },
]

const sectionOf = () => {
  const id = window.location.hash.replace(/^#\/?/, '')
  return SECTIONS.find((s) => s.id === id) ? id : 'users'
}

const dash = <span className="text-studio-quiet">—</span>

// Who: a user's cell — the initials badge, the name, the username (what
// a person types to sign in) in mono.
function Who({ u }) {
  const name = fullName(u) || u.username
  return (
    <span className="flex min-w-0 items-center gap-3">
      <PersonBadge glyph={initialsOf(name)} size={32} />
      <span className="flex min-w-0 flex-col">
        <span className="truncate font-medium text-studio-text">{name}</span>
        <span className="truncate font-mono text-xs text-studio-faint">{u.username}</span>
      </span>
    </span>
  )
}

function IconButton({ label, icon: Icon, onClick, danger = false }) {
  return (
    <TerminalButton size="small" variant={danger ? 'danger' : 'ghost'} aria-label={label} title={label} onClick={onClick}
      icon={<Icon className="h-4 w-4" aria-hidden />} />
  )
}

function UsersPage({ info, users, error, reload, log }) {
  const [q, setQ] = useState('')
  const [editing, setEditing] = useState(null)
  const [removing, setRemoving] = useState(null)
  const [token, setToken] = useState(null)
  const [resetting, setResetting] = useState(false)
  const [exported, setExported] = useState(null)
  const [exportErr, setExportErr] = useState('')
  const rows = useMemo(() => (users || []).filter((u) => matchesUser(u, q)), [users, q])
  const done = (m) => { log(m); setEditing(null); reload() }

  const exportSeed = async () => {
    setExportErr('')
    try {
      const text = await api.exportSeed()
      const url = URL.createObjectURL(new Blob([text], { type: 'application/json' }))
      const a = document.createElement('a')
      a.href = url; a.download = 'seed.json'; a.click()
      setTimeout(() => URL.revokeObjectURL(url), 1000)
      setExported(Object.keys(JSON.parse(text)).length)
      log('exported seed.json')
    } catch (e) {
      setExportErr(errText(e))
    }
  }

  return (
    <Page title="Users"
      description="The people who may sign in to this MOCK provider, with the claims their id_token carries. Every change opens a dialog."
      actions={(
        <>
          <TerminalButton icon={<UserPlus className="h-4 w-4" />} onClick={() => setEditing('new')}>Add a user</TerminalButton>
          <TerminalButton variant="secondary" icon={<Download className="h-4 w-4" />} onClick={exportSeed}>Export seed.json</TerminalButton>
          <TerminalButton variant="ghost" icon={<RotateCcw className="h-4 w-4" />} onClick={() => setResetting(true)}>Reset to the seed</TerminalButton>
        </>
      )}
      toolbar={(
        <>
          <span className="w-72 max-sm:w-full"><TerminalInput size="small" placeholder="Filter by username, email, name or sub" value={q} onChange={(e) => setQ(e.target.value)} /></span>
          <span className="text-[13px] text-studio-faint">{users ? (rows.length === users.length ? `${users.length} users` : `${rows.length} of ${users.length}`) : ''}</span>
        </>
      )}>
      <ErrorLine error={error || exportErr} />
      <TerminalTable look="studio" rows={rows} rowKey={(u) => u.username} stickyHeader truncate
        empty={users ? <EmptyState plain title="No users" description="Add one, or reset to the seed." /> : 'Loading…'}
        onRowClick={(u) => setEditing(u)}
        rowActions={(u) => (
          <span className="flex items-center justify-end gap-1" onClick={(e) => e.stopPropagation()}>
            <IconButton label={`Edit ${u.username}`} icon={Pencil} onClick={() => setEditing(u)} />
            {info?.allow_tokens && <IconButton label={`Test id_token for ${u.username}`} icon={KeyRound} onClick={() => setToken(u)} />}
            <IconButton label={`Remove ${u.username}`} icon={Trash2} onClick={() => setRemoving(u)} />
          </span>
        )}
        columns={[
          { key: 'who', label: 'User', width: '20%', render: (u) => <Who u={u} /> },
          { key: 'email', label: 'Email', width: '18%', mono: true },
          { key: 'sub', label: 'sub', width: '18%', mono: true, render: (u) => <span title={`${u.sub} (${u.subject ? 'set on the user' : 'derived from the username'})`}>{u.sub}</span> },
          { key: 'scope', label: 'Scope', width: '16%', mono: true, render: (u) => <span title={u.effective_scope} className={u.scope ? '' : 'text-studio-faint'}>{u.effective_scope}</span> },
          { key: 'groups', label: 'Groups', render: (u) => (u.groups?.length ? u.groups.join(', ') : dash) },
          { key: 'origin', label: 'From', render: (u) => <Tag tone={u.in_seed ? 'info' : 'faint'}>{u.in_seed ? 'Seed' : ORIGINS[u.origin] || u.origin}</Tag> },
        ]} />
      <Persistence info={info} />

      <UserDialog target={editing} info={info} onClose={() => setEditing(null)} onDone={done} />
      <ConfirmDialog open={!!removing} title={removing ? `Remove ${removing.username}?` : ''} ok="Remove"
        onClose={() => setRemoving(null)}
        onConfirm={async () => { await api.remove(removing.username); log(`removed ${removing.username}`); setRemoving(null); reload() }}>
        {removing?.in_seed
          ? 'This user is in the seed: the provider adds it again on its next start, or at a reset.'
          : 'Its sign-ins stop at once: a refresh answers invalid_grant. The directory keeps its account.'}
      </ConfirmDialog>
      <ConfirmDialog open={resetting} title="Reset to the seed?" ok="Reset" onClose={() => setResetting(false)}
        onConfirm={async () => { const out = await api.reset(); log(`reset: ${out.users} users from the seed`); setResetting(false); reload() }}>
        Every user is removed, then the seed ({(info?.seed_users || []).join(', ') || 'no users'}) is written again with its own passwords.
        Export first to keep the others.
      </ConfirmDialog>
      <TokenDialog user={token} onClose={() => setToken(null)} onDone={(m) => { log(m); reload() }} />
      <ExportDialog open={exported !== null} count={exported || 0} onClose={() => setExported(null)} />
    </Page>
  )
}

// Persistence: where a change lives, in plain words.
function Persistence({ info }) {
  if (!info) return null
  const text = info.in_memory
    ? 'Users live in this process only (-db :memory:). A restart returns to the seed. Export to keep them.'
    : `Changes are written to ${info.store} at once. On kind that file is on a volume, so users survive a pod restart; making the cluster again (down.sh, up.sh) returns to the seed. On every start the provider writes the seed over its own users, so a change to a seed user lasts until the next start. Export to keep users.`
  return <p className={`m-0 ${muted}`}>{text}</p>
}

function ActivityPage({ entries, err, reload, log }) {
  const [open, setOpen] = useState(null)
  const clear = async () => { await api.clearActivity(); log('cleared the sign-in log'); reload() }

  return (
    <Page title="Sign-ins"
      description="The id_tokens this provider issued, and the sign-ins it refused, newest first. Decoded claims only: the provider keeps no token. Memory only; a restart empties it."
      actions={(
        <>
          <TerminalButton variant="secondary" icon={<RefreshCw className="h-4 w-4" />} onClick={reload}>Refresh</TerminalButton>
          <TerminalButton variant="ghost" icon={<Eraser className="h-4 w-4" />} onClick={clear}>Clear</TerminalButton>
        </>
      )}>
      <ErrorLine error={err} />
      <TerminalTable look="studio" rows={entries || []} rowKey={(e, i) => `${e.at}-${i}`} stickyHeader truncate
        empty={entries ? <EmptyState plain title="Nothing yet" description="Sign in from the user console or parley; each id_token issued shows here." /> : 'Loading…'}
        onRowClick={(e) => e.claims && setOpen(e)}
        columns={[
          { key: 'at', label: 'When', render: (e) => <span title={e.at}>{ago(e.at)}</span> },
          { key: 'kind', label: 'Outcome', render: (e) => (e.kind === 'token' ? <Tag tone="ok">Issued</Tag> : <Tag tone="bad">Refused</Tag>) },
          { key: 'username', label: 'User', mono: true, render: (e) => e.username || dash },
          { key: 'grant', label: 'How', render: (e) => grantLabel(e.grant) + (e.refresh_token ? ' · refresh token' : '') },
          { key: 'client', label: 'Client', mono: true, render: (e) => e.client || dash },
          { key: 'sub', label: 'sub', mono: true, render: (e) => e.claims?.sub || dash },
          { key: 'exp', label: 'Expires', render: (e) => (e.claims?.exp ? new Date(e.claims.exp * 1000).toLocaleTimeString() : dash) },
        ]} />
      <ClaimsDialog entry={open} onClose={() => setOpen(null)} />
    </Page>
  )
}

function SetupPage({ info }) {
  if (!info) return <Page title="Setup"><p className={muted}>Loading…</p></Page>
  const on = (b, flag) => <span className="flex items-center gap-3"><Tag tone={b ? 'warn' : 'faint'}>{b ? 'On' : 'Off'}</Tag><code className="text-xs text-studio-faint">{flag}</code></span>
  const wrap = (s) => <span className="break-all">{s}</span>
  return (
    <Page title="Setup" description="How this provider was started. Change it with the provider's flags, or with the chart's devIdp values on kind.">
      <Section title="Issuer">
        <KeyValueList items={[
          { label: 'Issuer (iss)', value: wrap(info.issuer), mono: true },
          { label: 'Discovery', value: wrap(info.issuer + '/.well-known/openid-configuration'), mono: true },
          { label: 'Audience', value: info.audience, mono: true },
          { label: 'Default scope', value: info.login_scope, mono: true },
          { label: 'id_token lifetime', value: info.login_ttl, mono: true },
        ]} />
      </Section>
      <Section title="Clients">
        <KeyValueList items={info.clients.map((c) => ({
          label: c.id, mono: true,
          value: c.native ? 'native: loopback redirects on any port, device code, refresh tokens' : wrap(c.redirect_uris.join(', ')),
        }))} />
      </Section>
      <Section title="Switches">
        <KeyValueList items={[
          { label: 'Sign-up page', value: on(info.allow_signup, '-allow-signup') },
          { label: 'Mint form', value: on(info.allow_mint, '-allow-mint') },
          { label: 'Test id_tokens', value: on(info.allow_tokens, '-admin-tokens') },
        ]} />
      </Section>
      <Section title="Storage">
        <KeyValueList items={[
          { label: 'User store (-db)', value: wrap(info.store), mono: true },
          { label: 'Seed users', value: info.seed_users.join(', ') || '—', mono: true },
          { label: 'Admin user', value: info.admin_user, mono: true },
        ]} />
        <Persistence info={info} />
      </Section>
    </Page>
  )
}

// LiveStatus: whether the lists are current, and how old they are. It
// ticks once a second on its own, so the rest of the page does not
// render again.
function LiveStatus({ lastAt, failed, paused }) {
  const [now, setNow] = useState(Date.now())
  useEffect(() => { const t = setInterval(() => setNow(Date.now()), 1000); return () => clearInterval(t) }, [])
  const [color, word] = failed ? [studio.danger, 'Not updating'] : paused ? [studio.textFaint, 'Paused'] : [studio.success, 'Live']
  return (
    <span className="whitespace-nowrap max-sm:hidden" role="status" aria-live="off"
      title={`The users and sign-ins refresh every ${POLL_INTERVAL / 1000} s while this tab is visible, and after every change.`}>
      <StatusDot color={color} label={`${word} · ${sinceText(lastAt, now)}`} size={7} labelTone="text" />
    </span>
  )
}

// settle runs every loader and throws if any failed (each one shows its
// own error), so usePoll knows the lists are old.
async function settle(...loads) {
  const out = await Promise.allSettled(loads.map((f) => f()))
  const bad = out.find((o) => o.status === 'rejected')
  if (bad) throw bad.reason
}

function Shell() {
  const [section, setSection] = useState(sectionOf())
  const [info, setInfo] = useState(null)
  const [users, setUsers] = useState(null)
  const [error, setError] = useState('')
  const [entries, setEntries] = useState(null)
  const [activityErr, setActivityErr] = useState('')
  const [flash, setFlash] = useState('')
  const log = useCallback((m) => { setFlash(m); setTimeout(() => setFlash(''), 3500) }, [])
  const loadUsers = useCallback(() => api.users().then((u) => { setUsers(u); setError('') }, (e) => { setError(errText(e)); throw e }), [])
  const loadActivity = useCallback(() => api.activity().then((a) => { setEntries(a); setActivityErr('') }, (e) => { setActivityErr(errText(e)); throw e }), [])
  const poll = usePoll(useCallback(() => settle(loadUsers, loadActivity), [loadUsers, loadActivity]))
  const reload = poll.refresh
  useEffect(() => { api.info().then(setInfo).catch((e) => setError(errText(e))) }, [])
  useEffect(() => {
    const on = () => setSection(sectionOf())
    window.addEventListener('hashchange', on)
    return () => window.removeEventListener('hashchange', on)
  }, [])
  const go = (id) => { window.location.hash = '/' + id; setSection(id) }

  const top = (
    <TopMenu size="large" brand={{ mark: 'I', name: 'localdev IdP' }}
      trailing={(
        <div className="flex items-center gap-3 text-[13px]">
          {flash && <span className="hidden max-w-[18rem] truncate text-studio-notice lg:inline" role="status">{flash}</span>}
          <LiveStatus lastAt={poll.lastAt} failed={poll.failed} paused={poll.paused} />
          <span className="whitespace-nowrap font-mono text-xs text-studio-danger max-sm:hidden" title="A MOCK identity provider: never trust its tokens anywhere real">MOCK · local development only</span>
          <ThemeSwitch />
        </div>
      )} />
  )

  const side = (
    <SideMenu label="Admin sections" current={section} onSelect={go}
      footer={(
        <div className="flex flex-col gap-1 px-1 text-xs text-studio-faint" role="status">
          <StatusDot color={info ? studio.success : studio.warning} label={info ? 'Provider up' : 'Connecting…'} size={7} labelTone="text" />
          {info && <span className="truncate font-mono text-[11px] text-studio-quiet" title={info.issuer}>{info.issuer.replace(/^https?:\/\//, '')}</span>}
        </div>
      )}
      groups={[{ id: 'idp', label: 'Mock identity provider', items: SECTIONS.map((s) => {
        const Icon = s.icon
        const badge = s.id === 'users' && users ? String(users.length) : undefined
        return { id: s.id, label: s.label, description: s.blurb, badge, icon: <Icon className="h-4 w-4" aria-hidden /> }
      }) }]} />
  )

  const label = SECTIONS.find((s) => s.id === section).label
  return (
    <AppShell height="100%" top={top} side={side} sideWidth={240} contentPadding={0} contentLabel={label}>
      <div className="h-full min-h-0 overflow-auto">
        {section === 'users' && <UsersPage info={info} users={users} error={error} reload={reload} log={log} />}
        {section === 'activity' && <ActivityPage entries={entries} err={activityErr} reload={reload} log={log} />}
        {section === 'setup' && <SetupPage info={info} />}
      </div>
    </AppShell>
  )
}

export default function App() {
  return (
    <ThemeProvider theme={defaultTheme} choice={{ storageKey: 'statefs.localdev-idp.theme', allowSystem: true, defaultThemeId: SYSTEM_THEME_ID }}>
      <Shell />
    </ThemeProvider>
  )
}
