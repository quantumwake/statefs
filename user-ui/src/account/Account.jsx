// Account — the person, before and across organizations (RFC-0031).
// Every call here carries the identity provider's id_token, never an
// organization's acting token.
//
// No organization is ever made for anyone automatically (a sign-in can
// be accidental). What a person sees
// (view.js):
//   no organization   two equal cards, nothing else competing:
//                     CREATE an organization, or JOIN an existing one
//   organizations     a card per organization (pressing it opens it),
//                     then the same two cards, then "leave an
//                     organization…"
//   no account, sign-up by invitation (signup "invite")
//                     "Sign-up is by invitation. Paste your invitation
//                     link or code", with the join field on the card: the
//                     one way in, and redeeming it creates the account
//   no account, sign-up closed
//                     says so; nothing to create or join
// Every card is one button (the library's ActionCard): pressing it opens
// the organization, or a dialog that asks for what the action needs —
// a name for create (the quota and the server's refusals said inside),
// the invitation link or code for join. Nothing is typed on the page
// itself (the console's rule: mutations happen in dialogs), except the
// invitation-only card, which is a sign-in step like the sign-in card.
// An invitation link opened directly (/join#<token>) still redeems on its
// own after sign-in (auth/flow.js).
import { useCallback, useEffect, useState } from 'react'
import { PanelGrid, ActionCard, ListRow, ListRows, TerminalButton, TerminalInput, TerminalSelect, TerminalDialog } from '@quantumwake/terminal-ux-components'
import { Plus, Link2, Building2, ArrowRight } from 'lucide-react'
import { api, session } from '../api'
import { personParts } from '../lib/people'
import * as sso from '../sso'
import { candidates, redeemAndEnter, joinError, INVITE_ONLY } from '../auth/flow'
import { parseInvite } from '../lib/invite'
import { accountView, role, leavable, quotaLeft } from './view'
import { Card } from '../auth/SignIn'
import { Field, DialogActions, Section, Tag, Link, muted, errText } from '../ui/bits'

// createError: the words for a refused "create an organization".
function createError(e) {
  switch (e && e.code) {
    case 'tenant_quota_exceeded': return 'You have created as many organizations as your quota allows.'
    case 'slug_taken': return 'That short name is taken — pick another, or leave it empty to have one generated.'
    case 'signup_closed': return joinError(e)
    case 'invalid_request': return 'The name must be 1–128 characters; a short name is lowercase letters, digits and dashes (3–63).'
    default: return errText(e)
  }
}

// quotaWords: the quota, said only on the create path.
export function quotaWords(account) {
  const q = account && account.quota
  if (!q) return ''
  if (!account.can_create) return `You have created ${q.used} of ${q.limit} organizations — the most your quota allows.`
  return `You have created ${q.used} of ${q.limit} organizations — ${quotaLeft(account)} left.`
}

// Alert: a refusal, said inside the dialog that caused it.
const Alert = ({ children }) => (children ? <div className="border border-studio-danger px-3 py-2 text-[13px] text-studio-danger" role="alert">{children}</div> : null)
// Notice: what just happened (left an organization, already a member).
const Notice = ({ children }) => (children ? <div className="border border-studio-line bg-studio-panel px-4 py-3 text-[13px] text-studio-notice" role="status">{children}</div> : null)

function CreateDialog({ open, account, onClose, onCreated }) {
  const [name, setName] = useState('')
  const [slug, setSlug] = useState('')
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)
  const blocked = !!account && !account.can_create
  const close = () => { setErr(''); onClose() }
  const create = async () => {
    if (!name.trim() || blocked || busy) return
    setErr(''); setBusy(true)
    try {
      const out = await api.account.createOrganization(name.trim(), slug.trim())
      setName(''); setSlug(''); onClose(); onCreated(out.tenant)
    } catch (e) { setErr(createError(e)) } finally { setBusy(false) }
  }
  return (
    <TerminalDialog isOpen={open} onClose={close} title="Create an organization" width="min(92vw, 30rem)">
      <div className="grid gap-3 p-1">
        <p className={muted}>You become its admin: invite people, seat services, share namespaces.</p>
        <Field title="Name"><TerminalInput autoFocus placeholder="Acme Research" value={name} disabled={blocked} onChange={(e) => { setName(e.target.value); setErr('') }} onKeyDown={(e) => e.key === 'Enter' && create()} /></Field>
        <Field title="Short name (optional — used in links and the SDK)"><TerminalInput placeholder="generated from the name" value={slug} disabled={blocked} onChange={(e) => { setSlug(e.target.value.toLowerCase()); setErr('') }} onKeyDown={(e) => e.key === 'Enter' && create()} /></Field>
        {quotaWords(account) && <p className={muted}>{quotaWords(account)}</p>}
        <Alert>{err}</Alert>
        <DialogActions onCancel={close} onOk={create} ok={busy ? 'Creating…' : 'Create'} disabled={busy || blocked || !name.trim()} />
      </div>
    </TerminalDialog>
  )
}

// useJoin: the invitation link or code, read by parseInvite, redeemed. A
// refusal is said where it was typed (the server answers an unknown,
// expired, revoked or used-up code with one 404, and so does this);
// success leaves for the organization.
function useJoin(onDone) {
  const [text, setText] = useState('')
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)
  const reset = () => { setText(''); setErr('') }
  const type = (v) => { setText(v); setErr('') }
  const join = async () => {
    if (busy) return
    if (!text.trim()) return setErr('Paste the invitation link or code you were sent first.')
    const code = parseInvite(text)
    if (!code) return setErr('That is not an invitation link or code. Paste the whole link you were sent, or the code after its “#”.')
    setErr(''); setBusy(true)
    const out = await redeemAndEnter(code)
    setBusy(false)
    if (out.error) return setErr(out.error)
    reset(); onDone(out)
  }
  return { text, err, busy, type, join, reset }
}

// JoinField: the invitation link or code input.
const JoinField = ({ j }) => (
  <Field title="Invitation link or code">
    <TerminalInput autoFocus placeholder="https://…/join#pi_…  or  pi_…" value={j.text}
      onChange={(e) => j.type(e.target.value)} onKeyDown={(e) => e.key === 'Enter' && j.join()} />
  </Field>
)

// EmailNote: an email-bound invitation works for that address only.
const EmailNote = ({ who }) => (
  <li>An invitation sent to an email address works only for that address{who ? <> — you are signed in as <span className="font-mono text-studio-muted">{who}</span>.</> : '.'}</li>
)

// JoinDialog: join from the account screen; "already a member" closes
// with a notice.
function JoinDialog({ open, who, onClose, onOutcome }) {
  const j = useJoin((out) => { onClose(); onOutcome(out) })
  const close = () => { j.reset(); onClose() }
  return (
    <TerminalDialog isOpen={open} onClose={close} title="Join an existing organization" width="min(92vw, 30rem)">
      <div className="grid gap-3 p-1">
        <p className={muted}>Paste the invitation link an admin sent you — or just its code, the part after “#”.</p>
        <JoinField j={j} />
        <Alert>{j.err}</Alert>
        <ul className={`grid gap-1 ${muted}`}>
          <EmailNote who={who} />
          <li>No invitation? Ask an admin of the organization to send you one, or create your own organization.</li>
        </ul>
        <DialogActions onCancel={close} onOk={j.join} ok={j.busy ? 'Joining…' : 'Join'} disabled={j.busy || !j.text.trim()} />
      </div>
    </TerminalDialog>
  )
}

// InviteOnly: a person with no account under invitation-only sign-up.
// Redeeming the invitation creates the account and its seat together;
// nothing else here could.
function InviteOnly({ who, onOutcome }) {
  const j = useJoin(onOutcome)
  return (
    <div className="grid gap-3">
      <JoinField j={j} />
      <Alert>{j.err}</Alert>
      <TerminalButton className="w-full" disabled={j.busy || !j.text.trim()} onClick={j.join}>{j.busy ? 'Joining…' : 'Join'}</TerminalButton>
      <ul className={`m-0 grid gap-1 ${muted}`}>
        <EmailNote who={who} />
        <li>No invitation? Ask an admin of the organization you are joining to send you one.</li>
      </ul>
    </div>
  )
}

// LeaveDialog: pick one of the organizations the person holds a seat in,
// and leave it. "The last admin" is refused by the server and said here.
function LeaveDialog({ open, orgs, onClose, onLeft }) {
  const [slug, setSlug] = useState('')
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)
  const chosen = slug || (orgs[0] && orgs[0].slug) || ''
  const close = () => { setSlug(''); setErr(''); onClose() }
  const leave = async () => {
    if (!chosen || busy) return
    setErr(''); setBusy(true)
    try { await api.account.leave(chosen); close(); onLeft(chosen) } catch (e) {
      setErr(e.code === 'last_admin' ? `You are the last admin of ${chosen} — make someone else an admin first.` : errText(e))
    } finally { setBusy(false) }
  }
  return (
    <TerminalDialog isOpen={open} onClose={close} title="Leave an organization" width="min(92vw, 30rem)">
      <div className="grid gap-3 p-1">
        <Field title="Organization">
          <TerminalSelect value={chosen} onChange={(v) => { setSlug(v); setErr('') }}
            options={orgs.map((t) => ({ value: t.slug, label: t.display_name && t.display_name !== t.slug ? `${t.display_name} (${t.slug})` : t.slug }))} />
        </Field>
        <p className={muted}>Your seat there is retired; an admin can seat or invite you again.</p>
        <Alert>{err}</Alert>
        <DialogActions onCancel={close} onOk={leave} ok={busy ? 'Leaving…' : 'Leave'} disabled={busy || !chosen} />
      </div>
    </TerminalDialog>
  )
}

// ROLE_TAG: how the card names the person's hold on the organization.
const ROLE_TAG = {
  admin: <Tag tone="info">Admin</Tag>,
  member: <Tag>Member</Tag>,
  mapped: <Tag>Mapped</Tag>,
}

// Choices: the two cards every account screen offers — create, and join.
function Choices({ onCreate, onJoin }) {
  return (
    <PanelGrid padding={0}>
      <ActionCard tone="card" span={6} icon={<Plus className="h-[18px] w-[18px]" />} title="Create an organization"
        description="Start your own. You become its admin: invite people, seat services, share namespaces."
        action="Create" onClick={onCreate} />
      <ActionCard tone="card" span={6} icon={<Link2 className="h-[18px] w-[18px]" />} title="Join an existing organization"
        description="Someone invited you? Paste the invitation link or the code they sent."
        action="Join" onClick={onJoin} />
    </PanelGrid>
  )
}

// Organizations: a row per organization (the library's ListRow, App v2's
// list of things to open); pressing it opens it.
function Organizations({ orgs, busy, onEnter }) {
  return (
    <ListRows label="Your organizations">
      {orgs.map((t) => (
        <ListRow key={t.slug} leading={<Building2 className="h-5 w-5" />} title={t.display_name || t.slug}
          subtitle={<span className="font-mono">{t.slug}</span>}
          meta={<span className="flex items-center gap-4">{ROLE_TAG[role(t)]}<span className="flex items-center gap-1 text-studio-link">{busy === t.slug ? 'Opening…' : 'Open'}<ArrowRight className="h-4 w-4" aria-hidden /></span></span>}
          disabled={!!busy} ariaLabel={`Open ${t.display_name || t.slug}`} onClick={() => onEnter(t.slug)} />
      ))}
    </ListRows>
  )
}

export default function Account({ config, notice: initialNotice, error: initialError, onOutcome, onSignOut }) {
  const [account, setAccount] = useState(null)
  const [err, setErr] = useState(initialError || '')
  const [notice, setNotice] = useState(initialNotice || '')
  const [dialog, setDialog] = useState(null) // 'create' | 'join' | 'leave'
  const [busy, setBusy] = useState('')

  const load = useCallback(() => {
    if (!session.hasAccount()) return
    api.account.get().then(setAccount).catch((e) => setErr(e.code === 'invalid_credentials' ? joinError(e) : errText(e)))
  }, [])
  useEffect(load, [load])

  const enter = async (slug) => {
    setErr(''); setBusy(slug)
    // re-read the account first, so a just-created organization has its name
    try { await api.account.get().catch(() => null); await api.enter(slug); onOutcome({ to: 'org', tenant: slug }) } catch (e) { setErr(errText(e)) } finally { setBusy('') }
  }
  const outcome = (out) => {
    if (out.to === 'org') return onOutcome(out)
    setErr(out.error || ''); setNotice(out.notice || ''); load()
  }
  const left = (slug) => { setErr(''); setNotice(`You left ${slug}.`); load() }

  const view = accountView({ hasAccount: session.hasAccount(), account })
  const signOut = <button type="button" onClick={onSignOut} className="whitespace-nowrap underline underline-offset-2 hover:text-studio-text">Sign out</button>

  // Signed in with a password or a key: there is no account to show.
  if (view === 'signin') {
    return (
      <Card product={config.product} footer={signOut} title="Your account" subtitle="Organizations, creating one and joining with an invitation belong to your account at the identity provider.">
        {config.oidc
          ? <TerminalButton className="w-full" onClick={() => sso.start(config.oidc)}>{config.oidc.label || 'Sign in with SSO'}</TerminalButton>
          : <p className={`m-0 ${muted}`}>This installation has no identity provider configured.</p>}
      </Card>
    )
  }

  // who: the person by the console's naming rule (lib/people.js) — the
  // full name, then the email; the generated acct-… handle only when
  // there is nothing else.
  const parts = personParts(account)
  const who = parts.email || parts.name
  const orgs = candidates(account)
  const canLeave = leavable(orgs)
  const heading = {
    loading: ['Your organizations', 'Loading your account…'],
    invite: ['Join with an invitation', INVITE_ONLY + '.'],
    closed: ['Sign-up is closed', 'This installation takes no new accounts. Ask an admin of your organization for a seat.'],
    choose: ['Where do you work?', 'Create an organization, or join one you were invited to.'],
    list: ['Your organizations', 'Open one, create another, or join with an invitation.'],
  }[view] || ['', '']
  return (
    <Card wide widest={view !== 'loading' && view !== 'invite' && view !== 'closed'} product={config.product} footer={signOut} who={who} title={heading[0]} subtitle={heading[1]}>
      <Notice>{notice}</Notice>
      <Alert>{err}</Alert>

      {view === 'invite' && <InviteOnly who={(account && account.email) || who} onOutcome={outcome} />}

      {view === 'choose' && <Choices onCreate={() => setDialog('create')} onJoin={() => setDialog('join')} />}

      {view === 'list' && (
        <>
          <Organizations orgs={orgs} busy={busy} onEnter={enter} />
          <Section title="Another organization">
            <Choices onCreate={() => setDialog('create')} onJoin={() => setDialog('join')} />
          </Section>
          {canLeave.length > 0 && <p className={`m-0 ${muted}`}><Link onClick={() => setDialog('leave')}>Leave an organization…</Link></p>}
        </>
      )}

      <CreateDialog open={dialog === 'create'} account={account} onClose={() => setDialog(null)} onCreated={(t) => enter(t.slug)} />
      <JoinDialog open={dialog === 'join'} who={(account && account.email) || who} onClose={() => setDialog(null)} onOutcome={outcome} />
      <LeaveDialog open={dialog === 'leave'} orgs={canLeave} onClose={() => setDialog(null)} onLeft={left} />
    </Card>
  )
}
