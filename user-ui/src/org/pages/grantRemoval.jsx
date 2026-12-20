// grantRemoval.jsx — the ways to take access away from a row of the Grants
// page, and the confirmation of each. A confirmation says what the seat has
// AFTER the change, read from the access view of the directory (RFC-0039 §6.3
// Routes), so a confirm never ends in a row that silently stays:
//
//   none        a direct none for this seat and namespace only
//   revoke      the direct grant goes; the seat falls back to what is left
//   team-grant  the grant of a team on a namespace goes, for every seat in it
//   seat        a seat leaves a team, for every namespace that the team grants
//
// The directory decides each change (rule 8: under a team grant only an
// administrator with manage, or the operator; an owner needs "own" to remove a
// team grant on its own namespace). This file reads and words; it grants nothing.
import { useState, useCallback } from 'react'
import { TerminalButton, TerminalDialogConfirmation } from '@quantumwake/terminal-ux-components'
import { api, session } from '../../api'
import { invalidate } from '../../lib/cache'
import { isDirect } from '../../lib/allowedKinds'
import { resultWords, afterChange, stateWords, mayChange, mayRevoke, underTeam, noneItem, keptRoutes, LOCKED, lockedOwnerWords } from '../../lib/teamGrants'
import { errText } from '../../ui/bits'

// readView: every row of the access view of a namespace (all pages), or the
// one row of one seat. A seat with no row gets null.
export async function readView(namespace, username = '') {
  const items = []
  let cursor = ''
  for (let page = 0; page < 50; page++) {
    const out = await api.namespaceAccess(namespace, cursor, username)
    items.push(...(out.items || []))
    if (!out.next) break
    cursor = out.next
  }
  return username ? items.find((it) => it.username === username) || null : items
}

// changed: read again what a removal changes: the grants, the access views,
// the teams and the graph.
export const changed = () => ['grants', 'access', 'teams', 'graph'].forEach((k) => invalidate(k))

const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`
const List = ({ rows }) => <ul className="mt-2 list-disc pl-5">{rows.map((r) => <li key={r}>{r}</li>)}</ul>
const Body = ({ lead, rows = [], tail }) => (
  <div className="flex flex-col gap-1">
    <p>{lead}</p>
    {rows.length > 0 && <List rows={rows} />}
    {tail && <p className={`mt-2 ${tail.includes('more than now') ? 'font-semibold text-studio-danger' : ''}`}>{tail}</p>}
  </div>
)

// keptFor: the `kept` of useGrantRemoval, for a screen that knows the members
// and the records of the namespaces (`metaOf(id)`).
export const keptFor = (members, metaOf) => (username, namespace) => keptRoutes((members || []).find((m) => m.username === username), metaOf(namespace), members)

// noneRevokeWords: what the revoke of a direct none gives back. The access
// views do not list a seat with a direct none (it reaches nothing), so the
// words come from the grants list: the team rows of the seat. `kept` gives the
// routes that a none never replaces (administrator, owner, open namespace,
// sponsor) when the screen knows them (keptFor). What it cannot know, it says.
async function noneRevokeWords(name, namespace, username, kept) {
  const rows = ((await api.grants(namespace, username)).grants || []).filter((g) => g.username === username && g.namespace === namespace)
  const known = kept?.(username, namespace)
  const words = resultWords(name, noneItem(rows, known || []), { type: 'revoke' })
  // The teams that give access again once the none is gone (a team row that says none gives nothing).
  const teams = [...new Set(rows.filter((g) => !isDirect(g) && ['read', 'write'].includes(g.access)).map((g) => g.source))].sort()
  return { words: known ? words : `${words} Ownership, administrator rights and sponsorship are not counted here: this list does not show them.`, teams, kept: known || [] }
}

// revokedNoneWords: the log line for the revoke of a direct none: whose grant,
// where, and what applies now: the teams that give access again, or none. A
// seat that keeps a route that the list cannot show (ownership and the like) is
// not told "no access".
export function revokedNoneWords(name, ns, teams, kept = []) {
  const lead = `${name}'s no-access grant on ${ns} is removed`
  if (teams.length) return `${lead}; ${teams.length === 1 ? 'team' : 'teams'} ${teams.join(', ')} applies again`
  return kept.length ? lead : `${lead}; ${name} has no access there now`
}

// useGrantRemoval: ask(action) reads the access view, then opens the
// confirmation. `who(username)` and `nsName(id)` give the words; `teams` is
// the list of teams (a seat that leaves one needs the namespaces it grants).
// `kept(username, namespace)` (optional, see keptFor) names the routes that a
// direct none does not replace, for the revoke of a none.
// `onRun(rowKey)` is called just before the change is sent, `onDone(rowKey, line)`
// after it, with the line that says what the seat has now.
export function useGrantRemoval({ who, nsName, teams, kept, log, onRun = () => {}, onDone = () => {} }) {
  const [confirm, setConfirm] = useState(null)
  const [notice, setNotice] = useState('')

  const build = useCallback(async (a) => {
    const name = a.username ? who(a.username) : ''
    if (a.kind === 'none') {
      const result = resultWords(name, await readView(a.namespace, a.username), { type: 'none' })
      return {
        title: `No access for ${name} here`,
        content: <Body lead={`Give ${name} no access to ${nsName(a.namespace)}? This is a direct grant of none, for this seat and this namespace only. Other seats keep what they have.`} tail={result} />,
        run: () => api.addGrant(a.username, a.namespace, 'none'),
        done: `${name} has no access to ${nsName(a.namespace)}`,
        after: async () => `${name} now has a direct no-access grant here. ${stateWords(name, await readView(a.namespace, a.username))}`,
      }
    }
    if (a.kind === 'revoke') {
      const gone = a.access === 'none' ? await noneRevokeWords(name, a.namespace, a.username, kept) : null
      const result = gone ? gone.words : resultWords(name, await readView(a.namespace, a.username), { type: 'revoke' })
      const lead = a.access === 'none'
        ? `Revoke the no-access grant of ${name}? The grant stops hiding what teams give.`
        : `Revoke the ${a.access} access of ${name}? Tokens already issued keep it until they expire (15 minutes at most).`
      return { title: 'Revoke grant', content: <Body lead={lead} tail={result} />, run: () => api.revokeGrant(a.username, a.namespace), done: gone ? revokedNoneWords(name, nsName(a.namespace), gone.teams, gone.kept) : `${a.access} access of ${name} on ${nsName(a.namespace)} revoked`, after: async () => `${name} no longer has a direct grant here. ${stateWords(name, await readView(a.namespace, a.username))}` }
    }
    if (a.kind === 'team-grant') {
      const members = (await readView(a.namespace)).filter((it) => (it.routes || []).some((r) => r.type === 'team' && r.team === a.team))
      const change = { type: 'team', team: a.team }
      const rows = members.map((it) => resultWords(who(it.username), it, change))
      const loses = members.filter((it) => ['read', 'write'].includes(it.effective?.access) && !afterChange(it, change).access).length
      const lead = members.length
        ? `Remove the grant of team ${a.team} on ${nsName(a.namespace)}? It ends for ${plural(members.length, 'seat', 'seats')} in the team.`
        : `Remove the grant of team ${a.team} on ${nsName(a.namespace)}? No seat reaches the namespace through this team now.`
      return {
        title: `Remove the grant of team ${a.team} on ${nsName(a.namespace)}`,
        content: <Body lead={lead} rows={rows} tail={members.length ? `${plural(loses, 'seat', 'seats')} lose${loses === 1 ? 's' : ''} access.` : ''} />,
        run: () => api.removeTeamGrant(a.team, a.namespace),
        done: `team ${a.team} lost its access to ${nsName(a.namespace)}`,
        after: async () => `Team ${a.team} no longer gives access on ${nsName(a.namespace)}.${members.length ? ` ${plural(loses, 'seat', 'seats')} lost access.` : ''}`,
      }
    }
    const grants = (teams || []).find((t) => t.name === a.team)?.grants || []
    const rows = await Promise.all(grants.map(async (g) => `${nsName(g.namespace)}: ${resultWords(name, await readView(g.namespace, a.username), { type: 'team', team: a.team }) || `${name} has no access there now.`}`))
    return {
      title: `Remove ${name} from team ${a.team}`,
      content: <Body lead={`Remove ${name} from team ${a.team}? This changes every namespace that the team grants.`} rows={rows} tail={rows.length ? '' : `Team ${a.team} grants no namespace, so nothing else changes.`} />,
      run: () => api.removeTeamSeat(a.team, a.username),
      done: `${name} left team ${a.team}`,
      after: async () => `${name} left team ${a.team}.`,
    }
  }, [who, nsName, teams, kept])

  const ask = useCallback(async (a) => {
    setNotice('')
    try { setConfirm({ ...(await build(a)), rowKey: a.rowKey }) } catch (e) { log(`could not read the access first, so nothing changed: ${errText(e)}`) }
  }, [build, log])

  const accept = async () => {
    const c = confirm
    setConfirm(null)
    try {
      onRun(c.rowKey)
      await c.run(); log(c.done); changed()
      let line
      try { line = await c.after() } catch { line = `${c.done}.` }
      setNotice(line)
      onDone(c.rowKey, line)
    } catch (e) { log(`${c.done} failed: ${errText(e)}`); setNotice(`${c.done} failed: ${errText(e)}`) }
  }

  const dialog = (
    <TerminalDialogConfirmation isOpen={!!confirm} onClose={() => setConfirm(null)} title={confirm?.title} content={confirm?.content}
      onCancel={() => setConfirm(null)} onAccept={accept} />
  )
  return { ask, dialog, notice, dismiss: () => setNotice('') }
}

// The owner of a namespace, with "own", may remove a team grant on it (rule 8
// keeps the rest for an administrator). `meta` is the record of the namespace.
export function ownsNamespace(meta) {
  const caps = session.claims().caps
  const ownCap = !Array.isArray(caps) || caps.includes('own') || caps.includes('manage')
  return ownCap && !!meta?.owner_membership_id && meta.owner_membership_id === session.claims().membership
}

// teamsOf: the teams that a row has: the ones that give it, or the ones that a
// direct grant replaces.
export const teamsOf = (x) => (isDirect(x) ? x.replaces : x.teams) || []

// RemovalNotice: the line that stays after a change, until the next action or
// Dismiss. `sticky` keeps it in view while the page scrolls to the row.
export function RemovalNotice({ removal, sticky = false }) {
  if (!removal.notice) return null
  return (
    <div role="status" className={`${sticky ? 'sticky top-0 z-10 ' : ''}flex items-start justify-between gap-3 border border-studio-rule bg-studio-card px-4 py-2 text-[13px] text-studio-text`}>
      <span>{removal.notice}</span>
      <TerminalButton size="small" variant="ghost" onClick={removal.dismiss}>Dismiss</TerminalButton>
    </div>
  )
}

// RowActions: what a row offers. Every way to take access away is here, each
// saying what it does (RFC-0039 rule 8):
//  - an administrator with manage: on a row from teams, "No access for <seat>
//    here" first, then Change, then for each team its grant and the seat's place
//    in it; on a direct row over a team grant, Revoke and "No access"; on any
//    other direct row, Revoke.
//  - an owner without manage: a row that a team reaches is locked, but the owner
//    can remove the team grant on its own namespace, for the whole team.
//  - anyone else: the locked words, or Change and Revoke on a pair no team reaches.
//
// The two team buttons ("Remove the grant of team T", "Remove X from team T")
// show for `manage` = session.canSetKinds(): an administrator whose credential
// holds manage. The team door admits exactly that caller on manage alone:
// teamDoorCap (cluster/pkg/api/identity.go:392-398) answers manage for an
// administrator with manage, and read for every other caller. The door does not
// need read for it, so the buttons are right for a key that holds manage only.
// The confirmation still reads the access view first, which needs read
// (cluster/pkg/api/access.go:239, :292): for such a key it says that nothing changed.
// NO_READ: a key without read (a manage-only administrator key passes the team
// door, teamDoorCap) cannot read the access views, so no removal can show its
// result first. Its removal buttons are not offered, and this line says why.
export const NO_READ = 'This key has no read, so the console cannot show what a removal changes. Use a key with read, or statefs on the command line.'

export function RowActions({ x, manage, owner, ns, who, teams, self, canLeave, onChange, ask, readable = session.canRead() }) {
  const here = { namespace: x.namespace, username: x.username }
  if (!readable) {
    return (
      <div className="flex flex-col gap-2">
        {onChange && mayChange(x, manage) && <div className="flex flex-wrap gap-2"><TerminalButton size="small" onClick={onChange}>Change</TerminalButton></div>}
        <span className="text-xs text-studio-faint">{NO_READ}</span>
      </div>
    )
  }
  const noAccess = x.access !== 'none' && underTeam(x)
  const fromTeams = !isDirect(x)
  const teamButtons = (names, leave) => names.flatMap((t) => [
    <TerminalButton key={'g' + t} size="small" variant="ghost" onClick={() => ask({ kind: 'team-grant', team: t, namespace: x.namespace })}>{`Remove the grant of team ${t} on ${ns}`}</TerminalButton>,
    leave && !self && canLeave(t) && <TerminalButton key={'m' + t} size="small" variant="ghost" onClick={() => ask({ kind: 'seat', team: t, username: x.username })}>{`Remove ${who} from team ${t}`}</TerminalButton>,
  ])
  if (!mayChange(x, manage)) {
    if (!owner) return <span className="text-xs text-studio-faint">{LOCKED}</span>
    return (
      <div className="flex flex-col gap-2">
        <span className="text-xs text-studio-faint">{lockedOwnerWords(ns, teams.length)}</span>
        <div className="flex flex-wrap gap-2">{teamButtons(teams, false)}</div>
      </div>
    )
  }
  return (
    <div className="flex flex-wrap gap-2">
      {manage && fromTeams && <TerminalButton size="small" onClick={() => ask({ kind: 'none', ...here })}>{`No access for ${who} here`}</TerminalButton>}
      {onChange && <TerminalButton size="small" variant={manage && fromTeams ? 'ghost' : undefined} onClick={onChange}>Change</TerminalButton>}
      {mayRevoke(x, manage) && <TerminalButton size="small" variant="ghost" onClick={() => ask({ kind: 'revoke', ...here, access: x.access })}>Revoke</TerminalButton>}
      {manage && !fromTeams && noAccess && <TerminalButton size="small" variant="ghost" onClick={() => ask({ kind: 'none', ...here })}>{`No access for ${who} here`}</TerminalButton>}
      {manage && fromTeams && teamButtons(teams, true)}
    </div>
  )
}
