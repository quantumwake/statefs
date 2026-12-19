import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { TerminalTabView, TerminalButton } from '@quantumwake/terminal-ux-components'
import { Move } from 'lucide-react'
import { api } from '../api'
import { Panel, Empty } from './TenantsPanel'
import NamespaceFilterBar from './namespaces/NamespaceFilterBar'
import NamespaceViewerTable from './namespaces/NamespaceViewerTable'
import MoveList from './namespaces/MoveList'
import MoveWizard from './namespaces/MoveWizard'
import HistoryPanel from './namespaces/HistoryPanel'
import { useNamespaceListing } from './namespaces/useNamespaceListing'
import { namespaceToItem } from './namespaces/namespaceColumns'
import { labelsToScope, NAMESPACE_PAGE_CAP } from './namespaces/shared'

// NamespacesPanel — the group/namespace viewer and bulk-move workbench
// (RFC-0023 §6.1a). The cluster tab's node drawer used to list every
// namespace of a group, which meant fetching all of them. It now links here
// instead. This tab is server-paged for the tens of thousands to millions of
// namespaces a real deployment holds, plus the one-time bulk move a
// tenancy handoff needs.
//
// The console is a fixed-height workbench: this whole tab is `h-full` and
// every region scrolls INSIDE itself, so nothing ever puts the pager or
// the status bar below the fold. Browse is a filter panel over a table
// panel whose pager is pinned to the table panel's own bottom; move mode
// replaces the table with MoveWizard's four steps.
//
// `chosen` and the filter/page state live HERE, above both modes, so
// toggling move mode, changing a filter, or turning a page never loses
// the operator's move list.
//
// `initialGroup` seeds the group filter when another page sends the
// operator here (the group inspector's "Namespaces in this group"). It is
// only a starting value: the filter bar shows it and the operator can
// change or clear it like any other.
//
// `link.id` is a namespace that the address names (#/namespaces/<id>). The
// listing needs a tenancy or a group, so the panel reads the namespace,
// filters to its tenancy (or its group) and to its id, and the table opens the
// row. The operator clears the filter like any other.
export default function NamespacesPanel({ onToast, nodes, groups, initialGroup = '', link = { id: '' } }) {
  const [tenants, setTenants] = useState([])
  const [subview, setSubview] = useState('browse')

  const [tenant, setTenant] = useState('')
  const [group, setGroup] = useState(initialGroup)
  const [q, setQ] = useState('')
  const [labelPairs, setLabelPairs] = useState([])
  const [owner, setOwner] = useState('')
  const [order, setOrder] = useState('')
  const [page, setPage] = useState(0)
  const [pageSize, setPageSize] = useState(25)

  const [ownerMembers, setOwnerMembers] = useState([]) // this tenancy's members, for the owner filter select
  const [moveMode, setMoveMode] = useState(false)
  const [selectedKeys, setSelectedKeys] = useState(new Set())
  const [chosen, setChosen] = useState([])
  const [addAllProgress, setAddAllProgress] = useState(null) // {fetched, total} while "add all matching" runs
  const addAllAbortRef = useRef(null)
  // rowCache: namespace id -> the full listing row, populated as rows are
  // rendered (toItem) or fetched by "add all matching". This is the
  // console's OWN cache — separate from the library's internal one that
  // backs "add selected" — because the owners-map step needs full API
  // rows (owner_username, scope, …), not the {label, sublabel, meta} shape
  // a chosen item carries.
  const rowCache = useRef(new Map())
  const getRow = useCallback((key) => rowCache.current.get(key), [])

  useEffect(() => {
    api.tenants().then((out) => setTenants(out.tenants || [])).catch((e) => onToast('tenants load failed: ' + (e.message || e)))
  }, [onToast])

  useEffect(() => {
    if (!tenant) { setOwnerMembers([]); setOwner(''); return }
    api.members(tenant).then((out) => setOwnerMembers(out.members || [])).catch(() => setOwnerMembers([]))
  }, [tenant])

  // Any filter change starts back at page 0 — a page number from a
  // different filter's result set means nothing under a new one.
  const setFilterAnd = (setter) => (v) => { setter(v); setPage(0) }

  const clearChosen = useCallback(() => { setChosen([]); setSelectedKeys(new Set()) }, [])

  // Changing the SOURCE tenancy empties the move list as well as leaving
  // move mode. A namespace chosen out of another tenancy is not a move
  // waiting to happen — it is a `not_in_from_tenant` refusal waiting to
  // happen, and carrying it silently into a different tenancy's move is
  // exactly the stale input this screen must not have.
  const onTenantChange = (v) => {
    setTenant(v)
    setMoveMode(false)
    clearChosen()
    setPage(0)
  }

  // listingVersion: bumped after a completed move so the listing re-fetches
  // even though tenant/group/q/scope/owner/order/page never changed — a
  // moved namespace's tenant just changed server-side, and its own FROM
  // tenancy's view should stop showing it without the operator touching a
  // filter themselves.
  const [listingVersion, setListingVersion] = useState(0)

  const scope = useMemo(() => labelsToScope(labelPairs), [labelPairs])
  const noFilterActive = !group && !q && !owner && labelPairs.length === 0
  const baseFilter = useMemo(() => ({ tenant, group, q, scope, owner, order }), [tenant, group, q, scope, owner, order])
  // eslint-disable-next-line react-hooks/exhaustive-deps
  const pagedFilter = useMemo(() => (!tenant && !group ? null : { ...baseFilter, limit: pageSize, offset: page * pageSize }), [baseFilter, tenant, group, pageSize, page, listingVersion])

  const listing = useNamespaceListing(pagedFilter)

  // A link names one namespace: filter to it, so its row is on the page.
  const linkedId = link.id
  useEffect(() => {
    if (!linkedId) return undefined
    let live = true
    api.namespaceMeta(linkedId).then((row) => {
      if (!live) return
      setSubview('browse'); setMoveMode(false)
      if (row.tenant_slug) { setTenant(row.tenant_slug); setGroup('') } else { setTenant(''); setGroup(row.node_id || '') }
      setQ(linkedId); setPage(0)
    }).catch((e) => { if (live) onToast(`namespace ${linkedId}: ${e.message || e}`) })
    return () => { live = false }
  }, [linkedId, onToast])

  // Cache every row this panel has actually rendered —
  // proactively, not only through toItem, so the owners-map step and the
  // "all in this tenancy" check both see a namespace the instant its page
  // loads, move mode or not.
  useEffect(() => { for (const row of listing.rows) rowCache.current.set(row.namespace, row) }, [listing.rows])

  const toItem = useCallback((row) => { rowCache.current.set(row.namespace, row); return namespaceToItem(row) }, [])

  const onAddAllMatching = useCallback(async () => {
    const controller = new AbortController()
    addAllAbortRef.current = controller
    const items = []
    let offset = 0
    const limit = NAMESPACE_PAGE_CAP // the listing's own page cap; a larger ?limit= is clamped to it server-side
    try {
      // eslint-disable-next-line no-constant-condition
      while (true) {
        if (controller.signal.aborted) break
        const out = await api.namespacesFind({ ...baseFilter, limit, offset }, controller.signal)
        const rows = out.namespaces || []
        for (const row of rows) { rowCache.current.set(row.namespace, row); items.push({ key: row.namespace, ...namespaceToItem(row) }) }
        const total = out.total ?? offset + rows.length
        offset += rows.length
        setAddAllProgress({ fetched: offset, total })
        if (rows.length < limit || offset >= total) break
      }
    } catch (e) {
      if (e.name !== 'AbortError') onToast('add all matching failed: ' + (e.message || e))
    } finally {
      setAddAllProgress(null)
      addAllAbortRef.current = null
    }
    return items
  }, [baseFilter, onToast])

  // eligibleForAll: the ONLY circumstance in which `all: true` may even be
  // offered — a tenancy is named, no other filter narrows the view, and the
  // move list holds exactly everything that tenancy has. Sending it is
  // still the operator's explicit choice (MoveWizard's own opt-in toggle).
  const eligibleForAll = tenant !== '' && noFilterActive && chosen.length > 0 && chosen.length === listing.total

  const filterBar = (
    <NamespaceFilterBar
      tenants={tenants} groups={nodes || []} members={ownerMembers}
      tenant={tenant} onTenant={onTenantChange}
      group={group} onGroup={setFilterAnd(setGroup)}
      q={q} onQ={setFilterAnd(setQ)}
      labelPairs={labelPairs} onLabelPairs={setFilterAnd(setLabelPairs)}
      owner={owner} onOwner={setFilterAnd(setOwner)}
      order={order} onOrder={setFilterAnd(setOrder)}
      compact={moveMode}
    />
  )

  // Move mode's step 1: the SAME filter bar (pinned inside the transfer
  // list's own left pane, where the library puts it) over the same paged
  // listing, with the move list beside it.
  const selectBody = (
    <div className="flex h-full min-h-0 min-w-0 flex-col">
      {addAllProgress && (
        <div className="flex flex-none items-center justify-between border-b border-midnight-accent/40 bg-midnight-accent/10 px-3 py-1.5 font-mono text-[11px] text-midnight-accent-bright">
          <span>adding all matching… {addAllProgress.fetched.toLocaleString()} / {addAllProgress.total.toLocaleString()}</span>
          <button onClick={() => addAllAbortRef.current?.abort()} className="underline hover:opacity-70">cancel</button>
        </div>
      )}
      <MoveList
        filterBar={filterBar}
        rows={listing.rows} total={listing.total} loading={listing.loading} error={listing.error}
        page={page} pageSize={pageSize} onPageChange={setPage}
        selectedKeys={selectedKeys} onSelectedKeysChange={setSelectedKeys}
        chosen={chosen} onChosenChange={setChosen}
        toItem={toItem} resolveRow={getRow} onAddAllMatching={onAddAllMatching}
      />
    </div>
  )

  const browse = moveMode ? (
    <div className="h-full min-h-0 min-w-0 overflow-hidden p-3">
      <MoveWizard
        sourceTenant={tenant} tenants={tenants} chosen={chosen} getRow={getRow}
        eligibleForAll={eligibleForAll} selectBody={selectBody} onToast={onToast}
        onMoved={() => setListingVersion((v) => v + 1)}
        onReset={clearChosen}
        onViewHistory={() => setSubview('history')}
        onExit={() => setMoveMode(false)}
      />
    </div>
  ) : (
    <div className="grid h-full min-h-0 min-w-0 grid-rows-[auto_1fr] gap-3 overflow-hidden p-3">
      <Panel className="min-w-0" title="Namespaces" count={tenant || group ? listing.total : undefined}
        action={tenant ? (
          <TerminalButton size="small" variant="ghost" icon={<Move className="h-3 w-3" />} onClick={() => setMoveMode(true)}>
            move namespaces…
          </TerminalButton>
        ) : undefined}>
        {filterBar}
      </Panel>

      {!tenant && !group ? (
        <Empty>pick a tenancy or a group above to browse its namespaces</Empty>
      ) : (
        // The table panel owns its own height: TerminalTable scrolls its
        // BODY and keeps the paging footer at the panel's bottom edge, so
        // the pager is always on screen (it was below the fold when the
        // whole document scrolled instead).
        <Panel className="min-w-0" title={tenant ? `in ${tenant}` : `in ${group}`}>
          <NamespaceViewerTable
            rows={listing.rows} total={listing.total} loading={listing.loading} error={listing.error}
            page={page} pageSize={pageSize}
            onPageChange={setPage}
            onPageSizeChange={(size) => { setPageSize(size); setPage(0) }}
            onRetry={() => setListingVersion((v) => v + 1)}
            onToast={onToast} nodes={nodes} groups={groups} linked={linkedId}
            onChanged={() => setListingVersion((v) => v + 1)}
          />
        </Panel>
      )}
    </div>
  )

  return (
    <div className="h-full min-h-0">
      <TerminalTabView
        activeTab={subview}
        onTabSelect={setSubview}
        position="top"
        tabs={[
          { name: 'browse', label: 'browse', content: browse },
          { name: 'history', label: 'move history', content: <HistoryPanel onToast={onToast} /> },
        ]}
      />
    </div>
  )
}
