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
import { TerminalDialogConfirmation } from '@quantumwake/terminal-ux-components'
import { api } from '../../api'
import { invalidate } from '../../lib/cache'
import { resultWords, afterChange, stateWords } from '../../lib/teamGrants'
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

// useGrantRemoval: ask(action) reads the access view, then opens the
// confirmation. `who(username)` and `nsName(id)` give the words; `teams` is
// the list of teams (a seat that leaves one needs the namespaces it grants).
export function useGrantRemoval({ who, nsName, teams, log, onDone = () => {} }) {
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
      const view = await readView(a.namespace, a.username)
      const result = resultWords(name, view, { type: 'revoke' })
      const lead = a.access === 'none'
        ? `Revoke the no-access grant of ${name}? The grant stops hiding what teams give.`
        : `Revoke ${name}'s ${a.access} access? Tokens already issued keep it until they expire (15 minutes at most).`
      return { title: 'Revoke grant', content: <Body lead={lead} tail={result} />, run: () => api.revokeGrant(a.username, a.namespace), done: `${name}'s ${a.access} on ${nsName(a.namespace)} revoked`, after: async () => `${name} no longer has a direct grant here. ${stateWords(name, await readView(a.namespace, a.username))}` }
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
        title: `Remove team ${a.team}'s grant on ${nsName(a.namespace)}`,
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
  }, [who, nsName, teams])

  const ask = useCallback(async (a) => {
    setNotice('')
    try { setConfirm({ ...(await build(a)), rowKey: a.rowKey }) } catch (e) { log(`could not read the access first, so nothing changed: ${errText(e)}`) }
  }, [build, log])

  const accept = async () => {
    const c = confirm
    setConfirm(null)
    try {
      await c.run(); log(c.done); changed()
      try { setNotice(await c.after()) } catch { setNotice(`${c.done}.`) }
      onDone(c.rowKey)
    } catch (e) { log(`${c.done} failed: ${errText(e)}`); setNotice(`${c.done} failed: ${errText(e)}`) }
  }

  const dialog = (
    <TerminalDialogConfirmation isOpen={!!confirm} onClose={() => setConfirm(null)} title={confirm?.title} content={confirm?.content}
      onCancel={() => setConfirm(null)} onAccept={accept} />
  )
  return { ask, dialog, notice, dismiss: () => setNotice('') }
}
