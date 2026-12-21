// Namespaces — where the data lives: searched and paged by the server (an
// organization may hold millions). New namespace in a dialog. A click on a row
// opens the namespace under it (its facts, how to use it, who it is shared
// with, query, share, delete; the limits, the indexes and the access paths are
// one click deeper); a second click closes it; several can be open. A link
// /o/<org>/namespaces/<id> opens one, also when it is not on the first page.
//
// "Show namespaces" on a team (RFC-0039) limits the page to the namespaces
// that the team has grants on: they are few, so the page lists them from
// the team's own list, with the access, and not from the server's search.
// "Show all" ends the limit.
//
// "Deleted namespaces" (?view=deleted) shows the ones that can still be
// restored, in place of the list (Trash.jsx).
import { TerminalButton, ListRows } from '@quantumwake/terminal-ux-components'
import { Plus } from 'lucide-react'
import { NamespaceList, NamespaceDetailsOf, useNamespaceMetas } from '../inspect/inspect'
import { Page, NamespaceRow, Tag, Empty } from '../../ui/bits'
import { GrantKinds } from '../inspect/allowedKinds'
import { rulesOf } from '../../lib/allowedKinds'
import { useOpenRows, useReveal, rowId } from '../../lib/openRows'
import { api, session } from '../../api'
import { useResource } from '../../lib/cache'
import { useSearch, navigate, orgPath } from '../../lib/router'
import { trashOf } from '../../lib/trash'
import Trash from './Trash'
import { afterDelete } from './afterDelete'

// NamespaceTree: the details of a namespace, with what the page gives them.
const detailsOf = (ctx) => (n) => (
  <NamespaceDetailsOf id={n.namespace} graph={ctx.gi} grantsTick={ctx.grantsTick} onQuery={() => ctx.queryNamespace(n.namespace)} onSelect={ctx.select}
    onRefresh={ctx.refresh} onDeleted={(id) => afterDelete(id, ctx.routeId)} onShare={ctx.share} onChangeGrant={ctx.changeGrant} log={ctx.log} />
)

// TeamNamespaces: the namespaces of one team, one row each, with the access
// that the team has there.
export function TeamNamespaces({ team, rows, details }) {
  const grants = team?.grants || []
  const metas = useNamespaceMetas(grants.map((g) => g.namespace))
  if (!team) return <Empty title="This team is gone">It may have been deleted.</Empty>
  if (grants.length === 0) return <Empty title="No namespaces">This team has no grant yet.</Empty>
  return (
    <ListRows label={`Namespaces of ${team.name}`}>
      {grants.map((g) => (
        <NamespaceRow key={g.namespace} id={rowId('namespace', g.namespace)} n={metas[g.namespace] || { namespace: g.namespace }}
          meta={(
            <span className="grid justify-items-end gap-0.5">
              <Tag tone={g.access === 'write' ? 'warn' : 'dim'}>{g.access === 'write' ? 'Write' : 'Read'}</Tag>
              <GrantKinds kinds={g.kinds} rules={metas[g.namespace] && rulesOf(metas[g.namespace])} />
            </span>
          )}
          expanded={rows.open.has(g.namespace)} onClick={() => rows.toggle(g.namespace)} details={details({ namespace: g.namespace })} />
      ))}
    </ListRows>
  )
}

const DELETED = 'deleted'
const pagePath = (view = '') => orgPath(session.tenant(), 'namespaces') + (view && `?view=${view}`)

export default function Namespaces({ ctx }) {
  const { view } = useSearch()
  if (view === DELETED) return <Trash ctx={ctx} onBack={() => navigate(pagePath())} />
  return <LiveNamespaces ctx={ctx} />
}

// TrashButton: the way to the deleted namespaces, with their number. It is not
// there when this directory keeps none.
function TrashButton() {
  const { on, rows } = trashOf(useResource('trash', api.trashedNamespaces))
  if (on === false) return null
  return <TerminalButton variant="secondary" onClick={() => navigate(pagePath(DELETED))}>Deleted namespaces{rows.length ? ` · ${rows.length.toLocaleString()}` : ''}</TerminalButton>
}

function LiveNamespaces({ ctx }) {
  const { g, openDialog, nsTick, focus, clearFocus, teams, routeId } = ctx
  const rows = useOpenRows(routeId)
  const n = (g.namespace_count || 0).toLocaleString()
  const team = focus?.namespaces ? (teams || []).find((t) => t.name === focus.namespaces) : null
  const details = detailsOf(ctx)
  if (focus?.namespaces) {
    return (
      <Page title="Namespaces" description={`The namespaces that the team ${focus.namespaces} has access to, with its access to each.`}
        actions={<TerminalButton variant="secondary" onClick={clearFocus}>Show all namespaces</TerminalButton>}>
        <TeamNamespaces team={team} rows={rows} details={details} />
      </Page>
    )
  }
  return (
    <Page fill title="Namespaces"
      description={`${session.isAdmin() ? `${n} in this organization` : `${n} you can open: yours and those shared with you`}. A namespace belongs to whoever creates it. Share one from its row; query it on the Query page.`}
      actions={<><TrashButton /><TerminalButton icon={<Plus className="h-4 w-4" />} onClick={() => openDialog('namespace')}>New namespace</TerminalButton></>}>
      {routeId && (
        <ListRows label="Opened from a link">
          <LinkedRow id={routeId} rows={rows} details={details} />
        </ListRows>
      )}
      <div className="-mx-3 -mt-3 flex min-h-[24rem] flex-1 flex-col">
        <NamespaceList graph={ctx.gi} tick={nsTick} onNew={() => openDialog('namespace')} open={rows.open} toggle={rows.toggle} details={details} hide={routeId} />
      </div>
    </Page>
  )
}

// LinkedRow: the namespace that a link names, at the top: it may not be on the
// first page of the list. It leaves the list, so it shows once.
function LinkedRow({ id, rows, details }) {
  const metas = useNamespaceMetas([id])
  const meta = metas[id]
  useReveal('namespace', id, !!meta)
  if (!meta) return null
  return <NamespaceRow n={meta} id={rowId('namespace', id)} expanded={rows.open.has(id)} onClick={() => rows.toggle(id)} details={details(meta)} />
}
