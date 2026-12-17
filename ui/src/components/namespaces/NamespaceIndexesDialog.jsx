import { useEffect, useState } from 'react'
import { TerminalDialog, TerminalTable } from '@quantumwake/terminal-ux-components'
import { api } from '../../api'
import { muted } from '../TenantsPanel'
import { fmtRelative, fmtAbsolute } from './shared'
import { stateTone } from './indexState'

// POLL_MS matches the console's own standard cadence (App.jsx, GroupsPanel,
// ConnectivityPanel) — "no faster" than every other live-refreshing panel.
const POLL_MS = 2000

// The state vocabulary this panel can show. A member reports "ready" or
// "building" (pkg/index StateBuilding: a background build is filling the
// index over rows that existed before it was declared, and the index
// refuses reads until it is ready). The directory adds "unreported" for a
// member that said nothing, with a reason. There is no "failed": a build
// step that fails is retried, and its error rides on the building state
// (pkg/index State.Error). Any other word is one this engine does not
// produce. "behind" is still the derived row count for "is this index
// caught up?".

export { stateTone }

// stateTitle is the state cell's title. The error, when the member sent
// one, is the last failed build step.
export function stateTitle(row) {
  if (row.state === 'unreported') return reasonText(row)
  if (row.error) return `last build error: ${row.error}`
  if (row.state === 'building') return 'a background build is filling this index. It does not answer until it is ready.'
  return 'reported by the member itself'
}

// REASONS turns the wire's reason code into the true sentence. None of
// these says the index is missing or broken. The first two are limits of
// what a heartbeat carries. The third is a report from before a rebuild.
// Saying "not built" here would be a guess.
const REASONS = {
  namespace_not_in_heartbeat: {
    short: 'not in this beat',
    text: 'did not report this namespace in its last heartbeat. Members report detail for only their largest namespaces (64 by default), so a small namespace can stay unreported indefinitely while nothing at all is wrong with its index.',
  },
  index_not_open: {
    short: 'index not open',
    text: 'reported the namespace but no state for this index. A member reports only indexes it currently has OPEN, so an idle namespace says nothing even when its index is built on disk.',
  },
  older_declaration: {
    short: 'older declaration',
    text: 'reported this index under an older declaration. It has not taken the rebuild yet, so its numbers describe the index being replaced.',
  },
}

// reasonText is one CELL's explanation — "this member ...", plus the
// counts that make the heartbeat cap concrete when that is the reason.
function reasonText(m) {
  const reason = REASONS[m.reason]
  if (!reason) return 'this member reported no state for this index.'
  if (m.reason !== 'namespace_not_in_heartbeat' || !m.held_namespaces) return `this member ${reason.text}`
  return `this member ${reason.text} It reported ${Number(m.reported_namespaces || 0).toLocaleString()} of the ${Number(m.held_namespaces).toLocaleString()} namespaces it holds.`
}

// reasonSummary is the BANNER above the table: one line per distinct
// reason present, phrased about members in general rather than "this
// member", because a banner may be standing in for several cells.
function reasonSummary(silent) {
  const seen = []
  for (const cell of silent) {
    if (!seen.includes(cell.reason)) seen.push(cell.reason)
  }

  return seen.map((code) => (REASONS[code] ? `Some members ${REASONS[code].text}` : 'Some members reported no state for these indexes.')).join(' ')
}

// num renders a count, or a subdued "—" when the field is ABSENT. The
// route omits built_through/behind/epoch for a member that reported
// nothing rather than sending 0, precisely so this column can say "we do
// not know" instead of printing a number that reads as a fact.
function num(value, className = '') {
  if (value == null) return <span className="text-midnight-text-subdued">—</span>
  return <span className={`tabular-nums ${className}`}>{Number(value).toLocaleString()}</span>
}

// detailColumns flattens GET .../namespaces/{ns}/indexes' declaration x
// member join into one row per (index, member) pair.
export function detailColumns() {
  return [
    { key: 'name', label: 'index', render: (r) => <span className="font-mono text-midnight-text-primary">{r.name}</span> },
    { key: 'type', label: 'type' },
    { key: 'column', label: 'column', render: (r) => <span className="font-mono">{r.column}</span> },
    { key: 'vector', label: 'vector', render: (r) => (
      r.type === 'vector'
        ? <span className="text-midnight-text-subdued">{r.dimensions}d · {r.metric}</span>
        : <span className="text-midnight-text-subdued">—</span>
    ) },
    { key: 'instance_id', label: 'member', render: (r) => <span className="font-mono">{r.instance_id}</span> },
    { key: 'role', label: 'role' },
    { key: 'status', label: 'status', render: (r) => (
      r.status === 'ACTIVE' ? <span>{r.status}</span> : <span className="text-midnight-warning-bright">{r.status}</span>
    ) },
    { key: 'state', label: 'state', render: (r) => (
      <span className={stateTone(r.state)} title={stateTitle(r)}>{r.state}</span>
    ) },
    { key: 'why', label: 'why', render: (r) => (
      r.state === 'unreported'
        ? <span className="block max-w-[22ch] truncate text-midnight-text-subdued" title={reasonText(r)}>
            {REASONS[r.reason]?.short || 'no report'}
          </span>
        : r.error
          ? <span className="block max-w-[22ch] truncate text-midnight-warning-bright" title={`last build error: ${r.error}`}>
              {r.error}
            </span>
          : <span className="text-midnight-text-subdued">—</span>
    ) },
    { key: 'built_through', label: 'built through', align: 'right', render: (r) => num(r.built_through) },
    // behind: head-1 minus built_through. Positions are 0-based and head
    // is a row COUNT, so a caught-up index reads 0 here, not 1.
    { key: 'behind', label: 'behind', align: 'right', render: (r) => num(r.behind, r.behind > 0 ? 'text-midnight-warning-bright' : '') },
    { key: 'epoch', label: 'epoch', align: 'right', render: (r) => num(r.epoch) },
    { key: 'reported_at', label: 'last beat', align: 'right', render: (r) => (
      <span title={fmtAbsolute(r.reported_at)}>{fmtRelative(r.reported_at)}</span>
    ) },
  ]
}

// NamespaceIndexesDialog — the per-namespace index panel (2026-09-19, "it
// should be operator console for sure"): opened from the row like every
// other namespace action on this tab, but READ-ONLY, so it is a sibling
// dialog rather than a branch of NamespaceDangerDialogs' `pending`.
// Polls GET .../namespaces/{ns}/indexes at the console's standard cadence
// while open; stops the moment `row` goes back to null.
//
// Three empty states, all read straight off `row` before any fetch even
// lands: `indexes` is null (never declared), an empty array (declared,
// then every index was dropped), or a non-empty array where a fetch is
// still needed for per-member state.
export default function NamespaceIndexesDialog({ row, onClose }) {
  const [detail, setDetail] = useState(null)
  const [error, setError] = useState(null)

  useEffect(() => {
    setDetail(null)
    setError(null)
    if (!row) return undefined
    let alive = true
    const load = () => api.namespaceIndexes(row.namespace)
      .then((out) => { if (alive) { setDetail(out); setError(null) } })
      .catch((e) => { if (alive) setError(String(e.message || e)) })
    load()
    const t = setInterval(load, POLL_MS)
    return () => { alive = false; clearInterval(t) }
  }, [row])

  if (!row) return null
  const ns = row.display_name || row.namespace
  const declared = row.indexes // null | [] | [...] — the three-state declaration

  const flat = []
  for (const idx of (detail?.indexes || [])) {
    for (const m of (idx.members || [])) flat.push({ ...idx, ...m })
  }
  const silent = flat.filter((r) => r.state === 'unreported')

  return (
    <TerminalDialog isOpen onClose={onClose} title={`indexes — ${ns}`} width="w-full max-w-[82rem]">
      <div className="grid gap-3 p-1">
        {declared == null ? (
          <p className={muted}>No indexes have ever been declared on this namespace.</p>
        ) : declared.length === 0 ? (
          <p className={muted}>Indexes were declared on this namespace, then all were dropped.</p>
        ) : error ? (
          <p className="text-sm text-midnight-danger-bright">{error}</p>
        ) : !detail ? (
          <p className={muted}>loading…</p>
        ) : (
          <>
            <div className={muted}>
              {/* head > 0 is the only state there is a measurement in:
                  a missing head is a repin's "unknown", and head 0 is the
                  pin column's default, "no rise has ever been recorded".
                  Both leave every `behind` cell blank. */}
              namespace head:{' '}
              <span className="tabular-nums text-midnight-text-body">
                {detail.head > 0 ? Number(detail.head).toLocaleString() : 'not recorded'}
              </span>
              {detail.head > 0
                ? <span> rows — the last row's position is {Number(detail.head - 1).toLocaleString()}, which is what a caught-up index is built through</span>
                : <span> — no append has been reported for this namespace, so how far behind a member is cannot be measured</span>}
            </div>
            {silent.length > 0 && (
              // The honest sentence, not "not built": the two silences are
              // limits of what a heartbeat carries (see REASONS).
              <p className="text-sm text-midnight-text-subdued">
                {silent.length} of {flat.length} member/index cells are <span className="text-midnight-text-body">unreported</span>. {reasonSummary(silent)}
              </p>
            )}
            <TerminalTable
              maxHeight={416}
              columns={detailColumns()}
              rows={flat}
              rowKey={(r, i) => `${r.name}-${r.instance_id}-${i}`}
              empty="this group has no members"
              dense
              stickyHeader
            />
          </>
        )}
      </div>
    </TerminalDialog>
  )
}
