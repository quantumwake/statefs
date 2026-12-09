import { TerminalTransferList } from '@quantumwake/terminal-ux-components'
import { namespaceColumns, namespaceToItem } from './namespaceColumns'
import { PAGE_SIZE_OPTIONS, MAX_MOVE_BATCH } from './shared'

// MoveList — step 1 of the move: the same filtered/paged listing on the
// left (rows and paging come from the SAME useNamespaceListing state the
// plain viewer uses, so entering move mode never re-fetches or loses the
// filter), the operator's move list on the right. `chosen` is owned by
// NamespacesPanel and so survives filter and page changes.
//
// The filter bar goes in through the library's own `filterBar` prop
// rather than above the component: that pins it inside the AVAILABLE
// pane's header band, which is where it belongs (it filters that pane and
// nothing else) and which keeps the whole step inside one viewport.
// `height="100%"` + a flex-1 wrapper makes the two panes fill the step
// and scroll internally.
export default function MoveList({
  filterBar, rows, total, loading, error, page, pageSize, onPageChange,
  selectedKeys, onSelectedKeysChange, chosen, onChosenChange,
  toItem, resolveRow, onAddAllMatching,
}) {
  const overCap = chosen.length > MAX_MOVE_BATCH
  return (
    <div className="flex min-h-0 min-w-0 flex-1 flex-col gap-1.5 p-3">
      <TerminalTransferList
        className="min-h-0 min-w-0 flex-1"
        height="100%"
        filterBar={filterBar}
        table={{
          columns: namespaceColumns({ compact: true }),
          rows,
          rowKey: (r) => r.namespace,
          page, pageSize, total, onPageChange,
          pageSizeOptions: PAGE_SIZE_OPTIONS,
          loading, error,
        }}
        toItem={toItem}
        selectedKeys={selectedKeys}
        onSelectedKeysChange={onSelectedKeysChange}
        resolveRow={resolveRow}
        chosen={chosen}
        onChosenChange={onChosenChange}
        onAddAllMatching={onAddAllMatching}
      />
      <div className="flex flex-none items-center justify-between gap-3 px-1 font-mono text-[11px]">
        <span className="text-midnight-text-subdued">{chosen.length.toLocaleString()} namespace{chosen.length === 1 ? '' : 's'} in the move list</span>
        {overCap && (
          <span className="text-midnight-danger-bright">
            over the batch cap ({MAX_MOVE_BATCH.toLocaleString()}) — narrow the filter and move in successive batches
          </span>
        )}
      </div>
    </div>
  )
}

export { namespaceToItem }
