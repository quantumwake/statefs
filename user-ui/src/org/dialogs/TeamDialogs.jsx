// TeamDialogs.jsx: the windows that change a team (RFC-0039 §6.3). Only an
// administrator with "manage" opens them (the directory refuses all others;
// the buttons are hidden as courtesy). Each shows the directory's own text
// when it refuses (RefusalNotice).
//
//   TeamDialog        make a team, or rename it
//   TeamSeatDialog    add seats to a team (one or more)
//   TeamGrantDialog   give a team read or write on a namespace; an
//                     administrator also allows more types of posts; or stop
//                     sharing the namespace with the team, after a question
//
// The seat itself never changes its own place in a team: the list leaves
// the signed-in seat out, and the directory refuses it too.
import { useEffect, useState } from 'react'
import { TerminalButton, TerminalDialog, TerminalDialogConfirmation, TerminalInput } from '@quantumwake/terminal-ux-components'
import { api, session } from '../../api'
import { invalidate, useResource } from '../../lib/cache'
import * as Kinds from '../../lib/allowedKinds'
import { endIfMoved, inOneOrg, stopTold } from '../../lib/oneOrg'
import { Field, muted, nsLabel, errText } from '../../ui/bits'
import { nameFor } from '../../lib/people'
import { Buttons, Result } from '../../kinds/RulesEditor'
import { AccessChoice, NamespaceStep, PeopleStep, TeamAction } from './grantSteps'
import { brief } from '../../lib/accessWords'
import { focusRow } from '../../lib/openRows'
import { MoreTypes } from './GrantDialog'
import { RefusalNotice } from './RefusalNotice'

// teamsChanged: a team, a seat of a team or a team grant changed, so the
// lists that read them are read again: the teams, the grants and the access
// paths of seats and namespaces.
export const teamsChanged = () => ['teams', 'grants', 'access'].forEach((k) => invalidate(k))

// The words of the buttons that save.
function saveWords(busy, renaming) {
  if (busy) return 'Saving…'
  return renaming ? 'Rename' : 'Make the team'
}
function addWords(busy, count) {
  if (busy) return 'Adding…'
  return count > 1 ? `Add ${count} members` : 'Add'
}

// TeamDialog: `target.team` is the team to rename, or '' for a new one.
export function TeamDialog({ target, onClose, onDone, log }) {
  const [name, setName] = useState('')
  const [err, setErr] = useState(null)
  const [busy, setBusy] = useState(false)
  useEffect(() => { setName(target?.team || ''); setErr(null); setBusy(false) }, [target])
  if (!target) return null
  const renaming = !!target.team
  const save = async () => {
    const next = name.trim()
    if (!next) return setErr(new Error('Give the team a name.'))
    if (next === target.team) return onClose()
    setErr(null); setBusy(true)
    try {
      const out = await (renaming ? api.renameTeam(target.team, next) : api.addTeam(next))
      // The directory answers the stored name: trimmed and in NFC. It may differ from what was typed.
      const stored = out?.team?.name ?? out?.name ?? next
      log(renaming ? `team ${target.team} is now ${stored}` : `team ${stored} made`)
      // The cached list takes the stored name first (onDone patches it); the read that
      // confirms it starts after, so it is not discarded as older than the patch.
      onDone(stored)
      teamsChanged()
      onClose()
    } catch (e) { setErr(e); setBusy(false) }
  }
  return (
    <TerminalDialog isOpen onClose={onClose} title={renaming ? 'Rename the team' : 'New team'} width="30rem">
      <div className="grid gap-3">
        <p className={`m-0 ${muted}`}>{renaming ? 'The members of the team and its access stay as they are.' : 'A team is a set of members. Give the team access to a namespace once, and every member of it has that access.'}</p>
        <Field title="Name"><TerminalInput autoFocus value={name} onChange={(e) => setName(e.target.value)} onKeyDown={(e) => e.key === 'Enter' && save()} placeholder="reviewers" /></Field>
        <RefusalNotice error={err} />
        <Buttons>
          <TerminalButton size="small" variant="ghost" onClick={onClose}>Cancel</TerminalButton>
          <TerminalButton size="small" disabled={busy} onClick={save}>{saveWords(busy, renaming)}</TerminalButton>
        </Buttons>
      </div>
    </TerminalDialog>
  )
}

// TeamSeatDialog: add seats to the team `target.team`. `team` is its row
// (its seats now), `people` every seat of the organization.
export function TeamSeatDialog({ target, team, people, onClose, onDone, log }) {
  const [who, setWho] = useState([])
  const [err, setErr] = useState(null)
  const [busy, setBusy] = useState(false)
  useEffect(() => { setWho([]); setErr(null); setBusy(false) }, [target])
  if (!target || !team) return null
  const free = (people || []).filter((m) => !m.retired_at && m.username !== session.username() && !(team.seats || []).includes(m.username))
  // A switch of the organization in between stops the rest (lib/oneOrg.js).
  const save = () => inOneOrg(`Adding members to ${team.name}`, saveEach, { nameOf: (u) => nameFor(people, u) }).catch(stopTold)
  const saveEach = async (a) => {
    setErr(null); setBusy(true)
    const failed = []
    for (const u of who) {
      try { await a.addTeamSeat(team.name, u); log(`${nameFor(people, u)} is in team ${team.name}`) } catch (e) { endIfMoved(e); failed.push([u, e]); log(`adding ${nameFor(people, u)} to ${team.name} failed: ${errText(e)}`) }
    }
    teamsChanged()
    onDone()
    setBusy(false)
    if (!failed.length) return onClose()
    setWho(failed.map(([u]) => u))
    setErr(new Error(`Not added: ${failed.map(([u, e]) => `${nameFor(people, u)}: ${errText(e)}`).join('; ')}`))
  }
  return (
    <TerminalDialog isOpen onClose={onClose} title={`Add members to ${team.name}`} width="44rem">
      <div className="grid gap-3">
        <div className="flex h-[min(24rem,calc(100dvh-14rem))] flex-col">
          <PeopleStep members={free} value={who} now={() => ''} needs={() => true} onChange={(next) => { setErr(null); setWho(next) }} />
        </div>
        <p className={`m-0 ${muted}`}>You cannot add yourself. Another administrator does that.</p>
        <RefusalNotice error={err} />
        <Buttons>
          <TerminalButton size="small" variant="ghost" onClick={onClose}>Cancel</TerminalButton>
          <TerminalButton size="small" disabled={busy || !who.length} onClick={save}>{addWords(busy, who.length)}</TerminalButton>
        </Buttons>
      </div>
    </TerminalDialog>
  )
}

// TeamGrantDialog: give the team `team` (a row of the list) access to a
// namespace, or change the access it has. `target.namespace` starts at the
// access step. The more types of posts are for an administrator with
// "manage" and only with write; a save sends them only when they changed,
// as the window of a seat's grant does.
export function TeamGrantDialog({ target, team, onClose, onDone, log }) {
  const [pick, setPick] = useState(null) // { namespace, display_name }
  const [form, setForm] = useState({ key: '', access: 'read', kinds: [] })
  const [err, setErr] = useState(null)
  const [busy, setBusy] = useState(false)
  const [stopping, setStopping] = useState(false) // the question before the team loses the namespace
  useEffect(() => {
    setPick(target?.namespace ? { namespace: target.namespace, display_name: target.label } : null)
    setForm({ key: '', access: 'read', kinds: [] }); setErr(null); setBusy(false); setStopping(false)
  }, [target])
  const meta = useResource(pick ? 'ns:' + pick.namespace : null, () => api.namespaceMeta(pick.namespace))
  const had = pick && (team?.grants || []).find((g) => g.namespace === pick.namespace)
  const stored = had?.kinds || []
  const rules = meta.data ? Kinds.rulesOf(meta.data) : null
  const ready = !!pick && !!meta.data && meta.data.namespace === pick.namespace
  // The choices start from what the team has now on this namespace.
  useEffect(() => {
    if (!ready || form.key === pick.namespace) return
    setForm({ key: pick.namespace, access: had?.access || 'read', kinds: stored })
  }, [ready, pick?.namespace]) // eslint-disable-line react-hooks/exhaustive-deps
  if (!target || !team) return null
  const manage = session.canSetKinds()
  const writes = form.access === 'write'
  const changed = form.kinds.length !== stored.length || form.kinds.some((k) => !stored.includes(k))
  const tooMany = form.kinds.length > Kinds.MAX_KINDS ? `A team can have ${Kinds.MAX_KINDS} more types. Remove some of them.` : ''
  const place = Kinds.placeWord(meta.data?.scope)
  const save = async () => {
    setErr(null); setBusy(true)
    try {
      await api.setTeamGrant(team.name, pick.namespace, form.access, manage && writes && changed ? form.kinds : undefined)
      log(`team ${team.name} can ${writes ? 'read and write' : 'read'} ${nsLabel(pick)}`)
      teamsChanged()
      onDone()
      onClose()
    } catch (e) { setErr(e); setBusy(false) }
  }
  const title = had ? `Change access · ${team.name} in ${brief(nsLabel(pick))}` : `Give access to ${team.name}`
  const stopName = pick && `Stop sharing ${brief(nsLabel(pick))} with the team`
  const stop = async () => {
    setErr(null); setBusy(true)
    try {
      await api.removeTeamGrant(team.name, pick.namespace)
      log(`team ${team.name} lost its access to ${nsLabel(pick)}`)
      teamsChanged()
      onDone()
      onClose()
      setTimeout(() => focusRow('team', team.name), 0) // the row of the namespace is gone with its button
    } catch (e) { setErr(e); setBusy(false) }
  }

  if (!pick) {
    return (
      <TerminalDialog isOpen onClose={onClose} title={title} width="50rem">
        <div className="flex flex-col gap-3">
          <p className={`m-0 ${muted}`}>Choose the namespace. Every member of {team.name} gets the access that you choose next.</p>
          <div className="h-[min(30rem,calc(100dvh-16rem))]">
            <NamespaceStep value="" owner="" members={[]} chosen={[]} onPick={(n) => setPick({ namespace: n.namespace, display_name: n.display_name })} />
          </div>
          <Buttons><TerminalButton size="small" variant="ghost" onClick={onClose}>Cancel</TerminalButton></Buttons>
        </div>
      </TerminalDialog>
    )
  }
  if (stopping) {
    return (
      <TerminalDialogConfirmation isOpen onClose={() => setStopping(false)} title={`${stopName} ${team.name}`} acceptLabel="Stop sharing" acceptVariant="danger" onAccept={stop}
        content={`Stop sharing ${nsLabel(pick)} with the team ${team.name}? Its members lose it, unless another team or a grant of their own gives it. Tokens already issued keep their access until they expire (15 minutes at most).`} />
    )
  }
  return (
    <TerminalDialog isOpen onClose={onClose} title={title} width="50rem">
      <div className="grid gap-4">
        <p className={`m-0 ${muted}`}>
          Namespace: <b className="font-medium text-studio-text">{nsLabel(pick)}</b>
          {!target.namespace && <> · <button type="button" className="text-studio-link" onClick={() => setPick(null)}>Choose another</button></>}
        </p>
        <fieldset disabled={busy} className="m-0 grid min-w-0 gap-4 border-0 p-0">
          <h3 className="m-0 text-sm font-semibold text-studio-text">What can the members of {team.name} do?</h3>
          <AccessChoice value={ready ? form.access : ''} onChange={(v) => setForm((f) => ({ ...f, access: v }))} />
          {ready && manage && writes && <MoreTypes rules={rules} kinds={form.kinds} stored={stored} place={place} onChange={(v) => setForm((f) => ({ ...f, kinds: v }))} />}
          {ready && !manage && writes && rules?.by_grant.length > 0 && <p className={`m-0 ${muted}`}>Only an administrator can allow more types of posts.</p>}
          {ready && <p className={`m-0 ${muted}`}>A member with a grant of its own here keeps that grant. What the team gives does not count for that member.</p>}
        </fieldset>
        {ready && <Result pinned>{Kinds.accountResult({ who: `Each member of ${team.name}`, access: form.access, rules, kinds: form.kinds, place })}</Result>}
        <RefusalNotice error={err || (tooMany && new Error(tooMany))} />
        <Buttons>
          <TerminalButton size="small" variant="ghost" onClick={onClose}>Cancel</TerminalButton>
          <TerminalButton size="small" disabled={busy || !ready || !!tooMany} onClick={save}>{busy ? 'Saving…' : 'Save'}</TerminalButton>
        </Buttons>
        {had && manage && (
          <div className="border-t border-studio-rule pt-3">
            <div className="bg-studio-card">
              <TeamAction name={stopName} what="Changes everyone in the team. A member keeps what another team or its own grant gives."
                ok="Stop sharing…" label={`${stopName} ${team.name}`} onClick={() => !busy && setStopping(true)} />
            </div>
          </div>
        )}
      </div>
    </TerminalDialog>
  )
}
