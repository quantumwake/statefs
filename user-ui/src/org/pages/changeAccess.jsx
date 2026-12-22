// changeAccess.jsx: one member in one namespace, on a row of the Members,
// Namespaces and Grants pages: the words that say what it has and why, and the
// one button "Change access" with its window.
//
//   AccessWords    can write · through the team “reviewers” (a link to the why)
//   ChangeAccess   the button, or the line that says who can change it
//
// The window has two parts, because the changes reach different people:
//
//   1. Only for this member, only here: the same as the team, read, read and
//      write, or no access. It opens on what the member has now, and the save
//      button works once that changes.
//   2. The team gives this access: take the member out of the team, or stop
//      sharing the namespace with the team. Each says who it changes first.
//
// Who may do what is the directory's rule (RFC-0039 §6.3 rule 8). The window
// only leaves out what the directory refuses:
//   - an administrator with manage: everything.
//   - an owner without manage: part 1 when no team reaches the member, else only
//     "stop sharing with the team", on its own namespace.
//   - anyone else: no button, and a line that says so.
//   - a key without read: read, and read and write. It cannot see what a removal
//     changes, so the window offers none (NO_READ).
//   - a member whose seat ended: no choice. The directory gives it nothing.
//
// A change that takes a grant away, and both changes of part 2, still ask first
// (useGrantRemoval): the confirmation reads the access view and says the result.
import { useEffect, useState } from 'react'
import { TerminalButton, TerminalDialog, Notice } from '@quantumwake/terminal-ux-components'
import { api, session } from '../../api'
import * as Kinds from '../../lib/allowedKinds'
import { useResource } from '../../lib/cache'
import { afterChange, kindsChange, kindsWords, lockedOwnerWords, LOCKED, mayChange, noneItem, recordRead, rowNow, sameGrant, underTeam } from '../../lib/teamGrants'
import { afterSentence, brief, choiceChange, leaveWords, nounOf, nowSentence, othersSentence, rowWords, stopWords, teamsWords } from '../../lib/accessWords'
import { nameFor } from '../../lib/people'
import { Hint, Link, errText, fmtDay, muted } from '../../ui/bits'
import { ACCESS, AccessChoice, TeamAction } from '../dialogs/grantSteps'
import { RefusalNotice } from '../dialogs/RefusalNotice'
import { PathRows, SeatAccess } from '../inspect/accessPaths'
import { NO_READ, changed, readView, teamsOf } from './grantRemoval'

// pairItem: the member's row of the access view of the namespace. The view does
// not list a member that reaches nothing (a direct none), so that row is made
// from the list of grants, as the confirmations do. When that list has no direct
// none, the two reads do not say the same thing (a change came between them), so
// the answer is not known.
async function pairItem(namespace, username, kept) {
  const item = await readView(namespace, username)
  if (item) return item
  const rows = ((await api.grants(namespace, username)).grants || []).filter((g) => g.username === username && g.namespace === namespace)
  if (!rows.length) return null
  if (!rows.some((g) => Kinds.isDirect(g) && g.access === 'none')) throw new Error('the access changed during the read')
  return noneItem(rows, kept || [])
}

// seatItems: every namespace that the member reaches (the seat view, all pages).
async function seatItems(username) {
  const items = []
  let cursor = ''
  for (let page = 0; page < 50; page++) {
    const out = await api.seatAccess(username, cursor)
    items.push(...(out.items || []))
    if (!out.next) return items
    cursor = out.next
  }
  throw new Error('too many namespaces to read') // the words must not count a part of it as all of it
}

// ── why ──────────────────────────────────────────────────────────────────

// WhyWindow: every way that leads to this access, also the ones that a grant
// replaces. `whole`: the reader may see everything that the member reaches (an
// administrator, or the member itself), with the graph.
function WhyWindow({ x, who, ns, kept, whole, onSelectNamespace, onClose }) {
  const pair = useResource(`access:why:${x.namespace}:${x.username}`, () => pairItem(x.namespace, x.username, kept))
  const open = (id) => { onClose(); onSelectNamespace?.(id) }
  return (
    <TerminalDialog isOpen onClose={onClose} title={`Access · ${who}`} width="min(96vw, 56rem)">
      <div className="flex max-h-[70vh] flex-col gap-4 overflow-y-auto">
        <section className="grid gap-1" aria-label={`Why ${who} has this access`}>
          <p className={`m-0 ${muted}`}>Every way that leads {who} to {ns}. A line that is struck through does not count.</p>
          {pair.loading && !pair.data && <Hint>Reading…</Hint>}
          {pair.error && <p className="m-0 text-[13px] text-studio-danger" role="alert">{errText(pair.error)}</p>}
          {pair.data && <div className="bg-studio-card"><PathRows items={[{ ...pair.data, namespace: x.namespace, display_name: ns, effective: { ...pair.data.effective, access: pair.data.effective?.access === 'none' ? '' : pair.data.effective?.access } }]} name="namespace" onOpen={() => open(x.namespace)} /></div>}
        </section>
        {whole && <SeatAccess member={{ username: x.username }} title={`Everything that ${who} can open`} onSelectNamespace={open} />}
      </div>
    </TerminalDialog>
  )
}

const isOwner = (meta) => !!meta?.owner_membership_id && meta.owner_membership_id === session.claims().membership
const mayExplain = (whole, meta) => session.canRead() && (whole || isOwner(meta))
const seesWhole = (username) => session.isAdmin() || username === session.username()

// AccessWords: "can write · through the team “reviewers”". The reason is the
// link to the explanation when a team gives the access. A grant that is set for
// the member explains itself.
// `only`: the reason without the access, for a page that shows the access itself.
export function AccessWords({ x, who, ns, member, meta, kept, only = false, onSelectNamespace }) {
  const [why, setWhy] = useState(false)
  const words = rowWords(x, member, kept)
  const whole = seesWhole(x.username)
  return (
    <span className={only ? '' : 'text-xs text-studio-faint'}>
      {only ? '' : `${words.access} · `}{words.team && mayExplain(whole, meta) ? <Link title="Show every way that leads to this access" onClick={() => setWhy(true)}>{words.reason}</Link> : words.reason}
      {why && <WhyWindow x={x} who={who} ns={ns} kept={kept} whole={whole} onSelectNamespace={onSelectNamespace} onClose={() => setWhy(false)} />}
    </span>
  )
}

// ── change ───────────────────────────────────────────────────────────────

const TITLE = 'Change access'

// ChangeAccess: the button of a row. `ask` and `save` are useGrantRemoval's;
// `onMore` opens the window with the types of posts and the limits.
export function ChangeAccess(props) {
  const { x, manage, owner, who, ns, meta, readable = session.canRead() } = props
  const [open, setOpen] = useState(false)
  // An administrator whose key has no "manage" changes nothing, except on its own namespace.
  const barred = session.isAdmin() && !manage && !isOwner(meta)
  const locked = barred || !mayChange(x, manage)
  if (locked && !owner) return <span className="text-xs text-studio-faint">{LOCKED}</span>
  if (locked && !readable) return <span className="text-xs text-studio-faint">{NO_READ}</span>
  return (
    <>
      <TerminalButton size="small" variant="ghost" aria-label={`${TITLE}: ${who} in ${ns}`} onClick={() => setOpen(true)}>{TITLE}</TerminalButton>
      {open && (props.member?.retired_at
        ? <EndedWindow {...props} locked={locked} onClose={() => setOpen(false)} />
        : <ChangeWindow {...props} readable={readable} locked={locked} onClose={() => setOpen(false)} />)}
    </>
  )
}

// useFacts: what the window says before a click, read again each time it opens.
// A part that could not be read is undefined: the words then claim less, and the
// confirmation still reads it for itself. `item` null = the member has nothing here.
function useFacts({ x, kept, readable, wantAll, wantSeat }) {
  const [facts, setFacts] = useState({ ready: !readable })
  useEffect(() => {
    if (!readable) return undefined
    let alive = true
    const quiet = (p) => p.catch(() => undefined)
    Promise.all([
      quiet(pairItem(x.namespace, x.username, kept)),
      wantAll ? quiet(readView(x.namespace)) : undefined,
      wantSeat ? quiet(seatItems(x.username)) : undefined,
    ]).then(([item, all, seat]) => alive && setFacts({ item, all, seat, ready: true }))
    return () => { alive = false }
  }, []) // eslint-disable-line react-hooks/exhaustive-deps
  return facts
}

// useRecord: the record of the namespace, which has the limits. The page has it in
// most cases. A page with many rows reads many records, and one can fail: the
// window then reads this one itself.
function useRecord(namespace, meta, readable) {
  const res = useResource(recordRead(meta) || !readable ? null : `ns:${namespace}`, () => api.namespaceMeta(namespace))
  const record = recordRead(meta) ? meta : (!res.error && res.data) || null
  return { record, failed: !!res.error && !res.loading, again: res.reload }
}

// typesMove: the types of posts that a choice takes and gives. `item` is the row
// of the access view; with none, only the member's own grant is known.
function typesMove({ x, item, change, rules }) {
  if (item) return kindsChange(item, change, rules)
  const active = (list) => Kinds.activeKinds(rules, list)
  const keeps = active(change.kinds || [])
  return { lost: change.type === 'set' && x.access === 'write' ? active(x.kinds || []).filter((k) => !keeps.includes(k)) : [], gained: [] }
}

// choicesOf: the choices of part 1. `today` stays in the list in every case, so
// the window can open on it.
function choicesOf({ x, today, under, readable, names, item, who, ns }) {
  const teamGives = Kinds.isDirect(x) ? '' : x.access
  const level = teamGives || ((item?.routes || []).some((r) => r.type === 'team' && r.access === 'write') ? 'write' : (item?.routes || []).some((r) => r.type === 'team') ? 'read' : '')
  const gives = { write: 'gives read and write', read: 'gives read' }[level]
  const many = names.length > 1
  const lead = teamsWords(names).replace(/^./, (c) => c.toUpperCase())
  return [
    under && ['team', many ? 'Same as the teams' : 'Same as the team', gives ? `${lead} ${many ? gives.replace('gives', 'give') : gives}.` : 'What the team gives counts.'],
    ...ACCESS,
    ['none', 'No access', under ? `What the ${many ? 'teams give' : 'team gives'} does not count for ${who} here.` : 'Takes the access away.'],
    x.access === 'none' && !under && ['clear', 'Nothing set', `If a team gets ${ns} later, ${who} gets it too.`],
  ].filter(Boolean).filter(([id]) => readable || id === today || id === 'read' || id === 'write')
}

// EndedWindow: the member's seat ended. The directory gives it nothing and takes
// no new grant for it, so there is no choice. What is still set can be removed.
function EndedWindow({ x, ns: fullName, who, member, locked, ask, onClose }) {
  const ns = brief(fullName)
  return (
    <TerminalDialog isOpen onClose={onClose} title={`${TITLE} · ${who} in ${ns}`} width="44rem">
      <div className="grid gap-4">
        {ns !== fullName && <p className="m-0 break-words text-[13px] text-studio-muted">Namespace: {fullName}</p>}
        <p className="m-0 break-words text-[13px] text-studio-text">The seat of {who} ended on {fmtDay(member.retired_at)}. {who} has no access, and you cannot give access to a seat that ended.</p>
        {!locked && Kinds.isDirect(x) && (
          <div className="bg-studio-card">
            <TeamAction name={`Remove what is still set for ${who}`} what="It gives no access now." ok="Remove…" label={`Remove what is still set for ${who} in ${ns}`}
              onClick={() => { onClose(); ask({ kind: 'ended', namespace: x.namespace, username: x.username }) }} />
          </div>
        )}
        <div className="flex justify-end"><TerminalButton size="small" variant="ghost" onClick={onClose}>Close</TerminalButton></div>
      </div>
    </TerminalDialog>
  )
}

function ChangeWindow({ x: row, manage, ns: rowName, who, member, people, meta, kept, self, canLeave, locked, readable, ask, save, onMore, onSelectNamespace, onClose: shut }) {
  const canTake = (t) => !locked && !self && canLeave(t)
  const rowTeams = teamsOf(row)
  const facts = useFacts({ x: row, kept, readable, wantAll: rowTeams.length > 0, wantSeat: (locked || manage) && !Kinds.isDirect(row) && rowTeams.some(canTake) })
  const { record, failed, again } = useRecord(row.namespace, meta, readable)
  const fullName = (!recordRead(meta) && record?.display_name) || rowName // the page had only the id
  const ns = brief(fullName)
  const [pick, setPick] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState(null)
  const [why, setWhy] = useState(false)

  // The row can be old. The window reads the pair again and says that.
  const x = facts.item === undefined ? row : rowNow(row, facts.item)
  const stale = !x || (x !== row && !sameGrant(x, row))
  const onClose = () => { shut(); if (stale) changed() }
  if (!x) {
    return (
      <TerminalDialog isOpen onClose={onClose} title={`${TITLE} · ${who} in ${ns}`} width="44rem">
        <div className="grid gap-4">
          <p className="m-0 break-words text-[13px] text-studio-text">Nothing is set for {who} in {ns} now, and no team gives access. Another person changed it after this page was read.</p>
          <div className="flex justify-end"><TerminalButton size="small" onClick={onClose}>Read the page again</TerminalButton></div>
        </div>
      </TerminalDialog>
    )
  }

  const names = teamsOf(x)
  const under = underTeam(x)
  const fromTeams = !Kinds.isDirect(x)
  // Part 2 is for a team that gives the access. An owner who cannot change the
  // grant of a member can still take the namespace away from the team.
  const teamPart = readable && names.length > 0 && (locked || (manage && fromTeams))
  const today = fromTeams ? 'team' : x.access
  const value = pick || today
  const changedPick = value !== today
  const noun = nounOf(member)
  const nameOf = (u) => nameFor(people, u)
  // The limits decide which types of posts count. No record: they are not known.
  const rules = record ? Kinds.rulesOf(record) : undefined
  const here = { namespace: x.namespace, username: x.username, rules }
  const leaveFor = (a) => { shut(); ask(a) }

  // A choice that can take types of posts away waits for the limits, so that the
  // window says it before the save (RFC-0039 §6.3). "No access" takes all of it.
  const needsRules = changedPick && readable && ['read', 'write', 'team'].includes(value)
  const waits = needsRules && !record
  const change = choiceChange(value, under, fromTeams ? [] : x.kinds || [])
  const left = facts.item ? afterChange(facts.item, change).access : value === 'none' || value === 'clear' ? '' : value
  const types = changedPick && record && left ? typesMove({ x, item: facts.item, change, rules }) : { lost: [], gained: [] }
  // With no read, the row says only which types the member has now.
  const unread = changedPick && !readable && x.kinds?.length > 0 && !(value === 'write' && !fromTeams)

  const run = async () => {
    if (value === 'none' && under) return leaveFor({ kind: 'none', ...here })
    if (value === 'team' || value === 'clear' || value === 'none') return leaveFor({ kind: 'revoke', ...here, access: x.access, back: value === 'team' })
    setBusy(true); setError(null)
    try { await save({ ...here, access: value }); shut() } catch (e) { setError(e); setBusy(false) }
  }

  const inTeam = (it) => (it.routes || []).some((r) => r.type === 'team' && names.includes(r.team))
  const others = (facts.all || []).filter((it) => it.username !== x.username && inTeam(it)).map((it) => nameOf(it.username))
  const after = [
    afterSentence({ who, ns, item: facts.item, choice: value, under }) || `the console could not read what else gives access here. What you set for this ${noun} replaces what a team gives, all of it, also its types of posts.`,
    kindsWords(who, { lost: [], gained: types.gained }),
    othersSentence(others),
  ].filter(Boolean).join(' ')
  const keep = value === 'team' ? `${teamsWords(names).replace(/^./, (c) => c.toUpperCase())} ${names.length > 1 ? 'do' : 'does'} not give it.`
    : left === 'read' ? `Types of posts go with write access. With read, ${who} adds no posts here.`
    : manage ? 'To keep this, open “Types of posts and limits” and choose the types there.' : 'Only an administrator can give it back.'

  return (
    <TerminalDialog isOpen onClose={onClose} title={`${TITLE} · ${who} in ${ns}`} width="44rem">
      <div className="-mr-3 flex max-h-[calc(100dvh-9rem)] flex-col gap-4 overflow-y-auto pr-3">
        {ns !== fullName && <p className="m-0 break-words text-[13px] text-studio-muted">Namespace: {fullName}</p>}
        <p className="m-0 break-words text-[13px] text-studio-muted">
          Now: {nowSentence(who, rowWords(x, member, kept))}{' '}
          {stale && 'Another person changed it after the page was read. '}
          {mayExplain(seesWhole(x.username), record) && <Link onClick={() => setWhy(true)}>Full explanation</Link>}
        </p>
        {locked ? <p className="m-0 text-[13px] text-studio-text">{lockedOwnerWords(ns, names.length)}</p> : (
          <section className="grid gap-2" aria-label={`Only for this ${noun}, only here`}>
            <h3 className="m-0 text-[13px] font-semibold text-studio-text">Only for this {noun}, only here</h3>
            <fieldset disabled={busy} className="m-0 min-w-0 border-0 p-0">
              <AccessChoice value={value} onChange={(v) => { setPick(v); setError(null) }} choices={choicesOf({ x, today, under, readable, names, item: facts.item, who, ns })} />
            </fieldset>
            {!readable && <p className={`m-0 ${muted}`}>{NO_READ}</p>}
            {unread && <Notice lead={`${who} can lose types of posts.`}>This key cannot show which ones.</Notice>}
            {changedPick && readable && (
              <p className="m-0 break-words text-[13px] text-studio-text" role="status">
                {facts.ready ? <><b className="font-medium">After you save:</b> {after}</> : 'Reading what this changes…'}
                {facts.ready && waits && !failed && ' Reading which types of posts this takes away…'}
              </p>
            )}
            {waits && failed && <Notice lead="The console could not read the limits of this namespace.">So it cannot say which types of posts {who} can lose, and you cannot save this choice now. <Link onClick={again}>Read the limits again</Link></Notice>}
            {types.lost.length > 0 && <Notice lead={kindsWords(who, { lost: types.lost, gained: [] })}>{keep}</Notice>}
            <RefusalNotice error={error} />
            {manage && readable && onMore && <div className="text-[13px]"><Link onClick={() => { onClose(); onMore() }}>Types of posts and limits</Link></div>}
          </section>
        )}
        <div className="flex justify-end gap-2">
          <TerminalButton size="small" variant="ghost" onClick={onClose}>Cancel</TerminalButton>
          {!locked && <TerminalButton size="small" disabled={busy || !changedPick || !facts.ready || waits} onClick={run}>{busy ? 'Saving…' : `Save for this ${noun}`}</TerminalButton>}
        </div>
        {teamPart && names.map((t) => (
          <section key={t} className="grid gap-2 border-t border-studio-rule pt-4" aria-label={`The team “${t}”`}>
            <h3 className="m-0 break-words text-[13px] font-semibold text-studio-text">{fromTeams ? `The team “${t}” gives this access` : `The team “${t}” has access here`}</h3>
            <div className="bg-studio-card">
              {canTake(t) && (
                <TeamAction name={`Take ${who} out of the team`} what={leaveWords({ who, member, team: t, items: facts.seat })} ok="Take out…"
                  label={`Take ${who} out of the team ${t}`} onClick={() => leaveFor({ kind: 'seat', team: t, username: x.username })} />
              )}
              <TeamAction name={`Stop sharing ${ns} with the team`} what={stopWords({ team: t, items: record || failed ? facts.all : undefined, nameOf, rules })} ok="Stop sharing…"
                label={`Stop sharing ${ns} with the team ${t}`} onClick={() => leaveFor({ kind: 'team-grant', team: t, namespace: x.namespace, rules })} />
            </div>
          </section>
        ))}
      </div>
      {why && <WhyWindow x={x} who={who} ns={fullName} kept={kept} whole={seesWhole(x.username)} onSelectNamespace={(id) => { onClose(); onSelectNamespace?.(id) }} onClose={() => setWhy(false)} />}
    </TerminalDialog>
  )
}
