// dialogs.jsx — the mutations. Every change to the organization opens a
// dialog (the reading surface stays calm); a secret appears ONCE, inside
// its dialog, via the library's TerminalSecretReveal.
import { useEffect, useMemo, useState } from 'react'
import { TerminalButton, TerminalInput, TerminalSelect, TerminalToggle, TerminalTagField, TerminalDialog, TerminalSecretReveal, TerminalPagedList, usePagedList, ActionCard, TerminalCheckbox, Notice } from '@quantumwake/terminal-ux-components'
import { MessagesSquare, ScrollText, Database, KeyRound, FileKey, Lock, Fingerprint } from 'lucide-react'
import { api, session } from '../../api'
import { Field, DialogActions, CapsPicker, NamespaceRow, muted, nsLabel, fmtDay } from '../../ui/bits'
import { memberOption, resolveMember, nameFor } from '../../lib/people'
import { RefusalNotice } from './RefusalNotice'
import { expiryWords, providerSession } from '../../lib/credentials'
import { PURPOSES, KIND_LABELS, KIND_CHANNEL, KIND_LOG, KIND_DATA, RECORDS, ACCESS_CHOICES, scopeFor, everyoneGrants, convertNeedsInsist, convertConfirmed, convertScope, countRows } from '../../lib/kinds'

export const NS_PAGE = 25 // namespaces per page — the tenant may hold millions; nobody scrolls them

// nsPage adapts the server's namespace search to usePagedList; `owner`
// (a membership id) narrows it to what that seat created.
export const nsPage = (q, owner = '') => async (limit, offset) => {
  const out = await api.namespaces(q, limit, offset, owner)
  return { items: out.namespaces || [], pageCap: out.page_cap }
}

// nsGroupPage is nsPage for one group of the Namespaces list
// (lib/groups.js): the group's filter on every page, and on the FIRST
// page the counts of every group, handed to onCounts — the numbers follow
// the search, so they are re-read whenever the search or group changes.
export const nsGroupPage = (q, params, onCounts) => async (limit, offset) => {
  const out = await api.namespaces(q, limit, offset, '', { ...params, counts: offset === 0 })
  if (out.counts) onCounts(out.counts)
  return { items: out.namespaces || [], pageCap: out.page_cap }
}

// ── dialogs: the mutations the graph's gestures open ────────────────────

// NewNamespaceDialog asks what the namespace is for first (three
// ActionCards: a conversation channel — the default — an activity log, or
// data), then that purpose's few fields, then who else may use it. The
// scope labels come from lib/kinds.js; a channel's are parley's own, and
// its display name is the channel name, so `parley list` shows it.
//
// "Everyone in the organization" grants each CURRENT member the chosen
// access after the namespace is made (one grant per member); people who
// join later are not covered, and the dialog says so.
const BLANK = { name: '', description: '', tags: [], records: 'agent', source: '', everyone: 'none' }

export function NewNamespaceDialog({ open, onClose, onDone, members, log }) {
  const [purpose, setPurpose] = useState('')
  const [form, setForm] = useState(BLANK)
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const set = (k) => (v) => setForm((f) => ({ ...f, [k]: v }))
  const reset = () => { setPurpose(''); setForm(BLANK); setErr('') }
  const close = () => { reset(); onClose() }
  const name = form.name.trim()

  const create = async () => {
    if (!name) return setErr('a name is required')
    setErr(''); setBusy(true)
    try {
      const out = await api.createNamespace(name, scopeFor(purpose, form))
      log(`created ${KIND_LABELS[purpose].toLowerCase()} ${name}`)
      await grantEveryone(out.namespace, members, form.everyone, log)
      reset(); onClose(); onDone(out.namespace)
    } catch (e) {
      setErr(String(e.message || e))
    } finally { setBusy(false) }
  }

  const chosen = PURPOSES.find((p) => p.id === purpose)
  return (
    <TerminalDialog isOpen={open} onClose={close} title={chosen ? `New ${chosen.title.toLowerCase()}` : 'What is this namespace for?'} width="34rem">
      {!chosen ? <PurposePicker onPick={setPurpose} /> : (
        <div className="grid gap-3">
          <Field title={purpose === KIND_CHANNEL ? 'Channel name (unique in this organization)' : 'Name (unique in this organization)'}>
            <TerminalInput placeholder={PLACEHOLDERS[purpose].name} value={form.name} onChange={(e) => set('name')(e.target.value)} />
          </Field>
          {purpose === KIND_LOG ? (
            <>
              <Field title="What it records"><TerminalSelect value={form.records} options={RECORDS} onChange={set('records')} /></Field>
              <Field title="Source (which agent or service)"><TerminalInput placeholder="build-bot" value={form.source} onChange={(e) => set('source')(e.target.value)} /></Field>
            </>
          ) : (
            <Field title="Description"><TerminalInput placeholder={PLACEHOLDERS[purpose].description} value={form.description} onChange={(e) => set('description')(e.target.value)} /></Field>
          )}
          <Field title="Tags"><TerminalTagField selectedTags={form.tags} onTagsChange={set('tags')} allowCustomTags placeholder="add tag" /></Field>
          <Field title="Everyone in the organization">
            <TerminalSelect value={form.everyone} options={ACCESS_CHOICES} onChange={set('everyone')} />
          </Field>
          <p className={muted}>{form.everyone === 'none'
            ? 'You own it; admins can read it. Share it with members from its inspector.'
            : 'Grants each current member this access now. People who join the organization later are not covered: share it with them from its inspector.'}</p>
          {err && <div className="text-[13px] text-studio-danger" role="alert">{err}</div>}
          <div className="flex items-center justify-between gap-2 pt-2">
            <TerminalButton size="small" variant="ghost" onClick={() => setPurpose('')}>Back</TerminalButton>
            <div className="flex gap-2">
              <TerminalButton size="small" variant="ghost" onClick={close}>Cancel</TerminalButton>
              <TerminalButton size="small" disabled={busy || !name} onClick={create}>{busy ? 'Creating…' : 'Create'}</TerminalButton>
            </div>
          </div>
        </div>
      )}
    </TerminalDialog>
  )
}

const PLACEHOLDERS = {
  [KIND_CHANNEL]: { name: 'design-review', description: 'Where we review the v2 screens' },
  [KIND_LOG]: { name: 'build-bot activity' },
  [KIND_DATA]: { name: 'Trades 2026', description: 'Equity trades, one row per fill' },
}
const PURPOSE_ICONS = { [KIND_CHANNEL]: MessagesSquare, [KIND_LOG]: ScrollText, [KIND_DATA]: Database }

// PurposePicker: the three purposes as the library's ActionCards, the
// channel first.
function PurposePicker({ onPick }) {
  return (
    <div className="grid gap-2">
      {PURPOSES.map((p) => {
        const Icon = PURPOSE_ICONS[p.id]
        return <ActionCard key={p.id} tone="card" icon={<Icon className="h-[18px] w-[18px]" />} title={p.title} description={p.text} action="Choose" meta={p.id === KIND_CHANNEL ? 'Default' : undefined} onClick={() => onPick(p.id)} />
      })}
    </div>
  )
}

// grantEveryone grants every current member (but the caller, who owns it)
// the chosen access, one grant each; a refusal is logged and the rest go on.
async function grantEveryone(namespace, members, choice, log) {
  const grants = everyoneGrants(members, session.username(), choice)
  if (grants.length === 0) return
  let failed = 0
  for (const g of grants) {
    try { await api.addGrant(g.username, namespace, g.access) } catch { failed += 1 }
  }
  log(`shared with ${grants.length - failed} of ${grants.length} members (${grants[0].access})`)
}

// ConvertDialog turns a data namespace into a parley channel by merging
// parley's labels into its scope (PATCH), plus where it came from, when,
// and how many rows it held. Its rows are counted first on the query
// service (SELECT count(*) FROM rows). An empty namespace converts with a
// plain confirm; one with rows — or whose rows could not be counted —
// needs an explicit confirmation: they read what happens to the
// rows, tick "I understand", and type the namespace's name.
export function ConvertDialog({ ns, onClose, onDone, log }) {
  const [rows, setRows] = useState(undefined) // undefined: counting; null: unknown
  const [understood, setUnderstood] = useState(false)
  const [typed, setTyped] = useState('')
  const [err, setErr] = useState('')
  useEffect(() => {
    setRows(undefined); setUnderstood(false); setTyped(''); setErr('')
    if (!ns) return
    let alive = true
    countNamespaceRows(ns.namespace).then((n) => alive && setRows(n))
    return () => { alive = false }
  }, [ns])
  if (!ns) return null

  const name = ns.display_name
  const counting = rows === undefined
  const insist = !counting && convertNeedsInsist(rows)
  const ok = !counting && convertConfirmed({ rows, understood, typed, name })
  const convert = async () => {
    try {
      await api.enrichNamespace(ns.namespace, convertScope(ns, rows))
      log(`${name} is now a channel`); onClose(); onDone()
    } catch (e) { setErr(String(e.message || e)) }
  }
  return (
    <TerminalDialog isOpen onClose={onClose} title="Make it a channel" width="32rem">
      <div className="grid gap-3">
        <p className={muted}><b className="text-studio-text">{name}</b> gets parley's channel labels, so <code>parley list</code> shows it and <code>parley join {name}</code> follows it. Its description and tags stay.</p>
        {counting && <p className={muted}>Counting its rows…</p>}
        {!counting && !insist && <p className={muted}>It is empty: nothing in it will mix with the channel's messages.</p>}
        {insist && (
          <div className="grid gap-2 border border-midnight-warning bg-studio-panel p-3 text-[13px] text-studio-text" role="alert">
            <b>{rows === null ? 'Its rows could not be counted; it may hold data.' : `It holds ${rows.toLocaleString()} row${rows === 1 ? '' : 's'}.`}</b>
            <span>Existing rows stay and will appear mixed with parley messages. Parley may show or skip rows it does not understand. This cannot be split apart later.</span>
            <TerminalCheckbox label="I understand, convert anyway" checked={understood} onChange={(e) => setUnderstood(!!e.target.checked)} />
            <Field title={`Type ${name} to confirm`}><TerminalInput value={typed} placeholder={name} onChange={(e) => setTyped(e.target.value)} /></Field>
          </div>
        )}
        {err && <div className="text-[13px] text-studio-danger" role="alert">{err}</div>}
        <DialogActions onCancel={onClose} onOk={convert} ok={insist ? 'Convert anyway' : 'Convert'} disabled={!ok} />
      </div>
    </TerminalDialog>
  )
}

// countNamespaceRows asks the organization's query service how many rows
// a namespace holds; null when it cannot say.
async function countNamespaceRows(namespace) {
  try {
    const ep = await api.queryEndpoint()
    if (!ep || !ep.url) return null
    return countRows(await api.query(ep.url, namespace, 'SELECT count(*) AS n FROM rows'))
  } catch {
    return null
  }
}

// SeatMemberDialog: add a seat by hand. Where the directory restricts
// seating (an organization made from an account, or a session the
// identity provider vouched for — every SSO session here), the name
// becomes the organization's own, <org>.<name>, and a NEW identity is
// always made: an account that exists elsewhere is never pulled in (a
// person who already has one is invited instead). Elsewhere an existing
// account joins as before.
export function SeatMemberDialog({ open, onClose, onDone, log }) {
  const [form, setForm] = useState({ username: '', kind: 'person', password: '', is_admin: false })
  const [err, setErr] = useState('')
  const restricted = session.hasAccount()
  const name = form.username.trim()
  const shown = restricted && name ? `${session.tenant()}.${name}` : name
  const seat = async () => {
    if (!name) return setErr('a name is required')
    setErr('')
    try {
      const out = await api.addMember({ username: name, kind: form.kind, password: form.kind === 'person' ? form.password : '', is_admin: form.kind === 'person' && form.is_admin })
      log(`${(out && out.username) || shown} seated`); setForm({ username: '', kind: 'person', password: '', is_admin: false }); onClose(); onDone()
    } catch (e) {
      setErr(e.code === 'identity_exists' ? `${shown} already exists — pick another name.` : String(e.message || e))
    }
  }
  return (
    <TerminalDialog isOpen={open} onClose={onClose} title="Seat a member" width="30rem">
      <div className="grid gap-3">
        <p className={muted}>{restricted
          ? <>A new identity is made for this organization only, named <code>{session.tenant()}.&lt;name&gt;</code>. An account that exists elsewhere is never pulled in — invite a person who already has one.</>
          : <>An existing account joins this organization (its password is untouched); a new one is created. In an organization made from an account, the name becomes <code>&lt;organization&gt;.&lt;name&gt;</code> and is always new.</>}</p>
        <Field title={restricted ? 'Name' : 'Username'}><TerminalInput placeholder="bob" value={form.username} onChange={(e) => setForm({ ...form, username: e.target.value })} /></Field>
        {restricted && name && <p className={muted}>seated as <code className="text-studio-text">{shown}</code></p>}
        <Field title="Kind"><TerminalSelect value={form.kind} options={[{ value: 'person', label: 'person — signs in' }, { value: 'service', label: 'service — keys only' }, { value: 'agent', label: 'agent — keys only, acts for someone' }]} onChange={(v) => setForm({ ...form, kind: v })} /></Field>
        {form.kind === 'person' && (
          <>
            <Field title={restricted ? 'Password' : 'Password (new accounts only)'}><TerminalInput type="password" placeholder="••••••" value={form.password} onChange={(e) => setForm({ ...form, password: e.target.value })} /></Field>
            <TerminalToggle size="small" label="Organization admin" checked={form.is_admin} onChange={(v) => setForm({ ...form, is_admin: v })} />
          </>
        )}
        {err && <div className="text-[13px] text-studio-danger" role="alert">{err}</div>}
        <DialogActions onCancel={onClose} onOk={seat} ok="Seat" />
      </div>
    </TerminalDialog>
  )
}

// NamespacePicker: the searchable, paged namespace list inside a dialog.
export function NamespacePicker({ onPick }) {
  const [q, setQ] = useState('')
  const page = usePagedList(useMemo(() => nsPage(q), [q]), q, NS_PAGE)
  return (
    <div className="h-72 border border-midnight-border">
      <TerminalPagedList page={page} rowKey={(n) => n.namespace} search={{ value: q, onChange: setQ, placeholder: 'search namespaces by name or id' }}
        empty={(searching) => (searching ? 'no namespaces match' : 'no namespaces yet')}
        renderRow={(n) => <NamespaceRow n={n} onClick={() => onPick(n)} />} />
    </div>
  )
}

// GrantDialog completes a drag of a member onto a namespace — or, opened
// from a namespace, asks which member. Owners share what they own; admins
// share anything. With a member list (every member sees their own
// organization's) the member is chosen from a
// select labelled by name and email, or typed as a username or an email
// that names a listed member (resolved here to the username the grant
// takes). Only with no list at all is it a bare username box.
export function GrantDialog({ target, members, onClose, onDone, log }) {
  const [access, setAccess] = useState('read')
  const [pick, setPick] = useState(null) // { namespace, display_name }
  const [who, setWho] = useState('') // the chosen username
  const [typed, setTyped] = useState('') // a username or email, typed
  useEffect(() => { setPick(target?.namespace ? { namespace: target.namespace, display_name: target.label } : null); setWho(target?.username || ''); setTyped('') }, [target])
  const others = (members || []).filter((m) => m.username !== session.username())
  const listed = others.length > 0
  const resolved = typed.trim() ? resolveMember(others, typed) : ''
  const username = typed.trim() ? (listed ? resolved : typed.trim()) : who
  const shown = username ? nameFor(members, username) : ''

  const grant = async () => {
    try { await api.addGrant(username, pick.namespace, access); log(`${shown} granted ${access} on ${nsLabel(pick)}`); onClose(); onDone() } catch (e) { log('grant failed: ' + (e.message || e)) }
  }
  return (
    <TerminalDialog isOpen={!!target} onClose={onClose} title="Grant access" width="30rem">
      {target && (
        <div className="grid gap-3">
          <p className={muted}><b className="text-studio-text">{shown || 'a member'}</b> → {pick ? <b className="text-studio-text">{nsLabel(pick)}</b> : 'pick a namespace'}. A namespace belongs to whoever created it; admins need no grant.</p>
          {!target.username && (listed ? (
            <>
              <Field title="Member">
                <TerminalSelect value={typed.trim() ? '' : who} options={[{ value: '', label: 'choose a member…' }, ...others.map(memberOption)]} onChange={(v) => { setWho(v); setTyped('') }} />
              </Field>
              <Field title="Or type a username or email">
                <TerminalInput placeholder="name@example.com" value={typed} onChange={(e) => setTyped(e.target.value)} />
              </Field>
              {typed.trim() && !resolved && <p className="text-[13px] text-studio-danger" role="alert">No member of this organization has that username or email.</p>}
            </>
          ) : (
            <>
              <Field title="Member (a statefs username seated in this organization)">
                <TerminalInput placeholder="acct-name-1a2b3c4d5e6f or org.name" value={typed} onChange={(e) => setTyped(e.target.value)} />
              </Field>
              <p className={muted}>The statefs username, as the members page shows it (acct-… for a person who signs in with the identity provider) — not the name used at the provider.</p>
            </>
          ))}
          {!pick ? <NamespacePicker onPick={setPick} /> : (
            <>
              {!target.namespace && <button onClick={() => setPick(null)} className="justify-self-start text-[13px] text-studio-link">change namespace</button>}
              <Field title="Access"><TerminalSelect value={access} options={[{ value: 'read', label: 'read — scan and query' }, { value: 'write', label: 'write — append too' }]} onChange={setAccess} /></Field>
              <DialogActions onCancel={onClose} onOk={grant} ok="Grant" disabled={!username} />
            </>
          )}
        </div>
      )}
    </TerminalDialog>
  )
}

// CredentialDialog: one member's credential actions — issue an api key,
// register a public key, set a password, mint an enrollment token. Opened
// from the member node's `+` (a menu) or the inspector's buttons (direct).
// Secrets appear ONCE, inside the dialog, via TerminalSecretReveal. A
// refusal stays in the dialog with its reason and the supported path
// (RefusalNotice), never a bare status in the log.
export function CredentialDialog({ target, onClose, onDone, log }) {
  const [keyForm, setKeyForm] = useState({ label: '', days: '', caps: ['read', 'write', 'own'] })
  const [pubForm, setPubForm] = useState({ public_key: '', label: '', caps: ['read', 'write', 'own'] })
  const [pw, setPw] = useState('')
  const [secret, setSecret] = useState(null)
  const [which, setWhich] = useState('menu')
  const [refused, setRefused] = useState(null)
  const [registered, setRegistered] = useState(null) // the public key just registered (its record)
  useEffect(() => { setWhich(target?.which || 'menu'); setSecret(null); setPw(''); setRefused(null); setRegistered(null) }, [target])
  if (!target) return null

  const { username, kind } = target
  const self = username === session.username()
  const who = self ? {} : { username }
  const finish = () => { setSecret(null); setRegistered(null); onClose(); onDone() }
  // Keys from a sign-in through the identity provider always expire
  // (RFC-0034); an empty expiry asks for the longest the directory allows.
  const sponsored = providerSession(session.claims())
  const expiryNote = (rec) => (rec && rec.expires_at ? `Expires on ${fmtDay(rec.expires_at)} (${expiryWords(rec.expires_at)}).` : 'Never expires.')
  const open = (view) => { setRefused(null); setWhich(view) }
  const act = async (fn, msg) => {
    setRefused(null)
    try { await fn(); log(msg); onDone() } catch (e) { setRefused(e); log(msg + ' failed: ' + (e.message || e)) }
  }
  const refusal = <RefusalNotice error={refused} self={self} kind={kind} />

  const issueKey = () => act(async () => {
    const out = await api.addAuthenticator({ ...who, kind: 'api_key', label: keyForm.label || 'key', caps: keyForm.caps, expires_days: Number(keyForm.days) || 0 })
    setSecret({ value: out.key, label: 'api key — copy now, shown only once', note: <>Use it as <code>Client(api_key=…)</code>. The SDK exchanges it for short-lived tokens; the key never rides ordinary requests. {expiryNote(out.authenticator)}{out.authenticator?.sponsor_id ? ' It works only while you keep signing in.' : ''}</> })
    setKeyForm({ label: '', days: '', caps: ['read', 'write', 'own'] })
  }, `api key issued for ${username}`)

  const registerKey = () => act(async () => {
    const out = await api.addAuthenticator({ ...who, kind: 'public_key', public_key: pubForm.public_key.trim(), label: pubForm.label || 'key', caps: pubForm.caps })
    setPubForm({ public_key: '', label: '', caps: ['read', 'write', 'own'] }); setRegistered(out.authenticator || {})
  }, `public key registered for ${username}`)

  const savePassword = () => act(async () => { await api.resetPassword(username, pw); onClose() }, 'password updated')

  const titles = { menu: `Credentials · ${username}`, key: 'Issue an API key', pubkey: 'Register a public key', password: `Password · ${username}`, enroll: 'Enrollment token' }
  return (
    <TerminalDialog isOpen onClose={secret || registered ? finish : onClose} title={titles[which]} width="30rem">
      <div className="grid gap-3">
        {secret ? (
          <TerminalSecretReveal value={secret.value} label={secret.label} note={secret.note} onDone={finish} />
        ) : registered ? (
          <>
            <Notice lead="Registered.">{expiryNote(registered)}{registered.sponsor_id ? ' It works only while you keep signing in.' : ''}</Notice>
            <div className="flex justify-end"><TerminalButton onClick={finish}>Done</TerminalButton></div>
          </>
        ) : which === 'menu' ? (
          <>
            <p className={muted}>How <b className="text-studio-text">{username}</b> proves itself. Keys carry capabilities that only narrow what the seat allows.</p>
            <div className="grid gap-2">
              <ActionCard tone="card" icon={<KeyRound className="h-[18px] w-[18px]" />} title="Issue an API key" description="For notebooks and pipelines. Shown once." action="Issue" onClick={() => open('key')} />
              <ActionCard tone="card" icon={<FileKey className="h-[18px] w-[18px]" />} title="Register a public key" description={<>From <code>statefs keygen</code>. The private key stays on its machine.</>} action="Register" onClick={() => open('pubkey')} />
              {kind === 'person' && <ActionCard tone="card" icon={<Lock className="h-[18px] w-[18px]" />} title={self ? 'Change password' : 'Reset password'} description="For signing in to this console." action={self ? 'Change' : 'Reset'} onClick={() => open('password')} />}
              {kind !== 'person' && session.isAdmin() && <ActionCard tone="card" icon={<Fingerprint className="h-[18px] w-[18px]" />} title="Make an enrollment URL" description="The host generates its own key pair and registers the public half." action="Open" onClick={() => { onClose(); target.onEnroll && target.onEnroll() }} />}
            </div>
          </>
        ) : which === 'key' ? (
          <>
            <p className={muted}>Shown once; the SDK trades it for short-lived tokens.</p>
            <div className="grid grid-cols-[minmax(0,1fr)_8rem] gap-3 max-sm:grid-cols-1">
              <Field title="Label"><TerminalInput placeholder="notebooks" value={keyForm.label} onChange={(e) => setKeyForm({ ...keyForm, label: e.target.value })} /></Field>
              <Field title="Expires (days)"><TerminalInput placeholder={sponsored ? 'longest' : 'never'} value={keyForm.days} onChange={(e) => setKeyForm({ ...keyForm, days: e.target.value })} /></Field>
            </div>
            {sponsored && <p className={`m-0 ${muted}`}>You signed in through your identity provider, so this key always expires (90 days at most by default) and works only while you keep signing in. Leave the expiry empty for the longest allowed.</p>}
            <CapsPicker caps={keyForm.caps} onChange={(caps) => setKeyForm({ ...keyForm, caps })} />
            {refusal}
            <DialogActions onCancel={onClose} onOk={issueKey} ok="Issue" />
          </>
        ) : which === 'pubkey' ? (
          <>
            <div className="grid gap-1.5">
              <p className={`m-0 ${muted}`}>On the machine that will connect, run:</p>
              <code className="block break-all border border-midnight-border bg-studio-panel px-3 py-2 font-mono text-xs text-studio-text">statefs keygen --username {username}</code>
              <p className={`m-0 ${muted}`}>Paste the printed public key here. The private key never leaves that machine.</p>
            </div>
            <Field title="Public key (base64)"><TerminalInput placeholder="paste the printed public key" value={pubForm.public_key} onChange={(e) => setPubForm({ ...pubForm, public_key: e.target.value })} /></Field>
            <Field title="Label"><TerminalInput placeholder="laptop" value={pubForm.label} onChange={(e) => setPubForm({ ...pubForm, label: e.target.value })} /></Field>
            {sponsored && <p className={`m-0 ${muted}`}>You signed in through your identity provider, so this key expires (365 days at most by default) and works only while you keep signing in.</p>}
            <CapsPicker caps={pubForm.caps} onChange={(caps) => setPubForm({ ...pubForm, caps })} />
            {refusal}
            <DialogActions onCancel={onClose} onOk={registerKey} ok="Register" />
          </>
        ) : (
          <>
            <Field title="New password"><TerminalInput type="password" placeholder="new password" value={pw} onChange={(e) => setPw(e.target.value)} onKeyDown={(e) => e.key === 'Enter' && savePassword()} /></Field>
            {refusal}
            <DialogActions onCancel={onClose} onOk={savePassword} ok="Save" />
          </>
        )}
      </div>
    </TerminalDialog>
  )
}
