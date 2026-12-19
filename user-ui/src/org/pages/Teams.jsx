// Teams — sets of seats that share grants (RFC-0039). Give a team access to
// a namespace once; every seat in it has that access, unless the seat has a
// grant of its own there. An administrator with "manage" makes, renames and
// deletes teams, in dialogs; any other seat sees the teams it is in.
// A team opens in the inspector: its seats and its grants.
import { TerminalTable, TerminalButton } from '@quantumwake/terminal-ux-components'
import { Plus } from 'lucide-react'
import { session } from '../../api'
import { Page, Empty } from '../../ui/bits'

// Content: the table, or why there is none.
function Content({ teams, error, manage, sel, select, make }) {
  if (error) return <Empty title="Teams could not be read">{String(error.message || error)}</Empty>
  if (teams && teams.length === 0) {
    return (
      <Empty title={manage ? 'No teams yet' : 'You are in no team'} action={manage && <TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={make}>New team</TerminalButton>}>
        {manage ? 'Make a team, add seats to it, then give it access to a namespace.' : 'An administrator adds you to a team.'}
      </Empty>
    )
  }
  return (
    <TerminalTable look="studio" rows={teams || []} rowKey={(t) => t.name} stickyHeader truncate empty="Loading…"
      activeKey={sel?.type === 'team' ? sel.id : null}
      onRowClick={(t) => select({ type: 'team', id: t.name })}
      columns={[
        { key: 'name', label: 'Team', render: (t) => <span className="font-medium text-studio-text">{t.name}</span> },
        { key: 'seats', label: 'Seats', align: 'right', mono: true, render: (t) => t.seat_count ?? (t.seats || []).length },
        { key: 'grants', label: 'Grants', align: 'right', mono: true, render: (t) => t.grant_count ?? (t.grants || []).length },
      ]} />
  )
}

export default function Teams({ ctx }) {
  const { teams, teamsError, select, sel, openDialog } = ctx
  const manage = session.canSetKinds()
  const make = () => openDialog('team', { team: '' })
  return (
    <Page title="Teams"
      description={manage
        ? 'A team is a set of seats that share grants. Give a team access to a namespace once; each seat in it has that access.'
        : 'The teams that you are in. Each gives you the access that it has to a namespace.'}
      actions={manage && <TerminalButton icon={<Plus className="h-4 w-4" />} onClick={make}>New team</TerminalButton>}>
      <Content teams={teams} error={teamsError} manage={manage} sel={sel} select={select} make={make} />
    </Page>
  )
}
