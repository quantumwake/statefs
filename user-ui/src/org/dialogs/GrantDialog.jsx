// GrantDialog.jsx: give accounts access to a namespace, or change it
// (RFC-0035 §4.7, screen 2). Three steps, and the window always shows what
// is chosen: one namespace, one or more accounts, then the access. It opens
// at the first step that has no answer: from a member it asks for the
// namespace, from a namespace it asks for the accounts, and from a grant (or
// a drag of a member onto a namespace) it shows the access.
//
// Owners share what they own; administrators share anything.
//
// The more types of posts (`kinds`) are for one account at a time and for
// administrators only. The owner of a namespace sees them and never sends
// them: the directory refuses the full request of an owner that has the
// field. An administrator sends them only when they changed, so a save of
// the access alone keeps them. A read grant has no kinds: the directory
// clears them, so the window says it.
import { useEffect, useState } from 'react'
import { TerminalButton, TerminalCheckbox, TerminalDialog, Notice } from '@quantumwake/terminal-ux-components'
import { api, session } from '../../api'
import { muted, nsLabel } from '../../ui/bits'
import { nameFor } from '../../lib/people'
import { LEVEL, nowWords, openToAll, standing } from '../../lib/access'
import * as Kinds from '../../lib/allowedKinds'
import { Buttons, Problem, Result, TypeName } from '../../kinds/RulesEditor'
import { AccountPicture, exampleRows } from '../../kinds/pictures'
import { LimitsButton, LimitsDialog } from '../inspect/allowedKinds'
import { AccessChoice, ChangeList, NamespaceStep, PeopleStep, Steps } from './grantSteps'

const UNREAD = { state: 'none', rules: null, grants: [], place: 'channel' }
const WIDTH = '50rem'

// usePlace reads the record of the namespace (its limits, its owner) and the
// grants on it, again when `tick` changes (the limits or a grant are new).
function usePlace(namespace, tick) {
  const [found, setFound] = useState(UNREAD)
  useEffect(() => {
    setFound(UNREAD)
    if (!namespace) return undefined
    let alive = true
    setFound({ ...UNREAD, state: 'reading' })
    Promise.all([api.namespaceMeta(namespace), api.grants(namespace)]).then(([meta, out]) => {
      if (!alive) return
      const grants = (out.grants || []).filter((g) => g.namespace === namespace)
      setFound({ state: 'read', meta, rules: Kinds.rulesOf(meta), place: Kinds.placeWord(meta.scope), grants })
    }, () => alive && setFound({ ...UNREAD, state: 'failed' }))
    return () => { alive = false }
  }, [namespace, tick])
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
      {open.length > 0 && <div className="grid gap-x-4 sm:grid-cols-2">{open.map(choice)}</div>}
      {idle.length > 0 && (
        <div className="mt-1 grid gap-1 bg-studio-ground px-3 py-2">
          <span className="text-xs font-medium text-studio-faint">Not active in this {place}</span>
          <p className={`m-0 ${muted}`}>These types are stored for the account, but have no effect now. Clear one to remove it.</p>
          <div className="grid gap-x-4 sm:grid-cols-2">{idle.map(choice)}</div>
        </div>
      )}
    </div>
  )
}

// Frame: the window. The lists get all the height that the screen has, so
// nothing is cut off; the buttons stay in view.
function Frame({ title, onClose, tall, header, children, footer }) {
  return (
    <TerminalDialog isOpen onClose={onClose} title={title} width={WIDTH}>
      <div className={`flex flex-col gap-4 ${tall ? 'h-[min(40rem,calc(100dvh-9rem))]' : 'max-h-[calc(100dvh-9rem)]'}`}>
        {header}
        <div className={`min-h-0 flex-1 ${tall ? '' : '-mr-3 overflow-y-auto pr-3'}`}>{children}</div>
        <div className="flex-none">{footer}</div>
      </div>
    </TerminalDialog>
  )
}

const firstStep = (namespace, who) => (!namespace ? 'namespace' : who.length ? 'access' : 'people')
const NO_FORM = { key: '', access: 'read', kinds: [], chose: false }

export function GrantDialog({ target, members, onClose, onDone, log }) {
  const [step, setStep] = useState('namespace')
  const [pick, setPick] = useState(null) // { namespace, display_name }
  const [who, setWho] = useState([]) // the chosen usernames
  const [form, setForm] = useState(NO_FORM) // the choices, for the pair in `key`
  const [warned, setWarned] = useState(false) // the warning about decisions is on the screen
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const [limits, setLimits] = useState(false) // the window with the limits is open
  const [tick, setTick] = useState(0)
  useEffect(() => {
    const people = target?.username ? [target.username] : []
    setPick(target?.namespace ? { namespace: target.namespace, display_name: target.label } : null)
    setWho(people); setStep(firstStep(target?.namespace, people))
    setForm(NO_FORM); setLimits(false); setErr(''); setWarned(false); setBusy(false)
  }, [target])

  const at = usePlace(target ? pick?.namespace : '', tick)
  const { rules, place, meta } = at
  const all = members || []
  const memberOf = (u) => all.find((m) => m.username === u)
  const grantOf = (u) => at.grants.find((g) => g.username === u)
  const one = who.length === 1 ? who[0] : ''
  const stored = (one && grantOf(one)?.kinds) || []

  // The choices start from what the accounts have now. For other accounts or
  // another place the types start again, and the access too, if the person
  // did not choose it (`chose`). New limits keep all of it.
  const key = JSON.stringify([pick?.namespace, who])
  const settled = at.state === 'read' || at.state === 'failed'
  useEffect(() => {
    if (!settled || form.key === key) return
    const has = who.length && who.every((u) => grantOf(u)?.access === 'write') ? 'write' : 'read'
    setForm({ key, access: form.chose ? form.access : has, kinds: stored, chose: form.chose })
    setWarned(false)
  }, [settled, key]) // eslint-disable-line react-hooks/exhaustive-deps
  if (!target) return null

  const admin = session.canSetKinds()
  // An owner needs nothing for their own namespace. An administrator does:
  // more types come only from here, also for the administrators.
  const others = all.filter((m) => admin || m.username !== session.username())
  const nameOf = (u) => nameFor(all, u)
  const ready = settled && form.key === key
  const { access, kinds } = form
  const writes = access === 'write'
  const shown = one ? nameOf(one) : `${who.length} accounts`
  const member = memberOf(one)
  const always = !!standing(member, meta)
  const kindsChanged = !!one && (kinds.length !== stored.length || kinds.some((k) => !stored.includes(k)))
  const tooMany = kinds.length > Kinds.MAX_KINDS ? `An account can have ${Kinds.MAX_KINDS} more types. Remove some of them.` : ''
  const warn = admin && writes && Kinds.approvesOwn(member?.kind, Kinds.activeKinds(rules, stored), Kinds.activeKinds(rules, kinds))

  const choosePlace = (n) => { setPick({ namespace: n.namespace, display_name: n.display_name }); setErr(''); setStep(who.length ? 'access' : 'people') }

  // save asks for one grant for each account. When some are refused, the
  // window stays open with only those, and says why.
  const save = async () => {
    if (warn && !warned) return setWarned(true)
    setErr(''); setBusy(true)
    const failed = []
    for (const u of who) {
      try {
        await api.addGrant(u, pick.namespace, access, admin && writes && kindsChanged ? kinds : undefined)
        log(`${nameOf(u)} can ${writes ? 'read and write' : 'read'} ${nsLabel(pick)}`)
      } catch (e) {
        failed.push([u, String(e.message || e)]); log(`sharing with ${nameOf(u)} failed: ${e.message || e}`)
      }
    }
    setBusy(false)
    if (failed.length < who.length) onDone()
    if (!failed.length) return onClose()
    const saved = who.length - failed.length
    const left = failed.map(([u]) => u)
    setErr(`${saved ? `Saved for ${saved}. ` : ''}Not saved${who.length > 1 ? ` for ${failed.map(([u, why]) => `${nameOf(u)}: ${why}`).join('; ')}` : `. ${failed[0][1]}`}`)
    if (saved) { setForm({ ...form, key: JSON.stringify([pick.namespace, left]) }); setWho(left); setTick((t) => t + 1) }
  }

  if (warned) {
    return (
      <TerminalDialog isOpen onClose={onClose} title="Check this" width="34rem">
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
    return <LimitsDialog ns={meta} people={all} open log={log} onClose={() => setLimits(false)} onSaved={() => { setLimits(false); setTick((t) => t + 1); onDone() }} />
  }

  const steps = (
    <Steps step={step} onStep={(s) => { setErr(''); setStep(s) }} items={[
      { id: 'namespace', name: 'Namespace', value: pick ? nsLabel(pick) : '' },
      { id: 'people', name: 'Accounts', value: who.map(nameOf).join(', ') },
      { id: 'access', name: 'Access', value: ready && pick && who.length ? LEVEL[access] : '', off: !pick || !who.length },
    ]} />
  )
  const cancel = <TerminalButton size="small" variant="ghost" onClick={onClose}>Cancel</TerminalButton>
  const title = target.namespace && target.username ? 'Change access' : 'Give access'

  if (step === 'namespace') {
    return (
      <Frame title={title} onClose={onClose} tall header={steps} footer={<Buttons>{cancel}{pick && <TerminalButton size="small" onClick={() => setStep(who.length ? 'access' : 'people')}>Next</TerminalButton>}</Buttons>}>
        <NamespaceStep value={pick?.namespace} owner={session.isAdmin() ? '' : session.claims().membership} members={all} chosen={who.map((u) => memberOf(u) || { username: u })} onPick={choosePlace} />
      </Frame>
    )
  }

  if (step === 'people') {
    return (
      <Frame title={title} onClose={onClose} tall header={steps} footer={<Buttons>{cancel}<TerminalButton size="small" disabled={!who.length} onClick={() => setStep(pick ? 'access' : 'namespace')}>Next</TerminalButton></Buttons>}>
        <PeopleStep members={others} value={who} now={(m) => (at.state === 'read' ? nowWords(m, meta, grantOf(m.username)) : '')} needs={(m) => !standing(m, meta)} onChange={(next) => { setErr(''); setWho(next) }} />
      </Frame>
    )
  }

  const read = ready && at.state === 'read'
  const facts = { access, rules, always, ...Kinds.accountCan(rules, writes ? kinds : []) }
  const changes = who.map((u) => {
    const m = memberOf(u)
    const had = grantOf(u)
    const now = nowWords(m, meta, had)
    const stays = !!standing(m, meta)
    const loses = !writes && had?.access === 'write' && !stays
    return { username: u, who: nameOf(u), now, after: stays ? now : LEVEL[access], warn: [loses && 'Can no longer write.', !writes && had?.kinds?.length > 0 && 'Loses its extra types of posts.'].filter(Boolean).join(' ') }
  })
  return (
    <Frame title={title} onClose={onClose} header={steps} footer={(
      <>
        {read && one && <Result pinned>{Kinds.accountResult({ who: shown, access, rules, kinds, always, place })}</Result>}
        <Problem>{err || tooMany}</Problem>
        <Buttons>{cancel}<TerminalButton size="small" disabled={busy || !!tooMany || !ready} onClick={save}>{busy ? 'Saving…' : 'Save'}</TerminalButton></Buttons>
      </>
    )}>
      <div className="grid gap-4">
        <h3 className="m-0 break-words text-sm font-semibold text-studio-text">What can {one ? shown : `these ${shown}`} do in {nsLabel(pick)}?</h3>
        <AccessChoice value={access} onChange={(v) => setForm({ ...form, access: v, chose: true })} />
        {at.state === 'reading' && <p className={`m-0 ${muted}`} role="status">Reading the access…</p>}
        {at.state === 'failed' && <Notice lead="The access and the limits could not be read.">You can save the access. The types of posts of each account stay as they are.</Notice>}
        {read && openToAll(meta) && <Notice lead="This namespace has no owner.">All members can already read and write it. A read grant does not change that.</Notice>}
        {read && one && <p className={`m-0 ${muted}`}>Now: <b className="font-medium text-studio-text">{changes[0].now}</b>. After: <b className="font-medium text-studio-text">{changes[0].after}</b>. {changes[0].warn && <span className="text-studio-notice">{changes[0].warn}</span>}</p>}
        {read && !one && <ChangeList rows={changes} />}
        {read && one && !rules && writes && <p className={`m-0 ${muted}`}>This {place} has no limits. With write access, {shown} can post anything.</p>}
        {read && one && always && !writes && rules && rules.by_grant.length > 0 && admin && <p className={`m-0 ${muted}`}>Choose “Read and write” to allow more types of posts.</p>}
        {read && one && writes && admin && <MoreTypes rules={rules} kinds={kinds} stored={stored} place={place} onChange={(v) => setForm({ ...form, kinds: v })} />}
        {read && !one && rules && writes && <p className={`m-0 ${muted}`}>This {place} has limits. {admin ? 'To allow more types of posts, choose one account at a time.' : 'Only an administrator can allow more types of posts.'} Types that an account has now stay.</p>}
        {read && one && writes && !admin && rules && rules.by_grant.length > 0 && <p className={`m-0 ${muted}`}>Only an administrator can allow more types of posts.</p>}
        {read && admin && <div><LimitsButton rules={rules} onClick={() => setLimits(true)} /></div>}
        {read && one && rules && <AccountPicture who={shown} place={place} rows={exampleRows(facts)} />}
        {read && <p className={`m-0 ${muted}`}>All agents that use an account get the same access. A change can take a few minutes.</p>}
      </div>
    </Frame>
  )
}
