// GrantDialog.jsx: what one account can do in one place (RFC-0035 §4.7,
// screen 2). It completes a drag of a member onto a namespace, or, opened
// from a namespace, asks which member; it also changes the access that an
// account has. Owners share what they own; administrators share anything.
//
// With a member list (every member sees their own organization's) the member
// is chosen from a select labelled by name and email, or typed as a username
// or an email that names a listed member (resolved here to the username that
// the directory takes). Only with no list at all is it a bare username box.
//
// The more types of posts (`kinds`) are for administrators only. The owner
// of a namespace sees them and never sends them: the directory refuses the
// full request of an owner that has the field. An administrator sends them
// only when they changed, so a save of the access alone keeps them. A read
// grant has no kinds: the directory clears them, so the dialog says it.
import { useEffect, useRef, useState } from 'react'
import { TerminalButton, TerminalCheckbox, TerminalDialog, TerminalInput, TerminalSelect, Notice } from '@quantumwake/terminal-ux-components'
import { api, session } from '../../api'
import { Field, muted, nsLabel } from '../../ui/bits'
import { memberOption, resolveMember, nameFor } from '../../lib/people'
import * as Kinds from '../../lib/allowedKinds'
import { Buttons, DialogBody, Problem, Result, TypeName } from '../../kinds/RulesEditor'
import { AccountPicture, exampleRows } from '../../kinds/pictures'
import { LimitsButton, LimitsDialog } from '../inspect/allowedKinds'
import { NamespacePicker } from './dialogs'

const ACCESS = [{ value: 'read', label: 'Read' }, { value: 'write', label: 'Read and write' }]
const UNREAD = { state: 'none', rules: null, stored: [], place: 'channel' }

// useAccount reads, for one account in one place, the limits and what the
// account has now, again each time the dialog asks for another pair, or when
// `tick` changes (the limits are new). onRead gets `again` for the second
// case: the choices that the person made on the screen stay.
function useAccount(username, namespace, tick, onRead) {
  const [found, setFound] = useState(UNREAD)
  const last = useRef(tick)
  useEffect(() => {
    const again = last.current !== tick
    last.current = tick
    setFound(UNREAD)
    if (!username || !namespace) return undefined
    let alive = true
    setFound({ ...UNREAD, state: 'reading' })
    Promise.all([api.namespaceMeta(namespace), api.grants(namespace, username)]).then(([meta, out]) => {
      if (!alive) return
      const had = (out.grants || []).find((g) => g.username === username && g.namespace === namespace)
      const stored = (had && had.kinds) || []
      setFound({ state: 'read', meta, rules: Kinds.rulesOf(meta), place: Kinds.placeWord(meta.scope), had, stored })
      onRead(had, stored, again)
    }, (e) => alive && setFound({ ...UNREAD, state: 'failed', error: String(e.message || e) }))
    return () => { alive = false }
  }, [username, namespace, tick]) // eslint-disable-line react-hooks/exhaustive-deps
  return found
}

// MoreTypes: the types that an administrator can allow for this account.
// `idle` types are stored for the account and have no effect here now.
function MoreTypes({ rules, kinds, stored, place, onChange }) {
  const { open } = Kinds.moreKinds(rules, stored)
  const { idle } = Kinds.moreKinds(rules, [...new Set([...stored, ...kinds])])
  const set = (kind, on) => onChange(on ? [...kinds, kind] : kinds.filter((k) => k !== kind))
  const choice = (kind) => (
    <TerminalCheckbox key={kind} className="py-1.5" checked={kinds.includes(kind)} onChange={(e) => set(kind, e.target.checked)} label={<TypeName kind={kind} />} aria-label={Kinds.labelOf(kind) || kind} />
  )
  if (!open.length && !idle.length) return null
  return (
    <div className="grid gap-1">
      {open.length > 0 && <span className="text-xs font-medium text-studio-faint">Allow more types of posts for this account</span>}
      {open.map(choice)}
      {idle.length > 0 && (
        <div className="mt-1 grid gap-1 bg-studio-ground px-3 py-2">
          <span className="text-xs font-medium text-studio-faint">Not active in this {place}</span>
          <p className={`m-0 ${muted}`}>These types are stored for the account, but have no effect now. Clear one to remove it.</p>
          {idle.map(choice)}
        </div>
      )}
    </div>
  )
}

// WhoPicker: the member, from the list or typed.
function WhoPicker({ others, who, typed, resolved, onWho, onTyped }) {
  if (!others.length) {
    return (
      <>
        <Field title="Member (a statefs username in this organization)">
          <TerminalInput placeholder="acct-name-1a2b3c4d5e6f or org.name" value={typed} onChange={(e) => onTyped(e.target.value)} />
        </Field>
        <p className={`m-0 ${muted}`}>The statefs username, as the members page shows it (acct-… for a person who signs in with the identity provider), not the name used at the provider.</p>
      </>
    )
  }
  return (
    <>
      <Field title="Member">
        <TerminalSelect value={typed.trim() ? '' : who} options={[{ value: '', label: 'choose a member…' }, ...others.map(memberOption)]} onChange={onWho} />
      </Field>
      <Field title="Or type a username or email">
        <TerminalInput placeholder="name@example.com" value={typed} onChange={(e) => onTyped(e.target.value)} />
      </Field>
      {typed.trim() && !resolved && <Problem>No member of this organization has that username or email.</Problem>}
    </>
  )
}

export function GrantDialog({ target, members, onClose, onDone, log }) {
  const [access, setAccess] = useState('read')
  const [kinds, setKinds] = useState([])
  const [pick, setPick] = useState(null) // { namespace, display_name }
  const [who, setWho] = useState('') // the chosen username
  const [typed, setTyped] = useState('') // a username or email, typed
  const [warned, setWarned] = useState(false) // the warning about decisions is on the screen
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const [limits, setLimits] = useState(false) // the dialog with the limits is open
  const [tick, setTick] = useState(0)
  useEffect(() => {
    setLimits(false)
    setPick(target?.namespace ? { namespace: target.namespace, display_name: target.label } : null)
    setWho(target?.username || ''); setTyped(''); setAccess('read'); setKinds([]); setErr(''); setWarned(false); setBusy(false)
  }, [target])

  const admin = session.canSetKinds()
  // An owner needs nothing for their own namespace. An administrator does:
  // more types come only from here, also for the administrators.
  const others = (members || []).filter((m) => admin || m.username !== session.username())
  const resolved = typed.trim() ? resolveMember(others, typed) : ''
  const username = typed.trim() ? (others.length ? resolved : typed.trim()) : who
  const member = (members || []).find((m) => m.username === username)
  const shown = username ? nameFor(members, username) : ''
  const acct = useAccount(target ? username : '', pick?.namespace, tick, (had, stored, again) => {
    setWarned(false)
    if (!again) { setAccess(had?.access || 'read'); setKinds(stored) }
  })
  if (!target) return null

  const { rules, stored, place } = acct
  const always = !!member && (member.is_admin || (!!member.id && member.id === acct.meta?.owner_membership_id))
  const writes = access === 'write'
  const kindsChanged = kinds.length !== stored.length || kinds.some((k) => !stored.includes(k))
  const tooMany = kinds.length > Kinds.MAX_KINDS ? `An account can have ${Kinds.MAX_KINDS} more types. Remove some of them.` : ''
  const warn = admin && writes && Kinds.approvesOwn(member?.kind, Kinds.activeKinds(rules, stored), Kinds.activeKinds(rules, kinds))

  const save = async () => {
    if (warn && !warned) return setWarned(true)
    setErr(''); setBusy(true)
    try {
      await api.addGrant(username, pick.namespace, access, admin && writes && kindsChanged ? kinds : undefined)
      log(`${shown} can ${writes ? 'read and write' : 'read'} ${nsLabel(pick)}`); onClose(); onDone()
    } catch (e) {
      setErr(`Not saved. ${e.message || e}`); log('sharing failed: ' + (e.message || e))
    } finally { setBusy(false) }
  }

  const both = !!username && !!pick
  const ready = both && acct.state === 'read'
  const title = both ? `What can ${shown} do in this ${place}?` : target.username ? `Share with ${shown}` : 'Share with a member'
  const facts = { access, rules, always, ...Kinds.accountCan(rules, writes ? kinds : []) }

  if (warned) {
    return (
      <TerminalDialog isOpen onClose={onClose} title={title} width="34rem">
        <div className="grid gap-3">
          <Notice lead={`${shown} is an agent.`}>This agent could then approve its own requests. Continue?</Notice>
          <Problem>{err}</Problem>
          <Buttons>
            <TerminalButton size="small" variant="ghost" onClick={() => setWarned(false)}>Back</TerminalButton>
            <TerminalButton size="small" disabled={busy} onClick={save}>Continue</TerminalButton>
          </Buttons>
        </div>
      </TerminalDialog>
    )
  }

  if (limits) {
    return <LimitsDialog ns={acct.meta} people={members || []} open log={log} onClose={() => setLimits(false)} onSaved={() => { setLimits(false); setTick((t) => t + 1); onDone() }} />
  }

  return (
    <TerminalDialog isOpen onClose={onClose} title={title} width="34rem">
      <DialogBody footer={(
        <>
          {ready && <Result pinned>{Kinds.accountResult({ who: shown, access, rules, kinds, always, place })}</Result>}
          <Problem>{err || tooMany}</Problem>
          <Buttons>
            <TerminalButton size="small" variant="ghost" onClick={onClose}>Cancel</TerminalButton>
            {pick && <TerminalButton size="small" disabled={busy || !!tooMany || !['read', 'failed'].includes(acct.state)} onClick={save}>{busy ? 'Saving…' : 'Save'}</TerminalButton>}
          </Buttons>
        </>
      )}>
        {both
          ? <p className={`m-0 ${muted}`}><b className="text-studio-text">{nsLabel(pick)}</b>. Choose read or write. If the {place} has limits, {admin ? 'you' : 'an administrator'} can also allow more types of posts for this account.</p>
          : <p className={`m-0 ${muted}`}>{pick ? <>Choose who can use <b className="text-studio-text">{nsLabel(pick)}</b>.</> : <>Choose what {shown || 'a member'} can use.</>} The owner and the administrators can already read and write.</p>}
        {!target.username && <WhoPicker others={others} who={who} typed={typed} resolved={resolved} onWho={(v) => { setWho(v); setTyped('') }} onTyped={setTyped} />}
        {!pick && <NamespacePicker onPick={setPick} owner={session.isAdmin() ? '' : session.claims().membership} />}
        {pick && !target.namespace && <button type="button" onClick={() => setPick(null)} className="justify-self-start text-[13px] text-studio-link">Choose another one</button>}
        {acct.state === 'reading' && <p className={`m-0 ${muted}`} role="status">Reading the access…</p>}
        {ready && <AccountPicture who={shown} place={place} rows={exampleRows(facts)} />}
        {pick && <Field title="Access"><TerminalSelect value={access} options={ACCESS} onChange={setAccess} /></Field>}
        {acct.state === 'failed' && both && <Notice lead="The limits could not be read.">You can save the access. The types of posts of this account stay as they are.</Notice>}
        {ready && always && !writes && <p className={`m-0 ${muted}`}>{shown} can already write here, as {member.is_admin ? 'an administrator' : 'the owner'}.{rules && rules.by_grant.length > 0 && admin ? ' Choose “Read and write” to allow more types of posts.' : ''}</p>}
        {ready && !rules && writes && <p className={`m-0 ${muted}`}>This {place} has no limits. With write access, {shown} can post anything.</p>}
        {ready && admin && <div><LimitsButton rules={rules} onClick={() => setLimits(true)} /></div>}
        {ready && writes && admin && <MoreTypes rules={rules} kinds={kinds} stored={stored} place={place} onChange={setKinds} />}
        {ready && !writes && stored.length > 0 && <Notice lead="Check this.">With read access, this account loses its extra types of posts.</Notice>}
        {ready && writes && !admin && rules && rules.by_grant.length > 0 && <p className={`m-0 ${muted}`}>Only an administrator can allow more types of posts.</p>}
        {ready && <p className={`m-0 ${muted}`}>All agents that use this account get the same access. A change can take a few minutes.</p>}
      </DialogBody>
    </TerminalDialog>
  )
}
