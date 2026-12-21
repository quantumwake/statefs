// team.jsx: what one team shows when its row is open on the Teams page
// (RFC-0039): one line of facts and its actions, then its seats and its
// grants, one row each. Every seat in the team has each of its grants, unless
// the seat has a grant of its own on that namespace (a direct grant replaces
// the team's, whole). An administrator with "manage" changes a team; any other
// seat only reads its own teams. The windows that change it are in
// dialogs/TeamDialogs.jsx.
import { useRef, useState } from 'react'
import { TerminalButton, TerminalDialogConfirmation, ListRow, ListRows, PersonBadge, initialsOf } from '@quantumwake/terminal-ux-components'
import { Plus, UserPlus, Network, Database, Pencil, X } from 'lucide-react'
import { api, session } from '../../api'
import { NamespaceRow, Tag, Empty, Section, nsLabel, errText, fmtDay } from '../../ui/bits'
import { nameFor, personName } from '../../lib/people'
import { rulesOf } from '../../lib/allowedKinds'
import { teamHeadline } from '../../lib/teamGrants'
import { teamsChanged } from '../dialogs/TeamDialogs'
import { GrantKinds } from './allowedKinds'
import { useNamespaceMetas } from './inspect'

// After the team is deleted, its inspector is gone. Focus goes to the New team button of the
// page, or else to the first heading.
function focusAfterDelete() {
  const target = [...document.querySelectorAll('button')].find((b) => b.textContent.trim() === 'New team') || document.querySelector('h1, h2')
  if (!target) return
  if (!target.hasAttribute('tabindex') && !/^(BUTTON|A|INPUT)$/.test(target.tagName)) target.setAttribute('tabindex', '-1')
  target.focus()
}

const KIND_WORD = { person: 'Person', agent: 'Agent', service: 'Service' }

// TeamDetails: `team` is a row of GET /api/v1/tenant/teams.
export function TeamDetails({ team, people, onSelect, onClear = () => {}, onDialog, onShowNamespaces, onShowGraph, log }) {
  const [confirm, setConfirm] = useState(null) // { kind: 'team' | 'seat' | 'grant', ... }
  const heading = useRef(null)
  const manage = session.canSetKinds()
  const seats = team.seats || []
  const grants = team.grants || []
  const metas = useNamespaceMetas(grants.map((g) => g.namespace))
  const nameOf = (u) => nameFor(people, u)
  const open = (u) => { const m = people.find((x) => x.username === u); if (m) onSelect(m.id ? { type: 'member', id: m.id } : { type: 'person', id: u }) }
  // act runs one change. It answers true when the directory accepted it.
  const act = async (fn, done) => {
    setConfirm(null)
    try { await fn(); log(done); teamsChanged(); return true } catch (e) { log(`${done} failed: ${errText(e)}`); return false }
  }
  // The button that opened a confirmation is gone once the change is made, so keyboard focus
  // would fall to the page. It moves to the name of the team, which stays.
  const keepFocus = (done) => { if (done) heading.current?.focus(); return done }
  const labelOf = (ns) => nsLabel(metas[ns] || { namespace: ns })
  const words = {
    team: ['Delete the team', `Delete ${team.name}? Its ${seats.length} seat${seats.length === 1 ? '' : 's'} stay in the organization. Its grants end. A seat keeps any grant of its own. Tokens already issued keep their access until they expire (15 minutes at most).`],
    seat: ['Remove the seat', `Remove ${confirm?.username ? nameOf(confirm.username) : ''} from ${team.name}? The seat loses what this team gives it, unless another team or its own grant gives the same.`],
    grant: ['Remove the grant', `Remove the access of ${team.name} to ${confirm?.namespace ? labelOf(confirm.namespace) : ''}? Its seats lose it, unless another team or their own grant gives it.`],
  }
  const [title, content] = words[confirm?.kind || 'team']
  const run = () => ({
    team: async () => { if (await act(() => api.removeTeam(team.name), `team ${team.name} deleted`)) { onClear(); focusAfterDelete() } },
    seat: async () => keepFocus(await act(() => api.removeTeamSeat(team.name, confirm.username), `${nameOf(confirm.username)} left team ${team.name}`)),
    grant: async () => keepFocus(await act(() => api.removeTeamGrant(team.name, confirm.namespace), `team ${team.name} lost its access to ${labelOf(confirm.namespace)}`)),
  })[confirm.kind]()
  const seatRow = (u) => {
    const m = people.find((x) => x.username === u)
    const name = m ? personName(m) : u
    return (
      <ListRow key={u} dense leading={<PersonBadge glyph={initialsOf(name)} size={28} />} title={name}
        subtitle={[KIND_WORD[m?.kind], m && name !== u && u].filter(Boolean).join(' · ')}
        onClick={() => open(u)}
        trailing={manage && u !== session.username() && <TerminalButton size="small" variant="ghost" icon={<X className="h-4 w-4" />} aria-label={`Remove ${name}`} title="Remove from the team" onClick={() => setConfirm({ kind: 'seat', username: u })} />} />
    )
  }
  const grantRow = (g) => (
    <NamespaceRow key={g.namespace} n={metas[g.namespace] || { namespace: g.namespace }}
      meta={(
        <span className="grid justify-items-end gap-0.5">
          <Tag tone={g.access === 'write' ? 'warn' : 'dim'}>{g.access === 'write' ? 'Write' : 'Read'}</Tag>
          <GrantKinds kinds={g.kinds} rules={metas[g.namespace] && rulesOf(metas[g.namespace])} />
        </span>
      )}
      onClick={() => onSelect({ type: 'namespace', id: g.namespace })}
      trailing={manage && (
        <span className="flex gap-1">
          <TerminalButton size="small" variant="ghost" icon={<Pencil className="h-4 w-4" />} aria-label={`Change the access to ${labelOf(g.namespace)}`} title="Change the access" onClick={() => onDialog('teamGrant', { team: team.name, namespace: g.namespace, label: labelOf(g.namespace) })} />
          <TerminalButton size="small" variant="ghost" icon={<X className="h-4 w-4" />} aria-label={`Remove the access to ${labelOf(g.namespace)}`} title="Remove the access" onClick={() => setConfirm({ kind: 'grant', namespace: g.namespace })} />
        </span>
      )} />
  )
  return (
    <div className="flex flex-col gap-4">
      {/* The name of the team. It stays when a seat or a grant goes, so keyboard focus rests
          on it; the ring shows where focus is. */}
      <h3 ref={heading} tabIndex={-1} className="m-0 w-fit rounded text-sm font-semibold text-studio-text outline-none focus:ring-2 focus:ring-studio-link">{team.name}</h3>
      <p className="m-0 text-[13px] text-studio-muted max-sm:hidden">{teamHeadline(team, fmtDay(team.created_at))}</p>
      <div className="flex flex-wrap gap-2">
        {manage && <TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={() => onDialog('teamGrant', { team: team.name })}>Give access</TerminalButton>}
        {manage && <TerminalButton size="small" variant="secondary" icon={<UserPlus className="h-4 w-4" />} onClick={() => onDialog('teamSeat', { team: team.name })}>Add seats</TerminalButton>}
        <TerminalButton size="small" variant="ghost" icon={<Database className="h-4 w-4" />} onClick={() => onShowNamespaces(team.name)}>Show namespaces</TerminalButton>
        <TerminalButton size="small" variant="ghost" icon={<Network className="h-4 w-4" />} onClick={() => onShowGraph(team.name)}>Show in graph</TerminalButton>
        {manage && <TerminalButton size="small" variant="ghost" onClick={() => onDialog('team', { team: team.name })}>Rename</TerminalButton>}
      </div>
      <Section title="Seats" count={seats.length}>
        {seats.length === 0 ? <Empty plain title="No seats yet">Add the seats that share this team's grants.</Empty> : <ListRows label="Seats" gap={6}>{seats.map(seatRow)}</ListRows>}
      </Section>
      <Section title="Namespaces" count={grants.length}>
        {grants.length === 0 ? <Empty plain title="No grants yet">Give this team read or write on a namespace.</Empty> : <ListRows label="Grants" gap={6}>{grants.map(grantRow)}</ListRows>}
      </Section>
      {manage && <div className="flex justify-end border-t border-studio-rule pt-3"><TerminalButton size="small" variant="danger-quiet" onClick={() => setConfirm({ kind: 'team' })}>Delete the team</TerminalButton></div>}
      <TerminalDialogConfirmation isOpen={!!confirm} onClose={() => setConfirm(null)} title={title} content={content} onCancel={() => setConfirm(null)} onAccept={run} />
    </div>
  )
}
