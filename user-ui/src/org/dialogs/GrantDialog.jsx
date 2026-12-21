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
//
// "No access" (a direct grant of access none) takes one seat out of what its
// teams give here (RFC-0039 §6.3 rule 3: a direct row wins, whole). It sends
// no kinds. See offersNone for when the window offers it.
import { useEffect, useRef, useState } from 'react'
import { TerminalButton, TerminalCheckbox, TerminalDialog, Notice } from '@quantumwake/terminal-ux-components'
import { api, session } from '../../api'
import { muted, nsLabel } from '../../ui/bits'
import { nameFor } from '../../lib/people'
import { LEVEL, afterWords, noneKept, nowWords, openToAll, sponsorsOwner, standing } from '../../lib/access'
import { directLoss, noneItem, sourceWords } from '../../lib/teamGrants'
import * as Kinds from '../../lib/allowedKinds'
import { endIfMoved, inOneOrg, stopTold } from '../../lib/oneOrg'
import { Buttons, Problem, Result, TypeName } from '../../kinds/RulesEditor'
import { AccountPicture, exampleRows } from '../../kinds/pictures'
import { LimitsButton, LimitsDialog } from '../inspect/allowedKinds'
import { RefusalNotice } from './RefusalNotice'
import { AccessChoice, ChangeList, NamespaceStep, PeopleStep, Steps } from './grantSteps'

const UNREAD = { state: 'none', rules: null, rows: [], grants: [], place: 'channel' }
const WIDTH = '50rem'

// seatItem reads one seat's row of the access view of the namespace
// (RFC-0039 §6.3, filtered by username): its effective grant and its routes.
// null: nothing to say (the seat does not reach the namespace, or the
// directory has no access view, 404: then it has no teams either).
// undefined: the answer could not say (an error, or an older directory that
// ignores the filter and has more pages): the window says it could not check,
// and never guesses.
async function seatItem(namespace, username) {
  try {
    const out = await api.namespaceAccess(namespace, '', username)
    const item = (out.items || []).find((it) => it.username === username)
    if (item) return item
    return out.next ? undefined : null
  } catch (e) {
    return e?.status === 404 ? null : undefined
  }
}

// useSeatItems reads seatItem for each chosen seat, only when `on` (an
// administrator with manage, the one reader who gets the notice).
function useSeatItems(namespace, usernames, on) {
  const key = on && namespace ? `${namespace}\u0000${usernames.join('\u0000')}` : ''
  const [found, setFound] = useState({ key: '', items: new Map() })
  useEffect(() => {
    if (!key) return undefined
    let alive = true
    Promise.all(usernames.map((u) => seatItem(namespace, u))).then((list) => {
      if (alive) setFound({ key, items: new Map(usernames.map((u, i) => [u, list[i]])) })
    })
    return () => { alive = false }
  }, [key]) // eslint-disable-line react-hooks/exhaustive-deps
  return found.key === key ? found.items : null
}

// offersNone: the choice "No access" is offered only when it means something.
//  (a) the caller may change a direct grant under a team grant: an
//      administrator with manage (`admin`, session.canSetKinds). Anyone else
//      is refused there (rule 8).
//  (b) at least one chosen seat has a team grant on this namespace (a route
//      of type team, replaced or not: a direct read over it hides it, and
//      "No access" is then the way to keep the team out), or already holds a
//      direct none. `held`: a chosen seat has a direct none. The access view
//      does not list such a seat (it reaches nothing), so the grants list
//      says it.
// Anywhere else a none gives the same as no grant, and Revoke is the right
// action, so the choice is hidden. `items` is the per-seat access view
// (seatItems): null while it is read.
export function offersNone(admin, items, held = false) {
  if (!admin) return false
  if (held) return true
  if (!items) return false
  return [...items.values()].some((it) => (it?.routes || []).some((r) => r.type === 'team' || (r.type === 'direct' && r.access === 'none')))
}

// usePlace reads the record of the namespace (its limits, its owner) and the
// grants on it, again when `tick` changes (the limits or a grant are new). An
// answer counts only for what was asked: after a change it is "reading" at
// once, so the window never starts from the grants of the namespace before.
function usePlace(namespace, tick) {
  const asked = `${namespace}\u0000${tick}`
  const [found, setFound] = useState({ ...UNREAD, asked: '' })
  useEffect(() => {
    if (!namespace) return undefined
    let alive = true
    Promise.all([api.namespaceMeta(namespace), api.grants(namespace)]).then(([meta, out]) => {
      if (!alive) return
      const rows = (out.grants || []).filter((g) => g.namespace === namespace)
      setFound({ asked, state: 'read', meta, rules: Kinds.rulesOf(meta), place: Kinds.placeWord(meta.scope), rows, grants: Kinds.effectiveGrants(rows) })
    }, () => alive && setFound({ ...UNREAD, asked, state: 'failed' }))
    return () => { alive = false }
  }, [namespace, asked])
  if (!namespace) return UNREAD
  return found.asked === asked ? found : { ...UNREAD, state: 'reading' }
}

// MoreTypes: the types that an administrator can allow for this account.
// `idle` types are stored for the account and have no effect here now.
export function MoreTypes({ rules, kinds, stored, place, onChange }) {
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
// nothing is cut off; the buttons stay in view. On a short screen a list
// keeps a useful height, and the whole window scrolls.
const WIDE = 'min(76rem, calc(100vw - 2rem))'

function Frame({ title, onClose, tall, wide, fit, header, children, footer }) {
  return (
    <TerminalDialog isOpen onClose={onClose} title={title} width={wide ? WIDE : WIDTH}>
      <div className={`flex flex-col gap-4 ${tall ? '-mx-3 h-[min(40rem,calc(100dvh-9rem))] overflow-y-auto px-3' : fit ? 'h-[min(40rem,calc(100dvh-9rem))]' : 'max-h-[calc(100dvh-9rem)]'}`}>
        {header}
        <div className={`flex-1 ${tall ? 'min-h-[22rem]' : fit ? 'flex min-h-0 flex-col overflow-hidden' : '-mr-3 min-h-0 overflow-y-auto pr-3'}`}>{children}</div>
        {footer && <div className="flex-none">{footer}</div>}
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
  const [busy, setBusy] = useState('') // what a save does now, or ''
  const run = useRef(0) // goes up with each target: a save of the target before stops
  const [err, setErr] = useState('')
  const [limits, setLimits] = useState(false) // the window with the limits is open
  const [tick, setTick] = useState(0)
  useEffect(() => {
    run.current += 1
    const people = target?.username ? [target.username] : []
    setPick(target?.namespace ? { namespace: target.namespace, display_name: target.label } : null)
    setWho(people); setStep(firstStep(target?.namespace, people))
    setForm(NO_FORM); setLimits(false); setErr(''); setWarned(false); setBusy('')
  }, [target])

  const at = usePlace(target ? pick?.namespace : '', tick)
  const admin = session.canSetKinds()
  const seatItems = useSeatItems(target ? pick?.namespace : '', who, admin)
  const { rules, place, meta } = at
  const all = members || []
  const memberOf = (u) => all.find((m) => m.username === u)
  // grantOf: what the account has in the end (its own grant, or its teams').
  // The form changes the account's OWN grant, so it starts from that one.
  const grantOf = (u) => at.grants.find((g) => g.username === u)
  const ownOf = (u) => at.rows.find((g) => g.username === u && Kinds.isDirect(g))
  const one = who.length === 1 ? who[0] : ''
  const stored = (one && ownOf(one)?.kinds) || []

  // The choices start from what the accounts have now. For other accounts or
  // another place the types start again, and the access too, if the person
  // did not choose it (`chose`). New limits keep all of it. When the grants
  // could not be read nothing is chosen: a start at "Read" would take the
  // write access away from an account that has it.
  const key = JSON.stringify([pick?.namespace, who])
  const settled = at.state === 'read' || at.state === 'failed'
  useEffect(() => {
    if (!settled || form.key === key) return
    const has = at.state === 'failed' ? '' : who.length && who.every((u) => grantOf(u)?.access === 'write') ? 'write' : admin && who.length && who.every((u) => grantOf(u)?.access === 'none') ? 'none' : 'read'
    // `f` and not `form`: a click can come between the render and this effect.
    setForm((f) => ({ key, access: f.chose ? f.access : has, kinds: stored, chose: f.chose }))
    setWarned(false)
  }, [settled, key]) // eslint-disable-line react-hooks/exhaustive-deps
  if (!target) return null

  // An owner needs nothing for their own namespace. An administrator does:
  // more types come only from here, also for the administrators.
  // A seat that was retired takes no grant.
  const others = all.filter((m) => !m.retired_at && (admin || m.username !== session.username()))
  const nameOf = (u) => nameFor(all, u)
  const ready = settled && form.key === key
  const held = at.state === 'read' && who.some((u) => ownOf(u)?.access === 'none')
  const canNone = offersNone(admin, seatItems, held)
  // A chosen "No access" that is not offered (other seats, or no team) is no choice.
  const access = form.access === 'none' && seatItems && !canNone ? '' : form.access
  const { kinds } = form
  const writes = access === 'write'
  const none = access === 'none'
  const shown = one ? nameOf(one) : `${who.length} accounts`
  const member = memberOf(one)
  const always = !!standing(member, meta)
  const kindsChanged = !!one && (kinds.length !== stored.length || kinds.some((k) => !stored.includes(k)))
  const tooMany = kinds.length > Kinds.MAX_KINDS ? `An account can have ${Kinds.MAX_KINDS} more types. Remove some of them.` : ''
  const refusal = err ? { message: err } : null
  const warn = admin && writes && Kinds.approvesOwn(member?.kind, Kinds.activeKinds(rules, stored), Kinds.activeKinds(rules, kinds))

  const choosePlace = (n) => { setPick({ namespace: n.namespace, display_name: n.display_name }); setErr(''); setStep(who.length ? 'access' : 'people') }

  // save asks for one grant for each account. When some are refused, the
  // window stays open with only those, and says why. When the window closes
  // during a save, the accounts that are left are not saved, and the window
  // that opens after it is not touched.
  // A switch of the organization in between stops the rest (lib/oneOrg.js).
  const save = () => {
    if (warn && !warned) return setWarned(true)
    const nameIt = (x) => (x === pick.namespace ? nsLabel(pick) : nameOf(x))
    return inOneOrg(`Sharing ${nsLabel(pick)}`, saveEach, { nameOf: nameIt }).catch(stopTold)
  }
  const saveEach = async (a) => {
    const mine = run.current
    const gone = () => run.current !== mine
    setErr('')
    const failed = []
    for (const [i, u] of who.entries()) {
      if (gone()) {
        log(`The window was closed. Not saved for ${who.slice(i).map(nameOf).join(', ')}`)
        return onDone({ records: false })
      }
      setBusy(who.length > 1 ? `Saving ${i + 1} of ${who.length}…` : 'Saving…')
      try {
        await a.addGrant(u, pick.namespace, access, admin && writes && kindsChanged ? kinds : undefined)
        log(none ? `${nameOf(u)} has no access to ${nsLabel(pick)} (overrides team grants)` : `${nameOf(u)} can ${writes ? 'read and write' : 'read'} ${nsLabel(pick)}`)
      } catch (e) {
        endIfMoved(e)
        failed.push([u, String(e.message || e)]); log(`sharing with ${nameOf(u)} failed: ${e.message || e}`)
      }
    }
    if (gone()) return onDone({ records: false })
    setBusy('')
    if (failed.length < who.length) onDone({ records: false })
    if (!failed.length) return onClose()
    const saved = who.length - failed.length
    const left = failed.map(([u]) => u)
    setErr(`${saved ? `Saved for ${saved}. ` : ''}Not saved${who.length > 1 ? ` for ${failed.map(([u, why]) => `${nameOf(u)}: ${why}`).join('; ')}` : `. ${failed[0][1]}`}`)
    // The access that was chosen stays. The types start again from what each
    // account has, after the grants are read again.
    if (saved) { setForm((f) => ({ ...f, key: '', chose: true })); setWho(left); setTick((t) => t + 1) }
  }

  if (warned) {
    return (
      <TerminalDialog isOpen onClose={onClose} title="Check this" width="34rem">
        <div className="grid gap-3">
          <Notice lead={`${shown} is an agent.`}>This agent could then approve its own requests. Continue?</Notice>
          <RefusalNotice error={refusal} />
          <Buttons>
            <TerminalButton size="small" variant="ghost" onClick={() => setWarned(false)}>Back</TerminalButton>
            <TerminalButton size="small" disabled={!!busy} onClick={save}>Continue</TerminalButton>
          </Buttons>
        </div>
      </TerminalDialog>
    )
  }

  const stepBar = (order) => (
    <Steps order={order} step={step} onStep={(s) => { setErr(''); setLimits(false); setStep(s) }} items={[
      { id: 'namespace', name: 'Namespace', value: pick ? nsLabel(pick) : '', off: !!busy },
      { id: 'people', name: 'Member', value: who.map(nameOf).join(', '), off: !!busy },
      { id: 'access', name: 'Access', value: (ready && pick && who.length && LEVEL[access]) || '', off: !pick || !who.length },
    ]} />
  )
  const cancel = <TerminalButton size="small" variant="ghost" onClick={onClose}>Cancel</TerminalButton>
  const title = target.namespace && target.username ? 'Change access' : 'Give access'

  if (limits && meta) {
    return (
      <Frame title={title} onClose={onClose} wide fit header={stepBar(false)}>
        {/* The editor's table is on the ground here: its header row takes this background, and its group headings one step up. */}
        <section aria-label={`Limits of this ${place}`} style={{ '--rules-surface': 'var(--studio-ground)', '--rules-band': 'var(--studio-card)' }} className="flex min-h-0 flex-1 flex-col gap-3 overflow-hidden border border-studio-rule bg-studio-ground p-3">
          <div className="grid flex-none gap-1">
            <h3 className="m-0 text-sm font-semibold text-studio-text">Limits of this {place}</h3>
            <p className={`m-0 ${muted}`}>These limits belong to this {place}. They are not part of one account's access. They apply to everyone who can write here.</p>
          </div>
          <div className="min-h-0 flex-1">
            <LimitsDialog ns={meta} people={all} open embedded compact cancelLabel="Back to the access" log={log} onClose={() => setLimits(false)} onSaved={() => { setLimits(false); setTick((t) => t + 1); onDone() }} />
          </div>
        </section>
      </Frame>
    )
  }

  if (step === 'namespace') {
    return (
      <Frame title={title} onClose={onClose} tall header={stepBar()} footer={<Buttons>{cancel}{pick && <TerminalButton size="small" onClick={() => setStep(who.length ? 'access' : 'people')}>Next</TerminalButton>}</Buttons>}>
        <NamespaceStep value={pick?.namespace} owner={session.isAdmin() ? '' : session.claims().membership} members={all} chosen={who.map((u) => memberOf(u) || { username: u })} onPick={choosePlace} />
      </Frame>
    )
  }

  if (step === 'people') {
    return (
      <Frame title={title} onClose={onClose} tall header={stepBar()} footer={<Buttons>{cancel}<TerminalButton size="small" disabled={!who.length} onClick={() => setStep(pick ? 'access' : 'namespace')}>Next</TerminalButton></Buttons>}>
        <PeopleStep members={others} value={who} now={(m) => (at.state === 'read' ? nowWords(m, meta, grantOf(m.username), all) : '')} needs={(m) => !standing(m, meta)} onChange={(next) => { setErr(''); setWho(next) }} />
      </Frame>
    )
  }

  const read = ready && at.state === 'read'
  const facts = { access, rules, always, ...Kinds.accountCan(rules, writes ? kinds : []) }
  const changes = who.map((u) => {
    const m = memberOf(u)
    const had = grantOf(u)
    const now = nowWords(m, meta, had, all) + (had && had.access !== 'none' && !Kinds.isDirect(had) ? ` (${sourceWords(had).toLowerCase()})` : '')
    const stays = !!standing(m, meta)
    const loses = !writes && had?.access === 'write' && !stays
    const still = sponsorsOwner(m, meta, all) ? ', unless the sponsorship gives it' : ''
    return { username: u, who: nameOf(u), now, after: afterWords(m, meta, access, all), warn: [loses && `Can no longer write${still}.`, !writes && had?.kinds?.length > 0 && 'Loses its extra types of posts.'].filter(Boolean).join(' ') }
  })
  // What a direct grant takes from an account that its teams give access to,
  // for an administrator, before the save (RFC-0039 §6.3: the dialog MUST say it).
  const teamNotes = !admin || !read || !access || !seatItems ? [] : who.map((u) => {
    // A seat with a direct none is not in the access view: its row is made from the grants list.
    const item = seatItems.get(u) || (ownOf(u)?.access === 'none' ? noneItem(at.rows.filter((g) => g.username === u)) : seatItems.get(u))
    if (item === undefined) return { lead: `Could not check the teams of ${nameOf(u)}.`, text: 'What you set for this member replaces what a team gives, all of it.' }
    return directLoss({ who: nameOf(u), item, access, kinds: u === one ? kinds : ownOf(u)?.kinds || [], rules })
  }).filter(Boolean)
  return (
    <Frame title={title} onClose={onClose} header={stepBar()} footer={(
      <>
        {read && one && !none && <Result pinned>{Kinds.accountResult({ who: shown, access, rules, kinds, always, place })}</Result>}
        {read && one && none && <Result pinned>{noneKept(shown, member, meta, all) || `${shown} cannot read or post here. What the teams give does not count. Revoke this grant to give it back.`}</Result>}
        <Problem>{tooMany}</Problem>
        <RefusalNotice error={refusal} />
        <Buttons>{cancel}<TerminalButton size="small" disabled={!!busy || !!tooMany || !ready || !access} onClick={save}>{busy || 'Save'}</TerminalButton></Buttons>
      </>
    )}>
      <fieldset disabled={!!busy} className="m-0 grid min-w-0 gap-4 border-0 p-0">
        <h3 className="m-0 break-words text-sm font-semibold text-studio-text">What can {one ? shown : `these ${shown}`} do in {nsLabel(pick)}?</h3>
        <AccessChoice noneOffered={canNone} value={ready || form.chose ? access : ''} onChange={(v) => setForm((f) => ({ ...f, access: v, chose: true }))} />
        {at.state === 'reading' && <p className={`m-0 ${muted}`} role="status">Reading the access…</p>}
        {at.state === 'failed' && <Notice lead="The access and the limits could not be read.">You can still choose the access and save it. “Read and write” keeps the extra types of posts that an account has. “Read” removes them.</Notice>}
        {read && openToAll(meta) && <Notice lead="This namespace has no owner.">All members can already read and write it. A read grant does not change that.</Notice>}
        {read && one && <p className={`m-0 ${muted}`}>Now: <b className="font-medium text-studio-text">{changes[0].now}</b>. After: <b className="font-medium text-studio-text">{changes[0].after}</b>. {changes[0].warn && <span className="text-studio-notice">{changes[0].warn}</span>}</p>}
        {read && !one && <ChangeList rows={changes} />}
        {teamNotes.map((n) => <Notice key={n.lead} lead={n.lead}>{n.text}</Notice>)}
        {read && admin && (
          <section aria-label={`Limits of this ${place}`} className="grid gap-2 border border-studio-rule bg-studio-ground p-3">
            <h3 className="m-0 text-sm font-semibold text-studio-text">Limits of this {place}</h3>
            <p className={`m-0 ${muted}`}>These limits belong to this {place}. They are not part of {one ? `${shown}'s access` : "one account's access"}. They apply to everyone who can write here.</p>
            <div><LimitsButton rules={rules} subject={`this ${place}`} onClick={() => setLimits(true)} /></div>
          </section>
        )}
        {read && one && !rules && writes && <p className={`m-0 ${muted}`}>This {place} has no limits. With write access, {shown} can post anything.</p>}
        {read && one && always && !writes && rules && rules.by_grant.length > 0 && admin && <p className={`m-0 ${muted}`}>Choose “Read and write” to allow more types of posts.</p>}
        {read && one && writes && admin && <MoreTypes rules={rules} kinds={kinds} stored={stored} place={place} onChange={(v) => setForm((f) => ({ ...f, kinds: v }))} />}
        {read && !one && rules && writes && <p className={`m-0 ${muted}`}>This {place} has limits. {admin ? 'To allow more types of posts, choose one account at a time.' : 'Only an administrator can allow more types of posts.'} Types that an account has now stay.</p>}
        {read && one && writes && !admin && rules && rules.by_grant.length > 0 && <p className={`m-0 ${muted}`}>Only an administrator can allow more types of posts.</p>}
        {read && one && rules && !none && <AccountPicture who={shown} place={place} rows={exampleRows(facts)} />}
        {read && <p className={`m-0 ${muted}`}>All agents that use an account get the same access. A change can take a few minutes.</p>}
      </fieldset>
    </Frame>
  )
}
