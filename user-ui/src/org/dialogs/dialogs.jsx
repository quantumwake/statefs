// dialogs.jsx — the mutations. Every change to the organization opens a
// dialog (the reading surface stays calm); a secret appears ONCE, inside
// its dialog, via the library's TerminalSecretReveal.
import { useEffect, useMemo, useRef, useState } from 'react'
import { TerminalButton, TerminalInput, TerminalSelect, TerminalToggle, TerminalTagField, TerminalDialog, TerminalSecretReveal, ActionCard, TerminalCheckbox, Notice, usePagedList } from '@quantumwake/terminal-ux-components'
import { MessagesSquare, ScrollText, Database, KeyRound, Link2, Lock } from 'lucide-react'
import { api, session } from '../../api'
import { Field, DialogActions, CapsPicker, Link, muted, fmtDay } from '../../ui/bits'
import { RefusalNotice } from './RefusalNotice'
import * as Kinds from '../../lib/allowedKinds'
import { nameFor } from '../../lib/people'
import { endIfMoved, inOneOrg } from '../../lib/oneOrg'
import { groupParams } from '../../lib/groups'
import { Buttons, DialogBody, Facts, Problem, Result, RulesEditor, draftResult } from '../../kinds/RulesEditor'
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
// the search, so they are re-read whenever the search or group changes. The
// search covers the tags too. `owner` (a membership id) narrows all of it.
export const nsGroupPage = (q, params, onCounts, owner = '') => async (limit, offset) => {
  const out = await api.namespaces(q, limit, offset, owner, { ...params, tags: true, counts: offset === 0 })
  if (out.counts) onCounts(out.counts)
  return { items: out.namespaces || [], pageCap: out.page_cap }
}

// useGroupPage: the pages of one search in one group, and the counts of the
// groups for that search. An answer to an older search that comes late does
// not change the counts. `tick` reads the list again.
export function useGroupPage(q, group, { owner = '', tick = 0 } = {}) {
  const [counts, setCounts] = useState(null)
  const key = `${owner}\u0000${q}\u0000${group}\u0000${tick}`
  const live = useRef(key)
  live.current = key
  const fetchPage = useMemo(() => nsGroupPage(q, groupParams(group), (c) => { if (live.current === key) setCounts(c) }, owner), [q, group, owner, key])
  return { page: usePagedList(fetchPage, key, NS_PAGE), counts }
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
//
// An administrator can also limit what can be posted (RFC-0035). The create
// route does not take the limits, so this makes the namespace, then sets
// them, and shares it last: nobody else can post before the limits are
// there. When the limits cannot be set, the dialog stays open and says that
// the place exists without them (Unlimited).
const BLANK = { name: '', description: '', tags: [], records: 'agent', source: '', everyone: 'none' }
const PLACES = { [KIND_CHANNEL]: 'channel', [KIND_LOG]: 'log', [KIND_DATA]: 'data store' }

export function NewNamespaceDialog({ open, onClose, onDone, members, log }) {
  const [purpose, setPurpose] = useState('')
  const [form, setForm] = useState(BLANK)
  const [draft, setDraft] = useState(null) // the limits, while a purpose is chosen
  const [made, setMade] = useState(null) // the namespace that has no limits yet: { namespace, error }
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const set = (k) => (v) => setForm((f) => ({ ...f, [k]: v }))
  const reset = () => { setPurpose(''); setForm(BLANK); setDraft(null); setMade(null); setErr('') }
  const name = form.name.trim()
  const place = PLACES[purpose]
  const rules = draft && Kinds.rulesFrom(draft)
  // Closing without the limits still shows the new namespace in the lists.
  const close = () => {
    if (made) { log(`created ${name} without limits; it is not shared`); onDone(made.namespace) }
    reset(); onClose()
  }
  const pickPurpose = (p) => { setPurpose(p); setDraft(p ? Kinds.draftOf(null, p === KIND_CHANNEL) : null); setErr('') }

  // Each step takes the client of the whole action (`a`, lib/oneOrg.js): a
  // switch of the organization in between stops the rest.
  const finish = async (a, namespace) => {
    log(`created ${KIND_LABELS[purpose].toLowerCase()} ${name}${rules ? ' with limits' : ''}`)
    await grantEveryone(a, namespace, members, form.everyone, log)
    reset(); onClose(); onDone(namespace)
  }

  const limit = async (a, namespace) => {
    try { await a.setAllowedKinds(namespace, rules) } catch (e) { return setMade({ namespace, error: Kinds.limitErrorWords(e, place) }) }
    await finish(a, namespace)
  }

  const run = async (step) => {
    setErr(''); setBusy(true)
    try { await inOneOrg(`Creating ${name}`, step, { nameOf: (x) => (x === made?.namespace ? name : nameFor(members, x)) }) } catch (e) { setErr(String(e.message || e)) } finally { setBusy(false) }
  }

  const create = () => run(async (a) => {
    const out = await a.createNamespace(name, scopeFor(purpose, form))
    await (rules ? limit(a, out.namespace) : finish(a, out.namespace))
  })

  const chosen = PURPOSES.find((p) => p.id === purpose)
  if (made) {
    return (
      <TerminalDialog isOpen={open} onClose={close} title={`The ${place} has no limits yet`} width="34rem">
        <Unlimited name={name} place={place} error={made.error} shared={form.everyone !== 'none'} busy={busy} onClose={close} onRetry={() => run((a) => limit(a, made.namespace))} />
      </TerminalDialog>
    )
  }

  if (!chosen) return <TerminalDialog isOpen={open} onClose={close} title="What is this namespace for?" width="34rem"><PurposePicker onPick={pickPurpose} /></TerminalDialog>

  const tooMany = Kinds.rulesError(rules)
  return (
    <TerminalDialog isOpen={open} onClose={close} title={`New ${chosen.title.toLowerCase()}`} width={draft.on ? '40rem' : '34rem'}>
      <DialogBody footer={(
        <>
          {draft.on && <Result pinned>{draftResult(draft, true)}</Result>}
          <Problem>{err}</Problem>
          <div className="flex items-center justify-between gap-2 pt-3">
            <TerminalButton size="small" variant="ghost" onClick={() => pickPurpose('')}>Back</TerminalButton>
            <div className="flex gap-2">
              <TerminalButton size="small" variant="ghost" onClick={close}>Cancel</TerminalButton>
              <TerminalButton size="small" disabled={busy || !name || !!tooMany} onClick={create}>{busy ? 'Creating…' : 'Create'}</TerminalButton>
            </div>
          </div>
        </>
      )}>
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
        <p className={`m-0 ${muted}`}>{form.everyone === 'none'
          ? 'You own it; admins can read it. Share it with members from its inspector.'
          : 'Grants each current member this access now. People who join the organization later are not covered: share it with them from its inspector.'}</p>
        {session.canSetKinds() && (
          <div className="grid gap-3 border-t border-studio-rule pt-4">
            <RulesEditor draft={draft} onChange={setDraft} place={place} channel={purpose === KIND_CHANNEL} you collapsed={!draft.on} />
            {draft.on && <Facts />}
          </div>
        )}
      </DialogBody>
    </TerminalDialog>
  )
}

// Unlimited: the namespace is there and its limits are not. It says so, and
// offers a new try. It is never a success message.
function Unlimited({ name, place, error, shared, busy, onClose, onRetry }) {
  return (
    <div className="grid gap-3">
      <div role="alert" className="grid gap-1.5 bg-studio-ground p-3 text-[13px] leading-relaxed text-studio-text">
        <b>“{name}” exists, but it has no limits yet.</b>
        <span>Everyone who can write in this {place} can post anything.</span>
        <span className="text-studio-danger">{error}</span>
      </div>
      {shared && <p className={`m-0 ${muted}`}>It is not shared with the other members yet. After the limits are set, it is shared as you chose.</p>}
      <Buttons>
        <TerminalButton size="small" variant="ghost" disabled={busy} onClick={onClose}>Close without limits</TerminalButton>
        <TerminalButton size="small" disabled={busy} onClick={onRetry}>{busy ? 'Trying…' : 'Try again'}</TerminalButton>
      </Buttons>
    </div>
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
async function grantEveryone(a, namespace, members, choice, log) {
  const grants = everyoneGrants(members, session.username(), choice)
  if (grants.length === 0) return
  let failed = 0
  for (const g of grants) {
    try { await a.addGrant(g.username, namespace, g.access) } catch (e) { endIfMoved(e); failed += 1 }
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
//
// An agent or a service is sponsored by the person who seats it, unless they
// turn that off. The directory takes "me" and no other member, and its answer
// tells the rules of the seat: `sponsor`, and `sponsor_signin` when the seat
// also stops while the sponsor does not sign in. Home says that rule from the
// answer only. An older directory does not know the field and seats with no
// sponsor: then the dialog says so.
const NEW_SEAT = { username: '', kind: 'person', password: '', is_admin: false, sponsored: true }
const sponsorWords = (on) => (on
  ? 'The seat ends when you leave this organization. If it also depends on your sign-in, home tells you when it is made.'
  : 'The seat has no sponsor. It stays when you leave, until an administrator removes it.')

// SeatMade: what the person must know about the seat that was just made.
function SeatMade({ open, made, onClose }) {
  return (
    <TerminalDialog isOpen={open} onClose={onClose} title={made.kept ? 'Added, sponsored by you' : 'Added with no sponsor'} width="30rem">
      <div className="grid gap-3">
        <p role="alert" className="m-0 text-[13px] text-studio-text"><code>{made.name}</code>{made.kept
          ? ' is added. It ends when you leave this organization. It stops when you do not sign in for 7 days (the default), and works again when you sign in.'
          : ' is added, but you do not sponsor it: this directory does not know that choice yet. The seat stays when you leave. If you do not want that, remove it on the Members page.'}</p>
        <div className="flex justify-end"><TerminalButton size="small" onClick={onClose}>Close</TerminalButton></div>
      </div>
    </TerminalDialog>
  )
}

export function SeatMemberDialog({ open, onClose, onDone, log }) {
  const [form, setForm] = useState(NEW_SEAT)
  const [err, setErr] = useState('')
  const [made, setMade] = useState(null) // { name, kept }: a seat to say more about, see SeatMade
  // One request at a time: Add is off while a request runs, so a double click
  // sends one request, and no late answer leaves an error for the next open.
  const [sending, setSending] = useState(false)
  const sponsoring = form.kind !== 'person' && form.sponsored
  const close = () => { setErr(''); setMade(null); setForm(NEW_SEAT); onClose() }
  const restricted = session.hasAccount()
  const name = form.username.trim()
  const shown = restricted && name ? `${session.tenant()}.${name}` : name
  const seat = async () => {
    if (!name) return setErr('a name is required')
    setErr('')
    setSending(true)
    try {
      const out = await api.addMember({ username: name, kind: form.kind, password: form.kind === 'person' ? form.password : '', is_admin: form.kind === 'person' && form.is_admin, ...(sponsoring ? { sponsor: 'me' } : {}) })
      const seated = (out && out.username) || shown
      const kept = sponsoring && out?.member?.sponsor === session.username()
      log(`${seated} added${sponsoring ? (kept ? ', sponsored by you' : ' with no sponsor') : ''}`); onDone()
      if (sponsoring && (!kept || out.member.sponsor_signin)) return setMade({ name: seated, kept })
      close()
    } catch (e) {
      setErr(e.code === 'identity_exists' ? `${shown} already exists — pick another name${sponsoring && !restricted ? ', or turn off Sponsored by me to add the one that exists' : ''}.` : String(e.message || e))
    } finally {
      setSending(false)
    }
  }
  if (made) return <SeatMade open={open} made={made} onClose={close} />
  return (
    <TerminalDialog isOpen={open} onClose={close} title="Add a member" width="30rem">
      <div className="grid gap-3">
        <p className={muted}>{restricted
          ? <>A new identity is made for this organization only, named <code>{session.tenant()}.&lt;name&gt;</code>. An account that exists elsewhere is never pulled in — invite a person who already has one.</>
          : <>A new account is created. For one that exists, leave the password empty: a password or a key from another organization does not sign in here. In an organization made from an account, the name becomes <code>&lt;organization&gt;.&lt;name&gt;</code> and is always new.</>}</p>
        <Field title={restricted ? 'Name' : 'Username'}><TerminalInput placeholder="bob" value={form.username} onChange={(e) => setForm({ ...form, username: e.target.value })} /></Field>
        {restricted && name && <p className={muted}>added as <code className="text-studio-text">{shown}</code></p>}
        <Field title="Kind"><TerminalSelect value={form.kind} options={[{ value: 'person', label: 'person — signs in' }, { value: 'service', label: 'service — keys only' }, { value: 'agent', label: 'agent — keys only, acts for someone' }]} onChange={(v) => setForm({ ...form, kind: v })} /></Field>
        {form.kind === 'person' && (
          <>
            <Field title={restricted ? 'Password' : 'Password (new accounts only)'}><TerminalInput type="password" placeholder="••••••" value={form.password} onChange={(e) => setForm({ ...form, password: e.target.value })} /></Field>
            <TerminalToggle size="small" label="Organization admin" checked={form.is_admin} onChange={(v) => setForm({ ...form, is_admin: v })} />
          </>
        )}
        {form.kind !== 'person' && <TerminalToggle size="small" label="Sponsored by me" description={sponsorWords(form.sponsored)} checked={form.sponsored} onChange={(v) => setForm({ ...form, sponsored: v })} />}
        {err && <div className="text-[13px] text-studio-danger" role="alert">{err}</div>}
        <DialogActions onCancel={close} onOk={seat} ok="Add" disabled={sending} />
      </div>
    </TerminalDialog>
  )
}

// CredentialDialog: "Add a sign-in key", the one place to give a member a way to
// sign in: make a key now, or make a one-time link so that another machine makes
// its own key (a machine member only). A person who has a public key registers it
// behind the link, and a person's password is changed here too. Opened from the
// member's row and from the graph.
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

  const titles = { menu: `Add a sign-in key · ${username}`, key: 'Make a key now', pubkey: 'Add a public key', password: `Password · ${username}`, enroll: 'Enrollment token' }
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
            <div className="grid gap-2">
              <ActionCard tone="card" icon={<KeyRound className="h-[18px] w-[18px]" />} title="Make a key now" description={`You copy it one time and put it where ${kind === 'person' ? 'your tools run' : `${username} runs`}.`} action="Make" onClick={() => open('key')} />
              {kind !== 'person' && session.isAdmin() && <ActionCard tone="card" icon={<Link2 className="h-[18px] w-[18px]" />} title="Make a one-time link for another machine" description="That machine makes its own key. The link works once, for 15 minutes." action="Make" onClick={() => { onClose(); target.onEnroll && target.onEnroll() }} />}
              {kind === 'person' && <ActionCard tone="card" icon={<Lock className="h-[18px] w-[18px]" />} title={self ? 'Change password' : 'Reset password'} description="For signing in to this console." action={self ? 'Change' : 'Reset'} onClick={() => open('password')} />}
            </div>
            <p className="m-0 text-[13px]"><Link onClick={() => open('pubkey')}>I already have a public key</Link></p>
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
