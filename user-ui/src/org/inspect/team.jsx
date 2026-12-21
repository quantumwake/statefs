// team.jsx: what one team shows when its row is open on the Teams page
// (RFC-0039): one line of facts and its actions, then its seats and its
// namespaces, one row each, with one button that says what it does. Every seat in the team has each of its grants, unless
// the seat has a grant of its own on that namespace (a direct grant replaces
// the team's, whole). An administrator with "manage" changes a team; any other
// seat only reads its own teams. The windows that change it are in
// dialogs/TeamDialogs.jsx.
import { useState } from 'react'
import { TerminalButton, TerminalDialogConfirmation, ListRow, ListRows, PersonBadge, initialsOf } from '@quantumwake/terminal-ux-components'
import { Plus, UserPlus } from 'lucide-react'
import { api, session } from '../../api'
import { NamespaceRow, Tag, Empty, Link, Section, nsLabel, errText, fmtDay } from '../../ui/bits'
import { nameFor, personName } from '../../lib/people'
import { rulesOf } from '../../lib/allowedKinds'
import { teamHeadline } from '../../lib/teamGrants'
import { focusRow } from '../../lib/openRows'
import { liveTeam } from '../../lib/seated'
import { LongList } from '../../ui/LongList'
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
export function TeamDetails({ team, people, onSelect, onClear = () => {}, onDialog, onShowGraph, log }) {
  const [confirm, setConfirm] = useState(null) // { kind: 'team' | 'seat', username }
  const manage = session.canSetKinds()
  const seats = team.seats || []
  const live = liveTeam(team, people).seats.length // a seat that ended is in the list, and no number counts it
  const grants = team.grants || []
  const metas = useNamespaceMetas(grants.map((g) => g.namespace))
  const nameOf = (u) => nameFor(people, u)
  const open = (u) => { const m = people.find((x) => x.username === u); if (m) onSelect(m.id ? { type: 'member', id: m.id } : { type: 'person', id: u }) }
  // act runs one change. It answers true when the directory accepted it.
  const act = async (fn, done) => {
    setConfirm(null)
    try { await fn(); log(done); teamsChanged(); return true } catch (e) { log(`${done} failed: ${errText(e)}`); return false }
  }
  const labelOf = (ns) => nsLabel(metas[ns] || { namespace: ns })
  const words = {
    team: ['Delete the team', `Delete ${team.name}? Its ${live === 1 ? 'member stays' : `${live} members stay`} in the organization. The access that it gives ends. A member keeps any grant of its own. Tokens already issued keep their access until they expire (15 minutes at most).`],
    seat: [`Take ${confirm?.username ? nameOf(confirm.username) : ''} out of the team ${team.name}`, `Take ${confirm?.username ? nameOf(confirm.username) : ''} out of the team ${team.name}? This member loses what the team gives, unless another team or a grant of its own gives the same.`],
  }
  const [title, content] = words[confirm?.kind || 'team']
  const run = () => ({
    team: async () => { if (await act(() => api.removeTeam(team.name), `team ${team.name} deleted`)) { onClear(); focusAfterDelete() } },
    seat: async () => { if (await act(() => api.removeTeamSeat(team.name, confirm.username), `${nameOf(confirm.username)} left team ${team.name}`)) focusRow('team', team.name) },
  })[confirm.kind]()
  const seatRow = (u) => {
    const m = people.find((x) => x.username === u)
    const name = m ? personName(m) : u
    return (
      <ListRow key={u} dense leading={<PersonBadge glyph={initialsOf(name)} size={28} />} title={name}
        subtitle={[KIND_WORD[m?.kind], m && name !== u && u, m?.retired_at && 'the seat ended'].filter(Boolean).join(' · ')}
        onClick={() => open(u)}
        trailing={manage && u !== session.username() && <TerminalButton size="small" variant="ghost" aria-label={`Take ${name} out of the team ${team.name}`} onClick={() => setConfirm({ kind: 'seat', username: u })}>Take out…</TerminalButton>} />
    )
  }
  const grantRow = (g) => (
    <NamespaceRow key={g.namespace} n={metas[g.namespace] || { namespace: g.namespace }}
      phone={[g.access === 'write' ? 'Write' : 'Read', (g.kinds || []).length > 0 && `${g.kinds.length} more ${g.kinds.length === 1 ? 'type' : 'types'} of posts`].filter(Boolean).join(' · ')}
      meta={(
        <span className="grid justify-items-end gap-0.5">
          <Tag tone={g.access === 'write' ? 'warn' : 'dim'}>{g.access === 'write' ? 'Write' : 'Read'}</Tag>
          <GrantKinds kinds={g.kinds} rules={metas[g.namespace] && rulesOf(metas[g.namespace])} />
        </span>
      )}
      onClick={() => onSelect({ type: 'namespace', id: g.namespace })}
      trailing={manage && (
        <TerminalButton size="small" variant="ghost" aria-label={`Change access: ${team.name} in ${labelOf(g.namespace)}`} onClick={() => onDialog('teamGrant', { team: team.name, namespace: g.namespace, label: labelOf(g.namespace) })}>Change access</TerminalButton>
      )} />
  )
  return (
    <div className="flex flex-col gap-4">
      <p className="m-0 text-[13px] text-studio-muted max-sm:hidden">{teamHeadline(liveTeam(team, people), fmtDay(team.created_at))}</p>
      {manage && (
        <div className="flex flex-wrap gap-2">
          <TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={() => onDialog('teamGrant', { team: team.name })}>Give access</TerminalButton>
          <TerminalButton size="small" variant="secondary" icon={<UserPlus className="h-4 w-4" />} onClick={() => onDialog('teamSeat', { team: team.name })}>Add members</TerminalButton>
          <TerminalButton size="small" variant="ghost" onClick={() => onDialog('team', { team: team.name })}>Rename</TerminalButton>
        </div>
      )}
      <Section title="Members" count={live}>
        {seats.length === 0 ? <Empty plain title="No members yet">Add the members that share the access of this team.</Empty> : <LongList rows={seats} textOf={(u) => `${nameOf(u)} ${u}`} label="Members" wrap={(rows) => <ListRows label="Members" gap={6}>{rows}</ListRows>}>{seatRow}</LongList>}
      </Section>
      <Section title="Namespaces" count={grants.length} actions={<span className="text-[13px]"><Link title="The members, the team and its namespaces as a graph" onClick={() => onShowGraph(team.name)}>Show in graph</Link></span>}>
        {grants.length === 0 ? <Empty plain title="No access yet">Give this team access to a namespace.</Empty> : <LongList rows={grants} textOf={(g) => `${labelOf(g.namespace)} ${g.namespace}`} label="Namespaces" wrap={(rows) => <ListRows label="Namespaces" gap={6}>{rows}</ListRows>}>{grantRow}</LongList>}
      </Section>
      {manage && <div className="flex justify-end border-t border-studio-rule pt-3"><TerminalButton size="small" variant="danger-quiet" onClick={() => setConfirm({ kind: 'team' })}>Delete the team</TerminalButton></div>}
      <TerminalDialogConfirmation isOpen={!!confirm} onClose={() => setConfirm(null)} title={title} content={content} acceptLabel={confirm?.kind === 'seat' ? 'Take out of the team' : 'Delete the team'} acceptVariant="danger" onCancel={() => setConfirm(null)} onAccept={run} />
    </div>
  )
}
