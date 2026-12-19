import { useState } from 'react'
import { TerminalTable } from '@quantumwake/terminal-ux-components'
import { namespaceColumns } from './namespaceColumns'
import NamespaceDangerDialogs from './NamespaceDangerDialogs'
import NamespaceIndexesDialog from './NamespaceIndexesDialog'
import NamespaceLimitsDialog from './NamespaceLimitsDialog'
import MoveToGroupDialog from './MoveToGroupDialog'
import NamespaceDetails from './NamespaceDetails'
import { PAGE_SIZE_OPTIONS } from './shared'
import { useOpenRows, useReveal, rowId } from '../../lib/openRows'

// NamespaceViewerTable — the plain browse mode: a server-paged
// TerminalTable with cordon/uncordon/delete row actions. The confirm
// dialogs are NamespaceDangerDialogs.
//
// A row opens in place (a click, Enter or Space; several can be open): what
// its columns hold, whole, and the same actions as buttons (NamespaceDetails).
// The action icons in the row stay, so the table is as quick to act from as it
// was. `linked` is the namespace that a link (#/namespaces/<id>) names: it
// opens when its page has loaded. The table is in the studio look, so an open
// row sits one step down from the panel.
//
// `className="h-full"` is what PINS THE PAGER. A paging TerminalTable
// renders as a flex column whose body is `min-h-0 flex-1 overflow-auto`
// and whose footer sits after it, so giving the table the panel's whole
// height scrolls the ROWS and keeps the footer on the panel's bottom
// edge. Without it the table grows to its content, the panel scrolls the
// table whole, and the pager ends up below the fold — which is what the
// first round of screenshots showed.
export default function NamespaceViewerTable({ rows, total, loading, error, page, pageSize, onPageChange, onPageSizeChange, onRetry, onToast, onChanged, nodes, groups, linked = '' }) {
  const open = useOpenRows(linked)
  useReveal('namespace', linked, rows.some((r) => r.namespace === linked))
  const [pending, setPending] = useState(null) // {kind, row} — cordon/uncordon/delete (NamespaceDangerDialogs)
  const [indexesRow, setIndexesRow] = useState(null) // the read-only indexes panel is a SIBLING dialog, not a `pending` kind
  const [limitsRow, setLimitsRow] = useState(null) // what can be posted (RFC-0035): reads first, then can change
  const [moveRow, setMoveRow] = useState(null) // RFC-0036: the namespace whose move dialog is open
  // moving: the namespaces this console has seen with a transfer that runs.
  // The listing does not say it, so it is not polled for every row.
  const [moving, setMoving] = useState(() => new Set())
  const markMoving = (ns, on) => setMoving((prev) => {
    if (prev.has(ns) === on) return prev
    const next = new Set(prev)
    if (on) next.add(ns); else next.delete(ns)
    return next
  })
  const actions = {
    onIndexes: (row) => setIndexesRow(row),
    onLimits: (row) => setLimitsRow(row),
    onMove: (row) => setMoveRow(row),
    moving: (row) => moving.has(row.namespace),
    onCordon: (row) => setPending({ kind: 'cordon', row }),
    onUncordon: (row) => setPending({ kind: 'uncordon', row }),
    onDelete: (row) => setPending({ kind: 'delete', row }),
  }
  return (
    <>
      <TerminalTable
        className="h-full"
        look="studio"
        framed={false}
        dense
        columns={namespaceColumns({ withActions: actions })}
        rows={rows}
        rowKey={(r) => r.namespace}
        empty={loading ? 'loading…' : 'no namespaces match'}
        loading={loading}
        error={error}
        onRetry={onRetry}
        page={page}
        pageSize={pageSize}
        total={total}
        onPageChange={onPageChange}
        pageSizeOptions={PAGE_SIZE_OPTIONS}
        onPageSizeChange={onPageSizeChange}
        stickyHeader
        rowId={(r) => rowId('namespace', r.namespace)}
        expandedKeys={open.open}
        onRowClick={(r) => open.toggle(r.namespace)}
        renderDetails={(r) => <NamespaceDetails row={r} actions={actions} />}
      />
      <NamespaceDangerDialogs pending={pending} onClose={() => setPending(null)} onDone={onChanged} onToast={onToast} />
      <NamespaceIndexesDialog row={indexesRow} onClose={() => setIndexesRow(null)} />
      <MoveToGroupDialog row={moveRow} nodes={nodes} groups={groups} onClose={() => setMoveRow(null)} onChanged={onChanged} onToast={onToast} onMoving={markMoving} />
      <NamespaceLimitsDialog row={limitsRow} onClose={() => setLimitsRow(null)} onDone={onChanged} onToast={onToast} />
    </>
  )
}
