// Namespaces — where the data lives: searched and paged by the server (an
// organization may hold millions). New namespace in a dialog; a row opens
// the namespace in the inspector window (owner, sharing, query, delete).
//
// "Show namespaces" on a team (RFC-0039) limits the page to the namespaces
// that the team has grants on: they are few, so the page lists them from
// the team's own list, with the access, and not from the server's search.
// "Show all" ends the limit.
import { TerminalButton, ListRows } from '@quantumwake/terminal-ux-components'
import { Plus } from 'lucide-react'
import { NamespaceList, useNamespaceMetas } from '../inspect/inspect'
import { Page, NamespaceRow, Tag, Empty } from '../../ui/bits'
import { GrantKinds } from '../inspect/allowedKinds'
import { rulesOf } from '../../lib/allowedKinds'
import { session } from '../../api'

// TeamNamespaces: the namespaces of one team, one row each, with the access
// that the team has there.
export function TeamNamespaces({ team, active, onSelect }) {
  const grants = team?.grants || []
  const metas = useNamespaceMetas(grants.map((g) => g.namespace))
  if (!team) return <Empty title="This team is gone">It may have been deleted.</Empty>
  if (grants.length === 0) return <Empty title="No namespaces">This team has no grant yet.</Empty>
  return (
    <ListRows label={`Namespaces of ${team.name}`}>
      {grants.map((g) => (
        <NamespaceRow key={g.namespace} n={metas[g.namespace] || { namespace: g.namespace }} active={g.namespace === active}
          meta={(
            <span className="grid justify-items-end gap-0.5">
              <Tag tone={g.access === 'write' ? 'warn' : 'dim'}>{g.access === 'write' ? 'Write' : 'Read'}</Tag>
              <GrantKinds kinds={g.kinds} rules={metas[g.namespace] && rulesOf(metas[g.namespace])} />
            </span>
          )}
          onClick={() => onSelect({ type: 'namespace', id: g.namespace })} />
      ))}
    </ListRows>
  )
}

export default function Namespaces({ ctx }) {
  const { g, select, openDialog, sel, nsTick, focus, clearFocus, teams } = ctx
  const n = (g.namespace_count || 0).toLocaleString()
  const team = focus?.namespaces ? (teams || []).find((t) => t.name === focus.namespaces) : null
  const active = sel?.type === 'namespace' ? sel.id : ''
  if (focus?.namespaces) {
    return (
      <Page title="Namespaces" description={`The namespaces that the team ${focus.namespaces} has access to, with its access to each.`}
        actions={<TerminalButton variant="secondary" onClick={clearFocus}>Show all namespaces</TerminalButton>}>
        <TeamNamespaces team={team} active={active} onSelect={select} />
      </Page>
    )
  }
  return (
    <Page fill title="Namespaces"
      description={`${session.isAdmin() ? `${n} in this organization` : `${n} you can open: yours and those shared with you`}. A namespace belongs to whoever creates it. Share one from its inspector; query it on the Query page.`}
      actions={<TerminalButton icon={<Plus className="h-4 w-4" />} onClick={() => openDialog('namespace')}>New namespace</TerminalButton>}>
      <div className="-mx-3 -mt-3 flex min-h-[24rem] flex-1 flex-col">
        <NamespaceList graph={g} tick={nsTick} onSelect={select} onNew={() => openDialog('namespace')} active={active} />
      </div>
    </Page>
  )
}
