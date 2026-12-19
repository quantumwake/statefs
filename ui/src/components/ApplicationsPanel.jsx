import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  TerminalButton, TerminalInput, TerminalToggle,
  TerminalDialog, TerminalDialogConfirmation, TerminalSecretReveal, TerminalTabViewSection,
} from '@quantumwake/terminal-ux-components'
import { AppWindow, Building2, Plus, Search, Ban, Trash2 } from 'lucide-react'
import { api } from '../api'
import {
  Panel, Card, Field, DialogActions, Empty, CapsPicker, MemberInspector,
  fmtDate, muted,
} from './TenantsPanel'

// ApplicationsPanel — RFC-0019 §10 step 4: the operator console's view of
// applications, callers proven by application keys rather than a person's
// password, seated in the reserved cluster tenant `_cluster` (never shown
// as a tenant elsewhere). It is built from the tenants panel's own pieces
// (Panel, Card, MemberInspector, CapsPicker, …) pointed at that seat, with
// the application vocabulary in place of the tenant one: see
// docs/rfcs/cluster/RFC-0019-applications-and-application-keys.md.
//
// Layout: a two-pane workbench —
//
//   RAIL       applications — pick one (+ register)
//   INSPECTOR  the selected application: keys, tenants it created, revoke
//
// Visual system: unchanged from the tenants panel — background ladder for
// boundaries, mutations in dialogs, the same mono type and chips.
//
// RFC-0019 §6.3, last MUST: nothing here requests, displays or stores a
// private key. The only key material this panel ever handles is the public
// half an operator pastes, and the enrollment URL that lets the machine
// holding the private half register its own.

const CLUSTER_TENANT = '_cluster'

// The cluster-seat scopes an application may hold (RFC-0019 §6.2). Distinct
// from a tenant seat's read/write/own/manage: these name operator verbs,
// not data reach, and only mean something on a cluster seat.
const SCOPE_HELP = {
  'tenant.create': 'provision a tenant',
  'tenant.read': 'list its own tenants',
  'member.create': 'seat members in its tenants',
  'enroll.mint': 'mint enrollment URLs',
}
const ALL_SCOPES = Object.keys(SCOPE_HELP)

// The same shape the directory enforces on a username (usernameRe in
// cluster/pkg/api/identity.go): at most 192 characters.
const slugValid = (name) => /^[a-z0-9][a-z0-9_.@-]{0,191}$/.test(name)

const publicKeyHint = "Paste the application's public key (the half statefs keygen prints). The private key stays with the platform and is never entered here."

// ── register an application ─────────────────────────────────────────────

// Seats the application in `_cluster`, then mints its first enrollment URL
// right away so the operator can hand it to the platform in one step. Both
// the URL and an optional passphrase are shown once, the same reveal
// pattern the tenants panel uses for every other secret.
//
// The two calls are not one transaction: when the seat lands and the mint
// does not, the application EXISTS, so this closes and refreshes the rail
// rather than stranding the operator on a form whose retry would collide.
function RegisterApplicationDialog({ open, onClose, onDone, onToast }) {
  const [name, setName] = useState('')
  const [scopes, setScopes] = useState(ALL_SCOPES)
  const [generatePassphrase, setGeneratePassphrase] = useState(false)
  const [minted, setMinted] = useState(null) // { enrollUrl, passphrase? }
  const [busy, setBusy] = useState(false)

  const reset = () => { setName(''); setScopes(ALL_SCOPES); setGeneratePassphrase(false); setMinted(null); setBusy(false) }
  // Every exit resets, so a secret never survives a close and a cancelled
  // form never greets the next operator half-filled.
  const cancel = () => { reset(); onClose() }
  const finish = (registered) => { reset(); onClose(); if (registered) onDone(registered) }

  const register = async () => {
    const username = name.trim()
    if (!slugValid(username)) return onToast('name must be a lowercase slug')

    setBusy(true)
    try {
      await api.addMember(CLUSTER_TENANT, { username, kind: 'application' })
    } catch (e) {
      setBusy(false)
      return onToast('register failed: ' + (e.message || e))
    }

    try {
      const out = await api.enrollToken(CLUSTER_TENANT, username, scopes, generatePassphrase)
      setMinted({ enrollUrl: out.enroll_url || out.token, passphrase: out.passphrase })
      onToast(`application "${username}" registered`)
    } catch (e) {
      onToast(`application "${username}" registered, but the enrollment URL failed (${e.message || e}) — mint one from its inspector`)
      finish(username)
    } finally { setBusy(false) }
  }

  return (
    <TerminalDialog isOpen={open} onClose={minted ? () => finish(name.trim()) : cancel} title="register an application" width="32rem">
      <div className="grid gap-3 p-1">
        {minted ? (
          <>
            <p className={muted}>Shown once. Hand these to the platform; it runs <code>statefs keygen</code> then <code>statefs enroll &lt;url&gt;</code> — the private key never leaves it.</p>
            <TerminalSecretReveal value={minted.enrollUrl} label="enrollment URL — single use, 15 minutes"
              onDone={minted.passphrase ? undefined : () => finish(name.trim())} />
            {minted.passphrase && <TerminalSecretReveal value={minted.passphrase} label="passphrase — travels by a second channel, never in the URL" onDone={() => finish(name.trim())} />}
          </>
        ) : (
          <>
            <p className={muted}>An application is a caller proven by its own keys, never a password. It provisions tenants and links each one to itself.</p>
            <Field title="name (lowercase slug)"><TerminalInput placeholder="acme-app" value={name} onChange={(e) => setName(e.target.value)} /></Field>
            <CapsPicker caps={scopes} onChange={setScopes} help={SCOPE_HELP} />
            <p className={muted}>Scopes for its first enrollment URL. A key never exceeds them.</p>
            <TerminalToggle size="small" label="generate a passphrase too" checked={generatePassphrase} onChange={setGeneratePassphrase} />
            <DialogActions onCancel={cancel} onOk={register} ok={busy ? '…' : 'register'} disabled={!name.trim() || scopes.length === 0 || busy} />
          </>
        )}
      </div>
    </TerminalDialog>
  )
}

// ── tenants an application created ──────────────────────────────────────

// CreatedTenants is provenance, not a control surface: the link survives
// key rotation and the application's own revocation (RFC-0019 I-3, S7), so
// there is nothing here to act on.
function CreatedTenants({ tenants }) {
  if (tenants.length === 0) return <Empty>no tenants yet</Empty>
  return (
    <div className="grid gap-2 px-3 pb-3">
      {tenants.map((tenant) => (
        <Card key={tenant.id || tenant.slug} className="flex items-center gap-2 px-2.5 py-2">
          <Building2 size={12} className="text-midnight-text-subdued" />
          <span className="min-w-0 flex-1">
            <span className="block truncate font-mono text-[11px] text-midnight-text-primary">{tenant.slug}</span>
            <span className="block truncate text-[10px] text-midnight-text-subdued">{tenant.display_name || '—'} · created {fmtDate(tenant.created_at)}</span>
          </span>
        </Card>
      ))}
    </div>
  )
}

// CreatedTenantsSection is a section inside the inspector, not a Panel of
// its own: a Panel nested in the inspector Panel would be surface on
// surface, and the ladder would flatten.
const CreatedTenantsSection = ({ tenants }) => (
  <TerminalTabViewSection title={`Tenants it created · ${tenants.length}`} depth={1}
    items={{ created: { content: <CreatedTenants tenants={tenants} /> } }} />
)

// ── the inspector: one application ──────────────────────────────────────

function ApplicationInspector({ application, tenants, onToast, onChanged, onRevoke, onPurge, busy }) {
  const created = useMemo(() => tenants.filter((t) => t.application === application.username), [tenants, application.username])

  // A revoked seat is read-only: its keys are gone and it can prove nothing
  // (RFC-0019 S7), so the credential surface makes no sense — but a purge
  // (F6: the operator's explicit further step, removing the row outright)
  // is still a danger action that belongs here. The tenants it created
  // keep their link until that purge, and stay visible either way.
  if (application.retired_at) {
    return (
      <>
        <div className="flex items-center justify-between border-b border-midnight-border bg-midnight-elevated/40 px-3 py-2.5">
          <div className="flex items-center gap-2">
            <span className="flex h-7 w-7 items-center justify-center border border-midnight-border-subtle bg-midnight-elevated text-midnight-text-subdued"><Ban size={14} /></span>
            <div>
              <div className="font-mono text-sm text-midnight-text-subdued line-through">{application.username}</div>
              <div className="text-[10px] text-midnight-text-subdued">revoked {fmtDate(application.retired_at)} · its keys are gone</div>
            </div>
          </div>
        </div>
        <TerminalTabViewSection title="Danger" depth={1} items={{
          purge: { content: (
            <div className="px-3 py-2">
              <TerminalButton size="small" variant="ghost" icon={<Trash2 className="h-3 w-3" />} onClick={onPurge} disabled={busy}>purge application</TerminalButton>
              <p className={`mt-1 ${muted}`}>Removes this seat for good. The tenants it created lose their "created by" link and become ordinary operator-managed tenants.</p>
            </div>
          ) },
        }} />
        <CreatedTenantsSection tenants={created} />
      </>
    )
  }

  return (
    <>
      <MemberInspector
        tenant={CLUSTER_TENANT} member={application} onToast={onToast} onChanged={onChanged} onRemove={onRevoke}
        capHelp={SCOPE_HELP} defaultCaps={ALL_SCOPES} allowApiKey={false}
        pubKeyFieldTitle="public key (base64, ed25519)"
        pubKeyHint={publicKeyHint}
        dangerLabel="revoke application" dangerNote="Its keys are deleted immediately. The tenants it created keep the link and stay operator-managed until relinked."
        dangerDisabled={busy}
      />
      <DelegationSection application={application} onToast={onToast} onChanged={onChanged} disabled={busy} />
      <CreatedTenantsSection tenants={created} />
    </>
  )
}

// DelegationSection — the act.as grant (RFC-0019 §17, D-A12). It is the
// first permission in statefs that lives on a SEAT rather than on a key,
// so it is the only thing in this panel an operator can turn on and off
// without touching credentials at all: the flag is read fresh on every
// exchange, so switching it off ends new delegation immediately.
//
// Turning it ON goes through a confirmation, because it is the one switch
// here that widens what an application may do rather than narrowing it.
// Turning it OFF does not: withdrawing a power is never the mistake a
// confirmation exists to prevent.
function DelegationSection({ application, onToast, onChanged, disabled }) {
  const [asking, setAsking] = useState(false)
  const [saving, setSaving] = useState(false)
  const granted = !!application.act_as

  const write = useCallback(async (next) => {
    setSaving(true)
    try {
      await api.setActAs(CLUSTER_TENANT, application.username, next)
      onToast(next
        ? `${application.username} may now act as the identities it created`
        : `${application.username} may no longer act as anyone — tokens already minted last until they expire`)
      onChanged()
    } catch (e) { onToast('act.as change failed: ' + (e.message || e)) } finally { setSaving(false) }
  }, [application.username, onChanged, onToast])

  return (
    <>
      <TerminalTabViewSection title="Delegation" depth={1} items={{
        'act.as': { content: (
          <div className="px-3 py-2">
            <TerminalToggle
              checked={granted}
              disabled={disabled || saving}
              onChange={() => (granted ? write(false) : setAsking(true))}
              label="act on behalf of its identities"
            />
            <p className={`mt-1 ${muted}`}>
              {granted
                ? 'On. This application can exchange its own signed assertion for a token that acts as an identity it created, in a tenant it created — with that identity\u2019s grants, never more. Every token and ticket records both names. Switch it off and the next exchange is refused; tokens already minted last until they expire (15 minutes), and a token that holds \u2018own\u2019 can leave a key behind before it does.'
                : 'Off. This application can seat identities, mint their keys and grant them namespaces, but cannot act as any of them. Turn this on only for an application that needs to do work in its users\u2019 name, such as a background job.'}
            </p>
          </div>
        ) },
      }} />
      <TerminalDialogConfirmation isOpen={asking} onClose={() => setAsking(false)} title="allow act.as"
        content={`Let ${application.username} act as identities it created? It will be able to read and write exactly what those identities are granted, in the tenants it created, and every token and ticket will name both the identity and this application. It can never act as an identity it did not create, and it gains nothing in its own name.`}
        onCancel={() => setAsking(false)} onAccept={() => { setAsking(false); write(true) }} />
    </>
  )
}

// ── the rail ────────────────────────────────────────────────────────────

function ApplicationRow({ application, selected, tenantCount, onSelect }) {
  const revoked = !!application.retired_at
  const nameColor = revoked ? 'text-midnight-text-subdued line-through' : selected ? 'text-midnight-accent-bright' : 'text-midnight-text-primary'
  return (
    <button onClick={onSelect}
      className={`flex w-full items-center gap-2.5 border-b border-midnight-border/50 border-l-2 px-3 py-2 text-left ${selected ? 'border-l-midnight-accent-bright bg-midnight-elevated' : 'border-l-transparent hover:bg-midnight-elevated/50'} ${revoked ? 'opacity-50' : ''}`}>
      {revoked
        ? <Ban size={13} className="text-midnight-text-subdued" />
        : <AppWindow size={13} className={selected ? 'text-midnight-accent-bright' : 'text-midnight-text-subdued'} />}
      <span className="min-w-0 flex-1">
        <span className={`block truncate font-mono text-xs ${nameColor}`}>{application.username}</span>
        <span className="block truncate text-[10px] text-midnight-text-subdued">
          {revoked ? 'revoked' : `${tenantCount} tenant${tenantCount === 1 ? '' : 's'}`}
        </span>
      </span>
    </button>
  )
}

// ── the workbench ───────────────────────────────────────────────────────

export default function ApplicationsPanel({ onToast }) {
  const [applications, setApplications] = useState([])
  const [tenants, setTenants] = useState([])
  const [loaded, setLoaded] = useState(false)
  const [username, setUsername] = useState(null)
  const [filter, setFilter] = useState('')
  const [registering, setRegistering] = useState(false)
  const [confirm, setConfirm] = useState(null) // the application username awaiting a revoke
  const [purgeConfirm, setPurgeConfirm] = useState(null) // the application username awaiting a purge
  const [busyName, setBusyName] = useState(null) // the username with a revoke/purge in flight

  const refreshApplications = useCallback(async () => {
    try {
      const members = (await api.members(CLUSTER_TENANT)).members || []
      setApplications(members.filter((m) => m.kind === 'application'))
    } catch (e) { onToast('applications load failed: ' + (e.message || e)) } finally { setLoaded(true) }
  }, [onToast])
  const refreshTenants = useCallback(async () => {
    try { setTenants((await api.tenants()).tenants || []) } catch (e) { onToast('tenants load failed: ' + (e.message || e)) }
  }, [onToast])
  useEffect(() => { refreshApplications(); refreshTenants() }, [refreshApplications, refreshTenants])

  const needle = filter.trim().toLowerCase()
  const shown = needle ? applications.filter((a) => a.username.includes(needle)) : applications
  const application = applications.find((a) => a.username === username) || null
  // One pass over the tenants for the whole rail. `application` is null on
  // a tenant no application created, which must not count anywhere.
  const tenantCounts = useMemo(() => {
    const counts = new Map()
    for (const tenant of tenants) {
      if (!tenant.application) continue
      counts.set(tenant.application, (counts.get(tenant.application) || 0) + 1)
    }

    return counts
  }, [tenants])

  // busyName gives the revoke/purge button a pending state (RFC-0019
  // review F6): disabled while its own request is in flight, so a second
  // click before the first response lands cannot fire a duplicate call.
  const revokeApplication = async (name) => {
    setBusyName(name)
    try {
      await api.removeMember(CLUSTER_TENANT, name)
      onToast(`application "${name}" revoked`)
    } catch (e) { onToast('revoke failed: ' + (e.message || e)) }
    finally { setBusyName(null) }
    // Refresh either way: a failed revoke may still have moved the seat,
    // and the rail must never disagree with the directory.
    refreshApplications(); refreshTenants()
  }

  const purgeApplication = async (name) => {
    setBusyName(name)
    try {
      await api.purgeMember(CLUSTER_TENANT, name)
      onToast(`application "${name}" purged`)
    } catch (e) { onToast('purge failed: ' + (e.message || e)) }
    finally { setBusyName(null) }
    refreshApplications(); refreshTenants()
  }

  return (
    <div className="grid h-full min-h-0 gap-3 max-lg:h-auto max-lg:grid-cols-1 lg:grid-cols-[17rem_minmax(0,1fr)]">
      <Panel title="Applications" count={loaded ? applications.length : undefined} action={<TerminalButton size="small" icon={<Plus className="h-3 w-3" />} onClick={() => setRegistering(true)} title="register an application" />}>
        <div className="flex items-center gap-2 border-b border-midnight-border px-2 py-1.5">
          <Search size={12} className="text-midnight-text-subdued" />
          <input value={filter} onChange={(e) => setFilter(e.target.value)} placeholder="filter" className="w-full bg-transparent font-mono text-[11px] text-midnight-text-body placeholder:text-midnight-text-hint focus:outline-none" />
        </div>
        {!loaded ? <Empty>loading…</Empty> : shown.length === 0 ? (
          <Empty>{applications.length ? 'nothing matches' : 'no applications yet — register the first'}</Empty>
        ) : shown.map((a) => (
          <ApplicationRow key={a.id || a.username} application={a} selected={username === a.username}
            tenantCount={tenantCounts.get(a.username) || 0} onSelect={() => setUsername(a.username)} />
        ))}
        <p className={`px-3 py-3 ${muted}`}>An application is a caller proven by its own keys, never a password. Pick one to manage its keys and see what it created.</p>
      </Panel>

      <Panel title="Inspector" count={application ? application.username : undefined}>
        {application ? (
          <ApplicationInspector application={application} tenants={tenants} onToast={onToast}
            onChanged={refreshApplications} onRevoke={() => setConfirm(application.username)}
            onPurge={() => setPurgeConfirm(application.username)} busy={busyName === application.username} />
        ) : <Empty>select an application on the left, or register one</Empty>}
      </Panel>

      <RegisterApplicationDialog open={registering} onClose={() => setRegistering(false)} onDone={(name) => { refreshApplications(); setUsername(name) }} onToast={onToast} />
      <TerminalDialogConfirmation isOpen={!!confirm} onClose={() => setConfirm(null)} title="revoke application"
        content={`Revoke ${confirm}? Its keys are deleted immediately and it can no longer prove itself. The tenants it created keep the link and stay operator-managed until an operator links another application.`}
        onCancel={() => setConfirm(null)} onAccept={() => { const name = confirm; setConfirm(null); revokeApplication(name) }} />
      <TerminalDialogConfirmation isOpen={!!purgeConfirm} onClose={() => setPurgeConfirm(null)} title="purge application"
        content={`Permanently remove ${purgeConfirm}'s revoked seat? The tenants it created lose their "created by" link and become ordinary operator-managed tenants. This cannot be undone.`}
        onCancel={() => setPurgeConfirm(null)} onAccept={() => { const name = purgeConfirm; setPurgeConfirm(null); purgeApplication(name) }} />
    </div>
  )
}
