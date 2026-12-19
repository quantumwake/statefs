// team.jsx: one team in the inspector (RFC-0039): its seats and its grants.
// Every seat in the team has each of its grants, unless the seat has its own
// grant on that namespace (a direct grant replaces the team's, whole). An
// administrator with "manage" changes a team; any other seat only reads its
// own teams. The windows that change it are in dialogs/TeamDialogs.jsx.
import { useState } from 'react'
import { TerminalButton, TerminalTabViewSection, TerminalDialogConfirmation } from '@quantumwake/terminal-ux-components'
import { Plus } from 'lucide-react'
import { api, session } from '../../api'
import { Prop, Actions, Empty, nsLabel, errText, fmtDay } from '../../ui/bits'
import { nameFor } from '../../lib/people'
import { rulesOf } from '../../lib/allowedKinds'
import { teamsChanged } from '../dialogs/TeamDialogs'
import { GrantKinds } from './allowedKinds'
import { useNamespaceMetas } from './inspect'

// TeamProperties: `team` is a row of GET /api/v1/tenant/teams.
export function TeamProperties({ team, people, onSelect, onClear, onDialog, log }) {
  const [confirm, setConfirm] = useState(null) // { kind: 'team' | 'seat' | 'grant', ... }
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
  const labelOf = (ns) => nsLabel(metas[ns] || { namespace: ns })
  const words = {
    team: ['Delete the team', `Delete ${team.name}? Its ${seats.length} seat${seats.length === 1 ? '' : 's'} stay in the organization. Its grants end. A seat keeps any grant of its own. Tokens already issued keep their access until they expire (15 minutes at most).`],
    seat: ['Remove the seat', `Remove ${confirm?.username ? nameOf(confirm.username) : ''} from ${team.name}? The seat loses what this team gives it, unless another team or its own grant gives the same.`],
    grant: ['Remove the grant', `Remove the access of ${team.name} to ${confirm?.namespace ? labelOf(confirm.namespace) : ''}? Its seats lose it, unless another team or their own grant gives it.`],
  }
  const [title, content] = words[confirm?.kind || 'team']
  const run = () => ({
    team: async () => { if (await act(() => api.removeTeam(team.name), `team ${team.name} deleted`)) onClear() },
    seat: () => act(() => api.removeTeamSeat(team.name, confirm.username), `${nameOf(confirm.username)} left team ${team.name}`),
    grant: () => act(() => api.removeTeamGrant(team.name, confirm.namespace), `team ${team.name} lost its access to ${labelOf(confirm.namespace)}`),
  })[confirm.kind]()
  return (
    <>
      <TerminalTabViewSection look="studio" title={team.name} items={{
        seats: { content: <Prop k="Seats" v={team.seat_count ?? seats.length} /> },
        grants: { content: <Prop k="Grants" v={team.grant_count ?? grants.length} /> },
        made: { content: <Prop k="Made" v={fmtDay(team.created_at)} /> },
        act: { content: manage && (
          <Actions>
            <TerminalButton size="small" variant="secondary" onClick={() => onDialog('team', { team: team.name })}>Rename</TerminalButton>
            <TerminalButton size="small" variant="ghost" onClick={() => setConfirm({ kind: 'team' })}>Delete</TerminalButton>
          </Actions>
        ) },
      }} />
      <TerminalTabViewSection look="studio" title={`Seats · ${team.seat_count ?? seats.length}`} depth={1} items={{
        add: { content: manage && <Actions><TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={() => onDialog('teamSeat', { team: team.name })}>Add seats</TerminalButton></Actions> },
        list: { content: seats.length === 0 ? <Empty title="No seats yet">Add the seats that share this team's grants.</Empty> : seats.map((u) => (
          <div key={u} className="flex items-center gap-3 border-b border-studio-rule px-4 py-2 text-[13px]">
            <button type="button" onClick={() => open(u)} className="min-w-0 flex-1 truncate text-left text-studio-text hover:text-studio-link">{nameOf(u)}</button>
            {manage && u !== session.username() && <button type="button" onClick={() => setConfirm({ kind: 'seat', username: u })} className="text-studio-danger hover:opacity-70">remove</button>}
          </div>
        )) },
      }} />
      <TerminalTabViewSection look="studio" title={`Grants · ${team.grant_count ?? grants.length}`} depth={1} items={{
        add: { content: manage && <Actions><TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={() => onDialog('teamGrant', { team: team.name })}>Set a grant</TerminalButton></Actions> },
        list: { content: grants.length === 0 ? <Empty title="No grants yet">Give this team read or write on a namespace.</Empty> : grants.map((g) => (
          <div key={g.namespace} className="flex items-center gap-3 border-b border-studio-rule px-4 py-2 text-[13px]">
            <div className="min-w-0 flex-1">
              <button type="button" onClick={() => onSelect({ type: 'namespace', id: g.namespace })} className="max-w-full truncate text-left text-studio-text hover:text-studio-link">{labelOf(g.namespace)}</button>
              <GrantKinds kinds={g.kinds} rules={metas[g.namespace] && rulesOf(metas[g.namespace])} />
            </div>
            <span className="text-studio-faint">{g.access}</span>
            {manage && <button type="button" onClick={() => onDialog('teamGrant', { team: team.name, namespace: g.namespace, label: labelOf(g.namespace) })} className="text-studio-link hover:opacity-70">change</button>}
            {manage && <button type="button" onClick={() => setConfirm({ kind: 'grant', namespace: g.namespace })} className="text-studio-danger hover:opacity-70">remove</button>}
          </div>
        )) },
      }} />
      <TerminalDialogConfirmation isOpen={!!confirm} onClose={() => setConfirm(null)} title={title} content={content} onCancel={() => setConfirm(null)} onAccept={run} />
    </>
  )
}
