import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  TerminalButton, TerminalInput, TerminalSelect, TerminalTable, TerminalToggle,
  TerminalDialog, TerminalDialogConfirmation, TerminalSecretReveal, TerminalTabViewSection, FilterChips,
  groupTree, flattenTree, groupKeys, ancestorKeys,
} from '@quantumwake/terminal-ux-components'
import { sponsorOf, parentOf } from '../lib/sponsors'
import { Building2, User, Cog, Bot, AppWindow, KeyRound, Fingerprint, Lock, Plus, Trash2, Search, SquarePen } from 'lucide-react'
import { api } from '../api'
import { useOpenRows, useReveal, rowId } from '../lib/openRows'
import { shellWord } from '../lib/shellWord'

// TenantsPanel — the OPERATOR console's identity surface (RFC-0011 §6a):
// provision tenants with their first admin, and reach directly into any
// tenant's members and credentials. Day-to-day self-service lives in the
// tenant console (home.*); this is the operator's override.
//
// Layout: a two-pane workbench —
//
//   RAIL      tenants — pick one (+ create)
//   CENTRE    the tenant: header band, then its members; a member opens
//             under its row: properties, credentials, actions
//
// The rail is a picker (groups, a filter, a count), so it stays a rail. The
// members are a table, so it keeps its columns and each row opens in place
// (a click, Enter or Space; several can be open). An agent or service seat
// with a sponsor sits under the member that sponsors it, behind a count
// button in the sponsor's row (memberRows); kind chips filter the table, and
// a seat whose sponsor they hide is a top-level row with its sponsor named. A link names a row:
// #/tenants/<slug> picks the tenant, #/tenants/<slug>/<username> opens the
// member.
//
// Visual system: the page is `base`; panels sit on `surface` with a
// border and a header band; cards inside panels step up to `elevated`.
// Boundaries come from the background ladder, not from borders alone.
// Mutations open dialogs so the reading surface stays calm.
//
// The rail groups tenants by the application that created them (a tenant
// with no application sits under "system default"). An application's self-serve
// signups otherwise land as ordinary operator-created tenants and would
// turn the rail into one flat list that keeps growing without bound
// (2026-09-13 direction); grouping keeps it scannable as that count grows.
// Each group is a controlled `TerminalTabViewSection` (`TenantGroup` below
// wraps it with the rows and the "show N more" foot); the panel drives
// which groups are open, so a filter can force every matching group open
// without fighting a click. Groups start collapsed except the one holding
// the selected tenant — opening follows the selection, not the click, so a
// tenant selected before the list catches up (the one just created) still
// surfaces. A group header's count is always the group's true total, never
// the filtered count: it answers how big an application's tenant
// population is, which a filter does not change.

export const fmtDate = (s) => (s ? new Date(s).toLocaleString() : '—')
// fmtShort: one line inside a narrow card — day + hh:mm, no seconds.
export const fmtShort = (s) => (s ? new Date(s).toLocaleString([], { dateStyle: 'short', timeStyle: 'short' }) : '—')
export const label = 'text-[11px] font-semibold uppercase tracking-[0.06em] text-studio-quiet'
export const muted = 'text-[13px] leading-relaxed text-studio-faint'
export const KIND = {
  person: { icon: <User size={11} />, tint: '#34d399', what: 'signs in' },
  service: { icon: <Cog size={11} />, tint: '#22d3ee', what: 'keys only' },
  agent: { icon: <Bot size={11} />, tint: '#f472b6', what: 'keys only, acts for someone' },
  application: { icon: <AppWindow size={11} />, tint: '#fbbf24', what: 'keys only, provisions tenants' },
}
// An application is seated in `_cluster` and nowhere else (RFC-0019 §6.2,
// I-1), so a tenant seat is never one of them: this panel offers and counts
// only these kinds, and the applications tab owns the rest.
export const TENANT_KINDS = Object.keys(KIND).filter((k) => k !== 'application')
const CRED_ICON = { password: <Lock size={11} />, api_key: <KeyRound size={11} />, public_key: <Fingerprint size={11} /> }
export const CAP_HELP = { read: 'list · scan · query · find', write: 'create · append', own: 'delete · re-scope · share what I own', manage: 'the tenant plane: members · keys · any namespace (admins)' }

// ── primitives of the visual system ─────────────────────────────────────

// Panel: a surface with a header band. `action` sits at the header's right.
// The ladder (style guide, "Principles"): the page is ground, a Panel is
// one step up (panel) with a header band (header), a Card one more (card).
// Below lg the workbench columns stack, and each panel keeps a usable
// height instead of collapsing to its header.
export function Panel({ title, count, action, children, className = '' }) {
  return (
    <section className={`flex min-h-0 flex-col border border-studio-line bg-studio-panel max-lg:min-h-[22rem] ${className}`}>
      <header className="flex h-10 flex-none items-center justify-between gap-2 border-b border-studio-line bg-studio-header px-3">
        <span className="flex min-w-0 items-baseline gap-2">
          <span className="truncate text-[13px] font-semibold text-studio-text">{title}</span>
          {count != null && <span className="font-mono text-[11px] text-studio-faint">{count}</span>}
        </span>
        {action}
      </header>
      <div className="min-h-0 flex-1 overflow-auto">{children}</div>
    </section>
  )
}

// A card inside an open row. The open row is one step down from where it
// sat: a member row (in a table on a panel) opens on `ground`, so its cards
// are `panel`; an application row (a list row on a card) opens on `panel`, so
// its cards are `card`. Each carries a `line`.
export const RAISED_ON_GROUND = 'border border-studio-line bg-studio-panel'
export const RAISED_ON_PANEL = 'border border-studio-line bg-studio-card'

// Card: a block inside a panel, one step up the ladder.
export const Card = ({ children, className = '' }) => (
  <div className={`border border-studio-line bg-studio-card ${className}`}>{children}</div>
)

export const Chip = ({ children, color }) => (
  <span className="inline-flex items-center gap-1 border px-1.5 py-px font-mono text-[10px]" style={{ color, borderColor: `${color}66`, background: `${color}14` }}>{children}</span>
)

export const KindChip = ({ kind }) => { const k = KIND[kind] || KIND.person; return <Chip color={k.tint}>{k.icon}{kind}</Chip> }

export function Field({ title, children, className = '' }) {
  return (
    <label className={`flex flex-col gap-1 ${className}`}>
      <span className={label}>{title}</span>
      {children}
    </label>
  )
}

export function DialogActions({ onCancel, onOk, ok, disabled }) {
  return (
    <div className="flex justify-end gap-2 pt-1">
      <TerminalButton size="small" variant="ghost" onClick={onCancel}>cancel</TerminalButton>
      <TerminalButton size="small" disabled={disabled} onClick={onOk}>{ok}</TerminalButton>
    </div>
  )
}

export const Empty = ({ children }) => <div className="m-3 border border-dashed border-studio-dashed p-4 text-center text-[13px] text-studio-faint">{children}</div>

// CapsPicker: the capabilities a new credential may exercise (they only
// narrow — a key never exceeds the seat's rights). Default read + write;
// manage is opt-in so a leaked notebook key cannot wipe data.
// `help` swaps in a different vocabulary (e.g. cluster-seat scopes) for a
// caller that is not a tenant seat; it defaults to the tenant's own words.
export function CapsPicker({ caps, onChange, help = CAP_HELP }) {
  const toggle = (c) => onChange(caps.includes(c) ? caps.filter((x) => x !== c) : [...caps, c])
  return (
    <div>
      <span className={label}>capabilities</span>
      <div className="mt-1 flex items-center gap-4">
        {Object.entries(help).map(([c, what]) => (
          <div key={c} className="flex flex-col gap-0.5">
            <TerminalToggle size="small" label={c} checked={caps.includes(c)} onChange={() => toggle(c)} />
            <span className="pl-1 text-[10px] text-midnight-text-subdued">{what}</span>
          </div>
        ))}
      </div>
    </div>
  )
}

// ── dialogs (every mutation) ────────────────────────────────────────────

function CreateTenantDialog({ open, onClose, onDone, onToast }) {
  const [f, setF] = useState({ slug: '', display_name: '', username: '', password: '' })
  const set = (k) => (e) => setF({ ...f, [k]: e.target.value })
  const create = async () => {
    if (!f.slug || !f.username) return onToast('slug and admin username are required')
    try {
      await api.createTenant(f.slug, f.display_name, { username: f.username, password: f.password })
      onToast(`tenant "${f.slug}" created — ${f.username} is its admin`)
      setF({ slug: '', display_name: '', username: '', password: '' }); onClose(); onDone(f.slug)
    } catch (e) { onToast('create failed: ' + (e.message || e)) }
  }
  return (
    <TerminalDialog isOpen={open} onClose={onClose} title="create a tenant" width="32rem">
      <div className="grid gap-3 p-1">
        <p className={muted}>A tenant is the wall data lives behind. Its first admin then manages members and credentials from the tenant console; for an identity that exists, leave the password empty and then make a credential for this tenant.</p>
        <div className="grid grid-cols-2 gap-3">
          <Field title="slug"><TerminalInput placeholder="acme" value={f.slug} onChange={set('slug')} /></Field>
          <Field title="display name"><TerminalInput placeholder="Acme Corp" value={f.display_name} onChange={set('display_name')} /></Field>
          <Field title="first admin"><TerminalInput placeholder="alice" value={f.username} onChange={set('username')} /></Field>
          <Field title="password (new identities only)"><TerminalInput type="password" placeholder="••••••" value={f.password} onChange={set('password')} onKeyDown={(e) => e.key === 'Enter' && create()} /></Field>
        </div>
        <DialogActions onCancel={onClose} onOk={create} ok="create tenant" disabled={!f.slug || !f.username} />
      </div>
    </TerminalDialog>
  )
}

// RenameTenantDialog changes a tenant's DISPLAY name only. The slug is
// shown beside it, uneditable, because that is the question an operator
// will have the moment they open this: no, the identity does not move.
// Every URL, token claim and namespace scope keeps working.
function RenameTenantDialog({ tenant, open, onClose, onDone, onToast }) {
  const [name, setName] = useState(tenant.display_name || '')
  const [saving, setSaving] = useState(false)

  // Reopening on another tenant, or after a cancel, starts from what is
  // stored rather than from whatever was typed last time.
  useEffect(() => { if (open) setName(tenant.display_name || '') }, [open, tenant.slug, tenant.display_name])

  const rename = async () => {
    const next = name.trim()
    if (!next) return onToast('a display name is required')
    setSaving(true)
    try {
      await api.renameTenant(tenant.slug, next)
      onToast(`${tenant.slug} is now "${next}"`)
      onClose(); onDone()
    } catch (e) { onToast('rename failed: ' + (e.message || e)) } finally { setSaving(false) }
  }

  return (
    <TerminalDialog isOpen={open} onClose={onClose} title="rename tenant" width="30rem">
      <div className="grid gap-3 p-1">
        <p className={muted}>The display name is a label. The slug <span className="font-mono text-midnight-text-body">{tenant.slug}</span> does not change — it is how this tenant is named in every URL, every token and every namespace's scope.</p>
        <Field title="display name">
          <TerminalInput placeholder="Acme Corp" value={name} onChange={(e) => setName(e.target.value)}
            onKeyDown={(e) => e.key === 'Enter' && rename()} />
        </Field>
        <DialogActions onCancel={onClose} onOk={rename} ok="rename" disabled={saving || !name.trim()} />
      </div>
    </TerminalDialog>
  )
}

function SeatDialog({ tenant, open, onClose, onDone, onToast }) {
  const [form, setForm] = useState({ username: '', kind: 'person', password: '', is_admin: false })
  const seat = async () => {
    if (!form.username) return onToast('username is required')
    try {
      await api.addMember(tenant, { username: form.username.trim(), kind: form.kind, password: form.kind === 'person' ? form.password : '', is_admin: form.kind === 'person' && form.is_admin })
      onToast(`${form.username} seated in ${tenant}`); setForm({ username: '', kind: 'person', password: '', is_admin: false }); onClose(); onDone(form.username)
    } catch (e) { onToast('seat failed: ' + (e.message || e)) }
  }
  return (
    <TerminalDialog isOpen={open} onClose={onClose} title={`seat a member · ${tenant}`} width="30rem">
      <div className="grid gap-3 p-1">
        <p className={muted}>A new identity is created. For one that exists, leave the password empty: a credential from another tenant does not sign in here, so then make one for this tenant.</p>
        <Field title="username"><TerminalInput placeholder="bob" value={form.username} onChange={(e) => setForm({ ...form, username: e.target.value })} /></Field>
        <Field title="kind"><TerminalSelect value={form.kind} options={TENANT_KINDS.map((k) => ({ value: k, label: `${k} — ${KIND[k].what}` }))} onChange={(v) => setForm({ ...form, kind: v })} /></Field>
        {form.kind === 'person' && (
          <>
            <Field title="password (new identities only)"><TerminalInput type="password" placeholder="••••••" value={form.password} onChange={(e) => setForm({ ...form, password: e.target.value })} /></Field>
            <TerminalToggle size="small" label="tenant admin" checked={form.is_admin} onChange={(v) => setForm({ ...form, is_admin: v })} />
          </>
        )}
        <DialogActions onCancel={onClose} onOk={seat} ok="seat" disabled={!form.username} />
      </div>
    </TerminalDialog>
  )
}

// CredentialDialog: issue an api key · register a public key · reset a
// password · mint an enrollment token. Secrets are shown ONCE, inside the
// dialog, through TerminalSecretReveal.
// `capHelp`/`defaultCaps` swap in a different vocabulary and starting
// selection (a cluster seat's scopes rather than a tenant seat's words);
// `pubKeyFieldTitle`/`pubKeyHint` swap the paste-a-key copy for a caller
// that never runs `statefs keygen` against a tenant.
export function CredentialDialog({
  tenant, member, which, onClose, onDone, onToast,
  capHelp = CAP_HELP, defaultCaps = ['read', 'write', 'own'],
  pubKeyFieldTitle = 'public key (base64, printed by keygen)',
  pubKeyHint = <>On the machine that will connect: <code>statefs keygen --username {member?.username}</code>. Paste the printed public key; the private key never leaves that machine.</>,
}) {
  const [keyForm, setKeyForm] = useState({ label: '', days: '', caps: defaultCaps })
  const [pubForm, setPubForm] = useState({ public_key: '', label: '', caps: defaultCaps })
  const [pw, setPw] = useState('')
  const [secret, setSecret] = useState(null)
  useEffect(() => { setSecret(null); setPw('') }, [which, member])
  if (!which || !member) return null

  const finish = () => { setSecret(null); onClose(); onDone() }
  const act = async (fn, msg) => { try { await fn(); onToast(msg); onDone() } catch (e) { onToast(msg + ' failed: ' + (e.message || e)) } }
  const issueKey = () => act(async () => {
    const out = await api.addAuthenticator(tenant, { username: member.username, kind: 'api_key', label: keyForm.label || 'key', caps: keyForm.caps, expires_days: Number(keyForm.days) || 0 })
    setSecret({ value: out.key, label: 'api key — copy now, shown only once', note: <>Exchanged for short-lived tokens by the SDK: <code>Client(api_key=…)</code>. It never rides ordinary requests.</> })
    setKeyForm({ label: '', days: '', caps: defaultCaps })
  }, `api key issued for ${member.username}`)
  const registerKey = () => act(async () => {
    await api.addAuthenticator(tenant, { username: member.username, kind: 'public_key', alg: 'ed25519', public_key: pubForm.public_key.trim(), label: pubForm.label || 'key', caps: pubForm.caps })
    setPubForm({ public_key: '', label: '', caps: defaultCaps }); onClose()
  }, `public key registered for ${member.username}`)
  const savePassword = () => act(async () => { await api.resetPassword(tenant, member.username, pw); onClose() }, `password reset for ${member.username}`)

  const titles = { key: `issue an API key · ${member.username}`, pubkey: `register a public key · ${member.username}`, password: `reset password · ${member.username}` }
  return (
    <TerminalDialog isOpen onClose={secret ? finish : onClose} title={titles[which]} width="32rem">
      <div className="grid gap-3 p-1">
        {secret ? <TerminalSecretReveal value={secret.value} label={secret.label} note={secret.note} onDone={finish} /> : which === 'key' ? (
          <>
            <p className={muted}>For notebooks and pipelines. Shown once; the SDK trades it for short-lived tokens.</p>
            <div className="grid grid-cols-[1fr_8rem] gap-3">
              <Field title="label"><TerminalInput placeholder="notebooks" value={keyForm.label} onChange={(e) => setKeyForm({ ...keyForm, label: e.target.value })} /></Field>
              <Field title="expires (days)"><TerminalInput placeholder="never" value={keyForm.days} onChange={(e) => setKeyForm({ ...keyForm, days: e.target.value })} /></Field>
            </div>
            <CapsPicker caps={keyForm.caps} onChange={(caps) => setKeyForm({ ...keyForm, caps })} help={capHelp} />
            <DialogActions onCancel={onClose} onOk={issueKey} ok="issue" />
          </>
        ) : which === 'pubkey' ? (
          <>
            <p className={muted}>{pubKeyHint}</p>
            <Field title={pubKeyFieldTitle}><TerminalInput placeholder="paste the public key" value={pubForm.public_key} onChange={(e) => setPubForm({ ...pubForm, public_key: e.target.value })} /></Field>
            <Field title="label"><TerminalInput placeholder="laptop" value={pubForm.label} onChange={(e) => setPubForm({ ...pubForm, label: e.target.value })} /></Field>
            <CapsPicker caps={pubForm.caps} onChange={(caps) => setPubForm({ ...pubForm, caps })} help={capHelp} />
            <DialogActions onCancel={onClose} onOk={registerKey} ok="register" disabled={!pubForm.public_key.trim()} />
          </>
        ) : (
          <>
            <TerminalInput type="password" placeholder="new password" value={pw} onChange={(e) => setPw(e.target.value)} onKeyDown={(e) => e.key === 'Enter' && savePassword()} />
            <DialogActions onCancel={onClose} onOk={savePassword} ok="reset" disabled={!pw} />
          </>
        )}
      </div>
    </TerminalDialog>
  )
}

// ── the inspector: one member ───────────────────────────────────────────

// LoginLine: the one command that uses an enrollment URL. It makes the key on
// that machine and enrolls it, and works with every version of statefs in use
// (`statefs enroll` before v0.7.7 fails on a new machine). It also changes who
// the statefs command is there, so it says that, and the way back. A bare token
// gives no line: the command needs the URL. Both words go through shellWord, so
// a link or a name with a quote or a space still gives one line the shell reads.
export function LoginLine({ url, name }) {
  if (!url?.includes('://')) return null
  return (
    <div className="grid gap-1.5">
      <code className="select-all break-all border border-midnight-border px-2.5 py-2 font-mono text-[11px] text-midnight-text-primary">{`statefs login ${shellWord(url)} --username ${shellWord(name)}`}</code>
      <p className={muted}>That machine then uses {name} for the <code>statefs</code> command. To go back to another sign-in there: <code>statefs context use</code>.</p>
    </div>
  )
}

// MemberInspector shows one seat's credentials and lets an operator add or
// revoke them. It serves both a tenant member and a cluster-seat caller
// (an application): `capHelp`/`defaultCaps` swap the capability vocabulary,
// `allowApiKey` hides the api-key path where it makes no sense, and
// `dangerLabel`/`dangerNote` name the seat's own removal action.
export function MemberInspector({
  tenant, member, onToast, onChanged, onRemove,
  capHelp = CAP_HELP, defaultCaps = ['read', 'write', 'own'],
  allowApiKey = true,
  pubKeyFieldTitle, pubKeyHint,
  dangerLabel = 'remove from tenant',
  dangerNote = 'Grants here are revoked; the identity survives in other tenants.',
  // dangerDisabled: true while the danger action's own request is in
  // flight (RFC-0019 review F6) — a pending state so a second click
  // cannot fire a duplicate revoke/remove before the first lands.
  dangerDisabled = false,
  // raised: the class of a card in the open row (see RAISED_ON_GROUND).
  raised = RAISED_ON_PANEL,
}) {
  const [creds, setCreds] = useState([])
  const [dialog, setDialog] = useState(null)
  // Enrollment, inline: pick caps → mint → reveal; held until dismissed.
  const [enroll, setEnroll] = useState(null) // { picking, caps, generatePassphrase } | { value, caps, passphrase }
  useEffect(() => { setEnroll(null) }, [member.id])
  const mintEnrollment = async (caps, generatePassphrase) => {
    try {
      const out = await api.enrollToken(tenant, member.username, caps, generatePassphrase)
      setEnroll({ value: out.enroll_url || out.token, caps: out.caps || caps, passphrase: out.passphrase })
      onToast(`enrollment URL minted for ${member.username} (${(out.caps || caps).join(' · ')})`)
    } catch (e) { onToast('enrollment failed: ' + (e.message || e)) }
  }
  const refresh = useCallback(async () => {
    try { setCreds((await api.authenticators(tenant, member.username)).authenticators || []) } catch (e) { onToast('credentials: ' + (e.message || e)) }
  }, [tenant, member.username, onToast])
  useEffect(() => { refresh() }, [refresh])
  const act = async (fn, msg) => { try { await fn(); onToast(msg); refresh(); onChanged() } catch (e) { onToast(msg + ' failed: ' + (e.message || e)) } }
  const k = KIND[member.kind] || KIND.person

  return (
    <div className="grid gap-3 text-left">
      <p className={muted}>
        <span className="font-mono text-studio-text">{member.username}</span> · {member.kind} · {k.what}{member.is_admin ? ' · tenant admin' : ''}
      </p>

      <div className={raised}><TerminalTabViewSection title="Seat" items={{
        seated: { content: <Row k="seated" v={fmtDate(member.created_at)} /> },
        admin: { content: member.kind === 'person' ? <div className="flex items-center justify-between px-3 py-1"><span className="font-mono text-[11px] text-midnight-text-subdued">tenant admin</span><TerminalToggle size="small" checked={member.is_admin} onChange={(v) => act(() => api.setAdmin(tenant, member.username, v), `${member.username} admin=${v}`)} /></div> : <Row k="admin" v="— (keys-only kind)" /> },
      }} /></div>

      <div className={raised}><TerminalTabViewSection title="Credentials" depth={1} items={{
        add: { content: (
          <div className="flex flex-wrap gap-1.5 px-3 py-2">
            {allowApiKey && <TerminalButton size="small" icon={<KeyRound className="h-3 w-3" />} onClick={() => setDialog('key')}>api key</TerminalButton>}
            <TerminalButton size="small" variant="secondary" icon={<Fingerprint className="h-3 w-3" />} onClick={() => setDialog('pubkey')}>public key</TerminalButton>
            {member.kind !== 'person' && <TerminalButton size="small" variant="ghost" onClick={() => setEnroll({ picking: true, caps: defaultCaps, generatePassphrase: false })}>enrollment URL</TerminalButton>}
            {member.kind === 'person' && <TerminalButton size="small" variant="ghost" icon={<Lock className="h-3 w-3" />} onClick={() => setDialog('password')}>reset password</TerminalButton>}
          </div>
        ) },
        enroll: { content: enroll?.picking ? (
          <div className="grid gap-2 px-3 pb-2">
            <CapsPicker caps={enroll.caps} onChange={(caps) => setEnroll({ ...enroll, caps })} help={capHelp} />
            <p className={muted}>The enrolled key — and every token it exchanges for — carries these. The host can ask for fewer, never more.</p>
            <TerminalToggle size="small" label="generate a passphrase too" checked={enroll.generatePassphrase} onChange={(v) => setEnroll({ ...enroll, generatePassphrase: v })} />
            <DialogActions onCancel={() => setEnroll(null)} onOk={() => mintEnrollment(enroll.caps, enroll.generatePassphrase)} ok="mint enrollment URL" disabled={enroll.caps.length === 0} />
          </div>
        ) : enroll ? (
          <div className="grid gap-2 px-3 pb-2">
            <TerminalSecretReveal value={enroll.value} label={`enrollment URL — single use, 15 minutes · ${enroll.caps.join(' · ')}`}
              note="Run the line below on the machine of this member. It makes a key there and enrolls it; the private key never leaves that machine."
              onDone={enroll.passphrase ? undefined : () => setEnroll(null)} />
            <LoginLine url={enroll.value} name={member.username} />
            {enroll.passphrase && <TerminalSecretReveal value={enroll.passphrase} label="passphrase" onDone={() => setEnroll(null)} />}
          </div>
        ) : null },
        list: { content: creds.length === 0 ? <Empty>no credentials yet</Empty> : (
          <div className="grid gap-2 px-3 pb-3">
            {creds.map((a) => (
              <Card key={a.id} className="px-2.5 py-2">
                <div className="flex items-center justify-between">
                  <span className="flex items-center gap-1.5 font-mono text-[11px] text-midnight-text-primary">
                    <span className="text-midnight-warning-bright">{CRED_ICON[a.kind]}</span>{a.kind.replace('_', ' ')}
                    {a.label && <span className="text-midnight-text-secondary">· {a.label}</span>}
                    {a.key_prefix && <span className="text-midnight-text-subdued">· {a.key_prefix}…</span>}
                    {a.fingerprint && <span className="text-midnight-text-subdued">· {a.fingerprint}</span>}
                  </span>
                  {a.kind !== 'password' && <button onClick={() => act(() => api.revokeAuthenticator(tenant, a.id, member.username), 'credential revoked')} className="text-[11px] text-midnight-danger-bright hover:opacity-70">revoke</button>}
                </div>
                <div className="mt-1.5 flex flex-wrap items-center gap-1">
                  {a.kind === 'password' ? <Chip color="#a78bfa">full</Chip> : (a.caps || []).map((c) => <Chip key={c} color="#a78bfa">{c}</Chip>)}
                  {a.alg && <Chip color="#9898a0">{a.alg}</Chip>}
                </div>
                <div className="mt-1.5 flex justify-between gap-2 whitespace-nowrap text-[10px] text-midnight-text-subdued"><span>created {fmtShort(a.created_at)}</span><span>used {fmtShort(a.last_used_at)}</span></div>
              </Card>
            ))}
          </div>
        ) },
      }} /></div>

      <div className={raised}><TerminalTabViewSection title="Danger" depth={1} items={{
        rm: { content: <div className="px-3 py-2"><TerminalButton size="small" variant="ghost" icon={<Trash2 className="h-3 w-3" />} onClick={onRemove} disabled={dangerDisabled}>{dangerLabel}</TerminalButton><p className={`mt-1 ${muted}`}>{dangerNote}</p></div> },
      }} /></div>

      <CredentialDialog tenant={tenant} member={member} which={dialog} onClose={() => setDialog(null)} onDone={() => { refresh(); onChanged() }} onToast={onToast}
        capHelp={capHelp} defaultCaps={defaultCaps} pubKeyFieldTitle={pubKeyFieldTitle} pubKeyHint={pubKeyHint} />
    </div>
  )
}

export const Row = ({ k, v }) => <div className="flex justify-between gap-3 px-3 py-1 font-mono text-[11px]"><span className="text-midnight-text-subdued">{k}</span><span className="text-midnight-text-body">{v}</span></div>

// ── the rail: tenants grouped by application ────────────────────────────

export const SYSTEM_DEFAULT_GROUP = 'system default'
// A group's `key` is its identity — what the open/closed set and React's
// reconciler key on — and is deliberately not its title: an application
// literally named "system default" would otherwise collide with the bucket
// for tenants no application created, and the two would open as one.
export const SYSTEM_DEFAULT_GROUP_KEY = 'system-default'
const applicationGroupKey = (applicationName) => 'application:' + applicationName
// SYSTEM_DEFAULT_AUTO_OPEN_LIMIT: on first load, with nothing selected yet,
// the system default group opens by itself only while it is still small
// enough to scan — once an application's signups push past this it stays closed
// like every other group, and the operator opens it deliberately.
const SYSTEM_DEFAULT_AUTO_OPEN_LIMIT = 25
// GROUP_PAGE_SIZE: a group renders at most this many rows before handing
// off to a "show N more" row — the full list already sits in memory, so
// this only bounds how much of it paints at once.
const GROUP_PAGE_SIZE = 50

// groupTenants buckets tenants by the application that created them:
// `system default` first for tenants no application created, then one
// group per application, alphabetically. Empty groups are dropped, so the
// rail never shows a header with nothing under it. A pure function of the
// tenant list — no state, no side effects — so it belongs in a useMemo,
// not an effect.
export function groupTenants(tenants) {
  const tenantsByApplicationName = new Map()
  const systemDefaultTenants = []
  for (const tenant of tenants) {
    const applicationName = (tenant.application || '').trim()
    if (!applicationName) { systemDefaultTenants.push(tenant); continue }
    const tenantsForApplication = tenantsByApplicationName.get(applicationName)
    if (!tenantsForApplication) { tenantsByApplicationName.set(applicationName, [tenant]); continue }
    tenantsForApplication.push(tenant)
  }
  const applicationGroups = Array.from(tenantsByApplicationName.entries())
    .sort(([firstApplicationName], [secondApplicationName]) => firstApplicationName.localeCompare(secondApplicationName))
    .map(([applicationName, applicationTenants]) => ({ key: applicationGroupKey(applicationName), name: applicationName, tenants: applicationTenants }))
  const systemDefaultGroup = { key: SYSTEM_DEFAULT_GROUP_KEY, name: SYSTEM_DEFAULT_GROUP, tenants: systemDefaultTenants }
  return [systemDefaultGroup, ...applicationGroups].filter((group) => group.tenants.length > 0)
}

// TenantRow: one tenant inside a group. Same look the flat rail used
// before grouping — a building icon, the slug, and its display name and
// member count once known.
function TenantRow({ tenant, selected, memberCount, onSelect }) {
  return (
    <button onClick={onSelect}
      className={`flex w-full items-center gap-2.5 border-b border-midnight-border/50 border-l-2 px-3 py-2 pl-6 text-left ${selected ? 'border-l-midnight-accent-bright bg-midnight-elevated' : 'border-l-transparent hover:bg-midnight-elevated/50'}`}>
      <Building2 size={13} className={selected ? 'text-midnight-accent-bright' : 'text-midnight-text-subdued'} />
      <span className="min-w-0 flex-1">
        <span className={`block truncate font-mono text-xs ${selected ? 'text-midnight-accent-bright' : 'text-midnight-text-primary'}`}>{tenant.slug}</span>
        <span className="block truncate text-[10px] text-midnight-text-subdued">{tenant.display_name || '—'}{memberCount != null ? ` · ${memberCount} member${memberCount === 1 ? '' : 's'}` : ''}</span>
      </span>
    </button>
  )
}

// TenantGroup: a group as a library section — the group's true total
// beside the title, rows capped at GROUP_PAGE_SIZE with a "show N more"
// foot. `open` is fully controlled by the caller — while a filter is
// active the caller forces every matching group open and refuses the
// toggle, so a click cannot fight the filter. depth=1 (font-semibold, no
// uppercase, panel-surface band) reads as a rail grouping rather than the
// bold uppercase shout of depth=0, and sits a step below the panel's own
// elevated header band.
function TenantGroup({ groupName, tenants, totalCount, filterText, open, onSetOpen, selectedSlug, memberCounts, onSelectTenant }) {
  const [visibleTenantCount, setVisibleTenantCount] = useState(GROUP_PAGE_SIZE)
  // Paging is per filter: new filter text is a different list, so the cap
  // goes back to one page. Adjusting state during render is React's own
  // answer to "derive state from a changed prop" — cheaper than an effect
  // (no extra commit) and far cheaper than folding the filter into the
  // element key, which would tear down and rebuild every mounted row on
  // every keystroke.
  const [filterTextAtLastReset, setFilterTextAtLastReset] = useState(filterText)
  const filterChanged = filterText !== filterTextAtLastReset
  if (filterChanged) {
    setFilterTextAtLastReset(filterText)
    setVisibleTenantCount(GROUP_PAGE_SIZE)
  }

  const cap = filterChanged ? GROUP_PAGE_SIZE : visibleTenantCount
  const visibleTenants = tenants.slice(0, cap)
  const remainingTenantCount = tenants.length - visibleTenants.length

  return (
    <TerminalTabViewSection
      title={groupName}
      count={totalCount}
      depth={1}
      collapsed={!open}
      onToggle={(collapsed) => onSetOpen(!collapsed)}
      items={{
        rows: {
          content: (
            <div>
              {visibleTenants.map((tenant) => (
                <TenantRow key={tenant.id} tenant={tenant} selected={selectedSlug === tenant.slug} memberCount={memberCounts[tenant.slug]} onSelect={() => onSelectTenant(tenant.slug)} />
              ))}
            </div>
          ),
        },
      }}
      footer={remainingTenantCount > 0 ? (
        <button onClick={() => setVisibleTenantCount((count) => count + GROUP_PAGE_SIZE)}
          className="w-full px-3 py-1.5 pl-6 text-left font-mono text-[10px] text-midnight-text-subdued hover:bg-midnight-elevated/50">
          show {Math.min(GROUP_PAGE_SIZE, remainingTenantCount)} more
        </button>
      ) : undefined}
    />
  )
}

// ── the centre: one tenant ──────────────────────────────────────────────

// The sponsor rules are shared with the home console (lib/sponsors.js):
// sponsorOf names a seat's sponsor; parentOf the row it sits under (never for
// an administrator, so a seat with admin rights is never in a closed group).
export { sponsorOf, parentOf }

// memberRows: the table's rows for one kind ('' for all), in tree order:
// each seat under its sponsor; people first, then by username. Only the open
// groups (`isOpen(username)`) show their seats. `depth` and `count` are by
// username, for the table's rowDepth and rowGroup.
const byPeopleThenName = (a, b) => ((a.kind === 'person' ? 0 : 1) - (b.kind === 'person' ? 0 : 1)) || (a.username < b.username ? -1 : a.username > b.username ? 1 : 0)
export function memberRows(members, kind, isOpen) {
  const shown = members.filter((m) => !kind || m.kind === kind)
  const roots = groupTree(shown, { key: (m) => m.username, parent: parentOf, compare: byPeopleThenName })
  const flat = flattenTree(roots, isOpen)
  return { rows: flat.map((r) => r.item), depth: new Map(flat.map((r) => [r.key, r.depth])), count: new Map(flat.map((r) => [r.key, r.count])), parents: groupKeys(roots), shown: shown.length }
}

// sponsorChain: the usernames above a seat, nearest first, so a link to a
// seat opens the groups it sits in (the library's ancestorKeys).
export const sponsorChain = (members, username) => ancestorKeys(members, { key: (m) => m.username, parent: parentOf }, username)

function TenantView({ tenant, members, rows, linkedMember, details, onSeat, onRemoveMember, onDeleteTenant, onRename }) {
  const counts = useMemo(() => members.reduce((c, m) => ({ ...c, [m.kind]: (c[m.kind] || 0) + 1 }), {}), [members])
  const [kind, setKind] = useState('')
  // groups: the sponsors whose seats show under them; a link opens the groups its seat sits in.
  const [groups, setGroups] = useState(() => new Set())
  useEffect(() => { setKind(''); setGroups(new Set()) }, [tenant.slug])
  // A link opens the groups its seat sits in when the link comes (again) and
  // the seat is found. A refresh of the members changes none of that, so it
  // never opens again a group that was closed.
  const linked = members.find((m) => m.username === linkedMember)
  const chain = linked ? sponsorChain(members, linkedMember) : []
  useEffect(() => {
    if (!linked || !chain.length) return
    setGroups((g) => (chain.every((u) => g.has(u)) ? g : new Set([...g, ...chain])))
  }, [tenant.slug, linkedMember, !!linked]) // eslint-disable-line react-hooks/exhaustive-deps
  const tree = useMemo(() => memberRows(members, kind, (u) => groups.has(u)), [members, kind, groups])
  // The scroll waits until the row is drawn: its groups open and no filter hiding it.
  // Once the row was brought into view, a group opened by hand later does not
  // scroll back to it.
  const linkedHidden = !!linked && !tree.rows.includes(linked)
  const revealed = useRef('')
  const linkKey = linkedMember ? `${tenant.slug}/${linkedMember}` : ''
  const readyNow = !!linked && !linkedHidden && chain.every((u) => groups.has(u))
  // The latch is for one link: it clears when the link goes (another tenant).
  if (!linked) revealed.current = ''
  if (readyNow) revealed.current = linkKey
  useReveal('member', linkKey, readyNow || (!!linked && revealed.current === linkKey))
  const toggleGroup = (u) => setGroups((g) => { const n = new Set(g); if (!n.delete(u)) n.add(u); return n })
  const allOpen = tree.parents.length > 0 && tree.parents.every((u) => groups.has(u))
  const kindChips = [{ key: 'all', name: 'every kind', count: members.length }, ...TENANT_KINDS.filter((k) => counts[k] || k === kind).map((k) => ({ key: k, name: k, count: counts[k] || 0 }))]
  return (
    <div className="flex h-full min-h-0 flex-col gap-3">
      <Card className="flex flex-none items-center justify-between px-4 py-3">
        <div className="flex items-center gap-3">
          <span className="flex h-9 w-9 items-center justify-center border border-midnight-accent/50 bg-midnight-accent/10 text-midnight-accent-bright"><Building2 size={16} /></span>
          <div>
            <div className="flex items-center gap-2">
              <span className="font-mono text-base text-midnight-text-primary">{tenant.slug}</span>
              {tenant.application && <Chip color={KIND.application.tint}>created by {tenant.application}</Chip>}
            </div>
            <div className="text-[11px] text-midnight-text-subdued">{tenant.display_name || 'no display name'} · created {fmtDate(tenant.created_at)}</div>
          </div>
        </div>
        <div className="flex items-center gap-4">
          <div className="flex gap-1.5">{TENANT_KINDS.map((k) => <Chip key={k} color={KIND[k].tint}>{KIND[k].icon}{counts[k] || 0}</Chip>)}</div>
          <TerminalButton size="small" icon={<Plus className="h-3 w-3" />} onClick={onSeat}>seat a member</TerminalButton>
          <TerminalButton size="small" variant="ghost" icon={<SquarePen className="h-3 w-3" />} onClick={onRename} title="rename tenant" />
          <TerminalButton size="small" variant="ghost" icon={<Trash2 className="h-3 w-3" />} onClick={onDeleteTenant} title="delete tenant" />
        </div>
      </Card>

      <Panel title="Members" count={kind ? `${tree.shown} of ${members.length}` : members.length} className="min-h-0 flex-1"
        action={tree.parents.length > 0 && <TerminalButton size="small" variant="ghost" onClick={() => setGroups(allOpen ? new Set() : new Set(tree.parents))}>{allOpen ? 'close every group' : 'open every group'}</TerminalButton>}>
        {members.length === 0 ? <Empty>no members — seat the first one</Empty> : (
          <>
          <div className="border-b border-studio-line px-3 py-2"><FilterChips label="Kind" items={kindChips} value={kind || 'all'} onChange={(k) => setKind(k === 'all' ? '' : k)} /></div>
          {linkedHidden && (
            <div role="note" className="flex items-center gap-3 border-b border-studio-line px-3 py-2 text-[12px] text-midnight-text-body">
              <span>{linkedMember} is hidden by the kind filter.</span>
              <TerminalButton size="small" variant="ghost" onClick={() => setKind('')}>show every kind</TerminalButton>
            </div>
          )}
          <TerminalTable
            columns={[
              { key: 'username', render: (m) => <span className="text-midnight-text-primary">{m.username}</span> },
              { key: 'kind', render: (m) => <KindChip kind={m.kind} /> },
              { key: 'sponsor', label: 'sponsor', render: (m) => (m.kind !== 'person' && m.sponsor && m.sponsor !== m.username ? <span className="text-midnight-text-body">{m.sponsor}</span> : <span className="text-midnight-text-subdued">—</span>) },
              { key: 'is_admin', label: 'admin', render: (m) => m.is_admin ? <Chip color="#a78bfa">admin</Chip> : <span className="text-midnight-text-subdued">—</span> },
              { key: 'created_at', label: 'seated', render: (m) => <span className="text-midnight-text-body">{fmtDate(m.created_at)}</span> },
              { key: 'act', label: '', align: 'right', render: (m) => <button onClick={(e) => { e.stopPropagation(); onRemoveMember(m.username) }} className="text-midnight-text-subdued hover:text-midnight-danger-bright" title="remove"><Trash2 size={12} /></button> },
            ]}
            rows={tree.rows} rowKey={(m) => `${tenant.slug}/${m.username}`} look="studio" framed={false}
            rowId={(m) => rowId('member', `${tenant.slug}/${m.username}`)} expandedKeys={rows.open} onRowClick={(m) => rows.toggle(`${tenant.slug}/${m.username}`)}
            rowDepth={(m) => tree.depth.get(m.username) || 0}
            rowGroup={(m) => { const n = tree.count.get(m.username) || 0; return n ? { count: n, open: groups.has(m.username), noun: 'sponsored', label: `${n} ${n === 1 ? 'seat' : 'seats'} sponsored by ${m.username}` } : null }}
            onGroupToggle={(m) => toggleGroup(m.username)}
            renderDetails={details} />
          </>
        )}
      </Panel>
    </div>
  )
}

// ── the workbench ───────────────────────────────────────────────────────

// `link` is the address' item (#/tenants/<slug>/<username>): the tenant to pick
// and the member to open.
export default function TenantsPanel({ onToast, link = { id: '', sub: '' } }) {
  const [tenants, setTenants] = useState([])
  const [slug, setSlug] = useState('')
  const [members, setMembers] = useState([])
  const [counts, setCounts] = useState({})
  const [q, setQ] = useState('')
  const [creating, setCreating] = useState(false)
  const [renaming, setRenaming] = useState(false)
  const [seating, setSeating] = useState(false)
  const [confirm, setConfirm] = useState(null) // {tenant} | {member}
  // openGroupKeys: which rail groups are expanded, by group key, component
  // state only — never persisted, never sent anywhere.
  const [openGroupKeys, setOpenGroupKeys] = useState(() => new Set())
  // firstLoadHandled: the "open system default if it is still small" rule
  // is a first-load decision, not a per-refresh one. A ref, not state, so
  // a tenant refresh after every create or delete does not re-render the
  // panel just to record that the decision is already made.
  const firstLoadHandledRef = useRef(false)
  // openedForSlug: the last selection whose group we opened. Opening is
  // driven by the selection itself rather than by the click, so a tenant
  // selected before the list catches up (the one just created) still gets
  // its group opened the moment that group appears.
  const openedForSlugRef = useRef(null)

  const refreshTenants = useCallback(async () => {
    try { setTenants((await api.tenants()).tenants || []) } catch (e) { onToast('tenants load failed: ' + (e.message || e)) }
  }, [onToast])
  useEffect(() => { refreshTenants() }, [refreshTenants])

  const refreshMembers = useCallback(async () => {
    if (!slug) return setMembers([])
    try {
      const list = (await api.members(slug)).members || []
      setMembers(list); setCounts((c) => ({ ...c, [slug]: list.length }))
    } catch (e) { onToast('members: ' + (e.message || e)) }
  }, [slug, onToast])
  useEffect(() => { refreshMembers() }, [refreshMembers])

  const act = async (fn, msg) => { try { await fn(); onToast(msg); refreshMembers() } catch (e) { onToast(msg + ' failed: ' + (e.message || e)) } }
  const removeTenant = async (s) => {
    try { await api.deleteTenant(s); onToast(`tenant "${s}" deleted`); if (slug === s) setSlug(''); refreshTenants() } catch (e) { onToast('delete failed: ' + (e.message || e)) }
  }

  const groups = useMemo(() => groupTenants(tenants), [tenants])
  const groupContainingSlug = useCallback((s) => groups.find((group) => group.tenants.some((t) => t.slug === s)), [groups])
  const setGroupOpen = useCallback((groupKey, open) => setOpenGroupKeys((previous) => {
    if (previous.has(groupKey) === open) return previous
    const next = new Set(previous)
    if (open) next.add(groupKey)
    if (!open) next.delete(groupKey)
    return next
  }), [])

  // First load, nothing selected: open `system default` while it is still
  // small enough to scan. Everything else starts collapsed — that is the
  // whole point of grouping. Decided once, the first time tenants are in
  // hand; a later refresh finds the ref set and does nothing.
  useEffect(() => {
    if (firstLoadHandledRef.current || tenants.length === 0) return
    firstLoadHandledRef.current = true
    if (slug) return
    const systemDefaultGroup = groups.find((group) => group.key === SYSTEM_DEFAULT_GROUP_KEY)
    if (!systemDefaultGroup) return
    if (systemDefaultGroup.tenants.length > SYSTEM_DEFAULT_AUTO_OPEN_LIMIT) return
    setGroupOpen(SYSTEM_DEFAULT_GROUP_KEY, true)
  }, [tenants, groups, slug, setGroupOpen])

  // A selected tenant is always reachable: open the group holding it, once
  // per selection. Bailing without marking the ref while the group is not
  // there yet is what covers the just-created tenant — the list refresh is
  // in flight when it is selected, and this fires when it lands. Once per
  // selection, so an operator who then collapses the group keeps it
  // collapsed.
  useEffect(() => {
    if (!slug) { openedForSlugRef.current = null; return }
    if (openedForSlugRef.current === slug) return
    const owningGroup = groupContainingSlug(slug)
    if (!owningGroup) return
    openedForSlugRef.current = slug
    setGroupOpen(owningGroup.key, true)
  }, [slug, groupContainingSlug, setGroupOpen])

  const needle = q.trim().toLowerCase()
  // visibleGroups: the groups with something to show, each carrying the
  // tenants that match. Header counts stay the group's TRUE total, filter
  // or no filter — the count answers "how big is this application's tenant
  // population", which the filter does not change, and a count that
  // flickered per keystroke down the whole rail would be noise. What
  // matched is already legible: the filter forces matching groups open, so
  // the matching rows are right there under the header.
  const visibleGroups = useMemo(() => {
    if (!needle) return groups.map((group) => ({ ...group, matchingTenants: group.tenants }))
    const matchesFilter = (t) => t.slug.includes(needle) || (t.display_name || '').toLowerCase().includes(needle)
    return groups
      .map((group) => ({ ...group, matchingTenants: group.tenants.filter(matchesFilter) }))
      .filter((group) => group.matchingTenants.length > 0)
  }, [groups, needle])
  const tenant = tenants.find((t) => t.slug === slug)
  const pick = setSlug
  // A link picks its tenant once the list has it, and opens its member. Rows
  // are keyed `<slug>/<username>`, so one open member never carries over to
  // another tenant.
  const linkedSlug = tenants.some((t) => t.slug === link.id) ? link.id : ''
  useEffect(() => { if (linkedSlug) setSlug(linkedSlug) }, [linkedSlug])
  const rows = useOpenRows(linkedSlug && link.sub ? `${linkedSlug}/${link.sub}` : '')
  const details = (m) => (
    <MemberInspector tenant={tenant.slug} member={m} onToast={onToast} onChanged={refreshMembers} onRemove={() => setConfirm({ member: m.username })} raised={RAISED_ON_GROUND} />
  )

  return (
    <div className="grid h-full min-h-0 gap-3 max-lg:h-auto max-lg:grid-cols-1 lg:grid-cols-[17rem_minmax(0,1fr)]">
      <Panel title="Tenants" count={tenants.length} action={<TerminalButton size="small" icon={<Plus className="h-3 w-3" />} onClick={() => setCreating(true)} title="create a tenant" />}>
        <div className="flex items-center gap-2 border-b border-midnight-border px-2 py-1.5">
          <Search size={12} className="text-midnight-text-subdued" />
          <input value={q} onChange={(e) => setQ(e.target.value)} placeholder="filter" className="w-full bg-transparent font-mono text-[11px] text-midnight-text-body placeholder:text-midnight-text-hint focus:outline-none" />
        </div>
        {tenants.length === 0 ? <Empty>no tenants yet — create the first</Empty> : visibleGroups.length === 0 ? <Empty>nothing matches</Empty> : visibleGroups.map((group) => (
          <TenantGroup key={group.key} groupName={group.name} tenants={group.matchingTenants} totalCount={group.tenants.length}
            filterText={needle} open={needle ? true : openGroupKeys.has(group.key)}
            onSetOpen={(open) => { if (!needle) setGroupOpen(group.key, open) }}
            selectedSlug={slug} memberCounts={counts} onSelectTenant={pick} />
        ))}
        <p className={`px-3 py-3 ${muted}`}>A tenant is the wall data lives behind. Pick one to manage its members; its admins self-serve from the tenant console.</p>
      </Panel>

      <div className="min-h-0">
        {tenant ? (
          <TenantView tenant={tenant} members={members} rows={rows} linkedMember={linkedSlug === tenant.slug ? link.sub : ''} details={details}
            onSeat={() => setSeating(true)} onRemoveMember={(username) => setConfirm({ member: username })} onDeleteTenant={() => setConfirm({ tenant: tenant.slug })}
            onRename={() => setRenaming(true)} />
        ) : (
          <Panel title="Tenant"><Empty>select a tenant on the left, or create one</Empty></Panel>
        )}
      </div>

      <CreateTenantDialog open={creating} onClose={() => setCreating(false)} onDone={(s) => { refreshTenants(); pick(s) }} onToast={onToast} />
      {tenant && <RenameTenantDialog tenant={tenant} open={renaming} onClose={() => setRenaming(false)} onDone={refreshTenants} onToast={onToast} />}
      {tenant && <SeatDialog tenant={tenant.slug} open={seating} onClose={() => setSeating(false)} onDone={refreshMembers} onToast={onToast} />}
      <TerminalDialogConfirmation isOpen={!!confirm?.tenant} onClose={() => setConfirm(null)} title="delete tenant"
        content={`Delete tenant ${confirm?.tenant}? Its memberships and grants are removed. Namespace data is NOT deleted — remove namespaces first if you mean to.`}
        onCancel={() => setConfirm(null)} onAccept={() => { removeTenant(confirm.tenant); setConfirm(null) }} />
      <TerminalDialogConfirmation isOpen={!!confirm?.member} onClose={() => setConfirm(null)} title="remove member"
        content={`Remove ${confirm?.member} from ${slug}? Their grants here are revoked; the identity itself survives (it may belong to other tenants).`}
        onCancel={() => setConfirm(null)} onAccept={() => { const u = confirm.member; setConfirm(null); act(() => api.removeMember(slug, u), `${u} removed`) }} />
    </div>
  )
}
