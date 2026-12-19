// Teams — sets of seats that share grants (RFC-0039). Give a team access to
// a namespace once; every seat in it has that access, unless the seat has a
// grant of its own there. An administrator with "manage" makes, renames and
// deletes teams, in dialogs; any other seat sees the teams it is in.
// Each team is one row: its seats and namespaces by name, and what it gives as
// tags. A team opens in the inspector: its seats and its grants.
import { useEffect, useRef } from 'react'
import { TerminalButton, ListRow, ListRows } from '@quantumwake/terminal-ux-components'
import { Plus, Users } from 'lucide-react'
import { session } from '../../api'
import { Page, Empty, Hint, Tag, nsLabel } from '../../ui/bits'
import { nameFor } from '../../lib/people'
import { accessCounts, teamLine } from '../../lib/teamGrants'
import { useNamespaceMetas } from '../inspect/inspect'
import { TeamDetails } from '../inspect/team'
import { useOpenRows, useReveal, rowId } from '../../lib/openRows'
import { navigate, orgPath } from '../../lib/router'

// AccessTags: the access that a team gives, as tags in the colours of the
// Grants page (write warm, read quiet): "write ×2", "read ×1".
function AccessTags({ team }) {
  const { write, read } = accessCounts(team)
  if (!write && !read) return <span className="text-xs text-studio-faint">No grants</span>
  return (
    <span className="flex items-center gap-3">
      {write > 0 && <Tag tone="warn">{`write ×${write}`}</Tag>}
      {read > 0 && <Tag tone="dim">{`read ×${read}`}</Tag>}
    </span>
  )
}

// Content: the teams, one row each, or why there is none.
function Content({ teams, error, manage, make, people, open, toggle, details }) {
  const metas = useNamespaceMetas([...new Set((teams || []).flatMap((t) => (t.grants || []).map((g) => g.namespace)))])
  if (error) return <Empty title="Teams could not be read">{String(error.message || error)}</Empty>
  if (teams && teams.length === 0) {
    return (
      <Empty title={manage ? 'No teams yet' : 'You are in no team'} action={manage && <TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={make}>New team</TerminalButton>}>
        {manage ? 'Make a team, add seats to it, then give it access to a namespace.' : 'An administrator adds you to a team.'}
      </Empty>
    )
  }
  if (!teams) return <Hint>Loading…</Hint>
  const nsName = (id) => nsLabel(metas[id] || { namespace: id })
  return (
    <ListRows label="Teams">
      {teams.map((t) => (
        <ListRow key={t.name} id={rowId('team', t.name)} leading={<Users className="h-4 w-4" />} title={t.name}
          subtitle={teamLine(t, (u) => nameFor(people, u), nsName)}
          meta={<AccessTags team={t} />}
          expanded={open.has(t.name)} details={details(t)}
          onClick={() => toggle(t.name)} />
      ))}
    </ListRows>
  )
}

export default function Teams({ ctx }) {
  const { teams, teamsError, select, openDialog, people, routeTeam, renamed, showNamespaces, showGraph, log } = ctx
  const manage = session.canSetKinds()
  const make = () => openDialog('team', { team: '' })
  // The open teams stay open while the page is. A link to one opens it.
  const { open, toggle, move, retain } = useOpenRows(routeTeam)
  useReveal('team', routeTeam, (teams || []).some((t) => t.name === routeTeam))
  // A rename moves the open row to the stored name (the link moves with it, in the shell).
  // This runs before the forget below: the list may already carry the new name.
  useEffect(() => { if (renamed) move(renamed.from, renamed.to) }, [renamed]) // eslint-disable-line react-hooks/exhaustive-deps
  // The renamed row is made again under its new name (rows are keyed by name), so the button that
  // opened the dialog is gone and focus would fall to the page: it goes to the row's own toggle.
  const refocus = useRef(null)
  useEffect(() => { if (renamed) refocus.current = renamed.to }, [renamed])
  useEffect(() => {
    if (!refocus.current || !(teams || []).some((t) => t.name === refocus.current)) return
    const to = refocus.current
    refocus.current = null
    const focus = () => {
      const row = document.getElementById(rowId('team', to))
      ;(row?.querySelector('button[aria-expanded]') || row)?.focus()
    }
    focus()
    setTimeout(focus, 0) // the dialog gives focus back as it closes
  }, [teams, renamed])
  // A deleted team is forgotten once the list no longer holds it.
  useEffect(() => { if (Array.isArray(teams)) retain(teams.map((t) => t.name)) }, [teams]) // eslint-disable-line react-hooks/exhaustive-deps
  // A team that a link named is gone after Delete: leave its link, so a new team of the same name opens.
  const cleared = (t) => { if (routeTeam === t.name) navigate(orgPath(session.tenant(), 'teams'), { replace: true }) }
  const details = (t) => <TeamDetails team={t} people={people} onSelect={select} onClear={() => cleared(t)} onDialog={openDialog} onShowNamespaces={showNamespaces} onShowGraph={showGraph} log={log} />
  return (
    <Page title="Teams"
      description={manage
        ? 'A team is a set of seats that share grants. Give a team access to a namespace once; each seat in it has that access.'
        : 'The teams that you are in. Each gives you the access that it has to a namespace.'}
      actions={manage && <TerminalButton icon={<Plus className="h-4 w-4" />} onClick={make}>New team</TerminalButton>}>
      <Content teams={teams} error={teamsError} manage={manage} make={make} people={people} open={open} toggle={toggle} details={details} />
    </Page>
  )
}
