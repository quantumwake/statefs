import { useState } from 'react'
import { TerminalTable } from '@quantumwake/terminal-ux-components'
import { namespaceColumns } from './namespaceColumns'
import NamespaceDangerDialogs from './NamespaceDangerDialogs'
import NamespaceIndexesDialog from './NamespaceIndexesDialog'
import NamespaceLimitsDialog from './NamespaceLimitsDialog'
import { PAGE_SIZE_OPTIONS } from './shared'

// NamespaceViewerTable — the plain browse mode: a server-paged
// TerminalTable with cordon/uncordon/delete row actions. Mutations reuse
// the SAME api calls as GroupsPanel's NamespaceBrowser (see
// NamespaceDangerDialogs for why the confirm UI is not a copy).
//
// `className="h-full"` is what PINS THE PAGER. A paging TerminalTable
// renders as a flex column whose body is `min-h-0 flex-1 overflow-auto`
// and whose footer sits after it, so giving the table the panel's whole
// height scrolls the ROWS and keeps the footer on the panel's bottom
// edge. Without it the table grows to its content, the panel scrolls the
// table whole, and the pager ends up below the fold — which is what the
// first round of screenshots showed.
export default function NamespaceViewerTable({ rows, total, loading, error, page, pageSize, onPageChange, onPageSizeChange, onRetry, onToast, onChanged }) {
  const [pending, setPending] = useState(null) // {kind, row} — cordon/uncordon/delete (NamespaceDangerDialogs)
  const [indexesRow, setIndexesRow] = useState(null) // the read-only indexes panel is a SIBLING dialog, not a `pending` kind
  const [limitsRow, setLimitsRow] = useState(null) // what can be posted (RFC-0035): reads first, then can change
  return (
    <>
      <TerminalTable
        className="h-full"
        columns={namespaceColumns({ withActions: {
          onIndexes: (row) => setIndexesRow(row),
          onLimits: (row) => setLimitsRow(row),
          onCordon: (row) => setPending({ kind: 'cordon', row }),
          onUncordon: (row) => setPending({ kind: 'uncordon', row }),
          onDelete: (row) => setPending({ kind: 'delete', row }),
        } })}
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
      />
      <NamespaceDangerDialogs pending={pending} onClose={() => setPending(null)} onDone={onChanged} onToast={onToast} />
      <NamespaceIndexesDialog row={indexesRow} onClose={() => setIndexesRow(null)} />
      <NamespaceLimitsDialog row={limitsRow} onClose={() => setLimitsRow(null)} onDone={onChanged} onToast={onToast} />
    </>
  )
}
