// Namespaces — where the data lives: searched and paged by the server (an
// organization may hold millions). New namespace in a dialog; a row opens
// the namespace in the inspector window (owner, sharing, query, delete).
import { TerminalButton } from '@quantumwake/terminal-ux-components'
import { Plus } from 'lucide-react'
import { NamespaceList } from '../inspect/inspect'
import { Page } from '../../ui/bits'
import { session } from '../../api'

export default function Namespaces({ ctx }) {
  const { g, select, openDialog, sel, nsTick } = ctx
  const n = (g.namespace_count || 0).toLocaleString()
  return (
    <Page fill title="Namespaces"
      description={`${session.isAdmin() ? `${n} in this organization` : `${n} you can open: yours and those shared with you`}. A namespace belongs to whoever creates it. Share one from its inspector; query it on the Query page.`}
      actions={<TerminalButton icon={<Plus className="h-4 w-4" />} onClick={() => openDialog('namespace')}>New namespace</TerminalButton>}>
      <div className="-mx-3 -mt-3 flex min-h-[24rem] flex-1 flex-col">
        <NamespaceList graph={g} tick={nsTick} onSelect={select} onNew={() => openDialog('namespace')} active={sel?.type === 'namespace' ? sel.id : ''} />
      </div>
    </Page>
  )
}
