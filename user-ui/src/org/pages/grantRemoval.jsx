// grantRemoval.jsx — the ways to take access away from a row of the Grants
// page, and the confirmation of each. A confirmation says what the seat has
// AFTER the change, read from the access view of the directory (RFC-0039 §6.3
// Routes), so a confirm never ends in a row that silently stays:
//
//   none        a direct none for this seat and namespace only
//   revoke      the direct grant goes; the seat falls back to what is left
//   ended       the same, for a seat that ended: it takes no access away
//   team-grant  the grant of a team on a namespace goes, for every seat in it
//   seat        a seat leaves a team, for every namespace that the team grants
//
// The rows open them from one window, "Change access" (changeAccess.jsx).
//
// The directory decides each change (rule 8: under a team grant only an
// administrator with manage, or the operator; an owner needs "own" to remove a
// team grant on its own namespace). This file reads and words; it grants nothing.
import { useState, useCallback } from 'react'
import { TerminalButton, TerminalDialogConfirmation } from '@quantumwake/terminal-ux-components'
import { holds } from '../../lib/caps'
import { api, session } from '../../api'
import { invalidate } from '../../lib/cache'
import { isDirect } from '../../lib/allowedKinds'
import { resultWords, afterChange, stateWords, noneItem, keptRoutes } from '../../lib/teamGrants'
import { errText } from '../../ui/bits'

// readView: every row of the access view of a namespace (all pages), or the
// one row of one seat. A seat with no row gets null. A list that does not end is
// an error: the words must not count a part of it as all of it.
export async function readView(namespace, username = '') {
  const items = []
  let cursor = ''
  for (let page = 0; page < 50; page++) {
    const out = await api.namespaceAccess(namespace, cursor, username)
    items.push(...(out.items || []))
    if (!out.next) return username ? items.find((it) => it.username === username) || null : items
    cursor = out.next
  }
  throw new Error('the list of members is too long to read')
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
async function noneRevokeWords(name, namespace, username, kept, rules) {
  const rows = ((await api.grants(namespace, username)).grants || []).filter((g) => g.username === username && g.namespace === namespace)
  const known = kept?.(username, namespace)
  const words = resultWords(name, noneItem(rows, known || []), { type: 'revoke' }, rules)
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

// revokeChoice: which choice of the window took the member's own grant away.
function revokeChoice(a) {
  if (a.back) return 'Same as the team'
  return a.access === 'none' ? 'Nothing set' : 'No access'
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
      const result = resultWords(name, await readView(a.namespace, a.username), { type: 'none' }, a.rules)
      return {
        title: `No access for ${name} here`, ok: 'Save “No access”', look: 'danger',
        content: <Body lead={`Give ${name} no access to ${nsName(a.namespace)}? This is set for this member and this namespace only. Other members keep what they have.`} tail={result} />,
        run: () => api.addGrant(a.username, a.namespace, 'none'),
        done: `${name} has no access to ${nsName(a.namespace)}`,
        after: async () => `Saved only for ${name}. ${stateWords(name, await readView(a.namespace, a.username))}`,
      }
    }
    if (a.kind === 'ended') {
      return {
        title: `Remove what is set for ${name} here`, ok: 'Remove', look: 'danger',
        content: <Body lead={`Remove what is set for ${name} in ${nsName(a.namespace)}? Its seat ended, so it has no access now, and this takes no access away.`} />,
        run: () => api.revokeGrant(a.username, a.namespace),
        done: `what was set for ${name} in ${nsName(a.namespace)} is removed`,
        after: async () => `Nothing is set for ${name} here now.`,
      }
    }
    if (a.kind === 'revoke') {
      const gone = a.access === 'none' ? await noneRevokeWords(name, a.namespace, a.username, kept, a.rules) : null
      const result = gone ? gone.words : resultWords(name, await readView(a.namespace, a.username), { type: 'revoke' }, a.rules)
      // `back`: the person chose "Same as the team" in the window, so the words say that.
      const lead = a.back
        ? `Remove the access that is set for ${name}, so that what the team gives counts again? Tokens already issued keep the old access until they expire (15 minutes at most).`
        : a.access === 'none'
        ? `Revoke the no-access grant of ${name}? The grant stops hiding what teams give.`
        : `Revoke the ${a.access} access of ${name}? Tokens already issued keep it until they expire (15 minutes at most).`
      // The words of the choice that the person saved in the window.
      const choice = revokeChoice(a)
      return { title: `${choice} for ${name} here`, ok: `Save “${choice}”`, look: choice === 'No access' ? 'danger' : 'primary', content: <Body lead={lead} tail={result} />, run: () => api.revokeGrant(a.username, a.namespace), done: gone ? revokedNoneWords(name, nsName(a.namespace), gone.teams, gone.kept) : `${a.access} access of ${name} on ${nsName(a.namespace)} revoked`, after: async () => `${name} no longer has a direct grant here. ${stateWords(name, await readView(a.namespace, a.username))}` }
    }
    if (a.kind === 'team-grant') {
      const members = (await readView(a.namespace)).filter((it) => (it.routes || []).some((r) => r.type === 'team' && r.team === a.team))
      const change = { type: 'team', team: a.team }
      const rows = members.map((it) => resultWords(who(it.username), it, change, a.rules))
      const loses = members.filter((it) => ['read', 'write'].includes(it.effective?.access) && !afterChange(it, change).access).length
      const lead = members.length
        ? `Stop sharing ${nsName(a.namespace)} with the team ${a.team}? It ends for ${plural(members.length, 'member', 'members')} of the team.`
        : `Stop sharing ${nsName(a.namespace)} with the team ${a.team}? No member has access through this team now.`
      return {
        title: `Stop sharing ${nsName(a.namespace)} with the team ${a.team}`, ok: 'Stop sharing', look: 'danger',
        content: <Body lead={lead} rows={rows} tail={members.length ? `${plural(loses, 'member', 'members')} lose${loses === 1 ? 's' : ''} access.` : ''} />,
        run: () => api.removeTeamGrant(a.team, a.namespace),
        done: `team ${a.team} lost its access to ${nsName(a.namespace)}`,
        after: async () => `Team ${a.team} no longer gives access on ${nsName(a.namespace)}.${members.length ? ` ${plural(loses, 'member', 'members')} lost access.` : ''}`,
      }
    }
    const grants = (teams || []).find((t) => t.name === a.team)?.grants || []
    const rows = await Promise.all(grants.map(async (g) => `${nsName(g.namespace)}: ${resultWords(name, await readView(g.namespace, a.username), { type: 'team', team: a.team }) || `${name} has no access there now.`}`))
    return {
      title: `Take ${name} out of the team ${a.team}`, ok: 'Take out of the team', look: 'danger',
      content: <Body lead={`Take ${name} out of the team ${a.team}? This changes every namespace that the team has access to.`} rows={rows} tail={rows.length ? '' : `The team has access to no namespace, so nothing else changes.`} />,
      run: () => api.removeTeamSeat(a.team, a.username),
      done: `${name} left team ${a.team}`,
      after: async () => `${name} left team ${a.team}.`,
    }
  }, [who, nsName, teams, kept])

  const ask = useCallback(async (a) => {
    setNotice('')
    try { setConfirm({ ...(await build(a)), rowKey: a.rowKey }) } catch (e) {
      const line = `Nothing changed. The console could not read the access first: ${errText(e)}`
      log(line); setNotice(line)
    }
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
    } catch (e) {
      // Not found: another person took it away first, so the page is old.
      const gone = e.status === 404
      if (gone) changed()
      const reason = gone ? 'this is not there any more. Another person changed it after the page was read. The page is read again.' : errText(e)
      log(`${c.title}: not changed: ${gone ? errText(e) : reason}`); setNotice(`Not changed: ${reason}`)
    }
  }

  // save: read or write for this member only, from the window "Change access",
  // which said the result before the click. It throws when the directory refuses,
  // so the window stays open with the reason.
  const save = useCallback(async ({ username, namespace, access, rowKey }) => {
    setNotice('')
    const name = who(username)
    const done = `${name} can ${access === 'write' ? 'read and write' : 'read'} ${nsName(namespace)}`
    onRun(rowKey)
    await api.addGrant(username, namespace, access)
    log(done); changed()
    let line
    try { line = `Saved only for ${name}. ${stateWords(name, await readView(namespace, username))}` } catch { line = `${done}.` }
    setNotice(line)
    onDone(rowKey, line)
  }, [who, nsName, log, onRun, onDone])

  const dialog = (
    <TerminalDialogConfirmation isOpen={!!confirm} onClose={() => setConfirm(null)} title={confirm?.title} content={confirm?.content}
      acceptLabel={confirm?.ok || 'Save'} acceptVariant={confirm?.look}
      onCancel={() => setConfirm(null)} onAccept={accept} />
  )
  return { ask, save, dialog, notice, dismiss: () => setNotice('') }
}

// The owner of a namespace, with "own", may remove a team grant on it (rule 8
// keeps the rest for an administrator). `meta` is the record of the namespace.
export function ownsNamespace(meta) {
  return holds(session.claims(), 'own') && !!meta?.owner_membership_id && meta.owner_membership_id === session.claims().membership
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

// NO_READ: a key without read (a manage-only administrator key passes the team
// door, teamDoorCap) cannot read the access views, so no removal can show its
// result first. Its removal buttons are not offered, and this line says why.
export const NO_READ = 'This key has no read, so the console cannot show what a removal changes. Use a key with read, or statefs on the command line.'
