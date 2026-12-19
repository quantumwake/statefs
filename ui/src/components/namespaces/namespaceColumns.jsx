import { ArrowRightLeft, ListTree, SlidersHorizontal } from 'lucide-react'
import { Chip } from '../TenantsPanel'
import { fmtRelative, fmtAbsolute, scopeChips } from './shared'
import { rulesOf, resultOf } from '../../lib/allowedKinds'
import { stateTone } from './indexState'

// copyToClipboard is best-effort — a console running over plain http in a
// kind rig has no Clipboard API, and failing silently beats throwing over
// a convenience click.
function copyToClipboard(text) {
  navigator.clipboard?.writeText(text).catch(() => {})
}

function ShortId({ id }) {
  const short = id.length > 10 ? id.slice(0, 8) + '…' : id
  return (
    <button onClick={() => copyToClipboard(id)} title={`${id} — click to copy`}
      className="font-mono text-midnight-text-subdued hover:text-midnight-accent-bright">{short}</button>
  )
}

// The listing uses the same tones as the index panel (indexState.js).
// "still catching up" while a member reports ready is the derived
// `behind` count, not a third state word.

// indexSummaryCell renders row.index_summary: "<declared> · <worst state>"
// plus "· behind N" when the directory can see a real gap between the
// namespace's head and the slowest member's mark. `behind` is absent
// whenever the head is unknown or any live member is silent, and the cell
// simply says nothing in that case rather than guessing a number.
export function indexSummaryCell(summary) {
  const { declared, worst_state: worst, behind, reporting, members } = summary
  const gap = behind > 0 ? ` · slowest member is ${behind.toLocaleString()} rows behind the head` : ''
  const title = worst === 'unreported'
    ? `${declared} declared · ${reporting} of ${members} live members reported them in their last heartbeat`
    : worst === 'building'
      ? `${declared} declared · a background build is filling an index${gap}`
      : worst === 'ready'
        ? `${declared} declared · every live member reports ready${gap || ' · caught up to the head'}`
        : `${declared} declared · a member reports ${worst}`
  return (
    <span className={stateTone(worst)} title={title}>
      {declared} · {worst}
      {behind > 0 && <span className="text-midnight-warning-bright"> · behind {behind.toLocaleString()}</span>}
    </span>
  )
}

// LimitsMark: this namespace has limits on what can be posted (RFC-0035).
// An icon with a word, and the full sentence in its title. Nothing when
// there are no limits, which is the usual case. In the viewer it opens the
// limits: the actions column can be far to the right.
function LimitsMark({ row, onOpen }) {
  const rules = rulesOf(row)
  if (!rules) return null
  const look = 'inline-flex flex-none items-center gap-1 text-[11px] text-studio-link'
  const words = <><SlidersHorizontal size={11} aria-hidden />limits</>
  if (!onOpen) return <span className={look} title={resultOf(rules)}>{words}</span>
  return <button type="button" className={`${look} hover:underline`} title={resultOf(rules)} onClick={(e) => { e.stopPropagation(); onOpen(row) }}>{words}</button>
}

// MovingBadge: a transfer of this namespace has not ended (RFC-0036). The
// listing does not carry it, so it comes from `row.transfer_state` if the
// directory sends it, or from `moving(row)`: the transfers this console has
// seen run. It opens the move dialog, where the progress is.
export function MovingBadge({ row, moving, onOpen }) {
  const live = (row.transfer_state && !['done', 'failed', 'cancelled'].includes(row.transfer_state)) || (moving ? moving(row) : false)
  if (!live) return null
  const look = 'inline-flex flex-none items-center gap-1 text-[11px] text-midnight-info-bright'
  const words = <><ArrowRightLeft size={11} aria-hidden />moving</>
  if (!onOpen) return <span className={look} title="a move to another group runs">{words}</span>
  return <button type="button" className={`${look} hover:underline`} title="a move to another group runs" onClick={(e) => { e.stopPropagation(); onOpen(row) }}>{words}</button>
}

// namespaceColumns — the column set shared by the
// viewer table and (in `compact` form) the move mode's transfer-list left
// pane, so the two never drift into two different ideas of what a
// namespace row looks like. `withActions` renders cordon/uncordon/delete
// (the viewer only — the transfer list has no room and a different job).
// `compact` drops id/tenancy/group/cordoned/app-created: the transfer
// list's left pane is roughly half the screen's width, and cramming all
// nine viewer columns into that made every one of them truncate to a few
// unreadable characters (found while screenshotting this tab) — tenancy
// and group are already pinned by the filter bar above it in move mode,
// and id/cordoned/app-created are secondary once an operator is choosing
// namespaces by name, owner and labels rather than auditing them.
export function namespaceColumns({ withActions, compact } = {}) {
  const cols = [
    // A long display name (or an unnamed namespace showing its uuid)
    // truncates to one line with the whole thing in a title, so one row
    // can never push the labels column off the screen.
    { key: 'display_name', label: 'name', render: (r) => (
      <span className="flex items-center gap-2">
        <span className={`block max-w-[22ch] truncate ${r.display_name ? 'text-midnight-text-primary' : 'text-midnight-text-secondary italic'}`}
          title={r.display_name || r.namespace}>{r.display_name || r.namespace}</span>
        <LimitsMark row={r} onOpen={withActions?.onLimits} />
        <MovingBadge row={r} moving={withActions?.moving} onOpen={withActions?.onMove} />
      </span>
    ) },
    ...(compact ? [] : [
      { key: 'namespace', label: 'id', render: (r) => <ShortId id={r.namespace} /> },
      { key: 'tenant_slug', label: 'tenancy', render: (r) => (
        <span className="block max-w-[18ch] truncate" title={r.tenant_slug}>{r.tenant_slug || <span className="text-midnight-text-subdued">—</span>}</span>
      ) },
      { key: 'node_id', label: 'group', render: (r) => <span className="block max-w-[16ch] truncate" title={r.node_id}>{r.node_id}</span> },
    ]),
    { key: 'owner_username', label: 'owner', render: (r) => (
      <span className="block max-w-[16ch] truncate" title={r.owner_username || 'unowned'}>
        {r.owner_username || <span className="text-midnight-text-subdued">unowned</span>}
      </span>
    ) },
    // `head` is heartbeat-stamped (RecordAppends applies a member's
    // report), so it trails an append by about a heartbeat — it says how
    // busy a namespace is, and is never evidence about what a move did.
    // It is also a POINTER server-side: absent means "not reported yet"
    // (a repin leaves that behind), 0 means "no rise reported". They are
    // deliberately not the same answer, so they do not render the same.
    { key: 'head', label: 'rows', align: 'right', render: (r) => (
      r.head == null
        ? <span className="text-midnight-text-subdued" title="rows (as of the last heartbeat) — not reported yet">—</span>
        : <span className="tabular-nums" title="rows (as of the last heartbeat)">{Number(r.head).toLocaleString()}</span>
    ) },
    { key: 'last_append_at', label: 'last append', align: 'right', render: (r) => (
      <span className="tabular-nums text-midnight-text-body" title={fmtAbsolute(r.last_append_at)}>{fmtRelative(r.last_append_at)}</span>
    ) },
    { key: 'labels', label: 'labels', render: (r) => {
      const chips = scopeChips(r.scope)
      if (chips.length === 0) return <span className="text-midnight-text-subdued">—</span>
      const text = chips.map((c) => `${c.key}=${c.value}`).join(' ')
      // In the VIEWER the chips wrap: a namespace scoped by several claim
      // keys is exactly what an operator came here to read, and the row
      // grows to fit. In the transfer list's narrow left pane they stay on
      // ONE truncated line with the whole set in a title — wrapping there
      // made every row three lines tall and showed three namespaces at a
      // time, which is the opposite of what a chooser needs.
      if (compact) return <span className="block max-w-[24ch] truncate" title={text}>{text}</span>
      return (
        // min-w keeps the chips two or three to a line instead of one
        // per line once the column is squeezed, which is what made a
        // single row 150px tall at 900px wide.
        <span className="flex min-w-[15rem] flex-wrap gap-1 whitespace-normal py-0.5">
          {chips.map((c) => <Chip key={c.key} color="#a78bfa">{c.key}={c.value}</Chip>)}
        </span>
      )
    } },
    ...(compact ? [] : [
      // indexes: declared count + the worst state across every declared
      // index and every LIVE group member (row.index_summary, computed by
      // the operator listing — Server.attachIndexSummaries). "—" covers
      // BOTH "never declared" and "declared then dropped" here (Indexes
      // null vs [] — postgres.NamespaceMeta.Indexes' three-state doc
      // comment); the per-namespace panel is where that distinction shows,
      // because the column has no room for a fourth answer.
      //
      // Dropped in `compact`, like id/tenancy/group: the move wizard's
      // transfer panes are about TENANCY, and index build state has no
      // bearing on which namespaces an operator is moving — in half a
      // screen it only squeezes the columns that do.
      { key: 'indexes', label: 'indexes', align: 'center', render: (r) => {
        const declared = r.indexes || []
        if (declared.length === 0) return <span className="text-midnight-text-subdued">—</span>
        if (!r.index_summary) return <span className="text-midnight-text-subdued" title="index state unavailable">{declared.length} · —</span>
        return indexSummaryCell(r.index_summary)
      } },
      { key: 'cordoned', label: 'cordoned', align: 'center', render: (r) => r.cordoned ? <span className="text-midnight-warning-bright">yes</span> : <span className="text-midnight-text-subdued">—</span> },
      { key: 'application_created', label: 'app-created', align: 'center', render: (r) => r.application_created ? <span className="text-midnight-accent-bright">yes</span> : <span className="text-midnight-text-subdued">—</span> },
    ]),
  ]
  if (!withActions) return cols
  return [...cols, {
    key: 'actions', label: '', align: 'right',
    render: (r) => (
      <span className="inline-flex gap-1">
        {/* A lucide icon, not an emoji: this is the console's own
            icon-button pattern for a READ action that opens a detail
            panel (ClusterGraph's Eye, TenantsPanel's SquarePen), and it
            reads differently from the two MUTATIONS beside it, which is
            the point — one of these three opens a panel and two of them
            change the cluster. */}
        <button onClick={(e) => { e.stopPropagation(); withActions.onIndexes(r) }} title="indexes"
          className="px-1 text-midnight-text-subdued hover:text-midnight-accent-bright"><ListTree size={12} /></button>
        <button onClick={(e) => { e.stopPropagation(); withActions.onLimits(r) }} title="what can be posted here" aria-label={`what can be posted in ${r.display_name || r.namespace}`}
          className="px-1 text-midnight-text-subdued hover:text-midnight-accent-bright"><SlidersHorizontal size={12} /></button>
        <button onClick={(e) => { e.stopPropagation(); withActions.onMove(r) }} title="move to another group" aria-label={`move ${r.display_name || r.namespace} to another group`}
          className="px-1 text-midnight-text-subdued hover:text-midnight-accent-bright"><ArrowRightLeft size={12} /></button>
        {r.cordoned
          ? <button onClick={(e) => { e.stopPropagation(); withActions.onUncordon(r) }} title="uncordon" className="px-1 text-[11px] text-midnight-text-subdued hover:opacity-70">🔓</button>
          : <button onClick={(e) => { e.stopPropagation(); withActions.onCordon(r) }} title="cordon (freeze writes)" className="px-1 text-[11px] text-midnight-warning-bright hover:opacity-70">🔒</button>}
        <button onClick={(e) => { e.stopPropagation(); withActions.onDelete(r) }} title="delete everywhere" className="px-1 text-[11px] text-midnight-danger-bright hover:opacity-70">🗑</button>
      </span>
    ),
  }]
}

// namespaceToItem: an available row -> a TerminalTransferList chosen-item,
// the shape {key, label, sublabel, meta}.
export function namespaceToItem(row) {
  return {
    label: row.display_name || row.namespace,
    sublabel: row.owner_username || 'unowned',
    meta: row.head != null ? Number(row.head).toLocaleString() : '—',
    text: `${row.display_name || ''} ${row.namespace} ${row.owner_username || ''}`,
  }
}
